// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Azure/taugrid/cli/internal/jobrender"
	"github.com/Azure/taugrid/cli/internal/manifest"
	"github.com/Azure/taugrid/cli/internal/metricsoffload"
	"github.com/Azure/taugrid/cli/internal/storage"
	"github.com/Azure/taugrid/core/workloadmeta"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func runManagedWorkflowDispatch(t *testing.T, o runDispatchOptions) (string, string, error) {
	t.Helper()
	if strings.TrimSpace(o.namespace) == "" {
		o.namespace = "test-workspace"
	}
	explicitProfile := strings.TrimSpace(o.profileName) != ""
	raw, err := os.ReadFile(o.file)
	if err != nil {
		return "", "", err
	}
	m, err := manifest.Parse(raw)
	if err != nil {
		return "", "", err
	}
	if !explicitProfile && (o.workloadKind == "rayjob-eval" || o.cpuWorkers > 0 || m.Eval.CPUWorkers > 0) {
		o.profileName = "test.research.eval.single-gpu"
	}
	attachAuthoritativeProfileForTest(&o)
	if !explicitProfile {
		setAuthoritativeProfileCardinalityForTest(&o, m.Compute.GPUs, m.Compute.Workers)
	}
	request, err := newRunManagedWorkflowRequest(o)
	if err != nil {
		return "", "", err
	}
	var out, stderr bytes.Buffer
	err = executeRunManagedWorkflow(context.Background(), &out, &stderr, &request, "tau run --config "+o.file)
	return out.String(), stderr.String(), err
}

