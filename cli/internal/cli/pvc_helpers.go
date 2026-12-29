// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Azure/taugrid/cli/internal/artifactindex"
	"github.com/Azure/taugrid/cli/internal/storage"
	"github.com/Azure/taugrid/core/kube"
)

const (
	defaultTauPVCName                  = "blob-training"
	managedWorkflowMetricsRoot         = storage.DurableCheckpointsDir + "/finetunes"
	pvcHelperImage                     = "busybox:1.36.1@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662"
	pvcHelperPodTTL                    = 60 * time.Second
	pvcStreamStartupTimeout            = 90 * time.Second
	pvcStreamStartupDeadline           = 180 * time.Second
	pvcStreamIdleTimeout               = 120 * time.Second
	pvcStreamHeartbeatInterval         = 10 * time.Second
	pvcStreamJobTTLAfterFinished       = 60 * time.Second
	pvcStreamLockFile                  = "/tmp/tau-stream.active"
	pvcHelperRestrictedID        int64 = 65532
	pvcObjectTypePrefix                = "TAU_PVC_TYPE:"
	pvcHelperNotFoundMarker            = "TAU_PVC_GET_NOT_FOUND"
	pvcHelperBase64MissingMarker       = "TAU_PVC_GET_BASE64_MISSING"
	pvcHelperGetBeginMarker            = "TAU_PVC_GET_BEGIN"
	pvcHelperGetEndMarker              = "TAU_PVC_GET_END"
	pvcHelperListCompleteMarker        = "TAU_PVC_LIST_COMPLETE"
	pvcHelperListFailedMarker          = "TAU_PVC_LIST_FAILED"
	pvcHelperListSettleDelay           = 12 * time.Second
	tarStageDirPrefix                  = ".tau-stage-"
	tarDestLockFilename                = ".tau-dest.lock"
	tarCommitJournalFilename           = "commit-journal.json"
	tarCommitJournalVersion            = 1
)

type managedWorkflowArtifactIndex struct {
	SchemaVersion int                       `json:"schema_version"`
	Run           string                    `json:"run"`
	Namespace     string                    `json:"namespace,omitempty"`
	ResourceName  string                    `json:"resource_name,omitempty"`
	CreatedAt     string                    `json:"created_at,omitempty"`
	HotRoot       string                    `json:"hot_root,omitempty"`
	DurableRoot   string                    `json:"durable_root,omitempty"`
	StorageProbe  map[string]any            `json:"storage_probe,omitempty"`
	Artifacts     []managedWorkflowArtifact `json:"artifacts"`
}

type managedWorkflowArtifact struct {
	Name              string `json:"name"`
	ManifestPath      string `json:"manifest_path"`
	SourcePath        string `json:"source_path,omitempty"`
	DurablePath       string `json:"durable_path"`
	Status            string `json:"status"`
	Kind              string `json:"kind,omitempty"`
	SizeBytes         int64  `json:"size_bytes,omitempty"`
	FileCount         int64  `json:"file_count,omitempty"`
	MTime             string `json:"mtime,omitempty"`
	UploadStartedAt   string `json:"upload_started_at,omitempty"`
	UploadCompletedAt string `json:"upload_completed_at,omitempty"`
	UploadDurationMS  int64  `json:"upload_duration_ms,omitempty"`
}

func managedWorkflowResultCandidatePaths(name, override string) []string {
	if strings.TrimSpace(override) != "" {
		return []string{strings.TrimSpace(override)}
	}
	candidates := []string{
		fmt.Sprintf("%s/%s/metrics.json", managedWorkflowMetricsRoot, name),
		fmt.Sprintf("%s/%s/metrics.json", storage.DurableCheckpointsDir, name),
		fmt.Sprintf("%s/%s/train-metrics.json", storage.DurableCheckpointsDir, name),
		fmt.Sprintf("%s/%s/eval-metrics.json", storage.DurableCheckpointsDir, name),
	}
	out := make([]string, 0, len(candidates))
	seen := map[string]bool{}
	for _, candidate := range candidates {
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		out = append(out, candidate)
	}
	return out
}

func fetchManagedWorkflowArtifacts(ctx context.Context, kubeContext, namespace, runName, pvcName string) ([]byte, string, error) {
	if pvcName == "" {
		pvcName = defaultTauPVCName
	}
	reader := kube.New(kubeContext)
	return resolveManagedWorkflowArtifactsWithDeps(
		ctx,
		runName,
		pvcName,
		func(ctx context.Context, name string) (string, bool, error) {
			return lookupWorkloadCheckpointRunDir(ctx, reader, namespace, name)
		},
		func(ctx context.Context, dirPath string) ([]string, error) {
			return fetchPVCArtifactIndexEntries(ctx, kubeContext, namespace, runName, pvcName, dirPath)
		},
		func(ctx context.Context, filePath string) ([]byte, error) {
			return fetchPVCFile(ctx, kubeContext, namespace, runName, pvcName, filePath)
		},
	)
}

func resolveManagedWorkflowArtifactsWithDeps(
	ctx context.Context,
	runName, pvcName string,
	lookupWorkload func(context.Context, string) (string, bool, error),
	listIndexes func(context.Context, string) ([]string, error),
	readFile func(context.Context, string) ([]byte, error),
) ([]byte, string, error) {
	runName = strings.TrimSpace(runName)
	if runName == "" {
		return nil, "", fmt.Errorf("finetune run name is required")
	}
	if err := artifactindex.ValidateRunDir(runName); err != nil {
		return nil, "", err
	}
	if pvcName == "" {
		pvcName = defaultTauPVCName
	}
	readIndex := func(indexPath string) ([]byte, string, error) {
		raw, err := readFile(ctx, indexPath)
		if err != nil {
			if strings.Contains(err.Error(), "result artifact not found at ") {
				return nil, indexPath, fmt.Errorf(
					"artifact index not found at %s on PVC %s — has the run finished durable checkpoint finalization?",
					indexPath,
					pvcName,
				)
			}
			return nil, indexPath, err
		}
		return raw, indexPath, nil
	}

	if strings.Contains(runName, "/") {
		return readIndex(storage.DurableFinetuneArtifactsFile(runName))
	}

	if lookupWorkload != nil {
		recordedRunDir, found, err := lookupWorkload(ctx, runName)
		if err != nil {
			return nil, "", err
		}
		if found {
			return readIndex(storage.DurableFinetuneArtifactsFile(recordedRunDir))
		}
	}

	runDir := storage.DurableFinetuneDir(runName)
	entries, err := listIndexes(ctx, runDir)
	if err != nil {
		if isPVCNotFound(err) {
			return nil, storage.DurableFinetuneArtifactsFile(runName), fmt.Errorf(
				"artifact index not found at %s (or %s/<generation>/%s) on PVC %s — has the run finished durable checkpoint finalization?",
				storage.DurableFinetuneArtifactsFile(runName),
				runDir,
				storage.FinetuneArtifactsFile,
				pvcName,
			)
		}
		return nil, "", err
	}
	indexPath, err := selectManagedWorkflowArtifactIndexPath(runName, pvcName, entries)
	if err != nil {
		return nil, "", err
	}
	return readIndex(indexPath)
}

func selectManagedWorkflowArtifactIndexPath(runName, pvcName string, entries []string) (string, error) {
	type candidate struct {
		ref  string
		path string
	}
	seen := map[string]bool{}
	var matches []candidate
	for _, rawEntry := range entries {
		entry := path.Clean(strings.TrimPrefix(strings.TrimSpace(rawEntry), "./"))
		switch {
		case entry == storage.FinetuneArtifactsFile:
			if !seen[runName] {
				seen[runName] = true
				matches = append(matches, candidate{
					ref:  runName,
					path: storage.DurableFinetuneArtifactsFile(runName),
				})
			}
		case strings.Contains(entry, "/"):
			parts := strings.Split(entry, "/")
			if len(parts) != 2 || parts[0] == storage.FinetuneArtifactsDir || parts[1] != storage.FinetuneArtifactsFile {
				continue
			}
			if err := artifactindex.ValidateRunDir(parts[0]); err != nil {
				continue
			}
			ref := runName + "/" + parts[0]
			if !seen[ref] {
				seen[ref] = true
				matches = append(matches, candidate{
					ref:  ref,
					path: storage.DurableFinetuneArtifactsFile(ref),
				})
			}
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].ref < matches[j].ref })
	switch len(matches) {
	case 0:
		return "", fmt.Errorf(
			"artifact index not found at %s (or %s/<generation>/%s) on PVC %s — has the run finished durable checkpoint finalization?",
			storage.DurableFinetuneArtifactsFile(runName),
			storage.DurableFinetuneDir(runName),
			storage.FinetuneArtifactsFile,
			pvcName,
		)
	case 1:
		return matches[0].path, nil
	default:
		refs := make([]string, 0, len(matches))
		for _, m := range matches {
			refs = append(refs, m.ref)
		}
		return "", fmt.Errorf(
			"finetune run %q is ambiguous on PVC %s: found multiple artifact indexes (%s); specify %s/<generation> or pass --checkpoint explicitly",
			runName,
			pvcName,
			strings.Join(refs, ", "),
			runName,
		)
	}
}

func lookupWorkloadCheckpointRunDir(ctx context.Context, reader runResultReader, namespace, runName string) (string, bool, error) {
	if reader == nil || strings.TrimSpace(namespace) == "" {
		return "", false, nil
	}
	var matches []string
	for _, resource := range []string{"job", "rayjob.ray.io"} {
		out, err := reader.Raw(ctx, []string{"get", resource, runName, "-n", namespace, "-o", "json", "--ignore-not-found"}, nil)
		if err != nil {
			if isUnknownResourceError(err) || helperPlacementDiscoveryDenied(err) {
				continue
			}
			return "", false, fmt.Errorf("lookup %s %s/%s checkpoint directory: %w", resource, namespace, runName, err)
		}
		if strings.TrimSpace(out) == "" {
			continue
		}
		var obj struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal([]byte(out), &obj); err != nil {
			return "", false, fmt.Errorf("parse %s %s/%s json: %w", resource, namespace, runName, err)
		}
		matches = append(matches, recordedCheckpointRunDir(obj.Metadata.Annotations))
	}
	if len(matches) > 1 {
		return "", false, fmt.Errorf("run workload %s/%s is ambiguous: both Job and RayJob exist; specify %s/<generation> or delete the stale resource", namespace, runName, runName)
	}
	if len(matches) == 1 {
		recorded := matches[0]
		if recorded == runName || strings.HasPrefix(recorded, runName+"/") {
			return recorded, true, nil
		}
	}
	return "", false, nil
}

func fetchFirstPVCFile(ctx context.Context, kubeContext, namespace, runName, pvcName string, paths []string) ([]byte, string, error) {
	var notFound []string
	for _, candidate := range paths {
		raw, err := fetchPVCFile(ctx, kubeContext, namespace, runName, pvcName, candidate)
		if err == nil {
			return raw, candidate, nil
		}
		if strings.Contains(err.Error(), "result artifact not found at ") {
			notFound = append(notFound, candidate)
			continue
		}
		return nil, "", err
	}
	if len(notFound) == 0 {
		return nil, "", fmt.Errorf("no result artifact paths provided")
	}
	return nil, "", fmt.Errorf(
		"result artifact not found on PVC %s; tried: %s",
		pvcName,
		strings.Join(notFound, ", "),
	)
}

