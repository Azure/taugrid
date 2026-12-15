// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/Azure/taugrid/core/workloadmeta"
)

type fakeRunResultReader struct {
	responses map[string]string
	errors    map[string]error
	calls     []string
}

func (f *fakeRunResultReader) Raw(_ context.Context, args []string, _ []byte) (string, error) {
	resource := args[1]
	f.calls = append(f.calls, resource)
	if err := f.errors[resource]; err != nil {
		return "", err
	}
	return f.responses[resource], nil
}

func TestLooksLikeDirectoryHeuristic(t *testing.T) {
	cases := map[string]bool{
		"/data/j1/results":         true,
		"/data/j1/results/":        true,
		"/data/j1/profile.ncu-rep": false,
		"/data/j1/metrics.json":    false,
	}
	for path, wantDirectory := range cases {
		if got := looksLikeDirectory(path); got != wantDirectory {
			t.Errorf("looksLikeDirectory(%q)=%v, want %v", path, got, wantDirectory)
		}
	}
}

func TestDecodePVCFileLogsPreservesBinaryArtifacts(t *testing.T) {
	want := []byte{0x00, 0x01, 0x02, 0x0a, 0xff, 0xfe, 'S', 'Q', 'L', 'i', 't', 'e'}
	encoded := base64.StdEncoding.EncodeToString(want)
	wrapped := pvcHelperGetBeginMarker + " " + strconv.Itoa(len(want)) + "\n" +
		encoded[:8] + "\n" + encoded[8:] + "\n" +
		pvcHelperGetEndMarker + "\n"
	got, err := decodePVCFileLogs("/data/run/profile/rank-0.sqlite", "training-nfs", wrapped)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, want) {
		t.Fatalf("decoded bytes=%v want %v", got, want)
	}
}

func TestDecodePVCFileLogsRejectsRotatedOrTruncatedLogs(t *testing.T) {
	full := bytes.Repeat([]byte("0123456789abcdef"), 8)
	encoded := base64.StdEncoding.EncodeToString(full)
	line1 := encoded[:64]
	line2 := encoded[64:128]
	line3 := encoded[128:]

	rotatedOnLineBoundary := line2 + "\n" + line3 + "\n" + pvcHelperGetEndMarker + "\n"
	if _, err := decodePVCFileLogs("/data/run/ckpt.bin", "blob-training", rotatedOnLineBoundary); err == nil {
		t.Fatal("expected error for log rotated on a complete base64 line boundary")
	}

	missingEnd := pvcHelperGetBeginMarker + " " + strconv.Itoa(len(full)) + "\n" + line1 + "\n" + line2 + "\n" + line3 + "\n"
	if _, err := decodePVCFileLogs("/data/run/ckpt.bin", "blob-training", missingEnd); err == nil {
		t.Fatal("expected error for log missing its end marker")
	}

	droppedMiddleLine := pvcHelperGetBeginMarker + " " + strconv.Itoa(len(full)) + "\n" + line1 + "\n" + line3 + "\n" + pvcHelperGetEndMarker + "\n"
	if _, err := decodePVCFileLogs("/data/run/ckpt.bin", "blob-training", droppedMiddleLine); err == nil || !strings.Contains(err.Error(), "decoded") {
		t.Fatalf("expected byte-count mismatch error for dropped line, got: %v", err)
	}

	emptyFramed := pvcHelperGetBeginMarker + " 0\n\n" + pvcHelperGetEndMarker + "\n"
	gotEmpty, err := decodePVCFileLogs("/data/run/empty.bin", "blob-training", emptyFramed)
	if err != nil {
		t.Fatalf("empty framed artifact error: %v", err)
	}
	if len(gotEmpty) != 0 {
		t.Fatalf("empty framed bytes = %v, want empty", gotEmpty)
	}
}

