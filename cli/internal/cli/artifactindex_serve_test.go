// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Azure/taugrid/cli/internal/artifactindex"
	"github.com/Azure/taugrid/core/workloadmeta"
)

func TestServeResolvesArtifactIndexWrittenByManagedWorkflow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes a POSIX shell script")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}

	root := t.TempDir()
	hot := filepath.Join(root, "hot")
	durable := filepath.Join(root, "durable")
	const run = "artifact-demo"
	const artifact = "last.safetensors"

	if err := os.MkdirAll(hot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hot, artifact), []byte("weights"), 0o644); err != nil {
		t.Fatal(err)
	}

	script := artifactindex.Script(artifactindex.Config{
		Artifact:     artifact,
		Run:          run,
		ResourceName: "tau-" + run,
		Namespace:    "research",
	})
	if script == "" {
		t.Fatal("artifactindex.Script returned empty; the producer half of this test is not running")
	}

	cmd := exec.Command("sh", "-eu")
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = append(os.Environ(),
		"TAU_CHECKPOINTS_DIR="+hot,
		"TAU_DURABLE_CHECKPOINTS_DIR="+durable,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("artifact index step failed: %v\n%s", err, out)
	}

	raw, err := os.ReadFile(filepath.Join(durable, "finetunes", run, "artifacts.json"))
	if err != nil {
		t.Fatalf("read artifacts.json: %v", err)
	}

	got, err := selectManagedWorkflowArtifact(raw, "")
	if err != nil {
		t.Fatalf("serve could not resolve the checkpoint it just trained: %v", err)
	}
	if got.Name != "checkpoint" {
		t.Errorf("Name = %q, want %q", got.Name, "checkpoint")
	}
	if got.ManifestPath != artifact {
		t.Errorf("ManifestPath = %q, want %q", got.ManifestPath, artifact)
	}
	wantDurable := filepath.Join(durable, "finetunes", run, "artifacts", artifact)
	if got.DurablePath != wantDurable {
		t.Errorf("DurablePath = %q, want %q", got.DurablePath, wantDurable)
	}
	if got.SizeBytes != int64(len("weights")) {
		t.Errorf("SizeBytes = %d, want %d", got.SizeBytes, len("weights"))
	}

	if _, err := selectManagedWorkflowArtifact(raw, "no-such-artifact"); err == nil {
		t.Error("expected an error for an unknown artifact name; the resolver is not discriminating")
	}
}

