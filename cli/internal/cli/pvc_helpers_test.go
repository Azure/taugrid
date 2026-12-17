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
	args := []string{
		"-c",
		pvcListHelperScript(recursive),
		"helper",
		dir,
		"test-complete",
		strconv.Itoa(settleSeconds),
	}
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
		entries, readErr := os.ReadDir(lockDir)
		if readErr != nil {
			t.Fatalf("read lock dir: %v", readErr)
		}
		if len(entries) != 0 {
			t.Fatalf("recursive list helper left files in lock dir: %v", entries)
		}
	}
	return stdout.String(), stderr.String(), err
}

func TestPVCListHelperShallowRemainsLockFree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes a POSIX shell script")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "model-a"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	lockDir := t.TempDir()
	lockFile := filepath.Join(lockDir, "should-not-exist.active")

	// Even if a 4th argument is passed, shallow listing must remain lock-free.
	cmd := exec.Command(
		"sh", "-c", pvcListHelperScript(false), "helper",
		root, "test-complete", "0", lockFile,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("shallow list helper failed: %v\nstderr:\n%s", err, stderr.String())
	}
	entries, err := decodePVCListLogs(root, "test-pvc", "test-complete", stdout.String())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(entries, "\n") != "model-a" {
		t.Fatalf("entries = %q, want model-a", entries)
	}
	if lockEntries, err := os.ReadDir(lockDir); err != nil || len(lockEntries) != 0 {
		t.Fatalf("shallow list helper touched lock dir: entries=%v err=%v", lockEntries, err)
	}
}

type tarTestEntry struct {
	hdr  tar.Header
	body []byte
}

