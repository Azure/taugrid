// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/Azure/taugrid/cli/internal/jobrender"
	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	runtopology "github.com/Azure/taugrid/core/topology"
	"github.com/Azure/taugrid/core/workloadmeta"
)

type fakeRawRunner struct {
	outputs map[string]string
	errors  map[string]error
	calls   [][]string
}

func (f *fakeRawRunner) Raw(_ context.Context, args []string, _ []byte) (string, error) {
	f.calls = append(f.calls, append([]string(nil), args...))
	k := fakeRawKey(args...)
	if err := f.errors[k]; err != nil {
		return "", err
	}
	out, ok := f.outputs[k]
	if !ok {
		return "", errors.New("unexpected kubectl args: " + strings.Join(args, " "))
	}
	return out, nil
}

func fakeRawKey(args ...string) string {
	return strings.Join(args, "\x00")
}

func TestValidateRenderedQueueChecksEffectiveQueue(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{
			fakeRawKey("-n", "ray", "get", "localqueue.kueue.x-k8s.io", "sample-eval", "-o", "json"): `{"metadata":{"name":"sample-eval"},"spec":{"clusterQueue":"sample-cq"}}`,
			fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "sample-cq", "-o", "json"):              `{"metadata":{"name":"sample-cq"},"spec":{"resourceGroups":[]}}`,
		},
		errors: map[string]error{},
	}
	manifest := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  name: eval-smoke
  labels:
    kueue.x-k8s.io/queue-name: sample-eval
`)

	if err := validateRenderedQueue(context.Background(), runner, "ray", manifest, jobrender.Options{}, queueValidationPolicy{}); err != nil {
		t.Fatalf("validateRenderedQueue should accept existing queue: %v", err)
	}
	wantCalls := [][]string{
		{"-n", "ray", "get", "localqueue.kueue.x-k8s.io", "sample-eval", "-o", "json"},
		{"get", "clusterqueue.kueue.x-k8s.io", "sample-cq", "-o", "json"},
	}
	if !reflect.DeepEqual(runner.calls, wantCalls) {
		t.Fatalf("kubectl calls=%v want %v", runner.calls, wantCalls)
	}
}

func TestServerSubmissionValidationAcceptsManagedWorkspaceBacking(t *testing.T) {
	workspace := readyWorkspace()
	workspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "vision"}
	workspace.Spec.Queue = "jobqueue"
	workspace.Status.Target.ResolvedNamespace = "alpha"
	workspace.Status.Queue = tauworkspace.WorkspaceQueueStatus{
		LocalQueue:   "jobqueue",
		ClusterQueue: "tau-ws-sample",
	}
	options, err := applyWorkspaceDefaults(defaultRunDispatchOptions(), workspace, "train")
	if err != nil {
		t.Fatal(err)
	}
	options.engine = "job"
	options.team = "research"
	options.lane = "training"
	selectedOptions, err := selectRunWorkloadProfile(
		context.Background(),
		options,
		testRunProfileProvider(t, profile.ExecutionTargetSingleCluster, 1, 1),
	)
	if err != nil {
		t.Fatal(err)
	}
	selected := selectedOptions.selectedWorkloadProfile
	if selected == nil || selected.ClusterQueue != "tau-ws-sample" {
		t.Fatalf("selected profile = %#v, want managed Workspace backing", selected)
	}
	for _, workload := range []struct {
		name     string
		manifest string
	}{
		{
			name: "Job",
			manifest: `apiVersion: batch/v1
kind: Job
metadata:
  name: train
  labels:
    kueue.x-k8s.io/queue-name: jobqueue
`,
		},
		{
			name: "RayJob",
			manifest: `apiVersion: ray.io/v1
kind: RayJob
metadata:
  name: train
  labels:
    kueue.x-k8s.io/queue-name: jobqueue
`,
		},
		{
			name: "managed workflow",
			manifest: `apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: train
  labels:
    kueue.x-k8s.io/queue-name: jobqueue
`,
		},
	} {
		t.Run(workload.name, func(t *testing.T) {
			runner := &fakeRawRunner{
				outputs: map[string]string{
					fakeRawKey("-n", "alpha", "get", "localqueue.kueue.x-k8s.io", "jobqueue", "-o", "json"): `{"metadata":{"name":"jobqueue"},"spec":{"clusterQueue":"tau-ws-sample"}}`,
					fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "tau-ws-sample", "-o", "json"):         `{"metadata":{"name":"tau-ws-sample"},"spec":{"resourceGroups":[]},"status":{"conditions":[{"type":"Active","status":"True"}]}}`,
				},
				errors: map[string]error{},
			}
			err := validateRenderedQueue(
				context.Background(),
				runner,
				"alpha",
				[]byte(workload.manifest),
				jobrender.Options{},
				queueValidationPolicy{ClusterQueue: selected.ClusterQueue},
			)
			if err != nil {
				t.Fatalf("server submission validation rejected managed Workspace backing: %v", err)
			}
		})
	}
}

func TestValidateRenderedQueueFailsClearlyWhenMissing(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{},
		errors: map[string]error{
			fakeRawKey("-n", "ray", "get", "localqueue.kueue.x-k8s.io", "research-eval", "-o", "json"): errors.New("not found"),
		},
	}
	manifest := []byte(`metadata:
  labels:
    kueue.x-k8s.io/queue-name: research-eval
`)

	err := validateRenderedQueue(context.Background(), runner, "ray", manifest, jobrender.Options{}, queueValidationPolicy{})
	if err == nil {
		t.Fatal("expected missing LocalQueue to fail")
	}
	for _, want := range []string{"LocalQueue \"research-eval\"", "namespace \"ray\"", "ask the platform owner"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("missing LocalQueue error missing %q: %v", want, err)
		}
	}
}

func TestValidateRenderedQueueNamesQueueOverrideWhenMissing(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{},
		errors: map[string]error{
			fakeRawKey("-n", "ray", "get", "localqueue.kueue.x-k8s.io", "sample-training", "-o", "json"): errors.New("not found"),
		},
	}
	manifest := []byte(`metadata:
  labels:
    kueue.x-k8s.io/queue-name: sample-training
`)

	err := validateRenderedQueue(context.Background(), runner, "ray", manifest, jobrender.Options{}, queueValidationPolicy{})
	if err == nil {
		t.Fatal("expected missing override LocalQueue to fail")
	}
	for _, want := range []string{"LocalQueue \"sample-training\"", "namespace \"ray\""} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("missing override LocalQueue error missing %q: %v", want, err)
		}
	}
}

func TestValidateRenderedQueueAcceptsExplicitTopologyOnTASOnlyFlavor(t *testing.T) {
	for _, tc := range []struct {
		name       string
		annotation string
		value      string
	}{
		{name: "unconstrained", annotation: "kueue.x-k8s.io/podset-unconstrained-topology", value: "true"},
		{name: "same-host", annotation: "kueue.x-k8s.io/podset-required-topology", value: "kubernetes.io/hostname"},
		{name: "same-accelerator-domain", annotation: "kueue.x-k8s.io/podset-required-topology", value: "tau.azure.com/accelerator-domain"},
		{name: "same-network-domain", annotation: "kueue.x-k8s.io/podset-required-topology", value: "tau.azure.com/network-domain"},
		{name: "same-site", annotation: "kueue.x-k8s.io/podset-required-topology", value: "tau.azure.com/site"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRawRunner{
				outputs: map[string]string{
					fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "jobqueue", "-o", "json"): `{"metadata":{"name":"jobqueue"},"spec":{"clusterQueue":"workspace-cq"}}`,
					fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "workspace-cq", "-o", "json"):              `{"metadata":{"name":"workspace-cq"},"spec":{"resourceGroups":[{"flavors":[{"name":"nd-h200-v5","resources":[{"name":"nvidia.com/gpu","nominalQuota":"16"}]}]}]}}`,
					fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "nd-h200-v5", "-o", "json"):              `{"metadata":{"name":"nd-h200-v5"},"spec":{"topologyName":"default-node-topology"}}`,
				},
				errors: map[string]error{},
			}
			manifest := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: jobqueue
spec:
  template:
    metadata:
      annotations:
        ` + tc.annotation + `: "` + tc.value + `"
    spec:
      containers:
      - resources:
          limits:
            nvidia.com/gpu: 1
`)
			if err := validateRenderedQueue(context.Background(), runner, "workspace", manifest, jobrender.Options{}, queueValidationPolicy{}); err != nil {
				t.Fatalf("explicit %s topology should pass connected preflight: %v", tc.name, err)
			}
		})
	}
}