func pvcHelperPodName(prefix, runName string) (string, error) {
	var entropy [6]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", fmt.Errorf("generate PVC helper pod name: %w", err)
	}
	suffix := fmt.Sprintf("-%d-%s", time.Now().UnixNano(), hex.EncodeToString(entropy[:]))
	base := sanitizePodName(runName)
	maxBase := 63 - len(prefix) - 1 - len(suffix)
	if maxBase < 1 {
		return "", fmt.Errorf("PVC helper pod name suffix exceeds Kubernetes name limit")
	}
	if len(base) > maxBase {
		base = strings.Trim(base[:maxBase], "-")
	}
	if base == "" {
		base = "run"
	}
	return prefix + "-" + base + suffix, nil
}

func createTempFileInRoot(root *os.Root, prefix string, perm os.FileMode) (*os.File, string, error) {
	for range 100 {
		var entropy [6]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			return nil, "", err
		}
		tmpName := fmt.Sprintf("%s%s.tmp", prefix, hex.EncodeToString(entropy[:]))
		f, err := root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err == nil {
			return f, tmpName, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", fmt.Errorf("create temporary file in %s: too many collisions", root.Name())
}

func deleteHelperJob(ctx context.Context, r kubeRawRunner, namespace, jobName string) error {
	_, err := r.Raw(ctx, []string{
		"delete", "job", "-n", namespace, jobName,
		"--cascade=background", "--wait=false", "--ignore-not-found",
	}, nil)
	return err
}

func clearHelperJobActiveDeadline(ctx context.Context, r kubeRawRunner, namespace, jobName string) error {
	_, err := r.Raw(ctx, []string{
		"patch", "job", "-n", namespace, jobName,
		"--type=merge", "-p", `{"spec":{"activeDeadlineSeconds":null}}`,
	}, nil)
	return err
}

func runWithPVCStreamHelperJob(
	ctx context.Context,
	r kubeRawRunner,
	namespace, prefix, runName, pvcName, labelApp string,
	startupTimeout, pollInterval time.Duration,
	runFn func(podName string) error,
) (err error) {
	if pvcName == "" {
		pvcName = defaultTauPVCName
	}
	jobName, err := pvcHelperPodName(prefix, runName)
	if err != nil {
		return err
	}
	jobYAML, err := helperJobYAMLForPVC(ctx, r, helperPodSpec{
		Name:      jobName,
		Namespace: namespace,
		LabelApp:  labelApp,
		Image:     pvcHelperImage,
		PVCName:   pvcName,
		Script:    pvcStreamWatchdogScript(),
		ScriptArgs: []string{
			pvcStreamLockFile,
			strconv.Itoa(int(pvcStreamIdleTimeout.Seconds())),
		},
	}, int(pvcStreamStartupDeadline.Seconds()), int(pvcStreamJobTTLAfterFinished.Seconds()))
	if err != nil {
		return fmt.Errorf("render helper job: %w", err)
	}
	if _, err := r.Raw(ctx, []string{"apply", "-n", namespace, "-f", "-"}, jobYAML); err != nil {
		return fmt.Errorf("create helper job: %w", err)
	}
	defer func() {
		delCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if delErr := deleteHelperJob(delCtx, r, namespace, jobName); delErr != nil {
			err = errors.Join(err, fmt.Errorf("delete helper job %s/%s: %w", namespace, jobName, delErr))
		}
	}()
	podName, err := waitForHelperJobPodRunningWithInterval(ctx, r, namespace, jobName, startupTimeout, pollInterval)
	if err != nil {
		return fmt.Errorf("wait for helper job pod: %w", err)
	}
	if err := clearHelperJobActiveDeadline(ctx, r, namespace, jobName); err != nil {
		return fmt.Errorf("clear helper job startup deadline: %w", err)
	}
	return runFn(podName)
}

type progressHeartbeatReader struct {
	r        io.Reader
	interval time.Duration
	lastSent time.Time
	notify   chan<- struct{}
}

func (p *progressHeartbeatReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		now := time.Now()
		if p.lastSent.IsZero() || now.Sub(p.lastSent) >= p.interval {
			p.lastSent = now
			select {
			case p.notify <- struct{}{}:
			default:
			}
		}
	}
	return n, err
}

func startStreamProgressHeartbeat(cmd *exec.Cmd, stdout io.Reader, interval time.Duration) (io.Reader, func()) {
	if cmd.Stdin != nil {
		return stdout, func() {}
	}
	if interval <= 0 {
		interval = pvcStreamHeartbeatInterval
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return stdout, func() {}
	}
	notify := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = stdin.Close() }()
		for range notify {
			if _, err := io.WriteString(stdin, "hb\n"); err != nil {
				return
			}
		}
	}()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		close(notify)
		<-done
	}
	return &progressHeartbeatReader{
		r:        stdout,
		interval: interval,
		notify:   notify,
	}, stop
}

type pvcObjectType string

const (
	pvcObjectTypeFile    pvcObjectType = "file"
	pvcObjectTypeDir     pvcObjectType = "dir"
	pvcObjectTypeMissing pvcObjectType = "missing"
	pvcObjectTypeOther   pvcObjectType = "other"
)

func pvcObjectTypeProbeScript() string {
	return fmt.Sprintf(`target=$1
if [ -d "$target" ]; then
  printf '%%sdir\n' "%s"
elif [ -f "$target" ]; then
  printf '%%sfile\n' "%s"
elif [ -e "$target" ] || [ -L "$target" ]; then
  printf '%%sother\n' "%s"
else
  printf '%%smissing\n' "%s"
fi
`, pvcObjectTypePrefix, pvcObjectTypePrefix, pvcObjectTypePrefix, pvcObjectTypePrefix)
}

func parsePVCObjectType(out string) (pvcObjectType, error) {
	trimmed := strings.TrimSpace(out)
	if !strings.HasPrefix(trimmed, pvcObjectTypePrefix) {
		return "", fmt.Errorf("unexpected PVC object type probe output: %q", trimmed)
	}
	kind := pvcObjectType(strings.TrimPrefix(trimmed, pvcObjectTypePrefix))
	switch kind {
	case pvcObjectTypeFile, pvcObjectTypeDir, pvcObjectTypeMissing, pvcObjectTypeOther:
		return kind, nil
	default:
		return "", fmt.Errorf("unknown PVC object type %q", kind)
	}
}

func execProbePVCObjectType(ctx context.Context, kubeContext, namespace, podName, targetPath, pvcName string) (pvcObjectType, error) {
	args := []string{
		"exec", "-n", namespace, podName, "-c", "helper", "--",
		"sh", "-c", pvcObjectTypeProbeScript(), "helper",
		targetPath,
	}
	if kubeContext != "" {
		args = append([]string{"--context", kubeContext}, args...)
	}
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText != "" {
			return "", fmt.Errorf("probe %s on PVC %s: %w (%s)", targetPath, pvcName, err, errText)
		}
		return "", fmt.Errorf("probe %s on PVC %s: %w", targetPath, pvcName, err)
	}
	kind, err := parsePVCObjectType(stdout.String())
	if err != nil {
		return "", fmt.Errorf("probe %s on PVC %s: %w", targetPath, pvcName, err)
	}
	return kind, nil
}

func pvcStreamHeartbeatScript(extraCleanup string) string {
	cleanupExtra := ""
	if trimmed := strings.TrimSpace(extraCleanup); trimmed != "" {
		cleanupExtra = "  " + trimmed + "\n"
	}
	return `main_pid=$$
hb_pid=""
cleanup() {
  status=$?
  if [ -n "$hb_pid" ]; then
    kill "$hb_pid" 2>/dev/null || true
    wait "$hb_pid" 2>/dev/null || true
    hb_pid=""
  fi
  if [ -n "$lock_file" ]; then
    # An already-started heartbeat mv may outlive its shell. Invalidate its
    # source before removing the lock so it cannot republish after cleanup.
    rm -f "${lock_file}.hb.${main_pid}" "${lock_file}.${main_pid}"
    rm -f "$lock_file"
  fi
` + cleanupExtra + `  return "$status"
}
trap cleanup EXIT
trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM
trap 'cleanup; exit 129' HUP
if [ -n "$lock_file" ]; then
  printf '%s 1\n' "$main_pid" >"${lock_file}.${main_pid}" && mv -f "${lock_file}.${main_pid}" "$lock_file"
  exec 3<&0
  (
    seq=1
    while IFS= read -r _ <&3; do
      seq=$((seq + 1))
      printf '%s %s\n' "$main_pid" "$seq" >"${lock_file}.hb.${main_pid}" && mv -f "${lock_file}.hb.${main_pid}" "$lock_file"
    done
  ) </dev/null >/dev/null 2>&1 &
  hb_pid=$!
  exec 3<&-
fi
`
}

func pvcFileStreamHelperScript() string {
	return "file=$1\nlock_file=${2:-}\n" +
		pvcStreamHeartbeatScript("") +
		fmt.Sprintf(`if [ ! -f "$file" ]; then
  echo "%s" >&2
  exit 2
fi
raw_size=$(stat -L -c %%s -- "$file" </dev/null 2>/dev/null || stat -L -f %%z -- "$file" </dev/null 2>/dev/null || wc -c < "$file") || exit 4
size=$(printf '%%s' "$raw_size" | tr -d '[:space:]') || exit 4
printf '%%s %%s\n' "%s" "$size"
cat < "$file" || exit 5
printf '\n%%s\n' "%s"
`, pvcHelperNotFoundMarker, pvcHelperGetBeginMarker, pvcHelperGetEndMarker)
}

func readFramedPVCFileStream(r io.Reader, w io.Writer, filePath, pvcName string) (int64, error) {
	br := bufio.NewReader(r)
	headerBytes, err := br.ReadSlice('\n')
	if err != nil {
		return 0, fmt.Errorf("verify binary artifact %s from PVC %s: helper output is missing its begin marker", filePath, pvcName)
	}
	headerLine := strings.TrimRight(string(headerBytes), "\r\n")
	beginPrefix := pvcHelperGetBeginMarker + " "
	if !strings.HasPrefix(headerLine, beginPrefix) {
		return 0, fmt.Errorf("verify binary artifact %s from PVC %s: helper output is missing its begin marker", filePath, pvcName)
	}
	expectedBytes, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(headerLine, beginPrefix)), 10, 64)
	if err != nil || expectedBytes < 0 {
		return 0, fmt.Errorf("verify binary artifact %s from PVC %s: invalid byte count in begin marker %q", filePath, pvcName, headerLine)
	}
	copied, err := io.CopyN(w, br, expectedBytes)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return copied, fmt.Errorf("verify binary artifact %s from PVC %s: streamed %d bytes, expected %d bytes", filePath, pvcName, copied, expectedBytes)
		}
		return copied, err
	}
	wantTrailer := "\n" + pvcHelperGetEndMarker + "\n"
	trailerBuf, err := io.ReadAll(io.LimitReader(br, int64(len(wantTrailer)+4)))
	if err != nil {
		return copied, fmt.Errorf("verify binary artifact %s from PVC %s: read end marker: %w", filePath, pvcName, err)
	}
	normalized := strings.ReplaceAll(string(trailerBuf), "\r\n", "\n")
	if normalized != wantTrailer {
		return copied, fmt.Errorf("verify binary artifact %s from PVC %s: helper output is missing its end marker", filePath, pvcName)
	}
	var extra [1]byte
	if n, err := br.Read(extra[:]); n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return copied, fmt.Errorf("verify binary artifact %s from PVC %s: unexpected trailing bytes after end marker", filePath, pvcName)
	}
	return copied, nil
}

func kubectlExecFileStreamCommand(ctx context.Context, kubeContext, namespace, podName, filePath string) *exec.Cmd {
	args := []string{
		"exec", "-i", "-n", namespace, podName, "-c", "helper", "--",
		"sh", "-c", pvcFileStreamHelperScript(), "helper",
		filePath,
		pvcStreamLockFile,
	}
	if kubeContext != "" {
		args = append([]string{"--context", kubeContext}, args...)
	}
	return exec.CommandContext(ctx, "kubectl", args...)
}

