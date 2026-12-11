// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/taugrid/cli/internal/jobrender"
)

func writeProjectFile(t *testing.T, root, rel, body string) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	return p
}

func projectRunOptions(script, workingDir string, excludes ...string) runDispatchOptions {
	return runDispatchOptions{
		runPayloadInput: runPayloadInput{
			script:     script,
			workingDir: localProjectWorkingDirectory(workingDir, excludes),
		},
	}
}

func TestBuildProjectArchiveDisabledByDefault(t *testing.T) {
	root := t.TempDir()
	script := writeProjectFile(t, root, "train.py", "print(1)\n")

	archive, name, err := buildProjectArchive(projectRunOptions(script, ""))
	if err != nil {
		t.Fatalf("buildProjectArchive: %v", err)
	}
	if archive != nil {
		t.Fatal("working_dir must stay opt-in so existing single-file configs render unchanged")
	}
	if name != "train.py" {
		t.Fatalf("script name = %q, want train.py", name)
	}
}

func TestBuildProjectArchivePackagesProjectAndRelativisesEntrypoint(t *testing.T) {
	root := t.TempDir()
	writeProjectFile(t, root, "helpers.py", "X = 1\n")
	script := writeProjectFile(t, root, "pipeline/train.py", "import helpers\n")

	archive, name, err := buildProjectArchive(projectRunOptions(script, root))
	if err != nil {
		t.Fatalf("buildProjectArchive: %v", err)
	}
	if len(archive) == 0 {
		t.Fatal("expected a project archive")
	}
	if name != "pipeline/train.py" {
		t.Fatalf("script name = %q, want pipeline/train.py", name)
	}
}

func TestBuildProjectArchiveRejectsEntrypointOutsideWorkingDir(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "project")
	writeProjectFile(t, root, "keep.py", "")
	script := writeProjectFile(t, base, "outside.py", "print(1)\n")

	_, _, err := buildProjectArchive(projectRunOptions(script, root))
	if err == nil {
		t.Fatal("want error: an entrypoint outside working_dir would never be shipped")
	}
	if !strings.Contains(err.Error(), "must live inside run.working_dir") {
		t.Fatalf("error should explain the packaging contract, got: %v", err)
	}
}

func TestBuildProjectArchiveHonoursExcludes(t *testing.T) {
	root := t.TempDir()
	script := writeProjectFile(t, root, "train.py", "print(1)\n")
	writeProjectFile(t, root, "data/blob.bin", strings.Repeat("a", 2048))

	withData, _, err := buildProjectArchive(projectRunOptions(script, root))
	if err != nil {
		t.Fatalf("buildProjectArchive: %v", err)
	}
	withoutData, _, err := buildProjectArchive(projectRunOptions(script, root, "data"))
	if err != nil {
		t.Fatalf("buildProjectArchive: %v", err)
	}
	if len(withoutData) >= len(withData) {
		t.Fatalf("excludes should shrink the archive: %d vs %d", len(withoutData), len(withData))
	}
}

func TestEntrypointImportGateSuppressedWhenWorkingDirSet(t *testing.T) {
	root := t.TempDir()
	writeProjectFile(t, root, "helpers.py", "X = 1\n")
	script := writeProjectFile(t, root, "train.py", "import helpers\nprint(helpers.X)\n")

	if err := checkEntrypointImports(projectRunOptions(script, "")); err == nil {
		t.Fatal("want submit-time failure for an unshipped sibling import")
	} else if !strings.Contains(err.Error(), "working_dir") {
		t.Fatalf("error should point at the working_dir remedy, got: %v", err)
	}

	if err := checkEntrypointImports(projectRunOptions(script, root)); err != nil {
		t.Fatalf("working_dir ships siblings; gate should pass: %v", err)
	}
}

func TestWorkingDirAcceptedForJobEngine(t *testing.T) {
	root := t.TempDir()
	script := writeProjectFile(t, root, "train.py", "print(1)\n")

	req, err := newRunJobRequest(projectRunOptions(script, root, "checkpoints"), "wd-job")
	if err != nil {
		t.Fatalf("expected engine: job to accept run.working_dir, got: %v", err)
	}
	if req.Options.projectWorkingDir != root {
		t.Fatalf("projectWorkingDir = %q, want %q", req.Options.projectWorkingDir, root)
	}
	if len(req.Options.workingDirExcludes) != 1 || req.Options.workingDirExcludes[0] != "checkpoints" {
		t.Fatalf("workingDirExcludes = %v, want [checkpoints]", req.Options.workingDirExcludes)
	}
}