func makeTarArchive(t *testing.T, entries []tarTestEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range entries {
		hdr := entry.hdr
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(entry.body))
		}
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatal(err)
		}
		if len(entry.body) > 0 {
			if _, err := tw.Write(entry.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractTarStreamExtractsFilesDirsAndModes(t *testing.T) {
	binPayload := []byte{0x00, 0x01, 0xff, 0xfe, 'O', 'K'}
	archive := makeTarArchive(t, []tarTestEntry{
		{hdr: tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o755}},
		{hdr: tar.Header{Name: "./metrics.json", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte(`{"loss":0.5}`)},
		{hdr: tar.Header{Name: "./nested/weights.bin", Typeflag: tar.TypeReg, Mode: 0o600}, body: binPayload},
		{hdr: tar.Header{Name: "./scripts/run.sh", Typeflag: tar.TypeReg, Mode: 0o4755}, body: []byte("#!/bin/sh\necho hi\n")},
		{hdr: tar.Header{Name: "./foo..bar/model..v1.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("v1")},
		{hdr: tar.Header{Name: "./empty/", Typeflag: tar.TypeDir, Mode: 0o755}},
	})
	dest := filepath.Join(t.TempDir(), "out")
	files, total, err := extractTarStream(bytes.NewReader(archive), dest)
	if err != nil {
		t.Fatalf("extractTarStream: %v", err)
	}
	wantBytes := int64(len(`{"loss":0.5}`) + len(binPayload) + len("#!/bin/sh\necho hi\n") + len("v1"))
	if files != 4 || total != wantBytes {
		t.Fatalf("got (%d files, %d bytes), want (4, %d)", files, total, wantBytes)
	}
	gotBin, err := os.ReadFile(filepath.Join(dest, "nested", "weights.bin"))
	if err != nil || !bytes.Equal(gotBin, binPayload) {
		t.Fatalf("weights.bin = %v, err=%v", gotBin, err)
	}
	gotDoubleDot, err := os.ReadFile(filepath.Join(dest, "foo..bar", "model..v1.bin"))
	if err != nil || string(gotDoubleDot) != "v1" {
		t.Fatalf("model..v1.bin = %q, err=%v", gotDoubleDot, err)
	}
	if fi, err := os.Stat(filepath.Join(dest, "empty")); err != nil || !fi.IsDir() {
		t.Fatalf("empty dir stat = %v, err=%v", fi, err)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(filepath.Join(dest, "metrics.json")); err != nil || fi.Mode().Perm() != 0o644 {
			t.Fatalf("metrics.json mode = %v, err=%v", fi.Mode(), err)
		}
		if fi, err := os.Stat(filepath.Join(dest, "scripts", "run.sh")); err != nil || fi.Mode() != 0o755 {
			t.Fatalf("run.sh mode = %v, err=%v", fi.Mode(), err)
		}
	}
}

func TestExtractTarStreamRejectsUnsafeEntries(t *testing.T) {
	cases := []struct {
		name  string
		entry tarTestEntry
	}{
		{name: "empty", entry: tarTestEntry{hdr: tar.Header{Name: "", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("x")}},
		{name: "absolute", entry: tarTestEntry{hdr: tar.Header{Name: "/etc/passwd", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("x")}},
		{name: "dotdot-only", entry: tarTestEntry{hdr: tar.Header{Name: "..", Typeflag: tar.TypeDir, Mode: 0o755}}},
		{name: "dotdot", entry: tarTestEntry{hdr: tar.Header{Name: "../escape.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("x")}},
		{name: "dot-slash-dotdot", entry: tarTestEntry{hdr: tar.Header{Name: "./../escape.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("x")}},
		{name: "mid-dotdot", entry: tarTestEntry{hdr: tar.Header{Name: "sub/../escape.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("x")}},
		{name: "trailing-dotdot", entry: tarTestEntry{hdr: tar.Header{Name: "sub/..", Typeflag: tar.TypeDir, Mode: 0o755}}},
		{name: "nested-dotdot", entry: tarTestEntry{hdr: tar.Header{Name: "sub/../../escape.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("x")}},
		{name: "backslash", entry: tarTestEntry{hdr: tar.Header{Name: `sub\file.txt`, Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("x")}},
		{name: "symlink", entry: tarTestEntry{hdr: tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}}},
		{name: "symlink-relative-escape", entry: tarTestEntry{hdr: tar.Header{Name: "rel-link", Typeflag: tar.TypeSymlink, Linkname: "../escape.txt"}}},
		{name: "symlink-internal", entry: tarTestEntry{hdr: tar.Header{Name: "in-link", Typeflag: tar.TypeSymlink, Linkname: "metrics.json"}}},
		{name: "hardlink", entry: tarTestEntry{hdr: tar.Header{Name: "hard", Typeflag: tar.TypeLink, Linkname: "other"}}},
		{name: "fifo", entry: tarTestEntry{hdr: tar.Header{Name: "pipe", Typeflag: tar.TypeFifo, Mode: 0o644}}},
		{name: "char-device", entry: tarTestEntry{hdr: tar.Header{Name: "dev", Typeflag: tar.TypeChar, Mode: 0o644}}},
		{name: "block-device", entry: tarTestEntry{hdr: tar.Header{Name: "blk", Typeflag: tar.TypeBlock, Mode: 0o644}}},
		{name: "dot-reg", entry: tarTestEntry{hdr: tar.Header{Name: ".", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("x")}},
		{name: "dot-slash-dot-reg", entry: tarTestEntry{hdr: tar.Header{Name: "./.", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("x")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			dest := filepath.Join(parent, "dest")
			archive := makeTarArchive(t, []tarTestEntry{tc.entry})
			if _, _, err := extractTarStream(bytes.NewReader(archive), dest); err == nil {
				t.Fatalf("expected error for %s entry", tc.name)
			}
			if _, err := os.Lstat(filepath.Join(parent, "escape.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("entry %s escaped destination: err=%v", tc.name, err)
			}
		})
	}
	if _, _, err := extractTarStream(bytes.NewReader([]byte("not-a-valid-tar-stream")), filepath.Join(t.TempDir(), "dest")); err == nil {
		t.Fatal("expected error for corrupt tar stream")
	}
}

func TestExtractTarStreamRejectsPreExistingSymlinksInDest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on Windows")
	}
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	archive := makeTarArchive(t, []tarTestEntry{
		{hdr: tar.Header{Name: "sub/secret.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("pwned")},
	})

	rootLink := filepath.Join(t.TempDir(), "dest-link")
	if err := os.Symlink(outside, rootLink); err != nil {
		t.Fatal(err)
	}
	if _, _, err := extractTarStream(bytes.NewReader(archive), rootLink); err == nil {
		t.Fatal("expected error when dest itself is a symlink")
	}

	destWithDirLink := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(destWithDirLink, "sub")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := extractTarStream(bytes.NewReader(archive), destWithDirLink); err == nil {
		t.Fatal("expected error when intermediate directory is a symlink")
	}

	destWithInternalDirLink := t.TempDir()
	if err := os.MkdirAll(filepath.Join(destWithInternalDirLink, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(destWithInternalDirLink, "sub")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := extractTarStream(bytes.NewReader(archive), destWithInternalDirLink); err == nil {
		t.Fatal("expected error when intermediate directory is an internal symlink")
	}

	destWithDanglingDirLink := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "missing"), filepath.Join(destWithDanglingDirLink, "sub")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := extractTarStream(bytes.NewReader(archive), destWithDanglingDirLink); err == nil {
		t.Fatal("expected error when intermediate directory is a dangling symlink")
	}

	destWithFileLink := t.TempDir()
	if err := os.MkdirAll(filepath.Join(destWithFileLink, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(destWithFileLink, "sub", "secret.txt")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := extractTarStream(bytes.NewReader(archive), destWithFileLink); err == nil {
		t.Fatal("expected error when target file is a symlink")
	}

	got, err := os.ReadFile(secret)
	if err != nil || string(got) != "original" {
		t.Fatalf("symlink target was modified: %q err=%v", got, err)
	}
}

func TestWaitForHelperPodPhaseRunning(t *testing.T) {
	reads := 0
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		reads++
		if reads == 1 {
			return "Pending", nil
		}
		return "Running", nil
	})
	phase, err := waitForHelperPodPhase(context.Background(), runner, "team-a", "tau-dl-run", 3*time.Second, "Running")
	if err != nil || phase != "Running" {
		t.Fatalf("waitForHelperPodPhase = (%q, %v), want (Running, nil)", phase, err)
	}

	earlyExit := rawRunnerFunc(func(_ context.Context, _ []string, _ []byte) (string, error) {
		return "Succeeded", nil
	})
	if _, err := waitForHelperPodPhase(context.Background(), earlyExit, "team-a", "tau-dl-run", 3*time.Second, "Running"); err == nil {
		t.Fatal("expected error when helper pod exited early before Running")
	}
}

func TestHelperJobYAML_StreamHelperBoundsStartupOnlyOnJob(t *testing.T) {
	out, err := helperJobYAML(helperPodSpec{
		Name:      "tau-dl-run-123",
		Namespace: "team-a",
		LabelApp:  "tau-pvc-stream",
		Image:     pvcHelperImage,
		PVCName:   "blob-training",
		Script:    pvcStreamWatchdogScript(),
		ScriptArgs: []string{
			pvcStreamLockFile,
			strconv.Itoa(int(pvcStreamIdleTimeout.Seconds())),
		},
	}, int(pvcStreamStartupDeadline.Seconds()), int(pvcStreamJobTTLAfterFinished.Seconds()))
	if err != nil {
		t.Fatalf("helperJobYAML: %v", err)
	}
	var got helperJobObject
	if err := yaml.Unmarshal(out, &got); err != nil {
		t.Fatalf("re-parse: %v\n%s", err, out)
	}
	if got.APIVersion != "batch/v1" || got.Kind != "Job" {
		t.Fatalf("apiVersion/kind = %q/%q, want batch/v1 Job", got.APIVersion, got.Kind)
	}
	if got.Spec.BackoffLimit != 0 || got.Spec.TTLSecondsAfterFinished != int(pvcStreamJobTTLAfterFinished.Seconds()) {
		t.Fatalf("job spec = %+v", got.Spec)
	}
	if got.Spec.ActiveDeadlineSeconds != int(pvcStreamStartupDeadline.Seconds()) {
		t.Fatalf("job activeDeadlineSeconds = %d, want %d", got.Spec.ActiveDeadlineSeconds, int(pvcStreamStartupDeadline.Seconds()))
	}
	if got.Spec.Template.Spec.ActiveDeadlineSeconds != 0 {
		t.Fatalf("pod template activeDeadlineSeconds = %d, want 0 so clearing Job deadline allows unbounded active transfers", got.Spec.Template.Spec.ActiveDeadlineSeconds)
	}
	if got.Spec.Template.Spec.RestartPolicy != "Never" {
		t.Fatalf("restartPolicy = %q, want Never", got.Spec.Template.Spec.RestartPolicy)
	}
	if len(got.Spec.Template.Spec.Containers) != 1 || got.Spec.Template.Spec.Containers[0].Name != "helper" {
		t.Fatalf("containers = %+v", got.Spec.Template.Spec.Containers)
	}
}

func TestRunWithPVCStreamHelperJobLifecycleAndCleanup(t *testing.T) {
	t.Run("happy path clears startup deadline and deletes with cascade=background", func(t *testing.T) {
		var calls []string
		var appliedJob helperJobObject
		podReads := 0
		runner := rawRunnerFunc(func(_ context.Context, args []string, stdin []byte) (string, error) {
			joined := strings.Join(args, " ")
			calls = append(calls, joined)
			switch {
			case len(args) >= 2 && args[1] == "team-a" && args[2] == "get" && args[3] == "pvc":
				return `{"spec":{"storageClassName":"portable"},"status":{"phase":"Pending"}}`, nil
			case args[0] == "apply":
				if err := yaml.Unmarshal(stdin, &appliedJob); err != nil {
					t.Fatalf("unmarshal applied job: %v", err)
				}
				return "job.batch/created\n", nil
			case args[0] == "get" && args[1] == "pods":
				podReads++
				if podReads == 1 {
					return `{"items":[{"metadata":{"name":"helper-pod-1"},"status":{"phase":"Pending"}}]}`, nil
				}
				return `{"items":[{"metadata":{"name":"helper-pod-1"},"status":{"phase":"Running"}}]}`, nil
			case args[0] == "patch" && args[1] == "job":
				return "job.batch/patched\n", nil
			case args[0] == "delete" && args[1] == "job":
				return "job.batch/deleted\n", nil
			default:
				t.Fatalf("unexpected kubectl args: %v", args)
				return "", nil
			}
		})

		ranWithPod := ""
		err := runWithPVCStreamHelperJob(
			context.Background(), runner, "team-a", "tau-get", "demo", "blob-training", "tau-pvc-get",
			2*time.Second, 5*time.Millisecond,
			func(podName string) error {
				ranWithPod = podName
				// Patch must already have cleared the startup deadline before transfer starts.
				if !strings.Contains(calls[len(calls)-1], `patch job -n team-a`) {
					t.Fatalf("expected deadline patch immediately before transfer, calls=%v", calls)
				}
				return nil
			},
		)
		if err != nil {
			t.Fatalf("runWithPVCStreamHelperJob: %v", err)
		}
		if ranWithPod != "helper-pod-1" {
			t.Fatalf("ranWithPod = %q, want helper-pod-1", ranWithPod)
		}
		if appliedJob.Kind != "Job" || appliedJob.Spec.ActiveDeadlineSeconds != int(pvcStreamStartupDeadline.Seconds()) || appliedJob.Spec.Template.Spec.ActiveDeadlineSeconds != 0 {
			t.Fatalf("applied job = %+v", appliedJob)
		}
		patchCall := calls[len(calls)-2]
		if !strings.Contains(patchCall, `--type=merge -p {"spec":{"activeDeadlineSeconds":null}}`) {
			t.Fatalf("patch call = %q", patchCall)
		}
		deleteCall := calls[len(calls)-1]
		if !strings.Contains(deleteCall, "--cascade=background") || strings.Contains(deleteCall, "--propagation-policy") {
			t.Fatalf("delete call = %q, want --cascade=background without --propagation-policy", deleteCall)
		}
	})

	t.Run("startup timeout deletes job and reports cleanup error", func(t *testing.T) {
		var calls []string
		runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
			joined := strings.Join(args, " ")
			calls = append(calls, joined)
			switch {
			case len(args) >= 4 && args[2] == "get" && args[3] == "pvc":
				return `{"spec":{"storageClassName":"portable"},"status":{"phase":"Pending"}}`, nil
			case args[0] == "apply":
				return "job.batch/created\n", nil
			case args[0] == "get" && args[1] == "pods":
				return `{"items":[{"metadata":{"name":"helper-pod-pending"},"status":{"phase":"Pending"}}]}`, nil
			case args[0] == "get" && args[1] == "events":
				return `{"items":[]}`, nil
			case args[0] == "delete" && args[1] == "job":
				return "", errors.New("delete forbidden")
			default:
				t.Fatalf("unexpected kubectl args: %v", args)
				return "", nil
			}
		})

		err := runWithPVCStreamHelperJob(
			context.Background(), runner, "team-a", "tau-dl", "demo", "blob-training", "tau-pvc-stream",
			25*time.Millisecond, 5*time.Millisecond,
			func(string) error {
				t.Fatal("transfer must not start after startup timeout")
				return nil
			},
		)
		if err == nil || !strings.Contains(err.Error(), "context deadline exceeded") || !strings.Contains(err.Error(), "delete forbidden") {
			t.Fatalf("expected both startup timeout and cleanup error, got: %v", err)
		}
		for _, c := range calls {
			if strings.HasPrefix(c, "patch job") {
				t.Fatalf("startup deadline must not be cleared on timeout: %v", calls)
			}
		}
		if !strings.Contains(calls[len(calls)-1], "--cascade=background") {
			t.Fatalf("expected --cascade=background delete on startup timeout, calls=%v", calls)
		}
	})

	t.Run("cleanup error reported even after successful transfer", func(t *testing.T) {
		runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
			switch {
			case len(args) >= 4 && args[2] == "get" && args[3] == "pvc":
				return `{"spec":{"storageClassName":"portable"},"status":{"phase":"Pending"}}`, nil
			case args[0] == "apply":
				return "job.batch/created\n", nil
			case args[0] == "get" && args[1] == "pods":
				return `{"items":[{"metadata":{"name":"helper-pod-1"},"status":{"phase":"Running"}}]}`, nil
			case args[0] == "patch" && args[1] == "job":
				return "job.batch/patched\n", nil
			case args[0] == "delete" && args[1] == "job":
				return "", errors.New("apiserver unavailable")
			default:
				t.Fatalf("unexpected kubectl args: %v", args)
				return "", nil
			}
		})

		err := runWithPVCStreamHelperJob(
			context.Background(), runner, "team-a", "tau-get", "demo", "blob-training", "tau-pvc-get",
			2*time.Second, 5*time.Millisecond,
			func(string) error { return nil },
		)
		if err == nil || !strings.Contains(err.Error(), "apiserver unavailable") {
			t.Fatalf("expected cleanup error to be surfaced, got: %v", err)
		}
	})
}

func TestWaitForHelperJobPodRunning(t *testing.T) {
	reads := 0
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		if strings.Join(args, " ") != "get pods -n team-a -l job-name=tau-dl-run -o json" {
			t.Fatalf("unexpected kubectl args: %v", args)
		}
		reads++
		switch reads {
		case 1:
			return `{"items":[]}`, nil
		case 2:
			return `{"items":[{"metadata":{"name":"tau-dl-run-abcde"},"status":{"phase":"Pending"}}]}`, nil
		default:
			return `{"items":[{"metadata":{"name":"tau-dl-run-abcde"},"status":{"phase":"Running"}}]}`, nil
		}
	})
	podName, err := waitForHelperJobPodRunningWithInterval(context.Background(), runner, "team-a", "tau-dl-run", 2*time.Second, 5*time.Millisecond)
	if err != nil || podName != "tau-dl-run-abcde" {
		t.Fatalf("waitForHelperJobPodRunning = (%q, %v), want (tau-dl-run-abcde, nil)", podName, err)
	}

	failedRunner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		if len(args) > 1 && args[1] == "pods" {
			return `{"items":[{"metadata":{"name":"tau-dl-run-fail"},"status":{"phase":"Failed"}}]}`, nil
		}
		return `{"items":[{"type":"Warning","reason":"FailedMount","message":"mount error"}]}`, nil
	})
	if _, err := waitForHelperJobPodRunningWithInterval(context.Background(), failedRunner, "team-a", "tau-dl-run", 2*time.Second, 5*time.Millisecond); err == nil || !strings.Contains(err.Error(), "FailedMount") {
		t.Fatalf("failed job pod error = %v", err)
	}

	earlySucceededRunner := rawRunnerFunc(func(_ context.Context, _ []string, _ []byte) (string, error) {
		return `{"items":[{"metadata":{"name":"tau-dl-run-done"},"status":{"phase":"Succeeded"}}]}`, nil
	})
	if _, err := waitForHelperJobPodRunningWithInterval(context.Background(), earlySucceededRunner, "team-a", "tau-dl-run", 2*time.Second, 5*time.Millisecond); err == nil {
		t.Fatal("expected error when job pod exited early with Succeeded")
	}

	timeoutRunner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		if len(args) > 1 && args[1] == "pods" {
			return `{"items":[]}`, nil
		}
		return `{"items":[{"type":"Warning","reason":"FailedCreate","message":"quota exceeded"}]}`, nil
	})
	if _, err := waitForHelperJobPodRunningWithInterval(context.Background(), timeoutRunner, "team-a", "tau-dl-run", 25*time.Millisecond, 5*time.Millisecond); err == nil || !strings.Contains(err.Error(), "quota exceeded") {
		t.Fatalf("timeout job event diagnostic = %v", err)
	}
}

func TestPVCFileStreamHelperScriptStreamsBinaryEmptyAndLargeFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes a POSIX shell script")
	}
	srcDir := t.TempDir()
	lockDir := t.TempDir()
	lockFile := filepath.Join(lockDir, "file-stream.active")

	binFile := filepath.Join(srcDir, "weights.bin")
	wantBin := []byte{0x00, 0x01, 0x02, 0x0a, 0xff, 0xfe, 'T', 'A', 'U'}
	wantBin = append(wantBin, []byte("\n"+pvcHelperGetEndMarker+"\n")...)
	if err := os.WriteFile(binFile, wantBin, 0o600); err != nil {
		t.Fatal(err)
	}

	execCtx, cancelExec := context.WithCancel(context.Background())
	defer cancelExec()
	cmd := exec.CommandContext(execCtx, "sh", "-c", pvcFileStreamHelperScript(), "helper", binFile, lockFile)
	var buf bytes.Buffer
	n, err := streamPVCFileCommand(cancelExec, cmd, binFile, "test-pvc", &buf)
	if err != nil {
		t.Fatalf("streamPVCFileCommand: %v", err)
	}
	if n != int64(len(wantBin)) || !bytes.Equal(buf.Bytes(), wantBin) {
		t.Fatalf("streamed = (%d, %v), want (%d, %v)", n, buf.Bytes(), len(wantBin), wantBin)
	}
	if _, err := os.Lstat(lockFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock file was not cleaned up: err=%v", err)
	}

	// Stream a multi-MiB binary file directly to a destination directory (no log rotation limit).
	largeFile := filepath.Join(srcDir, "large-ckpt.bin")
	wantLarge := bytes.Repeat([]byte{0xde, 0xad, 0xbe, 0xef, '\n', 0x00, 0x7f, 0x80}, 256*1024) // 2 MiB
	if err := os.WriteFile(largeFile, wantLarge, 0o600); err != nil {
		t.Fatal(err)
	}
	destDir := t.TempDir()
	largeCtx, cancelLarge := context.WithCancel(context.Background())
	defer cancelLarge()
	largeCmd := exec.CommandContext(largeCtx, "sh", "-c", pvcFileStreamHelperScript(), "helper", largeFile, lockFile)
	savedPath, totalBytes, err := streamPVCFileCommandToDest(cancelLarge, largeCmd, "/data/run/large-ckpt.bin", "test-pvc", destDir)
	if err != nil {
		t.Fatalf("streamPVCFileCommandToDest(large): %v", err)
	}
	if savedPath != filepath.Join(destDir, "large-ckpt.bin") || totalBytes != int64(len(wantLarge)) {
		t.Fatalf("saved = (%q, %d), want (%q, %d)", savedPath, totalBytes, filepath.Join(destDir, "large-ckpt.bin"), len(wantLarge))
	}
	gotLarge, err := os.ReadFile(savedPath)
	if err != nil || !bytes.Equal(gotLarge, wantLarge) {
		t.Fatalf("large file mismatch: len=%d err=%v", len(gotLarge), err)
	}

	// Empty file.
	emptyFile := filepath.Join(srcDir, "empty.bin")
	if err := os.WriteFile(emptyFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	emptyCtx, cancelEmpty := context.WithCancel(context.Background())
	defer cancelEmpty()
	emptyCmd := exec.CommandContext(emptyCtx, "sh", "-c", pvcFileStreamHelperScript(), "helper", emptyFile, lockFile)
	var emptyBuf bytes.Buffer
	emptyN, err := streamPVCFileCommand(cancelEmpty, emptyCmd, emptyFile, "test-pvc", &emptyBuf)
	if err != nil || emptyN != 0 || emptyBuf.Len() != 0 {
		t.Fatalf("empty stream = (%d, %v, %v), want empty", emptyN, emptyBuf.Bytes(), err)
	}

	// Missing file preserves "result artifact not found at " contract.
	missingCtx, cancelMissing := context.WithCancel(context.Background())
	defer cancelMissing()
	missingPath := filepath.Join(srcDir, "missing.bin")
	missingCmd := exec.CommandContext(missingCtx, "sh", "-c", pvcFileStreamHelperScript(), "helper", missingPath, lockFile)
	if _, err := streamPVCFileCommand(cancelMissing, missingCmd, missingPath, "test-pvc", &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "result artifact not found at ") {
		t.Fatalf("missing file error = %v", err)
	}

	// Remote failure mid-stream must preserve existing local file.
	existingDest := filepath.Join(destDir, "existing.bin")
	if err := os.WriteFile(existingDest, []byte("last-good"), 0o600); err != nil {
		t.Fatal(err)
	}
	failCtx, cancelFail := context.WithCancel(context.Background())
	defer cancelFail()
	failCmd := exec.CommandContext(failCtx, "sh", "-c", "printf '%s 100\\npartial' \"$1\" && exit 1", "helper", pvcHelperGetBeginMarker)
	if _, _, err := streamPVCFileCommandToDest(cancelFail, failCmd, "/data/run/existing.bin", "test-pvc", existingDest); err == nil {
		t.Fatal("expected error for truncated remote file stream")
	}
	gotExisting, err := os.ReadFile(existingDest)
	if err != nil || string(gotExisting) != "last-good" {
		t.Fatalf("existing file corrupted on failed stream: %q err=%v", gotExisting, err)
	}
}

func TestPVCStreamWatchdogKeepsActiveTransferAliveAndCleansUpIdle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes a POSIX shell script")
	}
	realSleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	fakeSleep := filepath.Join(binDir, "sleep")
	if err := os.WriteFile(fakeSleep, []byte("#!/bin/sh\nexec \"$TAU_TEST_REAL_SLEEP\" 0.05\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	env := append(
		os.Environ(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"TAU_TEST_REAL_SLEEP="+realSleep,
	)

	lockDir := t.TempDir()
	lockFile := filepath.Join(lockDir, "tau-stream.active")

	holder := exec.Command(realSleep, "30")
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if holder.Process != nil {
			_ = holder.Process.Kill()
			_ = holder.Wait()
		}
	}()
	if err := os.WriteFile(lockFile, []byte(strconv.Itoa(holder.Process.Pid)+" 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	watchdog := exec.Command("sh", "-c", pvcStreamWatchdogScript(), "helper", lockFile, "3")
	watchdog.Env = env
	if err := watchdog.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- watchdog.Wait()
	}()

	// Advancing progress tokens keep the watchdog alive well past idle_seconds (3 ticks * 50ms = 150ms).
	for seq := 2; seq <= 7; seq++ {
		select {
		case err := <-done:
			t.Fatalf("watchdog exited prematurely while transfer made progress (seq=%d): %v", seq, err)
		case <-time.After(60 * time.Millisecond):
			tmp := lockFile + ".tmp"
			if err := os.WriteFile(tmp, []byte(strconv.Itoa(holder.Process.Pid)+" "+strconv.Itoa(seq)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp, lockFile); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Stop updating progress while holder PID is STILL alive (simulating a blocked PVC read or disappeared client).
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("watchdog exited with error after stalled transfer: %v", err)
		}
	case <-time.After(3 * time.Second):
		_ = watchdog.Process.Kill()
		t.Fatal("watchdog did not exit when blocked helper stopped reporting progress")
	}

	// Also verify cleanup when holder dies without removing lockFile.
	if err := holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = holder.Wait()
	deadWatchdog := exec.Command("sh", "-c", pvcStreamWatchdogScript(), "helper", lockFile, "2")
	deadWatchdog.Env = env
	if err := deadWatchdog.Run(); err != nil {
		t.Fatalf("watchdog with dead holder exited with error: %v", err)
	}
	if _, err := os.Lstat(lockFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale lock file was not cleaned up: err=%v", err)
	}

	abandonedLock := filepath.Join(lockDir, "abandoned.active")
	abandoned := exec.Command("sh", "-c", pvcStreamWatchdogScript(), "helper", abandonedLock, "2")
	abandoned.Env = env
	if err := abandoned.Run(); err != nil {
		t.Fatalf("abandoned watchdog exited with error: %v", err)
	}
}

func assertObservedHeartbeatAdvanced(t *testing.T, observedPath, lockDir string) {
	t.Helper()
	rawObserved, err := os.ReadFile(observedPath)
	if err != nil {
		t.Fatalf("read observed tokens: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawObserved)), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected multiple observed heartbeat snapshots, got %q", string(rawObserved))
	}
	maxSeq := 0
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("unexpected token %q", line)
		}
		seq, err := strconv.Atoi(fields[1])
		if err != nil {
			t.Fatalf("invalid sequence in %q: %v", line, err)
		}
		if seq > maxSeq {
			maxSeq = seq
		}
	}
	if maxSeq < 2 {
		t.Fatalf("expected client progress heartbeat to advance sequence beyond 1, observed:\n%s", string(rawObserved))
	}
	entries, err := os.ReadDir(lockDir)
	if err != nil {
		t.Fatalf("read lock dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("helper left files in lock dir after exit: %v", entries)
	}
}

func TestStreamProgressHeartbeatUpdatesHelperLockFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes a POSIX shell script")
	}
	realCat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("file stream", func(t *testing.T) {
		workDir := t.TempDir()
		lockDir := t.TempDir()
		lockFile := filepath.Join(lockDir, "stream.active")
		observedPath := filepath.Join(workDir, "observed-tokens")
		srcFile := filepath.Join(workDir, "checkpoint")
		if err := os.WriteFile(srcFile, []byte("aaabbbccc"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Wrap cat so the real pvcFileStreamHelperScript streams in delayed chunks while snapshotting lockFile.
		binDir := t.TempDir()
		fakeCat := filepath.Join(binDir, "cat")
		catWrapper := `#!/bin/sh
printf 'aaa'
sleep 0.08 </dev/null
"$TAU_TEST_REAL_CAT" "$TAU_TEST_LOCK_FILE" >>"$TAU_TEST_OBSERVED"
printf 'bbb'
sleep 0.08 </dev/null
"$TAU_TEST_REAL_CAT" "$TAU_TEST_LOCK_FILE" >>"$TAU_TEST_OBSERVED"
printf 'ccc'
sleep 0.08 </dev/null
"$TAU_TEST_REAL_CAT" "$TAU_TEST_LOCK_FILE" >>"$TAU_TEST_OBSERVED"
`
		if err := os.WriteFile(fakeCat, []byte(catWrapper), 0o700); err != nil {
			t.Fatal(err)
		}

		execCtx, cancelExec := context.WithCancel(context.Background())
		defer cancelExec()
		cmd := exec.CommandContext(execCtx, "sh", "-c", pvcFileStreamHelperScript(), "helper", srcFile, lockFile)
		cmd.Env = append(
			os.Environ(),
			"PATH="+binDir+":"+os.Getenv("PATH"),
			"TAU_TEST_REAL_CAT="+realCat,
			"TAU_TEST_LOCK_FILE="+lockFile,
			"TAU_TEST_OBSERVED="+observedPath,
		)
		var out bytes.Buffer
		n, err := streamPVCFileCommandWithHeartbeat(cancelExec, cmd, srcFile, "test-pvc", &out, 20*time.Millisecond)
		if err != nil {
			t.Fatalf("streamPVCFileCommandWithHeartbeat: %v", err)
		}
		if n != 9 || out.String() != "aaabbbccc" {
			t.Fatalf("streamed = (%d, %q), want (9, aaabbbccc)", n, out.String())
		}
		assertObservedHeartbeatAdvanced(t, observedPath, lockDir)
	})

	t.Run("tar directory stream", func(t *testing.T) {
		workDir := t.TempDir()
		srcDir := filepath.Join(workDir, "src")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "weights.bin"), []byte("payload"), 0o600); err != nil {
			t.Fatal(err)
		}
		archive := makeTarArchive(t, []tarTestEntry{
			{hdr: tar.Header{Name: "weights.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("payload")},
		})
		part1 := filepath.Join(workDir, "part1.tar")
		part2 := filepath.Join(workDir, "part2.tar")
		part3 := filepath.Join(workDir, "part3.tar")
		cut1 := len(archive) / 3
		cut2 := (2 * len(archive)) / 3
		for p, b := range map[string][]byte{
			part1: archive[:cut1],
			part2: archive[cut1:cut2],
			part3: archive[cut2:],
		} {
			if err := os.WriteFile(p, b, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		lockDir := t.TempDir()
		lockFile := filepath.Join(lockDir, "tar.active")
		observedPath := filepath.Join(workDir, "observed-tokens")
		binDir := t.TempDir()
		fakeTar := filepath.Join(binDir, "tar")
		tarWrapper := `#!/bin/sh
"$TAU_TEST_REAL_CAT" "$TAU_TEST_PART1"
sleep 0.08 </dev/null
"$TAU_TEST_REAL_CAT" "$TAU_TEST_LOCK_FILE" >>"$TAU_TEST_OBSERVED"
"$TAU_TEST_REAL_CAT" "$TAU_TEST_PART2"
sleep 0.08 </dev/null
"$TAU_TEST_REAL_CAT" "$TAU_TEST_LOCK_FILE" >>"$TAU_TEST_OBSERVED"
"$TAU_TEST_REAL_CAT" "$TAU_TEST_PART3"
sleep 0.08 </dev/null
"$TAU_TEST_REAL_CAT" "$TAU_TEST_LOCK_FILE" >>"$TAU_TEST_OBSERVED"
`
		if err := os.WriteFile(fakeTar, []byte(tarWrapper), 0o700); err != nil {
			t.Fatal(err)
		}

		dest := filepath.Join(workDir, "dest")
		execCtx, cancelExec := context.WithCancel(context.Background())
		defer cancelExec()
		cmd := exec.CommandContext(execCtx, "sh", "-c", pvcStreamHelperScript(), "helper", srcDir, "0", lockFile)
		cmd.Env = append(
			os.Environ(),
			"PATH="+binDir+":"+os.Getenv("PATH"),
			"TAU_TEST_REAL_CAT="+realCat,
			"TAU_TEST_LOCK_FILE="+lockFile,
			"TAU_TEST_OBSERVED="+observedPath,
			"TAU_TEST_PART1="+part1,
			"TAU_TEST_PART2="+part2,
			"TAU_TEST_PART3="+part3,
		)
		files, total, err := streamTarCommandToDestWithHeartbeat(cancelExec, cmd, srcDir, "test-pvc", dest, 20*time.Millisecond)
		if err != nil {
			t.Fatalf("streamTarCommandToDestWithHeartbeat: %v", err)
		}
		if files != 1 || total != int64(len("payload")) {
			t.Fatalf("streamed = (%d, %d), want (1, %d)", files, total, len("payload"))
		}
		got, err := os.ReadFile(filepath.Join(dest, "weights.bin"))
		if err != nil || string(got) != "payload" {
			t.Fatalf("weights.bin = %q, err=%v", got, err)
		}
		assertObservedHeartbeatAdvanced(t, observedPath, lockDir)
	})

	t.Run("recursive listing", func(t *testing.T) {
		workDir := t.TempDir()
		srcDir := filepath.Join(workDir, "src")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"a.bin", "b.bin", "c.bin"} {
			if err := os.WriteFile(filepath.Join(srcDir, name), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		realBase64, err := exec.LookPath("base64")
		if err != nil {
			t.Fatal(err)
		}

		lockDir := t.TempDir()
		lockFile := filepath.Join(lockDir, "list.active")
		observedPath := filepath.Join(workDir, "observed-tokens")
		binDir := t.TempDir()
		fakeBase64 := filepath.Join(binDir, "base64")
		base64Wrapper := `#!/bin/sh
out=$("$TAU_TEST_REAL_BASE64" "$@")
status=$?
printf '%s\n' "$out"
sleep 0.08 </dev/null
"$TAU_TEST_REAL_CAT" "$TAU_TEST_LOCK_FILE" >>"$TAU_TEST_OBSERVED"
exit "$status"
`
		if err := os.WriteFile(fakeBase64, []byte(base64Wrapper), 0o700); err != nil {
			t.Fatal(err)
		}

		execCtx, cancelExec := context.WithCancel(context.Background())
		defer cancelExec()
		cmd := exec.CommandContext(execCtx, "sh", "-c", pvcListHelperScript(true), "helper", srcDir, "test-complete", "0", lockFile)
		cmd.Env = append(
			os.Environ(),
			"PATH="+binDir+":"+os.Getenv("PATH"),
			"TAU_TEST_REAL_CAT="+realCat,
			"TAU_TEST_REAL_BASE64="+realBase64,
			"TAU_TEST_LOCK_FILE="+lockFile,
			"TAU_TEST_OBSERVED="+observedPath,
		)
		entries, err := runPVCListCommandWithHeartbeat(cancelExec, cmd, srcDir, "test-pvc", "test-complete", 20*time.Millisecond)
		if err != nil {
			t.Fatalf("runPVCListCommandWithHeartbeat: %v", err)
		}
		want := []string{"a.bin", "b.bin", "c.bin"}
		if !reflect.DeepEqual(entries, want) {
			t.Fatalf("entries = %v, want %v", entries, want)
		}
		assertObservedHeartbeatAdvanced(t, observedPath, lockDir)
	})
}

func TestPVCStreamHelperRetriesAfterDelayedBlobFuseVisibility(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes a POSIX shell script")
	}
	root := t.TempDir()
	realFind, err := exec.LookPath("find")
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	stateDir := t.TempDir()
	findState := filepath.Join(stateDir, "find-state")
	sleepState := filepath.Join(stateDir, "sleep-state")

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
	sleepScript := `#!/bin/sh
printf '{"visible":true}' >"$TAU_TEST_ROOT/artifact.json"
: >"$TAU_TEST_SLEEP_STATE"
`
	if err := os.WriteFile(fakeSleep, []byte(sleepScript), 0o700); err != nil {
		t.Fatal(err)
	}

	lockFile := filepath.Join(stateDir, "stream.active")
	execCtx, cancelExec := context.WithCancel(context.Background())
	defer cancelExec()
	cmd := exec.CommandContext(execCtx, "sh", "-c", pvcStreamHelperScript(), "helper", root, "12", lockFile)
	cmd.Env = append(
		os.Environ(),
		"COPYFILE_DISABLE=1",
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"TAU_TEST_FIND_STATE="+findState,
		"TAU_TEST_SLEEP_STATE="+sleepState,
		"TAU_TEST_REAL_FIND="+realFind,
		"TAU_TEST_ROOT="+root,
	)

	dest := filepath.Join(t.TempDir(), "downloaded")
	files, total, err := streamTarCommandToDest(cancelExec, cmd, root, "blob-training", dest)
	if err != nil {
		t.Fatalf("streamTarCommandToDest: %v", err)
	}
	if files != 1 || total != int64(len(`{"visible":true}`)) {
		t.Fatalf("got (%d files, %d bytes), want (1, %d)", files, total, len(`{"visible":true}`))
	}
	got, err := os.ReadFile(filepath.Join(dest, "artifact.json"))
	if err != nil || string(got) != `{"visible":true}` {
		t.Fatalf("artifact.json = %q, err=%v", got, err)
	}
	if _, err := os.Lstat(lockFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stream lock file was not cleaned up: err=%v", err)
	}

	missingCtx, cancelMissing := context.WithCancel(context.Background())
	defer cancelMissing()
	missingPath := filepath.Join(t.TempDir(), "does-not-exist")
	missingCmd := exec.CommandContext(missingCtx, "sh", "-c", pvcStreamHelperScript(), "helper", missingPath, "0", lockFile)
	if _, _, err := streamTarCommandToDest(cancelMissing, missingCmd, missingPath, "blob-training", filepath.Join(t.TempDir(), "missing-dest")); err == nil || !strings.Contains(err.Error(), "result directory not found") {
		t.Fatalf("missing dir error = %v", err)
	}
}

func TestExtractTarStreamPreservesExistingCheckpointOnFailure(t *testing.T) {
	dest := t.TempDir()
	ckptPath := filepath.Join(dest, "checkpoint", "weights.bin")
	if err := os.MkdirAll(filepath.Dir(ckptPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ckptPath, []byte("last-good-checkpoint"), 0o644); err != nil {
		t.Fatal(err)
	}

	fullArchive := makeTarArchive(t, []tarTestEntry{
		{hdr: tar.Header{Name: "checkpoint/weights.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: bytes.Repeat([]byte("A"), 4096)},
	})
	truncated := fullArchive[:1024]
	if _, _, err := extractTarStream(bytes.NewReader(truncated), dest); err == nil {
		t.Fatal("expected error for truncated tar stream")
	}
	got, err := os.ReadFile(ckptPath)
	if err != nil || string(got) != "last-good-checkpoint" {
		t.Fatalf("checkpoint destroyed by truncated stream: %q err=%v", got, err)
	}
	entries, err := os.ReadDir(dest)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".tau-stage-") {
			t.Fatalf("leftover staging directory after failure: %s", entry.Name())
		}
	}

	if runtime.GOOS != "windows" {
		archiveFile := filepath.Join(t.TempDir(), "partial.tar")
		if err := os.WriteFile(archiveFile, fullArchive, 0o600); err != nil {
			t.Fatal(err)
		}
		execCtx, cancelExec := context.WithCancel(context.Background())
		defer cancelExec()
		cmd := exec.CommandContext(execCtx, "sh", "-c", "cat \"$1\" && exit 1", "helper", archiveFile)
		if _, _, err := streamTarCommandToDest(cancelExec, cmd, "/data/run", "blob-training", dest); err == nil {
			t.Fatal("expected error when remote tar exits non-zero")
		}
		got, err = os.ReadFile(ckptPath)
		if err != nil || string(got) != "last-good-checkpoint" {
			t.Fatalf("checkpoint overwritten despite remote tar failure: %q err=%v", got, err)
		}
		entries, err = os.ReadDir(dest)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".tau-stage-") {
				t.Fatalf("leftover staging directory after remote failure: %s", entry.Name())
			}
		}
	}
}

func TestExtractTarStreamRejectsPathCollisions(t *testing.T) {
	caseCollisionArchive := makeTarArchive(t, []tarTestEntry{
		{hdr: tar.Header{Name: "rank-A.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("upper")},
		{hdr: tar.Header{Name: "rank-a.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("lower")},
	})

	destForced := t.TempDir()
	existing := filepath.Join(destForced, "keep.txt")
	if err := os.WriteFile(existing, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := extractTarStreamWithCaseSensitivity(bytes.NewReader(caseCollisionArchive), destForced, true); err == nil || !strings.Contains(err.Error(), "collision") {
		t.Fatalf("case-insensitive collision error = %v, want collision error", err)
	}
	if got, err := os.ReadFile(existing); err != nil || string(got) != "keep" {
		t.Fatalf("existing file modified on collision: %q err=%v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(destForced, "rank-A.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial file committed despite collision: err=%v", err)
	}

	nestedCaseCollision := makeTarArchive(t, []tarTestEntry{
		{hdr: tar.Header{Name: "Sub/rank.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("one")},
		{hdr: tar.Header{Name: "sub/rank.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("two")},
	})
	if _, _, err := extractTarStreamWithCaseSensitivity(bytes.NewReader(nestedCaseCollision), t.TempDir(), true); err == nil || !strings.Contains(err.Error(), "collision") {
		t.Fatalf("nested case-insensitive collision error = %v", err)
	}

	dirSpellingCollision := makeTarArchive(t, []tarTestEntry{
		{hdr: tar.Header{Name: "Train/weights", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("weights")},
		{hdr: tar.Header{Name: "train/metrics", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("metrics")},
	})
	dirCollisionDest := t.TempDir()
	if _, _, err := extractTarStreamWithCaseSensitivity(bytes.NewReader(dirSpellingCollision), dirCollisionDest, true); err == nil || !strings.Contains(err.Error(), "collision") {
		t.Fatalf("directory spelling collision error = %v, want collision error", err)
	}
	if _, err := os.Lstat(filepath.Join(dirCollisionDest, "Train")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial directory committed despite spelling collision: err=%v", err)
	}

	nestedDirSpellingCollision := makeTarArchive(t, []tarTestEntry{
		{hdr: tar.Header{Name: "a/Train/weights", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("weights")},
		{hdr: tar.Header{Name: "a/train/metrics", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("metrics")},
	})
	if _, _, err := extractTarStreamWithCaseSensitivity(bytes.NewReader(nestedDirSpellingCollision), t.TempDir(), true); err == nil || !strings.Contains(err.Error(), "collision") {
		t.Fatalf("nested directory spelling collision error = %v, want collision error", err)
	}

	sameSpellingDir := makeTarArchive(t, []tarTestEntry{
		{hdr: tar.Header{Name: "Train/weights", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("weights")},
		{hdr: tar.Header{Name: "Train/metrics", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("metrics")},
	})
	if files, _, err := extractTarStreamWithCaseSensitivity(bytes.NewReader(sameSpellingDir), t.TempDir(), true); err != nil || files != 2 {
		t.Fatalf("same-spelling dir files = (%d, %v), want (2, nil)", files, err)
	}

	exactDuplicate := makeTarArchive(t, []tarTestEntry{
		{hdr: tar.Header{Name: "rank-a.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("first")},
		{hdr: tar.Header{Name: "rank-a.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("second")},
	})
	if _, _, err := extractTarStream(bytes.NewReader(exactDuplicate), t.TempDir()); err == nil || !strings.Contains(err.Error(), "collision") {
		t.Fatalf("exact duplicate error = %v, want collision error", err)
	}

	probeDir := t.TempDir()
	probeRoot, err := os.OpenRoot(probeDir)
	if err != nil {
		t.Fatal(err)
	}
	hostCaseInsensitive, err := isCaseInsensitiveRoot(probeRoot)
	_ = probeRoot.Close()
	if err != nil {
		t.Fatal(err)
	}

	hostDest := t.TempDir()
	files, _, err := extractTarStream(bytes.NewReader(caseCollisionArchive), hostDest)
	if hostCaseInsensitive {
		if err == nil || !strings.Contains(err.Error(), "collision") {
			t.Fatalf("case-insensitive host error = %v, want collision error", err)
		}
		if _, _, err := extractTarStream(bytes.NewReader(dirSpellingCollision), t.TempDir()); err == nil || !strings.Contains(err.Error(), "collision") {
			t.Fatalf("case-insensitive host dir spelling error = %v, want collision error", err)
		}
	} else {
		if err != nil || files != 2 {
			t.Fatalf("case-sensitive host result = (%d, %v), want (2, nil)", files, err)
		}
		if files, _, err := extractTarStream(bytes.NewReader(dirSpellingCollision), t.TempDir()); err != nil || files != 2 {
			t.Fatalf("case-sensitive host dir spelling result = (%d, %v), want (2, nil)", files, err)
		}
	}
}

func TestExtractTarStreamRollsBackEarlierReplacementsOnCommitFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory permissions do not apply on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses read-only directory permission checks")
	}

	dest := t.TempDir()
	writableDir := filepath.Join(dest, "checkpoint")
	readonlyDir := filepath.Join(dest, "readonly-child")
	if err := os.MkdirAll(writableDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(readonlyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	shard0 := filepath.Join(writableDir, "shard-0.bin")
	shard1 := filepath.Join(readonlyDir, "shard-1.bin")
	if err := os.WriteFile(shard0, []byte("old-shard-0"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shard1, []byte("old-shard-1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(readonlyDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(readonlyDir, 0o755)
	})

	archive := makeTarArchive(t, []tarTestEntry{
		{hdr: tar.Header{Name: "checkpoint/shard-0.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new-shard-0")},
		{hdr: tar.Header{Name: "newdir/extra.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new-extra")},
		{hdr: tar.Header{Name: "readonly-child/shard-1.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new-shard-1")},
	})
	if _, _, err := extractTarStream(bytes.NewReader(archive), dest); err == nil {
		t.Fatal("expected commit failure on read-only child directory")
	}

	got0, err := os.ReadFile(shard0)
	if err != nil || string(got0) != "old-shard-0" {
		t.Fatalf("shard-0 was not restored after commit failure: %q err=%v", got0, err)
	}
	fi0, err := os.Stat(shard0)
	if err != nil || fi0.Mode().Perm() != 0o600 {
		t.Fatalf("shard-0 mode after rollback = %v, err=%v, want 0600", fi0, err)
	}
	got1, err := os.ReadFile(shard1)
	if err != nil || string(got1) != "old-shard-1" {
		t.Fatalf("shard-1 was modified: %q err=%v", got1, err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "newdir")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("newly created dir was not rolled back: err=%v", err)
	}
	entries, err := os.ReadDir(dest)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".tau-stage-") {
			t.Fatalf("leftover staging directory after rollback: %s", entry.Name())
		}
	}
}

func TestExtractTarStreamPreservesPrivatePermissionsAndHonorsUmask(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions and umask do not apply on Windows")
	}

	t.Run("refresh does not broaden existing file modes", func(t *testing.T) {
		setTestUmask(t, 0o022)
		dest := t.TempDir()
		if err := os.Chmod(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		privFile := filepath.Join(dest, "weights.bin")
		privScript := filepath.Join(dest, "run.sh")
		groupFile := filepath.Join(dest, "metrics.json")
		if err := os.WriteFile(privFile, []byte("old-w"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(privScript, []byte("old-s"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(groupFile, []byte("old-m"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(groupFile, 0o640); err != nil {
			t.Fatal(err)
		}

		archive := makeTarArchive(t, []tarTestEntry{
			{hdr: tar.Header{Name: "weights.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new-w")},
			{hdr: tar.Header{Name: "run.sh", Typeflag: tar.TypeReg, Mode: 0o755}, body: []byte("new-s")},
			{hdr: tar.Header{Name: "metrics.json", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new-m")},
			{hdr: tar.Header{Name: "brand-new.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new")},
		})
		if _, _, err := extractTarStream(bytes.NewReader(archive), dest); err != nil {
			t.Fatalf("extractTarStream: %v", err)
		}
		for name, wantMode := range map[string]os.FileMode{
			"weights.bin":   0o600,
			"run.sh":        0o700,
			"metrics.json":  0o640,
			"brand-new.txt": 0o644,
		} {
			fi, err := os.Stat(filepath.Join(dest, name))
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != wantMode {
				t.Fatalf("%s mode = %04o, want %04o", name, fi.Mode().Perm(), wantMode)
			}
		}
	})

	t.Run("new extracted files honor restrictive umask", func(t *testing.T) {
		setTestUmask(t, 0o077)
		dest := filepath.Join(t.TempDir(), "out")
		archive := makeTarArchive(t, []tarTestEntry{
			{hdr: tar.Header{Name: "weights.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("w")},
			{hdr: tar.Header{Name: "run.sh", Typeflag: tar.TypeReg, Mode: 0o755}, body: []byte("s")},
		})
		if _, _, err := extractTarStream(bytes.NewReader(archive), dest); err != nil {
			t.Fatalf("extractTarStream: %v", err)
		}
		if fi, err := os.Stat(filepath.Join(dest, "weights.bin")); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("weights.bin mode under umask 0077 = %v, err=%v, want 0600", fi, err)
		}
		if fi, err := os.Stat(filepath.Join(dest, "run.sh")); err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("run.sh mode under umask 0077 = %v, err=%v, want 0700", fi, err)
		}
	})
}

func TestHelperPodAndJobYAMLComplyWithRestrictedPodSecurity(t *testing.T) {
	spec := helperPodSpec{
		Name:      "tau-get-restricted",
		Namespace: "restricted-ws",
		LabelApp:  "tau-pvc-get",
		Image:     pvcHelperImage,
		PVCName:   "blob-training",
		Script:    "true",
	}

	assertRestrictedPodSpec := func(t *testing.T, label string, podSpec helperPodPodSpec) {
		t.Helper()
		if podSpec.SecurityContext == nil {
			t.Fatalf("%s: missing pod securityContext", label)
		}
		psc := podSpec.SecurityContext
		if psc.RunAsNonRoot == nil || !*psc.RunAsNonRoot {
			t.Fatalf("%s: pod runAsNonRoot = %v, want true", label, psc.RunAsNonRoot)
		}
		if psc.RunAsUser == nil || *psc.RunAsUser != pvcHelperRestrictedID {
			t.Fatalf("%s: pod runAsUser = %v, want %d", label, psc.RunAsUser, pvcHelperRestrictedID)
		}
		if psc.RunAsGroup == nil || *psc.RunAsGroup != pvcHelperRestrictedID {
			t.Fatalf("%s: pod runAsGroup = %v, want %d", label, psc.RunAsGroup, pvcHelperRestrictedID)
		}
		if psc.FSGroup == nil || *psc.FSGroup != pvcHelperRestrictedID || psc.FSGroupChangePolicy != "OnRootMismatch" {
			t.Fatalf("%s: pod fsGroup = (%v, %q), want (%d, OnRootMismatch)", label, psc.FSGroup, psc.FSGroupChangePolicy, pvcHelperRestrictedID)
		}
		if psc.SeccompProfile == nil || psc.SeccompProfile.Type != "RuntimeDefault" {
			t.Fatalf("%s: pod seccompProfile = %+v, want RuntimeDefault", label, psc.SeccompProfile)
		}

		if len(podSpec.Containers) != 1 {
			t.Fatalf("%s: containers = %d, want 1", label, len(podSpec.Containers))
		}
		c := podSpec.Containers[0]
		if c.SecurityContext == nil {
			t.Fatalf("%s: missing container securityContext", label)
		}
		csc := c.SecurityContext
		if csc.AllowPrivilegeEscalation == nil || *csc.AllowPrivilegeEscalation {
			t.Fatalf("%s: allowPrivilegeEscalation = %v, want false", label, csc.AllowPrivilegeEscalation)
		}
		if csc.ReadOnlyRootFilesystem == nil || !*csc.ReadOnlyRootFilesystem {
			t.Fatalf("%s: readOnlyRootFilesystem = %v, want true", label, csc.ReadOnlyRootFilesystem)
		}
		if csc.RunAsNonRoot == nil || !*csc.RunAsNonRoot {
			t.Fatalf("%s: container runAsNonRoot = %v, want true", label, csc.RunAsNonRoot)
		}
		if csc.RunAsUser == nil || *csc.RunAsUser != pvcHelperRestrictedID || csc.RunAsGroup == nil || *csc.RunAsGroup != pvcHelperRestrictedID {
			t.Fatalf("%s: container UID/GID = (%v, %v), want %d", label, csc.RunAsUser, csc.RunAsGroup, pvcHelperRestrictedID)
		}
		if csc.Capabilities == nil || !reflect.DeepEqual(csc.Capabilities.Drop, []string{"ALL"}) {
			t.Fatalf("%s: capabilities = %+v, want drop [ALL]", label, csc.Capabilities)
		}
		if csc.SeccompProfile == nil || csc.SeccompProfile.Type != "RuntimeDefault" {
			t.Fatalf("%s: container seccompProfile = %+v, want RuntimeDefault", label, csc.SeccompProfile)
		}

		mounts := map[string]string{}
		for _, m := range c.VolumeMounts {
			mounts[m.Name] = m.MountPath
		}
		if mounts["data"] != "/data" || mounts["tmp"] != "/tmp" {
			t.Fatalf("%s: volumeMounts = %+v, want data->/data and tmp->/tmp", label, mounts)
		}
		var sawPVC, sawTmp bool
		for _, v := range podSpec.Volumes {
			if v.Name == "data" && v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == "blob-training" {
				sawPVC = true
			}
			if v.Name == "tmp" && v.EmptyDir != nil {
				sawTmp = true
			}
		}
		if !sawPVC || !sawTmp {
			t.Fatalf("%s: volumes = %+v, want PVC data and emptyDir tmp", label, podSpec.Volumes)
		}
	}

	podRaw, err := helperPodYAML(spec)
	if err != nil {
		t.Fatalf("helperPodYAML: %v", err)
	}
	var pod helperPodObject
	if err := yaml.Unmarshal(podRaw, &pod); err != nil {
		t.Fatalf("unmarshal pod: %v\n%s", err, podRaw)
	}
	assertRestrictedPodSpec(t, "Pod", pod.Spec)

	jobRaw, err := helperJobYAML(spec, 180, 60)
	if err != nil {
		t.Fatalf("helperJobYAML: %v", err)
	}
	var job helperJobObject
	if err := yaml.Unmarshal(jobRaw, &job); err != nil {
		t.Fatalf("unmarshal job: %v\n%s", err, jobRaw)
	}
	assertRestrictedPodSpec(t, "Job", job.Spec.Template.Spec)
}

func TestExtractTarStreamRetainsPrivateBackupWhenRollbackRestoreFails(t *testing.T) {
	t.Run("earlier published shard restore failure retains private backup and reports path", func(t *testing.T) {
		dest := t.TempDir()
		shard0 := filepath.Join(dest, "checkpoint", "shard-0.bin")
		shard1 := filepath.Join(dest, "checkpoint", "shard-1.bin")
		if err := os.MkdirAll(filepath.Dir(shard0), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(shard0, []byte("old-shard-0"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(shard1, []byte("old-shard-1"), 0o644); err != nil {
			t.Fatal(err)
		}

		archive := makeTarArchive(t, []tarTestEntry{
			{hdr: tar.Header{Name: "checkpoint/shard-0.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new-shard-0")},
			{hdr: tar.Header{Name: "checkpoint/shard-1.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new-shard-1")},
		})
		staged, err := stageTarStream(bytes.NewReader(archive), dest)
		if err != nil {
			t.Fatalf("stageTarStream: %v", err)
		}
		stageName := staged.stageName
		wantBackupRel := filepath.Join(stageName, "backup", "checkpoint", "shard-0.bin")
		wantBackupPath := filepath.Join(dest, wantBackupRel)
		shard1StageRel := filepath.Join(stageName, "payload", "checkpoint", "shard-1.bin")

		staged.renameFn = func(oldname, newname string) error {
			if oldname == shard1StageRel {
				return errors.New("simulated publish failure on shard-1")
			}
			if oldname == wantBackupRel {
				return errors.New("simulated rollback restore failure on shard-0")
			}
			return staged.destRoot.Rename(oldname, newname)
		}

		commitErr := staged.commit()
		cleanupErr := staged.cleanup()
		if cleanupErr != nil {
			t.Fatalf("cleanup: %v", cleanupErr)
		}
		if commitErr == nil {
			t.Fatal("expected commit error")
		}
		if !strings.Contains(commitErr.Error(), "restore ") || !strings.Contains(commitErr.Error(), wantBackupPath) {
			t.Fatalf("commit error = %v, want restore error with backup path %q", commitErr, wantBackupPath)
		}

		gotBackup, err := os.ReadFile(wantBackupPath)
		if err != nil || string(gotBackup) != "old-shard-0" {
			t.Fatalf("retained backup at %s = %q, err=%v", wantBackupPath, gotBackup, err)
		}
		if _, err := os.Lstat(filepath.Join(dest, stageName, "payload")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staged payload dir should be cleaned up, err=%v", err)
		}
		if runtime.GOOS != "windows" {
			for _, p := range []string{filepath.Join(dest, stageName), filepath.Join(dest, stageName, "backup")} {
				fi, err := os.Stat(p)
				if err != nil {
					t.Fatalf("stat %s: %v", p, err)
				}
				if fi.Mode().Perm() != 0o700 {
					t.Fatalf("%s mode = %04o, want private 0700", p, fi.Mode().Perm())
				}
			}
		}
		// shard-1 backup was restored cleanly.
		got1, err := os.ReadFile(shard1)
		if err != nil || string(got1) != "old-shard-1" {
			t.Fatalf("shard-1 = %q, err=%v", got1, err)
		}
	})

	t.Run("current shard restore failure retains private backup and reports path", func(t *testing.T) {
		dest := t.TempDir()
		shard0 := filepath.Join(dest, "shard-0.bin")
		if err := os.WriteFile(shard0, []byte("last-good-cur"), 0o600); err != nil {
			t.Fatal(err)
		}
		archive := makeTarArchive(t, []tarTestEntry{
			{hdr: tar.Header{Name: "shard-0.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new-cur")},
		})
		staged, err := stageTarStream(bytes.NewReader(archive), dest)
		if err != nil {
			t.Fatalf("stageTarStream: %v", err)
		}
		stageName := staged.stageName
		wantBackupRel := filepath.Join(stageName, "backup", "shard-0.bin")
		wantBackupPath := filepath.Join(dest, wantBackupRel)
		stageRel := filepath.Join(stageName, "payload", "shard-0.bin")

		staged.renameFn = func(oldname, newname string) error {
			if oldname == stageRel {
				return errors.New("simulated publish failure")
			}
			if oldname == wantBackupRel {
				return errors.New("simulated restore failure")
			}
			return staged.destRoot.Rename(oldname, newname)
		}

		commitErr := staged.commit()
		if err := staged.cleanup(); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
		if commitErr == nil || !strings.Contains(commitErr.Error(), wantBackupPath) {
			t.Fatalf("commit error = %v, want backup path %q", commitErr, wantBackupPath)
		}
		gotBackup, err := os.ReadFile(wantBackupPath)
		if err != nil || string(gotBackup) != "last-good-cur" {
			t.Fatalf("retained backup = %q, err=%v", gotBackup, err)
		}
	})
}

func TestExtractTarStreamRecoversInterruptedRefreshOnRestart(t *testing.T) {
	type simulatedCrash struct{}

	assertNoStageDirs := func(t *testing.T, dest string) {
		t.Helper()
		entries, err := os.ReadDir(dest)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), tarStageDirPrefix) {
				t.Fatalf("leftover stage dir after recovery: %s", entry.Name())
			}
		}
	}

	setupTwoShardDest := func(t *testing.T) (dest, shard0, shard1, rootUnrelated, nestedUnrelated string) {
		t.Helper()
		dest = t.TempDir()
		shard0 = filepath.Join(dest, "checkpoint", "shard-0.bin")
		shard1 = filepath.Join(dest, "checkpoint", "shard-1.bin")
		rootUnrelated = filepath.Join(dest, "unrelated.txt")
		nestedUnrelated = filepath.Join(dest, "checkpoint", "notes.txt")
		if err := os.MkdirAll(filepath.Dir(shard0), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(shard0, []byte("old-shard-0"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(shard1, []byte("old-shard-1"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(rootUnrelated, []byte("keep-root"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(nestedUnrelated, []byte("keep-nested"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dest, shard0, shard1, rootUnrelated, nestedUnrelated
	}

	crashCommitAfterRename := func(t *testing.T, dest string, archive []byte, crashAfter func(stageName, oldname, newname string) bool) string {
		t.Helper()
		staged, err := stageTarStream(bytes.NewReader(archive), dest)
		if err != nil {
			t.Fatalf("stageTarStream: %v", err)
		}
		stageName := staged.stageName
		staged.renameFn = func(oldname, newname string) error {
			if err := staged.destRoot.Rename(oldname, newname); err != nil {
				return err
			}
			if crashAfter(stageName, oldname, newname) {
				panic(simulatedCrash{})
			}
			return nil
		}
		crashed := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					if _, ok := r.(simulatedCrash); ok {
						crashed = true
						return
					}
					panic(r)
				}
			}()
			_ = staged.commit()
		}()
		// Simulate abrupt CLI termination: close only the root fd without rollback or cleanup.
		_ = staged.destRoot.Close()
		if !crashed {
			t.Fatal("commit did not hit simulated crash point")
		}
		return stageName
	}

	t.Run("crash after moving first shard to backup recovers missing shard on restart", func(t *testing.T) {
		dest, shard0, shard1, rootUnrelated, nestedUnrelated := setupTwoShardDest(t)
		archive := makeTarArchive(t, []tarTestEntry{
			{hdr: tar.Header{Name: "checkpoint/shard-0.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new-shard-0")},
			{hdr: tar.Header{Name: "checkpoint/shard-1.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new-shard-1")},
			{hdr: tar.Header{Name: "newdir/extra.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new-extra")},
		})

		crashCommitAfterRename(t, dest, archive, func(stageName, oldname, newname string) bool {
			return oldname == filepath.Join("checkpoint", "shard-0.bin") &&
				newname == filepath.Join(stageName, "backup", "checkpoint", "shard-0.bin")
		})

		// Verify the exact broken intermediate state feiskyer described: first shard is missing.
		if _, err := os.Lstat(shard0); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected shard-0 to be missing right after crash, err=%v", err)
		}

		// Restarting with a failing download must still recover the complete prior generation.
		if _, _, err := extractTarStream(bytes.NewReader([]byte("truncated-stream")), dest); err == nil {
			t.Fatal("expected error for truncated restart stream")
		}

		if got, err := os.ReadFile(shard0); err != nil || string(got) != "old-shard-0" {
			t.Fatalf("shard-0 after recovery = %q, err=%v, want old-shard-0", got, err)
		}
		if runtime.GOOS != "windows" {
			if fi, err := os.Stat(shard0); err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("shard-0 mode after recovery = %v, err=%v, want 0600", fi, err)
			}
		}
		if got, err := os.ReadFile(shard1); err != nil || string(got) != "old-shard-1" {
			t.Fatalf("shard-1 after recovery = %q, err=%v, want old-shard-1", got, err)
		}
		if _, err := os.Lstat(filepath.Join(dest, "newdir")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("newdir should be removed on recovery, err=%v", err)
		}
		if got, err := os.ReadFile(rootUnrelated); err != nil || string(got) != "keep-root" {
			t.Fatalf("root unrelated file = %q, err=%v", got, err)
		}
		if got, err := os.ReadFile(nestedUnrelated); err != nil || string(got) != "keep-nested" {
			t.Fatalf("nested unrelated file = %q, err=%v", got, err)
		}
		assertNoStageDirs(t, dest)
	})

	t.Run("crash after replacing first shard recovers mixed generation without removing unrelated files", func(t *testing.T) {
		dest, shard0, shard1, rootUnrelated, nestedUnrelated := setupTwoShardDest(t)
		archive := makeTarArchive(t, []tarTestEntry{
			{hdr: tar.Header{Name: "newdir/extra.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new-extra")},
			{hdr: tar.Header{Name: "checkpoint/shard-0.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new-shard-0")},
			{hdr: tar.Header{Name: "checkpoint/shard-1.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("new-shard-1")},
		})

		crashCommitAfterRename(t, dest, archive, func(stageName, oldname, newname string) bool {
			return oldname == filepath.Join(stageName, "payload", "checkpoint", "shard-0.bin") &&
				newname == filepath.Join("checkpoint", "shard-0.bin")
		})

		// Verify mixed generation right after crash: shard-0 is new while shard-1 is still old.
		if got, err := os.ReadFile(shard0); err != nil || string(got) != "new-shard-0" {
			t.Fatalf("expected mixed generation shard-0=new-shard-0, got %q err=%v", got, err)
		}
		if got, err := os.ReadFile(shard1); err != nil || string(got) != "old-shard-1" {
			t.Fatalf("expected mixed generation shard-1=old-shard-1, got %q err=%v", got, err)
		}

		// Place an unrelated file inside the newly created directory before restart.
		userFileInNewDir := filepath.Join(dest, "newdir", "user-added.txt")
		if err := os.WriteFile(userFileInNewDir, []byte("keep-user-file"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Restart with a failing download: recovery restores old shard-0, removes extra.bin, keeps unrelated files.
		if _, _, err := extractTarStream(bytes.NewReader([]byte("truncated-stream")), dest); err == nil {
			t.Fatal("expected error for truncated restart stream")
		}

		if got, err := os.ReadFile(shard0); err != nil || string(got) != "old-shard-0" {
			t.Fatalf("shard-0 after recovery = %q, err=%v, want old-shard-0", got, err)
		}
		if runtime.GOOS != "windows" {
			if fi, err := os.Stat(shard0); err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("shard-0 mode after recovery = %v, err=%v, want 0600", fi, err)
			}
		}
		if got, err := os.ReadFile(shard1); err != nil || string(got) != "old-shard-1" {
			t.Fatalf("shard-1 after recovery = %q, err=%v, want old-shard-1", got, err)
		}
		if _, err := os.Lstat(filepath.Join(dest, "newdir", "extra.bin")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("partially published newdir/extra.bin should be removed, err=%v", err)
		}
		if got, err := os.ReadFile(userFileInNewDir); err != nil || string(got) != "keep-user-file" {
			t.Fatalf("unrelated file in newdir was modified: %q err=%v", got, err)
		}
		if got, err := os.ReadFile(rootUnrelated); err != nil || string(got) != "keep-root" {
			t.Fatalf("root unrelated file = %q, err=%v", got, err)
		}
		if got, err := os.ReadFile(nestedUnrelated); err != nil || string(got) != "keep-nested" {
			t.Fatalf("nested unrelated file = %q, err=%v", got, err)
		}
		assertNoStageDirs(t, dest)
	})

	t.Run("restart with valid generation recovers first and preserves original permissions", func(t *testing.T) {
		dest, shard0, shard1, rootUnrelated, _ := setupTwoShardDest(t)
		v2 := makeTarArchive(t, []tarTestEntry{
			{hdr: tar.Header{Name: "checkpoint/shard-0.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("v2-shard-0")},
			{hdr: tar.Header{Name: "checkpoint/shard-1.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("v2-shard-1")},
		})

		crashCommitAfterRename(t, dest, v2, func(stageName, oldname, newname string) bool {
			return oldname == filepath.Join("checkpoint", "shard-0.bin")
		})

		v3 := makeTarArchive(t, []tarTestEntry{
			{hdr: tar.Header{Name: "checkpoint/shard-0.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("v3-shard-0")},
			{hdr: tar.Header{Name: "checkpoint/shard-1.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("v3-shard-1")},
		})
		files, _, err := extractTarStream(bytes.NewReader(v3), dest)
		if err != nil || files != 2 {
			t.Fatalf("restart extractTarStream = (%d, %v), want (2, nil)", files, err)
		}
		if got, err := os.ReadFile(shard0); err != nil || string(got) != "v3-shard-0" {
			t.Fatalf("shard-0 = %q, err=%v", got, err)
		}
		if got, err := os.ReadFile(shard1); err != nil || string(got) != "v3-shard-1" {
			t.Fatalf("shard-1 = %q, err=%v", got, err)
		}
		if runtime.GOOS != "windows" {
			if fi, err := os.Stat(shard0); err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("shard-0 mode = %v, err=%v, want original 0600 preserved via recovery", fi, err)
			}
		}
		if got, err := os.ReadFile(rootUnrelated); err != nil || string(got) != "keep-root" {
			t.Fatalf("root unrelated file = %q, err=%v", got, err)
		}
		assertNoStageDirs(t, dest)
	})

	t.Run("leftover stage dir without commit journal does not roll back committed generation", func(t *testing.T) {
		dest, shard0, shard1, _, _ := setupTwoShardDest(t)
		v2 := makeTarArchive(t, []tarTestEntry{
			{hdr: tar.Header{Name: "checkpoint/shard-0.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("v2-shard-0")},
			{hdr: tar.Header{Name: "checkpoint/shard-1.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("v2-shard-1")},
		})
		if _, _, err := extractTarStream(bytes.NewReader(v2), dest); err != nil {
			t.Fatalf("extractTarStream(v2): %v", err)
		}
		// Simulate crash after journal removal while old backup directory still lingered.
		staleBackup := filepath.Join(dest, tarStageDirPrefix+"stale", "backup", "checkpoint", "shard-0.bin")
		if err := os.MkdirAll(filepath.Dir(staleBackup), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(staleBackup, []byte("old-shard-0"), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, _, err := extractTarStream(bytes.NewReader([]byte("truncated")), dest); err == nil {
			t.Fatal("expected error for truncated stream")
		}
		if got, err := os.ReadFile(shard0); err != nil || string(got) != "v2-shard-0" {
			t.Fatalf("committed shard-0 was overwritten: %q err=%v", got, err)
		}
		if got, err := os.ReadFile(shard1); err != nil || string(got) != "v2-shard-1" {
			t.Fatalf("committed shard-1 was overwritten: %q err=%v", got, err)
		}
	})

	t.Run("retained backup from failed in-memory rollback recovers on subsequent restart", func(t *testing.T) {
		dest, shard0, shard1, rootUnrelated, _ := setupTwoShardDest(t)
		v2 := makeTarArchive(t, []tarTestEntry{
			{hdr: tar.Header{Name: "checkpoint/shard-0.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("v2-shard-0")},
			{hdr: tar.Header{Name: "checkpoint/shard-1.bin", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("v2-shard-1")},
		})
		staged, err := stageTarStream(bytes.NewReader(v2), dest)
		if err != nil {
			t.Fatalf("stageTarStream: %v", err)
		}
		stageName := staged.stageName
		shard0BackupRel := filepath.Join(stageName, "backup", "checkpoint", "shard-0.bin")
		shard1StageRel := filepath.Join(stageName, "payload", "checkpoint", "shard-1.bin")
		staged.renameFn = func(oldname, newname string) error {
			if oldname == shard1StageRel {
				return errors.New("simulated publish failure")
			}
			if oldname == shard0BackupRel {
				return errors.New("simulated rollback restore failure")
			}
			return staged.destRoot.Rename(oldname, newname)
		}
		if err := staged.commit(); err == nil {
			t.Fatal("expected commit error")
		}
		if err := staged.cleanup(); err != nil {
			t.Fatalf("cleanup: %v", err)
		}

		// Now restart (even with a failing stream): recovery restores the retained shard-0 backup.
		if _, _, err := extractTarStream(bytes.NewReader([]byte("truncated")), dest); err == nil {
			t.Fatal("expected error for truncated restart stream")
		}
		if got, err := os.ReadFile(shard0); err != nil || string(got) != "old-shard-0" {
			t.Fatalf("shard-0 after retained-backup recovery = %q, err=%v", got, err)
		}
		if got, err := os.ReadFile(shard1); err != nil || string(got) != "old-shard-1" {
			t.Fatalf("shard-1 = %q, err=%v", got, err)
		}
		if got, err := os.ReadFile(rootUnrelated); err != nil || string(got) != "keep-root" {
			t.Fatalf("unrelated file = %q, err=%v", got, err)
		}
		assertNoStageDirs(t, dest)
	})
}

func TestPVCObjectTypeProbeScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes a POSIX shell script")
	}
	root := t.TempDir()
	extlessFile := filepath.Join(root, "checkpoint")
	if err := os.WriteFile(extlessFile, []byte("weights"), 0o600); err != nil {
		t.Fatal(err)
	}
	dottedDir := filepath.Join(root, "results.v2")
	if err := os.MkdirAll(dottedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nestedFile := filepath.Join(dottedDir, "metrics.json")
	if err := os.WriteFile(nestedFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	missingPath := filepath.Join(root, "does-not-exist")

	for _, tc := range []struct {
		name string
		path string
		want pvcObjectType
	}{
		{name: "extensionless file", path: extlessFile, want: pvcObjectTypeFile},
		{name: "dotted directory", path: dottedDir, want: pvcObjectTypeDir},
		{name: "nested file under dotted dir", path: nestedFile, want: pvcObjectTypeFile},
		{name: "missing path", path: missingPath, want: pvcObjectTypeMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command("sh", "-c", pvcObjectTypeProbeScript(), "helper", tc.path).Output()
			if err != nil {
				t.Fatalf("probe script failed: %v", err)
			}
			got, err := parsePVCObjectType(string(out))
			if err != nil || got != tc.want {
				t.Fatalf("parsePVCObjectType(%q) = (%q, %v), want (%q, nil)", string(out), got, err, tc.want)
			}
		})
	}

	if _, err := parsePVCObjectType("garbage"); err == nil {
		t.Fatal("expected error for malformed probe output")
	}
	if _, err := parsePVCObjectType(pvcObjectTypePrefix + "weird"); err == nil {
		t.Fatal("expected error for unknown object type")
	}
}
