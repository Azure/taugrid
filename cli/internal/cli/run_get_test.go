// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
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

	"github.com/Azure/taugrid/cli/internal/artifactpublish"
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

func TestExecuteRunGetDispatchesByPVCObjectType(t *testing.T) {
	genDir := "/data/run/results.v2/" + artifactpublish.GenerationsDir + "/gen-1"
	marker := genDir + "/" + artifactpublish.CompletionMarker
	for _, tc := range []struct {
		name, artifact, dest, output, wantCall, wantOut, wantErr string
		ref                                                      runResultRef
		types                                                    map[string]pvcObjectType
		files                                                    map[string][]byte
		listings                                                 map[string][]string
	}{
		{"extensionless file --dest", "", "./out", "table", "probe:/data/run/checkpoint,streamFile:/data/run/checkpoint->./out", "(7 bytes)", "",
			runResultRef{Path: "/data/run/checkpoint", PVC: "blob-training"}, map[string]pvcObjectType{"/data/run/checkpoint": pvcObjectTypeFile}, map[string][]byte{"/data/run/checkpoint": []byte("weights")}, nil},
		{"extensionless file", "", "", "raw", "probe:/data/run/checkpoint,fetchFile:/data/run/checkpoint", "weights", "",
			runResultRef{Path: "/data/run/checkpoint", PVC: "blob-training"}, map[string]pvcObjectType{"/data/run/checkpoint": pvcObjectTypeFile}, map[string][]byte{"/data/run/checkpoint": []byte("weights")}, nil},
		{"dotted dir --dest", "", "./out", "table", "probe:/data/run/results.v2,streamDir:/data/run/results.v2->./out", "(2 files, 128 bytes)", "",
			runResultRef{Path: "/data/run/results.v2", PVC: "blob-training"}, map[string]pvcObjectType{"/data/run/results.v2": pvcObjectTypeDir}, nil, map[string][]string{"/data/run/results.v2": {"metrics.json", "checkpoint"}}},
		{"dotted dir listing", "", "", "table", "probe:/data/run/results.v2,listDir:/data/run/results.v2", "metrics.json", "",
			runResultRef{Path: "/data/run/results.v2", PVC: "blob-training"}, map[string]pvcObjectType{"/data/run/results.v2": pvcObjectTypeDir}, nil, map[string][]string{"/data/run/results.v2": {"metrics.json"}}},
		{"dotted dir --artifact file --dest", "metrics.json", "./out", "table", "probe:/data/run/results.v2,probe:/data/run/results.v2/metrics.json,streamFile:/data/run/results.v2/metrics.json->./out", "(11 bytes)", "",
			runResultRef{Path: "/data/run/results.v2", PVC: "blob-training"}, map[string]pvcObjectType{"/data/run/results.v2": pvcObjectTypeDir, "/data/run/results.v2/metrics.json": pvcObjectTypeFile}, map[string][]byte{"/data/run/results.v2/metrics.json": []byte(`{"ok":true}`)}, nil},
		{"dotted subdir --artifact --dest", "ckpt.step1", "./out", "table", "probe:/data/run/results.v2,probe:/data/run/results.v2/ckpt.step1,streamDir:/data/run/results.v2/ckpt.step1->./out", "(1 files, 128 bytes)", "",
			runResultRef{Path: "/data/run/results.v2", PVC: "blob-training"}, map[string]pvcObjectType{"/data/run/results.v2": pvcObjectTypeDir, "/data/run/results.v2/ckpt.step1": pvcObjectTypeDir}, nil, map[string][]string{"/data/run/results.v2/ckpt.step1": {"shard-0"}}},
		{"--artifact on file", "sub", "", "table", "", "", "requires a directory result path",
			runResultRef{Path: "/data/run/checkpoint", PVC: "blob-training"}, map[string]pvcObjectType{"/data/run/checkpoint": pvcObjectTypeFile}, nil, nil},
		{"missing path", "", "", "table", "", "", "result artifact not found at ",
			runResultRef{Path: "/data/run/missing", PVC: "blob-training"}, nil, nil, nil},
		{"non-regular remote", "", "", "table", "", "", "neither a regular file nor a directory",
			runResultRef{Path: "/data/run/special", PVC: "blob-training"}, map[string]pvcObjectType{"/data/run/special": pvcObjectTypeOther}, nil, nil},
		{"staged publication --dest", "", "./out", "table", "fetchFile:" + marker + ",probe:" + genDir + ",streamDir:" + genDir + "->./out", "(1 files, 128 bytes)", "",
			runResultRef{Path: "/data/run/results.v2", PVC: "blob-training", Publication: artifactpublish.ModeStaged, PublicationID: "gen-1"},
			map[string]pvcObjectType{genDir: pvcObjectTypeDir}, map[string][]byte{marker: []byte("complete gen-1\n")}, map[string][]string{genDir: {"checkpoint"}}},
	} {
		var calls []string
		client := runGetPVCClient{
			probeType: func(_ context.Context, p string) (pvcObjectType, error) {
				calls = append(calls, "probe:"+p)
				if k, ok := tc.types[p]; ok {
					return k, nil
				}
				return pvcObjectTypeMissing, nil
			},
			fetchFile: func(_ context.Context, p string) ([]byte, error) {
				calls = append(calls, "fetchFile:"+p)
				if d, ok := tc.files[p]; ok {
					return d, nil
				}
				return nil, errors.New("result artifact not found at " + p)
			},
			streamFile: func(_ context.Context, p, dest string) (string, int64, error) {
				calls = append(calls, "streamFile:"+p+"->"+dest)
				return filepath.Join(dest, filepath.Base(p)), int64(len(tc.files[p])), nil
			},
			listDir: func(_ context.Context, p string) ([]string, error) {
				calls = append(calls, "listDir:"+p)
				return tc.listings[p], nil
			},
			streamDir: func(_ context.Context, p, dest string) (int, int64, error) {
				calls = append(calls, "streamDir:"+p+"->"+dest)
				return len(tc.listings[p]), 128, nil
			},
		}
		cmd := &cobra.Command{}
		var out bytes.Buffer
		cmd.SetOut(&out)
		err := executeRunGet(context.Background(), cmd, tc.output, tc.ref, "", tc.artifact, tc.dest, client)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("%s: err = %v, want %q", tc.name, err, tc.wantErr)
			}
		} else if err != nil || strings.Join(calls, ",") != tc.wantCall || !strings.Contains(out.String(), tc.wantOut) {
			t.Fatalf("%s: err=%v calls=%v out=%q", tc.name, err, calls, out.String())
		}
	}
}

