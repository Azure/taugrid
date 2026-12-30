// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"

	"github.com/Azure/taugrid/cli/internal/metricsoffload"
	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/cli/internal/workspaceconnection"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/status"
	"github.com/Azure/taugrid/core/workloadmeta"
)

func clusterClientWithMetricsOffload(
	t *testing.T,
	defaults *tauworkspace.TauMetricsOffloadDefaults,
	profiles ...profile.ResolvedWorkloadProfile,
) dynamic.Interface {
	t.Helper()
	client := readyClusterProfileClientForProfiles(t, 7, false, profiles...)
	if defaults == nil {
		return client
	}
	cluster, err := client.Resource(profile.TauClusterGVR).Get(context.Background(), profile.TauClusterName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	unstructuredDefaults, err := runtime.DefaultUnstructuredConverter.ToUnstructured(defaults)
	if err != nil {
		t.Fatal(err)
	}
	cluster.Object["spec"] = map[string]any{
		"workspaceDefaults": map[string]any{
			"metricsOffload": unstructuredDefaults,
		},
	}
	if _, err := client.Resource(profile.TauClusterGVR).Update(context.Background(), cluster, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	return client
}

func metricsOffloadTestProfile(namespace, queue string, gpus, workers int) profile.ResolvedWorkloadProfile {
	p := resolvedWorkloadProfileForTest("test-metrics-profile", queue, gpus, workers)
	p.Applicability.Namespaces = []string{namespace}
	p.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace:    namespace,
		Name:         queue,
		ClusterQueue: "tau-cq",
	}}
	return p
}

func metricsOffloadTestWorkspace() tauworkspace.Workspace {
	w := readyWorkspace()
	w.Metadata.Name = "research-ws"
	w.Spec.Target.Namespace = "research-ws"
	w.Status.Target.ResolvedNamespace = "research-ws"
	w.Spec.Queue = "jobqueue"
	w.Status.Queue = tauworkspace.WorkspaceQueueStatus{
		LocalQueue:   "jobqueue",
		ClusterQueue: "tau-cq",
	}
	w.Spec.Defaults.OutputRoot = "/data/projects/research-ws/runs"
	w.Spec.WorkloadIdentity = &tauworkspace.WorkspaceWorkloadIdentity{
		ServiceAccountName: "tau-workload",
		ClientID:           "11111111-1111-1111-1111-111111111111",
	}
	w.Status.Conditions = []tauworkspace.Condition{{
		Type:   tauworkspace.ConditionWorkloadIdentityReady,
		Status: "True",
		Reason: "Bound",
	}}
	return w
}

func clearMetricsOffloadEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"TAU_METRICS_OFFLOAD_RUNTIME",
		"TAU_METRICS_OFFLOAD_IMAGE",
		"TAU_METRICS_OFFLOAD_SOURCE",
		"TAU_METRICS_OFFLOAD_OUT",
		"TAU_METRICS_OFFLOAD_DELIVERY_MODE",
		"TAU_METRICS_OFFLOAD_ADX_CLUSTER_URI",
		"TAU_METRICS_OFFLOAD_ADX_DATABASE",
		"TAU_METRICS_OFFLOAD_ADX_TABLE",
		"TAU_METRICS_OFFLOAD_ADX_MAPPING",
		"TAU_METRICS_OFFLOAD_ADX_CLIENT_ID",
		"TAU_METRICS_OFFLOAD_INTERVAL",
		"TAU_METRICS_OFFLOAD_ADX_MAX_ATTEMPTS",
		"TAU_METRICS_OFFLOAD_ADX_RETRY_BACKOFF",
		"TAU_METRICS_OFFLOAD_ADX_FINAL_STATUS_TIMEOUT",
	} {
		t.Setenv(key, "")
	}
}

