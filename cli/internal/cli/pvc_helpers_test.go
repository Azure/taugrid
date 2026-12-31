// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestShellSingleQuote(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", "''"},
		{"foo", "'foo'"},
		{"/data/checkpoints/finetunes/run-1/metrics.json", "'/data/checkpoints/finetunes/run-1/metrics.json'"},
		{"a$b`c\\d", "'a$b`c\\d'"},
		{"it's", `'it'\''s'`},
		{"$(rm -rf /)", "'$(rm -rf /)'"},
		{"--field=$(injected)", "'--field=$(injected)'"},
	}
	for _, tc := range cases {
		if got := shellSingleQuote(tc.in); got != tc.want {
			t.Errorf("shellSingleQuote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHelperPodYAML_RoundTrip(t *testing.T) {
	out, err := helperPodYAML(helperPodSpec{
		Name:      "tau-get-foo-12345",
		Namespace: "team-a",
		LabelApp:  "tau-pvc-get",
		Image:     "busybox:1.36.1@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662",
		PVCName:   "blob-training",
		TTLSec:    60,
		Script:    "cat 'foo'\n",
		Placement: helperPodPlacement{
			NodeSelector: map[string]string{"pool": "storage"},
			Affinity:     &helperPodAffinity{NodeAffinity: map[string]any{"preferredDuringSchedulingIgnoredDuringExecution": []any{}}},
			Tolerations:  []map[string]any{{"key": "storage", "operator": "Exists"}},
		},
	})
	if err != nil {
		t.Fatalf("helperPodYAML: %v", err)
	}
	var got helperPodObject
	if err := yaml.Unmarshal(out, &got); err != nil {
		t.Fatalf("re-parse: %v\n%s", err, out)
	}
	if got.APIVersion != "v1" || got.Kind != "Pod" {
		t.Errorf("apiVersion/kind: %q/%q", got.APIVersion, got.Kind)
	}
	if got.Metadata.Name != "tau-get-foo-12345" || got.Metadata.Namespace != "team-a" {
		t.Errorf("metadata: %+v", got.Metadata)
	}
	if got.Spec.RestartPolicy != "Never" || got.Spec.ActiveDeadlineSeconds != 60 {
		t.Errorf("podSpec scalars: %+v", got.Spec)
	}
	if len(got.Spec.Containers) != 1 || got.Spec.Containers[0].Image != "busybox:1.36.1@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662" {
		t.Errorf("container: %+v", got.Spec.Containers)
	}
	if len(got.Spec.Volumes) != 2 || got.Spec.Volumes[0].PersistentVolumeClaim == nil || got.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "blob-training" || got.Spec.Volumes[1].EmptyDir == nil {
		t.Errorf("volumes: %+v", got.Spec.Volumes)
	}
	if got.Spec.NodeSelector["pool"] != "storage" || got.Spec.Affinity == nil || len(got.Spec.Affinity.NodeAffinity) == 0 || len(got.Spec.Tolerations) != 1 {
		t.Errorf("placement: %+v", got.Spec)
	}
}

func TestHelperPodYAML_ResistsYAMLInjection(t *testing.T) {
	hostile := "cat /etc/passwd\nhostNetwork: true\nserviceAccountName: cluster-admin\nhostPID: true\n# trailing"
	out, err := helperPodYAML(helperPodSpec{
		Name:      "tau-ls-hostile",
		Namespace: "default",
		LabelApp:  "tau-pvc-list",
		Image:     pvcHelperImage,
		PVCName:   "blob-training",
		TTLSec:    60,
		Script:    hostile,
	})
	if err != nil {
		t.Fatalf("helperPodYAML: %v", err)
	}

	var typed helperPodObject
	if err := yaml.Unmarshal(out, &typed); err != nil {
		t.Fatalf("re-parse typed: %v\n%s", err, out)
	}
	if len(typed.Spec.Containers) != 1 || len(typed.Spec.Containers[0].Args) != 1 {
		t.Fatalf("want 1 container with 1 arg, got %+v", typed.Spec.Containers)
	}
	if !strings.Contains(typed.Spec.Containers[0].Args[0], "hostNetwork: true") {
		t.Errorf("hostile content not preserved in args: %q", typed.Spec.Containers[0].Args[0])
	}

	for _, line := range strings.Split(string(out), "\n") {
		for _, key := range []string{"hostNetwork:", "hostPID:", "hostIPC:", "serviceAccountName:", "automountServiceAccountToken:"} {
			for _, prefix := range []string{key, "  " + key, "    " + key} {
				if line == prefix || strings.HasPrefix(line, prefix+" ") {
					t.Errorf("privileged key %q leaked as a structural YAML field: %q", key, line)
				}
			}
		}
	}
}

func TestHelperPodYAMLForPVCUsesNamespaceOnlyFallbackWhenPVReadForbidden(t *testing.T) {
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		switch strings.Join(args, " ") {
		case "-n team-a get pvc artifacts -o json":
			return `{"spec":{"volumeName":"pv-artifacts"},"status":{"phase":"Bound"}}`, nil
		case "get pv pv-artifacts -o json":
			return "", errors.New(`Error from server (Forbidden): persistentvolumes "pv-artifacts" is forbidden`)
		default:
			t.Fatalf("unexpected kubectl args: %v", args)
			return "", nil
		}
	})

	raw, err := helperPodYAMLForPVC(context.Background(), runner, helperPodSpec{
		Name:      "tau-get-artifacts",
		Namespace: "team-a",
		LabelApp:  "tau-pvc-get",
		Image:     pvcHelperImage,
		PVCName:   "artifacts",
		TTLSec:    60,
		Script:    "true",
	})
	if err != nil {
		t.Fatalf("namespace-only fallback failed: %v", err)
	}
	var pod helperPodObject
	if err := yaml.Unmarshal(raw, &pod); err != nil {
		t.Fatal(err)
	}
	if pod.Spec.NodeSelector != nil || pod.Spec.Affinity != nil || pod.Spec.Tolerations != nil {
		t.Fatalf("namespace-only fallback placement = %#v, want scheduler-managed placement", pod.Spec)
	}
}

func TestHelperPodYAMLForPVCUsesSchedulerFallbackWhenPVCReadForbidden(t *testing.T) {
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		if strings.Join(args, " ") != "-n team-a get pvc artifacts -o json" {
			t.Fatalf("unexpected kubectl args: %v", args)
		}
		return "", errors.New(`Error from server (Forbidden): persistentvolumeclaims "artifacts" is forbidden`)
	})

	raw, err := helperPodYAMLForPVC(context.Background(), runner, helperPodSpec{
		Name:      "tau-get-artifacts",
		Namespace: "team-a",
		LabelApp:  "tau-pvc-get",
		Image:     pvcHelperImage,
		PVCName:   "artifacts",
		TTLSec:    60,
		Script:    "true",
	})
	if err != nil {
		t.Fatalf("PVC-read-denied fallback failed: %v", err)
	}
	var pod helperPodObject
	if err := yaml.Unmarshal(raw, &pod); err != nil {
		t.Fatal(err)
	}
	if pod.Spec.NodeSelector != nil || pod.Spec.Affinity != nil || pod.Spec.Tolerations != nil {
		t.Fatalf("PVC-read-denied placement = %#v, want scheduler-managed placement", pod.Spec)
	}
	if len(pod.Spec.Volumes) != 2 || pod.Spec.Volumes[0].PersistentVolumeClaim == nil || pod.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "artifacts" || pod.Spec.Volumes[1].EmptyDir == nil {
		t.Fatalf("helper PVC reference = %#v, want artifacts + tmp emptyDir", pod.Spec.Volumes)
	}
}

func TestResolveHelperPodPlacementDoesNotHidePVCReadFailure(t *testing.T) {
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		if strings.Join(args, " ") != "-n team-a get pvc artifacts -o json" {
			t.Fatalf("unexpected kubectl args: %v", args)
		}
		return "", errors.New("Unable to connect to the server: dial tcp: i/o timeout")
	})

	_, err := resolveHelperPodPlacement(context.Background(), runner, "team-a", "artifacts")
	if err == nil || !strings.Contains(err.Error(), "read PVC team-a/artifacts") || !strings.Contains(err.Error(), "i/o timeout") {
		t.Fatalf("PVC lookup failure = %v", err)
	}
}

func TestResolveHelperPodPlacementFallsBackWhenCSINodeListForbidden(t *testing.T) {
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		switch strings.Join(args, " ") {
		case "-n team-a get pvc artifacts -o json":
			return `{"spec":{"volumeName":"pv-artifacts"},"status":{"phase":"Bound"}}`, nil
		case "get pv pv-artifacts -o json":
			return `{"spec":{"csi":{"driver":"file.csi.azure.com"}}}`, nil
		case "get csinode -o json":
			return "", errors.New(`Error from server (Forbidden): csinodes.storage.k8s.io is forbidden`)
		default:
			t.Fatalf("unexpected kubectl args: %v", args)
			return "", nil
		}
	})

	got, err := resolveHelperPodPlacement(context.Background(), runner, "team-a", "artifacts")
	if err != nil {
		t.Fatalf("CSINode-denied fallback failed: %v", err)
	}
	if got.NodeSelector != nil || got.Affinity != nil || got.Tolerations != nil {
		t.Fatalf("CSINode-denied fallback placement = %#v, want scheduler-managed placement", got)
	}
}

func TestResolveHelperPodPlacementDropsProducerComputePlacementForPortableCSI(t *testing.T) {
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		switch strings.Join(args, " ") {
		case "-n team-a get pvc artifacts -o json":
			return `{"spec":{"volumeName":"pv-artifacts"},"status":{"phase":"Bound"}}`, nil
		case "get pv pv-artifacts -o json":
			return `{"spec":{"csi":{"driver":"file.csi.azure.com"}}}`, nil
		case "get csinode -o json":
			return `{"items":[
				{"metadata":{"name":"cpu-storage"},"spec":{"drivers":[{"name":"file.csi.azure.com"}]}},
				{"metadata":{"name":"gpu-scaled-down"},"spec":{"drivers":null}}
			]}`, nil
		default:
			t.Fatalf("unexpected kubectl args: %v", args)
			return "", nil
		}
	})
	base := helperPodPlacement{
		NodeSelector: map[string]string{"kueue.azure.com/gpu-series": "ndm-a100-v4"},
		Tolerations: []map[string]any{
			{"key": "nvidia.com/gpu", "operator": "Exists", "effect": "NoSchedule"},
		},
	}

	raw, err := helperPodYAMLForPVC(context.Background(), runner, helperPodSpec{
		Name:      "tau-get-artifacts",
		Namespace: "team-a",
		LabelApp:  "tau-pvc-get",
		Image:     pvcHelperImage,
		PVCName:   "artifacts",
		TTLSec:    60,
		Script:    "true",
		Placement: base,
	})
	if err != nil {
		t.Fatal(err)
	}
	var pod helperPodObject
	if err := yaml.Unmarshal(raw, &pod); err != nil {
		t.Fatal(err)
	}
	if pod.Spec.NodeSelector != nil {
		t.Fatalf("helper inherited producer nodeSelector: %#v", pod.Spec.NodeSelector)
	}
	if pod.Spec.Tolerations != nil {
		t.Fatalf("helper inherited producer tolerations: %#v", pod.Spec.Tolerations)
	}
	nodeAffinity := pod.Spec.Affinity.NodeAffinity
	required := nodeAffinity["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)
	terms := required["nodeSelectorTerms"].([]any)
	term := terms[0].(map[string]any)
	fields := term["matchFields"].([]any)
	if len(fields) != 1 {
		t.Fatalf("matchFields = %#v, want one CSI compatibility requirement", fields)
	}
	requirement := fields[0].(map[string]any)
	if requirement["key"] != "metadata.name" || requirement["operator"] != "In" {
		t.Fatalf("requirement = %#v", requirement)
	}
	if got := requirement["values"].([]any); !reflect.DeepEqual(got, []any{"cpu-storage"}) {
		t.Fatalf("compatible nodes = %v, want [cpu-storage]", got)
	}
}

