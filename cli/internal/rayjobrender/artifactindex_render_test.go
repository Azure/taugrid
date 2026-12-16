// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package rayjobrender

import (
	"strings"
	"testing"

	"github.com/Azure/taugrid/core/workloadmeta"
)

func TestRenderEmitsArtifactIndexWhenCheckpointDeclared(t *testing.T) {
	out, err := Render(Options{
		Name:               "idx-ray",
		Namespace:          "ray",
		ScriptName:         "train.py",
		Script:             []byte("print('train')\n"),
		Workers:            1,
		DataPVC:            "training-data",
		CheckpointArtifact: "last.safetensors",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, "artifacts.json") {
		t.Fatalf("rendered RayJob does not write artifacts.json:\n%s", s)
	}
	if !strings.Contains(s, "last.safetensors") {
		t.Errorf("declared checkpoint name absent from render")
	}
	if strings.Index(s, "artifacts.json") < strings.Index(s, "python3") {
		t.Errorf("artifact index written before the training command")
	}
}

func TestRenderOmitsArtifactIndexWhenNoCheckpointDeclared(t *testing.T) {
	out, err := Render(Options{
		Name:       "idx-ray",
		Namespace:  "ray",
		ScriptName: "train.py",
		Script:     []byte("print('train')\n"),
		Workers:    1,
		DataPVC:    "training-data",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(string(out), "artifacts.json") {
		t.Fatalf("artifact index emitted without a declared checkpoint")
	}
}

func TestRenderAnnotatesDeclaredCheckpoint(t *testing.T) {
	out, err := Render(Options{
		Name:               "idx-ray",
		Namespace:          "ray",
		ScriptName:         "train.py",
		Script:             []byte("print('train')\n"),
		Workers:            1,
		DataPVC:            "training-data",
		CheckpointArtifact: "last.safetensors",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	want := workloadmeta.AnnotationCheckpointArtifact + ": last.safetensors"
	if !strings.Contains(string(out), want) {
		t.Errorf("rendered RayJob lacks %q:\n%s", want, out)
	}
	if strings.Contains(string(out), workloadmeta.AnnotationCheckpointDir) {
		t.Errorf("rendered RayJob unexpectedly carries %s when CheckpointRunDir is unset", workloadmeta.AnnotationCheckpointDir)
	}
}

func TestRenderUsesCheckpointRunDirWhenSet(t *testing.T) {
	runDir := "idx-ray-a1b2c3/20261216t080000z-0123456789abcdef01234567"
	out, err := Render(Options{
		Name:               "idx-ray-a1b2c3",
		Namespace:          "ray",
		ScriptName:         "train.py",
		Script:             []byte("print('train')\n"),
		Workers:            1,
		DataPVC:            "training-data",
		CheckpointArtifact: "last.safetensors",
		CheckpointRunDir:   runDir,
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, "TAU_ARTIFACT_RUN_DIR='"+runDir+"'") {
		t.Fatalf("rendered RayJob missing TAU_ARTIFACT_RUN_DIR:\n%s", s)
	}
	wantAnn := workloadmeta.AnnotationCheckpointDir + ": /data/checkpoints/finetunes/" + runDir
	if !strings.Contains(s, wantAnn) {
		t.Fatalf("rendered RayJob missing %q:\n%s", wantAnn, s)
	}
}

func TestRenderOmitsCheckpointAnnotationWhenNoneDeclared(t *testing.T) {
	out, err := Render(Options{
		Name:       "idx-ray",
		Namespace:  "ray",
		ScriptName: "train.py",
		Script:     []byte("print('train')\n"),
		Workers:    1,
		DataPVC:    "training-data",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(string(out), workloadmeta.AnnotationCheckpointArtifact) {
		t.Errorf("checkpoint annotation present without a declared checkpoint:\n%s", out)
	}
}