func executeConnectedMetricsOffloadRun(
	t *testing.T,
	configYAML string,
	extraArgs []string,
	ws tauworkspace.Workspace,
	clusterDefaults *tauworkspace.TauMetricsOffloadDefaults,
	gpus, workers int,
) (string, string, error) {
	t.Helper()
	clearMetricsOffloadEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "train.sh"), []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "train.py"), []byte("print('train')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "tau.yaml")
	if err := os.WriteFile(configPath, []byte(configYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	originalFetcher, originalClient := fetchRunWorkspace, newClusterProfileClient
	t.Cleanup(func() { fetchRunWorkspace, newClusterProfileClient = originalFetcher, originalClient })

	ns := tauworkspace.ResolvedNamespace(ws)
	queue := tauworkspace.ResolvedLocalQueue(ws)
	fetchRunWorkspace = func(_ *cobra.Command, _, _, _ string) (tauworkspace.Workspace, error) {
		return ws, nil
	}
	client := clusterClientWithMetricsOffload(t, clusterDefaults, metricsOffloadTestProfile(ns, queue, gpus, workers))
	newClusterProfileClient = func(string) (dynamic.Interface, error) {
		return client, nil
	}

	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace:   ws.Metadata.Name,
		ContextName: "test-context",
		Namespace:   ns,
		Queue:       queue,
	}}
	cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer { return ensurer })
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	args := append([]string{"--config", configPath, "--dry-run=client"}, extraArgs...)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func TestResolveDirectMetricsOffloadPrecedenceAllFiveLevels(t *testing.T) {
	clearMetricsOffloadEnv(t)

	o := defaultRunDispatchOptions()
	o.workspace = "research-ws"
	o.serviceAccountName = "tau-workload"
	o.metricsSessionID = "session-prec"
	o.metricsHistory = []string{"metrics.jsonl"}
	o.experiment = runExperimentMetadata{
		Project:      "pretraining",
		ExperimentID: "modernbert",
	}
	o.clusterMetricsOffload = &tauworkspace.TauMetricsOffloadDefaults{
		Enabled:       true,
		Image:         "mcr.microsoft.com/taugrid/collector:cluster",
		ADXClusterURI: "https://cluster.kusto.windows.net",
		ADXDatabase:   "ClusterDB",
		ADXTable:      "ClusterTable",
		ADXMapping:    "ClusterMapping",
		Out:           "/var/run/tau/cluster-out",
	}
	o.workspaceWorkloadIdentity = &tauworkspace.WorkspaceWorkloadIdentity{
		ServiceAccountName: "tau-workload",
		ClientID:           "11111111-1111-1111-1111-111111111111",
	}

	resolve := func(opts unresolvedRunOptions) metricsoffload.Runtime {
		t.Helper()
		rt, err := resolveMetricsOffload(
			opts,
			"run-1",
			"research-ws",
			"cluster-a",
			"/data/projects/research-ws/runs/run-1",
			true,
			map[string]string{workloadmeta.AnnotationResultPVC: "research-pvc"},
		)
		if err != nil {
			t.Fatalf("resolveMetricsOffload: %v", err)
		}
		return rt
	}

	fromCluster := resolve(o)
	if fromCluster.Image != "mcr.microsoft.com/taugrid/collector:cluster" ||
		fromCluster.ADXClusterURI != "https://cluster.kusto.windows.net" ||
		fromCluster.ADXDatabase != "ClusterDB" ||
		fromCluster.ADXTable != "ClusterTable" ||
		fromCluster.ADXMapping != "ClusterMapping" ||
		fromCluster.ADXClientID != "11111111-1111-1111-1111-111111111111" ||
		fromCluster.Out != "/var/run/tau/cluster-out" {
		t.Fatalf("cluster inheritance = %+v", fromCluster)
	}

	o.workspaceMetricsOffload = &tauworkspace.WorkspaceMetricsOffloadOverride{
		Image:       "mcr.microsoft.com/taugrid/collector:workspace",
		ADXDatabase: "WorkspaceDB",
		ADXTable:    "WorkspaceTable",
		ADXClientID: "22222222-2222-2222-2222-222222222222",
		Out:         "/var/run/tau/workspace-out",
	}
	fromWorkspace := resolve(o)
	if fromWorkspace.Image != "mcr.microsoft.com/taugrid/collector:workspace" ||
		fromWorkspace.ADXClusterURI != "https://cluster.kusto.windows.net" ||
		fromWorkspace.ADXDatabase != "WorkspaceDB" ||
		fromWorkspace.ADXTable != "WorkspaceTable" ||
		fromWorkspace.ADXMapping != "ClusterMapping" ||
		fromWorkspace.ADXClientID != "22222222-2222-2222-2222-222222222222" ||
		fromWorkspace.Out != "/var/run/tau/workspace-out" {
		t.Fatalf("workspace override = %+v", fromWorkspace)
	}

	o.metricsOffloadImage = "mcr.microsoft.com/taugrid/collector:config"
	o.metricsOffloadADXMapping = "ConfigMapping"
	o.metricsOffloadADXClientID = "33333333-3333-3333-3333-333333333333"
	o.metricsOffloadOut = "/var/run/tau/config-out"
	fromConfig := resolve(o)
	if fromConfig.Image != "mcr.microsoft.com/taugrid/collector:config" ||
		fromConfig.ADXClusterURI != "https://cluster.kusto.windows.net" ||
		fromConfig.ADXDatabase != "WorkspaceDB" ||
		fromConfig.ADXTable != "WorkspaceTable" ||
		fromConfig.ADXMapping != "ConfigMapping" ||
		fromConfig.ADXClientID != "33333333-3333-3333-3333-333333333333" ||
		fromConfig.Out != "/var/run/tau/config-out" {
		t.Fatalf("config override = %+v", fromConfig)
	}

	t.Setenv("TAU_METRICS_OFFLOAD_IMAGE", "mcr.microsoft.com/taugrid/collector:env")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_TABLE", "EnvTable")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLIENT_ID", "44444444-4444-4444-4444-444444444444")
	fromEnv := resolve(o)
	if fromEnv.Image != "mcr.microsoft.com/taugrid/collector:env" ||
		fromEnv.ADXTable != "EnvTable" ||
		fromEnv.ADXMapping != "ConfigMapping" ||
		fromEnv.ADXClientID != "44444444-4444-4444-4444-444444444444" {
		t.Fatalf("env override = %+v", fromEnv)
	}

	clearMetricsOffloadEnv(t)
	builtIn := defaultRunDispatchOptions()
	builtIn.workspace = "research-ws"
	builtIn.serviceAccountName = "tau-workload"
	builtIn.metricsSessionID = "session-builtin"
	builtIn.metricsHistory = []string{"metrics.jsonl"}
	builtIn.experiment = runExperimentMetadata{Project: "pretraining", ExperimentID: "modernbert"}
	builtIn.clusterMetricsOffload = &tauworkspace.TauMetricsOffloadDefaults{
		Enabled:       true,
		Image:         "mcr.microsoft.com/taugrid/collector:cluster",
		ADXClusterURI: "https://cluster.kusto.windows.net",
		ADXDatabase:   "ClusterDB",
	}
	builtIn.workspaceWorkloadIdentity = &tauworkspace.WorkspaceWorkloadIdentity{
		ServiceAccountName: "tau-workload",
		ClientID:           "11111111-1111-1111-1111-111111111111",
	}
	fromBuiltIn := resolve(builtIn)
	if fromBuiltIn.Out != "/data/projects/research-ws/runs/run-1/.tau/metrics/session-builtin/offload" ||
		fromBuiltIn.ADXTable != "" ||
		fromBuiltIn.ADXMapping != "" {
		t.Fatalf("built-in defaults = %+v", fromBuiltIn)
	}
	args := fmt.Sprint(metricsoffload.BuildContainer(fromBuiltIn, nil)["args"])
	for _, want := range []string{metricsoffload.DefaultADXTable, metricsoffload.DefaultADXMapping, metricsoffload.DeliveryADXRequired} {
		if !strings.Contains(args, want) {
			t.Fatalf("collector args missing built-in default %q: %s", want, args)
		}
	}
}

