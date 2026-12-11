// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Azure/taugrid/core/runconfig"
	"github.com/Azure/taugrid/core/workloadmeta"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func runRayJobDryRun(t *testing.T, name string, mutate func(*runDispatchOptions)) string {
	return runRayJobDryRunWithCapture(t, name, "tau run --config tau.yaml", mutate)
}

func runRayJobDryRunWithCapture(t *testing.T, name, captureCommand string, mutate func(*runDispatchOptions)) string {
	t.Helper()
	options := defaultRunDispatchOptions()
	options.engine = "rayjob"
	options.dryRun = "client"
	mutate(&options)
	attachAuthoritativeProfileForTest(&options)

	request, err := newRunRayJobRequest(options, name)
	if err != nil {
		t.Fatalf("newRunRayJobRequest: %v", err)
	}
	var out, stderr bytes.Buffer
	if err := executeRunRayJob(context.Background(), &out, &stderr, &request, captureCommand); err != nil {
		t.Fatalf("ray dry-run failed: %v\nstderr:\n%s", err, stderr.String())
	}
	return out.String()
}

func writeRayScript(t *testing.T, dir string) string {
	t.Helper()
	script := filepath.Join(dir, "train.py")
	if err := os.WriteFile(script, []byte("from ray.train.torch import TorchTrainer\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return script
}

func TestRayJobDispatchDryRunUsesPresetKueueLane(t *testing.T) {
	script := writeRayScript(t, t.TempDir())
	rendered := runRayJobDryRun(t, "ray-smoke", func(o *runDispatchOptions) {
		o.script = script
		o.profileName = "azure.research.training.l"
		o.runtimePip = []string{"torch==2.4.0"}
		o.workspace = "sample"
		o.workspaceResultScope = "/data/projects/sample/runs"
	})
	for _, want := range []string{
		"kind: RayJob",
		"kueue.x-k8s.io/queue-name: jobqueue",
		workloadmeta.LabelManagedBy + ": tau",
		workloadmeta.LabelRunID + ": ray-smoke",
		workloadmeta.LabelWorkloadKind + ": rayjob",
		"suspend: true",
		"python3 /script/train.py",
		"torch==2.4.0",
		workloadmeta.LabelWorkspace + `: sample`,
		workloadmeta.AnnotationWorkspaceID + `: sample`,
		workloadmeta.AnnotationResultScope + `: /data/projects/sample/runs`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("dry-run missing %q:\n%s", want, rendered)
		}
	}
}

func TestRayJobDispatchRendersRDMA(t *testing.T) {
	script := writeRayScript(t, t.TempDir())
	rendered := runRayJobDryRun(t, "ray-rdma", func(o *runDispatchOptions) {
		o.script = script
		o.profileName = "azure.research.training.l"
		o.gpusPerWorker = 8
		o.rdma = runconfig.RDMA{Enabled: true}
	})
	for _, want := range []string{
		"kueue.x-k8s.io/podset-required-topology: tau.azure.com/network-domain",
		"IPC_LOCK",
		"SYS_RESOURCE",
		"DAC_OVERRIDE",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("RDMA RayJob dry-run missing %q:\n%s", want, rendered)
		}
	}
}

func TestRayJobMetricsCollectorArgsStableAcrossRetryResume(t *testing.T) {
	t.Setenv("TAU_METRICS_OFFLOAD_IMAGE", "registry.example.com/taugrid/collector:v0.6.0")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLUSTER_URI", "https://example.kusto.windows.net")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_DATABASE", "TauGrid")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLIENT_ID", "00000000-0000-0000-0000-000000000001")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_MAX_ATTEMPTS", "2")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_RETRY_BACKOFF", "1s")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_FINAL_STATUS_TIMEOUT", "1m")
	script := writeRayScript(t, t.TempDir())
	base := func(o *runDispatchOptions) {
		o.script = script
		o.profileName = "azure.research.training.l"
		o.workspace = "research-workspace"
		o.namespace = "research-workspace"
		o.dataPVC = "research-workspace"
		o.output = "/data/research-workspace/ray-stable"
		o.metricsSessionID = "session-stable"
		o.metricsOffloadEnabled = true
		o.metricsHistory = []string{"metrics-history-attempt-*/*.jsonl"}
		o.checkpointPath = "/data/research-workspace/ray-stable/checkpoints"
		o.experiment = runExperimentMetadata{
			Project:      "pretraining",
			ExperimentID: "ray-stable",
			RunGroupID:   "default",
		}
	}
	initial := runRayJobDryRunWithCapture(t, "ray-stable", "tau run --config tau.yaml", base)
	retry := runRayJobDryRunWithCapture(t, "ray-stable", "tau run --config tau.yaml (retry 2/3)", func(o *runDispatchOptions) {
		base(o)
		o.env = appendRetryEnv(o.env, "/data/research-workspace/ray-stable/checkpoints/attempt-1", 2, 3, "Evicted")
	})
	resume := runRayJobDryRunWithCapture(t, "ray-stable", "tau run resume ray-stable --config tau.yaml", func(o *runDispatchOptions) {
		base(o)
		o.env = append(o.env, "TAU_RESUME_FROM=/data/research-workspace/ray-stable/checkpoints/manual")
	})
	want := renderedMetricsOffloadArgs(t, initial)
	for name, rendered := range map[string]string{"retry": retry, "resume": resume} {
		if got := renderedMetricsOffloadArgs(t, rendered); !slices.Equal(got, want) {
			t.Fatalf("final Ray collector args changed on %s:\ninitial: %v\n%s: %v", name, want, name, got)
		}
		if !strings.Contains(rendered, "tau_metrics_ready_timeout=151") {
			t.Fatalf("final Ray %s startup deadline does not cover pending ADX replay:\n%s", name, rendered)
		}
	}
}