func TestLoadExtraScripts(t *testing.T) {
	dir := t.TempDir()
	lossPath := filepath.Join(dir, "my_loss.py")
	kernelPath := filepath.Join(dir, "storm_kernel.cu")
	if err := os.WriteFile(lossPath, []byte("def loss():\n    return 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(kernelPath, []byte("__global__ void k() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	extras, err := loadExtraScripts([]string{
		lossPath,
		kernelPath + ":kernel.cu",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(extras) != 2 {
		t.Fatalf("len(extras)=%d want 2", len(extras))
	}
	if extras[0].Name != "my_loss.py" || !strings.Contains(string(extras[0].Data), "def loss") {
		t.Fatalf("unexpected first extra: %+v", extras[0])
	}
	if extras[1].Name != "kernel.cu" || !strings.Contains(string(extras[1].Data), "__global__") {
		t.Fatalf("unexpected second extra: %+v", extras[1])
	}
}

func TestManagedWorkflowSubmitSecretPayloadDryRunRedactsValue(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: secret-job
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
  env:
    - name: HF_TOKEN
      valueFrom:
        secretKeyRef:
          name: tau-secret-job-secrets
          key: HF_TOKEN
`)
	mainScript := writeMainScript(t)
	payloadPath := filepath.Join(t.TempDir(), "secret.json")
	payload, err := json.Marshal(map[string]any{
		"name":       "tau-secret-job-secrets",
		"stringData": map[string]string{"HF_TOKEN": "fake-token-value"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.secretPayloadPath = payloadPath
	o.workspace = "sample"
	o.workspaceResultScope = "/data/projects/sample/runs"
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	for _, want := range []string{
		"kind: Secret",
		"name: tau-secret-job-secrets",
		`HF_TOKEN: "<redacted>"`,
		"secretKeyRef:",
		`key: "<redacted>"`,
		`kueue.x-k8s.io/queue-name: jobqueue`,
		workloadmeta.LabelManagedBy + `: "tau"`,
		workloadmeta.LabelRunID + `: "tau-secret-job"`,
		workloadmeta.LabelWorkloadKind + `: "job"`,
		workloadmeta.LabelWorkspace + `: "sample"`,
		workloadmeta.AnnotationWorkspaceID + `: "sample"`,
		workloadmeta.AnnotationResultScope + `: "/data/projects/sample/runs"`,
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("dry-run manifest missing %q:\n%s", want, rendered)
		}
	}
	for _, leaked := range []string{"fake-token-value", "key: HF_TOKEN"} {
		if strings.Contains(rendered, leaked) {
			t.Fatalf("dry-run leaked secret material %q:\n%s", leaked, rendered)
		}
	}
}

func TestExecuteRunTargetWritesBackResolvedManagedWorkflowNamespace(t *testing.T) {
	manifestPath := writeFinetuneManifest(t, `
schema_version: 1
name: managed-retry
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	options := defaultRunDispatchOptions()
	options.file = manifestPath
	options.mainScript = writeMainScript(t)
	options.workloadKind = "job"
	options.profileName = "test.training"
	options.namespace = "managed-retry-ns"
	options.dryRun = "client"
	attachAuthoritativeProfileForTest(&options)

	target, err := resolveRunTarget(options, "")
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
	if got := resolvedManagedWorkflowRequestForTest(target).Options.namespace; got != "managed-retry-ns" {
		t.Fatalf("resolved managed workflow namespace = %q, want %q", got, "managed-retry-ns")
	}
}

func TestManagedWorkflowRenderedLabelsSatisfyWorkloadIdentityContract(t *testing.T) {
	cases := []struct {
		workloadKind string
		resourceKind string
		raw          string
	}{
		{
			workloadKind: "job",
			resourceKind: "Job",
			raw: `
schema_version: 1
name: vap-job
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`,
		},
		{
			workloadKind: "rayjob",
			resourceKind: "RayJob",
			raw: `
schema_version: 1
name: vap-rayjob
compute: { gpus: 1, workers: 2 }
runtime:
  pip:
    - torch==2.4.0
`,
		},
		{
			workloadKind: "rayjob-eval",
			resourceKind: "RayJob",
			raw: `
schema_version: 1
name: vap-rayjob-eval
eval:
  cpu_workers: 2
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.workloadKind, func(t *testing.T) {
			manifestPath := writeFinetuneManifest(t, tc.raw)
			o := defaultRunDispatchOptions()
			o.file = manifestPath
			o.mainScript = writeMainScript(t)
			o.workloadKind = tc.workloadKind
			o.workspace = "vap-workspace"
			o.workspaceResultScope = "/data/projects/vap-workspace/runs"
			o.dryRun = "client"
			out, stderr, err := runManagedWorkflowDispatch(t, o)
			if err != nil {
				t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
			}

			var workload struct {
				Kind     string `yaml:"kind"`
				Metadata struct {
					Labels map[string]string `yaml:"labels"`
				} `yaml:"metadata"`
			}
			if err := yaml.Unmarshal([]byte(out), &workload); err != nil {
				t.Fatalf("yaml.Unmarshal rendered workload: %v\n%s", err, out)
			}
			if workload.Kind != tc.resourceKind {
				t.Fatalf("rendered kind = %q, want %q", workload.Kind, tc.resourceKind)
			}
			if !satisfiesWorkloadIdentityContract(workload.Kind, workload.Metadata.Labels) {
				t.Fatalf("rendered %s labels do not satisfy the Tau workload identity contract: %#v",
					workload.Kind, workload.Metadata.Labels)
			}
			if got := workload.Metadata.Labels[workloadmeta.LabelWorkloadKind]; got != tc.workloadKind {
				t.Fatalf("metadata.labels[%q] = %q, want %q",
					workloadmeta.LabelWorkloadKind, got, tc.workloadKind)
			}

			for _, requiredKey := range []string{
				workloadmeta.LabelManagedBy,
				workloadmeta.LabelRunID,
				workloadmeta.LabelWorkloadKind,
			} {
				missing := make(map[string]string, len(workload.Metadata.Labels))
				for key, value := range workload.Metadata.Labels {
					missing[key] = value
				}
				delete(missing, requiredKey)
				if satisfiesWorkloadIdentityContract(workload.Kind, missing) {
					t.Fatalf("identity contract unexpectedly accepted %s without %q", workload.Kind, requiredKey)
				}
			}
		})
	}
}

func satisfiesWorkloadIdentityContract(resourceKind string, labels map[string]string) bool {
	if labels[workloadmeta.LabelManagedBy] != workloadmeta.ManagedByValue ||
		labels[workloadmeta.LabelRunID] == "" {
		return false
	}
	switch resourceKind {
	case "Job":
		return labels[workloadmeta.LabelWorkloadKind] == "job"
	case "RayJob":
		kind := labels[workloadmeta.LabelWorkloadKind]
		return kind == "rayjob" || kind == "rayjob-eval"
	default:
		return false
	}
}

func TestLoadExtraScriptsAcceptsWindowsDriveLetterPath(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "user_module.py")
	if err := os.WriteFile(src, []byte("# user module\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	spec := src + ":user_module.py"
	extras, err := loadExtraScripts([]string{spec})
	if err != nil {
		t.Fatalf("loadExtraScripts(%q): %v", spec, err)
	}
	if len(extras) != 1 {
		t.Fatalf("len(extras)=%d want 1", len(extras))
	}
	if extras[0].Name != "user_module.py" {
		t.Fatalf("extras[0].Name=%q want %q", extras[0].Name, "user_module.py")
	}
	if !strings.Contains(string(extras[0].Data), "user module") {
		t.Fatalf("extras[0].Data=%q missing payload", string(extras[0].Data))
	}
}

func TestSplitExtraScriptSpecLastColon(t *testing.T) {
	cases := []struct {
		name     string
		spec     string
		wantSrc  string
		wantDest string
	}{
		{"posix-no-dest", "/tmp/foo.py", "/tmp/foo.py", ""},
		{"posix-with-dest", "/tmp/foo.py:bar.py", "/tmp/foo.py", "bar.py"},
		{"windows-drive-with-dest", `C:\Users\foo\bar.py:bar.py`, `C:\Users\foo\bar.py`, "bar.py"},
		{"empty-spec", "", "", ""},
	}
	if runtime.GOOS == "windows" {
		cases = append(cases, struct {
			name     string
			spec     string
			wantSrc  string
			wantDest string
		}{"windows-drive-no-dest", `C:\Users\foo\bar.py`, `C:\Users\foo\bar.py`, ""})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, dest := splitExtraScriptSpec(tc.spec)
			if src != tc.wantSrc || dest != tc.wantDest {
				t.Fatalf("splitExtraScriptSpec(%q) = (%q, %q); want (%q, %q)", tc.spec, src, dest, tc.wantSrc, tc.wantDest)
			}
		})
	}
}

func TestLoadExtraScriptsRejectsBadSpecs(t *testing.T) {
	dir := t.TempDir()
	lossPath := filepath.Join(dir, "my_loss.py")
	if err := os.WriteFile(lossPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		spec string
		want string
	}{
		{"", "source path"},
		{lossPath + ":subdir/my_loss.py", "single filename"},
		{lossPath + ":" + string(filepath.Separator), "single filename"},
		{dir, "directories are not supported"},
	}
	for _, tc := range cases {
		_, err := loadExtraScripts([]string{tc.spec})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("loadExtraScripts(%q) error=%v, want %q", tc.spec, err, tc.want)
		}
	}
}

func TestLoadExtraScriptsRejectsDuplicateDest(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.py")
	b := filepath.Join(dir, "b.py")
	if err := os.WriteFile(a, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := loadExtraScripts([]string{a + ":x.py", b + ":x.py"})
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate error, got %v", err)
	}
}

func TestManagedWorkflowSubmitPresetDryRunRendersTopology(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: preset-smoke
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.profileName = "azure.research.training.l"
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	for _, want := range []string{
		"kueue.x-k8s.io/queue-name: jobqueue",
		`kueue.x-k8s.io/podset-unconstrained-topology: "true"`,
		`nvidia.com/gpu: "1"`,
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("dry-run manifest missing %q", want)
		}
	}
	for _, forbidden := range []string{
		"kueue.x-k8s.io/podset-required-topology",
		"kueue.x-k8s.io/podset-preferred-topology",
		workloadmeta.AnnotationResourceFlavor + ":",
	} {
		if strings.Contains(rendered, forbidden) {
			t.Errorf("device-plugin preset should not render Kueue TAS annotation %q", forbidden)
		}
	}
}

func TestManagedWorkflowSubmitDRAPresetUsesDRAQueueAndManagedSeries(t *testing.T) {
	manifestPath := writeFinetuneManifest(t, `
schema_version: 1
name: dra-h200
compute: { gpus: 2 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifestPath
	o.mainScript = mainScript
	o.workloadKind = "rayjob"
	o.profileName = "azure.research.large-memory.2x"
	o.gpuResourceMode = "dra"
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow DRA submit: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	for _, want := range []string{
		"kueue.x-k8s.io/queue-name: jobqueue-dra",
		"resourceClaimTemplateName: ds-2gpus",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("DRA dry-run manifest missing %q:\n%s", want, rendered)
		}
	}
	for _, forbidden := range []string{
		`nvidia.com/gpu: "2"`,
		"kueue.azure.com/gpu-series:",
		workloadmeta.AnnotationResourceFlavor + ":",
		workloadmeta.AnnotationClusterQueue + ":",
		"kueue.x-k8s.io/podset-unconstrained-topology",
		"kueue.x-k8s.io/podset-required-topology",
		"kueue.x-k8s.io/podset-preferred-topology",
	} {
		if strings.Contains(rendered, forbidden) {
			t.Errorf("DRA dry-run manifest should not render %q", forbidden)
		}
	}
}

func TestManagedWorkflowSubmitDevicePluginQueueNodeSelectorDryRun(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: flex-a100
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.workloadKind = "rayjob"
	o.gpuResourceMode = "device-plugin"
	o.namespace = "e2e-stack"
	o.queue = "e2e-stack-large-gpu-queue"
	o.nodeSelectors = append(o.nodeSelectors, "gpu=a100")
	o.disableDefaultPriorities = true
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	for _, want := range []string{
		"kind: RayJob",
		"namespace: e2e-stack",
		"kueue.x-k8s.io/queue-name: e2e-stack-large-gpu-queue",
		`nvidia.com/gpu: "1"`,
		"nodeSelector:",
		"gpu: \"a100\"",
		"suspend: true",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("device-plugin dry-run manifest missing %q", want)
		}
	}
	for _, forbidden := range []string{
		"resourceClaimTemplateName:",
		"resourceClaims:",
		"claims:\n",
		"priorityClassName: \"taugrid-default\"",
	} {
		if strings.Contains(rendered, forbidden) {
			t.Errorf("device-plugin dry-run manifest should not render %q:\n%s", forbidden, rendered)
		}
	}
	if strings.Contains(stderr, "inferred preset") {
		t.Errorf("explicit queue device-plugin submit should not require/infer a topology preset; stderr:\n%s", stderr)
	}
}

func TestManagedWorkflowSubmitDataPVCOverrideDryRun(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: vision-probe
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.workloadKind = "rayjob"
	o.namespace = "ray"
	o.queue = "research-queue"
	o.nodeSelectors = append(o.nodeSelectors, "kubernetes.azure.com/agentpool=a10")
	o.dataPVC = "lustre-research"
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	for _, want := range []string{
		"kind: RayJob",
		"namespace: ray",
		"kueue.x-k8s.io/queue-name: research-queue",
		"kubernetes.azure.com/agentpool: \"a10\"",
		"persistentVolumeClaim: { claimName: lustre-research }",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("data PVC dry-run manifest missing %q:\n%s", want, rendered)
		}
	}
}

func TestManagedWorkflowSubmitRayJobProfilerDryRun(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: vision-profile
compute:
  gpus: 8
  workers: 2
runtime:
  pip:
    - torch==2.4.0
storage:
  data_pvc: taugrid-datasets
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.workloadKind = "rayjob"
	o.namespace = "ray"
	o.queue = "dev"
	o.profiler = "nsys"
	o.profileRank = "0,8"
	o.profileWarmup = "30s"
	o.profileDuration = "2m"
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit profile dry-run: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	for _, want := range []string{
		"kind: RayJob",
		"namespace: ray",
		"name: \"TAU_PROFILE_OUT_PATTERN\"",
		"value: \"/data/checkpoints/finetunes/vision-profile/profile/rank-<rank>.nsys-rep\"",
		"name: \"TAU_PROFILE_ACTIVE_SEC\"",
		"value: \"120\"",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("profile dry-run missing %q:\n%s", want, rendered)
		}
	}
}

func TestManagedWorkflowSubmitMetricsOffloadSidecarDryRun(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: vision-demo
research:
  experiment: demo-experiment
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
storage:
  data_pvc: taugrid-datasets
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.workloadKind = "rayjob"
	o.namespace = "ray"
	o.queue = "dev"
	o.dryRun = "client"
	t.Setenv("TAU_METRICS_OFFLOAD_IMAGE", "registry.example.com/taugrid/collector:20260618.1")
	t.Setenv("TAU_METRICS_OFFLOAD_PROJECT", "vit-enc-vision")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLUSTER_URI", "https://example.kusto.windows.net")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_DATABASE", "TauGrid")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLIENT_ID", "00000000-0000-0000-0000-000000000001")
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit metrics offload dry-run: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	for _, want := range []string{
		"name: metrics-offload",
		"image: \"registry.example.com/taugrid/collector:20260618.1\"",
		"name: TAU_METRICS_HISTORY",
		"value: \"/data/checkpoints/finetunes/vision-demo/metrics-history.jsonl\"",
		`command: ["/usr/local/bin/taugrid-metrics-collector"]`,
		`args: ["collect", "--watch", "--done-file", "/data/checkpoints/finetunes/vision-demo/metrics-done.json"]`,
		"name: TAU_EXP_STORE",
		"value: \"/data/checkpoints/finetunes/vision-demo/metrics-expstore\"",
		"name: TAU_METRICS_OFFLOAD_PROJECT",
		"value: \"vit-enc-vision\"",
		"name: TAU_METRICS_OFFLOAD_GROUP",
		"name: TAU_METRICS_OFFLOAD_COMPLETION_FILE",
		"value: \"/data/checkpoints/finetunes/vision-demo/metrics-completion.json\"",
		"name: TAU_METRICS_OFFLOAD_DELIVERY_MODE",
		"value: \"adx-required\"",
		"TAU_METRICS_DONE_TIMEOUT=1833",
		"name: \"TAU_GROUP\"",
		"value: \"demo-experiment\"",
		"name: \"TAU_EXPERIMENT\"",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("metrics offload dry-run missing %q:\n%s", want, rendered)
		}
	}
	var workload map[string]any
	if err := yaml.Unmarshal([]byte(rendered), &workload); err != nil {
		t.Fatalf("yaml.Unmarshal rendered workload: %v\n%s", err, rendered)
	}
	containers := workload["spec"].(map[string]any)["rayClusterSpec"].(map[string]any)["headGroupSpec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
	stringSlice := func(value any) []string {
		items, ok := value.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", value)
		}
		out := make([]string, 0, len(items))
		for _, item := range items {
			s, ok := item.(string)
			if !ok {
				t.Fatalf("expected string entry, got %T", item)
			}
			out = append(out, s)
		}
		return out
	}
	var metricsContainer map[string]any
	for _, container := range containers {
		if m, ok := container.(map[string]any); ok && m["name"] == "metrics-offload" {
			metricsContainer = m
			break
		}
	}
	if metricsContainer == nil {
		t.Fatalf("metrics offload sidecar missing from rendered output:\n%s", rendered)
	}
	commandText := strings.Join(stringSlice(metricsContainer["command"]), " ")
	argsText := strings.Join(stringSlice(metricsContainer["args"]), " ")
	if strings.Contains(commandText, "/bin/sh") || strings.Contains(commandText, "-lc") ||
		strings.Contains(argsText, "/bin/sh") || strings.Contains(argsText, "-lc") {
		t.Fatalf("metrics offload sidecar dry-run must not require a shell:\n%v", metricsContainer)
	}
}

func TestManagedWorkflowSubmitRejectsLatestMetricsOffloadImage(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: latest-sidecar
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.workloadKind = "rayjob"
	o.dryRun = "client"
	t.Setenv("TAU_METRICS_OFFLOAD_IMAGE", "registry.example.com/tau:latest")
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err == nil || !strings.Contains(err.Error(), "latest") {
		t.Fatalf("expected latest sidecar image rejection, got %v\nstdout:\n%s\nstderr:\n%s", err, out, stderr)
	}
}

func TestManagedWorkflowSubmitCollectorMetricsOffloadDryRun(t *testing.T) {
	manifestPath := writeFinetuneManifest(t, `
schema_version: 1
name: collector-demo
research:
  experiment: collector-experiment
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
storage:
  data_pvc: taugrid-datasets
`)
	o := defaultRunDispatchOptions()
	o.file = manifestPath
	o.mainScript = writeMainScript(t)
	o.workloadKind = "rayjob"
	o.namespace = "ray"
	o.queue = "dev"
	o.dryRun = "client"
	t.Setenv("TAU_METRICS_OFFLOAD_RUNTIME", metricsoffload.RuntimeCollectorV1)
	t.Setenv("TAU_METRICS_OFFLOAD_IMAGE", "registry.example.com/taugrid/metrics-collector:20260918.1")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLUSTER_URI", "https://example.kusto.windows.net")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_DATABASE", "TauGrid")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLIENT_ID", "00000000-0000-0000-0000-000000000001")

	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed collector metrics offload dry-run: %v\nstderr:\n%s", err, stderr)
	}
	for _, want := range []string{
		`command: ["/usr/local/bin/taugrid-metrics-collector"]`,
		`args: ["collect", "--watch", "--done-file", "/data/checkpoints/finetunes/collector-demo/metrics-done.json"]`,
		`name: POD_NAMESPACE`,
		`fieldPath: metadata.namespace`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("collector metrics offload dry-run missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, `command: ["/usr/local/bin/taugrid-portal"]`) {
		t.Fatalf("collector selection rendered legacy portal command:\n%s", out)
	}
}

func TestManagedWorkflowSubmitRejectsEvalPreset(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: eval-preset
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.profileName = "azure.research.eval.gpu"
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err == nil || !strings.Contains(err.Error(), "lane=eval") || !strings.Contains(err.Error(), "rayjob-eval") {
		t.Fatalf("expected eval-lane rejection pointing at rayjob-eval, got %v\nstdout:\n%s\nstderr:\n%s", err, out, stderr)
	}
}

func TestManagedWorkflowSubmitRejectsTrainLaneOnEvalWorkload(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: misrouted-eval
eval:
  cpu_workers: 4
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	cases := []struct {
		name    string
		policy  func(*runDispatchOptions)
		wantSub string
	}{
		{
			name:    "preset-train-lane",
			policy:  func(o *runDispatchOptions) { o.profileName = "azure.research.training.l" },
			wantSub: "lane=\"training\"",
		},
		{
			name:    "lane-flag-large-memory",
			policy:  func(o *runDispatchOptions) { o.team, o.lane = "research", "large-memory" },
			wantSub: "lane=\"large-memory\"",
		},
		{
			name:    "lane-flag-elastic",
			policy:  func(o *runDispatchOptions) { o.team, o.lane = "research", "elastic" },
			wantSub: "lane=\"elastic\"",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mainScript := writeMainScript(t)
			o := defaultRunDispatchOptions()
			o.file = manifest
			o.mainScript = mainScript
			o.workloadKind = "rayjob-eval"
			o.dryRun = "client"
			tc.policy(&o)
			out, stderr, err := runManagedWorkflowDispatch(t, o)
			if err == nil {
				t.Fatalf("expected train-lane on rayjob-eval to fail; stdout:\n%s\nstderr:\n%s", out, stderr)
			}
			if !strings.Contains(err.Error(), "rayjob-eval") || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error should mention rayjob-eval and %q; got: %v", tc.wantSub, err)
			}
		})
	}
}