func streamPVCFileCommand(
	cancelExec context.CancelFunc,
	cmd *exec.Cmd,
	filePath, pvcName string,
	w io.Writer,
) (int64, error) {
	return streamPVCFileCommandWithHeartbeat(cancelExec, cmd, filePath, pvcName, w, pvcStreamHeartbeatInterval)
}

func streamPVCFileCommandWithHeartbeat(
	cancelExec context.CancelFunc,
	cmd *exec.Cmd,
	filePath, pvcName string,
	w io.Writer,
	heartbeatInterval time.Duration,
) (int64, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	streamReader, stopHeartbeat := startStreamProgressHeartbeat(cmd, stdout, heartbeatInterval)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		stopHeartbeat()
		return 0, fmt.Errorf("start kubectl exec file stream: %w", err)
	}
	copied, readErr := readFramedPVCFileStream(streamReader, w, filePath, pvcName)
	stopHeartbeat()
	if readErr != nil && cancelExec != nil {
		cancelExec()
	}
	waitErr := cmd.Wait()
	errText := strings.TrimSpace(stderr.String())
	if readErr != nil || waitErr != nil {
		if strings.Contains(errText, pvcHelperNotFoundMarker) {
			return 0, fmt.Errorf("result artifact not found at %s on PVC %s — has the run finished?", filePath, pvcName)
		}
		if readErr != nil {
			if errText != "" {
				return 0, fmt.Errorf("stream %s from PVC %s: %w (%s)", filePath, pvcName, readErr, errText)
			}
			return 0, fmt.Errorf("stream %s from PVC %s: %w", filePath, pvcName, readErr)
		}
		if errText != "" {
			return 0, fmt.Errorf("stream %s from PVC %s: %w (%s)", filePath, pvcName, waitErr, errText)
		}
		return 0, fmt.Errorf("stream %s from PVC %s: %w", filePath, pvcName, waitErr)
	}
	return copied, nil
}

func streamPVCFileCommandToDest(
	cancelExec context.CancelFunc,
	cmd *exec.Cmd,
	filePath, pvcName, dest string,
) (string, int64, error) {
	dir, name, displayPath, err := resolveRunGetFileTarget(dest, filePath)
	if err != nil {
		return "", 0, err
	}
	var copied int64
	err = writeStagedFileInDir(dir, name, displayPath, 0o644, func(w io.Writer) error {
		n, streamErr := streamPVCFileCommand(cancelExec, cmd, filePath, pvcName, w)
		copied = n
		return streamErr
	})
	if err != nil {
		return "", 0, err
	}
	return displayPath, copied, nil
}

func execFetchPVCFile(ctx context.Context, kubeContext, namespace, podName, pvcName, filePath string) ([]byte, error) {
	var buf bytes.Buffer
	execCtx, cancelExec := context.WithCancel(ctx)
	defer cancelExec()
	cmd := kubectlExecFileStreamCommand(execCtx, kubeContext, namespace, podName, filePath)
	if _, err := streamPVCFileCommand(cancelExec, cmd, filePath, pvcName, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func execStreamPVCFileToDest(ctx context.Context, kubeContext, namespace, podName, pvcName, filePath, dest string) (string, int64, error) {
	execCtx, cancelExec := context.WithCancel(ctx)
	defer cancelExec()
	cmd := kubectlExecFileStreamCommand(execCtx, kubeContext, namespace, podName, filePath)
	return streamPVCFileCommandToDest(cancelExec, cmd, filePath, pvcName, dest)
}

func fetchPVCFile(ctx context.Context, kubeContext, namespace, runName, pvcName, filePath string) ([]byte, error) {
	if pvcName == "" {
		pvcName = defaultTauPVCName
	}
	r := kube.New(kubeContext)
	var out []byte
	err := runWithPVCStreamHelperJob(
		ctx, r, namespace, "tau-get", runName, pvcName, "tau-pvc-get",
		pvcStreamStartupTimeout, 1*time.Second,
		func(podName string) error {
			var fetchErr error
			out, fetchErr = execFetchPVCFile(ctx, kubeContext, namespace, podName, pvcName, filePath)
			return fetchErr
		},
	)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func pvcStreamWatchdogScript() string {
	return `lock_file=$1
idle_seconds=$2
idle=0
last_token=""
while [ "$idle" -lt "$idle_seconds" ]; do
  active=0
  if [ -f "$lock_file" ]; then
    token=$(cat "$lock_file" 2>/dev/null || true)
    pid=${token%% *}
    case "$pid" in
      ""|*[!0-9]*)
        rm -f "$lock_file"
        last_token=""
        ;;
      *)
        if kill -0 "$pid" 2>/dev/null; then
          if [ "$token" != "$last_token" ]; then
            last_token=$token
            active=1
          fi
        else
          rm -f "$lock_file"
          last_token=""
        fi
        ;;
    esac
  else
    last_token=""
  fi
  if [ "$active" -eq 1 ]; then
    idle=0
  else
    idle=$((idle + 1))
  fi
  sleep 1
done
`
}

func pvcStreamHelperScript() string {
	return "dir=$1\nsettle_seconds=$2\nlock_file=${3:-}\nprobe=\"\"\n" +
		pvcStreamHeartbeatScript(`if [ -n "$probe" ]; then rm -f "$probe"; fi`) +
		fmt.Sprintf(`if [ -n "$lock_file" ]; then
  probe="${lock_file}.probe.${main_pid}"
else
  probe="/tmp/tau-pvc-stream-probe.${main_pid}"
fi
root=$dir
while [ "$root" != "/" ] && [ "${root%%/}" != "$root" ]; do
  root=${root%%/}
done
if [ ! -d "$root" ]; then
  echo "%s" >&2
  exit 2
fi
if ! find "$root" -mindepth 1 -maxdepth 1 -print -quit </dev/null >"$probe"; then
  echo "%s: initial directory probe" >&2
  exit 3
fi
if [ ! -s "$probe" ] && [ "$settle_seconds" -gt 0 ]; then
  sleep "$settle_seconds" </dev/null
  if ! find "$root" -mindepth 1 -maxdepth 1 -print -quit </dev/null >"$probe"; then
    echo "%s: post-settle directory probe" >&2
    exit 3
  fi
fi
tar -cf - -C "$root" . </dev/null
`, pvcHelperNotFoundMarker, pvcHelperListFailedMarker, pvcHelperListFailedMarker)
}

func execStreamPVCDirectoryToDest(ctx context.Context, kubeContext, namespace, podName, pvcName, dirPath, dest string) (int, int64, error) {
	args := []string{
		"exec", "-i", "-n", namespace, podName, "-c", "helper", "--",
		"sh", "-c", pvcStreamHelperScript(), "helper",
		dirPath,
		strconv.Itoa(int(pvcHelperListSettleDelay.Seconds())),
		pvcStreamLockFile,
	}
	if kubeContext != "" {
		args = append([]string{"--context", kubeContext}, args...)
	}
	execCtx, cancelExec := context.WithCancel(ctx)
	defer cancelExec()
	cmd := exec.CommandContext(execCtx, "kubectl", args...)
	return streamTarCommandToDest(cancelExec, cmd, dirPath, pvcName, dest)
}

func execListPVCDirectory(ctx context.Context, kubeContext, namespace, podName, pvcName, dirPath string, recursive bool) ([]string, error) {
	completionMarker := pvcHelperListCompleteMarker + ":" + podName
	args := []string{
		"exec", "-i", "-n", namespace, podName, "-c", "helper", "--",
		"sh", "-c", pvcListHelperScript(recursive), "helper",
		dirPath,
		completionMarker,
		strconv.Itoa(int(pvcHelperListSettleDelay.Seconds())),
		pvcStreamLockFile,
	}
	if kubeContext != "" {
		args = append([]string{"--context", kubeContext}, args...)
	}
	execCtx, cancelExec := context.WithCancel(ctx)
	defer cancelExec()
	cmd := exec.CommandContext(execCtx, "kubectl", args...)
	return runPVCListCommand(cancelExec, cmd, dirPath, pvcName, completionMarker)
}

func runPVCListCommand(cancelExec context.CancelFunc, cmd *exec.Cmd, dirPath, pvcName, completionMarker string) ([]string, error) {
	return runPVCListCommandWithHeartbeat(cancelExec, cmd, dirPath, pvcName, completionMarker, pvcStreamHeartbeatInterval)
}

func runPVCListCommandWithHeartbeat(cancelExec context.CancelFunc, cmd *exec.Cmd, dirPath, pvcName, completionMarker string, heartbeatInterval time.Duration) ([]string, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	streamReader, stopHeartbeat := startStreamProgressHeartbeat(cmd, stdout, heartbeatInterval)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		stopHeartbeat()
		return nil, fmt.Errorf("start kubectl exec directory listing: %w", err)
	}
	rawOut, readErr := io.ReadAll(streamReader)
	stopHeartbeat()
	if readErr != nil && cancelExec != nil {
		cancelExec()
	}
	waitErr := cmd.Wait()
	errText := strings.TrimSpace(stderr.String())
	if readErr != nil || waitErr != nil {
		if strings.Contains(errText, pvcHelperNotFoundMarker) {
			return nil, fmt.Errorf("result directory not found at %s on PVC %s — has the run finished?", dirPath, pvcName)
		}
		if strings.Contains(errText, pvcHelperListFailedMarker) {
			return nil, fmt.Errorf("enumerate result directory %s on PVC %s: storage listing failed (stderr: %s)", dirPath, pvcName, errText)
		}
		if readErr != nil {
			return nil, fmt.Errorf("list %s on PVC %s: %w (%s)", dirPath, pvcName, readErr, errText)
		}
		return nil, fmt.Errorf("list %s on PVC %s: %w (%s)", dirPath, pvcName, waitErr, errText)
	}
	return decodePVCListLogs(dirPath, pvcName, completionMarker, string(rawOut))
}

func streamTarCommandToDest(cancelExec context.CancelFunc, cmd *exec.Cmd, dirPath, pvcName, dest string) (files int, total int64, err error) {
	return streamTarCommandToDestWithHeartbeat(cancelExec, cmd, dirPath, pvcName, dest, pvcStreamHeartbeatInterval)
}

func streamTarCommandToDestWithHeartbeat(cancelExec context.CancelFunc, cmd *exec.Cmd, dirPath, pvcName, dest string, heartbeatInterval time.Duration) (files int, total int64, err error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, 0, err
	}
	streamReader, stopHeartbeat := startStreamProgressHeartbeat(cmd, stdout, heartbeatInterval)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		stopHeartbeat()
		return 0, 0, fmt.Errorf("start kubectl exec tar: %w", err)
	}
	staged, extractErr := stageTarStream(streamReader, dest)
	stopHeartbeat()
	if staged != nil {
		defer func() {
			err = errors.Join(err, staged.cleanup())
		}()
	}
	if extractErr != nil && cancelExec != nil {
		cancelExec()
	}
	waitErr := cmd.Wait()
	errText := strings.TrimSpace(stderr.String())
	if extractErr != nil || waitErr != nil {
		if strings.Contains(errText, pvcHelperNotFoundMarker) {
			return 0, 0, fmt.Errorf("result directory not found at %s on PVC %s — has the run finished?", dirPath, pvcName)
		}
		if strings.Contains(errText, pvcHelperListFailedMarker) {
			return 0, 0, fmt.Errorf("enumerate result directory %s on PVC %s: storage listing failed (stderr: %s)", dirPath, pvcName, errText)
		}
		if extractErr != nil {
			return 0, 0, fmt.Errorf("stream %s from PVC %s: %w (%s)", dirPath, pvcName, extractErr, errText)
		}
		return 0, 0, fmt.Errorf("stream %s from PVC %s: %w (%s)", dirPath, pvcName, waitErr, errText)
	}
	if err := staged.commit(); err != nil {
		return 0, 0, fmt.Errorf("commit streamed %s from PVC %s: %w", dirPath, pvcName, err)
	}
	return staged.files, staged.total, nil
}