func TestRayJobDispatchMIGProfileForcesMIGResourceEvenWithConflictingMode(t *testing.T) {
	script := writeRayScript(t, t.TempDir())
	rendered := runRayJobDryRun(t, "ray-mig", func(o *runDispatchOptions) {
		o.script = script
		o.profileName = "azure.research.training.l"
		o.gpusPerWorker = 1
		o.migProfile = "1g.18gb"
		o.gpuResourceMode = "device-plugin"
	})
	if !strings.Contains(rendered, "nvidia.com/mig-1g.18gb") {
		t.Fatalf("mig_profile must render the MIG resource even with a conflicting gpu_resource_mode:\n%s", rendered)
	}
	if strings.Contains(rendered, "nvidia.com/gpu:") {
		t.Fatalf("MIG request must not fall back to nvidia.com/gpu:\n%s", rendered)
	}
}

func TestRayJobDispatchUsesProfileNamespace(t *testing.T) {
	dir := t.TempDir()
	script := writeRayScript(t, dir)
	rendered := runRayJobDryRun(t, "ray-ns", func(o *runDispatchOptions) {
		o.script = script
		o.profileName = "test.training"
		o.namespace = "profile-ns"
	})
	if !strings.Contains(rendered, "namespace: profile-ns") {
		t.Fatalf("dry-run should render the authorized profile namespace:\n%s", rendered)
	}
}

func TestExecuteRunTargetWritesBackResolvedRayJobNamespace(t *testing.T) {
	dir := t.TempDir()
	options := defaultRunDispatchOptions()
	options.engine = "rayjob"
	options.script = writeRayScript(t, dir)
	options.profileName = "test.training"
	options.namespace = "ray-retry-ns"
	options.dryRun = "client"
	attachAuthoritativeProfileForTest(&options)

	target, err := resolveRunTarget(options, "ray-retry")
	if err != nil {
		t.Fatal(err)
	}
	parent := &cobra.Command{Use: "run"}
	parent.SetContext(context.Background())
	parent.SetOut(&bytes.Buffer{})
	parent.SetErr(&bytes.Buffer{})
	if err := executeRunTarget(parent, target, "tau run", runExperimentMetadata{}); err != nil {
		t.Fatalf("executeRunTarget: %v", err)
	}
	if got := resolvedRayJobRequestForTest(target).Options.namespace; got != "ray-retry-ns" {
		t.Fatalf("resolved ray namespace = %q, want %q", got, "ray-retry-ns")
	}
}

func TestRayJobDispatchRejectsUnsupportedStorageAndMissingEntrypoint(t *testing.T) {
	base := func() runDispatchOptions {
		o := defaultRunDispatchOptions()
		o.engine = "rayjob"
		o.script = "train.py"
		return o
	}
	if _, err := newRunRayJobRequest(base(), ""); err == nil {
		t.Fatal("RayJob dispatch without NAME should fail")
	}
	missingScript := base()
	missingScript.script = ""
	if _, err := newRunRayJobRequest(missingScript, "ray-run"); err == nil {
		t.Fatal("RayJob dispatch without run.entrypoint should fail")
	}
	conflictingPVC := base()
	conflictingPVC.dataPVC = "a"
	conflictingPVC.resultPVC = "b"
	if _, err := newRunRayJobRequest(conflictingPVC, "ray-run"); err == nil {
		t.Fatal("RayJob dispatch with diverging data/result PVCs should fail")
	}
	withMounts := base()
	withMounts.mountSpecs = []string{"extra=pvc:other:/mnt/extra"}
	if _, err := newRunRayJobRequest(withMounts, "ray-run"); err == nil {
		t.Fatal("RayJob dispatch with storage.mounts should fail")
	}
}