func TestManagedWorkflowTopologyIntentLimitsCPULaneToCPURayJobs(t *testing.T) {
	cases := []struct {
		name         string
		workloadKind string
		gpus         int
		wantErr      bool
	}{
		{name: "cpu-rayjob", workloadKind: manifest.WorkloadKindRayJob, gpus: 0},
		{name: "gpu-rayjob", workloadKind: manifest.WorkloadKindRayJob, gpus: 1, wantErr: true},
		{name: "job", workloadKind: manifest.WorkloadKindJob, gpus: 0, wantErr: true},
		{name: "rayjob-eval", workloadKind: manifest.WorkloadKindRayJobEval, gpus: 0, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := &manifest.Manifest{}
			m.Compute.GPUs = tc.gpus
			err := validateManagedWorkflowTopologyIntent(m, jobrender.Options{Lane: "cpu"}, tc.workloadKind)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("cpu lane on %s with compute.gpus=%d rejected: %v", tc.workloadKind, tc.gpus, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "lane=cpu") || !strings.Contains(err.Error(), "CPU-only --workload-kind=rayjob") {
				t.Fatalf("cpu lane on %s with compute.gpus=%d error = %v", tc.workloadKind, tc.gpus, err)
			}
		})
	}
}

func TestManagedWorkflowSubmitRejectsPresetShapeMismatch(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: mismatch
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.profileName = "azure.research.training.xl"
	o.dryRun = "client"
	_, stderr, err := runManagedWorkflowDispatch(t, o)
	if err == nil || !strings.Contains(err.Error(), `compute.gpus=1 conflicts with authoritative workload profile "azure.research.training.xl" value 8`) {
		t.Fatalf("expected workload profile cardinality mismatch rejection, got %v\nstderr:\n%s", err, stderr)
	}
}