func TestResolveHelperPodPlacementUsesPVNodeAffinityForLocalStorage(t *testing.T) {
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		switch strings.Join(args, " ") {
		case "-n team-a get pvc artifacts -o json":
			return `{"spec":{"volumeName":"pv-artifacts"},"status":{"phase":"Bound"}}`, nil
		case "get pv pv-artifacts -o json":
			return `{"spec":{"local":{"path":"/mnt/local"},"nodeAffinity":{"required":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"kubernetes.io/hostname","operator":"In","values":["storage-node"]}]}]}}}}`, nil
		default:
			t.Fatalf("unexpected kubectl args: %v", args)
			return "", nil
		}
	})

	got, err := resolveHelperPodPlacement(context.Background(), runner, "team-a", "artifacts")
	if err != nil {
		t.Fatal(err)
	}
	required := got.Affinity.NodeAffinity["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)
	terms := required["nodeSelectorTerms"].([]any)
	expressions := terms[0].(map[string]any)["matchExpressions"].([]any)
	if expressions[0].(map[string]any)["key"] != "kubernetes.io/hostname" {
		t.Fatalf("local PV affinity was not preserved: %#v", got)
	}
}

func TestResolveHelperPodPlacementRejectsUnsafeLocalStorageWithoutNodeAffinity(t *testing.T) {
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		switch strings.Join(args, " ") {
		case "-n team-a get pvc artifacts -o json":
			return `{"spec":{"volumeName":"pv-artifacts"},"status":{"phase":"Bound"}}`, nil
		case "get pv pv-artifacts -o json":
			return `{"spec":{"hostPath":{"path":"/mnt/local"}}}`, nil
		default:
			t.Fatalf("unexpected kubectl args: %v", args)
			return "", nil
		}
	})

	_, err := resolveHelperPodPlacement(context.Background(), runner, "team-a", "artifacts")
	if err == nil || !strings.Contains(err.Error(), "node-local") || !strings.Contains(err.Error(), "node affinity") {
		t.Fatalf("unsafe local storage error = %v", err)
	}
}

func TestResolveHelperPodPlacementConstrainsHeterogeneousCSI(t *testing.T) {
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		switch strings.Join(args, " ") {
		case "-n team-a get pvc artifacts -o json":
			return `{"spec":{"volumeName":"pv-artifacts"},"status":{"phase":"Bound"}}`, nil
		case "get pv pv-artifacts -o json":
			return `{"spec":{"csi":{"driver":"blob.csi.azure.com"}}}`, nil
		case "get csinode -o json":
			return `{"items":[
				{"metadata":{"name":"storage-b"},"spec":{"drivers":[{"name":"blob.csi.azure.com"}]}},
				{"metadata":{"name":"worker"},"spec":{"drivers":null}},
				{"metadata":{"name":"storage-a"},"spec":{"drivers":[{"name":"blob.csi.azure.com"}]}}
			]}`, nil
		default:
			t.Fatalf("unexpected kubectl args: %v", args)
			return "", nil
		}
	})

	got, err := resolveHelperPodPlacement(context.Background(), runner, "team-a", "artifacts")
	if err != nil {
		t.Fatal(err)
	}
	required := got.Affinity.NodeAffinity["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)
	terms := required["nodeSelectorTerms"].([]any)
	if len(terms) != 2 {
		t.Fatalf("node selector terms = %d, want one OR term per compatible node", len(terms))
	}
	var nodeNames []string
	for _, rawTerm := range terms {
		fields := rawTerm.(map[string]any)["matchFields"].([]any)
		values := fields[0].(map[string]any)["values"].([]string)
		if len(values) != 1 {
			t.Fatalf("metadata.name values = %v, want exactly one Kubernetes-valid value", values)
		}
		nodeNames = append(nodeNames, values[0])
	}
	if !reflect.DeepEqual(nodeNames, []string{"storage-a", "storage-b"}) {
		t.Fatalf("compatible node terms = %v, want [storage-a storage-b]", nodeNames)
	}
}

func TestResolveHelperPodPlacementIntersectsPVTopologyWithCompatibleNodes(t *testing.T) {
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		switch strings.Join(args, " ") {
		case "-n team-a get pvc artifacts -o json":
			return `{"spec":{"volumeName":"pv-artifacts"},"status":{"phase":"Bound"}}`, nil
		case "get pv pv-artifacts -o json":
			return `{"spec":{"csi":{"driver":"blob.csi.azure.com"},"nodeAffinity":{"required":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"topology.kubernetes.io/zone","operator":"In","values":["zone-a"]}]},{"matchExpressions":[{"key":"topology.kubernetes.io/zone","operator":"In","values":["zone-b"]}]}]}}}}`, nil
		case "get csinode -o json":
			return `{"items":[
				{"metadata":{"name":"storage-b"},"spec":{"drivers":[{"name":"blob.csi.azure.com"}]}},
				{"metadata":{"name":"storage-a"},"spec":{"drivers":[{"name":"blob.csi.azure.com"}]}},
				{"metadata":{"name":"worker"},"spec":{"drivers":null}}
			]}`, nil
		default:
			t.Fatalf("unexpected kubectl args: %v", args)
			return "", nil
		}
	})

	got, err := resolveHelperPodPlacement(context.Background(), runner, "team-a", "artifacts")
	if err != nil {
		t.Fatal(err)
	}
	required := got.Affinity.NodeAffinity["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)
	terms := required["nodeSelectorTerms"].([]any)
	if len(terms) != 4 {
		t.Fatalf("node selector terms = %d, want 2 PV terms x 2 compatible nodes", len(terms))
	}
	var intersections []string
	for _, rawTerm := range terms {
		term := rawTerm.(map[string]any)
		expressions := term["matchExpressions"].([]any)
		zoneValues := expressions[0].(map[string]any)["values"].([]any)
		fields := term["matchFields"].([]any)
		nodeValues := fields[0].(map[string]any)["values"].([]string)
		if len(nodeValues) != 1 {
			t.Fatalf("metadata.name values = %v, want exactly one Kubernetes-valid value", nodeValues)
		}
		intersections = append(intersections, zoneValues[0].(string)+"/"+nodeValues[0])
	}
	want := []string{"zone-a/storage-a", "zone-a/storage-b", "zone-b/storage-a", "zone-b/storage-b"}
	if !reflect.DeepEqual(intersections, want) {
		t.Fatalf("PV/node intersections = %v, want %v", intersections, want)
	}
}

func TestResolveHelperPodPlacementLeavesUniversallyRegisteredCSIUnconstrained(t *testing.T) {
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		switch strings.Join(args, " ") {
		case "-n team-a get pvc artifacts -o json":
			return `{"spec":{"volumeName":"pv-artifacts"},"status":{"phase":"Bound"}}`, nil
		case "get pv pv-artifacts -o json":
			return `{"spec":{"csi":{"driver":"file.csi.azure.com"}}}`, nil
		case "get csinode -o json":
			return `{"items":[{"metadata":{"name":"node-a"},"spec":{"drivers":[{"name":"file.csi.azure.com"}]}},{"metadata":{"name":"node-b"},"spec":{"drivers":[{"name":"file.csi.azure.com"}]}}]}`, nil
		default:
			t.Fatalf("unexpected kubectl args: %v", args)
			return "", nil
		}
	})

	got, err := resolveHelperPodPlacement(context.Background(), runner, "team-a", "artifacts")
	if err != nil {
		t.Fatal(err)
	}
	if got.Affinity != nil {
		t.Fatalf("portable storage gained affinity: %#v", got.Affinity)
	}
}

func TestResolveHelperPodPlacementLeavesUnboundPVCForSchedulerBinding(t *testing.T) {
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		if strings.Join(args, " ") != "-n team-a get pvc artifacts -o json" {
			t.Fatalf("unexpected kubectl args: %v", args)
		}
		return `{"spec":{"storageClassName":"portable"},"status":{"phase":"Pending"}}`, nil
	})

	got, err := resolveHelperPodPlacement(context.Background(), runner, "team-a", "artifacts")
	if err != nil {
		t.Fatal(err)
	}
	if got.Affinity != nil {
		t.Fatalf("unbound PVC gained affinity: %#v", got.Affinity)
	}
}

func TestWaitForHelperPodTerminalIgnoresMixedFailedSchedulingReasons(t *testing.T) {
	podReads := 0
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		switch {
		case len(args) > 1 && args[0] == "get" && args[1] == "-n":
			podReads++
			if podReads == 1 {
				return "Pending", nil
			}
			return "Succeeded", nil
		case len(args) > 1 && args[0] == "get" && args[1] == "events":
			return `{"items":[{"type":"Warning","reason":"FailedScheduling","message":"0/3 nodes are available: 1 didn't match Pod's node affinity/selector, 2 Insufficient cpu, 1 had untolerated taint"}]}`, nil
		default:
			t.Fatalf("unexpected kubectl args: %v", args)
			return "", nil
		}
	})

	phase, err := waitForHelperPodTerminal(context.Background(), runner, "team-a", "tau-ls-run", 3*time.Second)
	if err != nil || phase != "Succeeded" {
		t.Fatalf("mixed scheduler warning became terminal: phase=%q err=%v", phase, err)
	}
}