func TestRunGetReportsSettledEmptyListingAndPreservesKnownArtifactRead(t *testing.T) {
	const (
		resultPath = "/data/tau-workspaces/default/chaos-horizon/w128"
		pvcName    = "blob-training"
	)

	listCmd := &cobra.Command{}
	var listOut, listErr bytes.Buffer
	listCmd.SetOut(&listOut)
	listCmd.SetErr(&listErr)
	if err := writeRunGet(listCmd, "table", nil, nil, resultPath, pvcName, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listOut.String(), "(empty)") {
		t.Fatalf("listing output = %q", listOut.String())
	}
	if listErr.Len() != 0 {
		t.Fatalf("settled empty listing warning = %q", listErr.String())
	}

	artifact := []byte(`{"width":128,"onestep_rmse":0.00016553813475184143}`)
	artifactCmd := &cobra.Command{}
	var artifactOut, artifactErr bytes.Buffer
	artifactCmd.SetOut(&artifactOut)
	artifactCmd.SetErr(&artifactErr)
	if err := writeRunGet(
		artifactCmd,
		"raw",
		artifact,
		nil,
		resultPath+"/evidence_w128.json",
		pvcName,
		"",
	); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(artifactOut.Bytes(), artifact) {
		t.Fatalf("artifact output = %q, want %q", artifactOut.Bytes(), artifact)
	}
	if artifactErr.Len() != 0 {
		t.Fatalf("artifact warning = %q", artifactErr.String())
	}
}