func TestManagedWorkflowSubmitAuthoritativeQueueAndTeamRender(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: queue-team-infer
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.profileName = "azure.research.training.l"
	o.queue = "sample-training"
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit should use the selected profile queue and team: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	for _, want := range []string{
		"kueue.x-k8s.io/queue-name: sample-training",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("authoritative queue/team render missing %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(stderr, "inferred") {
		t.Fatalf("authoritative profile selection must not emit legacy inference warnings: %s", stderr)
	}
}

func TestManagedWorkflowSubmitUsesAuthoritativeExplicitScope(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: queue-team-conflict
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.profileName = "azure.research.training.l"
	o.queue = "sample-training"
	o.team = "research"
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("authoritative queue/team scope should render: %v\nstdout:\n%s\nstderr:\n%s", err, out, stderr)
	}
	if !strings.Contains(out, "kueue.x-k8s.io/queue-name: sample-training") {
		t.Fatalf("authoritative queue missing from render:\n%s", out)
	}
}

func TestManagedWorkflowSubmitPresetQueueOverrideWithTeamRendersConsistently(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: queue-team-ok
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.profileName = "azure.research.training.l"
	o.queue = "sample-training"
	o.team = "sample"
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit should accept matching queue/team override: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	for _, want := range []string{
		"kueue.x-k8s.io/queue-name: sample-training",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("consistent queue/team render missing %q:\n%s", want, rendered)
		}
	}
}

