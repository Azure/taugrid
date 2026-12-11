// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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
	wrapped := encoded[:8] + "\n" + encoded[8:] + "\n"
	got, err := decodePVCFileLogs("/data/run/profile/rank-0.sqlite", "training-nfs", wrapped)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, want) {
		t.Fatalf("decoded bytes=%v want %v", got, want)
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

type tarTestEntry struct {
	name     string
	typeflag byte
	body     string
	linkname string
	mode     int64
}

func buildTestTarGz(t *testing.T, entries []tarTestEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		mode := entry.mode
		if mode == 0 {
			if entry.typeflag == tar.TypeDir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		hdr := &tar.Header{
			Name:     entry.name,
			Typeflag: entry.typeflag,
			Mode:     mode,
			Linkname: entry.linkname,
			Size:     int64(len(entry.body)),
		}
		if entry.typeflag == tar.TypeDir || entry.typeflag == tar.TypeSymlink || entry.typeflag == tar.TypeLink || entry.typeflag == tar.TypeFifo || entry.typeflag == tar.TypeChar {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %q: %v", entry.name, err)
		}
		if entry.typeflag == tar.TypeReg && len(entry.body) > 0 {
			if _, err := tw.Write([]byte(entry.body)); err != nil {
				t.Fatalf("write tar body %q: %v", entry.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar writer: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip writer: %v", err)
	}
	return buf.Bytes()
}

func TestRunGetRejectsDestWithRawOutput(t *testing.T) {
	cmd := newRunGetCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{
		"puffer-sweep-001",
		"--context", "test-ctx",
		"-n", "ray",
		"--path", "/data/puffer/results",
		"--pvc", "blob-training",
		"--dest", filepath.Join(t.TempDir(), "out"),
		"--output", "raw",
	})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--dest cannot be combined with --output raw") {
		t.Fatalf("expected --dest + --output raw rejection, got %v", err)
	}
}

func TestRunGetRejectsEmptyDest(t *testing.T) {
	cmd := newRunGetCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{
		"puffer-sweep-001",
		"--context", "test-ctx",
		"-n", "ray",
		"--dest", "   ",
	})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--dest must not be empty") {
		t.Fatalf("expected empty --dest rejection, got %v", err)
	}
}