func TestRunAutoEnablesMetricsOffloadForDirectJobAndRayJob(t *testing.T) {
	clusterDefaults := &tauworkspace.TauMetricsOffloadDefaults{
		Enabled:       true,
		Image:         "mcr.microsoft.com/taugrid/collector:0.6.0",
		ADXClusterURI: "https://cluster.kusto.windows.net",
		ADXDatabase:   "TauGrid",
		ADXTable:      "CustomEventsV1",
		ADXMapping:    "CustomEventsV1Json",
	}
	ws := metricsOffloadTestWorkspace()

	t.Run("direct job auto-enable", func(t *testing.T) {
		stdout, stderr, err := executeConnectedMetricsOffloadRun(t, `name: auto-job
engine: job
entrypoint: train.sh
runtime:
  image: mcr.microsoft.com/azurelinux/base/python:3.12
compute:
  gpus: 1
storage:
  data_pvc: research-pvc
metrics:
  history: [metrics.jsonl]
experiment:
  project: pretraining
  name: modernbert
`, nil, ws, clusterDefaults, 1, 1)
		if err != nil {
			t.Fatalf("execute job run: %v\nstderr:\n%s", err, stderr)
		}
		if strings.Contains(stderr, "warning: metrics.history") {
			t.Fatalf("unexpected metrics auto-enable warning: %s", stderr)
		}
		for _, want := range []string{
			"name: metrics-offload",
			"mcr.microsoft.com/taugrid/collector:0.6.0",
			"https://cluster.kusto.windows.net",
			"TauGrid",
			"CustomEventsV1",
			"CustomEventsV1Json",
			"11111111-1111-1111-1111-111111111111",
			workloadmeta.AnnotationExperimentSource + ": stellar",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("auto-enabled Job missing %q:\n%s", want, stdout)
			}
		}
	})

	t.Run("direct rayjob auto-enable", func(t *testing.T) {
		wsWithOverride := ws
		wsWithOverride.Spec.Defaults.MetricsOffload = &tauworkspace.WorkspaceMetricsOffloadOverride{
			ADXDatabase: "WorkspaceRayDB",
			ADXClientID: "22222222-2222-2222-2222-222222222222",
		}
		stdout, stderr, err := executeConnectedMetricsOffloadRun(t, `name: auto-ray
engine: rayjob
entrypoint: train.py
runtime:
  image: rayproject/ray:2.40.0-py311
compute:
  workers: 1
  gpus_per_worker: 1
storage:
  data_pvc: research-pvc
metrics:
  history: [metrics.jsonl]
experiment:
  project: pretraining
  name: modernbert-ray
`, nil, wsWithOverride, clusterDefaults, 1, 1)
		if err != nil {
			t.Fatalf("execute rayjob run: %v\nstderr:\n%s", err, stderr)
		}
		if strings.Contains(stderr, "warning: metrics.history") {
			t.Fatalf("unexpected metrics auto-enable warning: %s", stderr)
		}
		for _, want := range []string{
			"kind: RayJob",
			"name: metrics-offload",
			"mcr.microsoft.com/taugrid/collector:0.6.0",
			"WorkspaceRayDB",
			"22222222-2222-2222-2222-222222222222",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("auto-enabled RayJob missing %q:\n%s", want, stdout)
			}
		}
	})
}