type stagedTarDownload struct {
	cleanDest     string
	destExisted   bool
	stageName     string
	destRoot      *os.Root
	destLock      *os.File
	dirs          []string
	filePaths     []string
	files         int
	total         int64
	cleaned       bool
	retainBackups bool
	renameFn      func(oldname, newname string) error
}

func (s *stagedTarDownload) rename(oldname, newname string) error {
	if s.renameFn != nil {
		return s.renameFn(oldname, newname)
	}
	return s.destRoot.Rename(oldname, newname)
}

type publishedTarFile struct {
	rel         string
	backupRel   string
	hadExisting bool
}

type tarCommitJournal struct {
	Version     int                    `json:"version"`
	StageName   string                 `json:"stage_name"`
	CreatedDirs []string               `json:"created_dirs,omitempty"`
	Files       []tarCommitJournalFile `json:"files"`
}

type tarCommitJournalFile struct {
	Rel         string `json:"rel"`
	HadExisting bool   `json:"had_existing"`
}

func isReservedTarDestTopLevel(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasPrefix(lower, tarStageDirPrefix) || lower == tarDestLockFilename
}

func isSafeJournalRelPath(p, stageName string) bool {
	if p == "" || p == "." || !filepath.IsLocal(p) || filepath.Clean(p) != p {
		return false
	}
	first := p
	if idx := strings.IndexRune(p, os.PathSeparator); idx >= 0 {
		first = p[:idx]
	}
	return first != stageName && !isReservedTarDestTopLevel(first)
}

func acquireTarDestLock(destRoot *os.Root, cleanDest string) (*os.File, error) {
	lockPath := filepath.Join(cleanDest, tarDestLockFilename)
	for range 8 {
		if fi, err := destRoot.Lstat(tarDestLockFilename); err == nil {
			if !fi.Mode().IsRegular() {
				return nil, fmt.Errorf("unsafe destination lock path %s", lockPath)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("stat destination lock %s: %w", lockPath, err)
		}

		f, err := destRoot.OpenFile(tarDestLockFilename, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open destination lock %s: %w", lockPath, err)
		}

		if err := tryTarDestFileLock(f); err != nil {
			_ = f.Close()
			if isTarDestLockBusy(err) {
				return nil, fmt.Errorf("destination %s is locked by another active download", cleanDest)
			}
			return nil, fmt.Errorf("lock destination %s: %w", cleanDest, err)
		}

		ffi, fErr := f.Stat()
		lfi, lErr := destRoot.Lstat(tarDestLockFilename)
		if fErr != nil || lErr != nil || !ffi.Mode().IsRegular() || !lfi.Mode().IsRegular() {
			_ = releaseTarDestFileLock(f)
			_ = f.Close()
			if errors.Is(lErr, os.ErrNotExist) {
				continue
			}
			if lErr == nil && !lfi.Mode().IsRegular() {
				return nil, fmt.Errorf("unsafe destination lock path %s", lockPath)
			}
			if fErr != nil {
				return nil, fmt.Errorf("stat destination lock %s: %w", lockPath, fErr)
			}
			if lErr != nil {
				return nil, fmt.Errorf("stat destination lock %s: %w", lockPath, lErr)
			}
			return nil, fmt.Errorf("unsafe destination lock path %s", lockPath)
		}
		if !os.SameFile(ffi, lfi) {
			_ = releaseTarDestFileLock(f)
			_ = f.Close()
			continue
		}
		return f, nil
	}
	return nil, fmt.Errorf("destination %s is locked by another active download", cleanDest)
}

func (s *stagedTarDownload) releaseDestLock() error {
	if s.destLock == nil {
		return nil
	}
	f := s.destLock
	s.destLock = nil
	var errs []error
	if runtime.GOOS != "windows" && s.destRoot != nil {
		if err := s.destRoot.Remove(tarDestLockFilename); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if err := releaseTarDestFileLock(f); err != nil {
		errs = append(errs, err)
	}
	if err := f.Close(); err != nil {
		errs = append(errs, err)
	}
	if runtime.GOOS == "windows" && s.destRoot != nil {
		_ = s.destRoot.Remove(tarDestLockFilename)
	}
	return errors.Join(errs...)
}

func syncDirInRoot(root *os.Root, rel string) {
	if runtime.GOOS == "windows" {
		return
	}
	f, err := root.Open(rel)
	if err != nil {
		return
	}
	_ = f.Sync()
	_ = f.Close()
}

func isDirEmptyInRoot(root *os.Root, dir string) (bool, error) {
	f, err := root.Open(dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(1)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	return len(entries) == 0, nil
}

func writeTarCommitJournal(root *os.Root, stageName string, journal tarCommitJournal) error {
	raw, err := json.Marshal(journal)
	if err != nil {
		return err
	}
	stageRoot, err := root.OpenRoot(stageName)
	if err != nil {
		return err
	}
	defer func() { _ = stageRoot.Close() }()
	tmpFile, tmpName, err := createTempFileInRoot(stageRoot, ".commit-journal-", 0o600)
	if err != nil {
		return err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = stageRoot.Remove(tmpName)
		}
	}()
	if _, err := tmpFile.Write(raw); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := stageRoot.Rename(tmpName, tarCommitJournalFilename); err != nil {
		return err
	}
	cleanupTmp = false
	syncDirInRoot(stageRoot, ".")
	return nil
}

func recoverInterruptedTarCommits(destRoot *os.Root, cleanDest string) error {
	dir, err := destRoot.Open(".")
	if err != nil {
		return err
	}
	entries, readErr := dir.ReadDir(-1)
	closeErr := dir.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	type pendingStage struct {
		name    string
		modTime time.Time
	}
	var pending []pendingStage
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, tarStageDirPrefix) {
			continue
		}
		sfi, err := destRoot.Lstat(name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if sfi.Mode()&os.ModeSymlink != 0 || !sfi.IsDir() {
			continue
		}
		journalRel := filepath.Join(name, tarCommitJournalFilename)
		jfi, err := destRoot.Lstat(journalRel)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !jfi.Mode().IsRegular() {
			return fmt.Errorf("unsafe recovery journal %s", filepath.Join(cleanDest, journalRel))
		}
		pending = append(pending, pendingStage{name: name, modTime: jfi.ModTime()})
	}
	sort.Slice(pending, func(i, j int) bool {
		if !pending[i].modTime.Equal(pending[j].modTime) {
			return pending[i].modTime.After(pending[j].modTime)
		}
		return pending[i].name > pending[j].name
	})
	for _, stage := range pending {
		if err := recoverTarCommitJournal(destRoot, cleanDest, stage.name); err != nil {
			return err
		}
	}
	return nil
}

func recoverTarCommitJournal(destRoot *os.Root, cleanDest, stageName string) error {
	journalRel := filepath.Join(stageName, tarCommitJournalFilename)
	raw, err := destRoot.ReadFile(journalRel)
	if err != nil {
		return fmt.Errorf("read recovery journal %s: %w", filepath.Join(cleanDest, journalRel), err)
	}
	var journal tarCommitJournal
	if err := json.Unmarshal(raw, &journal); err != nil {
		return fmt.Errorf("parse recovery journal %s: %w", filepath.Join(cleanDest, journalRel), err)
	}
	if journal.Version != tarCommitJournalVersion || journal.StageName != stageName {
		return fmt.Errorf("invalid recovery journal %s", filepath.Join(cleanDest, journalRel))
	}
	for _, dir := range journal.CreatedDirs {
		if !isSafeJournalRelPath(dir, stageName) {
			return fmt.Errorf("unsafe recovery journal directory %q", dir)
		}
	}
	for _, entry := range journal.Files {
		if !isSafeJournalRelPath(entry.Rel, stageName) {
			return fmt.Errorf("unsafe recovery journal path %q", entry.Rel)
		}
	}

	payloadDir := filepath.Join(stageName, "payload")
	hasPayloadDir := false
	if pfi, err := destRoot.Lstat(payloadDir); err == nil {
		hasPayloadDir = pfi.Mode()&os.ModeSymlink == 0 && pfi.IsDir()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	var errs []error
	var unrestored []tarCommitJournalFile
	retainBackups := false
	hadNewFileErr := false

	for i := len(journal.Files) - 1; i >= 0; i-- {
		entry := journal.Files[i]
		if entry.HadExisting {
			backupRel := filepath.Join(stageName, "backup", entry.Rel)
			bfi, err := destRoot.Lstat(backupRel)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				retainBackups = true
				unrestored = append(unrestored, entry)
				errs = append(errs, fmt.Errorf("recover %s: stat backup: %w (backup retained at %s)", entry.Rel, err, filepath.Join(cleanDest, backupRel)))
				continue
			}
			if !bfi.Mode().IsRegular() {
				retainBackups = true
				unrestored = append(unrestored, entry)
				errs = append(errs, fmt.Errorf("recover %s: unsafe backup path %s", entry.Rel, filepath.Join(cleanDest, backupRel)))
				continue
			}
			if tfi, err := destRoot.Lstat(entry.Rel); err == nil && !tfi.Mode().IsRegular() {
				retainBackups = true
				unrestored = append(unrestored, entry)
				errs = append(errs, fmt.Errorf("recover %s: unsafe destination path %s (backup retained at %s)", entry.Rel, filepath.Join(cleanDest, entry.Rel), filepath.Join(cleanDest, backupRel)))
				continue
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				retainBackups = true
				unrestored = append(unrestored, entry)
				errs = append(errs, fmt.Errorf("recover %s: %w (backup retained at %s)", entry.Rel, err, filepath.Join(cleanDest, backupRel)))
				continue
			}
			if err := destRoot.Rename(backupRel, entry.Rel); err != nil {
				retainBackups = true
				unrestored = append(unrestored, entry)
				errs = append(errs, fmt.Errorf("restore %s: %w (backup retained at %s)", entry.Rel, err, filepath.Join(cleanDest, backupRel)))
			}
			continue
		}
		if !hasPayloadDir {
			continue
		}
		stageRel := filepath.Join(payloadDir, entry.Rel)
		if _, err := destRoot.Lstat(stageRel); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			hadNewFileErr = true
			errs = append(errs, fmt.Errorf("recover %s: %w", entry.Rel, err))
			continue
		}
		tfi, err := destRoot.Lstat(entry.Rel)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			hadNewFileErr = true
			errs = append(errs, fmt.Errorf("recover %s: %w", entry.Rel, err))
			continue
		}
		if !tfi.Mode().IsRegular() {
			hadNewFileErr = true
			errs = append(errs, fmt.Errorf("recover %s: unsafe destination path %s", entry.Rel, filepath.Join(cleanDest, entry.Rel)))
			continue
		}
		if err := destRoot.Remove(entry.Rel); err != nil && !errors.Is(err, os.ErrNotExist) {
			hadNewFileErr = true
			errs = append(errs, fmt.Errorf("recover remove %s: %w", entry.Rel, err))
		}
	}

	for i := len(journal.CreatedDirs) - 1; i >= 0; i-- {
		dir := journal.CreatedDirs[i]
		dfi, err := destRoot.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("recover dir %s: %w", dir, err))
			continue
		}
		if dfi.Mode()&os.ModeSymlink != 0 || !dfi.IsDir() {
			continue
		}
		if err := destRoot.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			empty, emptyErr := isDirEmptyInRoot(destRoot, dir)
			if emptyErr == nil && !empty {
				continue
			}
			errs = append(errs, fmt.Errorf("recover remove dir %s: %w", dir, err))
		}
	}

	if len(errs) > 0 {
		if retainBackups {
			if runtime.GOOS != "windows" {
				_ = destRoot.Chmod(stageName, 0o700)
				_ = destRoot.Chmod(filepath.Join(stageName, "backup"), 0o700)
			}
			if !hadNewFileErr {
				slices.Reverse(unrestored)
				_ = writeTarCommitJournal(destRoot, stageName, tarCommitJournal{
					Version:   tarCommitJournalVersion,
					StageName: stageName,
					Files:     unrestored,
				})
				_ = destRoot.RemoveAll(payloadDir)
			}
		}
		return errors.Join(errs...)
	}

	if err := destRoot.Remove(journalRel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	syncDirInRoot(destRoot, stageName)
	return destRoot.RemoveAll(stageName)
}