func TestWaitForHelperPodTerminalIgnoresStaleWarningAfterScheduling(t *testing.T) {
	podReads := 0
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		switch {
		case len(args) > 1 && args[0] == "get" && args[1] == "-n":
			podReads++
			switch podReads {
			case 1:
				return "Pending", nil
			case 2:
				return "Running", nil
			default:
				return "Succeeded", nil
			}
		case len(args) > 1 && args[0] == "get" && args[1] == "events":
			return `{"items":[{"type":"Warning","reason":"FailedScheduling","message":"0/1 nodes are available: 1 didn't match Pod's node affinity/selector"}]}`, nil
		default:
			t.Fatalf("unexpected kubectl args: %v", args)
			return "", nil
		}
	})

	phase, err := waitForHelperPodTerminal(context.Background(), runner, "team-a", "tau-ls-run", 4*time.Second)
	if err != nil || phase != "Succeeded" {
		t.Fatalf("stale scheduler warning became terminal: phase=%q err=%v", phase, err)
	}
}

func TestWaitForHelperPodTerminalIncludesEventsAtTimeout(t *testing.T) {
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		switch {
		case len(args) > 1 && args[0] == "get" && args[1] == "-n":
			return "Pending", nil
		case len(args) > 1 && args[0] == "get" && args[1] == "events":
			return `{"items":[{"type":"Warning","reason":"FailedMount","message":"driver name blob.csi.azure.com not found in the list of registered CSI drivers"},{"type":"Warning","reason":"FailedScheduling","message":"0/2 nodes are available: 2 Insufficient cpu"}]}`, nil
		default:
			t.Fatalf("unexpected kubectl args: %v", args)
			return "", nil
		}
	})

	start := time.Now()
	_, err := waitForHelperPodTerminal(context.Background(), runner, "team-a", "tau-ls-run", 20*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "context deadline exceeded") || !strings.Contains(err.Error(), "FailedMount") || !strings.Contains(err.Error(), "FailedScheduling") {
		t.Fatalf("timeout diagnostic = %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("bounded timeout took %v", elapsed)
	}
}

func TestWaitForHelperPodTerminalUsesFailedPhaseAsTerminal(t *testing.T) {
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		switch {
		case len(args) > 1 && args[0] == "get" && args[1] == "-n":
			return "Failed", nil
		case len(args) > 1 && args[0] == "get" && args[1] == "events":
			return `{"items":[{"type":"Warning","reason":"FailedMount","message":"mount failed after retries"}]}`, nil
		default:
			t.Fatalf("unexpected kubectl args: %v", args)
			return "", nil
		}
	})

	phase, err := waitForHelperPodTerminal(context.Background(), runner, "team-a", "tau-ls-run", 10*time.Second)
	if phase != "Failed" || err == nil || !strings.Contains(err.Error(), "FailedMount") {
		t.Fatalf("failed phase result: phase=%q err=%v", phase, err)
	}
}

func TestPVCHelperPodNamePreservesUniqueSuffixForLongRuns(t *testing.T) {
	runName := strings.Repeat("very-long-run-", 8)
	first, err := pvcHelperPodName("tau-get", runName)
	if err != nil {
		t.Fatal(err)
	}
	second, err := pvcHelperPodName("tau-get", runName)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) > 63 || len(second) > 63 {
		t.Fatalf("helper names exceed DNS limit: %d %d", len(first), len(second))
	}
	if first == second {
		t.Fatalf("helper names collided: %q", first)
	}
}

func TestDecodePVCListLogsRequiresCompletionMarker(t *testing.T) {
	_, err := decodePVCListLogs(
		"/data/tau-workspaces/default/chaos-horizon/w128",
		"blob-training",
		pvcHelperListCompleteMarker+":tau-ls-chaos",
		"",
	)
	if err == nil || !strings.Contains(err.Error(), "missing its completion marker") {
		t.Fatalf("missing-marker error = %v", err)
	}
}

func TestDecodePVCListLogsAcceptsCompletedZeroEntryListing(t *testing.T) {
	marker := pvcHelperListCompleteMarker + ":tau-ls-chaos"
	entries, err := decodePVCListLogs(
		"/data/tau-workspaces/default/chaos-horizon/w128",
		"blob-training",
		marker,
		marker+"\n",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %v, want none", entries)
	}
}

func TestDecodePVCListLogsParsesEntriesBeforeCompletionMarker(t *testing.T) {
	marker := pvcHelperListCompleteMarker + ":tau-ls-chaos"
	encoded := func(value string) string {
		return base64.StdEncoding.EncodeToString([]byte(value))
	}
	entries, err := decodePVCListLogs(
		"/data/tau-workspaces/default/chaos-horizon/w128",
		"blob-training",
		marker,
		encoded("evidence_w128.json")+"\n"+
			encoded("rollout_w128.png")+"\n"+
			encoded("summary_w128.json")+"\n"+
			marker+"\n",
	)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"evidence_w128.json", "rollout_w128.png", "summary_w128.json"}
	if strings.Join(entries, "\n") != strings.Join(want, "\n") {
		t.Fatalf("entries = %v, want %v", entries, want)
	}
}

func TestPVCListHelperEnumeratesNestedDirectory(t *testing.T) {
	root := t.TempDir()
	for name, contents := range map[string]string{
		"metrics.json":                    `{"loss":1.25}`,
		"checkpoint/metadata/_METADATA":   "metadata",
		"checkpoint/state/array_0/shard0": "weights",
	} {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	logs, stderr, err := runPVCListHelper(t, root, 0, nil, true)
	if err != nil {
		t.Fatalf("helper failed: %v\nstderr:\n%s", err, stderr)
	}
	entries, err := decodePVCListLogs(root, "test-pvc", "test-complete", logs)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"checkpoint",
		"checkpoint/metadata",
		"checkpoint/metadata/_METADATA",
		"checkpoint/state",
		"checkpoint/state/array_0",
		"checkpoint/state/array_0/shard0",
		"metrics.json",
	}
	if strings.Join(entries, "\n") != strings.Join(want, "\n") {
		t.Fatalf("entries:\n%q\nwant:\n%q", entries, want)
	}
}

func TestPVCListHelperKeepsModelAndDatasetListingsShallow(t *testing.T) {
	root := t.TempDir()
	for name, contents := range map[string]string{
		"models/model-a/runs/run-1.json":         "{}",
		"datasets/fineweb/versions/v1/data.json": "{}",
	} {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, dir := range []string{"models", "datasets"} {
		listRoot := filepath.Join(root, dir)
		logs, stderr, err := runPVCListHelper(t, listRoot, 0, nil, false)
		if err != nil {
			t.Fatalf("%s helper failed: %v\nstderr:\n%s", dir, err, stderr)
		}
		entries, err := decodePVCListLogs(listRoot, "test-pvc", "test-complete", logs)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"models": "model-a", "datasets": "fineweb"}[dir]
		if strings.Join(entries, "\n") != want {
			t.Fatalf("%s entries = %q, want only direct child %q", dir, entries, want)
		}
	}
}

func TestPVCListHelperEnumeratesTrailingSlashPath(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "artifact.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs, stderr, err := runPVCListHelper(t, root+string(os.PathSeparator), 0, nil, true)
	if err != nil {
		t.Fatalf("helper failed: %v\nstderr:\n%s", err, stderr)
	}
	entries, err := decodePVCListLogs(root, "test-pvc", "test-complete", logs)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(entries, "\n") != "artifact.json" {
		t.Fatalf("entries = %q, want relative artifact.json", entries)
	}
}

func TestPVCListHelperAcceptsGenuinelyEmptyDirectory(t *testing.T) {
	root := t.TempDir()
	logs, stderr, err := runPVCListHelper(t, root, 0, nil, true)
	if err != nil {
		t.Fatalf("helper failed: %v\nstderr:\n%s", err, stderr)
	}
	entries, err := decodePVCListLogs(root, "test-pvc", "test-complete", logs)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %q, want none", entries)
	}
}