func TestBuildJobSourceArchivePackagesTarGzAndHonoursExcludes(t *testing.T) {
	root := t.TempDir()
	writeProjectFile(t, root, "ocean/breakout/breakout.cu", "__global__ void k() {}\n")
	writeProjectFile(t, root, "config/breakout.ini", "lr=1e-3\n")
	writeProjectFile(t, root, "ocean/breakout/run.sh", "#!/bin/sh\necho hi\n")
	writeProjectFile(t, root, ".git/HEAD", "ref: refs/heads/main\n")
	writeProjectFile(t, root, "__pycache__/x.pyc", "junk")
	writeProjectFile(t, root, "checkpoints/ckpt.pt", strings.Repeat("z", 4096))

	req, err := newRunJobRequest(projectRunOptions("ocean/breakout/run.sh", root, "checkpoints"), "breakout-job")
	if err != nil {
		t.Fatalf("newRunJobRequest: %v", err)
	}
	archive, rel, err := buildJobSourceArchive(req.Options)
	if err != nil {
		t.Fatalf("buildJobSourceArchive: %v", err)
	}
	if rel != "ocean/breakout/run.sh" {
		t.Fatalf("rel = %q, want ocean/breakout/run.sh", rel)
	}
	gr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatalf("gzip open: %v", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	seen := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		seen[hdr.Name] = true
	}
	for _, want := range []string{"ocean/breakout/breakout.cu", "config/breakout.ini", "ocean/breakout/run.sh"} {
		if !seen[want] {
			t.Fatalf("archive missing %s; entries=%v", want, seen)
		}
	}
	for _, unwanted := range []string{".git/HEAD", "__pycache__/x.pyc", "checkpoints/ckpt.pt"} {
		if seen[unwanted] {
			t.Fatalf("archive leaked excluded entry %s; entries=%v", unwanted, seen)
		}
	}
}

func TestBuildJobSourceArchiveRejectsEntrypointOutsideAndExcluded(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "project")
	writeProjectFile(t, root, "keep.py", "print(1)\n")
	writeProjectFile(t, root, "config.ini", "lr=1\n")
	outside := writeProjectFile(t, base, "outside.py", "print(1)\n")

	req, err := newRunJobRequest(projectRunOptions(outside, root), "outside-job")
	if err != nil {
		t.Fatalf("newRunJobRequest: %v", err)
	}
	if _, _, err := buildJobSourceArchive(req.Options); err == nil || !strings.Contains(err.Error(), "must live inside run.working_dir") {
		t.Fatalf("expected outside working_dir error, got: %v", err)
	}

	reqExcluded, err := newRunJobRequest(projectRunOptions("keep.py", root, "*.py"), "excluded-job")
	if err != nil {
		t.Fatalf("newRunJobRequest: %v", err)
	}
	if _, _, err := buildJobSourceArchive(reqExcluded.Options); err == nil || !strings.Contains(err.Error(), "was excluded from run.working_dir") {
		t.Fatalf("expected excluded entrypoint error, got: %v", err)
	}
}

func TestBuildJobSourceArchiveRejectsOversizeCompressedPayload(t *testing.T) {
	root := t.TempDir()
	writeProjectFile(t, root, "train.py", "print(1)\n")
	rng := rand.New(rand.NewSource(42))
	blob := make([]byte, jobrender.MaxSourceArchiveBytes+65536)
	if _, err := rng.Read(blob); err != nil {
		t.Fatalf("rand read: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "weights.bin"), blob, 0o644); err != nil {
		t.Fatalf("write weights.bin: %v", err)
	}

	req, err := newRunJobRequest(projectRunOptions("train.py", root), "big-job")
	if err != nil {
		t.Fatalf("newRunJobRequest: %v", err)
	}
	_, _, err = buildJobSourceArchive(req.Options)
	if err == nil {
		t.Fatal("expected size cap rejection")
	}
	for _, want := range []string{"ConfigMap limit", "weights.bin", "run.working_dir_excludes", "run.source"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error missing %q: %v", want, err)
		}
	}
}

func TestJobEngineUnaffectedWhenWorkingDirUnset(t *testing.T) {
	root := t.TempDir()
	script := writeProjectFile(t, root, "train.py", "print(1)\n")

	if _, err := newRunJobRequest(projectRunOptions(script, ""), "plain-job"); err != nil {
		t.Fatalf("existing single-file job configs must keep working: %v", err)
	}
}

func TestEntrypointImportGateSearchesProjectRootNotJustEntrypointDir(t *testing.T) {
	root := t.TempDir()
	writeProjectFile(t, root, "helpers.py", "def build(): return 1\n")
	script := writeProjectFile(t, root, "pipeline/train.py", "from helpers import build\n")

	options := projectRunOptions(script, "")
	options.configDir = root
	err := checkEntrypointImports(options)
	if err == nil {
		t.Fatal("want submit-time failure: helpers.py is at the project root and is not shipped")
	}
	if !strings.Contains(err.Error(), "helpers.py") {
		t.Fatalf("error should name the unshipped file, got: %v", err)
	}
}