func TestReadFramedPVCFileStream(t *testing.T) {
	binPayload := append([]byte{0x00, 0x01, 0x02, 0x0a, 0xff, 0xfe, 'S', 'Q', 'L', 'i', 't', 'e'}, []byte("\n"+pvcHelperGetEndMarker+"\n")...)
	full := bytes.Repeat([]byte("0123456789abcdef"), 8)
	frame := func(b []byte) []byte {
		return append(append([]byte(pvcHelperGetBeginMarker+" "+strconv.Itoa(len(b))+"\n"), b...), []byte("\n"+pvcHelperGetEndMarker+"\n")...)
	}
	for _, tc := range []struct {
		name, wantErr string
		in, want      []byte
	}{
		{"binary+marker", "", frame(binPayload), binPayload},
		{"empty", "", frame(nil), nil},
		{"missing begin", "begin marker", append(append([]byte(nil), full...), []byte("\n"+pvcHelperGetEndMarker+"\n")...), nil},
		{"missing end", "end marker", []byte(pvcHelperGetBeginMarker + " " + strconv.Itoa(len(full)) + "\n" + string(full) + "\n"), nil},
		{"truncated", "streamed", []byte(pvcHelperGetBeginMarker + " " + strconv.Itoa(len(full)) + "\n" + string(full[:len(full)-10])), nil},
		{"extra bytes", "end marker", []byte(pvcHelperGetBeginMarker + " " + strconv.Itoa(len(full)) + "\n" + string(full) + "EXTRA\n" + pvcHelperGetEndMarker + "\n"), nil},
	} {
		var got bytes.Buffer
		w := io.Writer(&got)
		if tc.wantErr != "" {
			w = io.Discard
		}
		n, err := readFramedPVCFileStream(bytes.NewReader(tc.in), w, "/data/run/ckpt.bin", "blob-training")
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("%s: err = %v, want %q", tc.name, err, tc.wantErr)
			}
		} else if err != nil || n != int64(len(tc.want)) || !bytes.Equal(got.Bytes(), tc.want) {
			t.Fatalf("%s: got (%d, %v, %v)", tc.name, n, got.Bytes(), err)
		}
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