func TestRunMetricsOffloadTriStateAndGuards(t *testing.T) {
	baseJobYAML := `name: guarded-job
engine: job
entrypoint: train.sh
runtime:
  image: mcr.microsoft.com/azurelinux/base/python:3.12
compute:
  gpus: 1
storage:
  data_pvc: research-pvc
metrics:
  history: [metrics.jsonl]
experiment:
  project: pretraining
  name: modernbert
`
	readyCluster := &tauworkspace.TauMetricsOffloadDefaults{
		Enabled:       true,
		Image:         "mcr.microsoft.com/taugrid/collector:0.6.0",
		ADXClusterURI: "https://cluster.kusto.windows.net",
		ADXDatabase:   "TauGrid",
	}

	t.Run("explicit enabled false stays silent with no sidecar", func(t *testing.T) {
		yaml := strings.Replace(baseJobYAML, "experiment:\n", "  offload:\n    enabled: false\nexperiment:\n", 1)
		stdout, stderr, err := executeConnectedMetricsOffloadRun(t, yaml, nil, metricsOffloadTestWorkspace(), readyCluster, 1, 1)
		if err != nil {
			t.Fatalf("unexpected error: %v\nstderr:\n%s", err, stderr)
		}
		if strings.Contains(stdout, "name: metrics-offload") {
			t.Fatalf("explicit opt-out rendered metrics-offload sidecar:\n%s", stdout)
		}
		if strings.Contains(stderr, "warning:") {
			t.Fatalf("explicit opt-out emitted unexpected warning:\n%s", stderr)
		}
	})

	t.Run("cluster defaults absent warns and proceeds", func(t *testing.T) {
		stdout, stderr, err := executeConnectedMetricsOffloadRun(t, baseJobYAML, nil, metricsOffloadTestWorkspace(), nil, 1, 1)
		if err != nil {
			t.Fatalf("unexpected error: %v\nstderr:\n%s", err, stderr)
		}
		if strings.Contains(stdout, "name: metrics-offload") {
			t.Fatalf("should not render metrics-offload when cluster defaults absent:\n%s", stdout)
		}
		if !strings.Contains(stderr, "TauCluster workspaceDefaults.metricsOffload is not enabled") {
			t.Fatalf("expected cluster defaults warning, got stderr:\n%s", stderr)
		}
	})

	t.Run("workspace defaults explicitly disabled warns and proceeds", func(t *testing.T) {
		ws := metricsOffloadTestWorkspace()
		ws.Spec.Defaults.MetricsOffload = &tauworkspace.WorkspaceMetricsOffloadOverride{Enabled: boolPtr(false)}
		stdout, stderr, err := executeConnectedMetricsOffloadRun(t, baseJobYAML, nil, ws, readyCluster, 1, 1)
		if err != nil {
			t.Fatalf("unexpected error: %v\nstderr:\n%s", err, stderr)
		}
		if strings.Contains(stdout, "name: metrics-offload") {
			t.Fatalf("should not render metrics-offload when workspace disables defaults:\n%s", stdout)
		}
		if !strings.Contains(stderr, "disabled by TauWorkspace") {
			t.Fatalf("expected workspace disabled warning, got stderr:\n%s", stderr)
		}
	})

	t.Run("workspace defaults explicitly enables when cluster defaults disabled", func(t *testing.T) {
		ws := metricsOffloadTestWorkspace()
		ws.Spec.Defaults.MetricsOffload = &tauworkspace.WorkspaceMetricsOffloadOverride{
			Enabled:       boolPtr(true),
			Image:         "mcr.microsoft.com/taugrid/collector:0.6.0",
			ADXClusterURI: "https://ws.kusto.windows.net",
			ADXDatabase:   "WsDB",
		}
		disabledCluster := &tauworkspace.TauMetricsOffloadDefaults{Enabled: false}
		stdout, stderr, err := executeConnectedMetricsOffloadRun(t, baseJobYAML, nil, ws, disabledCluster, 1, 1)
		if err != nil {
			t.Fatalf("unexpected error: %v\nstderr:\n%s", err, stderr)
		}
		if !strings.Contains(stdout, "name: metrics-offload") || !strings.Contains(stdout, "WsDB") {
			t.Fatalf("expected workspace-enabled offload:\n%s", stdout)
		}
	})

	t.Run("missing workspace workloadIdentity warns and does not inherit adxClientID", func(t *testing.T) {
		ws := metricsOffloadTestWorkspace()
		ws.Spec.WorkloadIdentity = nil
		ws.Spec.Defaults.MetricsOffload = &tauworkspace.WorkspaceMetricsOffloadOverride{
			ADXClientID: "22222222-2222-2222-2222-222222222222",
		}
		stdout, stderr, err := executeConnectedMetricsOffloadRun(t, baseJobYAML, nil, ws, readyCluster, 1, 1)
		if err != nil {
			t.Fatalf("unexpected error: %v\nstderr:\n%s", err, stderr)
		}
		if strings.Contains(stdout, "name: metrics-offload") || strings.Contains(stdout, "22222222-2222-2222-2222-222222222222") {
			t.Fatalf("must not inherit clientId or render offload without workloadIdentity:\n%s", stdout)
		}
		if !strings.Contains(stderr, "missing workloadIdentity") {
			t.Fatalf("expected missing workloadIdentity warning, got stderr:\n%s", stderr)
		}
	})

	t.Run("service account override blocks workspace clientId inheritance and warns when omitted", func(t *testing.T) {
		ws := metricsOffloadTestWorkspace()
		ws.Spec.Defaults.MetricsOffload = &tauworkspace.WorkspaceMetricsOffloadOverride{
			ADXClientID: "22222222-2222-2222-2222-222222222222",
		}
		stdout, stderr, err := executeConnectedMetricsOffloadRun(
			t,
			baseJobYAML,
			[]string{"--service-account", "custom-sa"},
			ws,
			readyCluster,
			1,
			1,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v\nstderr:\n%s", err, stderr)
		}
		if strings.Contains(stdout, "name: metrics-offload") ||
			strings.Contains(stdout, "11111111-1111-1111-1111-111111111111") ||
			strings.Contains(stdout, "22222222-2222-2222-2222-222222222222") {
			t.Fatalf("must not inherit workspace clientId on service account mismatch:\n%s", stdout)
		}
		if !strings.Contains(stderr, `--service-account "custom-sa" does not match`) {
			t.Fatalf("expected service account mismatch warning, got stderr:\n%s", stderr)
		}
	})

	t.Run("explicit enabled true fails closed on service account mismatch without explicit clientId", func(t *testing.T) {
		yaml := strings.Replace(baseJobYAML, "experiment:\n", "  offload:\n    enabled: true\nexperiment:\n", 1)
		ws := metricsOffloadTestWorkspace()
		ws.Spec.Defaults.MetricsOffload = &tauworkspace.WorkspaceMetricsOffloadOverride{
			ADXClientID: "22222222-2222-2222-2222-222222222222",
		}
		_, _, err := executeConnectedMetricsOffloadRun(
			t,
			yaml,
			[]string{"--service-account", "custom-sa"},
			ws,
			readyCluster,
			1,
			1,
		)
		if err == nil || !strings.Contains(err.Error(), `--service-account "custom-sa" does not match`) {
			t.Fatalf("expected fail-closed service account mismatch error, got %v", err)
		}
	})

	t.Run("explicit enabled true succeeds on service account mismatch with explicit clientId", func(t *testing.T) {
		yaml := strings.Replace(
			baseJobYAML,
			"experiment:\n",
			"  offload:\n    enabled: true\n    adx_client_id: 99999999-9999-9999-9999-999999999999\nexperiment:\n",
			1,
		)
		stdout, stderr, err := executeConnectedMetricsOffloadRun(
			t,
			yaml,
			[]string{"--service-account", "custom-sa"},
			metricsOffloadTestWorkspace(),
			readyCluster,
			1,
			1,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v\nstderr:\n%s", err, stderr)
		}
		if !strings.Contains(stdout, "99999999-9999-9999-9999-999999999999") ||
			!strings.Contains(stdout, "serviceAccountName: custom-sa") {
			t.Fatalf("expected explicit clientId with custom-sa:\n%s", stdout)
		}
	})

	t.Run("explicit enabled true inherits cluster defaults and fails closed on missing required field", func(t *testing.T) {
		yaml := strings.Replace(baseJobYAML, "experiment:\n", "  offload:\n    enabled: true\nexperiment:\n", 1)
		incompleteCluster := &tauworkspace.TauMetricsOffloadDefaults{
			Enabled:       true,
			Image:         "mcr.microsoft.com/taugrid/collector:0.6.0",
			ADXClusterURI: "https://cluster.kusto.windows.net",
		}
		_, _, err := executeConnectedMetricsOffloadRun(t, yaml, nil, metricsOffloadTestWorkspace(), incompleteCluster, 1, 1)
		if err == nil || !strings.Contains(err.Error(), "ADX database is required") {
			t.Fatalf("expected fail-closed missing ADX database error, got %v", err)
		}
	})

	t.Run("multi-node job warns and does not auto-enable", func(t *testing.T) {
		yaml := `name: multi-node
engine: job
entrypoint: train.py
runtime:
  image: mcr.microsoft.com/azurelinux/base/python:3.12
compute:
  gpus: 1
storage:
  data_pvc: research-pvc
execution:
  launcher: torchrun
  nodes: 2
metrics:
  history: [metrics.jsonl]
experiment:
  project: pretraining
  name: modernbert
`
		stdout, stderr, err := executeConnectedMetricsOffloadRun(t, yaml, nil, metricsOffloadTestWorkspace(), readyCluster, 1, 2)
		if err != nil {
			t.Fatalf("unexpected error: %v\nstderr:\n%s", err, stderr)
		}
		if strings.Contains(stdout, "name: metrics-offload") {
			t.Fatalf("multi-node Job must not auto-enable metrics-offload:\n%s", stdout)
		}
		if !strings.Contains(stderr, "multi-node Indexed Jobs") {
			t.Fatalf("expected multi-node warning, got stderr:\n%s", stderr)
		}
	})

	t.Run("missing experiment metadata warns and does not auto-enable", func(t *testing.T) {
		yaml := `name: no-exp
engine: job
entrypoint: train.sh
runtime:
  image: mcr.microsoft.com/azurelinux/base/python:3.12
compute:
  gpus: 1
storage:
  data_pvc: research-pvc
metrics:
  history: [metrics.jsonl]
`
		stdout, stderr, err := executeConnectedMetricsOffloadRun(t, yaml, nil, metricsOffloadTestWorkspace(), readyCluster, 1, 1)
		if err != nil {
			t.Fatalf("unexpected error: %v\nstderr:\n%s", err, stderr)
		}
		if strings.Contains(stdout, "name: metrics-offload") {
			t.Fatalf("must not auto-enable without experiment metadata:\n%s", stdout)
		}
		if !strings.Contains(stderr, "experiment.project is required") {
			t.Fatalf("expected experiment.project warning, got stderr:\n%s", stderr)
		}
	})

	t.Run("missing writable PVC warns and does not auto-enable", func(t *testing.T) {
		yaml := `name: no-pvc
engine: job
entrypoint: train.sh
runtime:
  image: mcr.microsoft.com/azurelinux/base/python:3.12
compute:
  gpus: 1
metrics:
  history: [metrics.jsonl]
experiment:
  project: pretraining
  name: modernbert
`
		stdout, stderr, err := executeConnectedMetricsOffloadRun(t, yaml, nil, metricsOffloadTestWorkspace(), readyCluster, 1, 1)
		if err != nil {
			t.Fatalf("unexpected error: %v\nstderr:\n%s", err, stderr)
		}
		if strings.Contains(stdout, "name: metrics-offload") {
			t.Fatalf("must not auto-enable without writable PVC:\n%s", stdout)
		}
		if !strings.Contains(stderr, "writable PVC mounted under /data") {
			t.Fatalf("expected writable PVC warning, got stderr:\n%s", stderr)
		}
	})
}

