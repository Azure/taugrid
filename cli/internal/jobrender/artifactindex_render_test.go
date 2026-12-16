// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package jobrender

import (
	"strings"
	"testing"

	"github.com/Azure/taugrid/core/workloadmeta"
)

func TestRenderEmitsArtifactIndexWhenCheckpointDeclared(t *testing.T) {
	out, err := Render(trainProfile(), Options{
		Name:               "idx-job",
		Namespace:          "ray",
		Command:            []string{"python", "train.py"},
		PVCMount:           "blob-training",
		CheckpointArtifact: "last.safetensors",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, "artifacts.json") {
		t.Fatalf("rendered Job does not write artifacts.json:\n%s", s)
	}
	if !strings.Contains(s, "last.safetensors") {
		t.Errorf("declared checkpoint name absent from render")
	}
	setE := strings.Index(s, "set -e")
	dollarAt := strings.Index(s, `"$@"`)
	idx := strings.Index(s, "artifacts.json")
	if setE < 0 || dollarAt < 0 {
		t.Fatalf("expected a `set -e` + `\"$@\"` wrap, got:\n%s", s)
	}
	if !(setE < dollarAt && dollarAt < idx) {
		t.Errorf("wrap order wrong: set -e=%d, \"$@\"=%d, index=%d", setE, dollarAt, idx)
	}
	parseYAML(t, out)
}

func TestRenderOmitsArtifactIndexWhenNoCheckpointDeclared(t *testing.T) {
	out, err := Render(trainProfile(), Options{
		Name:      "idx-job",
		Namespace: "ray",
		Command:   []string{"python", "train.py"},
		PVCMount:  "blob-training",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(string(out), "artifacts.json") {
		t.Fatalf("artifact index emitted without a declared checkpoint")
	}
}

func TestRenderAnnotatesDeclaredCheckpoint(t *testing.T) {
	out, err := Render(trainProfile(), Options{
		Name:               "idx-job",
		Namespace:          "ray",
		Command:            []string{"python", "train.py"},
		PVCMount:           "blob-training",
		CheckpointArtifact: "last.safetensors",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if got := jobAnnotation(t, out, workloadmeta.AnnotationCheckpointArtifact); got != "last.safetensors" {
		t.Errorf("%s = %q, want %q", workloadmeta.AnnotationCheckpointArtifact, got, "last.safetensors")
	}
	if got := jobAnnotation(t, out, workloadmeta.AnnotationCheckpointDir); got != "" {
		t.Errorf("%s = %q, want empty when CheckpointRunDir is unset", workloadmeta.AnnotationCheckpointDir, got)
	}
}

func TestRenderUsesCheckpointRunDirWhenSet(t *testing.T) {
	runDir := "idx-job-a1b2c3/20261216t080000z-0123456789abcdef01234567"
	out, err := Render(trainProfile(), Options{
		Name:               "idx-job-a1b2c3",
		Namespace:          "ray",
		Command:            []string{"python", "train.py"},
		PVCMount:           "blob-training",
		CheckpointArtifact: "last.safetensors",
		CheckpointRunDir:   runDir,
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, "TAU_ARTIFACT_RUN_DIR='"+runDir+"'") {
		t.Fatalf("rendered Job missing TAU_ARTIFACT_RUN_DIR:\n%s", s)
	}
	wantDir := "/data/checkpoints/finetunes/" + runDir
	if got := jobAnnotation(t, out, workloadmeta.AnnotationCheckpointDir); got != wantDir {
		t.Fatalf("%s = %q, want %q", workloadmeta.AnnotationCheckpointDir, got, wantDir)
	}
	parseYAML(t, out)
}

func TestRenderOmitsCheckpointAnnotationWhenNoneDeclared(t *testing.T) {
	out, err := Render(trainProfile(), Options{
		Name:      "idx-job",
		Namespace: "ray",
		Command:   []string{"python", "train.py"},
		PVCMount:  "blob-training",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(string(out), workloadmeta.AnnotationCheckpointArtifact) {
		t.Errorf("checkpoint annotation present without a declared checkpoint:\n%s", out)
	}
}

func TestRenderDoesNotLeakCheckpointAnnotationIntoCallerOptions(t *testing.T) {
	shared := map[string]string{workloadmeta.AnnotationTauCommand: "tau run"}
	base := Options{
		Namespace:   "ray",
		Command:     []string{"python", "train.py"},
		PVCMount:    "blob-training",
		Annotations: shared,
	}

	withCheckpoint := base
	withCheckpoint.Name = "first"
	withCheckpoint.CheckpointArtifact = "last.safetensors"
	if _, err := Render(trainProfile(), withCheckpoint); err != nil {
		t.Fatalf("render with checkpoint: %v", err)
	}
	if got, ok := shared[workloadmeta.AnnotationCheckpointArtifact]; ok {
		t.Errorf("Render wrote %s=%q into the caller's map", workloadmeta.AnnotationCheckpointArtifact, got)
	}

	withoutCheckpoint := base
	withoutCheckpoint.Name = "second"
	out, err := Render(trainProfile(), withoutCheckpoint)
	if err != nil {
		t.Fatalf("render without checkpoint: %v", err)
	}
	if got := jobAnnotation(t, out, workloadmeta.AnnotationCheckpointArtifact); got != "" {
		t.Errorf("second render carries %s=%q from the first render", workloadmeta.AnnotationCheckpointArtifact, got)
	}
}

func jobAnnotation(t *testing.T, manifest []byte, key string) string {
	t.Helper()
	metadata, _ := parseYAML(t, manifest)["metadata"].(map[string]any)
	annotations, _ := metadata["annotations"].(map[string]any)
	value, _ := annotations[key].(string)
	return value
}