func TestManagedWorkflowSubmitLargeMemoryPresetDryRun(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: h200-large
compute: { gpus: 8 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.profileName = "azure.research.large-memory.xl"
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	for _, want := range []string{
		"kueue.x-k8s.io/queue-name: jobqueue",
		"priorityClassName: \"taugrid-default\"",
		`nvidia.com/gpu: "8"`,
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("dry-run manifest missing %q", want)
		}
	}
}

func TestManagedWorkflowSubmitInfersPresetFromManifestGPUs(t *testing.T) {
	t.Setenv("TAU_TEAM", "")
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: infer-2gpu
compute: { gpus: 2 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.team = "research"
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	for _, want := range []string{
		"kueue.x-k8s.io/queue-name: jobqueue",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("inferred render missing %q", want)
		}
	}
	if strings.Contains(stderr, "inferred preset:") {
		t.Errorf("authoritative profile render emitted legacy preset inference:\n%s", stderr)
	}
}

func TestManagedWorkflowSubmitUsesSelectedProfileTeam(t *testing.T) {
	t.Setenv("TAU_TEAM", "")
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: infer-team-flag
compute: { gpus: 2 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.team = "experimental"
	o.dryRun = "client"
	_, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
	}
	if strings.Contains(stderr, "inferred") {
		t.Errorf("selected profile team emitted legacy inference warning:\n%s", stderr)
	}
}

func TestManagedWorkflowSubmitIgnoresLegacyTeamEnvironmentInference(t *testing.T) {
	t.Setenv("TAU_TEAM", "research")
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: infer-team-env
compute: { gpus: 4 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.dryRun = "client"
	_, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
	}
	if strings.Contains(stderr, "inferred") {
		t.Errorf("selected profile emitted legacy environment inference warning:\n%s", stderr)
	}
}

func TestManagedWorkflowSubmitInferenceFallsThroughOnNoMatch(t *testing.T) {
	t.Setenv("TAU_TEAM", "")
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: infer-no-match
compute: { gpus: 3 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.team = "research"
	o.dryRun = "client"
	_, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit (no-match should fall through, not fail): %v\nstderr:\n%s", err, stderr)
	}
	if strings.Contains(stderr, "inferred preset:") {
		t.Errorf("no-match path should not announce an inferred preset; stderr:\n%s", stderr)
	}
}

func TestManagedWorkflowSubmitExplicitPresetSkipsInference(t *testing.T) {
	t.Setenv("TAU_TEAM", "experimental")
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: explicit-preset
compute: { gpus: 2 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.profileName = "azure.research.training.2x"
	o.dryRun = "client"
	_, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
	}
	if strings.Contains(stderr, "inferred preset:") {
		t.Errorf("explicit --preset should suppress inference message; stderr:\n%s", stderr)
	}
}

func writeFinetuneManifest(t *testing.T, raw string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "manifest.yaml")
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestManagedWorkflowSubmitRayJobHandoffUsesResourceNameWithoutUnsupportedResults(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake kubectl uses a POSIX shell script")
	}
	manifestPath := writeFinetuneManifest(t, `
schema_version: 1
name: vit-enc-vision-smoke
compute:
  gpus: 0
  workers: 1
runtime:
  image: mcr.microsoft.com/aks/ai-runtime/ray:py3.12-ray2.54.0
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	binDir := t.TempDir()
	kubectlPath := filepath.Join(binDir, "kubectl")
	fakeKubectl := `#!/bin/sh
case "$*" in
  *localqueue.kueue.x-k8s.io*)
    printf '%s\n' '{"metadata":{"name":"jobqueue"},"spec":{"clusterQueue":"tau-cq"}}'
    ;;
  *clusterqueue.kueue.x-k8s.io*)
    printf '%s\n' '{"metadata":{"name":"tau-cq"},"spec":{"resourceGroups":[]},"status":{"conditions":[{"type":"Active","status":"True"}]}}'
    ;;
  *"get rayjobs.ray.io"*)
    printf '%s\n' '{"metadata":{"uid":"uid-submit","annotations":{"` + workloadmeta.AnnotationSubmissionID + `":"submission-test"},"labels":{}}}'
    ;;
  *)
    printf '%s\n' 'rayjob.ray.io/tau-vit-enc-vision-smoke created'
    ;;