func TestValidateRenderedQueueRejectsMissingTopologyOnTASOnlyFlavor(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{
			fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "jobqueue", "-o", "json"): `{"metadata":{"name":"jobqueue"},"spec":{"clusterQueue":"workspace-cq"}}`,
			fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "workspace-cq", "-o", "json"): `{"metadata":{"name":"workspace-cq"},"spec":{"resourceGroups":[{"flavors":[
				{"name":"nd-h200-v5","resources":[{"name":"nvidia.com/gpu","nominalQuota":"16"}]},
				{"name":"tau-system","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8"}]}
			]}]}}`,
			fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "nd-h200-v5", "-o", "json"): `{"metadata":{"name":"nd-h200-v5"},"spec":{"topologyName":"default-node-topology"}}`,
			fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "tau-system", "-o", "json"): `{"metadata":{"name":"tau-system"},"spec":{"topologyName":"default-node-topology"}}`,
		},
		errors: map[string]error{},
	}

	manifest := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: jobqueue
spec:
  template:
    spec:
      containers:
      - resources:
          limits:
            nvidia.com/gpu: 1
`)

	err := validateRenderedQueue(context.Background(), runner, "workspace", manifest, jobrender.Options{}, queueValidationPolicy{})
	if err == nil || !strings.Contains(err.Error(), "policy.topology") || !strings.Contains(err.Error(), "same-network-domain") {
		t.Fatalf("expected actionable connected topology preflight error, got %v", err)
	}
}

func TestValidateRenderedQueueRejectsCPUTopologyOnTopologyFreeFlavor(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{
			fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "cpu-queue", "-o", "json"): `{"metadata":{"name":"cpu-queue"},"spec":{"clusterQueue":"cpu-cq"}}`,
			fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "cpu-cq", "-o", "json"):                     `{"metadata":{"name":"cpu-cq"},"spec":{"resourceGroups":[{"flavors":[{"name":"cpu","resources":[{"name":"cpu","nominalQuota":"100"}]}]}]}}`,
			fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu", "-o", "json"):                      `{"metadata":{"name":"cpu"},"spec":{}}`,
		},
		errors: map[string]error{},
	}
	manifest := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: cpu-queue
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      containers:
      - resources:
          requests:
            cpu: "1"
`)

	err := validateRenderedQueue(context.Background(), runner, "workspace", manifest, jobrender.Options{}, queueValidationPolicy{})
	if err == nil || !strings.Contains(err.Error(), "CPU workload sets policy.topology") ||
		!strings.Contains(err.Error(), "do not support TopologyAwareScheduling") {
		t.Fatalf("expected actionable CPU topology mismatch, got %v", err)
	}
}

func TestValidateRenderedQueueAcceptsCPUTopologyOnTASFlavor(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{
			fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "cpu-queue", "-o", "json"): `{"metadata":{"name":"cpu-queue"},"spec":{"clusterQueue":"cpu-cq"}}`,
			fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "cpu-cq", "-o", "json"):                     `{"metadata":{"name":"cpu-cq"},"spec":{"resourceGroups":[{"flavors":[{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"100"}]}]}]}}`,
			fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-tas", "-o", "json"):                  `{"metadata":{"name":"cpu-tas"},"spec":{"topologyName":"default-node-topology"}}`,
		},
		errors: map[string]error{},
	}
	manifest := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: cpu-queue
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      containers:
      - resources:
          requests:
            cpu: "1"
`)

	if err := validateRenderedQueue(context.Background(), runner, "workspace", manifest, jobrender.Options{}, queueValidationPolicy{}); err != nil {
		t.Fatalf("CPU topology-capable flavor rejected: %v", err)
	}
}

func TestValidateRenderedQueueRejectsCPUTopologyWhenOnlyConflictingFlavorHasTAS(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{
			fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "shared-queue", "-o", "json"): `{"metadata":{"name":"shared-queue"},"spec":{"clusterQueue":"shared-cq"}}`,
			fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "shared-cq", "-o", "json"): `{
				"metadata":{"name":"shared-cq"},
				"spec":{"resourceGroups":[{"flavors":[
					{"name":"gpu-tas","resources":[{"name":"cpu","nominalQuota":"100"},{"name":"nvidia.com/gpu","nominalQuota":"8"}]},
					{"name":"cpu-plain","resources":[{"name":"cpu","nominalQuota":"100"}]}
				]}]}
			}`,
			fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "gpu-tas", "-o", "json"):   `{"metadata":{"name":"gpu-tas"},"spec":{"nodeLabels":{"agentpool":"gpu"},"topologyName":"default-node-topology"}}`,
			fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-plain", "-o", "json"): `{"metadata":{"name":"cpu-plain"},"spec":{"nodeLabels":{"agentpool":"cpu"}}}`,
		},
		errors: map[string]error{},
	}
	manifest := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: shared-queue
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      nodeSelector:
        agentpool: cpu
      containers:
      - resources:
          requests:
            cpu: "1"
`)

	err := validateRenderedQueue(context.Background(), runner, "workspace", manifest, jobrender.Options{}, queueValidationPolicy{})
	if err == nil || !strings.Contains(err.Error(), "CPU workload sets policy.topology") ||
		!strings.Contains(err.Error(), "do not support TopologyAwareScheduling") {
		t.Fatalf("expected conflicting GPU TAS flavor to be filtered out, got %v", err)
	}
}

func TestValidateRenderedQueueFiltersCPUTopologyFlavorsByTolerations(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{
			fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "shared-queue", "-o", "json"): `{"metadata":{"name":"shared-queue"},"spec":{"clusterQueue":"shared-cq"}}`,
			fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "shared-cq", "-o", "json"): `{
				"metadata":{"name":"shared-cq"},
				"spec":{"resourceGroups":[{"flavors":[
					{"name":"tainted-tas","resources":[{"name":"cpu","nominalQuota":"100"}]},
					{"name":"cpu-plain","resources":[{"name":"cpu","nominalQuota":"100"}]}
				]}]}
			}`,
			fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "tainted-tas", "-o", "json"): `{"metadata":{"name":"tainted-tas"},"spec":{"nodeTaints":[{"key":"sku","value":"gpu","effect":"NoSchedule"}],"topologyName":"default-node-topology"}}`,
			fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-plain", "-o", "json"):   `{"metadata":{"name":"cpu-plain"},"spec":{}}`,
		},
		errors: map[string]error{},
	}
	untolerated := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: shared-queue
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      containers:
      - resources:
          requests:
            cpu: "1"
`)
	err := validateRenderedQueue(context.Background(), runner, "workspace", untolerated, jobrender.Options{}, queueValidationPolicy{})
	if err == nil || !strings.Contains(err.Error(), "CPU workload sets policy.topology") ||
		!strings.Contains(err.Error(), "do not support TopologyAwareScheduling") {
		t.Fatalf("expected untolerated TAS flavor to be filtered out, got %v", err)
	}

	tolerated := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: shared-queue
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      tolerations:
      - key: sku
        operator: Equal
        value: gpu
        effect: NoSchedule
      containers:
      - resources:
          requests:
            cpu: "1"
`)
	if err := validateRenderedQueue(context.Background(), runner, "workspace", tolerated, jobrender.Options{}, queueValidationPolicy{}); err != nil {
		t.Fatalf("expected tolerated TAS flavor to pass, got %v", err)
	}
}