func TestRunGetJSONRepresentsSettledEmptyDirectory(t *testing.T) {
	cmd := &cobra.Command{}
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)

	if err := writeRunGet(cmd, "json", nil, nil, "/data/results", "blob-training", ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"entries": null`) {
		t.Fatalf("JSON output does not carry an empty entry set:\n%s", out.String())
	}
	if errOut.Len() != 0 {
		t.Fatalf("settled empty listing warning = %q", errOut.String())
	}
}

func TestRunResultRefFallsBackFromJobToRayJob(t *testing.T) {
	reader := &fakeRunResultReader{
		responses: map[string]string{
			"job":           "",
			"rayjob.ray.io": `{"metadata":{"annotations":{"` + workloadmeta.AnnotationResultPath + `":"/data/research-workspace/runs/modernbert-ray","` + workloadmeta.AnnotationResultPVC + `":"research-workspace","` + workloadmeta.AnnotationArtifactPublication + `":"staged","` + workloadmeta.AnnotationArtifactPublicationID + `":"publication-1"}}}`,
		},
	}
	ref, err := runResultRefWithReader(context.Background(), reader, "research-workspace", "modernbert-ray")
	if err != nil {
		t.Fatal(err)
	}
	if ref.Path != "/data/research-workspace/runs/modernbert-ray" || ref.PVC != "research-workspace" {
		t.Fatalf("RayJob result ref = %+v", ref)
	}
	if ref.Publication != "staged" {
		t.Fatalf("RayJob publication = %q", ref.Publication)
	}
	if ref.PublicationID != "publication-1" {
		t.Fatalf("RayJob publication ID = %q", ref.PublicationID)
	}
	if strings.Join(reader.calls, ",") != "job,rayjob.ray.io" {
		t.Fatalf("lookup order = %v", reader.calls)
	}
}

func TestRunResultRefExplainsPostDeletionOverrideContract(t *testing.T) {
	reader := &fakeRunResultReader{
		responses: map[string]string{
			"job":           "",
			"rayjob.ray.io": "",
		},
	}

	_, err := runResultRefWithReader(context.Background(), reader, "research-workspace", "deleted-ray")
	if err == nil || !strings.Contains(err.Error(), "pass both --path and --pvc") {
		t.Fatalf("post-deletion error = %v", err)
	}
}

func TestRunResultRefDoesNotMaskJobAuthorizationFailure(t *testing.T) {
	reader := &fakeRunResultReader{
		errors: map[string]error{
			"job": errors.New("jobs.batch is forbidden: user cannot get resource"),
		},
		responses: map[string]string{
			"rayjob.ray.io": `{"metadata":{"annotations":{"` + workloadmeta.AnnotationResultPath + `":"/data/wrong","` + workloadmeta.AnnotationResultPVC + `":"wrong"}}}`,
		},
	}
	_, err := runResultRefWithReader(context.Background(), reader, "research-workspace", "same-name")
	if err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("authorization error = %v", err)
	}
	if strings.Join(reader.calls, ",") != "job" {
		t.Fatalf("authorization failure should not fall back to RayJob: calls=%v", reader.calls)
	}
}

func TestRunResultRefRejectsCrossKindNameAmbiguity(t *testing.T) {
	reader := &fakeRunResultReader{responses: map[string]string{
		"job":           `{"metadata":{"annotations":{"` + workloadmeta.AnnotationResultPath + `":"/data/job","` + workloadmeta.AnnotationResultPVC + `":"job-pvc"}}}`,
		"rayjob.ray.io": `{"metadata":{"annotations":{"` + workloadmeta.AnnotationResultPath + `":"/data/ray","` + workloadmeta.AnnotationResultPVC + `":"ray-pvc"}}}`,
	}}
	_, err := runResultRefWithReader(context.Background(), reader, "research-workspace", "same-name")
	if err == nil || !strings.Contains(err.Error(), "both Job and RayJob exist") {
		t.Fatalf("ambiguity error = %v", err)
	}
}

func TestRunResultRefCarriesDeclaredCheckpoint(t *testing.T) {
	reader := &fakeRunResultReader{
		responses: map[string]string{
			"job": `{"metadata":{"annotations":{"` + workloadmeta.AnnotationResultPath + `":"/data/runs/demo","` +
				workloadmeta.AnnotationResultPVC + `":"blob-training","` +
				workloadmeta.AnnotationCheckpointArtifact + `":"last.safetensors"}}}`,
			"rayjob.ray.io": "",
		},
	}
	ref, err := runResultRefWithReader(context.Background(), reader, "demo", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if ref.CheckpointArtifact != "last.safetensors" {
		t.Fatalf("CheckpointArtifact = %q, want %q", ref.CheckpointArtifact, "last.safetensors")
	}
}

func TestRunGetExplainsDeclaredButMissingCheckpoint(t *testing.T) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	if err := writeRunGet(cmd, "table", nil, nil, "/data/runs/demo", "blob-training", "last.safetensors"); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"last.safetensors", "storage.checkpoint", "artifact index", "--from-finetune"} {
		if !strings.Contains(got, want) {
			t.Errorf("output does not mention %q; got:\n%s", want, got)
		}
	}
	for _, banned := range []string{"no artifact index was written"} {
		if strings.Contains(got, banned) {
			t.Errorf("output asserts %q, which an empty listing does not establish:\n%s", banned, got)
		}
	}
}

func TestRunGetKeepsPlainEmptyWhenNoCheckpointDeclared(t *testing.T) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	if err := writeRunGet(cmd, "table", nil, nil, "/data/runs/demo", "blob-training", ""); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "(empty)") {
		t.Errorf("expected the settled empty listing, got:\n%s", got)
	}
	if strings.Contains(got, "storage.checkpoint") {
		t.Errorf("checkpoint diagnostic shown for a run that declared none:\n%s", got)
	}
}

func TestRunGetStaysQuietWhenArtifactsPresent(t *testing.T) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	if err := writeRunGet(cmd, "table", nil, []string{"last.safetensors"}, "/data/runs/demo", "blob-training", "last.safetensors"); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Contains(got, "storage.checkpoint") {
		t.Errorf("missing-checkpoint diagnostic shown for a run with artifacts:\n%s", got)
	}
}

