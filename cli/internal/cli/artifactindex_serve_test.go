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

func runPVCArtifactIndexListScript(t *testing.T, dir string) []string {
	t.Helper()
	const marker = "TAU_PVC_LIST_COMPLETE:test-pod"
	cmd := exec.Command("sh", "-c", pvcArtifactIndexListScript(), "helper", dir, marker, "0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pvcArtifactIndexListScript(%q) failed: %v\n%s", dir, err, out)
	}
	entries, err := decodePVCListLogs(dir, "blob-training", marker, string(out))
	if err != nil {
		t.Fatalf("decodePVCListLogs: %v", err)
	}
	return entries
}

func TestServeResolvesGeneratedArtifactIndexAndRejectsAmbiguousNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes a POSIX shell script")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}

	root := t.TempDir()
	hot := filepath.Join(root, "hot")
	durable := filepath.Join(root, "durable")
	const (
		run      = "puffer5-breakout-a1b2c3"
		gen1     = "20261217t100000z-0123456789abcdef01234567"
		gen2     = "20261217t110000z-fedcba9876543210fedcba98"
		artifact = "last.safetensors"
	)

	writeGeneration := func(gen, payload string) {
		t.Helper()
		if err := os.MkdirAll(hot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hot, artifact), []byte(payload), 0o644); err != nil {
			t.Fatal(err)
		}
		script := artifactindex.Script(artifactindex.Config{
			Artifact:     artifact,
			Run:          run,
			RunDir:       run + "/" + gen,
			ResourceName: run,
			Namespace:    "research",
		})
		cmd := exec.Command("sh", "-eu")
		cmd.Stdin = strings.NewReader(script)
		cmd.Env = append(os.Environ(),
			"TAU_CHECKPOINTS_DIR="+hot,
			"TAU_DURABLE_CHECKPOINTS_DIR="+durable,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("artifact index step failed: %v\n%s", err, out)
		}
	}

	toLocalPath := func(pvcPath string) string {
		rel := strings.TrimPrefix(pvcPath, "/data/checkpoints/")
		return filepath.Join(durable, filepath.FromSlash(rel))
	}
	listIndexes := func(_ context.Context, dirPath string) ([]string, error) {
		localDir := toLocalPath(dirPath)
		if _, err := os.Stat(localDir); os.IsNotExist(err) {
			return nil, fmt.Errorf("result directory not found at %s on PVC blob-training — has the run finished?", dirPath)
		}
		return runPVCArtifactIndexListScript(t, localDir), nil
	}
	readFile := func(_ context.Context, filePath string) ([]byte, error) {
		raw, err := os.ReadFile(toLocalPath(filePath))
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("result artifact not found at %s on PVC blob-training — has the run finished?", filePath)
		}
		return raw, err
	}

	// First successful generated run on an empty PVC is resolvable by plain run name.
	writeGeneration(gen1, "weights-v1")
	raw, indexPath, err := resolveManagedWorkflowArtifactsWithDeps(
		context.Background(),
		run,
		"blob-training",
		nil,
		listIndexes,
		readFile,
	)
	if err != nil {
		t.Fatalf("resolve first generated run by name: %v", err)
	}
	if want := "/data/checkpoints/finetunes/" + run + "/" + gen1 + "/artifacts.json"; indexPath != want {
		t.Fatalf("indexPath = %q, want %q", indexPath, want)
	}
	got, err := selectManagedWorkflowArtifact(raw, "")
	if err != nil {
		t.Fatalf("selectManagedWorkflowArtifact: %v", err)
	}
	if got.DurablePath != filepath.Join(durable, "finetunes", run, gen1, "artifacts", artifact) {
		t.Fatalf("DurablePath = %q", got.DurablePath)
	}

	// Second generation under the same run name makes plain-name resolution ambiguous.
	writeGeneration(gen2, "weights-v2")
	_, _, err = resolveManagedWorkflowArtifactsWithDeps(
		context.Background(),
		run,
		"blob-training",
		nil,
		listIndexes,
		readFile,
	)
	if err == nil || !strings.Contains(err.Error(), "ambiguous") || !strings.Contains(err.Error(), run+"/"+gen1) || !strings.Contains(err.Error(), run+"/"+gen2) {
		t.Fatalf("expected ambiguity error listing both generations, got: %v", err)
	}

	// Passing an explicit <name>/<generation> disambiguates cleanly.
	raw, indexPath, err = resolveManagedWorkflowArtifactsWithDeps(
		context.Background(),
		run+"/"+gen2,
		"blob-training",
		nil,
		listIndexes,
		readFile,
	)
	if err != nil {
		t.Fatalf("resolve explicit generation: %v", err)
	}
	if want := "/data/checkpoints/finetunes/" + run + "/" + gen2 + "/artifacts.json"; indexPath != want {
		t.Fatalf("explicit indexPath = %q, want %q", indexPath, want)
	}
	got, err = selectManagedWorkflowArtifact(raw, "")
	if err != nil {
		t.Fatalf("selectManagedWorkflowArtifact(gen2): %v", err)
	}
	if got.DurablePath != filepath.Join(durable, "finetunes", run, gen2, "artifacts", artifact) {
		t.Fatalf("gen2 DurablePath = %q", got.DurablePath)
	}

	// A live workload recording checkpoint-dir resolves its exact generation even when an older generation remains on PVC.
	liveReader := &fakeRunResultReader{
		responses: map[string]string{
			"job":           `{"metadata":{"annotations":{"` + workloadmeta.AnnotationCheckpointDir + `":"/data/checkpoints/finetunes/` + run + `/` + gen2 + `"}}}`,
			"rayjob.ray.io": "",
		},
	}
	_, indexPath, err = resolveManagedWorkflowArtifactsWithDeps(
		context.Background(),
		run,
		"blob-training",
		func(ctx context.Context, name string) (string, bool, error) {
			return lookupWorkloadCheckpointRunDir(ctx, liveReader, "research", name)
		},
		listIndexes,
		readFile,
	)
	if err != nil {
		t.Fatalf("live workload resolution failed: %v", err)
	}
	if want := "/data/checkpoints/finetunes/" + run + "/" + gen2 + "/artifacts.json"; indexPath != want {
		t.Fatalf("live workload indexPath = %q, want %q", indexPath, want)
	}

	// Both Job and RayJob existing with the same name is rejected as ambiguous.
	ambiguousReader := &fakeRunResultReader{
		responses: map[string]string{
			"job":           `{"metadata":{"annotations":{"` + workloadmeta.AnnotationCheckpointDir + `":"/data/checkpoints/finetunes/` + run + `/` + gen1 + `"}}}`,
			"rayjob.ray.io": `{"metadata":{"annotations":{"` + workloadmeta.AnnotationCheckpointDir + `":"/data/checkpoints/finetunes/` + run + `/` + gen2 + `"}}}`,
		},
	}
	if _, _, err := resolveManagedWorkflowArtifactsWithDeps(
		context.Background(),
		run,
		"blob-training",
		func(ctx context.Context, name string) (string, bool, error) {
			return lookupWorkloadCheckpointRunDir(ctx, ambiguousReader, "research", name)
		},
		listIndexes,
		readFile,
	); err == nil || !strings.Contains(err.Error(), "both Job and RayJob exist") {
		t.Fatalf("expected ambiguous Job/RayJob error, got: %v", err)
	}
}

func TestSelectManagedWorkflowArtifactIndexPathIgnoresArtifactsSubdirAndRejectsMixedLegacyAndGenerated(t *testing.T) {
	got, err := selectManagedWorkflowArtifactIndexPath("fixed-run", "blob-training", []string{
		"artifacts.json",
		"artifacts/artifacts.json",
	})
	if err != nil {
		t.Fatalf("fixed run with artifacts/artifacts.json failed: %v", err)
	}
	if want := "/data/checkpoints/finetunes/fixed-run/artifacts.json"; got != want {
		t.Fatalf("index path = %q, want %q", got, want)
	}

	_, err = selectManagedWorkflowArtifactIndexPath("mixed-run", "blob-training", []string{
		"artifacts.json",
		"20261217t100000z-0123456789abcdef01234567/artifacts.json",
	})
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguity error for mixed legacy and generated index, got: %v", err)
	}
}
