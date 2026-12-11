// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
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
fetch one file from it, or pass --dest LOCAL_PATH to download the file or entire
directory to disk. Object-backed mounts are allowed to settle before Tau accepts
a zero-entry listing or archive, so a populated directory is not reported as empty
during the BlobFuse mount-time list suppression window.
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
			if cmd.Flags().Changed("dest") && strings.TrimSpace(dest) == "" {
				return fmt.Errorf("--dest must not be empty")
			}
			if dest != "" && output == "raw" {
				return fmt.Errorf("--dest cannot be combined with --output raw; use --output table or --output json")
			}

			resolvedContext, ns, restore, err := connection.resolve(cmd)
			if err != nil {
				return err
			}
			defer restore()

			ref := runResultRef{}
			if pathOverride == "" || pvcOverride == "" {
				ref, err = runResultRefFor(cmd.Context(), resolvedContext, ns, name)
				if err != nil {
					return err
				}
			}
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
			resultPath := ref.Path
			if ref.Publication == artifactpublish.ModeStaged {
				if strings.TrimSpace(ref.PublicationID) == "" {
					return fmt.Errorf("staged artifact publication has no generation ID")
				}
				resultPath = path.Join(ref.Path, artifactpublish.GenerationsDir, ref.PublicationID)
				marker := path.Join(resultPath, artifactpublish.CompletionMarker)
				raw, err := fetchPVCFile(cmd.Context(), resolvedContext, ns, name, ref.PVC, marker)
				if err != nil {
					return fmt.Errorf("staged artifacts are not completely published: %w", err)
				}
				if strings.TrimSpace(string(raw)) != "complete "+ref.PublicationID {
					return fmt.Errorf("staged artifact publication marker %s is invalid", marker)
				}
			}

			isDir := looksLikeDirectory(resultPath)
			if isDir && artifact != "" {
				cleanArtifact, err := cleanRelativeArtifact(artifact)
				if err != nil {
					return err
				}
				file := path.Join(resultPath, cleanArtifact)
				raw, err := fetchPVCFile(cmd.Context(), resolvedContext, ns, name, ref.PVC, file)
				if err != nil {
					return err
				}
				if dest != "" {
					savedPath, err := saveRunGetFile(dest, file, raw)
					if err != nil {
						return err
					}
					return writeRunGetFileSaved(cmd, output, file, ref.PVC, savedPath, int64(len(raw)))
				}
				return writeRunGet(cmd, output, raw, nil, file, ref.PVC, "")
			}
			if !isDir {
				raw, err := fetchPVCFile(cmd.Context(), resolvedContext, ns, name, ref.PVC, resultPath)
				if err != nil {
					return err
				}
				if dest != "" {
					savedPath, err := saveRunGetFile(dest, resultPath, raw)
					if err != nil {
						return err
					}
					return writeRunGetFileSaved(cmd, output, resultPath, ref.PVC, savedPath, int64(len(raw)))
				}
				return writeRunGet(cmd, output, raw, nil, resultPath, ref.PVC, "")
			}
			if dest != "" {
				archive, err := fetchPVCDirectoryArchive(cmd.Context(), resolvedContext, ns, name, ref.PVC, resultPath)
				if err != nil {
					return err
				}
				summary, err := extractRunGetArchive(archive, dest)
				if err != nil {
					return err
				}
				return writeRunGetDirSaved(cmd, output, resultPath, ref.PVC, summary)
			}
			entries, err := fetchPVCListRecursive(cmd.Context(), resolvedContext, ns, name, ref.PVC, resultPath)
			if err != nil {
				return err
			}
			return writeRunGet(cmd, output, nil, entries, resultPath, ref.PVC, ref.CheckpointArtifact)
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

var runResultRefFor = defaultRunResultRefFor