func (s *stagedTarDownload) commit() error {
	var dirsToCreate []string
	for _, dir := range s.dirs {
		if fi, err := s.destRoot.Lstat(dir); err == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return fmt.Errorf("unsafe destination path %s", filepath.Join(s.cleanDest, dir))
			}
		} else if errors.Is(err, os.ErrNotExist) {
			dirsToCreate = append(dirsToCreate, dir)
		} else {
			return err
		}
	}
	existingPerms := make(map[string]os.FileMode, len(s.filePaths))
	journalFiles := make([]tarCommitJournalFile, 0, len(s.filePaths))
	for _, rel := range s.filePaths {
		hadExisting := false
		if fi, err := s.destRoot.Lstat(rel); err == nil {
			if !fi.Mode().IsRegular() {
				return fmt.Errorf("unsafe destination path %s", filepath.Join(s.cleanDest, rel))
			}
			existingPerms[rel] = fi.Mode().Perm()
			hadExisting = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		journalFiles = append(journalFiles, tarCommitJournalFile{
			Rel:         rel,
			HadExisting: hadExisting,
		})
	}
	if runtime.GOOS != "windows" {
		for _, rel := range s.filePaths {
			existingPerm, ok := existingPerms[rel]
			if !ok {
				continue
			}
			stageRel := filepath.Join(s.stageName, "payload", rel)
			stagedInfo, err := s.destRoot.Lstat(stageRel)
			if err != nil {
				return err
			}
			stagedPerm := stagedInfo.Mode().Perm()
			finalPerm := stagedPerm & existingPerm
			if finalPerm != stagedPerm {
				if err := s.destRoot.Chmod(stageRel, finalPerm); err != nil {
					return err
				}
			}
		}
	}

	journal := tarCommitJournal{
		Version:     tarCommitJournalVersion,
		StageName:   s.stageName,
		CreatedDirs: dirsToCreate,
		Files:       journalFiles,
	}
	journalRel := filepath.Join(s.stageName, tarCommitJournalFilename)
	if err := writeTarCommitJournal(s.destRoot, s.stageName, journal); err != nil {
		return fmt.Errorf("record commit recovery state: %w", err)
	}

	var createdDirs []string
	var published []publishedTarFile
	rollback := func(extraUnrestored ...tarCommitJournalFile) error {
		var rbErrs []error
		unrestored := append([]tarCommitJournalFile(nil), extraUnrestored...)
		for i := len(published) - 1; i >= 0; i-- {
			entry := published[i]
			if entry.hadExisting {
				if err := s.rename(entry.backupRel, entry.rel); err != nil {
					s.retainBackups = true
					unrestored = append(unrestored, tarCommitJournalFile{
						Rel:         entry.rel,
						HadExisting: true,
					})
					rbErrs = append(rbErrs, fmt.Errorf("restore %s: %w (backup retained at %s)", entry.rel, err, filepath.Join(s.cleanDest, entry.backupRel)))
				}
			} else {
				if err := s.destRoot.Remove(entry.rel); err != nil && !errors.Is(err, os.ErrNotExist) {
					rbErrs = append(rbErrs, fmt.Errorf("remove %s: %w", entry.rel, err))
				}
			}
		}
		for i := len(createdDirs) - 1; i >= 0; i-- {
			if err := s.destRoot.Remove(createdDirs[i]); err != nil && !errors.Is(err, os.ErrNotExist) {
				rbErrs = append(rbErrs, fmt.Errorf("remove dir %s: %w", createdDirs[i], err))
			}
		}
		if s.retainBackups {
			slices.Reverse(unrestored)
			_ = writeTarCommitJournal(s.destRoot, s.stageName, tarCommitJournal{
				Version:   tarCommitJournalVersion,
				StageName: s.stageName,
				Files:     unrestored,
			})
		} else {
			_ = s.destRoot.Remove(journalRel)
			syncDirInRoot(s.destRoot, s.stageName)
		}
		return errors.Join(rbErrs...)
	}

	for _, dir := range s.dirs {
		if _, err := s.destRoot.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			if !slices.Contains(journal.CreatedDirs, dir) {
				journal.CreatedDirs = append(journal.CreatedDirs, dir)
				if err := writeTarCommitJournal(s.destRoot, s.stageName, journal); err != nil {
					return errors.Join(err, rollback())
				}
			}
			if err := s.destRoot.Mkdir(dir, 0o755); err != nil {
				return errors.Join(err, rollback())
			}
			createdDirs = append(createdDirs, dir)
		} else if err != nil {
			return errors.Join(err, rollback())
		}
	}
	for i, rel := range s.filePaths {
		stageRel := filepath.Join(s.stageName, "payload", rel)
		backupRel := filepath.Join(s.stageName, "backup", rel)
		hadExisting := false
		if fi, err := s.destRoot.Lstat(rel); err == nil {
			if !fi.Mode().IsRegular() {
				return errors.Join(fmt.Errorf("unsafe destination path %s", filepath.Join(s.cleanDest, rel)), rollback())
			}
			if !journal.Files[i].HadExisting {
				journal.Files[i].HadExisting = true
				if err := writeTarCommitJournal(s.destRoot, s.stageName, journal); err != nil {
					return errors.Join(err, rollback())
				}
			}
			if err := s.destRoot.MkdirAll(filepath.Dir(backupRel), 0o700); err != nil {
				return errors.Join(err, rollback())
			}
			if err := s.rename(rel, backupRel); err != nil {
				return errors.Join(err, rollback())
			}
			hadExisting = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return errors.Join(err, rollback())
		}
		if err := s.rename(stageRel, rel); err != nil {
			var restoreCurErr error
			var curUnrestored []tarCommitJournalFile
			if hadExisting {
				if rbErr := s.rename(backupRel, rel); rbErr != nil {
					s.retainBackups = true
					curUnrestored = append(curUnrestored, tarCommitJournalFile{
						Rel:         rel,
						HadExisting: true,
					})
					restoreCurErr = fmt.Errorf("restore %s: %w (backup retained at %s)", rel, rbErr, filepath.Join(s.cleanDest, backupRel))
				}
			}
			return errors.Join(err, restoreCurErr, rollback(curUnrestored...))
		}
		published = append(published, publishedTarFile{
			rel:         rel,
			backupRel:   backupRel,
			hadExisting: hadExisting,
		})
	}
	if err := s.destRoot.Remove(journalRel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	syncDirInRoot(s.destRoot, s.stageName)
	if err := s.destRoot.RemoveAll(s.stageName); err != nil {
		return err
	}
	s.stageName = ""
	s.destExisted = true
	return nil
}

func (s *stagedTarDownload) cleanup() error {
	if s == nil || s.cleaned {
		return nil
	}
	s.cleaned = true
	var errs []error
	if s.destRoot != nil {
		if s.stageName != "" {
			if s.retainBackups {
				if runtime.GOOS != "windows" {
					_ = s.destRoot.Chmod(s.stageName, 0o700)
					_ = s.destRoot.Chmod(filepath.Join(s.stageName, "backup"), 0o700)
				}
				payloadDir := filepath.Join(s.stageName, "payload")
				if err := s.destRoot.RemoveAll(payloadDir); err != nil && !errors.Is(err, os.ErrNotExist) {
					errs = append(errs, err)
				}
			} else {
				if err := s.destRoot.RemoveAll(s.stageName); err != nil && !errors.Is(err, os.ErrNotExist) {
					errs = append(errs, err)
				}
			}
		}
		if err := s.releaseDestLock(); err != nil {
			errs = append(errs, err)
		}
		if err := s.destRoot.Close(); err != nil {
			errs = append(errs, err)
		}
		s.destRoot = nil
	} else if err := s.releaseDestLock(); err != nil {
		errs = append(errs, err)
	}
	if !s.destExisted && !s.retainBackups && s.cleanDest != "" {
		_ = os.Remove(s.cleanDest)
	}
	return errors.Join(errs...)
}