func TestRunCapacityJobInheritsClusterMetricsOffloadDefaults(t *testing.T) {
	clearMetricsOffloadEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "train.sh"), []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "tau.yaml")
	if err := os.WriteFile(configPath, []byte(`name: cap-job
engine: job
entrypoint: train.sh
runtime:
  image: mcr.microsoft.com/azurelinux/base/core:3.0
compute:
  gpus: 1
  cpu_request: "1"
  memory_request: 1Gi
storage:
  data_pvc: research-pvc
metrics:
  history: [metrics.jsonl]
experiment:
  project: pretraining
  name: modernbert
`), 0o644); err != nil {
		t.Fatal(err)
	}

	originalFetcher, originalClient := fetchRunWorkspace, newClusterProfileClient
	t.Cleanup(func() { fetchRunWorkspace, newClusterProfileClient = originalFetcher, originalClient })

	ws := metricsOffloadTestWorkspace()
	ws.Metadata.Name = "research"
	ws.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "research"}
	ws.Spec.Target.Namespace, ws.Status.Target.ResolvedNamespace = "research", "research"
	cq := managedWorkspaceClusterQueueName("research")
	ws.Spec.Queue, ws.Status.Queue.LocalQueue, ws.Status.Queue.ClusterQueue = cq, cq, cq

	fetchRunWorkspace = func(_ *cobra.Command, _, _, _ string) (tauworkspace.Workspace, error) {
		return ws, nil
	}
	client, cluster := capacityClusterProfileClient(t, false)
	cluster.Object["spec"].(map[string]any)["workspaceDefaults"] = map[string]any{
		"metricsOffload": map[string]any{
			"enabled":       true,
			"image":         "mcr.microsoft.com/taugrid/collector:0.6.0",
			"adxClusterURI": "https://cluster.kusto.windows.net",
			"adxDatabase":   "TauGrid",
		},
	}
	if _, err := client.Resource(profile.TauClusterGVR).Update(context.Background(), cluster, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	newClusterProfileClient = func(string) (dynamic.Interface, error) { return client, nil }

	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace: "research", ContextName: "test-context", Namespace: "research", Queue: cq,
	}}
	cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer { return ensurer })
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--config", configPath, "--dry-run=client"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("capacity job run: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "name: metrics-offload") ||
		!strings.Contains(stdout.String(), "11111111-1111-1111-1111-111111111111") {
		t.Fatalf("capacity job did not auto-enable metrics offload:\n%s", stdout.String())
	}
}