func defaultRunResultRefFor(ctx context.Context, kubeContext, namespace, name string) (runResultRef, error) {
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
	return runResultRef{
		Path:               obj.Metadata.Annotations[workloadmeta.AnnotationResultPath],
		PVC:                obj.Metadata.Annotations[workloadmeta.AnnotationResultPVC],
		Publication:        obj.Metadata.Annotations[workloadmeta.AnnotationArtifactPublication],
		PublicationID:      obj.Metadata.Annotations[workloadmeta.AnnotationArtifactPublicationID],
		CheckpointArtifact: obj.Metadata.Annotations[workloadmeta.AnnotationCheckpointArtifact],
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
		fmt.Fprintf(w, "Download directory with: tau run get <NAME> --dest <LOCAL_PATH>\n")
		return nil
	}
}

type runGetExtractSummary struct {
	Dest       string
	Files      int
	TotalBytes int64
}

func saveRunGetFile(dest, remotePath string, raw []byte) (string, error) {
	target := dest
	info, err := os.Stat(dest)
	if err == nil && info.IsDir() {
		base := path.Base(remotePath)
		if base == "" || base == "." || base == "/" {
			return "", fmt.Errorf("cannot determine filename from remote path %q", remotePath)
		}
		target = filepath.Join(dest, base)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("stat destination %s: %w", dest, err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", fmt.Errorf("create destination parent directory for %s: %w", target, err)
	}
	if err := os.WriteFile(target, raw, 0o644); err != nil {
		return "", fmt.Errorf("write destination file %s: %w", target, err)
	}
	return target, nil
}

func extractRunGetArchive(archive []byte, destDir string) (runGetExtractSummary, error) {
	if info, err := os.Stat(destDir); err == nil && !info.IsDir() {
		return runGetExtractSummary{}, fmt.Errorf("destination %s exists and is not a directory", destDir)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return runGetExtractSummary{}, fmt.Errorf("stat destination %s: %w", destDir, err)
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return runGetExtractSummary{}, fmt.Errorf("create destination directory %s: %w", destDir, err)
	}
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return runGetExtractSummary{}, fmt.Errorf("resolve destination directory %s: %w", destDir, err)
	}
	realDest, err := filepath.EvalSymlinks(absDest)
	if err != nil {
		return runGetExtractSummary{}, fmt.Errorf("resolve destination directory symlinks %s: %w", destDir, err)
	}

	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return runGetExtractSummary{}, fmt.Errorf("open gzip archive: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	summary := runGetExtractSummary{Dest: destDir}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return runGetExtractSummary{}, fmt.Errorf("read tar archive: %w", err)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeSymlink, tar.TypeLink:
			return runGetExtractSummary{}, fmt.Errorf("archive entry %q: symlinks and hardlinks are not allowed", hdr.Name)
		case tar.TypeDir, tar.TypeReg:
		default:
			return runGetExtractSummary{}, fmt.Errorf("archive entry %q: unsupported entry type %q", hdr.Name, string(hdr.Typeflag))
		}

		cleanRel, isRoot, err := validateTarEntryPath(hdr.Name)
		if err != nil {
			return runGetExtractSummary{}, err
		}
		if isRoot {
			if hdr.Typeflag != tar.TypeDir {
				return runGetExtractSummary{}, fmt.Errorf("archive entry %q: root entry must be a directory", hdr.Name)
			}
			continue
		}

		targetPath := filepath.Join(realDest, filepath.FromSlash(cleanRel))
		if !pathWithinRoot(realDest, targetPath) {
			return runGetExtractSummary{}, fmt.Errorf("archive entry %q: path escapes destination directory", hdr.Name)
		}

		if hdr.Typeflag == tar.TypeDir {
			if err := ensureExtractedDir(realDest, targetPath, hdr.Name); err != nil {
				return runGetExtractSummary{}, err
			}
			continue
		}

		if hdr.Size < 0 {
			return runGetExtractSummary{}, fmt.Errorf("archive entry %q: negative file size %d", hdr.Name, hdr.Size)
		}
		parentDir := filepath.Dir(targetPath)
		if err := ensureExtractedDir(realDest, parentDir, hdr.Name); err != nil {
			return runGetExtractSummary{}, err
		}
		if info, err := os.Lstat(targetPath); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return runGetExtractSummary{}, fmt.Errorf("archive entry %q: destination path is a symlink", hdr.Name)
			}
			if info.IsDir() {
				return runGetExtractSummary{}, fmt.Errorf("archive entry %q: destination path is an existing directory", hdr.Name)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return runGetExtractSummary{}, fmt.Errorf("stat extraction target %s: %w", targetPath, err)
		}

		mode := safeExtractedFileMode(hdr.Mode)
		written, err := writeExtractedFile(targetPath, mode, tr)
		if err != nil {
			return runGetExtractSummary{}, fmt.Errorf("extract %q: %w", hdr.Name, err)
		}
		summary.Files++
		summary.TotalBytes += written
	}

	if err := gz.Close(); err != nil {
		return runGetExtractSummary{}, fmt.Errorf("verify gzip archive: %w", err)
	}
	return summary, nil
}