func TestValidateRenderedQueueCPUTopologyRespectsCohortAndFractionalCeilings(t *testing.T) {
	makeJob := func(parallelism int, cpuReq, cpuLimit string) []byte {
		limitLine := ""
		if cpuLimit != "" {
			limitLine = "\n          limits:\n            cpu: " + cpuLimit
		}
		return []byte(fmt.Sprintf(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: cpu-queue
spec:
  parallelism: %d
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      containers:
      - resources:
          requests:
            cpu: %s%s
`, parallelism, cpuReq, limitLine))
	}

	t.Run("cohort omitted borrowingLimit allows borrowing on zero-nominal TAS flavor", func(t *testing.T) {
		runner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "cpu-queue", "-o", "json"): `{"metadata":{"name":"cpu-queue"},"spec":{"clusterQueue":"cpu-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "cpu-cq", "-o", "json"): `{
					"metadata":{"name":"cpu-cq"},
					"spec":{
						"cohortName":"shared",
						"resourceGroups":[{"flavors":[
							{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"0"}]},
							{"name":"cpu-plain","resources":[{"name":"cpu","nominalQuota":"100"}]}
						]}]
					}
				}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-tas", "-o", "json"):   `{"metadata":{"name":"cpu-tas"},"spec":{"topologyName":"default-node-topology"}}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-plain", "-o", "json"): `{"metadata":{"name":"cpu-plain"},"spec":{}}`,
			},
			errors: map[string]error{},
		}
		if err := validateRenderedQueue(context.Background(), runner, "workspace", makeJob(1, `"2"`, ""), jobrender.Options{}, queueValidationPolicy{}); err != nil {
			t.Fatalf("expected cohort TAS flavor with omitted borrowingLimit to pass, got %v", err)
		}
	})

	t.Run("standalone 1-CPU TAS flavor rejects 2-CPU pod and 2x750m indexed Job", func(t *testing.T) {
		runner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "cpu-queue", "-o", "json"): `{"metadata":{"name":"cpu-queue"},"spec":{"clusterQueue":"cpu-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "cpu-cq", "-o", "json"):                     `{"metadata":{"name":"cpu-cq"},"spec":{"resourceGroups":[{"flavors":[{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"1"}]}]}]}}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-tas", "-o", "json"):                  `{"metadata":{"name":"cpu-tas"},"spec":{"topologyName":"default-node-topology"}}`,
			},
			errors: map[string]error{},
		}
		if err := validateRenderedQueue(context.Background(), runner, "workspace", makeJob(1, `"1"`, `"2"`), jobrender.Options{}, queueValidationPolicy{}); err != nil {
			t.Fatalf("expected 1-CPU request (with 2-CPU limit) to fit 1-CPU ceiling, got %v", err)
		}
		if err := validateRenderedQueue(context.Background(), runner, "workspace", makeJob(1, `"2"`, ""), jobrender.Options{}, queueValidationPolicy{}); err == nil {
			t.Fatal("expected 2-CPU pod to be rejected by 1-CPU standalone TAS flavor")
		}
		if err := validateRenderedQueue(context.Background(), runner, "workspace", makeJob(2, `"750m"`, ""), jobrender.Options{}, queueValidationPolicy{}); err == nil {
			t.Fatal("expected 2x750m (1.5 CPU) Job to be rejected by 1-CPU standalone TAS flavor")
		}
	})

	t.Run("fractional 500m ceiling distinguishes 500m from 750m", func(t *testing.T) {
		runner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "cpu-queue", "-o", "json"): `{"metadata":{"name":"cpu-queue"},"spec":{"clusterQueue":"cpu-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "cpu-cq", "-o", "json"): `{
					"metadata":{"name":"cpu-cq"},
					"spec":{"resourceGroups":[{"flavors":[
						{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"500m"}]},
						{"name":"cpu-plain","resources":[{"name":"cpu","nominalQuota":"100"}]}
					]}]}
				}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-tas", "-o", "json"):   `{"metadata":{"name":"cpu-tas"},"spec":{"topologyName":"default-node-topology"}}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-plain", "-o", "json"): `{"metadata":{"name":"cpu-plain"},"spec":{}}`,
			},
			errors: map[string]error{},
		}
		if err := validateRenderedQueue(context.Background(), runner, "workspace", makeJob(1, `"500m"`, `"2"`), jobrender.Options{}, queueValidationPolicy{}); err != nil {
			t.Fatalf("expected 500m pod to fit 500m TAS flavor, got %v", err)
		}
		if err := validateRenderedQueue(context.Background(), runner, "workspace", makeJob(1, `"750m"`, ""), jobrender.Options{}, queueValidationPolicy{}); err == nil {
			t.Fatal("expected 750m pod to be rejected by 500m TAS flavor")
		}
	})
}