func TestPVCListHelperRetriesAfterSuppressedInitialListing(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "artifact.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	realFind, err := exec.LookPath("find")
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	findState := filepath.Join(t.TempDir(), "find-state")
	sleepState := filepath.Join(t.TempDir(), "sleep-state")
	fakeFind := filepath.Join(binDir, "find")
	findScript := `#!/bin/sh
if [ ! -e "$TAU_TEST_FIND_STATE" ]; then
  : >"$TAU_TEST_FIND_STATE"
  exit 0
fi
if [ ! -e "$TAU_TEST_SLEEP_STATE" ]; then
  exit 8
fi
exec "$TAU_TEST_REAL_FIND" "$@"
`
	if err := os.WriteFile(fakeFind, []byte(findScript), 0o700); err != nil {
		t.Fatal(err)
	}
	fakeSleep := filepath.Join(binDir, "sleep")
	if err := os.WriteFile(fakeSleep, []byte("#!/bin/sh\n: >\"$TAU_TEST_SLEEP_STATE\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	env := append(
		os.Environ(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"TAU_TEST_FIND_STATE="+findState,
		"TAU_TEST_SLEEP_STATE="+sleepState,
		"TAU_TEST_REAL_FIND="+realFind,
	)

	logs, stderr, err := runPVCListHelper(t, root, 12, env, true)
	if err != nil {
		t.Fatalf("helper failed: %v\nstderr:\n%s", err, stderr)
	}
	entries, err := decodePVCListLogs(root, "test-pvc", "test-complete", logs)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(entries, "\n") != "artifact.json" {
		t.Fatalf("entries = %q, want artifact.json", entries)
	}
}

func TestPVCListHelperRejectsDirectFilePath(t *testing.T) {
	file := filepath.Join(t.TempDir(), "metrics.json")
	if err := os.WriteFile(file, []byte(`{"loss":1.25}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runPVCListHelper(t, file, 0, nil, true)
	if err == nil {
		t.Fatal("helper unexpectedly treated a direct file path as a directory")
	}
	if !strings.Contains(stderr, pvcHelperNotFoundMarker) {
		t.Fatalf("stderr = %q, want %s", stderr, pvcHelperNotFoundMarker)
	}
}

func TestPVCListHelperRejectsMissingPath(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	_, stderr, err := runPVCListHelper(t, missing, 0, nil, true)
	if err == nil {
		t.Fatal("helper unexpectedly accepted a missing path")
	}
	if !strings.Contains(stderr, pvcHelperNotFoundMarker) {
		t.Fatalf("stderr = %q, want %s", stderr, pvcHelperNotFoundMarker)
	}
}

func TestPVCListHelperPreservesSpecialFilenames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows filenames cannot contain the newline fixture")
	}
	root := t.TempDir()
	names := []string{
		" leading-space",
		"-leading-dash",
		"embedded\nnewline",
		"quote'and$dollar",
		"subdir/tab\tname",
	}
	for _, name := range names {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("artifact"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	logs, stderr, err := runPVCListHelper(t, root, 0, nil, true)
	if err != nil {
		t.Fatalf("helper failed: %v\nstderr:\n%s", err, stderr)
	}
	entries, err := decodePVCListLogs(root, "test-pvc", "test-complete", logs)
	if err != nil {
		t.Fatal(err)
	}
	want := append([]string(nil), names...)
	want = append(want, "subdir")
	sort.Strings(want)
	if strings.Join(entries, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("entries = %q, want %q", entries, want)
	}
}

func TestPVCListHelperReportsEnumerationFailure(t *testing.T) {
	binDir := t.TempDir()
	fakeFind := filepath.Join(binDir, "find")
	if err := os.WriteFile(fakeFind, []byte("#!/bin/sh\nexit 7\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))

	_, stderr, err := runPVCListHelper(t, t.TempDir(), 0, env, true)
	if err == nil {
		t.Fatal("helper unexpectedly accepted a failed directory probe")
	}
	if !strings.Contains(stderr, pvcHelperListFailedMarker) {
		t.Fatalf("stderr = %q, want %s", stderr, pvcHelperListFailedMarker)
	}
}

func runPVCListHelper(t *testing.T, dir string, settleSeconds int, env []string, recursive bool) (string, string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("test executes a POSIX shell script")
	}
	args := []string{"-c", pvcListHelperScript(recursive), "helper", dir, "test-complete", strconv.Itoa(settleSeconds)}
	var lockDir string
	if recursive {
		lockDir = t.TempDir()
		args = append(args, filepath.Join(lockDir, "list.active"))
	}
	cmd := exec.Command("sh", args...)
	if env != nil {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if lockDir != "" {
		if entries, readErr := os.ReadDir(lockDir); readErr != nil || len(entries) != 0 {
			t.Fatalf("recursive list helper left files in lock dir: entries=%v err=%v", entries, readErr)
		}
	}
	return stdout.String(), stderr.String(), err
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mustWriteFile(t *testing.T, p string, data []byte, mode os.FileMode) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, data, mode))
	if runtime.GOOS != "windows" {
		must(t, os.Chmod(p, mode))
	}
}

func assertAbsent(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s should not exist: err=%v", p, err)
	}
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("%s not empty: entries=%v err=%v", dir, entries, err)
	}
}

func TestPVCListHelperShallowRemainsLockFree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	root, lockDir := t.TempDir(), t.TempDir()
	mustWriteFile(t, filepath.Join(root, "model-a"), []byte("ok"), 0o600)
	out, err := exec.Command("sh", "-c", pvcListHelperScript(false), "helper", root, "test-complete", "0", filepath.Join(lockDir, "unused.active")).Output()
	must(t, err)
	if entries, err := decodePVCListLogs(root, "test-pvc", "test-complete", string(out)); err != nil || strings.Join(entries, "\n") != "model-a" {
		t.Fatalf("entries = %q err=%v", entries, err)
	}
	assertEmptyDir(t, lockDir)
}

func TestHelperPodAndJobSecurityAndStartupSpec(t *testing.T) {
	spec := helperPodSpec{
		Name: "tau-dl-run-123", Namespace: "restricted-ws", LabelApp: "tau-pvc-stream",
		Image: pvcHelperImage, PVCName: "blob-training", Script: pvcStreamWatchdogScript(),
		ScriptArgs: []string{pvcStreamLockFile, strconv.Itoa(int(pvcStreamIdleTimeout.Seconds()))},
	}
	var pod helperPodObject
	podRaw, err := helperPodYAML(spec)
	must(t, err)
	must(t, yaml.Unmarshal(podRaw, &pod))
	var job helperJobObject
	jobRaw, err := helperJobYAML(spec, int(pvcStreamStartupDeadline.Seconds()), int(pvcStreamJobTTLAfterFinished.Seconds()))
	must(t, err)
	must(t, yaml.Unmarshal(jobRaw, &job))
	if job.APIVersion != "batch/v1" || job.Kind != "Job" || job.Spec.BackoffLimit != 0 ||
		job.Spec.TTLSecondsAfterFinished != int(pvcStreamJobTTLAfterFinished.Seconds()) ||
		job.Spec.ActiveDeadlineSeconds != int(pvcStreamStartupDeadline.Seconds()) ||
		job.Spec.Template.Spec.ActiveDeadlineSeconds != 0 || job.Spec.Template.Spec.RestartPolicy != "Never" {
		t.Fatalf("job spec = %+v", job.Spec)
	}
	uid := pvcHelperRestrictedID
	wantPodSC := &helperPodSecurityContext{
		RunAsNonRoot: boolPtr(true), RunAsUser: &uid, RunAsGroup: &uid, FSGroup: &uid,
		FSGroupChangePolicy: "OnRootMismatch", SeccompProfile: &k8sSeccompProfile{Type: "RuntimeDefault"},
	}
	wantCtrSC := &helperPodContainerSecurityContext{
		AllowPrivilegeEscalation: boolPtr(false), ReadOnlyRootFilesystem: boolPtr(true),
		RunAsNonRoot: boolPtr(true), RunAsUser: &uid, RunAsGroup: &uid,
		Capabilities: &k8sCapabilities{Drop: []string{"ALL"}}, SeccompProfile: &k8sSeccompProfile{Type: "RuntimeDefault"},
	}
	wantMounts := []helperPodVolumeMount{{Name: "data", MountPath: "/data"}, {Name: "tmp", MountPath: "/tmp"}}
	wantVols := []helperPodVolume{{Name: "data", PersistentVolumeClaim: &helperPodPVCSource{ClaimName: "blob-training"}}, {Name: "tmp", EmptyDir: &k8sEmptyDir{}}}
	for label, ps := range map[string]helperPodPodSpec{"Pod": pod.Spec, "Job": job.Spec.Template.Spec} {
		if !reflect.DeepEqual(ps.SecurityContext, wantPodSC) || len(ps.Containers) != 1 || ps.Containers[0].Name != "helper" ||
			!reflect.DeepEqual(ps.Containers[0].SecurityContext, wantCtrSC) ||
			!reflect.DeepEqual(ps.Containers[0].VolumeMounts, wantMounts) || !reflect.DeepEqual(ps.Volumes, wantVols) {
			t.Fatalf("%s: restricted PSA spec mismatch:\n%+v", label, ps)
		}
	}
}

func testPodListJSON(name, phase string) string {
	if name == "" {
		return `{"items":[]}`
	}
	return `{"items":[{"metadata":{"name":"` + name + `"},"status":{"phase":"` + phase + `"}}]}`
}

func TestWaitForHelperPodAndJobPod(t *testing.T) {
	reads := 0
	if phase, err := waitForHelperPodPhase(context.Background(), rawRunnerFunc(func(context.Context, []string, []byte) (string, error) {
		reads++
		return []string{"Pending", "Running"}[min(reads-1, 1)], nil
	}), "team-a", "tau-dl-run", 3*time.Second, "Running"); err != nil || phase != "Running" {
		t.Fatalf("pod phase = (%q, %v)", phase, err)
	}
	if _, err := waitForHelperPodPhase(context.Background(), rawRunnerFunc(func(context.Context, []string, []byte) (string, error) { return "Succeeded", nil }), "team-a", "tau-dl-run", 3*time.Second, "Running"); err == nil {
		t.Fatal("expected error for early Succeeded")
	}
	for _, tc := range []struct {
		name, events, wantPod, wantErr string
		timeout                        time.Duration
		pods                           []string
	}{
		{"pending->running", "", "tau-dl-run-abcde", "", 2 * time.Second, []string{testPodListJSON("", ""), testPodListJSON("tau-dl-run-abcde", "Pending"), testPodListJSON("tau-dl-run-abcde", "Running")}},
		{"failed pod events", `{"items":[{"type":"Warning","reason":"FailedMount","message":"mount error"}]}`, "", "FailedMount", 2 * time.Second, []string{testPodListJSON("tau-dl-run-fail", "Failed")}},
		{"early succeeded", "", "", "phase=Succeeded", 2 * time.Second, []string{testPodListJSON("tau-dl-run-done", "Succeeded")}},
		{"timeout job events", `{"items":[{"type":"Warning","reason":"FailedCreate","message":"quota exceeded"}]}`, "", "quota exceeded", 25 * time.Millisecond, []string{testPodListJSON("", "")}},
	} {
		idx := 0
		r := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
			if len(args) > 1 && args[1] == "events" {
				return tc.events, nil
			}
			if strings.Join(args, " ") != "get pods -n team-a -l job-name=tau-dl-run -o json" {
				t.Fatalf("unexpected args: %v", args)
			}
			resp := tc.pods[min(idx, len(tc.pods)-1)]
			idx++
			return resp, nil
		})
		pod, err := waitForHelperJobPodRunningWithInterval(context.Background(), r, "team-a", "tau-dl-run", tc.timeout, 5*time.Millisecond)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("%s: err = %v, want %q", tc.name, err, tc.wantErr)
			}
		} else if err != nil || pod != tc.wantPod {
			t.Fatalf("%s: got (%q, %v)", tc.name, pod, err)
		}
	}
}

func TestRunWithPVCStreamHelperJobLifecycleAndCleanup(t *testing.T) {
	for _, tc := range []struct {
		name               string
		pods               []string
		timeout            time.Duration
		deleteErr          error
		wantRun, wantPatch bool
		wantErrs           []string
	}{
		{"happy path", []string{testPodListJSON("helper-pod-1", "Pending"), testPodListJSON("helper-pod-1", "Running")}, 2 * time.Second, nil, true, true, nil},
		{"startup timeout + cleanup err", []string{testPodListJSON("helper-pod-pending", "Pending")}, 25 * time.Millisecond, errors.New("delete forbidden"), false, false, []string{"context deadline exceeded", "delete forbidden"}},
		{"cleanup err after transfer", []string{testPodListJSON("helper-pod-1", "Running")}, 2 * time.Second, errors.New("apiserver unavailable"), true, true, []string{"apiserver unavailable"}},
	} {
		var calls []string
		var appliedJob helperJobObject
		podIdx := 0
		r := rawRunnerFunc(func(_ context.Context, args []string, stdin []byte) (string, error) {
			calls = append(calls, strings.Join(args, " "))
			switch {
			case len(args) >= 4 && args[2] == "get" && args[3] == "pvc":
				return `{"spec":{"storageClassName":"portable"},"status":{"phase":"Pending"}}`, nil
			case args[0] == "apply":
				return "job.batch/created\n", yaml.Unmarshal(stdin, &appliedJob)
			case args[0] == "get" && args[1] == "pods":
				resp := tc.pods[min(podIdx, len(tc.pods)-1)]
				podIdx++
				return resp, nil
			case args[0] == "get" && args[1] == "events":
				return `{"items":[]}`, nil
			case args[0] == "patch" && args[1] == "job":
				return "job.batch/patched\n", nil
			case args[0] == "delete" && args[1] == "job":
				return "", tc.deleteErr
			default:
				t.Fatalf("unexpected args: %v", args)
				return "", nil
			}
		})
		ranPod := ""
		err := runWithPVCStreamHelperJob(context.Background(), r, "team-a", "tau-get", "demo", "blob-training", "tau-pvc-get", tc.timeout, 5*time.Millisecond, func(podName string) error {
			ranPod = podName
			if !strings.Contains(calls[len(calls)-1], "patch job -n team-a") {
				t.Fatalf("deadline not cleared before runFn: %v", calls)
			}
			return nil
		})
		if len(tc.wantErrs) == 0 {
			must(t, err)
		}
		for _, sub := range tc.wantErrs {
			if err == nil || !strings.Contains(err.Error(), sub) {
				t.Fatalf("%s: err=%v, want %q", tc.name, err, sub)
			}
		}
		joined, delCall := strings.Join(calls, "\n"), calls[len(calls)-1]
		sawPatch := strings.Contains(joined, `patch job`) && strings.Contains(joined, `{"spec":{"activeDeadlineSeconds":null}}`)
		if tc.wantRun != (ranPod == "helper-pod-1") || appliedJob.Kind != "Job" ||
			appliedJob.Spec.ActiveDeadlineSeconds != int(pvcStreamStartupDeadline.Seconds()) ||
			appliedJob.Spec.Template.Spec.ActiveDeadlineSeconds != 0 ||
			sawPatch != tc.wantPatch || !strings.Contains(delCall, "--cascade=background") || strings.Contains(delCall, "--propagation-policy") {
			t.Fatalf("%s: ranPod=%q sawPatch=%v delCall=%q job=%+v", tc.name, ranPod, sawPatch, delCall, appliedJob.Spec)
		}
	}
}

func TestPVCFileStreamHelperScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	srcDir, lockDir := t.TempDir(), t.TempDir()
	lockFile := filepath.Join(lockDir, "file-stream.active")
	binPayload := append([]byte{0x00, 0x01, 0x02, 0x0a, 0xff, 0xfe, 'T', 'A', 'U'}, []byte("\n"+pvcHelperGetEndMarker+"\n")...)
	for _, tc := range []struct {
		file    string
		content []byte
		missing bool
	}{{"weights.bin", binPayload, false}, {"empty.bin", nil, false}, {"missing.bin", nil, true}} {
		p := filepath.Join(srcDir, tc.file)
		if !tc.missing {
			mustWriteFile(t, p, tc.content, 0o600)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var buf bytes.Buffer
		n, err := streamPVCFileCommand(cancel, exec.CommandContext(ctx, "sh", "-c", pvcFileStreamHelperScript(), "helper", p, lockFile), p, "test-pvc", &buf)
		cancel()
		if tc.missing {
			if err == nil || !strings.Contains(err.Error(), "result artifact not found at ") {
				t.Fatalf("missing err = %v", err)
			}
			continue
		}
		if err != nil || n != int64(len(tc.content)) || !bytes.Equal(buf.Bytes(), tc.content) {
			t.Fatalf("%s: got (%d, %v, %v)", tc.file, n, buf.Bytes(), err)
		}
		assertAbsent(t, lockFile)
	}

	// Stream 2 MiB binary file directly to dir dest + truncated remote failure preserves existing file.
	largeFile, destDir := filepath.Join(srcDir, "large-ckpt.bin"), t.TempDir()
	wantLarge := bytes.Repeat([]byte{0xde, 0xad, 0xbe, 0xef, '\n', 0x00, 0x7f, 0x80}, 256*1024)
	mustWriteFile(t, largeFile, wantLarge, 0o600)
	lCtx, lCancel := context.WithCancel(context.Background())
	savedPath, totalBytes, err := streamPVCFileCommandToDest(lCancel, exec.CommandContext(lCtx, "sh", "-c", pvcFileStreamHelperScript(), "helper", largeFile, lockFile), "/data/run/large-ckpt.bin", "test-pvc", destDir)
	lCancel()
	if err != nil || savedPath != filepath.Join(destDir, "large-ckpt.bin") || totalBytes != int64(len(wantLarge)) {
		t.Fatalf("large stream = (%q, %d, %v)", savedPath, totalBytes, err)
	}
	if got, err := os.ReadFile(savedPath); err != nil || !bytes.Equal(got, wantLarge) {
		t.Fatalf("large mismatch: len=%d err=%v", len(got), err)
	}
	existingDest := filepath.Join(destDir, "existing.bin")
	mustWriteFile(t, existingDest, []byte("last-good"), 0o600)
	fCtx, fCancel := context.WithCancel(context.Background())
	_, _, failErr := streamPVCFileCommandToDest(fCancel, exec.CommandContext(fCtx, "sh", "-c", "printf '%s 100\\npartial' \"$1\" && exit 1", "helper", pvcHelperGetBeginMarker), "/data/run/existing.bin", "test-pvc", existingDest)
	fCancel()
	if failErr == nil {
		t.Fatal("expected error for truncated remote stream")
	}
	assertFiles(t, map[string]string{existingDest: "last-good"})
}

func TestPVCStreamWatchdogKeepsActiveTransferAliveAndCleansUpIdle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	realSleep, err := exec.LookPath("sleep")
	must(t, err)
	binDir, lockDir := t.TempDir(), t.TempDir()
	mustWriteFile(t, filepath.Join(binDir, "sleep"), []byte("#!/bin/sh\nexec \"$TAU_TEST_REAL_SLEEP\" 0.05\n"), 0o700)
	env := append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"), "TAU_TEST_REAL_SLEEP="+realSleep)
	lockFile := filepath.Join(lockDir, "tau-stream.active")

	holder := exec.Command(realSleep, "30")
	must(t, holder.Start())
	defer func() { _ = holder.Process.Kill(); _ = holder.Wait() }()
	mustWriteFile(t, lockFile, []byte(strconv.Itoa(holder.Process.Pid)+" 1\n"), 0o600)

	watchdog := exec.Command("sh", "-c", pvcStreamWatchdogScript(), "helper", lockFile, "3")
	watchdog.Env = env
	must(t, watchdog.Start())
	done := make(chan error, 1)
	go func() { done <- watchdog.Wait() }()

	// Advancing tokens keep watchdog alive past idle_seconds (3 * 50ms); stalling exits cleanly.
	for seq := 2; seq <= 7; seq++ {
		select {
		case err := <-done:
			t.Fatalf("exited early at seq=%d: %v", seq, err)
		case <-time.After(60 * time.Millisecond):
			mustWriteFile(t, lockFile+".tmp", []byte(strconv.Itoa(holder.Process.Pid)+" "+strconv.Itoa(seq)+"\n"), 0o600)
			must(t, os.Rename(lockFile+".tmp", lockFile))
		}
	}
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(3 * time.Second):
		_ = watchdog.Process.Kill()
		t.Fatal("watchdog did not exit when progress stalled")
	}
	// Dead holder cleans stale lock; missing lock exits cleanly.
	_ = holder.Process.Kill()
	_ = holder.Wait()
	for _, lf := range []string{lockFile, filepath.Join(lockDir, "abandoned.active")} {
		cmd := exec.Command("sh", "-c", pvcStreamWatchdogScript(), "helper", lf, "2")
		cmd.Env = env
		must(t, cmd.Run())
	}
	assertAbsent(t, lockFile)
}

func TestStreamProgressHeartbeatUpdatesHelperLockFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	realCat, err := exec.LookPath("cat")
	must(t, err)
	realBase64, err := exec.LookPath("base64")
	must(t, err)
	for _, tc := range []struct {
		name, tool, wrapper string
		run                 func(t *testing.T, workDir, lockFile string, env []string)
	}{
		{"file stream", "cat",
			"#!/bin/sh\nfor c in aaa bbb ccc; do printf '%s' \"$c\"; sleep 0.08 </dev/null; \"$TAU_TEST_REAL_CAT\" \"$TAU_TEST_LOCK_FILE\" >>\"$TAU_TEST_OBSERVED\"; done\n",
			func(t *testing.T, workDir, lockFile string, env []string) {
				src := filepath.Join(workDir, "checkpoint")
				mustWriteFile(t, src, []byte("aaabbbccc"), 0o600)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				cmd := exec.CommandContext(ctx, "sh", "-c", pvcFileStreamHelperScript(), "helper", src, lockFile)
				cmd.Env = env
				var out bytes.Buffer
				if n, err := streamPVCFileCommandWithHeartbeat(cancel, cmd, src, "test-pvc", &out, 20*time.Millisecond); err != nil || n != 9 || out.String() != "aaabbbccc" {
					t.Fatalf("got (%d, %q, %v)", n, out.String(), err)
				}
			}},
		{"recursive listing", "base64",
			"#!/bin/sh\nout=$(\"$TAU_TEST_REAL_BASE64\" \"$@\")\nstatus=$?\nprintf '%s\\n' \"$out\"\nsleep 0.08 </dev/null\n\"$TAU_TEST_REAL_CAT\" \"$TAU_TEST_LOCK_FILE\" >>\"$TAU_TEST_OBSERVED\"\nexit \"$status\"\n",
			func(t *testing.T, workDir, lockFile string, env []string) {
				srcDir := filepath.Join(workDir, "src")
				for _, name := range []string{"a.bin", "b.bin", "c.bin"} {
					mustWriteFile(t, filepath.Join(srcDir, name), []byte("x"), 0o600)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				cmd := exec.CommandContext(ctx, "sh", "-c", pvcListHelperScript(true), "helper", srcDir, "test-complete", "0", lockFile)
				cmd.Env = env
				if entries, err := runPVCListCommandWithHeartbeat(cancel, cmd, srcDir, "test-pvc", "test-complete", 20*time.Millisecond); err != nil || !reflect.DeepEqual(entries, []string{"a.bin", "b.bin", "c.bin"}) {
					t.Fatalf("entries = %v err=%v", entries, err)
				}
			}},
		{"tar directory stream", "tar",
			"#!/bin/sh\nfor p in \"$TAU_TEST_PART1\" \"$TAU_TEST_PART2\" \"$TAU_TEST_PART3\"; do \"$TAU_TEST_REAL_CAT\" \"$p\"; sleep 0.08 </dev/null; \"$TAU_TEST_REAL_CAT\" \"$TAU_TEST_LOCK_FILE\" >>\"$TAU_TEST_OBSERVED\"; done\n",
			func(t *testing.T, workDir, lockFile string, env []string) {
				archive := makeTarArchive(t, []tarTestEntry{regTar("weights.bin", "payload", 0o644)})
				srcDir, dest := filepath.Join(workDir, "src"), filepath.Join(workDir, "dest")
				mustWriteFile(t, filepath.Join(srcDir, "weights.bin"), []byte("payload"), 0o600)
				c1, c2 := len(archive)/3, (2*len(archive))/3
				for i, chunk := range [][]byte{archive[:c1], archive[c1:c2], archive[c2:]} {
					p := filepath.Join(workDir, "p"+strconv.Itoa(i+1)+".tar")
					mustWriteFile(t, p, chunk, 0o600)
					env = append(env, "TAU_TEST_PART"+strconv.Itoa(i+1)+"="+p)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				cmd := exec.CommandContext(ctx, "sh", "-c", pvcStreamHelperScript(), "helper", srcDir, "0", lockFile)
				cmd.Env = env
				if files, total, err := streamTarCommandToDestWithHeartbeat(cancel, cmd, srcDir, "test-pvc", dest, 20*time.Millisecond); err != nil || files != 1 || total != int64(len("payload")) {
					t.Fatalf("got (%d, %d, %v)", files, total, err)
				}
				assertFiles(t, map[string]string{filepath.Join(dest, "weights.bin"): "payload"})
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir, lockDir, binDir := t.TempDir(), t.TempDir(), t.TempDir()
			lockFile, observed := filepath.Join(lockDir, "stream.active"), filepath.Join(workDir, "observed")
			mustWriteFile(t, filepath.Join(binDir, tc.tool), []byte(tc.wrapper), 0o700)
			env := append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"), "TAU_TEST_REAL_CAT="+realCat, "TAU_TEST_REAL_BASE64="+realBase64, "TAU_TEST_LOCK_FILE="+lockFile, "TAU_TEST_OBSERVED="+observed)
			tc.run(t, workDir, lockFile, env)
			raw, err := os.ReadFile(observed)
			must(t, err)
			lines, maxSeq := strings.Split(strings.TrimSpace(string(raw)), "\n"), 0
			for _, line := range lines {
				if fields := strings.Fields(line); len(fields) == 2 {
					if seq, err := strconv.Atoi(fields[1]); err == nil {
						maxSeq = max(maxSeq, seq)
					}
				}
			}
			if len(lines) < 2 || maxSeq < 2 {
				t.Fatalf("heartbeat did not advance beyond 1:\n%s", string(raw))
			}
			assertEmptyDir(t, lockDir)
		})
	}
}

func TestPVCObjectTypeProbeScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	root := t.TempDir()
	extlessFile, dottedDir := filepath.Join(root, "checkpoint"), filepath.Join(root, "results.v2")
	nestedFile := filepath.Join(dottedDir, "metrics.json")
	mustWriteFile(t, extlessFile, []byte("weights"), 0o600)
	mustWriteFile(t, nestedFile, []byte("{}"), 0o600)
	for _, tc := range []struct {
		path string
		want pvcObjectType
	}{{extlessFile, pvcObjectTypeFile}, {dottedDir, pvcObjectTypeDir}, {nestedFile, pvcObjectTypeFile}, {filepath.Join(root, "missing"), pvcObjectTypeMissing}} {
		out, err := exec.Command("sh", "-c", pvcObjectTypeProbeScript(), "helper", tc.path).Output()
		must(t, err)
		if got, err := parsePVCObjectType(string(out)); err != nil || got != tc.want {
			t.Fatalf("parse(%q) = (%q, %v), want %q", string(out), got, err, tc.want)
		}
	}
	for _, bad := range []string{"garbage", pvcObjectTypePrefix + "weird"} {
		if _, err := parsePVCObjectType(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}

type tarTestEntry struct {
	hdr  tar.Header
	body []byte
}

func regTar(name, body string, mode int64) tarTestEntry {
	return tarTestEntry{hdr: tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: mode}, body: []byte(body)}
}

func makeTarArchive(t *testing.T, entries []tarTestEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := e.hdr
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		must(t, tw.WriteHeader(&hdr))
		_, err := tw.Write(e.body)
		must(t, err)
	}
	must(t, tw.Close())
	return buf.Bytes()
}

func assertErr(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil || (substr != "" && !strings.Contains(err.Error(), substr)) {
		t.Fatalf("err = %v, want substring %q", err, substr)
	}
}

func assertFiles(t *testing.T, want map[string]string) {
	t.Helper()
	for p, w := range want {
		if got, err := os.ReadFile(p); err != nil || string(got) != w {
			t.Fatalf("%s = %q (err=%v), want %q", p, got, err, w)
		}
	}
}

func assertModes(t *testing.T, want map[string]os.FileMode) {
	t.Helper()
	if runtime.GOOS != "windows" {
		for p, m := range want {
			if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != m {
				t.Fatalf("%s mode = %v (err=%v), want %04o", p, fi, err, m)
			}
		}
	}
}

func assertNoStageDirs(t *testing.T, dest string) {
	t.Helper()
	entries, err := os.ReadDir(dest)
	must(t, err)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tarStageDirPrefix) || e.Name() == tarDestLockFilename {
			t.Fatalf("leftover tar internal entry in %s: %s", dest, e.Name())
		}
	}
}

func TestExtractTarStreamModesUnsafeEntriesAndSymlinks(t *testing.T) {
	binPayload := "\x00\x01\xff\xfeOK"
	archive := makeTarArchive(t, []tarTestEntry{
		{hdr: tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o755}},
		regTar("./metrics.json", `{"loss":0.5}`, 0o644),
		regTar("./nested/weights.bin", binPayload, 0o600),
		regTar("./scripts/run.sh", "#!/bin/sh\necho hi\n", 0o4755),
		regTar("./foo..bar/model..v1.bin", "v1", 0o644),
		{hdr: tar.Header{Name: "./empty/", Typeflag: tar.TypeDir, Mode: 0o755}},
	})
	dest := filepath.Join(t.TempDir(), "out")
	wantBytes := int64(len(`{"loss":0.5}`) + len(binPayload) + len("#!/bin/sh\necho hi\n") + len("v1"))
	if files, total, err := extractTarStream(bytes.NewReader(archive), dest); err != nil || files != 4 || total != wantBytes {
		t.Fatalf("got (%d, %d, %v), want (4, %d, nil)", files, total, err, wantBytes)
	}
	assertFiles(t, map[string]string{filepath.Join(dest, "nested", "weights.bin"): binPayload, filepath.Join(dest, "foo..bar", "model..v1.bin"): "v1"})
	if fi, err := os.Stat(filepath.Join(dest, "empty")); err != nil || !fi.IsDir() {
		t.Fatalf("empty dir = %v err=%v", fi, err)
	}
	assertModes(t, map[string]os.FileMode{filepath.Join(dest, "metrics.json"): 0o644})
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(filepath.Join(dest, "scripts", "run.sh")); err != nil || fi.Mode() != 0o755 {
			t.Fatalf("run.sh mode = %v, want 0755 (setuid stripped)", fi)
		}
	}

	// Unsafe entries + forged recovery/lock entries + corrupt archive.
	var unsafe []tarTestEntry
	for _, n := range []string{
		"", "/etc/passwd", "../escape.txt", "./../escape.txt", "sub/../escape.txt", "sub/../../escape.txt",
		`sub\file.txt`, ".", "./.",
		".tau-stage-forged/commit-journal.json", "./.tau-stage-forged/payload/x", ".TAU-STAGE-forged/x",
		".tau-dest.lock", "./.TAU-DEST.LOCK", ".tau-dest.lock/nested.txt",
	} {
		unsafe = append(unsafe, regTar(n, "x", 0o644))
	}
	for _, h := range []tar.Header{
		{Name: "..", Typeflag: tar.TypeDir, Mode: 0o755}, {Name: "sub/..", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: ".tau-stage-forged/", Typeflag: tar.TypeDir, Mode: 0o755}, {Name: ".tau-dest.lock/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}, {Name: "rel", Typeflag: tar.TypeSymlink, Linkname: "../escape.txt"},
		{Name: "in", Typeflag: tar.TypeSymlink, Linkname: "metrics.json"}, {Name: "hard", Typeflag: tar.TypeLink, Linkname: "other"},
		{Name: "pipe", Typeflag: tar.TypeFifo, Mode: 0o644}, {Name: "dev", Typeflag: tar.TypeChar, Mode: 0o644}, {Name: "blk", Typeflag: tar.TypeBlock, Mode: 0o644},
	} {
		unsafe = append(unsafe, tarTestEntry{hdr: h})
	}
	for _, entry := range unsafe {
		parent := t.TempDir()
		_, _, err := extractTarStream(bytes.NewReader(makeTarArchive(t, []tarTestEntry{entry})), filepath.Join(parent, "dest"))
		assertErr(t, err, "")
		assertAbsent(t, filepath.Join(parent, "escape.txt"))
	}
	// Forged recovery journal archive must not install metadata or delete unrelated files on next download.
	forgedDest := t.TempDir()
	unrelated := filepath.Join(forgedDest, "unrelated.txt")
	mustWriteFile(t, unrelated, []byte("keep"), 0o644)
	forgedArchive := makeTarArchive(t, []tarTestEntry{
		regTar(".tau-stage-forged/commit-journal.json", `{"version":1,"stage_name":".tau-stage-forged","files":[{"rel":"unrelated.txt","had_existing":false}]}`, 0o644),
		{hdr: tar.Header{Name: ".tau-stage-forged/payload/", Typeflag: tar.TypeDir, Mode: 0o755}},
	})
	_, _, err := extractTarStream(bytes.NewReader(forgedArchive), forgedDest)
	assertErr(t, err, "unsafe tar path")
	_, _, err = extractTarStream(bytes.NewReader([]byte("not-a-tar")), forgedDest)
	assertErr(t, err, "")
	assertFiles(t, map[string]string{unrelated: "keep"})
	assertNoStageDirs(t, forgedDest)

	// Pre-existing symlinks in dest (root, external/internal/dangling dir, target file).
	if runtime.GOOS == "windows" {
		return
	}
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	mustWriteFile(t, secret, []byte("original"), 0o644)
	symArchive := makeTarArchive(t, []tarTestEntry{regTar("sub/secret.txt", "pwned", 0o644)})
	for _, tc := range []struct {
		mkdir, target, link string
		isRoot              bool
	}{
		{"", outside, "dest-link", true}, {"", outside, "sub", false}, {"real", "real", "sub", false},
		{"", filepath.Join(outside, "missing"), "sub", false}, {"sub", secret, filepath.Join("sub", "secret.txt"), false},
	} {
		base := t.TempDir()
		if tc.mkdir != "" {
			must(t, os.MkdirAll(filepath.Join(base, tc.mkdir), 0o755))
		}
		linkPath := filepath.Join(base, tc.link)
		must(t, os.Symlink(tc.target, linkPath))
		d := base
		if tc.isRoot {
			d = linkPath
		}
		_, _, err := extractTarStream(bytes.NewReader(symArchive), d)
		assertErr(t, err, "")
	}
	assertFiles(t, map[string]string{secret: "original"})
}

func TestPVCStreamHelperRetriesAfterDelayedBlobFuseVisibility(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	root, binDir, stateDir := t.TempDir(), t.TempDir(), t.TempDir()
	realFind, err := exec.LookPath("find")
	must(t, err)
	mustWriteFile(t, filepath.Join(binDir, "find"), []byte("#!/bin/sh\nif [ ! -e \"$TAU_TEST_FIND_STATE\" ]; then : >\"$TAU_TEST_FIND_STATE\"; exit 0; fi\nif [ ! -e \"$TAU_TEST_SLEEP_STATE\" ]; then exit 8; fi\nexec \"$TAU_TEST_REAL_FIND\" \"$@\"\n"), 0o700)
	mustWriteFile(t, filepath.Join(binDir, "sleep"), []byte("#!/bin/sh\nprintf '{\"visible\":true}' >\"$TAU_TEST_ROOT/artifact.json\"\n: >\"$TAU_TEST_SLEEP_STATE\"\n"), 0o700)
	lockFile := filepath.Join(stateDir, "stream.active")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", pvcStreamHelperScript(), "helper", root, "12", lockFile)
	cmd.Env = append(os.Environ(), "COPYFILE_DISABLE=1", "PATH="+binDir+":"+os.Getenv("PATH"),
		"TAU_TEST_FIND_STATE="+filepath.Join(stateDir, "find"), "TAU_TEST_SLEEP_STATE="+filepath.Join(stateDir, "sleep"),
		"TAU_TEST_REAL_FIND="+realFind, "TAU_TEST_ROOT="+root)
	dest := filepath.Join(t.TempDir(), "downloaded")
	if files, total, err := streamTarCommandToDest(cancel, cmd, root, "blob-training", dest); err != nil || files != 1 || total != int64(len(`{"visible":true}`)) {
		t.Fatalf("got (%d, %d, %v)", files, total, err)
	}
	assertFiles(t, map[string]string{filepath.Join(dest, "artifact.json"): `{"visible":true}`})
	assertAbsent(t, lockFile)

	mCtx, mCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer mCancel()
	missingPath := filepath.Join(t.TempDir(), "does-not-exist")
	_, _, err = streamTarCommandToDest(mCancel, exec.CommandContext(mCtx, "sh", "-c", pvcStreamHelperScript(), "helper", missingPath, "0", lockFile), missingPath, "blob-training", filepath.Join(t.TempDir(), "m"))
	assertErr(t, err, "result directory not found")
}

func TestPVCStreamHelperTeardownWithPendingHeartbeatRename(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell and FIFO test")
	}
	realMV, err := exec.LookPath("mv")
	must(t, err)
	realRM, err := exec.LookPath("rm")
	must(t, err)
	realTar, err := exec.LookPath("tar")
	must(t, err)
	for _, test := range []struct {
		name string
		exit int
	}{{"success", 0}, {"error", 17}, {"signal", 143}} {
		t.Run(test.name, func(t *testing.T) {
			root, binDir, stateDir := t.TempDir(), t.TempDir(), t.TempDir()
			lockFile := filepath.Join(stateDir, "stream.active")
			mustWriteFile(t, filepath.Join(root, "sample.txt"), []byte("stream bytes"), 0o600)
			for _, name := range []string{"ready", "release", "done"} {
				out, err := exec.Command("mkfifo", filepath.Join(binDir, name)).CombinedOutput()
				if err != nil {
					t.Fatalf("mkfifo: %v: %s", err, out)
				}
			}
			// Park a real rename after the heartbeat has written its temporary file.
			// Release it immediately after cleanup unlinks the first of its two paths.
			mustWriteFile(t, filepath.Join(binDir, "mv"), []byte(`#!/bin/sh
case "$2" in
  "$TAU_TEST_LOCK".hb.*)
    printf 'ready\n' >"$TAU_TEST_BIN/ready"
    read -r _ <"$TAU_TEST_BIN/release"
    "$TAU_TEST_MV" "$@"
    printf 'done\n' >"$TAU_TEST_BIN/done"
    ;;
  *) exec "$TAU_TEST_MV" "$@" ;;
esac
`), 0o700)
			mustWriteFile(t, filepath.Join(binDir, "rm"), []byte(`#!/bin/sh
for arg do
  [ "$arg" != -f ] || continue
  "$TAU_TEST_RM" -f "$arg" || exit
  case "$arg" in
    "$TAU_TEST_LOCK"|"$TAU_TEST_LOCK".hb.*)
      if [ ! -e "$TAU_TEST_BIN/interleaved" ]; then
        : >"$TAU_TEST_BIN/interleaved"
        printf 'release\n' >"$TAU_TEST_BIN/release"
        read -r _ <"$TAU_TEST_BIN/done"
      fi ;;
  esac
done
`), 0o700)
			mustWriteFile(t, filepath.Join(binDir, "tar"), []byte(`#!/bin/sh
read -r _ <"$TAU_TEST_BIN/ready"
case "$TAU_TEST_MODE" in
  error) exit 17 ;;
  signal) read -r main_pid _ <"$TAU_TEST_LOCK"; kill -TERM "$main_pid" ;;
  *) exec "$TAU_TEST_TAR" "$@" ;;