func TestServeResolvesGeneratedArtifactIndexAndRejectsAmbiguousNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes a POSIX shell script")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}

	root := t.TempDir()
	hot, durable := filepath.Join(root, "hot"), filepath.Join(root, "durable")
	const (
		run      = "puffer5-breakout-a1b2c3"
		gen1     = "20261217t100000z-0123456789abcdef01234567"
		gen2     = "20261217t110000z-fedcba9876543210fedcba98"
		artifact = "last.safetensors"
	)

	writeGen := func(gen, payload string) {
		t.Helper()
		if err := os.MkdirAll(hot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hot, artifact), []byte(payload), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-eu")
		cmd.Stdin = strings.NewReader(artifactindex.Script(artifactindex.Config{
			Artifact: artifact, Run: run, RunDir: run + "/" + gen, ResourceName: run, Namespace: "research",
		}))
		cmd.Env = append(os.Environ(), "TAU_CHECKPOINTS_DIR="+hot, "TAU_DURABLE_CHECKPOINTS_DIR="+durable)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("artifact index step (%s): %v\n%s", gen, err, out)
		}
	}
	toLocal := func(p string) string {
		return filepath.Join(durable, filepath.FromSlash(strings.TrimPrefix(p, "/data/checkpoints/")))
	}
	listIndexes := func(_ context.Context, dirPath string) ([]string, error) {
		localDir := toLocal(dirPath)
		if _, err := os.Stat(localDir); os.IsNotExist(err) {
			return nil, fmt.Errorf("result directory not found at %s on PVC blob-training", dirPath)
		}
		const marker = "TAU_PVC_LIST_COMPLETE:test-pod"
		out, err := exec.Command("sh", "-c", pvcArtifactIndexListScript(), "helper", localDir, marker, "0").CombinedOutput()
		if err != nil {
			t.Fatalf("pvcArtifactIndexListScript(%q): %v\n%s", localDir, err, out)
		}
		return decodePVCListLogs(localDir, "blob-training", marker, string(out))
	}
	readFile := func(_ context.Context, filePath string) ([]byte, error) {
		raw, err := os.ReadFile(toLocal(filePath))
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("result artifact not found at %s on PVC blob-training", filePath)
		}
		return raw, err
	}
	readerLookup := func(r *fakeRunResultReader) func(context.Context, string) (string, bool, error) {
		if r == nil {
			return nil
		}
		return func(ctx context.Context, name string) (string, bool, error) {
			return lookupWorkloadCheckpointRunDir(ctx, r, "research", name)
		}
	}
	annJSON := func(gen string) string {
		return `{"metadata":{"annotations":{"` + workloadmeta.AnnotationCheckpointDir + `":"/data/checkpoints/finetunes/` + run + `/` + gen + `"}}}`
	}

	writeGen(gen1, "weights-v1")
	raw, indexPath, err := resolveManagedWorkflowArtifactsWithDeps(context.Background(), run, "blob-training", nil, listIndexes, readFile)
	if err != nil || indexPath != "/data/checkpoints/finetunes/"+run+"/"+gen1+"/artifacts.json" {
		t.Fatalf("single gen resolve = (%q, %v)", indexPath, err)
	}
	if got, err := selectManagedWorkflowArtifact(raw, ""); err != nil || got.DurablePath != filepath.Join(durable, "finetunes", run, gen1, "artifacts", artifact) {
		t.Fatalf("select gen1 = (%+v, %v)", got, err)
	}

	writeGen(gen2, "weights-v2")
	for _, tc := range []struct {
		name         string
		ref          string
		reader       *fakeRunResultReader
		wantGen      string
		wantErrParts []string
	}{
		{name: "two generations ambiguous", ref: run, wantErrParts: []string{"ambiguous", run + "/" + gen1, run + "/" + gen2}},
		{name: "explicit generation", ref: run + "/" + gen2, wantGen: gen2},
		{name: "live workload disambiguates", ref: run, reader: &fakeRunResultReader{responses: map[string]string{"job": annJSON(gen2), "rayjob.ray.io": ""}}, wantGen: gen2},
		{name: "ambiguous Job and RayJob", ref: run, reader: &fakeRunResultReader{responses: map[string]string{"job": annJSON(gen1), "rayjob.ray.io": annJSON(gen2)}}, wantErrParts: []string{"both Job and RayJob exist"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, idx, err := resolveManagedWorkflowArtifactsWithDeps(context.Background(), tc.ref, "blob-training", readerLookup(tc.reader), listIndexes, readFile)
			if len(tc.wantErrParts) > 0 {
				if err == nil {
					t.Fatalf("expected error containing %v, got nil", tc.wantErrParts)
				}
				for _, part := range tc.wantErrParts {
					if !strings.Contains(err.Error(), part) {
						t.Fatalf("error %q missing %q", err.Error(), part)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if wantIdx := "/data/checkpoints/finetunes/" + run + "/" + tc.wantGen + "/artifacts.json"; idx != wantIdx {
				t.Fatalf("indexPath = %q, want %q", idx, wantIdx)
			}
			if got, err := selectManagedWorkflowArtifact(raw, ""); err != nil || got.DurablePath != filepath.Join(durable, "finetunes", run, tc.wantGen, "artifacts", artifact) {
				t.Fatalf("selected = (%+v, %v)", got, err)
			}
		})
	}
}

func TestSelectManagedWorkflowArtifactIndexPath(t *testing.T) {
	if got, err := selectManagedWorkflowArtifactIndexPath("fixed-run", "blob-training", []string{"artifacts.json", "artifacts/artifacts.json"}); err != nil || got != "/data/checkpoints/finetunes/fixed-run/artifacts.json" {
		t.Fatalf("fixed run = (%q, %v)", got, err)
	}
	if _, err := selectManagedWorkflowArtifactIndexPath("mixed-run", "blob-training", []string{"artifacts.json", "20261217t100000z-0123456789abcdef01234567/artifacts.json"}); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("mixed legacy+generated = %v, want ambiguity error", err)
	}
}