func TestRunGetDownloadsDirectoryArchiveInTableAndJSONModes(t *testing.T) {
	t.Chdir(t.TempDir())

	experimentsINI := "[sweep]\nenv = breakout\ntrials = 64\n"
	trialINI := "[trial]\nscore = 412.5\n"
	scriptBody := "#!/bin/sh\necho ok\n"
	archive := buildTestTarGz(t, []tarTestEntry{
		{name: "./", typeflag: tar.TypeDir, mode: 0o755},
		{name: "./experiments.ini", typeflag: tar.TypeReg, body: experimentsINI, mode: 0o666},
		{name: "./logs/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "./logs/breakout/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "./logs/breakout/trial1.ini", typeflag: tar.TypeReg, body: trialINI, mode: 0o644},
		{name: "./eval.sh", typeflag: tar.TypeReg, body: scriptBody, mode: 0o4777},
	})

	origArchive := fetchPVCDirectoryArchive
	origRef := runResultRefFor
	t.Cleanup(func() {
		fetchPVCDirectoryArchive = origArchive
		runResultRefFor = origRef
	})
	runResultRefFor = func(_ context.Context, kubeContext, namespace, name string) (runResultRef, error) {
		if kubeContext != "test-ctx" || namespace != "ray" || name != "puffer-breakout" {
			t.Fatalf("unexpected ref lookup: ctx=%q ns=%q name=%q", kubeContext, namespace, name)
		}
		return runResultRef{
			Path: "/data/puffer/breakout-sweep",
			PVC:  "blob-training",
		}, nil
	}
	fetchPVCDirectoryArchive = func(_ context.Context, kubeContext, namespace, runName, pvcName, dirPath string) ([]byte, error) {
		if kubeContext != "test-ctx" || namespace != "ray" || runName != "puffer-breakout" || pvcName != "blob-training" || dirPath != "/data/puffer/breakout-sweep" {
			t.Fatalf("unexpected archive call: ctx=%q ns=%q run=%q pvc=%q dir=%q", kubeContext, namespace, runName, pvcName, dirPath)
		}
		return archive, nil
	}

	wantTotalBytes := int64(len(experimentsINI) + len(trialINI) + len(scriptBody))

	tableDest := filepath.Join(t.TempDir(), "sweep-table")
	tableCmd := newRunGetCmd()
	var tableOut, tableErr bytes.Buffer
	tableCmd.SetOut(&tableOut)
	tableCmd.SetErr(&tableErr)
	tableCmd.SetArgs([]string{
		"puffer-breakout",
		"--context", "test-ctx",
		"-n", "ray",
		"--dest", tableDest,
	})
	if err := tableCmd.Execute(); err != nil {
		t.Fatalf("table dir download failed: %v", err)
	}

	gotExp, err := os.ReadFile(filepath.Join(tableDest, "experiments.ini"))
	if err != nil || string(gotExp) != experimentsINI {
		t.Fatalf("experiments.ini = %q (err=%v), want %q", gotExp, err, experimentsINI)
	}
	gotTrial, err := os.ReadFile(filepath.Join(tableDest, "logs", "breakout", "trial1.ini"))
	if err != nil || string(gotTrial) != trialINI {
		t.Fatalf("logs/breakout/trial1.ini = %q (err=%v), want %q", gotTrial, err, trialINI)
	}
	if runtime.GOOS != "windows" {
		expInfo, err := os.Stat(filepath.Join(tableDest, "experiments.ini"))
		if err != nil {
			t.Fatal(err)
		}
		if expInfo.Mode().Perm()&0o111 != 0 || expInfo.Mode().Perm()&0o022 != 0 {
			t.Fatalf("experiments.ini mode = %o, want safe non-executable mode", expInfo.Mode().Perm())
		}
		scriptInfo, err := os.Stat(filepath.Join(tableDest, "eval.sh"))
		if err != nil {
			t.Fatal(err)
		}
		if scriptInfo.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			t.Fatalf("eval.sh retained special mode bits: %v", scriptInfo.Mode())
		}
		if scriptInfo.Mode().Perm()&0o100 == 0 || scriptInfo.Mode().Perm()&0o022 != 0 {
			t.Fatalf("eval.sh mode = %o, want executable without group/world write", scriptInfo.Mode().Perm())
		}
	}
	for _, want := range []string{"SAVED: " + tableDest, "3 files", "bytes"} {
		if !strings.Contains(tableOut.String(), want) {
			t.Fatalf("table summary %q missing %q", tableOut.String(), want)
		}
	}

	jsonDest := filepath.Join(t.TempDir(), "sweep-json")
	jsonCmd := newRunGetCmd()
	var jsonOut, jsonErr bytes.Buffer
	jsonCmd.SetOut(&jsonOut)
	jsonCmd.SetErr(&jsonErr)
	jsonCmd.SetArgs([]string{
		"puffer-breakout",
		"--context", "test-ctx",
		"-n", "ray",
		"--dest", jsonDest,
		"--output", "json",
	})
	if err := jsonCmd.Execute(); err != nil {
		t.Fatalf("json dir download failed: %v", err)
	}

	var summary struct {
		Path  string `json:"path"`
		PVC   string `json:"pvc"`
		Dest  string `json:"dest"`
		Files int    `json:"files"`
		Bytes int64  `json:"bytes"`
	}
	if err := json.Unmarshal(jsonOut.Bytes(), &summary); err != nil {
		t.Fatalf("parse json summary %q: %v", jsonOut.String(), err)
	}
	if summary.Path != "/data/puffer/breakout-sweep" || summary.PVC != "blob-training" || summary.Dest != jsonDest || summary.Files != 3 || summary.Bytes != wantTotalBytes {
		t.Fatalf("json summary = %+v, want files=3 bytes=%d dest=%q", summary, wantTotalBytes, jsonDest)
	}
	gotTrialJSON, err := os.ReadFile(filepath.Join(jsonDest, "logs", "breakout", "trial1.ini"))
	if err != nil || string(gotTrialJSON) != trialINI {
		t.Fatalf("json mode logs/breakout/trial1.ini = %q (err=%v), want %q", gotTrialJSON, err, trialINI)
	}
}