func TestRenderedQueueContractUnifiedPodWalkPreservesGPUPrecedenceAndPerPodTolerations(t *testing.T) {
	t.Run("GPU precedence ignores CPU-only head selector and tolerations", func(t *testing.T) {
		manifest := []byte(`apiVersion: ray.io/v1
kind: RayJob
metadata:
  labels:
    kueue.x-k8s.io/queue-name: jobqueue
spec:
  rayClusterSpec:
    headGroupSpec:
      template:
        spec:
          nodeSelector:
            agentpool: cpu
          tolerations:
          - key: pool
            operator: Equal
            value: cpu
            effect: NoSchedule
          containers:
          - name: ray-head
            resources:
              requests:
                cpu: "2"
    workerGroupSpecs:
    - replicas: 2
      template:
        metadata:
          annotations:
            kueue.x-k8s.io/podset-unconstrained-topology: "true"
        spec:
          nodeSelector:
            agentpool: gpu
          tolerations:
          - key: sku
            operator: Equal
            value: gpu
            effect: NoSchedule
          containers:
          - name: ray-worker
            resources:
              requests:
                cpu: "4"
              limits:
                nvidia.com/gpu: 1
`)
		contract, err := renderedQueueContractFromManifest(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if contract.GPUCount != 2 || !contract.CPURequest || !contract.TopologyRequest {
			t.Fatalf("contract = %+v, want GPUCount=2 CPURequest=true TopologyRequest=true", contract)
		}
		if !reflect.DeepEqual(contract.NodeSelector, map[string]string{"agentpool": "gpu"}) {
			t.Fatalf("NodeSelector = %v, want GPU worker selector only", contract.NodeSelector)
		}
		if len(contract.PodTolerations) != 1 || len(contract.PodTolerations[0]) != 1 || contract.PodTolerations[0][0].Key != "sku" {
			t.Fatalf("PodTolerations = %#v, want single GPU pod toleration set", contract.PodTolerations)
		}
	})

	t.Run("CPU-only multi-pod manifest preserves per-pod toleration sets", func(t *testing.T) {
		manifest := []byte(`apiVersion: ray.io/v1
kind: RayJob
metadata:
  labels:
    kueue.x-k8s.io/queue-name: shared-queue
spec:
  rayClusterSpec:
    headGroupSpec:
      template:
        spec:
          nodeSelector:
            agentpool: cpu
          tolerations:
          - key: sku
            operator: Equal
            value: gpu
            effect: NoSchedule
          containers:
          - name: ray-head
            resources:
              requests:
                cpu: "500m"
    workerGroupSpecs:
    - replicas: 2
      template:
        metadata:
          annotations:
            kueue.x-k8s.io/podset-unconstrained-topology: "true"
        spec:
          nodeSelector:
            agentpool: cpu
          containers:
          - name: ray-worker
            resources:
              requests:
                cpu: "750m"
`)
		contract, err := renderedQueueContractFromManifest(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if contract.GPUCount != 0 || !contract.CPURequest || !contract.TopologyRequest {
			t.Fatalf("contract = %+v, want CPU-only TAS contract", contract)
		}
		if len(contract.CPUPodSets) != 2 {
			t.Fatalf("CPUPodSets = %#v, want 2 pod sets (head + worker)", contract.CPUPodSets)
		}
		headPS := contract.CPUPodSets[0]
		workerPS := contract.CPUPodSets[1]
		if got := headPS.Requests["cpu"]; got.MilliValue() != 500 || headPS.TopologyRequest {
			t.Fatalf("head podset = %#v, want 500m unannotated head", headPS)
		}
		if got := workerPS.Requests["cpu"]; got.MilliValue() != 1500 || !workerPS.TopologyRequest {
			t.Fatalf("worker podset = %#v, want 1500m (2x750m) topology worker", workerPS)
		}
		if !reflect.DeepEqual(headPS.NodeSelector, map[string]string{"agentpool": "cpu"}) ||
			!reflect.DeepEqual(workerPS.NodeSelector, map[string]string{"agentpool": "cpu"}) {
			t.Fatalf("NodeSelectors = head:%v worker:%v, want cpu selector on both", headPS.NodeSelector, workerPS.NodeSelector)
		}
		if len(headPS.Tolerations) != 1 || headPS.Tolerations[0].Key != "sku" || headPS.Tolerations[0].Value != "gpu" {
			t.Fatalf("head tolerations = %#v, want sku=gpu toleration", headPS.Tolerations)
		}
		if len(workerPS.Tolerations) != 0 {
			t.Fatalf("worker tolerations = %#v, want untolerated worker pod set", workerPS.Tolerations)
		}

		// Because the worker pod does not tolerate sku=gpu:NoSchedule, a tainted TAS flavor must be rejected.
		runner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "shared-queue", "-o", "json"): `{"metadata":{"name":"shared-queue"},"spec":{"clusterQueue":"shared-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "shared-cq", "-o", "json"): `{
					"metadata":{"name":"shared-cq"},
					"spec":{"resourceGroups":[{"flavors":[
						{"name":"tainted-tas","resources":[{"name":"cpu","nominalQuota":"100"}]},
						{"name":"cpu-plain","resources":[{"name":"cpu","nominalQuota":"100"}]}
					]}]}
				}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "tainted-tas", "-o", "json"): `{"metadata":{"name":"tainted-tas"},"spec":{"nodeTaints":[{"key":"sku","value":"gpu","effect":"NoSchedule"}],"topologyName":"default-node-topology"}}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-plain", "-o", "json"):   `{"metadata":{"name":"cpu-plain"},"spec":{}}`,
			},
			errors: map[string]error{},
		}
		err = validateRenderedQueue(context.Background(), runner, "workspace", manifest, jobrender.Options{}, queueValidationPolicy{})
		if err == nil || !strings.Contains(err.Error(), "do not support TopologyAwareScheduling") {
			t.Fatalf("expected tainted TAS flavor to be rejected when one CPU pod lacks toleration, got %v", err)
		}
	})

	t.Run("zero milli CPU request is not treated as CPU compute", func(t *testing.T) {
		manifest := []byte(`apiVersion: batch/v1
kind: Job
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      containers:
      - resources:
          requests:
            cpu: "0m"
`)
		contract, err := renderedQueueContractFromManifest(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if contract.CPURequest || contract.TopologyRequest || len(contract.CPUPodSets) != 0 {
			t.Fatalf("0m CPU request should not trigger CPU topology validation: %+v", contract)
		}
	})
}

func TestValidateRenderedQueueMemoryMeteredCPUTopology(t *testing.T) {
	jobCPUAndMem := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: mem-queue
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      containers:
      - resources:
          requests:
            cpu: "1"
            memory: "1Gi"
`)
	jobMemOnly := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: mem-queue
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      containers:
      - resources:
          requests:
            memory: "1Gi"
`)

	for _, tc := range []struct {
		name         string
		manifest     []byte
		flavorSpec   string
		memoryQuota  string
		wantErr      bool
		wantContains string
	}{
		{
			name:         "cpu+memory job rejected on memory-only queue without topologyName",
			manifest:     jobCPUAndMem,
			flavorSpec:   `{}`,
			memoryQuota:  "16Gi",
			wantErr:      true,
			wantContains: "do not support TopologyAwareScheduling",
		},
		{
			name:        "cpu+memory job accepted on memory-only queue with TAS flavor",
			manifest:    jobCPUAndMem,
			flavorSpec:  `{"topologyName":"default-node-topology"}`,
			memoryQuota: "16Gi",
			wantErr:     false,
		},
		{
			name:         "cpu+memory job rejected when memory TAS flavor quota is too small",
			manifest:     jobCPUAndMem,
			flavorSpec:   `{"topologyName":"default-node-topology"}`,
			memoryQuota:  "512Mi",
			wantErr:      true,
			wantContains: "enough capacity",
		},
		{
			name:         "memory-only job rejected on memory-only queue without topologyName",
			manifest:     jobMemOnly,
			flavorSpec:   `{}`,
			memoryQuota:  "16Gi",
			wantErr:      true,
			wantContains: "do not support TopologyAwareScheduling",
		},
		{
			name:        "memory-only job accepted on memory-only queue with TAS flavor",
			manifest:    jobMemOnly,
			flavorSpec:  `{"topologyName":"default-node-topology"}`,
			memoryQuota: "16Gi",
			wantErr:     false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRawRunner{
				outputs: map[string]string{
					fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "mem-queue", "-o", "json"): `{"metadata":{"name":"mem-queue"},"spec":{"clusterQueue":"mem-cq"}}`,
					fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "mem-cq", "-o", "json"): fmt.Sprintf(`{
						"metadata":{"name":"mem-cq"},
						"spec":{"resourceGroups":[{"flavors":[{"name":"mem-flavor","resources":[{"name":"memory","nominalQuota":%q}]}]}]}
					}`, tc.memoryQuota),
					fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "mem-flavor", "-o", "json"): fmt.Sprintf(`{"metadata":{"name":"mem-flavor"},"spec":%s}`, tc.flavorSpec),
				},
				errors: map[string]error{},
			}
			err := validateRenderedQueue(context.Background(), runner, "workspace", tc.manifest, jobrender.Options{}, queueValidationPolicy{})
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), tc.wantContains) {
					t.Fatalf("expected error containing %q, got %v", tc.wantContains, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected validation to pass, got %v", err)
			}
		})
	}
}

func TestValidateRenderedQueueRayJobIncludesHeadInQuotaCheck(t *testing.T) {
	makeRayJob := func(headSelector, workerSelector, headRes, workerRes string) []byte {
		headSelBlock := ""
		if headSelector != "" {
			headSelBlock = "\n          nodeSelector:\n            " + headSelector
		}
		workerSelBlock := ""
		if workerSelector != "" {
			workerSelBlock = "\n          nodeSelector:\n            " + workerSelector
		}
		return []byte(fmt.Sprintf(`apiVersion: ray.io/v1
kind: RayJob
metadata:
  labels:
    kueue.x-k8s.io/queue-name: cpu-queue
spec:
  rayClusterSpec:
    headGroupSpec:
      template:
        spec:%s
          containers:
          - name: ray-head
            resources:
              requests:
                %s
    workerGroupSpecs:
    - replicas: 1
      template:
        metadata:
          annotations:
            kueue.x-k8s.io/podset-unconstrained-topology: "true"
        spec:%s
          containers:
          - name: ray-worker
            resources:
              requests:
                %s
`, headSelBlock, headRes, workerSelBlock, workerRes))
	}

	t.Run("single 3-CPU non-borrowing TAS flavor rejects 2-CPU head plus 2-CPU worker", func(t *testing.T) {
		runner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "cpu-queue", "-o", "json"): `{"metadata":{"name":"cpu-queue"},"spec":{"clusterQueue":"cpu-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "cpu-cq", "-o", "json"):                     `{"metadata":{"name":"cpu-cq"},"spec":{"resourceGroups":[{"flavors":[{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"3"}]}]}]}}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-tas", "-o", "json"):                  `{"metadata":{"name":"cpu-tas"},"spec":{"topologyName":"default-node-topology"}}`,
			},
			errors: map[string]error{},
		}
		err := validateRenderedQueue(context.Background(), runner, "workspace", makeRayJob("", "", `cpu: "2"`, `cpu: "2"`), jobrender.Options{}, queueValidationPolicy{})
		if err == nil || !strings.Contains(err.Error(), "enough capacity") {
			t.Fatalf("expected 2+2 CPU RayJob to be rejected by 3-CPU TAS flavor, got %v", err)
		}
	})

	t.Run("single 4-CPU non-borrowing TAS flavor accepts 2-CPU head plus 2-CPU worker", func(t *testing.T) {
		runner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "cpu-queue", "-o", "json"): `{"metadata":{"name":"cpu-queue"},"spec":{"clusterQueue":"cpu-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "cpu-cq", "-o", "json"):                     `{"metadata":{"name":"cpu-cq"},"spec":{"resourceGroups":[{"flavors":[{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"4"}]}]}]}}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-tas", "-o", "json"):                  `{"metadata":{"name":"cpu-tas"},"spec":{"topologyName":"default-node-topology"}}`,
			},
			errors: map[string]error{},
		}
		if err := validateRenderedQueue(context.Background(), runner, "workspace", makeRayJob("", "", `cpu: "2"`, `cpu: "2"`), jobrender.Options{}, queueValidationPolicy{}); err != nil {
			t.Fatalf("expected 2+2 CPU RayJob to fit 4-CPU TAS flavor, got %v", err)
		}
	})

	t.Run("separate plain flavor allows 2-CPU head alongside 2-CPU worker on 3-CPU TAS flavor", func(t *testing.T) {
		runner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "cpu-queue", "-o", "json"): `{"metadata":{"name":"cpu-queue"},"spec":{"clusterQueue":"cpu-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "cpu-cq", "-o", "json"): `{
					"metadata":{"name":"cpu-cq"},
					"spec":{"resourceGroups":[{"flavors":[
						{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"3"}]},
						{"name":"cpu-plain","resources":[{"name":"cpu","nominalQuota":"4"}]}
					]}]}
				}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-tas", "-o", "json"):   `{"metadata":{"name":"cpu-tas"},"spec":{"topologyName":"default-node-topology"}}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-plain", "-o", "json"): `{"metadata":{"name":"cpu-plain"},"spec":{}}`,
			},
			errors: map[string]error{},
		}
		if err := validateRenderedQueue(context.Background(), runner, "workspace", makeRayJob("", "", `cpu: "2"`, `cpu: "2"`), jobrender.Options{}, queueValidationPolicy{}); err != nil {
			t.Fatalf("expected separate flavors to accept 2-CPU head + 2-CPU worker, got %v", err)
		}
	})

	t.Run("distinct head and worker selectors place pod sets on separate flavors without conflict", func(t *testing.T) {
		runner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "cpu-queue", "-o", "json"): `{"metadata":{"name":"cpu-queue"},"spec":{"clusterQueue":"cpu-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "cpu-cq", "-o", "json"): `{
					"metadata":{"name":"cpu-cq"},
					"spec":{"resourceGroups":[{"flavors":[
						{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"3"}]},
						{"name":"cpu-plain","resources":[{"name":"cpu","nominalQuota":"4"}]}
					]}]}
				}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-tas", "-o", "json"):   `{"metadata":{"name":"cpu-tas"},"spec":{"nodeLabels":{"agentpool":"tas"},"topologyName":"default-node-topology"}}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-plain", "-o", "json"): `{"metadata":{"name":"cpu-plain"},"spec":{"nodeLabels":{"agentpool":"plain"}}}`,
			},
			errors: map[string]error{},
		}
		if err := validateRenderedQueue(context.Background(), runner, "workspace", makeRayJob("agentpool: plain", "agentpool: tas", `cpu: "2"`, `cpu: "2"`), jobrender.Options{}, queueValidationPolicy{}); err != nil {
			t.Fatalf("expected separate head/worker selectors to use separate flavors, got %v", err)
		}
		if err := validateRenderedQueue(context.Background(), runner, "workspace", makeRayJob("agentpool: tas", "agentpool: tas", `cpu: "2"`, `cpu: "2"`), jobrender.Options{}, queueValidationPolicy{}); err == nil || !strings.Contains(err.Error(), "mixed ClusterQueue") {
			t.Fatalf("expected unannotated head pinned to TAS flavor on mixed queue to be rejected, got %v", err)
		}
	})

	t.Run("memory-only queue rejects 2Gi head plus 2Gi worker on 3Gi TAS flavor", func(t *testing.T) {
		runner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "cpu-queue", "-o", "json"): `{"metadata":{"name":"cpu-queue"},"spec":{"clusterQueue":"cpu-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "cpu-cq", "-o", "json"):                     `{"metadata":{"name":"cpu-cq"},"spec":{"resourceGroups":[{"flavors":[{"name":"mem-tas","resources":[{"name":"memory","nominalQuota":"3Gi"}]}]}]}}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "mem-tas", "-o", "json"):                  `{"metadata":{"name":"mem-tas"},"spec":{"topologyName":"default-node-topology"}}`,
			},
			errors: map[string]error{},
		}
		err := validateRenderedQueue(context.Background(), runner, "workspace", makeRayJob("", "", `memory: "2Gi"`, `memory: "2Gi"`), jobrender.Options{}, queueValidationPolicy{})
		if err == nil || !strings.Contains(err.Error(), "enough capacity") {
			t.Fatalf("expected 2Gi+2Gi RayJob to be rejected by 3Gi memory TAS flavor, got %v", err)
		}
	})
}