func isCaseInsensitiveRoot(root *os.Root) (bool, error) {
	const lowerName = ".tau-case-probe-a"
	const upperName = ".tau-case-probe-A"
	f, err := root.OpenFile(lowerName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	closeErr := f.Close()
	defer func() {
		_ = root.Remove(lowerName)
	}()
	if closeErr != nil {
		return false, closeErr
	}
	_, err = root.Lstat(upperName)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func extractTarStream(r io.Reader, dest string) (files int, total int64, err error) {
	return extractTarStreamWithCaseSensitivity(r, dest, false)
}

func extractTarStreamWithCaseSensitivity(r io.Reader, dest string, forceCaseInsensitive bool) (files int, total int64, err error) {
	staged, err := stageTarStreamWithCaseSensitivity(r, dest, forceCaseInsensitive)
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		err = errors.Join(err, staged.cleanup())
	}()
	if err := staged.commit(); err != nil {
		return 0, 0, err
	}
	return staged.files, staged.total, nil
}

func stageTarStream(r io.Reader, dest string) (*stagedTarDownload, error) {
	return stageTarStreamWithCaseSensitivity(r, dest, false)
}

func stageTarStreamWithCaseSensitivity(r io.Reader, dest string, forceCaseInsensitive bool) (*stagedTarDownload, error) {
	if dest == "" {
		return nil, fmt.Errorf("destination path is empty")
	}
	cleanDest := filepath.Clean(dest)
	destExisted := false
	if fi, err := os.Lstat(cleanDest); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return nil, fmt.Errorf("destination %s must be a non-symlink directory", cleanDest)
		}
		destExisted = true
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if err := os.MkdirAll(cleanDest, 0o755); err != nil {
		return nil, err
	}
	s := &stagedTarDownload{
		cleanDest:   cleanDest,
		destExisted: destExisted,
	}
	succeeded := false
	defer func() {
		if !succeeded {
			_ = s.cleanup()
		}
	}()
	destRoot, err := os.OpenRoot(cleanDest)
	if err != nil {
		return nil, err
	}
	s.destRoot = destRoot
	destLock, err := acquireTarDestLock(destRoot, cleanDest)
	if err != nil {
		return nil, err
	}
	s.destLock = destLock
	if err := recoverInterruptedTarCommits(destRoot, cleanDest); err != nil {
		return nil, err
	}
	stageDir, err := os.MkdirTemp(cleanDest, tarStageDirPrefix+"*")
	if err != nil {
		return nil, err
	}
	s.stageName = filepath.Base(stageDir)
	payloadDir := filepath.Join(s.stageName, "payload")
	if err := destRoot.Mkdir(payloadDir, 0o700); err != nil {
		return nil, err
	}
	stageRoot, err := destRoot.OpenRoot(payloadDir)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = stageRoot.Close()
	}()
	caseInsensitive := forceCaseInsensitive
	if !caseInsensitive {
		caseInsensitive, err = isCaseInsensitiveRoot(stageRoot)
		if err != nil {
			return nil, err
		}
	}
	seenDirs := map[string]string{}
	seenFiles := map[string]string{}
	recordedDirs := map[string]bool{}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			succeeded = true
			return s, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read tar stream: %w", err)
		}
		if hdr.Name == "" || strings.HasPrefix(hdr.Name, "/") || strings.ContainsAny(hdr.Name, "\\\x00") ||
			filepath.IsAbs(hdr.Name) || filepath.VolumeName(hdr.Name) != "" || slices.Contains(strings.Split(hdr.Name, "/"), "..") {
			return nil, fmt.Errorf("unsafe tar path %q", hdr.Name)
		}
		rel := path.Clean(hdr.Name)
		if !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("unsafe tar path %q", hdr.Name)
		}
		nativeRel := filepath.FromSlash(rel)
		if !filepath.IsLocal(nativeRel) {
			return nil, fmt.Errorf("unsafe tar path %q", hdr.Name)
		}
		if rel == "." && hdr.Typeflag == tar.TypeDir {
			continue
		}
		if rel == "." || (hdr.Typeflag != tar.TypeDir && hdr.Typeflag != tar.TypeReg) {
			return nil, fmt.Errorf("unsupported tar entry %q (type %q)", hdr.Name, hdr.Typeflag)
		}
		parts := strings.Split(rel, "/")
		if isReservedTarDestTopLevel(parts[0]) {
			return nil, fmt.Errorf("unsafe tar path %q", hdr.Name)
		}
		cur := ""
		curSlash := ""
		for i, part := range parts {
			if cur == "" {
				cur = part
				curSlash = part
			} else {
				cur = filepath.Join(cur, part)
				curSlash = curSlash + "/" + part
			}
			isFile := hdr.Typeflag == tar.TypeReg && i == len(parts)-1
			key := curSlash
			if caseInsensitive {
				key = strings.ToLower(curSlash)
			}
			if isFile {
				if prev, exists := seenFiles[key]; exists {
					return nil, fmt.Errorf("destination path collision between %q and %q", prev, curSlash)
				}
				if prev, exists := seenDirs[key]; exists {
					return nil, fmt.Errorf("destination path collision between %q and %q", prev, curSlash)
				}
			} else {
				if prev, exists := seenFiles[key]; exists {
					return nil, fmt.Errorf("destination path collision between %q and %q", prev, curSlash)
				}
				if prev, exists := seenDirs[key]; exists && prev != curSlash {
					return nil, fmt.Errorf("destination path collision between %q and %q", prev, curSlash)
				}
			}
			if fi, err := destRoot.Lstat(cur); err == nil && ((!isFile && !fi.IsDir()) || (isFile && !fi.Mode().IsRegular())) {
				return nil, fmt.Errorf("unsafe destination path %s", filepath.Join(cleanDest, cur))
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			stageExisted := false
			if fi, err := stageRoot.Lstat(cur); err == nil {
				stageExisted = true
				if (!isFile && !fi.IsDir()) || (isFile && !fi.Mode().IsRegular()) {
					return nil, fmt.Errorf("unsafe destination path %s", filepath.Join(cleanDest, cur))
				}
				if isFile {
					return nil, fmt.Errorf("destination path collision for %q", curSlash)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, err
			} else if !isFile {
				if err := stageRoot.Mkdir(cur, 0o755); err != nil {
					return nil, err
				}
			}
			if !isFile {
				if _, exists := seenDirs[key]; !exists {
					if stageExisted {
						return nil, fmt.Errorf("destination path collision for %q", curSlash)
					}
					seenDirs[key] = curSlash
				}
				if !recordedDirs[cur] {
					recordedDirs[cur] = true
					s.dirs = append(s.dirs, cur)
				}
			}
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		mode := os.FileMode(0o644)
		if hdr.Mode&0o111 != 0 {
			mode = 0o755
		}
		f, err := stageRoot.OpenFile(nativeRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return nil, fmt.Errorf("destination path collision for %q", rel)
			}
			return nil, err
		}
		n, copyErr := io.Copy(f, tr)
		if err := errors.Join(copyErr, f.Close()); err != nil {
			return nil, err
		}
		fileKey := rel
		if caseInsensitive {
			fileKey = strings.ToLower(rel)
		}
		seenFiles[fileKey] = rel
		s.filePaths = append(s.filePaths, nativeRel)
		s.files++
		s.total += n
	}
}

func fetchPVCList(ctx context.Context, kubeContext, namespace, runName, pvcName, dirPath string) ([]string, error) {
	return fetchPVCListWithScript(ctx, kubeContext, namespace, runName, pvcName, dirPath, pvcListHelperScript(false))
}

func fetchPVCArtifactIndexEntries(ctx context.Context, kubeContext, namespace, runName, pvcName, dirPath string) ([]string, error) {
	return fetchPVCListWithScript(ctx, kubeContext, namespace, runName, pvcName, dirPath, pvcArtifactIndexListScript())
}