func TestRunGetDownloadsSingleArtifactWithDestFileAndDir(t *testing.T) {
	t.Chdir(t.TempDir())

	payload := []byte("[trial]\nreward = 99.1\n")
	origFile := fetchPVCFile
	t.Cleanup(func() {
		fetchPVCFile = origFile
	})
	fetchPVCFile = func(_ context.Context, kubeContext, namespace, runName, pvcName, filePath string) ([]byte, error) {
		if filePath != "/data/puffer/breakout-sweep/logs/breakout/trial1.ini" {
			t.Fatalf("unexpected remote file path: %q", filePath)
		}
		return payload, nil
	}

	fileDest := filepath.Join(t.TempDir(), "nested", "saved-trial.ini")
	fileCmd := newRunGetCmd()
	var fileOut bytes.Buffer
	fileCmd.SetOut(&fileOut)
	fileCmd.SetArgs([]string{
		"puffer-breakout",
		"--context", "test-ctx",
		"-n", "ray",
		"--path", "/data/puffer/breakout-sweep",
		"--pvc", "blob-training",
		"--artifact", "logs/breakout/trial1.ini",
		"--dest", fileDest,
	})
	if err := fileCmd.Execute(); err != nil {
		t.Fatalf("single artifact file dest failed: %v", err)
	}
	gotFile, err := os.ReadFile(fileDest)
	if err != nil || !bytes.Equal(gotFile, payload) {
		t.Fatalf("saved file = %q (err=%v), want %q", gotFile, err, payload)
	}
	wantSavedLine := "SAVED: " + fileDest + " (22 bytes)"
	if !strings.Contains(fileOut.String(), wantSavedLine) {
		t.Fatalf("table summary = %q, want %q", fileOut.String(), wantSavedLine)
	}

	dirDest := t.TempDir()
	dirCmd := newRunGetCmd()
	var dirOut bytes.Buffer
	dirCmd.SetOut(&dirOut)
	dirCmd.SetArgs([]string{
		"puffer-breakout",
		"--context", "test-ctx",
		"-n", "ray",
		"--path", "/data/puffer/breakout-sweep",
		"--pvc", "blob-training",
		"--artifact", "logs/breakout/trial1.ini",
		"--dest", dirDest,
		"--output", "json",
	})
	if err := dirCmd.Execute(); err != nil {
		t.Fatalf("single artifact dir dest failed: %v", err)
	}
	expectedPath := filepath.Join(dirDest, "trial1.ini")
	gotDirFile, err := os.ReadFile(expectedPath)
	if err != nil || !bytes.Equal(gotDirFile, payload) {
		t.Fatalf("saved file in dir = %q (err=%v), want %q", gotDirFile, err, payload)
	}
	var summary struct {
		Path  string `json:"path"`
		PVC   string `json:"pvc"`
		Dest  string `json:"dest"`
		Bytes int64  `json:"bytes"`
	}
	if err := json.Unmarshal(dirOut.Bytes(), &summary); err != nil {
		t.Fatalf("parse json summary %q: %v", dirOut.String(), err)
	}
	if summary.Dest != expectedPath || summary.Bytes != int64(len(payload)) || summary.PVC != "blob-training" {
		t.Fatalf("json summary = %+v, want dest=%q bytes=%d", summary, expectedPath, len(payload))
	}
}

func TestRunGetDownloadsDirectFileResultWithDest(t *testing.T) {
	t.Chdir(t.TempDir())

	payload := []byte(`{"reward": 412.5}`)
	origFile := fetchPVCFile
	t.Cleanup(func() {
		fetchPVCFile = origFile
	})
	fetchPVCFile = func(_ context.Context, _, _, _, _, filePath string) ([]byte, error) {
		if filePath != "/data/puffer/metrics.json" {
			t.Fatalf("unexpected remote file path: %q", filePath)
		}
		return payload, nil
	}

	destDir := t.TempDir()
	cmd := newRunGetCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{
		"puffer-metrics",
		"--context", "test-ctx",
		"-n", "ray",
		"--path", "/data/puffer/metrics.json",
		"--pvc", "blob-training",
		"--dest", destDir,
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("direct file download failed: %v", err)
	}
	saved := filepath.Join(destDir, "metrics.json")
	got, err := os.ReadFile(saved)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("saved file = %q (err=%v), want %q", got, err, payload)
	}
	if !strings.Contains(out.String(), "SAVED: "+saved+" (17 bytes)") {
		t.Fatalf("table summary = %q", out.String())
	}
}

func TestExtractRunGetArchiveRejectsUnsafeEntries(t *testing.T) {
	cases := []struct {
		name      string
		entries   []tarTestEntry
		wantError string
	}{
		{
			name: "relative path traversal",
			entries: []tarTestEntry{
				{name: "../escape.txt", typeflag: tar.TypeReg, body: "pwned"},
			},
			wantError: "path traversal",
		},
		{
			name: "nested path traversal",
			entries: []tarTestEntry{
				{name: "logs/../../escape.txt", typeflag: tar.TypeReg, body: "pwned"},
			},
			wantError: "path traversal",
		},
		{
			name: "absolute path",
			entries: []tarTestEntry{
				{name: "/etc/passwd", typeflag: tar.TypeReg, body: "root:x:0:0"},
			},
			wantError: "absolute paths are not allowed",
		},
		{
			name: "symlink entry",
			entries: []tarTestEntry{
				{name: "badlink", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
			},
			wantError: "symlinks and hardlinks are not allowed",
		},
		{
			name: "hardlink entry",
			entries: []tarTestEntry{
				{name: "hardlink", typeflag: tar.TypeLink, linkname: "experiments.ini"},
			},
			wantError: "symlinks and hardlinks are not allowed",
		},
		{
			name: "fifo entry",
			entries: []tarTestEntry{
				{name: "pipe", typeflag: tar.TypeFifo},
			},
			wantError: "unsupported entry type",
		},
		{
			name: "char device entry",
			entries: []tarTestEntry{
				{name: "null", typeflag: tar.TypeChar},
			},
			wantError: "unsupported entry type",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			dest := filepath.Join(parent, "dest")
			archive := buildTestTarGz(t, tc.entries)
			_, err := extractRunGetArchive(archive, dest)
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("extractRunGetArchive error = %v, want substring %q", err, tc.wantError)
			}
			if _, statErr := os.Stat(filepath.Join(parent, "escape.txt")); statErr == nil {
				t.Fatalf("escape.txt was created outside destination directory")
			}
		})
	}
}