func TestValidateRenderedQueuePodsQuotaAndFlavorConsistency(t *testing.T) {
	makeRayJob := func(replicas int) []byte {
		return []byte(fmt.Sprintf(`apiVersion: ray.io/v1
kind: RayJob
metadata:
  labels:
    kueue.x-k8s.io/queue-name: cpu-queue
spec:
  rayClusterSpec:
    headGroupSpec:
      template:
        spec:
          containers:
          - name: ray-head
            resources:
              requests:
                cpu: "2"
                memory: "1Gi"
    workerGroupSpecs:
    - replicas: %d
      template:
        metadata:
          annotations:
            kueue.x-k8s.io/podset-unconstrained-topology: "true"
        spec:
          containers:
          - name: ray-worker
            resources:
              requests:
                cpu: "2"
                memory: "1Gi"
`, replicas))
	}
	makeParallelJob := func(parallelism int) []byte {
		return []byte(fmt.Sprintf(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: cpu-queue
spec:
  parallelism: %d
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      containers:
      - name: worker
        resources:
          requests:
            cpu: "1"
            memory: "1Gi"
`, parallelism))
	}

	tasRF := func(name string) string {
		return fmt.Sprintf(`{"metadata":{"name":%q},"spec":{"topologyName":"default-node-topology"}}`, name)
	}
	plainRF := func(name string) string {
		return fmt.Sprintf(`{"metadata":{"name":%q},"spec":{}}`, name)
	}

	for _, tc := range []struct {
		name         string
		manifest     []byte
		clusterQueue string
		flavors      map[string]string
		wantContains string
	}{
		{
			name:     "RayJob head plus worker rejected when single TAS flavor caps pods at 1",
			manifest: makeRayJob(1),
			clusterQueue: `{"metadata":{"name":"cpu-cq"},"spec":{"resourceGroups":[{"flavors":[
				{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"16"},{"name":"memory","nominalQuota":"32Gi"},{"name":"pods","nominalQuota":"1"}]}
			]}]}}`,
			flavors:      map[string]string{"cpu-tas": tasRF("cpu-tas")},
			wantContains: "enough capacity",
		},
		{
			name:     "RayJob head plus 2 worker replicas rejected at pods 2 and accepted at pods 3",
			manifest: makeRayJob(2),
			clusterQueue: `{"metadata":{"name":"cpu-cq"},"spec":{"resourceGroups":[{"flavors":[
				{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"16"},{"name":"memory","nominalQuota":"32Gi"},{"name":"pods","nominalQuota":"2"}]}
			]}]}}`,
			flavors:      map[string]string{"cpu-tas": tasRF("cpu-tas")},
			wantContains: "enough capacity",
		},
		{
			name:     "RayJob head plus 2 worker replicas accepted when single TAS flavor allows 3 pods",
			manifest: makeRayJob(2),
			clusterQueue: `{"metadata":{"name":"cpu-cq"},"spec":{"resourceGroups":[{"flavors":[
				{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"16"},{"name":"memory","nominalQuota":"32Gi"},{"name":"pods","nominalQuota":"3"}]}
			]}]}}`,
			flavors: map[string]string{"cpu-tas": tasRF("cpu-tas")},
		},
		{
			name:     "Job parallelism counts against separate plain pods-only resource group",
			manifest: makeParallelJob(2),
			clusterQueue: `{"metadata":{"name":"cpu-cq"},"spec":{"resourceGroups":[
				{"flavors":[{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"16"},{"name":"memory","nominalQuota":"32Gi"}]}]},
				{"flavors":[{"name":"pods-plain","resources":[{"name":"pods","nominalQuota":"2"}]}]}
			]}}`,
			flavors: map[string]string{"cpu-tas": tasRF("cpu-tas"), "pods-plain": plainRF("pods-plain")},
		},
		{
			name:     "Job parallelism exceeding separate plain pods-only group is rejected",
			manifest: makeParallelJob(2),
			clusterQueue: `{"metadata":{"name":"cpu-cq"},"spec":{"resourceGroups":[
				{"flavors":[{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"16"},{"name":"memory","nominalQuota":"32Gi"}]}]},
				{"flavors":[{"name":"pods-plain","resources":[{"name":"pods","nominalQuota":"1"}]}]}
			]}}`,
			flavors:      map[string]string{"cpu-tas": tasRF("cpu-tas"), "pods-plain": plainRF("pods-plain")},
			wantContains: "enough capacity",
		},
		{
			name:     "mixed queue rejects unannotated 2-CPU head when only plain flavor caps CPU at 1",
			manifest: makeRayJob(1),
			clusterQueue: `{"metadata":{"name":"cpu-cq"},"spec":{"resourceGroups":[{"flavors":[
				{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"16"},{"name":"memory","nominalQuota":"32Gi"}]},
				{"name":"cpu-plain","resources":[{"name":"cpu","nominalQuota":"1"},{"name":"memory","nominalQuota":"32Gi"}]}
			]}]}}`,
			flavors:      map[string]string{"cpu-tas": tasRF("cpu-tas"), "cpu-plain": plainRF("cpu-plain")},
			wantContains: "enough capacity",
		},
		{
			name:     "Job rejects separate CPU and memory resource groups with different TAS flavors",
			manifest: makeParallelJob(1),
			clusterQueue: `{"metadata":{"name":"cpu-cq"},"spec":{"resourceGroups":[
				{"flavors":[{"name":"cpu-tas","resources":[{"name":"cpu","nominalQuota":"16"}]}]},
				{"flavors":[{"name":"mem-tas","resources":[{"name":"memory","nominalQuota":"32Gi"}]}]}
			]}}`,
			flavors:      map[string]string{"cpu-tas": tasRF("cpu-tas"), "mem-tas": tasRF("mem-tas")},
			wantContains: "single TopologyAwareScheduling ResourceFlavor",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outputs := map[string]string{
				fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "cpu-queue", "-o", "json"): `{"metadata":{"name":"cpu-queue"},"spec":{"clusterQueue":"cpu-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "cpu-cq", "-o", "json"):                     tc.clusterQueue,
			}
			for name, obj := range tc.flavors {
				outputs[fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", name, "-o", "json")] = obj
			}
			runner := &fakeRawRunner{outputs: outputs, errors: map[string]error{}}
			err := validateRenderedQueue(context.Background(), runner, "workspace", tc.manifest, jobrender.Options{}, queueValidationPolicy{})
			if tc.wantContains != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantContains) {
					t.Fatalf("expected error containing %q, got %v", tc.wantContains, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected validation to pass, got %v", err)
			}
		})
	}
}