func TestOfflineSnapshotDryRunWorksWithMetricsHistory(t *testing.T) {
	clearMetricsOffloadEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "train.sh"), []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := metricsOffloadTestProfile("offline-ns", "jobqueue", 1, 1)
	p.Conditions = []metav1.Condition{{
		Type:               profile.ConditionReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: 3,
		Reason:             "Ready",
	}}
	hash, err := profile.ProfileSetHash([]profile.ResolvedWorkloadProfile{p})
	if err != nil {
		t.Fatal(err)
	}
	snapshotBytes, err := json.Marshal(profile.ProfileSetSnapshot{
		APIVersion:           profile.ProfileSnapshotAPIVersion,
		Kind:                 profile.ProfileSnapshotKind,
		TauClusterGeneration: 3,
		ProfileSetHash:       hash,
		Profiles:             []profile.ResolvedWorkloadProfile{p},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "snapshot.json"), snapshotBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	for name, offloadBlock := range map[string]string{
		"omitted":        "",
		"explicit false": "  offload:\n    enabled: false\n",
	} {
		t.Run(name, func(t *testing.T) {
			configPath := filepath.Join(dir, "tau.yaml")
			cfg := `name: offline-job
engine: job
entrypoint: train.sh
runtime:
  image: mcr.microsoft.com/azurelinux/base/python:3.12
compute:
  gpus: 1
policy:
  namespace: offline-ns
  team: research
  lane: training
  workload_profile_snapshot: snapshot.json
storage:
  data_pvc: offline-pvc
metrics:
  history: [metrics.jsonl]
` + offloadBlock + `experiment:
  project: pretraining
  name: modernbert
`
			if err := os.WriteFile(configPath, []byte(cfg), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer {
				return &fakeRunConnectionEnsurer{}
			})
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetArgs([]string{"--config", configPath, "--dry-run=client"})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("offline snapshot run failed: %v\nstderr:\n%s", err, stderr.String())
			}
			if !strings.Contains(stdout.String(), "kind: Job") {
				t.Fatalf("missing Job manifest:\n%s", stdout.String())
			}
			if strings.Contains(stdout.String(), "name: metrics-offload") {
				t.Fatalf("offline snapshot unexpectedly rendered metrics-offload:\n%s", stdout.String())
			}
			if name == "explicit false" && strings.Contains(stderr.String(), "warning: metrics.history") {
				t.Fatalf("explicit false emitted warning:\n%s", stderr.String())
			}
		})
	}
}