func TestRunGetRejectsDestWithRawOutput(t *testing.T) {
	cmd := newRunGetCmd()
	cmd.SetArgs([]string{"demo-run", "--dest", t.TempDir(), "--output", "raw"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--dest cannot be combined with --output raw") {
		t.Fatalf("error = %v", err)
	}
}

func TestSaveRunGetFileWritesFileAndDirectoryDest(t *testing.T) {
	payload := []byte{0x00, 0x01, 'a', 'b'}

	fileDest := filepath.Join(t.TempDir(), "nested", "out.bin")
	cmd := &cobra.Command{}
	var tableOut bytes.Buffer
	cmd.SetOut(&tableOut)
	if err := saveRunGetFile(cmd, "table", fileDest, "/data/runs/demo/metrics.bin", "blob-training", payload); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(fileDest); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("saved file = %v, err=%v", got, err)
	}
	wantTable := "SAVED: " + fileDest + " (4 bytes)\n"
	if tableOut.String() != wantTable {
		t.Fatalf("table output = %q, want %q", tableOut.String(), wantTable)
	}

	dirDest := t.TempDir()
	jsonCmd := &cobra.Command{}
	var jsonOut bytes.Buffer
	jsonCmd.SetOut(&jsonOut)
	if err := saveRunGetFile(jsonCmd, "json", dirDest, "/data/runs/demo/metrics.bin", "blob-training", payload); err != nil {
		t.Fatal(err)
	}
	wantPath := filepath.Join(dirDest, "metrics.bin")
	if got, err := os.ReadFile(wantPath); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("saved dir file = %v, err=%v", got, err)
	}
	var summary map[string]any
	if err := json.Unmarshal(jsonOut.Bytes(), &summary); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, jsonOut.String())
	}
	if summary["dest"] != wantPath || summary["bytes"] != float64(4) || summary["pvc"] != "blob-training" {
		t.Fatalf("json summary = %#v", summary)
	}

	if runtime.GOOS != "windows" {
		symDest := filepath.Join(t.TempDir(), "link.bin")
		if err := os.Symlink(fileDest, symDest); err != nil {
			t.Fatal(err)
		}
		if err := saveRunGetFile(cmd, "table", symDest, "/data/runs/demo/metrics.bin", "blob-training", payload); err == nil {
			t.Fatal("expected symlink destination rejection")
		}
	}
}

func TestWriteRunGetSavedDirectorySummary(t *testing.T) {
	cmd := &cobra.Command{}
	var tableOut bytes.Buffer
	cmd.SetOut(&tableOut)
	if err := writeRunGetSaved(cmd, "table", "/data/runs/demo", "blob-training", "./results", 3, 42, true); err != nil {
		t.Fatal(err)
	}
	if tableOut.String() != "SAVED: ./results (3 files, 42 bytes)\n" {
		t.Fatalf("table output = %q", tableOut.String())
	}

	jsonCmd := &cobra.Command{}
	var jsonOut bytes.Buffer
	jsonCmd.SetOut(&jsonOut)
	if err := writeRunGetSaved(jsonCmd, "json", "/data/runs/demo", "blob-training", "./results", 3, 42, true); err != nil {
		t.Fatal(err)
	}
	var summary map[string]any
	if err := json.Unmarshal(jsonOut.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if summary["dest"] != "./results" || summary["files"] != float64(3) || summary["bytes"] != float64(42) {
		t.Fatalf("json summary = %#v", summary)
	}
}

func TestWriteStagedFilePreservesExistingFileOnWriteFailure(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "checkpoint.bin")
	if err := os.WriteFile(target, []byte("last-good-checkpoint"), 0o644); err != nil {
		t.Fatal(err)
	}

	writeErr := writeStagedFile(target, 0o644, func(w io.Writer) error {
		if _, err := w.Write([]byte("partial-corrupt")); err != nil {
			return err
		}
		return errors.New("simulated disk full")
	})
	if writeErr == nil || !strings.Contains(writeErr.Error(), "simulated disk full") {
		t.Fatalf("writeStagedFile error = %v, want simulated disk full", writeErr)
	}

	got, err := os.ReadFile(target)
	if err != nil || string(got) != "last-good-checkpoint" {
		t.Fatalf("existing checkpoint was modified: %q err=%v", got, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "checkpoint.bin" {
		t.Fatalf("leftover temp files in dir: %v", entries)
	}
}