func TestExecuteRunGetTranslatesPathsRelativeToSelectedMount(t *testing.T) {
	const nestedMounts = `[{"source":"pvc","path":"/data","source_ref":"outer"},{"source":"pvc","path":"/data/runs","source_ref":"inner"}]`
	makeRef := func(t *testing.T, anns map[string]string) runResultRef {
		t.Helper()
		var parts []string
		for k, v := range anns {
			parts = append(parts, `"`+k+`":"`+strings.ReplaceAll(v, `"`, `\"`)+`"`)
		}
		ref, err := parseRunResultRef([]byte(`{"metadata":{"annotations":{`+strings.Join(parts, ",")+`}}}`), "job")
		if err != nil {
			t.Fatalf("parseRunResultRef: %v", err)
		}
		return ref
	}

	for _, tc := range []struct {
		name               string
		anns               map[string]string
		artifact           string
		dest               string
		output             string
		types              map[string]pvcObjectType
		fileBody           string
		wantFilePath       string
		wantStreamFilePath string
		wantListPath       string
		wantStreamDirPath  string
		wantOut            string
		wantErr            string
		forbidRead         bool
	}{
		{
			name:         "single file under nested mount",
			anns:         map[string]string{workloadmeta.AnnotationResultPath: "/data/runs/j1/metrics.json", workloadmeta.AnnotationResultPVC: "inner", workloadmeta.AnnotationStorageMounts: nestedMounts},
			output:       "raw",
			types:        map[string]pvcObjectType{"/data/j1/metrics.json": pvcObjectTypeFile},
			fileBody:     `{"loss":0.1}`,
			wantFilePath: "/data/j1/metrics.json",
		},
		{
			name:               "single file --dest under nested mount",
			anns:               map[string]string{workloadmeta.AnnotationResultPath: "/data/runs/j1/metrics.json", workloadmeta.AnnotationResultPVC: "inner", workloadmeta.AnnotationStorageMounts: nestedMounts},
			dest:               "./out",
			output:             "json",
			types:              map[string]pvcObjectType{"/data/j1/metrics.json": pvcObjectTypeFile},
			fileBody:           `{"loss":0.1}`,
			wantStreamFilePath: "/data/j1/metrics.json",
			wantOut:            `"path": "/data/runs/j1/metrics.json"`,
		},
		{
			name:         "directory listing under nested mount",
			anns:         map[string]string{workloadmeta.AnnotationResultPath: "/data/runs/j1", workloadmeta.AnnotationResultPVC: "inner", workloadmeta.AnnotationStorageMounts: nestedMounts},
			output:       "table",
			types:        map[string]pvcObjectType{"/data/j1": pvcObjectTypeDir},
			wantListPath: "/data/j1",
			wantOut:      "PATH: /data/runs/j1 (directory)",
		},
		{
			name:              "directory --dest under nested mount",
			anns:              map[string]string{workloadmeta.AnnotationResultPath: "/data/runs/j1", workloadmeta.AnnotationResultPVC: "inner", workloadmeta.AnnotationStorageMounts: nestedMounts},
			dest:              "./out",
			output:            "json",
			types:             map[string]pvcObjectType{"/data/j1": pvcObjectTypeDir},
			wantStreamDirPath: "/data/j1",
			wantOut:           `"path": "/data/runs/j1"`,
		},
		{
			name:         "artifact under nested mount",
			anns:         map[string]string{workloadmeta.AnnotationResultPath: "/data/runs/j1", workloadmeta.AnnotationResultPVC: "inner", workloadmeta.AnnotationStorageMounts: nestedMounts},
			artifact:     "metrics.json",
			output:       "raw",
			types:        map[string]pvcObjectType{"/data/j1": pvcObjectTypeDir, "/data/j1/metrics.json": pvcObjectTypeFile},
			fileBody:     "ok",
			wantFilePath: "/data/j1/metrics.json",
		},
		{
			name:               "artifact file --dest under nested mount",
			anns:               map[string]string{workloadmeta.AnnotationResultPath: "/data/runs/j1", workloadmeta.AnnotationResultPVC: "inner", workloadmeta.AnnotationStorageMounts: nestedMounts},
			artifact:           "metrics.json",
			dest:               "./out",
			output:             "json",
			types:              map[string]pvcObjectType{"/data/j1": pvcObjectTypeDir, "/data/j1/metrics.json": pvcObjectTypeFile},
			fileBody:           "ok",
			wantStreamFilePath: "/data/j1/metrics.json",
			wantOut:            `"path": "/data/runs/j1/metrics.json"`,
		},
		{
			name:         "mount root directory translates to /data",
			anns:         map[string]string{workloadmeta.AnnotationResultPath: "/data/runs", workloadmeta.AnnotationResultPVC: "inner", workloadmeta.AnnotationStorageMounts: nestedMounts},
			output:       "raw",
			types:        map[string]pvcObjectType{"/data": pvcObjectTypeDir},
			wantListPath: "/data",
		},
		{
			name: "staged publication translates marker and listing",
			anns: map[string]string{
				workloadmeta.AnnotationResultPath:            "/data/runs/j1",
				workloadmeta.AnnotationResultPVC:             "inner",
				workloadmeta.AnnotationArtifactPublication:   "staged",
				workloadmeta.AnnotationArtifactPublicationID: "pub-1",
				workloadmeta.AnnotationStorageMounts:         nestedMounts,
			},
			output:       "raw",
			types:        map[string]pvcObjectType{"/data/j1/" + artifactpublish.GenerationsDir + "/pub-1": pvcObjectTypeDir},
			fileBody:     "complete pub-1\n",
			wantFilePath: "/data/j1/" + artifactpublish.GenerationsDir + "/pub-1/" + artifactpublish.CompletionMarker,
			wantListPath: "/data/j1/" + artifactpublish.GenerationsDir + "/pub-1",
		},
		{
			name: "staged publication --dest translates marker and tar directory",
			anns: map[string]string{
				workloadmeta.AnnotationResultPath:            "/data/runs/j1",
				workloadmeta.AnnotationResultPVC:             "inner",
				workloadmeta.AnnotationArtifactPublication:   "staged",
				workloadmeta.AnnotationArtifactPublicationID: "pub-1",
				workloadmeta.AnnotationStorageMounts:         nestedMounts,
			},
			dest:              "./out",
			output:            "json",
			types:             map[string]pvcObjectType{"/data/j1/" + artifactpublish.GenerationsDir + "/pub-1": pvcObjectTypeDir},
			fileBody:          "complete pub-1\n",
			wantFilePath:      "/data/j1/" + artifactpublish.GenerationsDir + "/pub-1/" + artifactpublish.CompletionMarker,
			wantStreamDirPath: "/data/j1/" + artifactpublish.GenerationsDir + "/pub-1",
			wantOut:           `"path": "/data/runs/j1/` + artifactpublish.GenerationsDir + `/pub-1"`,
		},
		{
			name:         "custom non-/data mount translates into helper /data root",
			anns:         map[string]string{workloadmeta.AnnotationResultPath: "/data-nfs/runs/j1/metrics.json", workloadmeta.AnnotationResultPVC: "training-nfs", workloadmeta.AnnotationStorageMounts: `[{"source":"pvc","path":"/data-nfs","source_ref":"training-nfs"}]`},
			output:       "raw",
			types:        map[string]pvcObjectType{"/data/runs/j1/metrics.json": pvcObjectTypeFile},
			fileBody:     "ok",
			wantFilePath: "/data/runs/j1/metrics.json",
		},
		{
			name:       "conflicting result-pvc rejected before reading",
			anns:       map[string]string{workloadmeta.AnnotationResultPath: "/data/runs/j1/metrics.json", workloadmeta.AnnotationResultPVC: "outer", workloadmeta.AnnotationStorageMounts: nestedMounts},
			output:     "raw",
			wantErr:    "conflicts with effective mount PVC",
			forbidRead: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := makeRef(t, tc.anns)
			var gotFilePath, gotStreamFilePath, gotListPath, gotStreamDirPath string
			var readCalled bool
			cmd := &cobra.Command{}
			var out bytes.Buffer
			cmd.SetOut(&out)
			err := executeRunGet(context.Background(), cmd, tc.output, ref, "", tc.artifact, tc.dest, runGetPVCClient{
				probeType: func(_ context.Context, p string) (pvcObjectType, error) {
					readCalled = true
					if k, ok := tc.types[p]; ok {
						return k, nil
					}
					return pvcObjectTypeMissing, nil
				},
				fetchFile: func(_ context.Context, p string) ([]byte, error) {
					readCalled = true
					gotFilePath = p
					return []byte(tc.fileBody), nil
				},
				streamFile: func(_ context.Context, p, dest string) (string, int64, error) {
					readCalled = true
					gotStreamFilePath = p
					return filepath.Join(dest, filepath.Base(p)), int64(len(tc.fileBody)), nil
				},
				listDir: func(_ context.Context, p string) ([]string, error) {
					readCalled = true
					gotListPath = p
					return []string{"metrics.json"}, nil
				},
				streamDir: func(_ context.Context, p, _ string) (int, int64, error) {
					readCalled = true
					gotStreamDirPath = p
					return 1, 128, nil
				},
			})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if tc.forbidRead && readCalled {
					t.Fatal("PVC client called despite conflict")
				}
				return
			}
			if err != nil {
				t.Fatalf("executeRunGet: %v", err)
			}
			if gotFilePath != tc.wantFilePath {
				t.Fatalf("file = %q, want %q", gotFilePath, tc.wantFilePath)
			}
			if gotStreamFilePath != tc.wantStreamFilePath {
				t.Fatalf("streamFile = %q, want %q", gotStreamFilePath, tc.wantStreamFilePath)
			}
			if gotListPath != tc.wantListPath {
				t.Fatalf("list = %q, want %q", gotListPath, tc.wantListPath)
			}
			if gotStreamDirPath != tc.wantStreamDirPath {
				t.Fatalf("streamDir = %q, want %q", gotStreamDirPath, tc.wantStreamDirPath)
			}
			if tc.wantOut != "" && !strings.Contains(out.String(), tc.wantOut) {
				t.Fatalf("output = %q, want substring %q", out.String(), tc.wantOut)
			}
		})
	}
}