esac
`), 0o700)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "sh", "-c", pvcStreamHelperScript(), "helper", root, "0", lockFile)
			cmd.Stdin = strings.NewReader("\n")
			cmd.Env = append(os.Environ(), "COPYFILE_DISABLE=1", "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"TAU_TEST_LOCK="+lockFile, "TAU_TEST_BIN="+binDir, "TAU_TEST_MODE="+test.name,
				"TAU_TEST_MV="+realMV, "TAU_TEST_RM="+realRM, "TAU_TEST_TAR="+realTar)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			cmd.WaitDelay = time.Second
			output, err := cmd.Output()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != test.exit || (test.exit == 0 && err != nil) {
				t.Fatalf("wanted exit %d, got %v (%v): %s", test.exit, cmd.ProcessState, err, &stderr)
			}
			if test.exit == 0 {
				dest := filepath.Join(t.TempDir(), "output")
				if files, total, err := extractTarStream(bytes.NewReader(output), dest); err != nil || files != 1 || total != 12 {
					t.Fatalf("stream got (%d, %d, %v)", files, total, err)
				}
				assertFiles(t, map[string]string{filepath.Join(dest, "sample.txt"): "stream bytes"})
			}
			assertFiles(t, map[string]string{filepath.Join(binDir, "interleaved"): ""})
			if entries, err := os.ReadDir(stateDir); err != nil || len(entries) != 0 {
				t.Fatalf("stream state after teardown = %v, %v; want no lock, temporary publish, or probe", entries, err)
			}
		})
	}
}

func TestExtractTarStreamFailureCollisionsRollbackAndPermissions(t *testing.T) {
	// Truncated stream & non-zero remote tar preserve existing checkpoint.
	dest := t.TempDir()
	ckpt := filepath.Join(dest, "checkpoint", "weights.bin")
	mustWriteFile(t, ckpt, []byte("last-good"), 0o644)
	full := makeTarArchive(t, []tarTestEntry{{hdr: tar.Header{Name: "checkpoint/weights.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: bytes.Repeat([]byte("A"), 4096)}})
	_, _, err := extractTarStream(bytes.NewReader(full[:1024]), dest)
	assertErr(t, err, "")
	assertFiles(t, map[string]string{ckpt: "last-good"})
	assertNoStageDirs(t, dest)
	if runtime.GOOS != "windows" {
		af := filepath.Join(t.TempDir(), "partial.tar")
		mustWriteFile(t, af, full, 0o600)
		ctx, cancel := context.WithCancel(context.Background())
		_, _, err = streamTarCommandToDest(cancel, exec.CommandContext(ctx, "sh", "-c", "cat \"$1\" && exit 1", "helper", af), "/data/run", "blob-training", dest)
		cancel()
		assertErr(t, err, "")
		assertFiles(t, map[string]string{ckpt: "last-good"})
		assertNoStageDirs(t, dest)
	}

	// Path collisions (case-insensitive, exact duplicate, and host FS auto-detection).
	pair := func(a, b string) []byte {
		return makeTarArchive(t, []tarTestEntry{regTar(a, "one", 0o644), regTar(b, "two", 0o644)})
	}
	caseFile, dirSpell := pair("rank-A.bin", "rank-a.bin"), pair("Train/weights", "train/metrics")
	for _, tc := range []struct {
		absent    string
		archive   []byte
		forceCI   bool
		wantFiles int
	}{
		{"rank-A.bin", caseFile, true, 0}, {"", pair("Sub/rank.bin", "sub/rank.bin"), true, 0},
		{"Train", dirSpell, true, 0}, {"", pair("a/Train/weights", "a/train/metrics"), true, 0},
		{"", pair("Train/weights", "Train/metrics"), true, 2}, {"", pair("rank-a.bin", "rank-a.bin"), false, 0},
	} {
		d := t.TempDir()
		mustWriteFile(t, filepath.Join(d, "keep.txt"), []byte("keep"), 0o644)
		files, _, err := extractTarStreamWithCaseSensitivity(bytes.NewReader(tc.archive), d, tc.forceCI)
		if tc.wantFiles == 0 {
			assertErr(t, err, "collision")
			assertFiles(t, map[string]string{filepath.Join(d, "keep.txt"): "keep"})
			if tc.absent != "" {
				assertAbsent(t, filepath.Join(d, tc.absent))
			}
		} else if err != nil || files != tc.wantFiles {
			t.Fatalf("got (%d, %v), want %d", files, err, tc.wantFiles)
		}
	}
	probeRoot, err := os.OpenRoot(t.TempDir())
	must(t, err)
	hostCI, err := isCaseInsensitiveRoot(probeRoot)
	_ = probeRoot.Close()
	must(t, err)
	for _, archive := range [][]byte{caseFile, dirSpell} {
		if files, _, err := extractTarStream(bytes.NewReader(archive), t.TempDir()); hostCI && (err == nil || !strings.Contains(err.Error(), "collision")) || !hostCI && (err != nil || files != 2) {
			t.Fatalf("hostCI=%v got (%d, %v)", hostCI, files, err)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}

	// Rollback on read-only child dir.
	if os.Geteuid() != 0 {
		rbDest := t.TempDir()
		s0, roDir := filepath.Join(rbDest, "checkpoint", "shard-0.bin"), filepath.Join(rbDest, "readonly-child")
		s1 := filepath.Join(roDir, "shard-1.bin")
		mustWriteFile(t, s0, []byte("old-0"), 0o600)
		mustWriteFile(t, s1, []byte("old-1"), 0o644)
		must(t, os.Chmod(roDir, 0o555))
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })
		_, _, err = extractTarStream(bytes.NewReader(makeTarArchive(t, []tarTestEntry{
			regTar("checkpoint/shard-0.bin", "new-0", 0o644), regTar("newdir/extra.bin", "extra", 0o644), regTar("readonly-child/shard-1.bin", "new-1", 0o644),
		})), rbDest)
		assertErr(t, err, "")
		assertFiles(t, map[string]string{s0: "old-0", s1: "old-1"})
		assertModes(t, map[string]os.FileMode{s0: 0o600})
		assertAbsent(t, filepath.Join(rbDest, "newdir"))
		assertNoStageDirs(t, rbDest)
	}

	// Private permissions & umask.
	for _, tc := range []struct {
		umask   int
		pre     map[string]os.FileMode
		archive map[string]int64
		want    map[string]os.FileMode
	}{
		{0o022, map[string]os.FileMode{"weights.bin": 0o600, "run.sh": 0o700, "metrics.json": 0o640},
			map[string]int64{"weights.bin": 0o644, "run.sh": 0o755, "metrics.json": 0o644, "brand-new.txt": 0o644},
			map[string]os.FileMode{"weights.bin": 0o600, "run.sh": 0o700, "metrics.json": 0o640, "brand-new.txt": 0o644}},
		{0o077, nil, map[string]int64{"weights.bin": 0o644, "run.sh": 0o755}, map[string]os.FileMode{"weights.bin": 0o600, "run.sh": 0o700}},
	} {
		setTestUmask(t, tc.umask)
		d := t.TempDir()
		must(t, os.Chmod(d, 0o755))
		for name, mode := range tc.pre {
			mustWriteFile(t, filepath.Join(d, name), []byte("old"), mode)
		}
		var entries []tarTestEntry
		for name, mode := range tc.archive {
			entries = append(entries, regTar(name, "new", mode))
		}
		_, _, err := extractTarStream(bytes.NewReader(makeTarArchive(t, entries)), d)
		must(t, err)
		wantAbs := map[string]os.FileMode{}
		for name, mode := range tc.want {
			wantAbs[filepath.Join(d, name)] = mode
		}
		assertModes(t, wantAbs)
	}
}

func TestExtractTarStreamRetainsBackupAndRecoversOnRestart(t *testing.T) {
	type crash struct{}
	setupDest := func() (dest, s0, s1, rootU, nestedU string) {
		dest = t.TempDir()
		s0, s1, rootU, nestedU = filepath.Join(dest, "checkpoint", "shard-0.bin"), filepath.Join(dest, "checkpoint", "shard-1.bin"), filepath.Join(dest, "unrelated.txt"), filepath.Join(dest, "checkpoint", "notes.txt")
		mustWriteFile(t, s0, []byte("old-0"), 0o600)
		for p, b := range map[string]string{s1: "old-1", rootU: "keep-root", nestedU: "keep-nested"} {
			mustWriteFile(t, p, []byte(b), 0o644)
		}
		return
	}
	twoShard := func(prefix string, newDirFirst bool) []byte {
		e := []tarTestEntry{regTar("checkpoint/shard-0.bin", prefix+"-0", 0o644), regTar("checkpoint/shard-1.bin", prefix+"-1", 0o644)}
		if newDirFirst {
			return makeTarArchive(t, append([]tarTestEntry{regTar("newdir/extra.bin", "extra", 0o644)}, e...))
		}
		return makeTarArchive(t, append(e, regTar("newdir/extra.bin", "extra", 0o644)))
	}

	// Failed rollback retains 0700 backup (earlier & current shard) and recovers on subsequent restart.
	for _, twoShards := range []bool{true, false} {
		dest, s0, s1, rootU, _ := setupDest()
		entries, failRel := []tarTestEntry{regTar("checkpoint/shard-0.bin", "new-0", 0o644)}, filepath.Join("checkpoint", "shard-0.bin")
		if twoShards {
			entries, failRel = append(entries, regTar("checkpoint/shard-1.bin", "new-1", 0o644)), filepath.Join("checkpoint", "shard-1.bin")
		}
		staged, err := stageTarStream(bytes.NewReader(makeTarArchive(t, entries)), dest)
		must(t, err)
		stage := staged.stageName
		backupRel := filepath.Join(stage, "backup", "checkpoint", "shard-0.bin")
		backupPath := filepath.Join(dest, backupRel)
		staged.renameFn = func(old, new string) error {
			if old == filepath.Join(stage, "payload", failRel) || old == backupRel {
				return errors.New("simulated failure")
			}
			return staged.destRoot.Rename(old, new)
		}
		commitErr := staged.commit()
		must(t, staged.cleanup())
		assertErr(t, commitErr, "restore ")
		assertErr(t, commitErr, backupPath)
		assertFiles(t, map[string]string{backupPath: "old-0", s1: "old-1"})
		assertAbsent(t, filepath.Join(dest, stage, "payload"))
		assertModes(t, map[string]os.FileMode{filepath.Join(dest, stage): 0o700, filepath.Join(dest, stage, "backup"): 0o700})
		_, _, err = extractTarStream(bytes.NewReader([]byte("truncated")), dest)
		assertErr(t, err, "")
		assertFiles(t, map[string]string{s0: "old-0", rootU: "keep-root"})
		assertNoStageDirs(t, dest)
	}

	// Abrupt crash recovery: missing shard, mixed gen + user file, valid v3 restart, and no-journal stale dir.
	for _, tc := range []struct {
		name, wantS0, wantS1 string
		newDirFirst, wantOK  bool
		restart              []byte
		pred                 func(stage, old, new string) bool
		postCrash, postCheck func(dest, s0, s1 string)
	}{
		{"crash after backup", "old-0", "old-1", false, false, []byte("truncated"),
			func(s, o, n string) bool {
				return o == filepath.Join("checkpoint", "shard-0.bin") && n == filepath.Join(s, "backup", "checkpoint", "shard-0.bin")
			},
			func(_, s0, _ string) { assertAbsent(t, s0) }, func(dest, _, _ string) { assertAbsent(t, filepath.Join(dest, "newdir")) }},
		{"crash after replace", "old-0", "old-1", true, false, []byte("truncated"),
			func(s, o, n string) bool {
				return o == filepath.Join(s, "payload", "checkpoint", "shard-0.bin") && n == filepath.Join("checkpoint", "shard-0.bin")
			},
			func(dest, s0, s1 string) {
				assertFiles(t, map[string]string{s0: "new-0", s1: "old-1"})
				mustWriteFile(t, filepath.Join(dest, "newdir", "user-added.txt"), []byte("keep-user"), 0o644)
			},
			func(dest, _, _ string) {
				assertAbsent(t, filepath.Join(dest, "newdir", "extra.bin"))
				assertFiles(t, map[string]string{filepath.Join(dest, "newdir", "user-added.txt"): "keep-user"})
			}},
		{"valid v3 restart preserves mode", "v3-0", "v3-1", false, true, twoShard("v3", false),
			func(_, o, _ string) bool { return o == filepath.Join("checkpoint", "shard-0.bin") }, nil, nil},
	} {
		dest, s0, s1, rootU, nestedU := setupDest()
		staged, err := stageTarStream(bytes.NewReader(twoShard("new", tc.newDirFirst)), dest)
		must(t, err)
		stage, crashed := staged.stageName, false
		staged.renameFn = func(old, new string) error {
			err := staged.destRoot.Rename(old, new)
			if err == nil && tc.pred(stage, old, new) {
				panic(crash{})
			}
			return err
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					if _, ok := r.(crash); !ok {
						panic(r)
					}
					crashed = true
				}
			}()
			_ = staged.commit()
		}()
		_ = staged.destLock.Close()
		_ = staged.destRoot.Close()
		if !crashed {
			t.Fatalf("%s: did not hit crash point", tc.name)
		}
		if tc.postCrash != nil {
			tc.postCrash(dest, s0, s1)
		}
		if _, _, err := extractTarStream(bytes.NewReader(tc.restart), dest); (err == nil) != tc.wantOK {
			t.Fatalf("%s: restart err=%v wantOK=%v", tc.name, err, tc.wantOK)
		}
		assertFiles(t, map[string]string{s0: tc.wantS0, s1: tc.wantS1, rootU: "keep-root", nestedU: "keep-nested"})
		assertModes(t, map[string]os.FileMode{s0: 0o600})
		if tc.postCheck != nil {
			tc.postCheck(dest, s0, s1)
		}
		assertNoStageDirs(t, dest)
	}

	dest, s0, s1, _, _ := setupDest()
	_, _, err := extractTarStream(bytes.NewReader(twoShard("v2", false)), dest)
	must(t, err)
	mustWriteFile(t, filepath.Join(dest, tarStageDirPrefix+"stale", "backup", "checkpoint", "shard-0.bin"), []byte("old-0"), 0o600)
	_, _, err = extractTarStream(bytes.NewReader([]byte("truncated")), dest)
	assertErr(t, err, "")
	assertFiles(t, map[string]string{s0: "v2-0", s1: "v2-1"})
}

func TestExtractTarStreamDestinationLockSerializesActiveDownloads(t *testing.T) {
	dest := t.TempDir()
	archiveA := makeTarArchive(t, []tarTestEntry{regTar("first.txt", "a1", 0o644), regTar("second.txt", "a2", 0o644)})
	archiveB := makeTarArchive(t, []tarTestEntry{regTar("first.txt", "b1", 0o644)})

	// Interleave download B right after A publishes its first new file while A's journal is visible.
	stagedA, err := stageTarStream(bytes.NewReader(archiveA), dest)
	must(t, err)
	interleaved := false
	stagedA.renameFn = func(old, new string) error {
		if err := stagedA.destRoot.Rename(old, new); err != nil {
			return err
		}
		if new == "first.txt" {
			interleaved = true
			_, _, bErr := extractTarStream(bytes.NewReader(archiveB), dest)
			assertErr(t, bErr, "locked by another active download")
		}
		return nil
	}
	must(t, stagedA.commit())
	must(t, stagedA.cleanup())
	if !interleaved {
		t.Fatal("did not hit interleaved commit point")
	}
	assertFiles(t, map[string]string{filepath.Join(dest, "first.txt"): "a1", filepath.Join(dest, "second.txt"): "a2"})
	assertNoStageDirs(t, dest)

	// Once A releases the lock, B proceeds cleanly.
	if files, _, err := extractTarStream(bytes.NewReader(archiveB), dest); err != nil || files != 1 {
		t.Fatalf("post-release extract = (%d, %v), want (1, nil)", files, err)
	}
	assertFiles(t, map[string]string{filepath.Join(dest, "first.txt"): "b1", filepath.Join(dest, "second.txt"): "a2"})
	assertNoStageDirs(t, dest)

	// Non-regular lock path is rejected.
	badLockDest := t.TempDir()
	must(t, os.Mkdir(filepath.Join(badLockDest, tarDestLockFilename), 0o755))
	_, _, err = extractTarStream(bytes.NewReader(archiveB), badLockDest)
	assertErr(t, err, "unsafe destination lock path")
}