func TestRayJobRequestedGPUCountIncludesWorkerReplicas(t *testing.T) {
	if got := rayJobRequestedGPUCount(10, 4); got != 40 {
		t.Fatalf("gpu demand = %d, want 40", got)
	}
	if got := rayJobRequestedGPUCount(10, 0); got != 0 {
		t.Fatalf("cpu-only demand = %d, want 0", got)
	}
}

func TestExecuteRunRayJobClientDryRunUsesAuthoritativeProfileRouting(t *testing.T) {
	dir := t.TempDir()
	script := writeRayScript(t, dir)
	options := defaultRunDispatchOptions()
	options.engine = "rayjob"
	options.dryRun = "client"
	options.script = script
	options.workers = 2
	attachAuthoritativeProfileForTest(&options)
	setAuthoritativeProfileCardinalityForTest(&options, 1, 2)

	request, err := newRunRayJobRequest(options, "offline-ray")
	if err != nil {
		t.Fatalf("newRunRayJobRequest: %v", err)
	}
	var out, stderr bytes.Buffer
	if err := executeRunRayJob(context.Background(), &out, &stderr, &request, "tau run --config tau.yaml"); err != nil {
		t.Fatalf("client dry-run with an authoritative profile: %v\nstderr:\n%s", err, stderr.String())
	}
	rendered := out.String()
	if !strings.Contains(rendered, "kind: RayJob") {
		t.Fatalf("client dry-run did not render a RayJob:\n%s", rendered)
	}
	if !strings.Contains(rendered, "namespace: test-workspace") ||
		!strings.Contains(rendered, "kueue.x-k8s.io/queue-name: jobqueue") {
		t.Fatalf("client dry-run did not use authoritative profile routing:\n%s", rendered)
	}
	if strings.Contains(rendered, "unresolved") {
		t.Fatalf("authoritative profile routing was replaced by a placeholder:\n%s", rendered)
	}
	if strings.Contains(stderr.String(), "resolved at submit") {
		t.Fatalf("authoritative profile routing was reported as unresolved:\n%s", stderr.String())
	}
}

func renderedRayJobContainerResources(t *testing.T, rendered string) (map[string]any, map[string]any) {
	t.Helper()
	var manifest map[string]any
	if err := yaml.Unmarshal([]byte(rendered), &manifest); err != nil {
		t.Fatalf("parse rendered RayJob: %v\n%s", err, rendered)
	}
	spec := manifest["spec"].(map[string]any)
	cluster := spec["rayClusterSpec"].(map[string]any)
	headPod := cluster["headGroupSpec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	headContainer := headPod["containers"].([]any)[0].(map[string]any)
	headResources := headContainer["resources"].(map[string]any)

	workerGroup := cluster["workerGroupSpecs"].([]any)[0].(map[string]any)
	workerPod := workerGroup["template"].(map[string]any)["spec"].(map[string]any)
	workerContainer := workerPod["containers"].([]any)[0].(map[string]any)
	workerResources := workerContainer["resources"].(map[string]any)
	return headResources, workerResources
}

func TestExecuteRunRayJobScalesWorkerPerGPUResources(t *testing.T) {
	script := writeRayScript(t, t.TempDir())
	tests := []struct {
		name           string
		profileName    string
		cpuPerGPU      string
		memoryPerGPU   string
		headCPURequest string
		headMemRequest string
		wantGPU        string
		wantWorkerCPU  string
		wantWorkerMem  string
		wantHeadCPU    string
		wantHeadMem    string
	}{
		{
			name:          "1 GPU per worker",
			profileName:   "azure.research.training.l",
			cpuPerGPU:     "8",
			memoryPerGPU:  "64Gi",
			wantGPU:       "1",
			wantWorkerCPU: "8",
			wantWorkerMem: "64Gi",
			wantHeadCPU:   "2",
			wantHeadMem:   "8Gi",
		},
		{
			name:          "2 GPUs per worker",
			profileName:   "azure.research.training.2x",
			cpuPerGPU:     "8",
			memoryPerGPU:  "64Gi",
			wantGPU:       "2",
			wantWorkerCPU: "16",
			wantWorkerMem: "128Gi",
			wantHeadCPU:   "2",
			wantHeadMem:   "8Gi",
		},
		{
			name:          "4 GPUs per worker with fractional cpu",
			profileName:   "azure.research.training.4x",
			cpuPerGPU:     "1500m",
			memoryPerGPU:  "64Gi",
			wantGPU:       "4",
			wantWorkerCPU: "6",
			wantWorkerMem: "256Gi",
			wantHeadCPU:   "2",
			wantHeadMem:   "8Gi",
		},
		{
			name:           "8 GPUs per worker preserves explicit head requests",
			profileName:    "azure.research.training.xl",
			cpuPerGPU:      "8",
			memoryPerGPU:   "64Gi",
			headCPURequest: "4",
			headMemRequest: "16Gi",
			wantGPU:        "8",
			wantWorkerCPU:  "64",
			wantWorkerMem:  "512Gi",
			wantHeadCPU:    "4",
			wantHeadMem:    "16Gi",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rendered := runRayJobDryRun(t, "ray-scaled", func(o *runDispatchOptions) {
				o.script = script
				o.profileName = tt.profileName
				o.cpuPerGPU = tt.cpuPerGPU
				o.memoryPerGPU = tt.memoryPerGPU
				o.headCPURequest = tt.headCPURequest
				o.headMemoryRequest = tt.headMemRequest
			})
			headResources, workerResources := renderedRayJobContainerResources(t, rendered)
			assertResourceQuantities(t, headResources, "requests", map[string]string{
				"cpu":    tt.wantHeadCPU,
				"memory": tt.wantHeadMem,
			})
			assertResourceQuantities(t, workerResources, "requests", map[string]string{
				"cpu":            tt.wantWorkerCPU,
				"memory":         tt.wantWorkerMem,
				"nvidia.com/gpu": tt.wantGPU,
			})
		})
	}
}

