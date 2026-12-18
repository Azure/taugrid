// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Azure/taugrid/cli/internal/artifactpublish"
	"github.com/Azure/taugrid/core/kube"
	"github.com/Azure/taugrid/core/workloadmeta"
)

type runResultRef struct {
	Path               string
	PVC                string
	Publication        string
	PublicationID      string
	CheckpointArtifact string
	StorageMounts      []mountedPVC
}

func cleanRelativeArtifact(artifact string) (string, error) {
	if strings.HasPrefix(artifact, "/") {
		return "", fmt.Errorf("--artifact must be relative, got %s", artifact)
	}
	clean := path.Clean(artifact)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("--artifact must stay under the result directory, got %s", artifact)
	}
	return clean, nil
}

func newRunGetCmd() *cobra.Command {
	var (
		connection   runLifecycleConnectionFlags
		artifact     string
		dest         string
		pathOverride string
		pvcOverride  string
		output       string
	)
	cmd := &cobra.Command{
		Use:   "get NAME",
		Short: "Fetch the result file or directory recorded by storage.output",
		Long: `Fetch artifacts a run Job wrote to its configured storage.output path.

Reads the ` + workloadmeta.AnnotationResultPath + ` and ` + workloadmeta.AnnotationResultPVC + ` annotations the
run recorded on the Job. If the path is a file, it's catted directly. If the
path is a directory, its recursive listing is printed; pass --artifact NAME to
fetch one file from it, or --dest PATH to save locally. Object-backed mounts
are allowed to settle before Tau accepts a zero-entry listing, so a populated
directory is not reported as empty during the BlobFuse mount-time list
suppression window.
Override the recorded path/pvc with --path/--pvc. For an externally submitted
or already deleted workload with no Tau result annotations, pass both flags.`,
		Example: `  tau run get swordfish-bench-001 -n ray
  tau run get swordfish-bench-001 -n ray --artifact profile/rank-0.summary.md
  tau run get swordfish-bench-001 -n ray --dest ./results
  tau run get my-job --path /data/my-job/results --pvc research-data --output json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			switch output {
			case "table", "json", "raw":
			default:
				return fmt.Errorf("--output must be one of: table, json, raw")
			}
			if dest != "" && output == "raw" {
				return fmt.Errorf("--dest cannot be combined with --output raw")
			}
			route, restore, err := connection.resolve(cmd)
			if err != nil {
				return err
			}
			defer restore()
			resolvedContext, ns := route.KubeContext, route.Namespace

			ref := runResultRef{}
			if pathOverride == "" || pvcOverride == "" {
				ref, err = runResultRefFor(cmd.Context(), resolvedContext, ns, name)
				if err != nil {
					return err
				}
			}
			recordedPVC := ref.PVC
			if pathOverride != "" {
				ref.Path = pathOverride
			}
			if pvcOverride != "" {
				ref.PVC = pvcOverride
			}
			if ref.Path == "" {
				return fmt.Errorf("run workload %s/%s has no %s; resubmit with storage.output, or pass both --path and --pvc for an external or deleted workload", ns, name, workloadmeta.AnnotationResultPath)
			}
			if ref.PVC == "" {
				return fmt.Errorf("run workload %s/%s has no %s; pass both --path and --pvc for an external or deleted workload", ns, name, workloadmeta.AnnotationResultPVC)
			}
			if artifact != "" {
				if _, err := cleanRelativeArtifact(artifact); err != nil {
					return err
				}
			}
			if ref.Publication == artifactpublish.ModeStaged && strings.TrimSpace(ref.PublicationID) == "" {
				return fmt.Errorf("staged artifact publication has no generation ID")
			}
			helperPath, err := resolveRunGetHelperPath(ref, recordedPVC, pathOverride, pvcOverride)
			if err != nil {
				return err
			}

			r := kube.New(resolvedContext)
			return runWithPVCStreamHelperJob(
				cmd.Context(), r, ns, "tau-get", name, ref.PVC, "tau-pvc-get",
				pvcStreamStartupTimeout, 1*time.Second,
				func(podName string) error {
					client := runGetPVCClient{
						probeType: func(ctx context.Context, targetPath string) (pvcObjectType, error) {
							return execProbePVCObjectType(ctx, resolvedContext, ns, podName, targetPath, ref.PVC)
						},
						fetchFile: func(ctx context.Context, filePath string) ([]byte, error) {
							return execFetchPVCFile(ctx, resolvedContext, ns, podName, ref.PVC, filePath)
						},
						streamFile: func(ctx context.Context, filePath, destPath string) (string, int64, error) {
							return execStreamPVCFileToDest(ctx, resolvedContext, ns, podName, ref.PVC, filePath, destPath)
						},
						listDir: func(ctx context.Context, dirPath string) ([]string, error) {
							return execListPVCDirectory(ctx, resolvedContext, ns, podName, ref.PVC, dirPath, true)
						},
						streamDir: func(ctx context.Context, dirPath, destPath string) (int, int64, error) {
							return execStreamPVCDirectoryToDest(ctx, resolvedContext, ns, podName, ref.PVC, dirPath, destPath)
						},
					}
					return executeRunGet(cmd.Context(), cmd, output, ref, helperPath, artifact, dest, client)
				},
			)
		},
	}
	connection.add(cmd)
	cmd.Flags().StringVar(&artifact, "artifact", "", "fetch this filename under the result directory")
	cmd.Flags().StringVar(&dest, "dest", "", "save the fetched file or directory to this local path")
	cmd.Flags().StringVar(&pathOverride, "path", "", "override the recorded result path")
	cmd.Flags().StringVar(&pvcOverride, "pvc", "", "override the recorded result PVC")
	cmd.Flags().StringVarP(&output, "output", "o", "table", "output format: table or raw (human-readable), or json (machine-readable)")
	return cmd
}

func resolveRunGetHelperPath(ref runResultRef, recordedPVC, pathOverride, pvcOverride string) (string, error) {
	if len(ref.StorageMounts) == 0 {
		return ref.Path, nil
	}
	if pvcOverride != "" && recordedPVC != "" && pvcOverride != recordedPVC {
		return ref.Path, nil
	}
	cleanPath := path.Clean(strings.TrimSpace(ref.Path))
	if !path.IsAbs(cleanPath) {
		return ref.Path, nil
	}
	match, ok := matchLongestPVCMount(cleanPath, ref.StorageMounts)
	if !ok {
		if pathOverride != "" || pvcOverride != "" {
			return ref.Path, nil
		}
		return "", fmt.Errorf("result path %q is not under any recorded PVC mount in %s", ref.Path, workloadmeta.AnnotationStorageMounts)
	}
	if match.pvc != ref.PVC {
		if pathOverride != "" || pvcOverride != "" {
			return ref.Path, nil
		}
		return "", fmt.Errorf("recorded result PVC %q conflicts with effective mount PVC %q at %q", ref.PVC, match.pvc, path.Clean(match.path))
	}
	translated, ok := translatePathToHelperMount(cleanPath, match.path)
	if !ok {
		return ref.Path, nil
	}
	return translated, nil
}

func runResultRefFor(ctx context.Context, kubeContext, namespace, name string) (runResultRef, error) {
	return runResultRefWithReader(ctx, kube.New(kubeContext), namespace, name)
}

type runResultReader interface {
	Raw(context.Context, []string, []byte) (string, error)
}

func runResultRefWithReader(ctx context.Context, reader runResultReader, namespace, name string) (runResultRef, error) {
	var failures []string
	type resolvedRef struct {
		resource string
		ref      runResultRef
	}
	var matches []resolvedRef
	for _, resource := range []string{"job", "rayjob.ray.io"} {
		out, err := reader.Raw(ctx, []string{"get", resource, name, "-n", namespace, "-o", "json", "--ignore-not-found"}, nil)
		if err != nil {
			if resource == "job" {
				return runResultRef{}, fmt.Errorf("get run Job %s/%s: %w", namespace, name, err)
			}
			if len(matches) == 1 && isUnknownResourceError(err) {
				continue
			}
			failures = append(failures, fmt.Sprintf("%s: %v", resource, err))
			return runResultRef{}, fmt.Errorf("resolve run workload %s/%s: %s", namespace, name, strings.Join(failures, "; "))
		}
		if strings.TrimSpace(out) == "" {
			failures = append(failures, resource+": not found")
			continue
		}
		ref, err := parseRunResultRef([]byte(out), resource)
		if err != nil {
			return runResultRef{}, err
		}
		matches = append(matches, resolvedRef{resource: resource, ref: ref})
	}
	if len(matches) == 1 {
		return matches[0].ref, nil
	}
	if len(matches) > 1 {
		return runResultRef{}, fmt.Errorf("run workload %s/%s is ambiguous: both Job and RayJob exist; delete or rename the stale resource", namespace, name)
	}
	return runResultRef{}, fmt.Errorf("get run workload %s/%s as Job or RayJob: %s; after workload deletion pass both --path and --pvc to read durable output", namespace, name, strings.Join(failures, "; "))
}

func parseRunResultRef(raw []byte, resource string) (runResultRef, error) {
	var obj struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return runResultRef{}, fmt.Errorf("parse run %s json: %w", resource, err)
	}
	mounts, err := parseRecordedMountedPVCs(obj.Metadata.Annotations[workloadmeta.AnnotationStorageMounts])
	if err != nil {
		return runResultRef{}, fmt.Errorf("parse %s annotation on %s: %w", workloadmeta.AnnotationStorageMounts, resource, err)
	}
	return runResultRef{
		Path:               obj.Metadata.Annotations[workloadmeta.AnnotationResultPath],
		PVC:                obj.Metadata.Annotations[workloadmeta.AnnotationResultPVC],
		Publication:        obj.Metadata.Annotations[workloadmeta.AnnotationArtifactPublication],
		PublicationID:      obj.Metadata.Annotations[workloadmeta.AnnotationArtifactPublicationID],
		CheckpointArtifact: obj.Metadata.Annotations[workloadmeta.AnnotationCheckpointArtifact],
		StorageMounts:      mounts,
	}, nil
}

type runGetPVCClient struct {
	probeType  func(ctx context.Context, targetPath string) (pvcObjectType, error)
	fetchFile  func(ctx context.Context, filePath string) ([]byte, error)
	streamFile func(ctx context.Context, filePath, dest string) (string, int64, error)
	listDir    func(ctx context.Context, dirPath string) ([]string, error)
	streamDir  func(ctx context.Context, dirPath, dest string) (int, int64, error)
}

func executeRunGet(
	ctx context.Context,
	cmd *cobra.Command,
	output string,
	ref runResultRef,
	helperPath string,
	artifact, dest string,
	client runGetPVCClient,
) error {
	var cleanArtifact string
	if artifact != "" {
		var err error
		cleanArtifact, err = cleanRelativeArtifact(artifact)
		if err != nil {
			return err
		}
	}

	displayPath := ref.Path
	if helperPath == "" {
		var err error
		helperPath, err = resolveRunGetHelperPath(ref, ref.PVC, "", "")
		if err != nil {
			return err
		}
	}
	if ref.Publication == artifactpublish.ModeStaged {
		if strings.TrimSpace(ref.PublicationID) == "" {
			return fmt.Errorf("staged artifact publication has no generation ID")
		}
		displayPath = path.Join(displayPath, artifactpublish.GenerationsDir, ref.PublicationID)
		helperPath = path.Join(helperPath, artifactpublish.GenerationsDir, ref.PublicationID)
		marker := path.Join(helperPath, artifactpublish.CompletionMarker)
		raw, err := client.fetchFile(ctx, marker)
		if err != nil {
			return fmt.Errorf("staged artifacts are not completely published: %w", err)
		}
		if strings.TrimSpace(string(raw)) != "complete "+ref.PublicationID {
			return fmt.Errorf("staged artifact publication marker %s is invalid", marker)
		}
	}

	resultType, err := client.probeType(ctx, helperPath)
	if err != nil {
		return err
	}

	targetDisplayPath := displayPath
	targetHelperPath := helperPath
	targetType := resultType
	if artifact != "" {
		switch resultType {
		case pvcObjectTypeDir:
			targetDisplayPath = path.Join(displayPath, cleanArtifact)
			targetHelperPath = path.Join(helperPath, cleanArtifact)
			targetType, err = client.probeType(ctx, targetHelperPath)
			if err != nil {
				return err
			}
		case pvcObjectTypeFile:
			return fmt.Errorf("--artifact %q requires a directory result path, but %s on PVC %s is a file", artifact, displayPath, ref.PVC)
		case pvcObjectTypeMissing:
			return fmt.Errorf("result directory not found at %s on PVC %s — has the run finished?", displayPath, ref.PVC)
		default:
			return fmt.Errorf("result path %s on PVC %s is neither a regular file nor a directory", displayPath, ref.PVC)
		}
	}

	switch targetType {
	case pvcObjectTypeFile:
		if dest != "" {
			savedPath, totalBytes, err := client.streamFile(ctx, targetHelperPath, dest)
			if err != nil {
				return err
			}
			return writeRunGetSaved(cmd, output, targetDisplayPath, ref.PVC, savedPath, 0, totalBytes, false)
		}
		raw, err := client.fetchFile(ctx, targetHelperPath)
		if err != nil {
			return err
		}
		return writeRunGet(cmd, output, raw, nil, targetDisplayPath, ref.PVC, "")
	case pvcObjectTypeDir:
		if dest != "" {
			fileCount, totalBytes, err := client.streamDir(ctx, targetHelperPath, dest)
			if err != nil {
				return err
			}
			return writeRunGetSaved(cmd, output, targetDisplayPath, ref.PVC, dest, fileCount, totalBytes, true)
		}
		entries, err := client.listDir(ctx, targetHelperPath)
		if err != nil {
			return err
		}
		checkpointArtifact := ref.CheckpointArtifact
		if artifact != "" {
			checkpointArtifact = ""
		}
		return writeRunGet(cmd, output, nil, entries, targetDisplayPath, ref.PVC, checkpointArtifact)
	case pvcObjectTypeMissing:
		return fmt.Errorf("result artifact not found at %s on PVC %s — has the run finished?", targetDisplayPath, ref.PVC)
	default:
		return fmt.Errorf("result artifact %s on PVC %s is neither a regular file nor a directory", targetDisplayPath, ref.PVC)
	}
}

func writeRunGet(cmd *cobra.Command, output string, raw []byte, entries []string, path, pvc, checkpointArtifact string) error {
	w := cmd.OutOrStdout()
	switch output {
	case "raw":
		if raw != nil {
			_, err := w.Write(raw)
			return err
		}
		for _, e := range entries {
			if _, err := fmt.Fprintln(w, e); err != nil {
				return err
			}
		}
		return nil
	case "json":
		if raw != nil {
			_, err := w.Write(raw)
			return err
		}
		out := map[string]any{
			"path":    path,
			"pvc":     pvc,
			"entries": entries,
		}
		buf, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		buf = append(buf, '\n')
		_, err = w.Write(buf)
		return err
	default:
		if raw != nil {
			fmt.Fprintf(w, "PATH: %s\nPVC:  %s\n---\n", path, pvc)
			_, err := w.Write(raw)
			if err != nil {
				return err
			}
			if len(raw) > 0 && raw[len(raw)-1] != '\n' {
				fmt.Fprintln(w)
			}
			return nil
		}
		fmt.Fprintf(w, "PATH: %s (directory)\nPVC:  %s\n", path, pvc)
		if len(entries) == 0 {
			fmt.Fprintln(w, "(empty)")
			if checkpointArtifact != "" {
				fmt.Fprintf(w, "storage.checkpoint %q was declared; the artifact index is written\n"+
					"outside this path and is what 'tau serve deploy --from-finetune' reads. If the\n"+
					"run log shows the artifact index step failing, the model is not resolvable by\n"+
					"run name.\n", checkpointArtifact)
			}
			return nil
		}
		fmt.Fprintln(w, "ENTRIES:")
		for _, e := range entries {
			fmt.Fprintf(w, "  %s\n", e)
		}
		fmt.Fprintf(w, "\nFetch one file with: tau run get <NAME> --artifact <NAME>\n")
		return nil
	}
}

func isWindowsReservedFilename(name string) bool {
	if strings.HasSuffix(name, " ") || strings.HasSuffix(name, ".") {
		return true
	}
	stem, _, _ := strings.Cut(name, ".")
	upper := strings.ToUpper(stem)
	switch upper {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(upper) == 4 && (strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT")) {
		d := upper[3]
		if d >= '1' && d <= '9' {
			return true
		}
	}
	return false
}

func validateSingleNativeFilename(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("unsafe destination filename %q", name)
	}
	if strings.ContainsAny(name, "/\\\x00") || (runtime.GOOS == "windows" && (strings.ContainsRune(name, ':') || isWindowsReservedFilename(name))) {
		return fmt.Errorf("unsafe destination filename %q", name)
	}
	if filepath.VolumeName(name) != "" || filepath.IsAbs(name) || !filepath.IsLocal(name) {
		return fmt.Errorf("unsafe destination filename %q", name)
	}
	if filepath.Base(name) != name || filepath.Dir(name) != "." {
		return fmt.Errorf("unsafe destination filename %q", name)
	}
	return nil
}

func validateExistingFileDestination(fi os.FileInfo, displayPath string) error {
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing symlink destination %s", displayPath)
	}
	if fi.IsDir() {
		return fmt.Errorf("refusing directory destination %s", displayPath)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("refusing non-regular destination %s", displayPath)
	}
	return nil
}

func resolveRunGetFileTarget(dest, remotePath string) (dir, name, displayPath string, err error) {
	if dest == "" {
		return "", "", "", fmt.Errorf("destination path is empty")
	}
	fi, err := os.Lstat(dest)
	if err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", "", "", fmt.Errorf("refusing symlink destination %s", dest)
		}
		if fi.IsDir() {
			base := path.Base(remotePath)
			if err := validateSingleNativeFilename(base); err != nil {
				return "", "", "", err
			}
			return filepath.Clean(dest), base, filepath.Join(dest, base), nil
		}
		if !fi.Mode().IsRegular() {
			return "", "", "", fmt.Errorf("refusing non-regular destination %s", dest)
		}
		cleanDest := filepath.Clean(dest)
		return filepath.Dir(cleanDest), filepath.Base(cleanDest), dest, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", "", "", err
	}
	cleanDest := filepath.Clean(dest)
	base := filepath.Base(cleanDest)
	if err := validateSingleNativeFilename(base); err != nil {
		return "", "", "", err
	}
	return filepath.Dir(cleanDest), base, dest, nil
}

func saveRunGetFile(cmd *cobra.Command, output, dest, remotePath, pvc string, raw []byte) error {
	dir, name, displayPath, err := resolveRunGetFileTarget(dest, remotePath)
	if err != nil {
		return err
	}
	if err := writeStagedFileInDir(dir, name, displayPath, 0o644, func(w io.Writer) error {
		_, err := w.Write(raw)
		return err
	}); err != nil {
		return err
	}
	return writeRunGetSaved(cmd, output, remotePath, pvc, displayPath, 0, int64(len(raw)), false)
}

func writeStagedFile(target string, mode os.FileMode, writeFn func(io.Writer) error) error {
	cleanTarget := filepath.Clean(target)
	base := filepath.Base(cleanTarget)
	if err := validateSingleNativeFilename(base); err != nil {
		return err
	}
	return writeStagedFileInDir(filepath.Dir(cleanTarget), base, target, mode, writeFn)
}

func writeStagedFileInDir(dir, name, displayPath string, mode os.FileMode, writeFn func(io.Writer) error) (err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, root.Close())
	}()
	return writeStagedFileInRoot(root, name, displayPath, mode, writeFn)
}

func writeStagedFileInRoot(root *os.Root, name, displayPath string, mode os.FileMode, writeFn func(io.Writer) error) error {
	if err := validateSingleNativeFilename(name); err != nil {
		return err
	}
	hasExisting := false
	var existingPerm os.FileMode
	if fi, err := root.Lstat(name); err == nil {
		if err := validateExistingFileDestination(fi, displayPath); err != nil {
			return err
		}
		hasExisting = true
		existingPerm = fi.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	openPerm := mode.Perm()
	narrowAfterWrite := false
	if hasExisting && runtime.GOOS != "windows" {
		effective := mode.Perm() & existingPerm
		if effective&0o200 == 0 {
			openPerm = effective | 0o200
			narrowAfterWrite = true
		} else {
			openPerm = effective
		}
	}

	tmp, tmpName, err := createTempFileInRoot(root, ".tau-get-", openPerm)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = root.Remove(tmpName)
		}
	}()

	writeErr := writeFn(tmp)
	var chmodErr error
	if writeErr == nil && narrowAfterWrite {
		if st, statErr := tmp.Stat(); statErr != nil {
			chmodErr = statErr
		} else {
			chmodErr = tmp.Chmod(st.Mode().Perm() & existingPerm)
		}
	}
	var syncErr error
	if writeErr == nil && chmodErr == nil {
		syncErr = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, chmodErr, syncErr, closeErr); err != nil {
		return err
	}
	if err := root.Rename(tmpName, name); err != nil {
		return err
	}
	committed = true
	return nil
}

func writeRunGetSaved(cmd *cobra.Command, output, remotePath, pvc, savedPath string, fileCount int, totalBytes int64, isDir bool) error {
	w := cmd.OutOrStdout()
	if output == "json" {
		out := map[string]any{"path": remotePath, "pvc": pvc, "dest": savedPath, "bytes": totalBytes}
		if isDir {
			out["files"] = fileCount
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	if isDir {
		_, err := fmt.Fprintf(w, "SAVED: %s (%d files, %d bytes)\n", savedPath, fileCount, totalBytes)
		return err
	}
	_, err := fmt.Fprintf(w, "SAVED: %s (%d bytes)\n", savedPath, totalBytes)
	return err
}