func fetchPVCListWithScript(ctx context.Context, kubeContext, namespace, runName, pvcName, dirPath, script string) ([]string, error) {
	if pvcName == "" {
		pvcName = defaultTauPVCName
	}
	podName, err := pvcHelperPodName("tau-ls", runName)
	if err != nil {
		return nil, err
	}
	completionMarker := pvcHelperListCompleteMarker + ":" + podName
	r := kube.New(kubeContext)
	podYAML, err := helperPodYAMLForPVC(ctx, r, helperPodSpec{
		Name:      podName,
		Namespace: namespace,
		LabelApp:  "tau-pvc-list",
		Image:     pvcHelperImage,
		PVCName:   pvcName,
		TTLSec:    int(pvcHelperPodTTL.Seconds()),
		Script:    script,
		ScriptArgs: []string{
			dirPath,
			completionMarker,
			strconv.Itoa(int(pvcHelperListSettleDelay.Seconds())),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("render helper pod: %w", err)
	}

	if _, err := r.Raw(ctx, []string{"apply", "-n", namespace, "-f", "-"}, podYAML); err != nil {
		return nil, fmt.Errorf("create helper pod: %w", err)
	}
	defer func() {
		delCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = r.Raw(delCtx, []string{"delete", "pod", "-n", namespace, podName, "--wait=false", "--ignore-not-found"}, nil)
	}()
	phase, err := waitForHelperPodTerminal(ctx, r, namespace, podName, 90*time.Second)
	if err != nil {
		logs, lerr := r.Raw(ctx, []string{"logs", "-n", namespace, podName}, nil)
		if lerr == nil && strings.Contains(logs, pvcHelperNotFoundMarker) {
			return nil, fmt.Errorf("result directory not found at %s on PVC %s — has the run finished?", dirPath, pvcName)
		}
		if lerr == nil && strings.Contains(logs, pvcHelperListFailedMarker) {
			return nil, fmt.Errorf("enumerate result directory %s on PVC %s: storage listing failed (logs: %s)", dirPath, pvcName, strings.TrimSpace(logs))
		}
		return nil, fmt.Errorf("helper pod did not finish: %w (logs: %s)", err, strings.TrimSpace(logs))
	}
	if phase != "Succeeded" {
		logs, lerr := r.Raw(ctx, []string{"logs", "-n", namespace, podName}, nil)
		if lerr == nil && strings.Contains(logs, pvcHelperNotFoundMarker) {
			return nil, fmt.Errorf("result directory not found at %s on PVC %s — has the run finished?", dirPath, pvcName)
		}
		if lerr == nil && strings.Contains(logs, pvcHelperListFailedMarker) {
			return nil, fmt.Errorf("enumerate result directory %s on PVC %s: storage listing failed (logs: %s)", dirPath, pvcName, strings.TrimSpace(logs))
		}
		return nil, fmt.Errorf("helper pod did not succeed: phase=%s (logs: %s)", phase, strings.TrimSpace(logs))
	}
	out, err := r.Raw(ctx, []string{"logs", "-n", namespace, podName}, nil)
	if err != nil {
		return nil, fmt.Errorf("read helper logs: %w", err)
	}
	return decodePVCListLogs(dirPath, pvcName, completionMarker, out)
}

func pvcListHelperScript(recursive bool) string {
	findFilter := "-maxdepth 1"
	if recursive {
		findFilter = ""
	}
	return pvcListHelperScriptWithFilter(findFilter, recursive)
}

func pvcArtifactIndexListScript() string {
	return pvcListHelperScriptWithFilter("-maxdepth 2 -type f -name "+shellSingleQuote(storage.FinetuneArtifactsFile), false)
}

func pvcListHelperScriptWithFilter(findFilter string, useLock bool) string {
	lockSetup := "lock_file=\"\"\n"
	if useLock {
		lockSetup = "lock_file=${4:-}\n"
	}
	return "dir=$1\ncompletion_marker=$2\nsettle_seconds=$3\n" +
		lockSetup +
		"probe=\"\"\n" +
		pvcStreamHeartbeatScript(`if [ -n "$probe" ]; then rm -f "$probe"; fi`) +
		fmt.Sprintf(`if [ -n "$lock_file" ]; then
  probe="${lock_file}.probe.${main_pid}"
else
  probe="/tmp/tau-pvc-list-probe.${main_pid}"
fi
root=$dir
while [ "$root" != "/" ] && [ "${root%%/}" != "$root" ]; do
  root=${root%%/}
done
if [ ! -d "$root" ]; then
  echo "%s" >&2
  exit 2
fi
if ! command -v base64 >/dev/null 2>&1; then
  echo "%s" >&2
  exit 3
fi
if ! find "$root" -mindepth 1 -maxdepth 1 -print -quit </dev/null >"$probe"; then
  echo "%s: initial directory probe" >&2
  exit 3
fi
if [ ! -s "$probe" ] && [ "$settle_seconds" -gt 0 ]; then
  sleep "$settle_seconds" </dev/null
fi
if ! find "$root" -mindepth 1 %s -exec sh -c '
  root=$1
  shift
  for entry do
    relative=${entry#"$root"/}
    encoded=$(printf "%%s" "$relative" | base64) || exit 10
    printf "%%s" "$encoded" | tr -d "\n"
    printf "\n"
  done
' sh "$root" {} + </dev/null; then
  echo "%s: recursive directory listing" >&2
  exit 3
fi
printf '%%s\n' "$completion_marker"
`, pvcHelperNotFoundMarker, pvcHelperBase64MissingMarker, pvcHelperListFailedMarker, findFilter, pvcHelperListFailedMarker)
}

func decodePVCListLogs(dirPath, pvcName, completionMarker, logs string) ([]string, error) {
	lines := strings.Split(strings.TrimRight(logs, "\r\n"), "\n")
	if len(lines) == 0 || strings.TrimSuffix(lines[len(lines)-1], "\r") != completionMarker {
		return nil, fmt.Errorf(
			"verify directory listing for %s on PVC %s: helper output is missing its completion marker",
			dirPath,
			pvcName,
		)
	}

	var entries []string
	for _, line := range lines[:len(lines)-1] {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			return nil, fmt.Errorf(
				"decode directory listing for %s on PVC %s: helper output contains an empty entry record",
				dirPath,
				pvcName,
			)
		}
		raw, err := base64.StdEncoding.DecodeString(line)
		if err != nil {
			return nil, fmt.Errorf(
				"decode directory listing entry for %s on PVC %s: helper output was not valid base64: %w",
				dirPath,
				pvcName,
				err,
			)
		}
		entries = append(entries, string(raw))
	}
	sort.Strings(entries)
	return entries, nil
}

func validatePVCArtifactVisible(ctx context.Context, kubeContext, namespace, runName, pvcName, artifactPath string, expectedFileCount int64) error {
	if pvcName == "" {
		pvcName = defaultTauPVCName
	}
	podName, err := pvcHelperPodName("tau-artifact-probe", runName)
	if err != nil {
		return err
	}
	script := fmt.Sprintf(`path=%s
expected=%d
if [ -f "$path" ]; then
  echo "file 1"
  exit 0
fi
if [ -d "$path" ]; then
  count="$(find "$path" -type f | wc -l | tr -d ' ')"
  if [ "$count" = "" ]; then count=0; fi
  if [ "$count" -eq 0 ]; then
    echo "TAU_ARTIFACT_EMPTY_DIR" >&2
    exit 3
  fi
  if [ "$expected" -gt 0 ] && [ "$count" -lt "$expected" ]; then
    echo "TAU_ARTIFACT_INCOMPLETE_DIR count=$count expected=$expected" >&2
    exit 4
  fi
  echo "dir $count"
  exit 0
fi
echo "TAU_ARTIFACT_NOT_FOUND" >&2
exit 2
`, shellSingleQuote(artifactPath), expectedFileCount)
	r := kube.New(kubeContext)
	podYAML, err := helperPodYAMLForPVC(ctx, r, helperPodSpec{
		Name:      podName,
		Namespace: namespace,
		LabelApp:  "tau-artifact-probe",
		Image:     pvcHelperImage,
		PVCName:   pvcName,
		TTLSec:    int(pvcHelperPodTTL.Seconds()),
		Script:    script,
	})
	if err != nil {
		return fmt.Errorf("render helper pod: %w", err)
	}

	if _, err := r.Raw(ctx, []string{"apply", "-n", namespace, "-f", "-"}, podYAML); err != nil {
		return fmt.Errorf("create helper pod: %w", err)
	}
	defer func() {
		delCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = r.Raw(delCtx, []string{"delete", "pod", "-n", namespace, podName, "--wait=false", "--ignore-not-found"}, nil)
	}()
	phase, err := waitForHelperPodTerminal(ctx, r, namespace, podName, 90*time.Second)
	if err != nil {
		logs, _ := r.Raw(ctx, []string{"logs", "-n", namespace, podName}, nil)
		return artifactVisibilityError(artifactPath, pvcName, strings.TrimSpace(logs), err)
	}
	if phase != "Succeeded" {
		logs, _ := r.Raw(ctx, []string{"logs", "-n", namespace, podName}, nil)
		return artifactVisibilityError(artifactPath, pvcName, strings.TrimSpace(logs), fmt.Errorf("phase=%s", phase))
	}
	return nil
}

func artifactVisibilityError(path, pvcName, logs string, err error) error {
	if err == nil {
		err = fmt.Errorf("helper pod failed")
	}
	switch {
	case strings.Contains(logs, "TAU_ARTIFACT_NOT_FOUND"):
		return fmt.Errorf("artifact payload not found at %s on PVC %s", path, pvcName)
	case strings.Contains(logs, "TAU_ARTIFACT_EMPTY_DIR"):
		return fmt.Errorf("artifact payload at %s on PVC %s is an empty directory; BlobFuse visibility may be stale or incomplete", path, pvcName)
	case strings.Contains(logs, "TAU_ARTIFACT_INCOMPLETE_DIR"):
		return fmt.Errorf("artifact payload at %s on PVC %s is incomplete (%s)", path, pvcName, logs)
	default:
		return fmt.Errorf("artifact visibility probe failed for %s on PVC %s: %w (logs: %s)", path, pvcName, err, logs)
	}
}

type helperPodSpec struct {
	Name       string
	Namespace  string
	LabelApp   string
	Image      string
	PVCName    string
	TTLSec     int
	Script     string
	ScriptArgs []string
	Placement  helperPodPlacement
}

type helperPodPlacement struct {
	NodeSelector map[string]string  `json:"nodeSelector,omitempty"`
	Affinity     *helperPodAffinity `json:"affinity,omitempty"`
	Tolerations  []map[string]any   `json:"tolerations,omitempty"`
}

type helperPodAffinity struct {
	NodeAffinity map[string]any `json:"nodeAffinity,omitempty" yaml:"nodeAffinity,omitempty"`
}

type helperPodObjMeta struct {
	Name      string            `yaml:"name"`
	Namespace string            `yaml:"namespace"`
	Labels    map[string]string `yaml:"labels,omitempty"`
}

type helperPodSecurityContext struct {
	RunAsNonRoot        *bool              `yaml:"runAsNonRoot,omitempty"`
	RunAsUser           *int64             `yaml:"runAsUser,omitempty"`
	RunAsGroup          *int64             `yaml:"runAsGroup,omitempty"`
	FSGroup             *int64             `yaml:"fsGroup,omitempty"`
	FSGroupChangePolicy string             `yaml:"fsGroupChangePolicy,omitempty"`
	SeccompProfile      *k8sSeccompProfile `yaml:"seccompProfile,omitempty"`
}

type helperPodContainerSecurityContext struct {
	AllowPrivilegeEscalation *bool              `yaml:"allowPrivilegeEscalation,omitempty"`
	ReadOnlyRootFilesystem   *bool              `yaml:"readOnlyRootFilesystem,omitempty"`
	RunAsNonRoot             *bool              `yaml:"runAsNonRoot,omitempty"`
	RunAsUser                *int64             `yaml:"runAsUser,omitempty"`
	RunAsGroup               *int64             `yaml:"runAsGroup,omitempty"`
	Capabilities             *k8sCapabilities   `yaml:"capabilities,omitempty"`
	SeccompProfile           *k8sSeccompProfile `yaml:"seccompProfile,omitempty"`
}

type helperPodVolumeMount struct {
	Name      string `yaml:"name"`
	MountPath string `yaml:"mountPath"`
}

type helperPodContainer struct {
	Name            string                             `yaml:"name"`
	Image           string                             `yaml:"image"`
	Command         []string                           `yaml:"command"`
	Args            []string                           `yaml:"args"`
	SecurityContext *helperPodContainerSecurityContext `yaml:"securityContext,omitempty"`
	VolumeMounts    []helperPodVolumeMount             `yaml:"volumeMounts,omitempty"`
}

type helperPodPVCSource struct {
	ClaimName string `yaml:"claimName"`
}

type helperPodVolume struct {
	Name                  string              `yaml:"name"`
	PersistentVolumeClaim *helperPodPVCSource `yaml:"persistentVolumeClaim,omitempty"`
	EmptyDir              *k8sEmptyDir        `yaml:"emptyDir,omitempty"`
}

type helperPodPodSpec struct {
	RestartPolicy         string                    `yaml:"restartPolicy"`
	ActiveDeadlineSeconds int                       `yaml:"activeDeadlineSeconds,omitempty"`
	SecurityContext       *helperPodSecurityContext `yaml:"securityContext,omitempty"`
	NodeSelector          map[string]string         `yaml:"nodeSelector,omitempty"`
	Affinity              *helperPodAffinity        `yaml:"affinity,omitempty"`
	Tolerations           []map[string]any          `yaml:"tolerations,omitempty"`
	Containers            []helperPodContainer      `yaml:"containers"`
	Volumes               []helperPodVolume         `yaml:"volumes"`
}

type helperPodObject struct {
	APIVersion string           `yaml:"apiVersion"`
	Kind       string           `yaml:"kind"`
	Metadata   helperPodObjMeta `yaml:"metadata"`
	Spec       helperPodPodSpec `yaml:"spec"`
}

type helperJobTemplateMeta struct {
	Labels map[string]string `yaml:"labels,omitempty"`
}

type helperJobPodTemplate struct {
	Metadata helperJobTemplateMeta `yaml:"metadata"`
	Spec     helperPodPodSpec      `yaml:"spec"`
}

type helperJobSpec struct {
	BackoffLimit            int                  `yaml:"backoffLimit"`
	TTLSecondsAfterFinished int                  `yaml:"ttlSecondsAfterFinished,omitempty"`
	ActiveDeadlineSeconds   int                  `yaml:"activeDeadlineSeconds,omitempty"`
	Template                helperJobPodTemplate `yaml:"template"`
}

type helperJobObject struct {
	APIVersion string           `yaml:"apiVersion"`
	Kind       string           `yaml:"kind"`
	Metadata   helperPodObjMeta `yaml:"metadata"`
	Spec       helperJobSpec    `yaml:"spec"`
}

func helperPodSpecToPodSpec(s helperPodSpec) helperPodPodSpec {
	args := []string{s.Script}
	if len(s.ScriptArgs) > 0 {
		args = append(args, "helper")
		args = append(args, s.ScriptArgs...)
	}
	podUID := pvcHelperRestrictedID
	podGID := pvcHelperRestrictedID
	podFSGroup := pvcHelperRestrictedID
	containerUID := pvcHelperRestrictedID
	containerGID := pvcHelperRestrictedID
	return helperPodPodSpec{
		RestartPolicy:         "Never",
		ActiveDeadlineSeconds: s.TTLSec,
		SecurityContext: &helperPodSecurityContext{
			RunAsNonRoot:        boolPtr(true),
			RunAsUser:           &podUID,
			RunAsGroup:          &podGID,
			FSGroup:             &podFSGroup,
			FSGroupChangePolicy: "OnRootMismatch",
			SeccompProfile:      &k8sSeccompProfile{Type: "RuntimeDefault"},
		},
		NodeSelector: s.Placement.NodeSelector,
		Affinity:     s.Placement.Affinity,
		Tolerations:  s.Placement.Tolerations,
		Containers: []helperPodContainer{{
			Name:    "helper",
			Image:   s.Image,
			Command: []string{"sh", "-c"},
			Args:    args,
			SecurityContext: &helperPodContainerSecurityContext{
				AllowPrivilegeEscalation: boolPtr(false),
				ReadOnlyRootFilesystem:   boolPtr(true),
				RunAsNonRoot:             boolPtr(true),
				RunAsUser:                &containerUID,
				RunAsGroup:               &containerGID,
				Capabilities:             &k8sCapabilities{Drop: []string{"ALL"}},
				SeccompProfile:           &k8sSeccompProfile{Type: "RuntimeDefault"},
			},
			VolumeMounts: []helperPodVolumeMount{
				{Name: "data", MountPath: "/data"},
				{Name: "tmp", MountPath: "/tmp"},
			},
		}},
		Volumes: []helperPodVolume{
			{
				Name:                  "data",
				PersistentVolumeClaim: &helperPodPVCSource{ClaimName: s.PVCName},
			},
			{
				Name:     "tmp",
				EmptyDir: &k8sEmptyDir{},
			},
		},
	}
}

func helperPodYAML(s helperPodSpec) ([]byte, error) {
	pod := helperPodObject{
		APIVersion: "v1",
		Kind:       "Pod",
		Metadata: helperPodObjMeta{
			Name:      s.Name,
			Namespace: s.Namespace,
			Labels:    map[string]string{"app": s.LabelApp},
		},
		Spec: helperPodSpecToPodSpec(s),
	}
	return yaml.Marshal(pod)
}

func helperPodYAMLForPVC(ctx context.Context, r kubeRawRunner, s helperPodSpec) ([]byte, error) {
	placement, err := resolveHelperPodPlacement(ctx, r, s.Namespace, s.PVCName)
	if err != nil {
		return nil, err
	}
	s.Placement = placement
	return helperPodYAML(s)
}

func helperJobYAML(s helperPodSpec, jobActiveDeadlineSec, ttlAfterFinishedSec int) ([]byte, error) {
	labels := map[string]string{"app": s.LabelApp}
	job := helperJobObject{
		APIVersion: "batch/v1",
		Kind:       "Job",
		Metadata: helperPodObjMeta{
			Name:      s.Name,
			Namespace: s.Namespace,
			Labels:    labels,
		},
		Spec: helperJobSpec{
			BackoffLimit:            0,
			TTLSecondsAfterFinished: ttlAfterFinishedSec,
			ActiveDeadlineSeconds:   jobActiveDeadlineSec,
			Template: helperJobPodTemplate{
				Metadata: helperJobTemplateMeta{Labels: labels},
				Spec:     helperPodSpecToPodSpec(s),
			},
		},
	}
	return yaml.Marshal(job)
}

func helperJobYAMLForPVC(ctx context.Context, r kubeRawRunner, s helperPodSpec, jobActiveDeadlineSec, ttlAfterFinishedSec int) ([]byte, error) {
	placement, err := resolveHelperPodPlacement(ctx, r, s.Namespace, s.PVCName)
	if err != nil {
		return nil, err
	}
	s.Placement = placement
	return helperJobYAML(s, jobActiveDeadlineSec, ttlAfterFinishedSec)
}

func resolveHelperPodPlacement(
	ctx context.Context,
	r kubeRawRunner,
	namespace, pvcName string,
) (helperPodPlacement, error) {
	pvcNamespace, err := requireWorkloadNamespace(namespace)
	if err != nil {
		return helperPodPlacement{}, err
	}
	rawPVC, err := r.Raw(ctx, []string{"-n", pvcNamespace, "get", "pvc", pvcName, "-o", "json"}, nil)
	if err != nil {
		if helperPlacementDiscoveryDenied(err) {
			return helperPodPlacement{}, nil
		}
		return helperPodPlacement{}, fmt.Errorf("read PVC %s/%s for helper placement: %w", pvcNamespace, pvcName, err)
	}
	var pvc pvcDoc
	if err := json.Unmarshal([]byte(rawPVC), &pvc); err != nil {
		return helperPodPlacement{}, fmt.Errorf("parse PVC %s/%s for helper placement: %w", pvcNamespace, pvcName, err)
	}
	if pvc.Spec.VolumeName == "" {
		return helperPodPlacement{}, nil
	}
	rawPV, err := r.Raw(ctx, []string{"get", "pv", pvc.Spec.VolumeName, "-o", "json"}, nil)
	if err != nil {
		if helperPlacementDiscoveryDenied(err) {
			return helperPodPlacement{}, nil
		}
		return helperPodPlacement{}, fmt.Errorf("read bound PV %q for PVC %s/%s helper placement: %w", pvc.Spec.VolumeName, pvcNamespace, pvcName, err)
	}
	var pv pvDoc
	if err := json.Unmarshal([]byte(rawPV), &pv); err != nil {
		return helperPodPlacement{}, fmt.Errorf("parse bound PV %q for PVC %s/%s helper placement: %w", pvc.Spec.VolumeName, pvcNamespace, pvcName, err)
	}
	placement, err := helperPlacementFromPV(pvcName, pv)
	if err != nil {
		return helperPodPlacement{}, err
	}
	if pv.Spec.CSI == nil {
		return placement, nil
	}
	driver := strings.TrimSpace(pv.Spec.CSI.Driver)
	if driver == "" {
		return helperPodPlacement{}, fmt.Errorf("PVC helper %q is backed by a CSI volume with no driver name; cannot determine safe helper placement", pvcName)
	}
	driversByNode, err := listCSINodeDrivers(ctx, r)
	if err != nil {
		if helperPlacementDiscoveryDenied(err) {
			return placement, nil
		}
		return helperPodPlacement{}, err
	}
	compatible := make([]string, 0, len(driversByNode))
	for nodeName, drivers := range driversByNode {
		if drivers[driver] {
			compatible = append(compatible, nodeName)
		}
	}
	sort.Strings(compatible)
	if len(compatible) == 0 {
		return helperPodPlacement{}, fmt.Errorf(
			"PVC helper %q is backed by CSI driver %q, but that driver is not registered on any node",
			pvcName,
			driver,
		)
	}
	if len(compatible) == len(driversByNode) {
		return placement, nil
	}
	addRequiredNodeNames(&placement, compatible)
	return placement, nil
}

func helperPlacementFromPV(pvcName string, pv pvDoc) (helperPodPlacement, error) {
	placement := helperPodPlacement{}
	var terms []map[string]any
	if pv.Spec.NodeAffinity != nil && pv.Spec.NodeAffinity.Required != nil {
		terms = pv.Spec.NodeAffinity.Required.NodeSelectorTerms
	}
	if len(terms) > 0 {
		rawTerms := make([]any, 0, len(terms))
		for _, term := range terms {
			rawTerms = append(rawTerms, term)
		}
		placement.Affinity = &helperPodAffinity{
			NodeAffinity: map[string]any{
				"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
					"nodeSelectorTerms": rawTerms,
				},
			},
		}
	}
	if (len(pv.Spec.Local) > 0 || len(pv.Spec.HostPath) > 0) && len(terms) == 0 {
		return helperPodPlacement{}, fmt.Errorf(
			"PVC helper %q uses node-local storage without PV node affinity; cannot determine a safe node for the helper pod",
			pvcName,
		)
	}
	return placement, nil
}