func TestExecuteRunRayJobRejectsPerGPUResourcesOnCPUOnlyWorker(t *testing.T) {
	script := writeRayScript(t, t.TempDir())
	tests := []struct {
		name         string
		cpuPerGPU    string
		memoryPerGPU string
		wantErr      string
	}{
		{
			name:      "cpu_per_gpu with zero worker gpus",
			cpuPerGPU: "8",
			wantErr:   "compute.cpu_per_gpu requires at least 1 GPU",
		},
		{
			name:         "memory_per_gpu with zero worker gpus",
			memoryPerGPU: "64Gi",
			wantErr:      "compute.memory_per_gpu requires at least 1 GPU",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := defaultRunDispatchOptions()
			o.engine = "rayjob"
			o.dryRun = "client"
			o.script = script
			o.cpuPerGPU = tt.cpuPerGPU
			o.memoryPerGPU = tt.memoryPerGPU
			attachAuthoritativeProfileForTest(&o)
			setAuthoritativeProfileCardinalityForTest(&o, 0, 1)

			if _, err := newRunRayJobRequest(o, "ray-cpu-only"); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("newRunRayJobRequest error = %v, want %q", err, tt.wantErr)
			}
			var out, stderr bytes.Buffer
			err := executeRunRayJob(context.Background(), &out, &stderr, &runRayJobRequest{
				Name:    "ray-cpu-only",
				Options: resolveRunRayJobOptions(o),
			}, "tau run --config tau.yaml")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("executeRunRayJob error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestExecuteRunRayJobRejectsPerGPUResourceConflicts(t *testing.T) {
	script := writeRayScript(t, t.TempDir())
	tests := []struct {
		name    string
		mutate  func(*runDispatchOptions)
		wantErr string
	}{
		{
			name: "cpu_per_gpu with worker_cpu_request",
			mutate: func(o *runDispatchOptions) {
				o.cpuPerGPU = "8"
				o.workerCPURequest = "16"
			},
			wantErr: "compute.cpu_per_gpu cannot be combined with compute.worker_cpu_request",
		},
		{
			name: "cpu_per_gpu with cpu_request",
			mutate: func(o *runDispatchOptions) {
				o.cpuPerGPU = "8"
				o.cpuRequest = "16"
			},
			wantErr: "compute.cpu_per_gpu cannot be combined with compute.cpu_request",
		},
		{
			name: "memory_per_gpu with worker_memory_request",
			mutate: func(o *runDispatchOptions) {
				o.memoryPerGPU = "64Gi"
				o.workerMemoryRequest = "128Gi"
			},
			wantErr: "compute.memory_per_gpu cannot be combined with compute.worker_memory_request",
		},
		{
			name: "memory_per_gpu with memory_request",
			mutate: func(o *runDispatchOptions) {
				o.memoryPerGPU = "64Gi"
				o.memoryRequest = "128Gi"
			},
			wantErr: "compute.memory_per_gpu cannot be combined with compute.memory_request",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := defaultRunDispatchOptions()
			o.engine = "rayjob"
			o.dryRun = "client"
			o.script = script
			tt.mutate(&o)
			attachAuthoritativeProfileForTest(&o)

			if _, err := newRunRayJobRequest(o, "ray-conflict"); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("newRunRayJobRequest error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}
