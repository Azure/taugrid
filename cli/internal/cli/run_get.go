// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strings"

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

type runGetHooks struct {
	lookupRef     func(ctx context.Context, kubeContext, namespace, name string) (runResultRef, error)
	fetchFile     func(ctx context.Context, kubeContext, namespace, name, pvc, filePath string) ([]byte, error)
	listRecursive func(ctx context.Context, kubeContext, namespace, name, pvc, dirPath string) ([]string, error)
}

func (h runGetHooks) ref(ctx context.Context, kubeContext, namespace, name string) (runResultRef, error) {
	if h.lookupRef != nil {
		return h.lookupRef(ctx, kubeContext, namespace, name)
	}
	return runResultRefFor(ctx, kubeContext, namespace, name)
}

func (h runGetHooks) file(ctx context.Context, kubeContext, namespace, name, pvc, filePath string) ([]byte, error) {
	if h.fetchFile != nil {
		return h.fetchFile(ctx, kubeContext, namespace, name, pvc, filePath)
	}
	return fetchPVCFile(ctx, kubeContext, namespace, name, pvc, filePath)
}

func (h runGetHooks) list(ctx context.Context, kubeContext, namespace, name, pvc, dirPath string) ([]string, error) {
	if h.listRecursive != nil {
		return h.listRecursive(ctx, kubeContext, namespace, name, pvc, dirPath)
	}
	return fetchPVCListRecursive(ctx, kubeContext, namespace, name, pvc, dirPath)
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
fetch one file from it. Object-backed mounts are allowed to settle before Tau
accepts a zero-entry listing, so a populated directory is not reported as empty
during the BlobFuse mount-time list suppression window.
Override the recorded path/pvc with --path/--pvc. For an externally submitted
or already deleted workload with no Tau result annotations, pass both flags.`,
		Example: `  tau run get swordfish-bench-001 -n ray
  tau run get swordfish-bench-001 -n ray --artifact profile/rank-0.summary.md
  tau run get my-job --path /data/my-job/results --pvc research-data --output json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			resolvedContext, ns, restore, err := connection.resolve(cmd)
			if err != nil {
				return err
			}
			defer restore()
			return executeRunGet(cmd, resolvedContext, ns, name, artifact, pathOverride, pvcOverride, output, runGetHooks{})
		},
	}
	connection.add(cmd)
	cmd.Flags().StringVar(&artifact, "artifact", "", "fetch this filename under the result directory")
	cmd.Flags().StringVar(&pathOverride, "path", "", "override the recorded result path")
	cmd.Flags().StringVar(&pvcOverride, "pvc", "", "override the recorded result PVC")
	cmd.Flags().StringVarP(&output, "output", "o", "table", "output format: table or raw (human-readable), or json (machine-readable)")
	return cmd
}

func executeRunGet(
	cmd *cobra.Command,
	resolvedContext, ns, name, artifact, pathOverride, pvcOverride, output string,
	hooks runGetHooks,
) error {
	switch output {
	case "table", "json", "raw":
	default:
		return fmt.Errorf("--output must be one of: table, json, raw")
	}

	ref := runResultRef{}
	var err error
	if pathOverride == "" || pvcOverride == "" {
		ref, err = hooks.ref(cmd.Context(), resolvedContext, ns, name)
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
	displayPath := ref.Path
	helperPath, err := resolveRunGetHelperPath(ref, recordedPVC, pathOverride, pvcOverride)
	if err != nil {
		return err
	}
	if ref.Publication == artifactpublish.ModeStaged {
		if strings.TrimSpace(ref.PublicationID) == "" {
			return fmt.Errorf("staged artifact publication has no generation ID")
		}
		displayPath = path.Join(displayPath, artifactpublish.GenerationsDir, ref.PublicationID)
		helperPath = path.Join(helperPath, artifactpublish.GenerationsDir, ref.PublicationID)
		marker := path.Join(helperPath, artifactpublish.CompletionMarker)
		raw, err := hooks.file(cmd.Context(), resolvedContext, ns, name, ref.PVC, marker)
		if err != nil {
			return fmt.Errorf("staged artifacts are not completely published: %w", err)
		}
		if strings.TrimSpace(string(raw)) != "complete "+ref.PublicationID {
			return fmt.Errorf("staged artifact publication marker %s is invalid", marker)
		}
	}

	isDir := looksLikeDirectory(displayPath)
	if isDir && artifact != "" {
		cleanArtifact, err := cleanRelativeArtifact(artifact)
		if err != nil {
			return err
		}
		displayFile := path.Join(displayPath, cleanArtifact)
		helperFile := path.Join(helperPath, cleanArtifact)
		raw, err := hooks.file(cmd.Context(), resolvedContext, ns, name, ref.PVC, helperFile)
		if err != nil {
			return err
		}
		return writeRunGet(cmd, output, raw, nil, displayFile, ref.PVC, "")
	}
	if !isDir {
		raw, err := hooks.file(cmd.Context(), resolvedContext, ns, name, ref.PVC, helperPath)
		if err != nil {
			return err
		}
		return writeRunGet(cmd, output, raw, nil, displayPath, ref.PVC, "")
	}
	entries, err := hooks.list(cmd.Context(), resolvedContext, ns, name, ref.PVC, helperPath)
	if err != nil {
		return err
	}
	return writeRunGet(cmd, output, nil, entries, displayPath, ref.PVC, ref.CheckpointArtifact)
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

func looksLikeDirectory(p string) bool {
	base := filepath.Base(filepath.Clean(p))
	if base == "" || base == "." || base == "/" {
		return true
	}
	if strings.HasSuffix(p, "/") {
		return true
	}
	return filepath.Ext(base) == ""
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