func TestRenderedQueueContractIgnoresTopologyOutsideGPUPodTemplate(t *testing.T) {
	manifest := []byte(`apiVersion: ray.io/v1
kind: RayJob
metadata:
  annotations:
    kueue.x-k8s.io/podset-unconstrained-topology: "true"
spec:
  rayClusterSpec:
    headGroupSpec:
      template:
        metadata:
          annotations:
            kueue.x-k8s.io/podset-unconstrained-topology: "true"
        spec:
          containers:
          - name: head
    workerGroupSpecs:
    - replicas: 1
      template:
        spec:
          containers:
          - name: worker
            resources:
              limits:
                nvidia.com/gpu: 1
`)
	contract, err := renderedQueueContractFromManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if contract.TopologyRequest {
		t.Fatal("workload-level or CPU-only pod annotations satisfied GPU topology intent")
	}
}

func TestRenderedQueueContractCollectsGPUTolerations(t *testing.T) {
	manifest := []byte(`apiVersion: batch/v1
kind: Job
spec:
  template:
    spec:
      tolerations:
      - key: sku
        operator: Equal
        value: gpu
        effect: NoSchedule
      containers:
      - resources:
          limits:
            nvidia.com/gpu: 1
`)
	contract, err := renderedQueueContractFromManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if len(contract.PodTolerations) != 1 || len(contract.PodTolerations[0]) != 1 {
		t.Fatalf("GPU pod tolerations = %#v", contract.PodTolerations)
	}
	got := contract.PodTolerations[0][0]
	if got.Key != "sku" || got.Operator != "Equal" || got.Value != "gpu" || got.Effect != "NoSchedule" {
		t.Fatalf("GPU pod toleration = %#v", got)
	}
}

func TestValidateRenderedWorkspaceQueueChecksTASForJobAndRay(t *testing.T) {
	manifests := map[string]struct {
		resourceName string
		manifest     []byte
	}{
		"managed-job": {
			resourceName: "nvidia.com/gpu",
			manifest: []byte(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: workspace-jobqueue
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      containers:
      - resources:
          limits:
            nvidia.com/gpu: 1
`),
		},
		"managed-ray": {
			resourceName: "nvidia.com/gpu",
			manifest: []byte(`apiVersion: ray.io/v1
kind: RayJob
metadata:
  labels:
    kueue.x-k8s.io/queue-name: workspace-jobqueue
spec:
  rayClusterSpec:
    workerGroupSpecs:
    - replicas: 2
      template:
        metadata:
          annotations:
            kueue.x-k8s.io/podset-unconstrained-topology: "true"
        spec:
          containers:
          - resources:
              limits:
                nvidia.com/gpu: 1
`),
		},
		"managed-job-mig": {
			resourceName: "nvidia.com/mig-1g.10gb",
			manifest: []byte(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: workspace-jobqueue
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      containers:
      - resources:
          limits:
            nvidia.com/mig-1g.10gb: 1
`),
		},
		"managed-ray-mig": {
			resourceName: "nvidia.com/mig-1g.10gb",
			manifest: []byte(`apiVersion: ray.io/v1
kind: RayJob
metadata:
  labels:
    kueue.x-k8s.io/queue-name: workspace-jobqueue
spec:
  rayClusterSpec:
    workerGroupSpecs:
    - replicas: 2
      template:
        metadata:
          annotations:
            kueue.x-k8s.io/podset-unconstrained-topology: "true"
        spec:
          containers:
          - resources:
              limits:
                nvidia.com/mig-1g.10gb: 1
`),
		},
	}
	for workload, workloadCase := range manifests {
		for _, tc := range []struct {
			name         string
			topologyName string
			wantErr      bool
		}{
			{name: "tas-capable", topologyName: "default-node-topology"},
			{name: "topology-free", wantErr: true},
		} {
			t.Run(workload+"/"+tc.name, func(t *testing.T) {
				queueFlavor := "nd-h200-v5"
				if tc.wantErr {
					queueFlavor = "topology-free"
				}
				runner := &fakeRawRunner{
					outputs: map[string]string{
						fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "workspace-jobqueue", "-o", "json"): `{"metadata":{"name":"workspace-jobqueue"},"spec":{"clusterQueue":"workspace-cq"}}`,
						fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "workspace-cq", "-o", "json"):                        `{"metadata":{"name":"workspace-cq"},"spec":{"resourceGroups":[{"flavors":[{"name":"` + queueFlavor + `","resources":[{"name":"` + workloadCase.resourceName + `","nominalQuota":"8"}]}]}]}}`,
						fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", queueFlavor, "-o", "json"):                         `{"metadata":{"name":"` + queueFlavor + `"},"spec":{"topologyName":"` + tc.topologyName + `"}}`,
					},
					errors: map[string]error{},
				}
				opts := jobrender.Options{
					QueueName:       "workspace-jobqueue",
					GPUResourceName: "nvidia.com/gpu",
				}
				err := validateRenderedQueue(
					context.Background(),
					runner,
					"workspace",
					workloadCase.manifest,
					opts,
					queueValidationPolicy{TopologyName: "default-node-topology", CatalogTopologyContract: true},
				)
				if tc.wantErr {
					if err == nil || !strings.Contains(err.Error(), `does not provide topology "default-node-topology"`) {
						t.Fatalf("expected topology mismatch, got %v", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("validateRenderedQueue: %v", err)
				}
			})
		}
	}
}