esac
`
	if err := os.WriteFile(kubectlPath, []byte(fakeKubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	o := defaultRunDispatchOptions()
	o.file = manifestPath
	o.mainScript = mainScript
	o.workloadKind = "rayjob"
	o.namespace = "taugrid-e2e"
	o.kubeContext = "taugrid-flex"
	o.submissionID = "submission-test"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	for _, want := range []string{
		"submitted tau-vit-enc-vision-smoke (kind=rayjob",
		"status:  tau run status tau-vit-enc-vision-smoke",
		"logs:    tau logs tau-vit-enc-vision-smoke -n taugrid-e2e -f --context taugrid-flex",
		"artifacts: /data is ephemeral (emptyDir); set storage.data_pvc to persist files beyond RayJob teardown",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("RayJob handoff missing %q:\n%s", want, rendered)
		}
	}
	for _, forbidden := range []string{
		"logs:    tau logs vit-enc-vision-smoke -n taugrid-e2e -f --context taugrid-flex",
		"results: tau run get",
		"html:    tau run get",
		"durable copy on  PVC",
	} {
		if strings.Contains(rendered, forbidden) {
			t.Errorf("RayJob handoff unexpectedly contains %q:\n%s", forbidden, rendered)
		}
	}
}

func writeMainScript(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trainer.py")
	if err := os.WriteFile(path, []byte("# trainer\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestManagedWorkflowSubmitMultiNodeProfileMatchesManifest(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: mn-cli
compute: { gpus: 8, workers: 2 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := filepath.Join(t.TempDir(), "wrapper.py")
	if err := os.WriteFile(mainScript, []byte("# stub SDK wrapper\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.profileName = "azure.research.large-memory.2node"
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	if !strings.Contains(rendered, "kind: RayJob") {
		t.Errorf("dispatch should infer RayJob; got:\n%s", rendered)
	}
	if !strings.Contains(stderr, "inferred workload_kind=rayjob") {
		t.Errorf("stderr should warn about inferred workload kind; got:\n%s", stderr)
	}
	var rayJob struct {
		Spec struct {
			RayClusterSpec struct {
				HeadGroupSpec struct {
					Template struct {
						Metadata struct {
							Annotations map[string]string `yaml:"annotations"`
						} `yaml:"metadata"`
					} `yaml:"template"`
				} `yaml:"headGroupSpec"`
				WorkerGroupSpecs []struct {
					Template struct {
						Metadata struct {
							Annotations map[string]string `yaml:"annotations"`
						} `yaml:"metadata"`
					} `yaml:"template"`
				} `yaml:"workerGroupSpecs"`
			} `yaml:"rayClusterSpec"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal([]byte(rendered), &rayJob); err != nil {
		t.Fatalf("decode rendered RayJob: %v\n%s", err, rendered)
	}
	headAnnotations := rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Metadata.Annotations
	for _, key := range []string{
		"kueue.x-k8s.io/podset-unconstrained-topology",
		"kueue.x-k8s.io/podset-preferred-topology",
		"kueue.x-k8s.io/podset-required-topology",
	} {
		if _, ok := headAnnotations[key]; ok {
			t.Errorf("control head retained workload topology annotation %q: %v", key, headAnnotations)
		}
	}
	if len(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs) != 1 {
		t.Fatalf("rendered RayJob worker groups=%d want 1", len(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs))
	}
	workerAnnotations := rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Metadata.Annotations
	if got := workerAnnotations["kueue.x-k8s.io/podset-required-topology"]; got != "tau.azure.com/network-domain" {
		t.Errorf("worker required TAS annotation=%q want tau.azure.com/network-domain; annotations=%v", got, workerAnnotations)
	}
	if value, ok := workerAnnotations["kueue.x-k8s.io/podset-preferred-topology"]; ok {
		t.Errorf("worker requests undeclared preferred topology %q", value)
	}
}

func TestManagedWorkflowWorkspaceQueuePreservesPresetTASContract(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: workspace-tas
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = writeMainScript(t)
	o.profileName = "azure.research.training.l"
	o.queue = "workspace-jobqueue"
	o.workspaceQueueResolved = true
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
	}
	for _, want := range []string{
		"kueue.x-k8s.io/queue-name: workspace-jobqueue",
		`kueue.x-k8s.io/podset-unconstrained-topology: "true"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("workspace managed workflow missing %q:\n%s", want, out)
		}
	}
	for _, stale := range []string{
		workloadmeta.AnnotationClusterQueue + ":",
		workloadmeta.AnnotationResourceFlavor + ":",
		workloadmeta.LabelTeam + ":",
	} {
		if strings.Contains(out, stale) {
			t.Fatalf("workspace managed workflow retained stale preset metadata %q:\n%s", stale, out)
		}
	}
}

func TestManagedWorkflowSubmitMultiNodeWithExplicitJobKindFails(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: mn-bad
compute:
  gpus: 8
  workers: 2
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.workloadKind = "job"
	o.dryRun = "client"
	_, _, err := runManagedWorkflowDispatch(t, o)
	if err == nil {
		t.Fatalf("expected explicit --workload-kind=job + workers>1 to fail")
	}
	if !strings.Contains(err.Error(), "rayjob") {
		t.Errorf("error should suggest rayjob; got: %v", err)
	}
}

func TestManagedWorkflowSubmitMultiNodePresetWorkersMustMatchManifest(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: mn-mismatch
compute:
  gpus: 8
  workers: 4
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := filepath.Join(t.TempDir(), "wrapper.py")
	if err := os.WriteFile(mainScript, []byte("# stub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.profileName = "azure.research.large-memory.2node"
	o.mainScript = mainScript
	o.dryRun = "client"
	_, _, err := runManagedWorkflowDispatch(t, o)
	if err == nil {
		t.Fatalf("expected preset/manifest workers mismatch to fail")
	}
	if !strings.Contains(err.Error(), "compute.workers=4") ||
		!strings.Contains(err.Error(), `authoritative workload profile "azure.research.large-memory.2node" value 2`) {
		t.Errorf("error should call out the mismatch with both values; got: %v", err)
	}
}

func TestManagedWorkflowSubmitMultiNodeRequiresMainScript(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: mn-nosdk
compute:
  gpus: 8
  workers: 2
runtime:
  pip:
    - torch==2.4.0
`)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.profileName = "azure.research.large-memory.2node"
	o.dryRun = "client"
	_, _, err := runManagedWorkflowDispatch(t, o)
	if err == nil {
		t.Fatalf("expected workers>1 without --main-script to fail")
	}
	if !strings.Contains(err.Error(), "run.entrypoint") {
		t.Errorf("error should point at the missing entrypoint; got: %v", err)
	}
}