func validateTarEntryPath(name string) (string, bool, error) {
	if name == "" || strings.ContainsRune(name, '\x00') {
		return "", false, fmt.Errorf("archive entry %q: invalid path", name)
	}
	if strings.Contains(name, "\\") {
		return "", false, fmt.Errorf("archive entry %q: path must not contain backslashes", name)
	}
	if strings.HasPrefix(name, "/") || filepath.IsAbs(name) || filepath.VolumeName(name) != "" {
		return "", false, fmt.Errorf("archive entry %q: absolute paths are not allowed", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return "", false, fmt.Errorf("archive entry %q: path traversal is not allowed", name)
		}
	}
	clean := path.Clean(name)
	if clean == "." {
		return "", true, nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", false, fmt.Errorf("archive entry %q: path traversal is not allowed", name)
	}
	return clean, false, nil
}

func pathWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func ensureExtractedDir(realDest, dirPath, entryName string) error {
	rel, err := filepath.Rel(realDest, dirPath)
	if err != nil || !pathWithinRoot(realDest, dirPath) {
		return fmt.Errorf("archive entry %q: path escapes destination directory", entryName)
	}
	if rel == "." {
		return nil
	}
	current := realDest
	for _, part := range strings.Split(rel, string(os.PathSeparator)) {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("archive entry %q: destination contains a symlink", entryName)
			}
			if !info.IsDir() {
				return fmt.Errorf("archive entry %q: destination path component is not a directory", entryName)
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("stat directory %s: %w", current, err)
		}
		if err := os.Mkdir(current, 0o755); err != nil {
			return fmt.Errorf("create directory %s: %w", current, err)
		}
	}
	return nil
}

func safeExtractedFileMode(headerMode int64) os.FileMode {
	if headerMode&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

func writeExtractedFile(targetPath string, mode os.FileMode, r io.Reader) (int64, error) {
	f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(f, r)
	closeErr := f.Close()
	if copyErr != nil {
		return n, copyErr
	}
	if closeErr != nil {
		return n, closeErr
	}
	return n, nil
}

func writeRunGetFileSaved(cmd *cobra.Command, output, remotePath, pvc, savedPath string, size int64) error {
	w := cmd.OutOrStdout()
	if output == "json" {
		out := map[string]any{
			"path":  remotePath,
			"pvc":   pvc,
			"dest":  savedPath,
			"bytes": size,
		}
		buf, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		buf = append(buf, '\n')
		_, err = w.Write(buf)
		return err
	}
	_, err := fmt.Fprintf(w, "PATH:  %s\nPVC:   %s\nSAVED: %s (%d bytes)\n", remotePath, pvc, savedPath, size)
	return err
}

func writeRunGetDirSaved(cmd *cobra.Command, output, remotePath, pvc string, summary runGetExtractSummary) error {
	w := cmd.OutOrStdout()
	if output == "json" {
		out := map[string]any{
			"path":  remotePath,
			"pvc":   pvc,
			"dest":  summary.Dest,
			"files": summary.Files,
			"bytes": summary.TotalBytes,
		}
		buf, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		buf = append(buf, '\n')
		_, err = w.Write(buf)
		return err
	}
	_, err := fmt.Fprintf(w, "PATH:  %s (directory)\nPVC:   %s\nSAVED: %s (%d files, %d bytes)\n", remotePath, pvc, summary.Dest, summary.Files, summary.TotalBytes)
	return err
}
