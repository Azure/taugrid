// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/taugrid/core/kube"
	"github.com/Azure/taugrid/core/workloadmeta"
	"k8s.io/apimachinery/pkg/types"
)

func ownerRefArgsLog(t *testing.T, uid string) (*kube.Runner, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("TAU_OWNERREF_ARGS_LOG", log)
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$TAU_OWNERREF_ARGS_LOG"
case "$*" in
  *jsonpath*) printf '%s' '` + uid + `' ;;
  *)          printf '%s' 'patched' ;;
esac
`
	return fakeKubectlRunner(t, script), log
}

func readArgsLog(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read argv log: %v", err)
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestPatchSecretProviderClassOwnerRefAdoptsJob(t *testing.T) {
	runner, log := ownerRefArgsLog(t, "uid-job-1")

	if err := patchSecretProviderClassOwnerRef(context.Background(), runner, "tau-default", "demo-train-kv", "demo-train", "job"); err != nil {
		t.Fatalf("patchSecretProviderClassOwnerRef: %v", err)
	}

	lines := readArgsLog(t, log)
	if len(lines) != 2 {
		t.Fatalf("expected a UID lookup then a patch, got %d invocations: %v", len(lines), lines)
	}

	if !strings.Contains(lines[0], "get jobs.batch demo-train") {
		t.Errorf("owner UID lookup did not target the Job: %q", lines[0])
	}
	if !strings.Contains(lines[0], "jsonpath={.metadata.uid}") {
		t.Errorf("owner UID lookup did not request the uid: %q", lines[0])
	}

	patch := lines[1]
	if !strings.Contains(patch, "patch "+secretProviderClassResource+" demo-train-kv") {
		t.Errorf("patch did not target the SecretProviderClass: %q", patch)
	}
	for _, want := range []string{
		`"apiVersion":"batch/v1"`,
		`"kind":"Job"`,
		`"name":"demo-train"`,
		`"uid":"uid-job-1"`,
		`"controller":true`,
		`"blockOwnerDeletion":true`,
	} {
		if !strings.Contains(patch, want) {
			t.Errorf("patch missing %s: %q", want, patch)
		}
	}
}

func TestPatchSecretProviderClassOwnerRefAdoptsRayJob(t *testing.T) {
	runner, log := ownerRefArgsLog(t, "uid-ray-1")

	if err := patchSecretProviderClassOwnerRef(context.Background(), runner, "tau-default", "demo-ray-kv", "demo-ray", "rayjob"); err != nil {
		t.Fatalf("patchSecretProviderClassOwnerRef: %v", err)
	}

	lines := readArgsLog(t, log)
	if len(lines) != 2 {
		t.Fatalf("expected a UID lookup then a patch, got %d invocations: %v", len(lines), lines)
	}
	if !strings.Contains(lines[0], "get rayjobs.ray.io demo-ray") {
		t.Errorf("owner UID lookup did not target the RayJob: %q", lines[0])
	}
	if !strings.Contains(lines[1], `"apiVersion":"ray.io/v1"`) || !strings.Contains(lines[1], `"kind":"RayJob"`) {
		t.Errorf("patch did not name the RayJob owner: %q", lines[1])
	}
}

func TestPatchSecretProviderClassOwnerRefRejectsEmptyUID(t *testing.T) {
	runner, _ := ownerRefArgsLog(t, "")

	err := patchSecretProviderClassOwnerRef(context.Background(), runner, "tau-default", "demo-train-kv", "demo-train", "job")
	if err == nil {
		t.Fatal("expected an error when the owner UID is empty")
	}
	if !strings.Contains(err.Error(), "empty uid") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestOwnerRefTargetForWorkloadKinds(t *testing.T) {
	for _, tc := range []struct {
		workloadKind string
		wantKind     string
		wantAPI      string
		wantResource string
	}{
		{"job", "Job", "batch/v1", "jobs.batch"},
		{"rayjob", "RayJob", "ray.io/v1", "rayjobs.ray.io"},
		{"rayjob-eval", "RayJob", "ray.io/v1", "rayjobs.ray.io"},
	} {
		got := ownerRefTargetFor(tc.workloadKind, "demo")
		if got.Kind != tc.wantKind || got.APIVersion != tc.wantAPI || got.Resource != tc.wantResource {
			t.Errorf("ownerRefTargetFor(%q) = %+v, want kind=%s api=%s resource=%s",
				tc.workloadKind, got, tc.wantKind, tc.wantAPI, tc.wantResource)
		}
		if got.Name != "demo" {
			t.Errorf("ownerRefTargetFor(%q) name = %q, want demo", tc.workloadKind, got.Name)
		}
	}
}

func TestRunSubmissionGVRResolvesSecretProviderClass(t *testing.T) {
	for _, resource := range []string{
		secretProviderClassResource,
		"secretproviderclass",
		"secretproviderclasses",
	} {
		gvr, err := runSubmissionGVR(resource)
		if err != nil {
			t.Fatalf("runSubmissionGVR(%q): %v", resource, err)
		}
		if gvr.Group != "secrets-store.csi.x-k8s.io" || gvr.Version != "v1" || gvr.Resource != "secretproviderclasses" {
			t.Errorf("runSubmissionGVR(%q) = %+v", resource, gvr)
		}
	}
}

func TestPatchRunJobSourceConfigMapOwnerRef(t *testing.T) {
	runner, log := ownerRefArgsLog(t, "uid-job-cm-1")

	if err := patchRunJobCompanionOwnerRef(context.Background(), runner, "tau-default", "configmap", "breakout-rl-source", "breakout-rl"); err != nil {
		t.Fatalf("patchRunJobCompanionOwnerRef: %v", err)
	}

	lines := readArgsLog(t, log)
	if len(lines) != 2 {
		t.Fatalf("expected UID lookup then patch, got %d invocations: %v", len(lines), lines)
	}
	if !strings.Contains(lines[0], "get job breakout-rl -n tau-default") {
		t.Fatalf("UID lookup args = %q", lines[0])
	}
	for _, want := range []string{
		"patch configmap breakout-rl-source -n tau-default",
		`"apiVersion":"batch/v1"`,
		`"kind":"Job"`,
		`"name":"breakout-rl"`,
		`"uid":"uid-job-cm-1"`,
		`"controller":true`,
		`"blockOwnerDeletion":true`,
	} {
		if !strings.Contains(lines[1], want) {
			t.Fatalf("patch missing %s: %q", want, lines[1])
		}
	}
}

func TestCreateRunJobManifestWithCompanionsCreatesAndPatchesOwnerRefs(t *testing.T) {
	manifest := []byte(fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: breakout-rl-source
  namespace: tau-default
  annotations:
    %s: sub-1
binaryData:
  source.tar.gz: ZGF0YQ==
---
apiVersion: v1
kind: Service
metadata:
  name: breakout-rl-headless
  namespace: tau-default
  annotations:
    %s: sub-1
spec:
  clusterIP: None
---
apiVersion: batch/v1
kind: Job
metadata:
  name: breakout-rl
  namespace: tau-default
  annotations:
    %s: sub-1
spec:
  suspend: true
`, workloadmeta.AnnotationSubmissionID, workloadmeta.AnnotationSubmissionID, workloadmeta.AnnotationSubmissionID))

	var calls []string
	runner := cleanupSubmissionRunner{
		submissionRunnerFunc: func(_ context.Context, args []string, stdin []byte) (string, error) {
			if args[0] == "create" {
				calls = append(calls, "create:"+firstLineKind(stdin))
				return "created\n", nil
			}
			if args[0] == "get" {
				calls = append(calls, strings.Join(args, " "))
				return "uid-job-42", nil
			}
			if args[0] == "patch" {
				calls = append(calls, strings.Join(args[:4], " ")+" "+args[len(args)-1])
				return "patched\n", nil
			}
			return "", fmt.Errorf("unexpected args: %v", args)
		},
		deleteWithUID: func(context.Context, runSubmission, types.UID) error {
			t.Fatal("unexpected rollback deletion")
			return nil
		},
	}

	var stdout bytes.Buffer
	if err := createRunJobManifestWithCompanions(context.Background(), runner, manifest, "tau-default", "breakout-rl", "sub-1", &stdout); err != nil {
		t.Fatalf("createRunJobManifestWithCompanions: %v", err)
	}

	if len(calls) != 6 {
		t.Fatalf("expected 6 calls (3 creates + 1 uid get + 2 patches), got %d: %v", len(calls), calls)
	}
	if calls[0] != "create:Job" || calls[1] != "create:ConfigMap" || calls[2] != "create:Service" {
		t.Fatalf("create order = %v", calls[:3])
	}
	if !strings.Contains(calls[4], "patch configmap breakout-rl-source") || !strings.Contains(calls[4], `"uid":"uid-job-42"`) {
		t.Fatalf("configmap ownerRef patch = %q", calls[4])
	}
	if !strings.Contains(calls[5], "patch service breakout-rl-headless") || !strings.Contains(calls[5], `"uid":"uid-job-42"`) {
		t.Fatalf("service ownerRef patch = %q", calls[5])
	}
}