func TestManagedWorkflowSubmitInfersRayJobEvalFromManifest(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: eval-smoke
eval:
  cpu_workers: 4
  upstream: train-fullft
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := filepath.Join(t.TempDir(), "wrapper.py")
	if err := os.WriteFile(mainScript, []byte("# stub eval wrapper\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.team = "research"
	o.mainScript = mainScript
	o.upstreamCheckpoint = "/data/checkpoints/train-fullft/last.safetensors"
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	if !strings.Contains(rendered, "kind: RayJob") {
		t.Errorf("dispatch should infer RayJob; got:\n%s", rendered)
	}
	if !strings.Contains(rendered, "TAU_UPSTREAM_CHECKPOINT") || !strings.Contains(rendered, "/data/checkpoints/train-fullft/last.safetensors") {
		t.Errorf("rendered output should inject TAU_UPSTREAM_CHECKPOINT env; got:\n%s", rendered)
	}
	if !strings.Contains(stderr, "inferred workload_kind=rayjob-eval") {
		t.Errorf("stderr should warn about inferred eval kind; got:\n%s", stderr)
	}
	if !strings.Contains(rendered, "name: tau-eval-smoke") {
		t.Errorf("rendered output should use default tau- resource prefix; got:\n%s", rendered)
	}
}

func TestManagedWorkflowSubmitCPUWorkersFlagOverridesManifest(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: eval-smoke
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := filepath.Join(t.TempDir(), "wrapper.py")
	if err := os.WriteFile(mainScript, []byte("# stub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.cpuWorkers = 8
	o.mainScript = mainScript
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed workflow submit: %v\nstderr:\n%s", err, stderr)
	}
	rendered := out
	if !strings.Contains(rendered, "replicas: 8") {
		t.Errorf("rendered output should set worker replicas to 8; got:\n%s", rendered)
	}
}

func TestManagedWorkflowSubmitExplicitJobKindRejectsEvalManifest(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: misdispatched
eval:
  cpu_workers: 4
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	for _, kind := range []string{"job", "rayjob"} {
		t.Run(kind, func(t *testing.T) {
			mainScript := writeMainScript(t)
			o := defaultRunDispatchOptions()
			o.file = manifest
			o.mainScript = mainScript
			o.workloadKind = kind
			o.dryRun = "client"
			_, _, err := runManagedWorkflowDispatch(t, o)
			if err == nil {
				t.Fatalf("expected explicit --workload-kind=%s + eval manifest to fail", kind)
			}
			if !strings.Contains(err.Error(), "rayjob-eval") {
				t.Errorf("error should suggest rayjob-eval; got: %v", err)
			}
		})
	}
}

func TestManagedWorkflowSubmitRayJobEvalRequiresCPUWorkers(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: empty-eval
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := filepath.Join(t.TempDir(), "wrapper.py")
	if err := os.WriteFile(mainScript, []byte("# stub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.workloadKind = "rayjob-eval"
	o.mainScript = mainScript
	o.dryRun = "client"
	_, _, err := runManagedWorkflowDispatch(t, o)
	if err == nil {
		t.Fatalf("expected --workload-kind=rayjob-eval without cpu_workers to fail")
	}
	if !strings.Contains(err.Error(), "cpu_workers") && !strings.Contains(err.Error(), "cpu-workers") {
		t.Errorf("error should mention cpu_workers; got: %v", err)
	}
}

func TestManagedWorkflowSubmitInvalidWorkloadKind(t *testing.T) {
	manifest := writeFinetuneManifest(t, `
schema_version: 1
name: t
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifest
	o.mainScript = mainScript
	o.workloadKind = "deployment"
	o.dryRun = "client"
	_, _, err := runManagedWorkflowDispatch(t, o)
	if err == nil {
		t.Fatal("expected --workload-kind=deployment to fail")
	}
	if !strings.Contains(err.Error(), "rayjob-eval") {
		t.Errorf("error should list rayjob-eval among valid kinds; got: %v", err)
	}
}

func TestWorkloadKindToK8sKind(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"job", "Job"},
		{"rayjob", "RayJob"},
		{"rayjob-eval", "RayJob"},
		{"", "Job"},
	}
	for _, tc := range cases {
		got := workloadKindToK8sKind(tc.input)
		if got != tc.want {
			t.Errorf("workloadKindToK8sKind(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestFinetuneSecretOwnerMetadataInDryRun(t *testing.T) {
	manifestPath := writeFinetuneManifest(t, `
schema_version: 1
name: sec-test
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
  env:
    - name: HF_TOKEN
      valueFrom:
        secretKeyRef:
          name: tau-sec-test-secrets
          key: HF_TOKEN
`)
	mainScript := writeMainScript(t)
	secretPayload := filepath.Join(t.TempDir(), "secret.json")
	payload, _ := json.Marshal(map[string]any{
		"name":       "tau-sec-test-secrets",
		"stringData": map[string]string{"HF_TOKEN": "test-token"},
	})
	os.WriteFile(secretPayload, payload, 0o644)

	o := defaultRunDispatchOptions()
	o.file = manifestPath
	o.mainScript = mainScript
	o.secretPayloadPath = secretPayload
	o.dryRun = "client"
	out, _, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	s := out
	if !strings.Contains(s, workloadmeta.LabelManagedBy+": tau") {
		t.Errorf("dry-run output missing managed-by label:\n%s", s)
	}
	if !strings.Contains(s, workloadmeta.AnnotationOwnerName+": tau-sec-test") {
		t.Errorf("dry-run output missing owner-name annotation:\n%s", s)
	}
	if !strings.Contains(s, workloadmeta.AnnotationOwnerKind+": Job") {
		t.Errorf("dry-run output missing owner-kind annotation:\n%s", s)
	}
}

func TestManagedWorkflowSubmitKVSpecWithPresetDryRun(t *testing.T) {
	manifestPath := writeFinetuneManifest(t, `
schema_version: 1
name: kv-preset
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
  env_kv:
    HF_TOKEN: my-vault/hf-token
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifestPath
	o.mainScript = mainScript
	o.profileName = "azure.research.training.l"
	o.keyVault = "my-vault"
	o.kvTenantID = "tenant-abc"
	o.kvClientID = "client-xyz"
	o.serviceAccountName = "tau-workload"
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("Execute: %v\nstderr:\n%s", err, stderr)
	}
	s := out
	for _, want := range []string{
		"SecretProviderClass",
		"keyvaultName: my-vault",
		"azure.workload.identity/use",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("KV+preset dry-run missing %q", want)
		}
	}
}

func TestManagedWorkflowSubmitKVRequiresServiceAccount(t *testing.T) {
	manifestPath := writeFinetuneManifest(t, `
schema_version: 1
name: kv-no-sa
compute: { gpus: 1 }
runtime:
  pip:
    - torch==2.4.0
  env_kv:
    HF_TOKEN: my-vault/hf-token
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifestPath
	o.mainScript = mainScript
	o.keyVault = "my-vault"
	o.kvTenantID = "tenant-abc"
	o.kvClientID = "client-xyz"
	o.dryRun = "client"
	_, stderr, err := runManagedWorkflowDispatch(t, o)
	if err == nil || !strings.Contains(err.Error(), "a ServiceAccount is required") {
		t.Fatalf("expected service-account error, got %v\nstderr:\n%s", err, stderr)
	}
}

func TestManagedWorkflowSubmitCPURayJobDryRunIncludesHotVolumeAndEnv(t *testing.T) {
	manifestPath := writeFinetuneManifest(t, `
schema_version: 1
name: cpu-ray-hot
compute:
  gpus: 0
  workers: 2
runtime:
  image: mcr.microsoft.com/aks/ai-runtime/ray:py3.12-ray2.54.0
  pip:
    - pyyaml
`)
	mainScript := writeMainScript(t)
	o := defaultRunDispatchOptions()
	o.file = manifestPath
	o.mainScript = mainScript
	o.dryRun = "client"
	out, stderr, err := runManagedWorkflowDispatch(t, o)
	if err != nil {
		t.Fatalf("managed cpu ray dry-run: %v\nstderr:\n%s", err, stderr)
	}
	var doc map[string]any
	dec := yaml.NewDecoder(strings.NewReader(out))
	for {
		var candidate map[string]any
		if decErr := dec.Decode(&candidate); decErr != nil {
			break
		}
		if candidate["kind"] == "RayJob" {
			doc = candidate
			break
		}
	}
	if doc == nil {
		t.Fatalf("dry-run output missing RayJob document:\n%s", out)
	}
	spec, _ := doc["spec"].(map[string]any)
	rayCluster, _ := spec["rayClusterSpec"].(map[string]any)
	headGroup, _ := rayCluster["headGroupSpec"].(map[string]any)
	headTmpl, _ := headGroup["template"].(map[string]any)
	headSpec, _ := headTmpl["spec"].(map[string]any)
	workerGroups, _ := rayCluster["workerGroupSpecs"].([]any)
	if len(workerGroups) != 1 {
		t.Fatalf("expected 1 workerGroupSpec, got %d", len(workerGroups))
	}
	workerGroup, _ := workerGroups[0].(map[string]any)
	workerTmpl, _ := workerGroup["template"].(map[string]any)
	workerSpec, _ := workerTmpl["spec"].(map[string]any)
	for label, podSpec := range map[string]any{
		"head":   headSpec,
		"worker": workerSpec,
	} {
		podMap, _ := podSpec.(map[string]any)
		volumes, _ := podMap["volumes"].([]any)
		hasHotVolume := false
		for _, raw := range volumes {
			vol, ok := raw.(map[string]any)
			if ok && vol["name"] == "tau-hot" {
				emptyDir, ok := vol["emptyDir"].(map[string]any)
				if !ok || len(emptyDir) != 0 {
					t.Fatalf("%s pod tau-hot volume = %+v, want emptyDir: {}", label, vol)
				}
				hasHotVolume = true
				break
			}
		}
		if !hasHotVolume {
			t.Fatalf("%s pod missing tau-hot volume: %+v", label, volumes)
		}

		containers, _ := podMap["containers"].([]any)
		if len(containers) == 0 {
			t.Fatalf("%s pod missing containers", label)
		}
		container, _ := containers[0].(map[string]any)
		mounts, _ := container["volumeMounts"].([]any)
		hasHotMount := false
		for _, raw := range mounts {
			mount, ok := raw.(map[string]any)
			if ok && mount["name"] == "tau-hot" {
				if mount["mountPath"] != storage.HotRoot {
					t.Fatalf("%s tau-hot mountPath = %v, want %s", label, mount["mountPath"], storage.HotRoot)
				}
				hasHotMount = true
				break
			}
		}
		if !hasHotMount {
			t.Fatalf("%s container missing tau-hot mount: %+v", label, mounts)
		}

		envList, _ := container["env"].([]any)
		envValues := map[string]string{}
		envCounts := map[string]int{}
		for _, raw := range envList {
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			name, _ := entry["name"].(string)
			val, _ := entry["value"].(string)
			envCounts[name]++
			envValues[name] = val
		}
		for name, want := range storage.RuntimeEnv() {
			if envCounts[name] != 1 {
				t.Fatalf("%s env %s appeared %d times, want 1", label, name, envCounts[name])
			}
			if envValues[name] != want {
				t.Fatalf("%s env %s = %q, want %q", label, name, envValues[name], want)
			}
		}
	}
}