func TestValidateRenderedWorkspaceQueueUsesEffectiveJobAndRayNodeSelectors(t *testing.T) {
	manifests := map[string][]byte{
		"managed-job": []byte(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: workspace-jobqueue
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      nodeSelector:
        kueue.azure.com/gpu-series: ndm-a100-v4
      containers:
      - resources:
          limits:
            nvidia.com/gpu: 1
`),
		"managed-ray": []byte(`apiVersion: ray.io/v1
kind: RayJob
metadata:
  labels:
    kueue.x-k8s.io/queue-name: workspace-jobqueue
spec:
  rayClusterSpec:
    workerGroupSpecs:
    - replicas: 2
      template:
        metadata:
          annotations:
            kueue.x-k8s.io/podset-unconstrained-topology: "true"
        spec:
          nodeSelector:
            kueue.azure.com/gpu-series: ndm-a100-v4
          containers:
          - resources:
              limits:
                nvidia.com/gpu: 1
`),
	}
	for workload, manifest := range manifests {
		t.Run(workload, func(t *testing.T) {
			runner := &fakeRawRunner{
				outputs: map[string]string{
					fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "workspace-jobqueue", "-o", "json"): `{"metadata":{"name":"workspace-jobqueue"},"spec":{"clusterQueue":"workspace-cq"}}`,
					fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "workspace-cq", "-o", "json"): `{"metadata":{"name":"workspace-cq"},"spec":{"resourceGroups":[{"flavors":[
						{"name":"a100-plain","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8"}]},
						{"name":"nd-h200-v5","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8"}]}
					]}]}}`,
					fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "a100-plain", "-o", "json"): `{"metadata":{"name":"a100-plain"},"spec":{"nodeLabels":{"kueue.azure.com/gpu-series":"ndm-a100-v4"}}}`,
					fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "nd-h200-v5", "-o", "json"): `{"metadata":{"name":"nd-h200-v5"},"spec":{"nodeLabels":{"kueue.azure.com/gpu-series":"nd-h200-v5"},"topologyName":"default-node-topology"}}`,
				},
				errors: map[string]error{},
			}
			opts := jobrender.Options{
				QueueName:       "workspace-jobqueue",
				GPUResourceName: "nvidia.com/gpu",
			}
			err := validateRenderedQueue(
				context.Background(),
				runner,
				"workspace",
				manifest,
				opts,
				queueValidationPolicy{TopologyName: "default-node-topology", CatalogTopologyContract: true},
			)
			if err == nil || !strings.Contains(err.Error(), "does not provide topology") {
				t.Fatalf("expected effective selector conflict, got %v", err)
			}
		})
	}
}

func TestValidateRenderedWorkspaceQueueCountsIndexedJobGPUDemand(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{
			fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "workspace-jobqueue", "-o", "json"): `{"metadata":{"name":"workspace-jobqueue"},"spec":{"clusterQueue":"workspace-cq"}}`,
			fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "workspace-cq", "-o", "json"):                        `{"metadata":{"name":"workspace-cq"},"spec":{"resourceGroups":[{"flavors":[{"name":"nd-h200-v5","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8"}]}]}]}}`,
			fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "nd-h200-v5", "-o", "json"):                        `{"metadata":{"name":"nd-h200-v5"},"spec":{"topologyName":"default-node-topology"}}`,
		},
		errors: map[string]error{},
	}
	manifest := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: workspace-jobqueue
spec:
  parallelism: 2
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      containers:
      - resources:
          limits:
            nvidia.com/gpu: 8
`)
	opts := jobrender.Options{
		QueueName:       "workspace-jobqueue",
		GPUResourceName: "nvidia.com/gpu",
	}
	err := validateRenderedQueue(
		context.Background(),
		runner,
		"workspace",
		manifest,
		opts,
		queueValidationPolicy{TopologyName: "default-node-topology", CatalogTopologyContract: true},
	)
	if err == nil || !strings.Contains(err.Error(), "workload requests 16") || !strings.Contains(err.Error(), "at most 8") {
		t.Fatalf("expected indexed Job capacity failure, got %v", err)
	}
}