func helperPlacementDiscoveryDenied(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "forbidden") ||
		strings.Contains(message, "unauthorized") ||
		strings.Contains(message, "cannot get resource") ||
		strings.Contains(message, "cannot list resource")
}

func addRequiredNodeNames(placement *helperPodPlacement, nodeNames []string) {
	if placement.Affinity == nil {
		placement.Affinity = &helperPodAffinity{}
	}
	nodeAffinity := placement.Affinity.NodeAffinity
	if nodeAffinity == nil {
		nodeAffinity = map[string]any{}
		placement.Affinity.NodeAffinity = nodeAffinity
	}
	required, _ := nodeAffinity["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)
	if required == nil {
		required = map[string]any{}
		nodeAffinity["requiredDuringSchedulingIgnoredDuringExecution"] = required
	}
	terms, _ := required["nodeSelectorTerms"].([]any)
	if len(terms) == 0 {
		terms = []any{map[string]any{}}
	}
	expanded := make([]any, 0, len(terms)*len(nodeNames))
	for _, rawTerm := range terms {
		source, _ := rawTerm.(map[string]any)
		for _, nodeName := range nodeNames {
			term := make(map[string]any, len(source)+1)
			for key, value := range source {
				term[key] = value
			}
			matchFields, _ := source["matchFields"].([]any)
			fields := append([]any(nil), matchFields...)
			term["matchFields"] = append(fields, map[string]any{
				"key":      "metadata.name",
				"operator": "In",
				"values":   []string{nodeName},
			})
			expanded = append(expanded, term)
		}
	}
	required["nodeSelectorTerms"] = expanded
}

func waitForHelperPodTerminal(ctx context.Context, r kubeRawRunner, namespace, podName string, timeout time.Duration) (string, error) {
	return waitForHelperPodPhase(ctx, r, namespace, podName, timeout, "Succeeded")
}

func waitForHelperPodPhase(ctx context.Context, r kubeRawRunner, namespace, podName string, timeout time.Duration, targetPhase string) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		out, err := r.Raw(waitCtx, []string{
			"get", "-n", namespace, "pod/" + podName,
			"-o", "jsonpath={.status.phase}",
		}, nil)
		if err == nil {
			phase := strings.TrimSpace(out)
			if phase == targetPhase {
				return phase, nil
			}
			if phase == "Failed" || phase == "Succeeded" {
				if phase == "Failed" {
					if diagnostic := helperPodEventDiagnostic(waitCtx, r, namespace, podName); diagnostic != "" {
						return phase, fmt.Errorf("helper pod failed: %s", diagnostic)
					}
				}
				if targetPhase != "Succeeded" {
					return phase, fmt.Errorf("helper pod terminated with phase=%s", phase)
				}
				return phase, nil
			}
		}
		select {
		case <-waitCtx.Done():
			if diagnostic := helperPodEventDiagnostic(ctx, r, namespace, podName); diagnostic != "" {
				return "", fmt.Errorf("%w; pod events: %s", waitCtx.Err(), diagnostic)
			}
			return "", waitCtx.Err()
		case <-ticker.C:
		}
	}
}

func waitForHelperJobPodRunningWithInterval(
	ctx context.Context,
	r kubeRawRunner,
	namespace, jobName string,
	timeout, pollInterval time.Duration,
) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	lastPodName := ""
	for {
		out, err := r.Raw(waitCtx, []string{
			"get", "pods", "-n", namespace,
			"-l", "job-name=" + jobName,
			"-o", "json",
		}, nil)
		if err == nil {
			var podList struct {
				Items []struct {
					Metadata struct {
						Name string `json:"name"`
					} `json:"metadata"`
					Status struct {
						Phase string `json:"phase"`
					} `json:"status"`
				} `json:"items"`
			}
			if jsonErr := json.Unmarshal([]byte(out), &podList); jsonErr == nil {
				for _, item := range podList.Items {
					if item.Metadata.Name != "" {
						lastPodName = item.Metadata.Name
					}
					phase := strings.TrimSpace(item.Status.Phase)
					if phase == "Running" && item.Metadata.Name != "" {
						return item.Metadata.Name, nil
					}
					if phase == "Failed" {
						if diagnostic := helperPodEventDiagnostic(waitCtx, r, namespace, item.Metadata.Name); diagnostic != "" {
							return "", fmt.Errorf("helper pod %s failed: %s", item.Metadata.Name, diagnostic)
						}
						return "", fmt.Errorf("helper pod %s terminated with phase=Failed", item.Metadata.Name)
					}
					if phase == "Succeeded" {
						return "", fmt.Errorf("helper pod %s terminated with phase=Succeeded", item.Metadata.Name)
					}
				}
			}
		}
		select {
		case <-waitCtx.Done():
			if lastPodName != "" {
				if diagnostic := helperPodEventDiagnostic(ctx, r, namespace, lastPodName); diagnostic != "" {
					return "", fmt.Errorf("%w; pod events: %s", waitCtx.Err(), diagnostic)
				}
			} else if diagnostic := helperObjectEventDiagnostic(ctx, r, namespace, "Job", jobName); diagnostic != "" {
				return "", fmt.Errorf("%w; job events: %s", waitCtx.Err(), diagnostic)
			}
			return "", waitCtx.Err()
		case <-ticker.C:
		}
	}
}

func helperPodEventDiagnostic(ctx context.Context, r kubeRawRunner, namespace, podName string) string {
	return helperObjectEventDiagnostic(ctx, r, namespace, "Pod", podName)
}

func helperObjectEventDiagnostic(ctx context.Context, r kubeRawRunner, namespace, kind, name string) string {
	out, err := r.Raw(ctx, []string{
		"get", "events", "-n", namespace,
		"--field-selector", "involvedObject.kind=" + kind + ",involvedObject.name=" + name,
		"-o", "json",
	}, nil)
	if err != nil || strings.TrimSpace(out) == "" {
		return ""
	}
	var events struct {
		Items []struct {
			Type    string `json:"type"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &events); err != nil {
		return ""
	}
	var diagnostics []string
	for _, event := range events.Items {
		if !strings.EqualFold(event.Type, "Warning") {
			continue
		}
		detail := strings.TrimSpace(event.Reason + ": " + event.Message)
		if detail == ":" {
			continue
		}
		diagnostics = append(diagnostics, detail)
	}
	return strings.Join(diagnostics, "; ")
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func sanitizePodName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "x"
	}
	return out
}