func TestCreateRunJobManifestWithCompanionsRollsBackOnOwnerRefFailure(t *testing.T) {
	manifest := []byte(fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: breakout-rl-source
  namespace: tau-default
  annotations:
    %s: sub-rollback
binaryData:
  source.tar.gz: ZGF0YQ==
---
apiVersion: batch/v1
kind: Job
metadata:
  name: breakout-rl
  namespace: tau-default
  annotations:
    %s: sub-rollback
spec:
  suspend: true
`, workloadmeta.AnnotationSubmissionID, workloadmeta.AnnotationSubmissionID))

	var deleted []string
	runner := cleanupSubmissionRunner{
		submissionRunnerFunc: func(_ context.Context, args []string, _ []byte) (string, error) {
			switch args[0] {
			case "create":
				return "created\n", nil
			case "get":
				if strings.Contains(strings.Join(args, " "), "jsonpath=") {
					return "uid-job-rb", nil
				}
				return existingSubmissionJSON("sub-rollback", ""), nil
			case "patch":
				return "", errors.New("patch forbidden")
			default:
				return "", fmt.Errorf("unexpected args: %v", args)
			}
		},
		deleteWithUID: func(_ context.Context, submission runSubmission, _ types.UID) error {
			deleted = append(deleted, submission.Resource+"/"+submission.Name)
			return nil
		},
	}

	var stdout bytes.Buffer
	err := createRunJobManifestWithCompanions(context.Background(), runner, manifest, "tau-default", "breakout-rl", "sub-rollback", &stdout)
	if err == nil || !strings.Contains(err.Error(), "patch forbidden") {
		t.Fatalf("expected patch error, got: %v", err)
	}
	if got, want := strings.Join(deleted, ","), "configmap/breakout-rl-source,job/breakout-rl"; got != want {
		t.Fatalf("rollback deletions = %q, want %q", got, want)
	}
}

func firstLineKind(manifest []byte) string {
	for _, line := range strings.Split(string(manifest), "\n") {
		if strings.HasPrefix(line, "kind:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "kind:"))
		}
	}
	return ""
}