func TestTopologyFlagsPreservesGPUClass(t *testing.T) {
	flags := topologyFlags{gpuClass: "a100-80gb"}
	var opts jobrender.Options

	warnings, err := flags.applyWithChanged(&opts, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if opts.GPUClass != runtopology.GPUClassA10080GB {
		t.Fatalf("GPUClass=%q want %q", opts.GPUClass, runtopology.GPUClassA10080GB)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings=%#v", warnings)
	}
}

func TestTopologyFlagsWarnsAboutSameNetworkDomainLimits(t *testing.T) {
	flags := topologyFlags{topology: "same-network-domain"}
	var opts jobrender.Options

	warnings, err := flags.applyWithChanged(&opts, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 ||
		!strings.Contains(warnings[0], "does not by itself require InfiniBand or distinct hosts") ||
		!strings.Contains(warnings[0], "singleton domains") ||
		!strings.Contains(warnings[0], "may remain pending") {
		t.Fatalf("warnings=%#v", warnings)
	}
}

func TestTopologyFlagsWarnsAboutSameAcceleratorDomainLimits(t *testing.T) {
	flags := topologyFlags{topology: "same-accelerator-domain"}
	var opts jobrender.Options

	warnings, err := flags.applyWithChanged(&opts, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 ||
		!strings.Contains(warnings[0], "provider-declared accelerator island") ||
		!strings.Contains(warnings[0], "does not guarantee distinct hosts") ||
		!strings.Contains(warnings[0], "singleton domains") ||
		!strings.Contains(warnings[0], "remains pending") {
		t.Fatalf("warnings=%#v", warnings)
	}
}

func TestResolveAutoQueueRequiresLiveDiscoveryForExplicitAuto(t *testing.T) {
	opts := jobrender.Options{QueueName: "auto"}
	_, err := (topologyFlags{}).resolveAutoQueueFromManifest(context.Background(), nil, "ray", &opts, nil, "client", true, false)
	if err == nil || !strings.Contains(err.Error(), "requires live Kueue queue discovery") {
		t.Fatalf("expected explicit auto queue to reject client dry-run, got %v", err)
	}

	opts = jobrender.Options{}
	if warnings, err := (topologyFlags{}).resolveAutoQueueFromManifest(context.Background(), nil, "ray", &opts, nil, "client", false, true); err != nil || len(warnings) != 0 {
		t.Fatalf("implicit auto should not block client dry-run, warnings=%v err=%v", warnings, err)
	}
}

func TestResolveAccessibleQueueNamespacePreservesAutoSentinel(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{
			fakeRawKey("get", "namespaces", "-l", "kueue.x-k8s.io/default-local-queue", "-o", "json"): `{"items":[{
				"metadata":{"name":"workspace","labels":{"kueue.x-k8s.io/default-local-queue":"jobqueue"}}
			}]}`,
			fakeRawKey("auth", "can-i", "create", "jobs.batch", "-n", "workspace"):                      "yes",
			fakeRawKey("auth", "can-i", "get", "localqueues.kueue.x-k8s.io", "-n", "workspace"):         "yes",
			fakeRawKey("-n", "workspace", "get", "localqueue.kueue.x-k8s.io", "jobqueue", "-o", "json"): `{"metadata":{"name":"jobqueue"},"spec":{"clusterQueue":"jobqueue"}}`,
		},
		errors: map[string]error{},
	}
	namespace := ""
	opts := jobrender.Options{QueueName: "auto"}
	if _, err := resolveAccessibleQueueNamespace(context.Background(), runner, false, &namespace, &opts, "", "jobs.batch", false); err != nil {
		t.Fatal(err)
	}
	if namespace != "workspace" {
		t.Fatalf("namespace = %q, want workspace", namespace)
	}
	if opts.QueueName != "auto" {
		t.Fatalf("queue = %q, want auto sentinel preserved for capacity discovery", opts.QueueName)
	}

	namespace = ""
	opts = jobrender.Options{}
	if _, err := resolveAccessibleQueueNamespace(context.Background(), runner, false, &namespace, &opts, "", "jobs.batch", true); err != nil {
		t.Fatal(err)
	}
	if opts.QueueName != "" {
		t.Fatalf("implicit auto queue = %q, want empty sentinel preserved for capacity discovery", opts.QueueName)
	}
}

func TestResolveAutoQueueUsesRenderedSchedulingContract(t *testing.T) {
	const migResource = "nvidia.com/mig-1g.10gb"
	runner := &fakeRawRunner{
		outputs: map[string]string{
			fakeRawKey("-n", "workspace", "get", "localqueues.kueue.x-k8s.io", "-o", "json"): `{"items":[{
				"metadata":{"name":"jobqueue"},"spec":{"clusterQueue":"jobqueue"}
			}]}`,
			fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "jobqueue", "-o", "json"): fmt.Sprintf(`{
				"metadata":{"name":"jobqueue"},
				"spec":{"resourceGroups":[{"coveredResources":["%s"],"flavors":[{"name":"opaque-a100","resources":[{"name":"%s","nominalQuota":"1"}]}]}]}
			}`, migResource, migResource),
			fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "opaque-a100", "-o", "json"): fmt.Sprintf(`{
				"metadata":{"name":"opaque-a100"},
				"spec":{
					"nodeLabels":{"%s":"a100-80gb","nvidia.com/mig.config":"all-1g.10gb"},
					"nodeTaints":[{"key":"sku","value":"gpu","effect":"NoSchedule"}],
					"topologyName":"default-node-topology"
				}
			}`, workloadmeta.LabelGPUClass),
		},
		errors: map[string]error{},
	}
	opts := jobrender.Options{QueueName: "auto"}
	rendered := []byte(fmt.Sprintf(`
apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: auto
    %s: a100-80gb
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-unconstrained-topology: "true"
    spec:
      nodeSelector:
        nvidia.com/mig.config: all-1g.10gb
      tolerations:
        - key: sku
          value: gpu
          effect: NoSchedule
      containers:
        - name: worker
          resources:
            limits:
              %s: 1
`, workloadmeta.LabelGPUClass, migResource))
	warnings, err := (topologyFlags{}).resolveAutoQueueFromManifest(
		context.Background(), runner, "workspace", &opts, rendered, "", true, false)
	if err != nil {
		t.Fatal(err)
	}
	if opts.QueueName != "jobqueue" {
		t.Fatalf("queue = %q, want jobqueue", opts.QueueName)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "opaque-a100") {
		t.Fatalf("warnings = %v, want selected flavor", warnings)
	}
}

func TestRenderedQueueContractReadsCanonicalGPUClassMetadata(t *testing.T) {
	contract, err := renderedQueueContractFromManifest([]byte(fmt.Sprintf(`
apiVersion: batch/v1
kind: Job
metadata:
  labels:
    kueue.x-k8s.io/queue-name: jobqueue
    %s: a100-80gb
spec:
  template:
    spec:
      containers:
        - resources:
            limits:
              nvidia.com/gpu: 1
`, workloadmeta.LabelGPUClass)))
	if err != nil {
		t.Fatal(err)
	}
	if contract.GPUClass != runtopology.GPUClassA10080GB {
		t.Fatalf("GPUClass=%q, want %q", contract.GPUClass, runtopology.GPUClassA10080GB)
	}
}

func TestDRAQueueModeUsesParallelQueueUnlessExplicitlyOverridden(t *testing.T) {
	noQueue := runDispatchOptions{}
	unchanged := func(flag string) bool { return runJobTopologyFieldSet(noQueue, flag) }

	opts := jobrender.Options{QueueName: runtopology.SharedGPUQueueName}
	configureGPUQueueModeWithChanged("dra", &opts, unchanged)
	if opts.QueueName != runtopology.SharedDRAQueueName || opts.GPUResourceName != "gpu.nvidia.com" {
		t.Fatalf("DRA options = %+v", opts)
	}
	if !opts.DisableKueueTopologyAnnotations {
		t.Fatal("DRA mode must disable TAS annotations")
	}

	explicitQueue := runDispatchOptions{runPlacement: runPlacement{queue: "custom-dra"}}
	changed := func(flag string) bool { return runJobTopologyFieldSet(explicitQueue, flag) }
	opts = jobrender.Options{QueueName: "custom-dra"}
	configureGPUQueueModeWithChanged("dra", &opts, changed)
	if opts.QueueName != "custom-dra" {
		t.Fatalf("explicit queue was overwritten: %+v", opts)
	}
}

func TestRenderedQueueContractCountsRayWorkerReplicas(t *testing.T) {
	manifest := []byte(`apiVersion: ray.io/v1
kind: RayJob
metadata:
  labels:
    kueue.x-k8s.io/queue-name: research-training
spec:
  rayClusterSpec:
    headGroupSpec:
      template:
        spec:
          containers:
            - name: ray-head
              resources:
                requests:
                  nvidia.com/gpu: 4
    workerGroupSpecs:
      - replicas: 9
        template:
          spec:
            containers:
              - name: ray-worker
                resources:
                  requests:
                    nvidia.com/gpu: 4
`)
	contract, err := renderedQueueContractFromManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if contract.QueueName != "research-training" {
		t.Fatalf("queue=%q", contract.QueueName)
	}
	if contract.GPUCount != 40 {
		t.Fatalf("gpu count=%d, want 40", contract.GPUCount)
	}
	if contract.TopologyRequest {
		t.Fatal("manifest without policy.topology reported a TAS request")
	}
}

func TestRenderedQueueContractCountsDRAClaims(t *testing.T) {
	manifest := []byte(`apiVersion: ray.io/v1
kind: RayJob
metadata:
  labels:
    kueue.x-k8s.io/queue-name: jobqueue-dra
spec:
  rayClusterSpec:
    headGroupSpec:
      template:
        spec:
          resourceClaims:
            - name: gpu
              resourceClaimTemplateName: full-gpu
    workerGroupSpecs:
      - replicas: 2
        template:
          spec:
            resourceClaims:
              - name: gpu
                resourceClaimTemplateName: ds-8gpus
`)
	contract, err := renderedQueueContractFromManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if contract.GPUCount != 17 {
		t.Fatalf("DRA GPU count = %d, want 17", contract.GPUCount)
	}
	if contract.GPUResourceName != "gpu.nvidia.com" {
		t.Fatalf("DRA GPU resource = %q, want gpu.nvidia.com", contract.GPUResourceName)
	}
	if contract.TopologyRequest {
		t.Fatal("DRA manifest without TAS annotations reported a topology request")
	}
}