func TestRunGetDestSaveAndStagedWriteSafety(t *testing.T) {
	rawCmd := newRunGetCmd()
	rawCmd.SetArgs([]string{"demo-run", "--dest", t.TempDir(), "--output", "raw"})
	assertErr(t, rawCmd.Execute(), "--dest cannot be combined with --output raw")

	runOut := func(fn func(*cobra.Command) error) string {
		c := &cobra.Command{}
		var buf bytes.Buffer
		c.SetOut(&buf)
		must(t, fn(c))
		return buf.String()
	}
	discard := &cobra.Command{}
	discard.SetOut(io.Discard)

	// File dest (table), dir dest (json), symlink rejection, and dir summaries (table + json).
	payload := []byte{0x00, 0x01, 'a', 'b'}
	fileDest, dirDest := filepath.Join(t.TempDir(), "nested", "out.bin"), t.TempDir()
	wantPath := filepath.Join(dirDest, "metrics.bin")
	if out := runOut(func(c *cobra.Command) error {
		return saveRunGetFile(c, "table", fileDest, "/data/runs/demo/metrics.bin", "blob-training", payload)
	}); out != "SAVED: "+fileDest+" (4 bytes)\n" {
		t.Fatalf("file table = %q", out)
	}
	if out := runOut(func(c *cobra.Command) error {
		return writeRunGetSaved(c, "table", "/data/runs/demo", "blob-training", "./results", 3, 42, true)
	}); out != "SAVED: ./results (3 files, 42 bytes)\n" {
		t.Fatalf("dir table = %q", out)
	}
	checkJSON := func(raw string, want map[string]any) {
		var got map[string]any
		must(t, json.Unmarshal([]byte(raw), &got))
		for k, v := range want {
			if got[k] != v {
				t.Fatalf("json[%q] = %#v, want %#v", k, got[k], v)
			}
		}
	}
	checkJSON(runOut(func(c *cobra.Command) error {
		return saveRunGetFile(c, "json", dirDest, "/data/runs/demo/metrics.bin", "blob-training", payload)
	}), map[string]any{"dest": wantPath, "bytes": float64(4), "pvc": "blob-training"})
	checkJSON(runOut(func(c *cobra.Command) error {
		return writeRunGetSaved(c, "json", "/data/runs/demo", "blob-training", "./results", 3, 42, true)
	}), map[string]any{"dest": "./results", "files": float64(3), "bytes": float64(42)})
	assertFiles(t, map[string]string{fileDest: string(payload), wantPath: string(payload)})
	if runtime.GOOS != "windows" {
		symDest := filepath.Join(t.TempDir(), "link.bin")
		must(t, os.Symlink(fileDest, symDest))
		assertErr(t, saveRunGetFile(discard, "table", symDest, "/data/runs/demo/metrics.bin", "blob-training", payload), "")
	}

	// Write failure preserves existing file and leaves no temp files; unsafe basenames rejected.
	failDir, parent := t.TempDir(), t.TempDir()
	target, outDir := filepath.Join(failDir, "checkpoint.bin"), filepath.Join(parent, "out")
	mustWriteFile(t, target, []byte("last-good"), 0o644)
	assertErr(t, writeStagedFile(target, 0o644, func(w io.Writer) error { _, _ = w.Write([]byte("corrupt")); return errors.New("disk full") }), "disk full")
	assertFiles(t, map[string]string{target: "last-good"})
	if entries, err := os.ReadDir(failDir); err != nil || len(entries) != 1 {
		t.Fatalf("leftover files: %v err=%v", entries, err)
	}
	must(t, os.MkdirAll(outDir, 0o755))
	unsafe := []string{`/data/runs/..\..\escape.bin`, `/data/runs/sub\file.bin`, `/data/runs/..`, `/data/runs/.`, `/`, ``, "/data/runs/bad\x00name.bin"}
	if runtime.GOOS == "windows" {
		unsafe = append(unsafe, `/data/runs/C:escape.bin`, `/data/runs/CON`, `/data/runs/NUL.txt`)
	}
	for _, rp := range unsafe {
		assertErr(t, saveRunGetFile(discard, "table", outDir, rp, "blob-training", []byte("x")), "")
	}
	assertAbsent(t, filepath.Join(parent, "escape.bin"))
	assertEmptyDir(t, outDir)

	// Umask & existing private permissions preserved on POSIX.
	if runtime.GOOS == "windows" {
		return
	}
	setTestUmask(t, 0o077)
	uDir := t.TempDir()
	must(t, saveRunGetFile(discard, "table", uDir, "/data/runs/demo/secret.bin", "blob-training", []byte("s")))
	assertModes(t, map[string]os.FileMode{filepath.Join(uDir, "secret.bin"): 0o600})
	setTestUmask(t, 0o022)
	rDir := t.TempDir()
	must(t, os.Chmod(rDir, 0o755))
	for name, mode := range map[string]os.FileMode{"private.bin": 0o600, "group.bin": 0o640, "readonly.bin": 0o400} {
		p := filepath.Join(rDir, name)
		mustWriteFile(t, p, []byte("old"), mode)
		must(t, saveRunGetFile(discard, "table", rDir, "/data/runs/demo/"+name, "blob-training", []byte("refreshed")))
		assertFiles(t, map[string]string{p: "refreshed"})
		assertModes(t, map[string]os.FileMode{p: mode})
	}
}