func TestResumePreservesAutoEnabledInheritedMetricsOffload(t *testing.T) {
	clearMetricsOffloadEnv(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "train.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "tau.yaml")
	if err := os.WriteFile(configPath, []byte("name: resume-auto\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ws := metricsOffloadTestWorkspace()
	clusterDefaults := &tauworkspace.TauMetricsOffloadDefaults{
		Enabled:       true,
		Image:         "mcr.microsoft.com/taugrid/collector:0.6.0",
		ADXClusterURI: "https://cluster.kusto.windows.net",
		ADXDatabase:   "TauGrid",
	}
	oneGPU := 1
	opts := defaultRunDispatchOptions()
	opts.engine = "job"
	opts.script = script
	opts.image = "mcr.microsoft.com/azurelinux/base/python:3.12"
	opts.workspace = ws.Metadata.Name
	opts.dataPVC = "research-pvc"
	opts.jobGPUs = &oneGPU
	opts.metricsHistory = []string{"metrics.jsonl"}
	opts.experiment = runExperimentMetadata{
		Project:      "pretraining",
		ExperimentID: "modernbert",
	}

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	var gotRendered string
	err := runResumeCommand(
		cmd,
		"resume-auto",
		resumeRouting{
			ConfigPath:    configPath,
			KubeContext:   "test-context",
			Namespace:     ws.Status.Target.ResolvedNamespace,
			TargetOptions: opts,
		},
		"/data/projects/research-ws/runs/resume-auto/checkpoints",
		"client",
		true,
		resumeCommandHooks{
			fetchStatus: func(context.Context, string, string, string) (status.Snapshot, error) {
				snap := failedJobSnapshot("resume-auto")
				snap.Namespace = ws.Status.Target.ResolvedNamespace
				snap.Events = []status.Event{{Reason: "Evicted"}}
				snap.Annotations = map[string]string{
					workloadmeta.AnnotationMetricsSession: "session-auto-prev",
				}
				return snap, nil
			},
			fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
				return ws, nil
			},
			resolveProfile: func(_ context.Context, o unresolvedRunOptions) (unresolvedRunOptions, error) {
				attachAuthoritativeProfileForTest(&o)
				o.clusterMetricsOffload = cloneClusterMetricsOffload(clusterDefaults)
				return o, nil
			},
			executeTarget: func(parent *cobra.Command, target resolvedRunTarget, capture string, exp runExperimentMetadata) error {
				var out bytes.Buffer
				if err := target.execute(parent.Context(), &out, &stderr, capture); err != nil {
					return err
				}
				gotRendered = out.String()
				return nil
			},
		},
	)
	if err != nil {
		t.Fatalf("runResumeCommand: %v\nstderr:\n%s", err, stderr.String())
	}
	for _, want := range []string{
		"name: metrics-offload",
		"mcr.microsoft.com/taugrid/collector:0.6.0",
		"11111111-1111-1111-1111-111111111111",
		workloadmeta.AnnotationMetricsSession + ": session-auto-prev",
	} {
		if !strings.Contains(gotRendered, want) {
			t.Fatalf("resumed Job missing %q:\n%s", want, gotRendered)
		}
	}
}

func TestRetryPreservesAutoEnabledInheritedMetricsOffload(t *testing.T) {
	clearMetricsOffloadEnv(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "train.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ws := metricsOffloadTestWorkspace()
	clusterDefaults := &tauworkspace.TauMetricsOffloadDefaults{
		Enabled:       true,
		Image:         "mcr.microsoft.com/taugrid/collector:0.6.0",
		ADXClusterURI: "https://cluster.kusto.windows.net",
		ADXDatabase:   "TauGrid",
	}

	oneGPU := 1
	initial := defaultRunDispatchOptions()
	initial.engine = "job"
	initial.script = script
	initial.image = "mcr.microsoft.com/azurelinux/base/python:3.12"
	initial.dataPVC = "research-pvc"
	initial.jobGPUs = &oneGPU
	initial.dryRun = "client"
	initial.metricsHistory = []string{"metrics.jsonl"}
	initial.experiment = runExperimentMetadata{
		Project:      "pretraining",
		ExperimentID: "modernbert",
	}
	var err error
	initial, err = applyWorkspaceDefaults(initial, ws, "retry-auto")
	if err != nil {
		t.Fatal(err)
	}
	initial.clusterMetricsOffload = cloneClusterMetricsOffload(clusterDefaults)
	attachAuthoritativeProfileForTest(&initial)

	var warning string
	initial, warning = resolveMetricsOffloadInheritance(initial, "retry-auto")
	if warning != "" || !initial.metricsOffloadEnabled {
		t.Fatalf("initial auto-enable failed: enabled=%v warning=%q", initial.metricsOffloadEnabled, warning)
	}
	initial.metricsSessionID = "session-retry-1"

	renderOnce := func(o unresolvedRunOptions) string {
		t.Helper()
		target, err := resolveRunTarget(o, "retry-auto")
		if err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		if err := target.execute(context.Background(), &out, &errBuf, "tau run --config tau.yaml"); err != nil {
			t.Fatalf("execute: %v\nstderr:\n%s", err, errBuf.String())
		}
		return out.String()
	}

	firstRendered := renderOnce(initial)
	retryDispatch := initial
	retryDispatch.env = appendRetryEnv(retryDispatch.env, "/data/projects/research-ws/runs/retry-auto/checkpoints", 1, 2, "Evicted")
	retryDispatch.artifactPublicationID = ""
	retryDispatch.submissionID = ""
	retryRendered := renderOnce(retryDispatch)

	firstArgs := renderedMetricsOffloadArgs(t, firstRendered)
	retryArgs := renderedMetricsOffloadArgs(t, retryRendered)
	if !slices.Equal(firstArgs, retryArgs) {
		t.Fatalf("retry changed inherited metrics offload args:\nfirst: %v\nretry: %v", firstArgs, retryArgs)
	}
}

func TestReportWorkspaceMetricsOffloadReadiness(t *testing.T) {
	enabledClusterJSON := `{"apiVersion":"tau.azure.com/v1alpha1","kind":"TauCluster","metadata":{"name":"cluster"},"spec":{"workspaceDefaults":{"metricsOffload":{"enabled":true,"image":"mcr.microsoft.com/taugrid/collector:0.6.0","adxClusterURI":"https://cluster.kusto.windows.net","adxDatabase":"TauGrid"}}}}`
	disabledClusterJSON := `{"apiVersion":"tau.azure.com/v1alpha1","kind":"TauCluster","metadata":{"name":"cluster"},"spec":{"workspaceDefaults":{"metricsOffload":{"enabled":false}}}}`

	t.Run("warns when workspace lacks workloadIdentity", func(t *testing.T) {
		ws := metricsOffloadTestWorkspace()
		ws.Spec.WorkloadIdentity = nil
		var out bytes.Buffer
		reportWorkspaceMetricsOffloadReadiness(context.Background(), stubPVCRunner{out: enabledClusterJSON}, &out, ws)
		if !strings.Contains(out.String(), "missing spec.workloadIdentity") {
			t.Fatalf("expected missing workloadIdentity warning, got %q", out.String())
		}
	})

	t.Run("warns when WorkloadIdentityReady is False", func(t *testing.T) {
		ws := metricsOffloadTestWorkspace()
		ws.Status.Conditions = []tauworkspace.Condition{{
			Type:    tauworkspace.ConditionWorkloadIdentityReady,
			Status:  "False",
			Reason:  "AnnotationMissing",
			Message: "service account annotation drift",
		}}
		var out bytes.Buffer
		reportWorkspaceMetricsOffloadReadiness(context.Background(), stubPVCRunner{out: enabledClusterJSON}, &out, ws)
		if !strings.Contains(out.String(), "WorkloadIdentityReady is not True") ||
			!strings.Contains(out.String(), "AnnotationMissing") {
			t.Fatalf("expected WorkloadIdentityReady False warning, got %q", out.String())
		}
	})

	t.Run("warns when WorkloadIdentityReady condition is missing", func(t *testing.T) {
		ws := metricsOffloadTestWorkspace()
		ws.Status.Conditions = nil
		var out bytes.Buffer
		reportWorkspaceMetricsOffloadReadiness(context.Background(), stubPVCRunner{out: enabledClusterJSON}, &out, ws)
		if !strings.Contains(out.String(), "WorkloadIdentityReady is not True (condition is missing)") {
			t.Fatalf("expected missing condition warning, got %q", out.String())
		}
	})

	t.Run("silent when WorkloadIdentityReady is True", func(t *testing.T) {
		ws := metricsOffloadTestWorkspace()
		var out bytes.Buffer
		reportWorkspaceMetricsOffloadReadiness(context.Background(), stubPVCRunner{out: enabledClusterJSON}, &out, ws)
		if out.String() != "" {
			t.Fatalf("expected no warning when ready, got %q", out.String())
		}
	})

	t.Run("silent when cluster metricsOffload is disabled", func(t *testing.T) {
		ws := metricsOffloadTestWorkspace()
		ws.Spec.WorkloadIdentity = nil
		var out bytes.Buffer
		reportWorkspaceMetricsOffloadReadiness(context.Background(), stubPVCRunner{out: disabledClusterJSON}, &out, ws)
		if out.String() != "" {
			t.Fatalf("expected no warning when cluster defaults disabled, got %q", out.String())
		}
	})

	t.Run("silent when workspace explicitly disables metricsOffload defaults", func(t *testing.T) {
		ws := metricsOffloadTestWorkspace()
		ws.Spec.WorkloadIdentity = nil
		ws.Spec.Defaults.MetricsOffload = &tauworkspace.WorkspaceMetricsOffloadOverride{Enabled: boolPtr(false)}
		var out bytes.Buffer
		reportWorkspaceMetricsOffloadReadiness(context.Background(), stubPVCRunner{out: enabledClusterJSON}, &out, ws)
		if out.String() != "" {
			t.Fatalf("expected no warning when workspace disables defaults, got %q", out.String())
		}
	})

	t.Run("silent on cluster lookup failure", func(t *testing.T) {
		ws := metricsOffloadTestWorkspace()
		ws.Spec.WorkloadIdentity = nil
		var out bytes.Buffer
		reportWorkspaceMetricsOffloadReadiness(context.Background(), stubPVCRunner{err: errors.New("forbidden")}, &out, ws)
		if out.String() != "" {
			t.Fatalf("expected no output on cluster lookup error, got %q", out.String())
		}
	})
}
