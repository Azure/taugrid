// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/Azure/taugrid/cli/internal/jobrender"
	"github.com/Azure/taugrid/cli/internal/metricsoffload"
	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/core/runconfig"
	"github.com/Azure/taugrid/core/workloadmeta"
	"gopkg.in/yaml.v3"
)

func TestResolveRunTargetUsesTypedJobExecutor(t *testing.T) {
	zeroGPUs := 0
	options := defaultRunDispatchOptions()
	options.engine = "job"
	options.profileName = "tau-cpu-smoke"
	options.script = "train.sh"
	options.image = "busybox:1.36"
	options.jobGPUs = &zeroGPUs
	options.env = []string{"FOO=bar"}
	options.serviceAccountName = "tau-workload"

	target, err := resolveRunTarget(options, "typed-job")
	if err != nil {
		t.Fatal(err)
	}

	job := resolvedJobRequestForTest(target)
	if job == nil {
		t.Fatalf("Job run did not resolve to the typed Job executor: %#v", target)
	}
	if job.Name != "typed-job" ||
		job.Options.script != "train.sh" ||
		job.Options.image != "busybox:1.36" ||
		job.Options.serviceAccountName != "tau-workload" {
		t.Fatalf("typed Job request lost config fields: %#v", job)
	}
}

func TestResolveDirectJobGPUCountRejectsShapeConflict(t *testing.T) {
	one := 1
	if _, err := resolveDirectJobGPUCount(&one, "8x"); err == nil || !strings.Contains(err.Error(), "compute.gpus=1 conflicts") {
		t.Fatalf("expected explicit GPU and shape conflict, got %v", err)
	}
}

func TestResolveDirectJobGPUCountUsesPolicyShape(t *testing.T) {
	got, err := resolveDirectJobGPUCount(nil, "1xgpu")
	if err != nil {
		t.Fatal(err)
	}
	if got != 1 {
		t.Fatalf("policy shape GPU count = %d, want 1", got)
	}
}

func TestNewRunJobRequestIsolatesFreshMetricsSessionsAndPreservesRetry(t *testing.T) {
	options := defaultRunDispatchOptions()
	options.metricsOffloadEnabled = true

	first, err := newRunJobRequest(options, "reused-name")
	if err != nil {
		t.Fatal(err)
	}

	second, err := newRunJobRequest(options, "reused-name")
	if err != nil {
		t.Fatal(err)
	}
	if first.Options.metricsSessionID == "" || second.Options.metricsSessionID == "" {
		t.Fatalf("fresh requests did not get metrics session IDs: first=%q second=%q", first.Options.metricsSessionID, second.Options.metricsSessionID)
	}
	if first.Options.metricsSessionID == second.Options.metricsSessionID {
		t.Fatalf("fresh requests reused metrics session %q", first.Options.metricsSessionID)
	}

	retryOptions := options
	retryOptions.metricsSessionID = first.Options.metricsSessionID
	retry, err := newRunJobRequest(retryOptions, "reused-name")
	if err != nil {
		t.Fatal(err)
	}
	if retry.Options.metricsSessionID != first.Options.metricsSessionID {
		t.Fatalf("retry session = %q, want %q", retry.Options.metricsSessionID, first.Options.metricsSessionID)
	}
}

func TestNewRunJobRequestIsolatesArtifactPublicationGenerations(t *testing.T) {
	options := defaultRunDispatchOptions()
	options.outputPublish = "staged"
	first, err := newRunJobRequest(options, "reused-name")
	if err != nil {
		t.Fatal(err)
	}
	second, err := newRunJobRequest(options, "reused-name")
	if err != nil {
		t.Fatal(err)
	}
	if first.Options.artifactPublicationID == "" || first.Options.artifactPublicationID == second.Options.artifactPublicationID {
		t.Fatalf("fresh artifact publication IDs = %q and %q", first.Options.artifactPublicationID, second.Options.artifactPublicationID)
	}
	retryOptions := options
	retryOptions.artifactPublicationID = first.Options.artifactPublicationID
	retry, err := newRunJobRequest(retryOptions, "reused-name")
	if err != nil {
		t.Fatal(err)
	}
	if retry.Options.artifactPublicationID != first.Options.artifactPublicationID {
		t.Fatalf("retry publication ID = %q, want %q", retry.Options.artifactPublicationID, first.Options.artifactPublicationID)
	}
}

func TestResolveDirectJobMetricsOffloadReusesStableSessionAcrossRetry(t *testing.T) {
	t.Setenv("TAU_METRICS_OFFLOAD_IMAGE", "registry.example.com/taugrid/collector:v0.6.0")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLUSTER_URI", "https://example.kusto.windows.net")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_DATABASE", "TauGrid")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLIENT_ID", "00000000-0000-0000-0000-000000000001")
	o := defaultRunDispatchOptions()
	o.workspace = "research-workspace"
	o.metricsSessionID = "session-a"
	o.metricsHistory = []string{"metrics-history-attempt-*/*.jsonl", "/data/shared/eval.jsonl"}
	o.experiment = runExperimentMetadata{
		Project:      "pretraining",
		ExperimentID: "modernbert-bounded",
		RunGroupID:   "fwe100",
		Tags: map[string]string{
			"dataset":       "fineweb-edu",
			"tau_workspace": "researcher-override",
			"tau_namespace": "researcher-override",
			"tau_cluster":   "researcher-override",
		},
	}
	o.env = []string{"TAU_RETRY_ATTEMPT=1"}
	firstAttempt, err := resolveMetricsOffload(
		o,
		"modernbert-bounded",
		"research-workspace",
		"sample-gpu-cluster",
		"/data/research-workspace/modernbert-bounded",
		true,
		map[string]string{workloadmeta.AnnotationResultPVC: "research-workspace"},
	)
	if err != nil {
		t.Fatalf("resolveMetricsOffload: %v", err)
	}
	o.env = []string{"TAU_RETRY_ATTEMPT=2"}
	runtime, err := resolveMetricsOffload(
		o,
		"modernbert-bounded",
		"research-workspace",
		"sample-gpu-cluster",
		"/data/research-workspace/modernbert-bounded",
		true,
		map[string]string{workloadmeta.AnnotationResultPVC: "research-workspace"},
	)
	if err != nil {
		t.Fatalf("resolveMetricsOffload retry: %v", err)
	}
	if runtime.Experiment != "modernbert-bounded" {
		t.Fatalf("experiment = %q, want modernbert-bounded", runtime.Experiment)
	}
	if got, want := runtime.History[0], "/data/research-workspace/modernbert-bounded/metrics-history-attempt-*/*.jsonl"; got != want {
		t.Fatalf("relative history = %q, want %q", got, want)
	}
	for key, want := range map[string]string{
		"tau_workspace": "research-workspace",
		"tau_namespace": "research-workspace",
		"tau_cluster":   "sample-gpu-cluster",
		"dataset":       "fineweb-edu",
	} {
		if got := runtime.Tags[key]; got != want {
			t.Fatalf("tag %s = %q, want %q; tags=%v", key, got, want, runtime.Tags)
		}
	}
	if _, ok := runtime.Tags["tau_retry_attempt"]; ok {
		t.Fatalf("retry-specific tag leaked into stable collector identity: %v", runtime.Tags)
	}
	if len(runtime.Tags) != len(firstAttempt.Tags) {
		t.Fatalf("retry changed collector tags: attempt 1 %v attempt 2 %v", firstAttempt.Tags, runtime.Tags)
	}
	for key, want := range firstAttempt.Tags {
		if got := runtime.Tags[key]; got != want {
			t.Fatalf("retry changed collector tag %s: attempt 1 %q attempt 2 %q", key, want, got)
		}
	}
	if runtime.Store != firstAttempt.Store || runtime.Out != firstAttempt.Out {
		t.Fatalf(
			"retry changed persisted session paths: attempt 1 store=%q out=%q, attempt 2 store=%q out=%q",
			firstAttempt.Store,
			firstAttempt.Out,
			runtime.Store,
			runtime.Out,
		)
	}
	firstArgs := fmt.Sprint(metricsoffload.BuildContainer(firstAttempt, nil)["args"])
	retryArgs := fmt.Sprint(metricsoffload.BuildContainer(runtime, nil)["args"])
	if retryArgs != firstArgs {
		t.Fatalf("retry changed collector configuration for reused session:\nattempt 1: %s\nattempt 2: %s", firstArgs, retryArgs)
	}
	if runtime.ArtifactURI != "/data/research-workspace/modernbert-bounded" {
		t.Fatalf("artifact URI = %q", runtime.ArtifactURI)
	}
	if runtime.CompletionFile != "/var/run/tau/metrics-completion.json" {
		t.Fatalf("completion file = %q", runtime.CompletionFile)
	}
	wantStore := "/var/run/tau/metrics/session-a/expstore"
	wantOut := "/data/research-workspace/modernbert-bounded/.tau/metrics/session-a/offload"
	if runtime.Store != wantStore || runtime.Out != wantOut {
		t.Fatalf("session state paths = store %q out %q, want store %q out %q", runtime.Store, runtime.Out, wantStore, wantOut)
	}

	t.Setenv("TAU_METRICS_OFFLOAD_OUT", "/var/run/tau/metrics-offload")
	runtime, err = resolveMetricsOffload(
		o,
		"modernbert-bounded",
		"research-workspace",
		"sample-gpu-cluster",
		"/data/research-workspace/modernbert-bounded",
		true,
		map[string]string{workloadmeta.AnnotationResultPVC: "research-workspace"},
	)
	if err != nil {
		t.Fatalf("resolveMetricsOffload with runtime out: %v", err)
	}
	if got, want := runtime.Out, "/var/run/tau/metrics-offload"; got != want {
		t.Fatalf("runtime out = %q, want %q", got, want)
	}
	if !runtime.BaselineExistingHistory || runtime.ReadyFile != "/var/run/tau/metrics-ready" {
		t.Fatalf("fresh history gate = baseline %v ready %q", runtime.BaselineExistingHistory, runtime.ReadyFile)
	}
	if runtime.DoneFile != "/var/run/tau/metrics-done" || runtime.DoneTimeout != 30*time.Minute+33*time.Second {
		t.Fatalf("terminal publication gate = done %q timeout %s", runtime.DoneFile, runtime.DoneTimeout)
	}
}

func TestResolveDirectJobMetricsOffloadConfigAndEnvPrecedence(t *testing.T) {
	t.Setenv("TAU_METRICS_OFFLOAD_IMAGE", "")
	t.Setenv("TAU_METRICS_OFFLOAD_OUT", "")
	o := defaultRunDispatchOptions()
	o.workspace = "research-workspace"
	o.metricsSessionID = "session-config"
	o.metricsHistory = []string{"metrics-history-attempt-*/*.jsonl"}
	o.metricsOffloadImage = "registry.example.com/taugrid-collector:config"
	o.metricsOffloadOut = "/var/run/tau/config-spool"
	o.metricsOffloadADXClusterURI = "https://config.kusto.windows.net"
	o.metricsOffloadADXDatabase = "ConfigMetrics"
	o.metricsOffloadADXClientID = "00000000-0000-0000-0000-000000000001"
	o.experiment = runExperimentMetadata{
		Project:      "pretraining",
		ExperimentID: "modernbert-bounded",
	}
	resolve := func() metricsoffload.Runtime {
		t.Helper()
		runtime, err := resolveMetricsOffload(
			o,
			"modernbert-bounded",
			"research-workspace",
			"sample-gpu-cluster",
			"/data/research-workspace/modernbert-bounded",
			true,
			map[string]string{workloadmeta.AnnotationResultPVC: "research-workspace"},
		)
		if err != nil {
			t.Fatalf("resolveMetricsOffload: %v", err)
		}
		return runtime
	}

	runtime := resolve()
	if got, want := runtime.Runtime, metricsoffload.RuntimeCollectorV1; got != want {
		t.Fatalf("default runtime = %q, want %q", got, want)
	}
	if got, want := runtime.Image, "registry.example.com/taugrid-collector:config"; got != want {
		t.Fatalf("config image = %q, want %q", got, want)
	}
	if got, want := runtime.Out, "/var/run/tau/config-spool"; got != want {
		t.Fatalf("config out = %q, want %q", got, want)
	}

	t.Setenv("TAU_METRICS_OFFLOAD_IMAGE", "registry.example.com/taugrid-collector:platform")
	t.Setenv("TAU_METRICS_OFFLOAD_RUNTIME", metricsoffload.RuntimeCollectorV1)
	t.Setenv("TAU_METRICS_OFFLOAD_OUT", "/var/run/tau/platform-spool")
	t.Setenv("TAU_METRICS_OFFLOAD_DELIVERY_MODE", metricsoffload.DeliveryADXRequired)
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLUSTER_URI", "https://example.kusto.windows.net")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_DATABASE", "Metrics")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLIENT_ID", "00000000-0000-0000-0000-000000000001")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_MAX_ATTEMPTS", "4")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_RETRY_BACKOFF", "2s")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_FINAL_STATUS_TIMEOUT", "5m")
	runtime = resolve()
	if got, want := runtime.Runtime, metricsoffload.RuntimeCollectorV1; got != want {
		t.Fatalf("platform runtime override = %q, want %q", got, want)
	}
	if got, want := runtime.Image, "registry.example.com/taugrid-collector:platform"; got != want {
		t.Fatalf("platform image override = %q, want %q", got, want)
	}
	if got, want := runtime.Out, "/var/run/tau/platform-spool"; got != want {
		t.Fatalf("platform out override = %q, want %q", got, want)
	}
	if runtime.DeliveryMode != metricsoffload.DeliveryADXRequired ||
		runtime.ADXClusterURI != "https://example.kusto.windows.net" ||
		runtime.ADXDatabase != "Metrics" ||
		runtime.ADXClientID != "00000000-0000-0000-0000-000000000001" ||
		runtime.ADXMaxAttempts != 4 ||
		runtime.ADXRetryBackoff != 2*time.Second ||
		runtime.ADXFinalStatusTimeout != 5*time.Minute {
		t.Fatalf("platform typed ADX override = %+v", runtime)
	}
	wantTimeout, err := metricsoffload.TerminalDrainTimeout(4, 2*time.Second, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.ReadyTimeout != wantTimeout || runtime.DoneTimeout != wantTimeout {
		t.Fatalf("startup/done timeouts = %s/%s, want shared delivery budget %s", runtime.ReadyTimeout, runtime.DoneTimeout, wantTimeout)
	}
}

func TestResolveDirectJobMetricsOffloadRejectsUnknownRuntimeOverride(t *testing.T) {
	t.Setenv("TAU_METRICS_OFFLOAD_RUNTIME", "future-v2")
	o := defaultRunDispatchOptions()
	o.workspace = "research-workspace"
	o.metricsSessionID = "session-runtime"
	o.metricsHistory = []string{"metrics.jsonl"}
	o.metricsOffloadImage = "registry.example.com/taugrid-portal:config"
	o.experiment = runExperimentMetadata{
		Project:      "pretraining",
		ExperimentID: "modernbert-bounded",
	}
	_, err := resolveMetricsOffload(
		o,
		"modernbert-bounded",
		"research-workspace",
		"sample-gpu-cluster",
		"/data/research-workspace/modernbert-bounded",
		true,
		map[string]string{workloadmeta.AnnotationResultPVC: "research-workspace"},
	)
	if err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("unknown runtime override error = %v", err)
	}
}

func TestResolveDirectJobMetricsOffloadRejectsReadOnlyOutput(t *testing.T) {
	t.Setenv("TAU_METRICS_OFFLOAD_IMAGE", "registry.example.com/taugrid/collector:v0.6.0")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLUSTER_URI", "https://example.kusto.windows.net")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_DATABASE", "TauGrid")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLIENT_ID", "00000000-0000-0000-0000-000000000001")
	o := defaultRunDispatchOptions()
	o.workspace = "research-workspace"
	o.metricsSessionID = "session-read-only"
	o.metricsHistory = []string{"metrics-history.jsonl"}
	o.experiment = runExperimentMetadata{
		Project:      "pretraining",
		ExperimentID: "modernbert-bounded",
	}

	_, err := resolveMetricsOffload(
		o,
		"modernbert-bounded",
		"research-workspace",
		"sample-gpu-cluster",
		"/data/research-workspace/modernbert-bounded",
		false,
		map[string]string{workloadmeta.AnnotationResultPVC: "research-workspace"},
	)
	if err == nil || !strings.Contains(err.Error(), "writable PVC") {
		t.Fatalf("expected read-only output rejection, got %v", err)
	}
}

func TestExecuteRunJobRendersOptInMetricsProducer(t *testing.T) {
	t.Setenv("TAU_METRICS_OFFLOAD_IMAGE", "registry.example.com/taugrid/collector:v0.6.0")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLUSTER_URI", "https://example.kusto.windows.net")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_DATABASE", "TauGrid")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLIENT_ID", "00000000-0000-0000-0000-000000000001")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_MAX_ATTEMPTS", "2")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_RETRY_BACKOFF", "1s")
	t.Setenv("TAU_METRICS_OFFLOAD_ADX_FINAL_STATUS_TIMEOUT", "1m")
	script := filepath.Join(t.TempDir(), "train.sh")
	if err := os.WriteFile(script, []byte("#!/usr/bin/env bash\nset -eu\nchunk_dir=\"$TAU_OUTPUT_DIR/metrics-history-attempt-0\"\nmkdir -p \"$chunk_dir\"\nprintf '{\"step\":1,\"loss\":1.0}\\n' > \"$chunk_dir/chunk-000001.jsonl.tmp\"\nmv \"$chunk_dir/chunk-000001.jsonl.tmp\" \"$chunk_dir/chunk-000001.jsonl\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	o := defaultRunDispatchOptions()
	o.engine = "job"
	o.profileName = "tau-cpu-smoke"
	o.namespace = "research-workspace"
	o.queue = "jobqueue"
	o.image = "mcr.microsoft.com/azurelinux/base/python:3.12"
	o.script = script
	o.dataPVC = "research-workspace"
	o.output = "/data/research-workspace/modernbert-bounded"
	o.outputPublish = "staged"
	o.artifactPublicationID = "publication-render"
	o.workspace = "research-workspace"
	o.metricsSessionID = "session-render"
	o.metricsOffloadEnabled = true
	o.metricsHistory = []string{"metrics-history-attempt-*/*.jsonl"}
	o.checkpointPath = "/data/research-workspace/modernbert-bounded/checkpoints"
	o.experiment = runExperimentMetadata{
		Workspace:    "research-workspace",
		Project:      "pretraining",
		ExperimentID: "modernbert-bounded",
		RunGroupID:   "fwe100",
	}
	o.dryRun = "client"
	attachAuthoritativeProfileForTest(&o)
	render := func(options runDispatchOptions, captureCommand string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		ctx := withRunExperimentMetadata(context.Background(), options.experiment)
		err := executeRunJob(ctx, &stdout, &stderr, &runJobRequest{
			Name:    "modernbert-bounded",
			Options: resolveRunJobOptions(options),
		}, captureCommand)
		if err != nil {
			t.Fatalf("executeRunJob: %v\nstderr:\n%s", err, stderr.String())
		}
		return stdout.String()
	}
	rendered := render(o, "tau run --config tau.yaml")
	for _, want := range []string{
		"name: metrics-offload",
		"registry.example.com/taugrid/collector:v0.6.0",
		workloadmeta.AnnotationExperimentSource + ": stellar",
		workloadmeta.AnnotationStellarExperimentID + ": modernbert-bounded",
		"--experiment",
		"modernbert-bounded",
		"tau_workspace=research-workspace",
		"tau_namespace=research-workspace",
		"/data/research-workspace/modernbert-bounded/metrics-history-attempt-*/*.jsonl",
		"/var/run/tau/metrics/session-render/expstore",
		workloadmeta.AnnotationMetricsSession + ": session-render",
		"baseline-existing-history",
		"/var/run/tau/metrics-ready",
		"/var/run/tau/metrics-completion.json",
		"/var/run/tau/metrics-done",
		"--done-file",
		"status-artifact-uri",
		"TAU_OUTPUT_STAGING_DIR",
		"/mnt/tau-output/modernbert-bounded",
		workloadmeta.AnnotationArtifactPublication + ": staged",
		workloadmeta.AnnotationArtifactPublicationID + ": publication-render",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered direct Job missing %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, workloadmeta.AnnotationStellarExperimentTitle) {
		t.Fatalf("rendered direct Job contains retired title annotation:\n%s", rendered)
	}
	if !strings.Contains(rendered, "tau_metrics_ready_timeout=151") {
		t.Fatalf("rendered direct Job startup deadline does not cover pending ADX replay:\n%s", rendered)
	}

	retry := o
	retry.env = appendRetryEnv(retry.env, "/data/research-workspace/modernbert-bounded/checkpoints/attempt-1", 2, 3, "Evicted")
	retryRendered := render(retry, "tau run --config tau.yaml (retry 2/3)")
	resume := o
	resume.env = append(resume.env, "TAU_RESUME_FROM=/data/research-workspace/modernbert-bounded/checkpoints/manual")
	resumeRendered := render(resume, "tau run resume modernbert-bounded --config tau.yaml")
	wantArgs := renderedMetricsOffloadArgs(t, rendered)
	for name, candidate := range map[string]string{"retry": retryRendered, "resume": resumeRendered} {
		if got := renderedMetricsOffloadArgs(t, candidate); !slices.Equal(got, wantArgs) {
			t.Fatalf("final Job collector args changed on %s:\ninitial: %v\n%s: %v", name, wantArgs, name, got)
		}
		if !strings.Contains(candidate, "tau_metrics_ready_timeout=151") {
			t.Fatalf("final Job %s startup deadline does not cover pending ADX replay:\n%s", name, candidate)
		}
	}
}

func renderedMetricsOffloadArgs(t *testing.T, rendered string) []string {
	t.Helper()
	var object map[string]any
	if err := yaml.Unmarshal([]byte(rendered), &object); err != nil {
		t.Fatalf("decode rendered workload: %v\n%s", err, rendered)
	}
	spec := object["spec"].(map[string]any)
	var containers []any
	switch object["kind"] {
	case "Job":
		containers = spec["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
	case "RayJob":
		containers = spec["rayClusterSpec"].(map[string]any)["headGroupSpec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
	default:
		t.Fatalf("unsupported rendered workload kind %v", object["kind"])
	}
	for _, raw := range containers {
		container := raw.(map[string]any)
		if container["name"] != "metrics-offload" {
			continue
		}
		rawArgs := container["args"].([]any)
		args := make([]string, len(rawArgs))
		for i, rawArg := range rawArgs {
			args[i] = rawArg.(string)
		}
		return args
	}
	t.Fatalf("rendered workload has no metrics-offload container:\n%s", rendered)
	return nil
}

func TestRunJobDryRunPreservesTypedConfig(t *testing.T) {
	zeroGPUs := 0
	dir := t.TempDir()
	profileDir := filepath.Join(dir, "profiles")
	if err := os.Mkdir(profileDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "typed-job.yaml"), []byte(`apiVersion: tau.azure.com/v1alpha1
kind: Profile
metadata:
  name: typed-job
spec:
  queue: { localQueue: training-queue }
  resources:
    requests: { cpu: "1", memory: 1Gi }
  runtime:
    image: busybox:1.36
`), 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "train.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	options := defaultRunDispatchOptions()
	options.engine = "job"
	options.profileName = "typed-job"
	options.queue = "training-queue"
	options.jobGPUs = &zeroGPUs
	options.script = script
	options.image = "busybox:1.36"
	options.dryRun = "client"
	options.namespace = "ray"
	options.volumeSpecs = []string{"data=pvc:training-nfs"}
	options.mountSpecs = []string{"data:/workspace"}
	options.output = "/workspace/results"
	options.env = []string{"FOO=bar"}
	options.envSecrets = []string{"HF_TOKEN=hf-secret:token"}
	options.nodeSelectors = []string{"agentpool=cpu"}
	options.cpuRequest = "500m"
	options.memoryRequest = "2Gi"
	options.cpuLimit = "2"
	options.memoryLimit = "4Gi"
	options.profiler = "nsys"
	options.profileWarmup = "30s"
	options.profileDuration = "90s"
	options.serviceAccountName = "tau-workload"
	options.azureWorkloadIdentity = true
	options.disableDefaultPriorities = true
	attachAuthoritativeProfileForTest(&options)

	target, err := resolveRunTarget(options, "typed-job")
	if err != nil {
		t.Fatal(err)
	}
	parent := &cobra.Command{Use: "run"}
	parent.SetContext(context.Background())
	var stdout, stderr bytes.Buffer
	parent.SetOut(&stdout)
	parent.SetErr(&stderr)
	if err := executeRunTarget(
		parent,
		target,
		"tau run --config tau.yaml --dry-run client",
		runExperimentMetadata{Project: "typed-project", RunGroupID: "typed-experiment"},
	); err != nil {
		t.Fatalf("execute typed Job: %v\nstderr:\n%s", err, stderr.String())
	}
	rendered := stdout.String()
	for _, want := range []string{
		"kind: Job",
		"name: typed-job",
		"namespace: ray",
		"claimName: training-nfs",
		"mountPath: /workspace",
		"agentpool: cpu",
		"name: FOO",
		"value: bar",
		"secretKeyRef:",
		"name: <redacted>",
		"key: <redacted>",
		"serviceAccountName: tau-workload",
		`azure.workload.identity/use: "true"`,
		"name: TAU_OUTPUT_DIR",
		"value: /workspace/results",
		"name: TAU_PROFILE_MODE",
		"value: nsys",
		workloadmeta.AnnotationProfilerWarmup + ": 30s",
		workloadmeta.AnnotationProfilerDuration + ": 1m30s",
		workloadmeta.AnnotationTauCommand + ": tau run --config tau.yaml --dry-run client",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("typed Job dry-run missing %q:\n%s", want, rendered)
		}
	}
	for _, leaked := range []string{"hf-secret", "token"} {
		if strings.Contains(rendered, leaked) {
			t.Fatalf("typed Job dry-run leaked secret ref %q:\n%s", leaked, rendered)
		}
	}
	resources := renderedJobResources(t, rendered)
	assertResourceQuantities(t, resources, "requests", map[string]string{"cpu": "500m", "memory": "2Gi"})
	assertResourceQuantities(t, resources, "limits", map[string]string{"cpu": "2", "memory": "4Gi"})
}

func TestRunJobProfilerRequiresDurablePVC(t *testing.T) {
	zeroGPUs := 0
	dir := t.TempDir()
	profileDir := filepath.Join(dir, "profiles")
	if err := os.Mkdir(profileDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "typed-job.yaml"), []byte(`apiVersion: tau.azure.com/v1alpha1
kind: Profile
metadata:
  name: typed-job
spec:
  queue: { localQueue: training-queue }
  resources:
    requests: { cpu: "1", memory: 1Gi }
  runtime:
    image: busybox:1.36
`), 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "train.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntrue\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	options := defaultRunDispatchOptions()
	options.engine = "job"
	options.profileName = "typed-job"
	options.jobGPUs = &zeroGPUs
	options.script = script
	options.dryRun = "client"
	options.profiler = "nsys"
	attachAuthoritativeProfileForTest(&options)
	target, err := resolveRunTarget(options, "profile-no-pvc")
	if err != nil {
		t.Fatal(err)
	}
	parent := &cobra.Command{Use: "run"}
	parent.SetContext(context.Background())
	parent.SetOut(&bytes.Buffer{})
	parent.SetErr(&bytes.Buffer{})
	err = executeRunTarget(parent, target, "tau run --config tau.yaml", runExperimentMetadata{})
	if err == nil || !strings.Contains(err.Error(), "durable PVC output") {
		t.Fatalf("expected durable PVC error, got %v", err)
	}
}

func TestExecuteRunTargetWritesBackResolvedNamespace(t *testing.T) {
	script := filepath.Join(t.TempDir(), "train.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntrue\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	zeroGPUs := 0
	options := defaultRunDispatchOptions()
	options.engine = "job"
	options.profileName = "direct-job"
	options.jobGPUs = &zeroGPUs
	options.queue = "training-queue"
	options.script = script
	options.image = "busybox:1.36"
	options.dryRun = "client"
	options.namespace = ""
	options.disableDefaultPriorities = true
	attachAuthoritativeProfileForTest(&options)
	options.namespace = ""

	target, err := resolveRunTarget(options, "ns-writeback")
	if err != nil {
		t.Fatal(err)
	}
	job := resolvedJobRequestForTest(target)
	if job == nil {
		t.Fatal("expected job target")
	}
	if job.Options.namespace != "" {
		t.Fatalf("precondition: namespace should start empty, got %q", job.Options.namespace)
	}
	parent := &cobra.Command{Use: "run"}
	parent.SetContext(context.Background())
	parent.SetOut(&bytes.Buffer{})
	parent.SetErr(&bytes.Buffer{})
	if err := executeRunTarget(parent, target, "tau run", runExperimentMetadata{}); err != nil {
		t.Fatalf("executeRunTarget: %v", err)
	}
	if job.Options.namespace == "" {
		t.Fatal("namespace not written back after executeRunTarget: still empty")
	}
}

func TestExecuteRunTargetWritesBackResolvedNamespaceRayJob(t *testing.T) {
	script := filepath.Join(t.TempDir(), "train.py")
	if err := os.WriteFile(script, []byte("import ray\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	options := defaultRunDispatchOptions()
	options.engine = "rayjob"
	options.script = script
	options.image = "busybox:1.36"
	options.dryRun = "client"
	options.namespace = "demo"
	options.disableDefaultPriorities = true
	attachAuthoritativeProfileForTest(&options)

	target, err := resolveRunTarget(options, "ray-ns-writeback")
	if err != nil {
		t.Fatal(err)
	}
	rayjob := resolvedRayJobRequestForTest(target)
	if rayjob == nil {
		t.Fatal("expected ray target")
	}
	parent := &cobra.Command{Use: "run"}
	parent.SetContext(context.Background())
	parent.SetOut(&bytes.Buffer{})
	parent.SetErr(&bytes.Buffer{})
	if err := executeRunTarget(parent, target, "tau run", runExperimentMetadata{}); err != nil {
		t.Fatalf("executeRunTarget: %v", err)
	}
	if rayjob.Options.namespace != "demo" {
		t.Fatalf("RayJob target namespace not propagated: got %q, want %q", rayjob.Options.namespace, "demo")
	}
}

func TestFormatRunJobSubmission(t *testing.T) {
	out := formatRunJobSubmission("train-001", "ai-train-gpu-m", "ray", "research-admin")
	for _, want := range []string{
		"submitted train-001 (profile=ai-train-gpu-m, ns=ray)",
		"status:  tau run status train-001 -n ray --context research-admin",
		"logs:    tau logs train-001 -n ray -f --context research-admin",
		"profile: tau run status train-001 -n ray --run-profile --context research-admin",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("run output missing %q:\n%s", want, out)
		}
	}
}

func TestResolvePVCMountsWithExplicitMount(t *testing.T) {
	pvc, volumes, mounts, err := resolvePVCMounts(
		[]string{"nfs=pvc:training-nfs"},
		[]string{"nfs:/data-nfs:ro"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if pvc != "" {
		t.Fatalf("explicit mount should not use durable shortcut, got pvc=%q", pvc)
	}
	if len(volumes) != 1 || volumes[0].Name != "nfs" || volumes[0].PVC != "training-nfs" {
		t.Fatalf("bad volumes: %+v", volumes)
	}
	if len(mounts) != 1 || mounts[0].Name != "nfs" || mounts[0].MountPath != "/data-nfs" || !mounts[0].ReadOnly {
		t.Fatalf("bad mounts: %+v", mounts)
	}
}

type fakePriorityChecker map[string]bool

func (f fakePriorityChecker) Raw(_ context.Context, args []string, _ []byte) (string, error) {
	if len(args) >= 3 && args[0] == "get" {
		key := args[1] + "/" + args[2]
		if f[key] {
			return key + "\n", nil
		}
	}
	return "", fmt.Errorf("not found")
}

func TestAutoDisableMissingDefaultPriorities(t *testing.T) {
	disabled, warning := autoDisableMissingDefaultPriorities(context.Background(), fakePriorityChecker{})
	if !disabled {
		t.Fatal("missing priority classes should auto-disable defaults")
	}
	if !strings.Contains(warning, "taugrid-default") || !strings.Contains(warning, "disable_default_priorities") {
		t.Fatalf("warning should be actionable, got %q", warning)
	}
}

func TestAutoDisableDefaultPrioritiesKeepsExistingClasses(t *testing.T) {
	disabled, warning := autoDisableMissingDefaultPriorities(context.Background(), fakePriorityChecker{
		"workloadpriorityclass.kueue.x-k8s.io/taugrid-default": true,
		"priorityclass/taugrid-default":                        true,
	})
	if disabled || warning != "" {
		t.Fatalf("existing classes should keep default priorities, disabled=%v warning=%q", disabled, warning)
	}
}

func buildRunJobOutputAnnotations(name, output, pvcMount string, volumes []jobrender.Volume, mounts []jobrender.VolumeMount) (map[string]string, string, bool, error) {
	out, err := resolveOutputLocation(name, output, pvcMount, volumes, mounts)
	if err != nil {
		return nil, "", false, err
	}
	annotations, outputPath, writable := outputAnnotationsFromLocation(out.location)
	return annotations, outputPath, writable, nil
}

func TestBuildRunJobOutputAnnotationsAcceptsExplicitMountPath(t *testing.T) {
	annotations, outputDir, writable, err := buildRunJobOutputAnnotations(
		"j1",
		"/data-nfs/runs/j1",
		"",
		[]jobrender.Volume{{Name: "nfs", PVC: "training-nfs"}},
		[]jobrender.VolumeMount{{Name: "nfs", MountPath: "/data-nfs"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !writable {
		t.Fatal("expected writable output mount")
	}
	if annotations[workloadmeta.AnnotationResultPath] != "/data-nfs/runs/j1" ||
		annotations[workloadmeta.AnnotationResultPVC] != "training-nfs" ||
		outputDir != "/data-nfs/runs/j1" {
		t.Fatalf("output metadata = %#v, outputDir=%q", annotations, outputDir)
	}
}

func TestBuildRunJobOutputAnnotationsRejectsOutsidePVC(t *testing.T) {
	_, _, _, err := buildRunJobOutputAnnotations(
		"j1",
		"/elsewhere/results",
		"training-nfs",
		nil,
		nil,
	)
	if err == nil || !strings.Contains(err.Error(), "not under any mounted PVC path") {
		t.Fatalf("expected mounted PVC validation error, got %v", err)
	}
}

func TestBuildRunJobOutputAnnotationsPrefersDeepestNestedMount(t *testing.T) {
	volumes := []jobrender.Volume{
		{Name: "outer", PVC: "outer-pvc"},
		{Name: "inner", PVC: "inner-pvc"},
	}
	mounts := []jobrender.VolumeMount{
		{Name: "outer", MountPath: "/data"},
		{Name: "inner", MountPath: "/data/runs"},
	}

	annotations, outputDir, writable, err := buildRunJobOutputAnnotations("j1", "/data/runs/j1", "", volumes, mounts)
	if err != nil {
		t.Fatal(err)
	}
	if !writable || outputDir != "/data/runs/j1" || annotations[workloadmeta.AnnotationResultPVC] != "inner-pvc" {
		t.Fatalf("nested mount metadata = %#v, outputDir=%q, writable=%v; want inner-pvc", annotations, outputDir, writable)
	}

	outerAnn, _, _, err := buildRunJobOutputAnnotations("j1", "/data/other/j1", "", volumes, mounts)
	if err != nil {
		t.Fatal(err)
	}
	if outerAnn[workloadmeta.AnnotationResultPVC] != "outer-pvc" {
		t.Fatalf("outer mount metadata = %#v; want outer-pvc", outerAnn)
	}
}

func TestBuildRunJobOutputAnnotationsDefaultPathUsesLongestMatchingMount(t *testing.T) {
	volumes := []jobrender.Volume{
		{Name: "outer", PVC: "outer-pvc"},
		{Name: "inner", PVC: "inner-pvc"},
	}
	mounts := []jobrender.VolumeMount{
		{Name: "outer", MountPath: "/data"},
		{Name: "inner", MountPath: "/data/runs"},
	}

	annotations, outputDir, writable, err := buildRunJobOutputAnnotations("runs", "", "", volumes, mounts)
	if err != nil {
		t.Fatal(err)
	}
	if !writable || outputDir != "/data/runs" || annotations[workloadmeta.AnnotationResultPVC] != "inner-pvc" {
		t.Fatalf("default nested mount = %#v, outputDir=%q, writable=%v; want /data/runs on inner-pvc writable=true", annotations, outputDir, writable)
	}

	readOnlyMounts := []jobrender.VolumeMount{
		{Name: "outer", MountPath: "/data"},
		{Name: "inner", MountPath: "/data/runs", ReadOnly: true},
	}
	roAnn, roOut, roWritable, err := buildRunJobOutputAnnotations("runs", "", "", volumes, readOnlyMounts)
	if err != nil {
		t.Fatal(err)
	}
	if roWritable || roOut != "/data/runs" || roAnn[workloadmeta.AnnotationResultPVC] != "inner-pvc" {
		t.Fatalf("read-only nested default mount = %#v, outputDir=%q, writable=%v; want /data/runs on inner-pvc writable=false", roAnn, roOut, roWritable)
	}

	genAnn, genOut, genWritable, err := buildRunJobOutputAnnotations("runs/20261216t080000z-0123456789abcdef01234567", "", "", volumes, mounts)
	if err != nil {
		t.Fatal(err)
	}
	if !genWritable || genOut != "/data/runs/20261216t080000z-0123456789abcdef01234567" || genAnn[workloadmeta.AnnotationResultPVC] != "inner-pvc" {
		t.Fatalf("generated nested default mount = %#v, outputDir=%q, writable=%v; want inner-pvc", genAnn, genOut, genWritable)
	}
}

func TestBuildRunJobProfileAnnotationsUsesOutputDir(t *testing.T) {
	annotations := buildRunJobProfileAnnotations("/data-nfs/runs/vision-001", "training-nfs", jobrender.ProfileOptions{
		Mode: "nsys",
		Rank: "0",
	})
	if annotations[workloadmeta.AnnotationProfilerPath] != "/data-nfs/runs/vision-001/profile" ||
		annotations[workloadmeta.AnnotationProfilerPVC] != "training-nfs" ||
		annotations[workloadmeta.AnnotationProfilerMode] != "nsys" {
		t.Fatalf("profile annotations = %#v", annotations)
	}
}

func TestExecuteRunJobClientDryRunUsesAuthoritativeProfileRouting(t *testing.T) {
	script := filepath.Join(t.TempDir(), "train.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	o := defaultRunDispatchOptions()
	o.engine = "job"
	o.profileName = "tau-cpu-smoke"
	o.image = "mcr.microsoft.com/azurelinux/base/python:3.12"
	o.script = script
	o.cpuRequest = "100m"
	o.dryRun = "client"
	attachAuthoritativeProfileForTest(&o)
	setAuthoritativeProfileCardinalityForTest(&o, 0, 1)

	var stdout, stderr bytes.Buffer
	err := executeRunJob(context.Background(), &stdout, &stderr, &runJobRequest{
		Name:    "offline-render",
		Options: resolveRunJobOptions(o),
	}, "tau run --config tau.yaml --dry-run client")
	if err != nil {
		t.Fatalf("client dry-run with an authoritative profile: %v\nstderr:\n%s", err, stderr.String())
	}
	rendered := stdout.String()
	if !strings.Contains(rendered, "kind: Job") {
		t.Fatalf("client dry-run did not render a Job:\n%s", rendered)
	}
	if !strings.Contains(rendered, "suspend: true") {
		t.Fatalf("client dry-run lost the Kueue suspend contract:\n%s", rendered)
	}
	if !strings.Contains(rendered, "kueue.x-k8s.io/queue-name: jobqueue") {
		t.Fatalf("client dry-run did not use the authoritative profile queue:\n%s", rendered)
	}
	if !strings.Contains(rendered, "namespace: test-workspace") {
		t.Fatalf("client dry-run did not preserve the authorized namespace:\n%s", rendered)
	}
	if strings.Contains(rendered, "unresolved") {
		t.Fatalf("authoritative profile routing was replaced by a placeholder:\n%s", rendered)
	}
	if strings.Contains(stderr.String(), "resolved at submit") {
		t.Fatalf("authoritative profile routing was reported as unresolved:\n%s", stderr.String())
	}
}

func TestExecuteRunJobServerDryRunValidatesAuthoritativeQueue(t *testing.T) {
	script := filepath.Join(t.TempDir(), "train.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	o := defaultRunDispatchOptions()
	o.engine = "job"
	o.profileName = "tau-cpu-smoke"
	o.image = "mcr.microsoft.com/azurelinux/base/python:3.12"
	o.script = script
	o.cpuRequest = "100m"
	o.dryRun = "server"
	o.namespace = "team-ns"
	attachAuthoritativeProfileForTest(&o)
	setAuthoritativeProfileCardinalityForTest(&o, 0, 1)

	var stdout, stderr bytes.Buffer
	err := executeRunJob(context.Background(), &stdout, &stderr, &runJobRequest{
		Name:    "server-render",
		Options: resolveRunJobOptions(o),
	}, "tau run --config tau.yaml --dry-run server")
	if err == nil {
		t.Fatalf("server dry-run must validate the authoritative queue; got:\n%s", stdout.String())
	}
	if !strings.Contains(err.Error(), `LocalQueue "jobqueue"`) {
		t.Fatalf("server dry-run failed for the wrong reason: %v", err)
	}
	if strings.Contains(stdout.String(), clientDryRunQueuePlaceholder) || strings.Contains(stdout.String(), clientDryRunNamespacePlaceholder) {
		t.Fatalf("client dry-run placeholders leaked onto the server path:\n%s", stdout.String())
	}
}

func TestExecuteRunJobClientDryRunWithExplicitValuesDoesNotWarn(t *testing.T) {
	script := filepath.Join(t.TempDir(), "train.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	o := defaultRunDispatchOptions()
	o.engine = "job"
	o.profileName = "tau-cpu-smoke"
	o.image = "mcr.microsoft.com/azurelinux/base/python:3.12"
	o.script = script
	o.cpuRequest = "100m"
	o.dryRun = "client"
	o.namespace = "team-ns"
	o.queue = "team-queue"
	attachAuthoritativeProfileForTest(&o)
	setAuthoritativeProfileCardinalityForTest(&o, 0, 1)

	var stdout, stderr bytes.Buffer
	if err := executeRunJob(context.Background(), &stdout, &stderr, &runJobRequest{
		Name:    "explicit-render",
		Options: resolveRunJobOptions(o),
	}, "tau run --config tau.yaml --dry-run client"); err != nil {
		t.Fatalf("client dry-run with explicit values: %v\nstderr:\n%s", err, stderr.String())
	}
	rendered := stdout.String()
	if !strings.Contains(rendered, "namespace: team-ns") || !strings.Contains(rendered, "team-queue") {
		t.Fatalf("explicit queue/namespace were not honored:\n%s", rendered)
	}
	if strings.Contains(rendered, "unresolved") {
		t.Fatalf("explicit values were replaced by a placeholder:\n%s", rendered)
	}
	if strings.Contains(stderr.String(), "resolved at submit") {
		t.Fatalf("warned that the researcher's own explicit values are unresolved:\n%s", stderr.String())
	}
}

func TestClientDryRunPlaceholdersReadAsUnresolved(t *testing.T) {
	for _, placeholder := range []string{clientDryRunQueuePlaceholder, clientDryRunNamespacePlaceholder} {
		if !strings.Contains(placeholder, "unresolved") {
			t.Errorf("placeholder %q must read as unresolved, not as a plausible name", placeholder)
		}
		if !strings.HasPrefix(placeholder, "<") || !strings.HasSuffix(placeholder, ">") {
			t.Errorf("placeholder %q must be angle-bracketed so it cannot be a valid RFC 1123 name", placeholder)
		}
	}
}

func TestClientDryRunPlaceholderWarningNamesOnlySubstitutedFields(t *testing.T) {
	got := clientDryRunPlaceholderWarning("namespace")
	if strings.Contains(got, "queue") {
		t.Fatalf("warning names a field that was not substituted: %q", got)
	}
	if !strings.Contains(got, "namespace") || !strings.Contains(got, "resolved at submit") {
		t.Fatalf("warning does not explain the unresolved namespace: %q", got)
	}
}

func TestRunExpandsGenerateNameForJobAndRayJobWithWorkspaceOutput(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "train.py")
	if err := os.WriteFile(script, []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	renderOnce := func(t *testing.T, configPath string) (string, string) {
		t.Helper()
		cmd := newConnectedRunConfigTestCommand(t, []string{"run", "--config", configPath, "--dry-run=client"})
		baseFetcher := fetchRunWorkspace
		fetchRunWorkspace = func(c *cobra.Command, kubeContext, systemNamespace, name string) (tauworkspace.Workspace, error) {
			ws, err := baseFetcher(c, kubeContext, systemNamespace, name)
			if err != nil {
				return ws, err
			}
			ws.Spec.Defaults.OutputRoot = "/data/projects/ws/runs"
			return ws, nil
		}
		var out, stderr bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&stderr)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("tau run dry-run failed: %v\nstderr:\n%s", err, stderr.String())
		}
		var obj map[string]any
		if err := yaml.Unmarshal(out.Bytes(), &obj); err != nil {
			t.Fatalf("decode rendered manifest: %v\n%s", err, out.String())
		}
		meta := obj["metadata"].(map[string]any)
		annotations := meta["annotations"].(map[string]any)
		resultPath, _ := annotations[workloadmeta.AnnotationResultPath].(string)
		return meta["name"].(string), resultPath
	}

	tests := []struct {
		name     string
		cfgName  string
		engine   string
		compute  string
		expanded bool
	}{
		{
			name:     "job generateName",
			cfgName:  "puffer5-breakout-",
			engine:   "job",
			compute:  "  gpus: 0\n  cpu_request: 100m\n",
			expanded: true,
		},
		{
			name:     "rayjob generateName",
			cfgName:  "puffer5-ray-",
			engine:   "rayjob",
			compute:  "  workers: 1\n  gpus_per_worker: 0\n",
			expanded: true,
		},
		{
			name:     "job deterministic",
			cfgName:  "puffer5-breakout",
			engine:   "job",
			compute:  "  gpus: 0\n  cpu_request: 100m\n",
			expanded: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configPath := filepath.Join(dir, strings.ReplaceAll(tt.name, " ", "_")+".yaml")
			raw := fmt.Sprintf("name: %s\nengine: %s\nentrypoint: train.py\nruntime:\n  image: python:3.12\ncompute:\n%sstorage:\n  data_pvc: workspace-data\n", tt.cfgName, tt.engine, tt.compute)
			if err := os.WriteFile(configPath, []byte(raw), 0o644); err != nil {
				t.Fatal(err)
			}
			firstName, firstOutput := renderOnce(t, configPath)
			secondName, secondOutput := renderOnce(t, configPath)
			if !tt.expanded {
				if firstName != tt.cfgName || secondName != tt.cfgName {
					t.Fatalf("deterministic names = %q, %q; want %q", firstName, secondName, tt.cfgName)
				}
				wantOut := "/data/projects/ws/runs/" + tt.cfgName
				if firstOutput != wantOut {
					t.Fatalf("deterministic output = %q, want %q", firstOutput, wantOut)
				}
				return
			}
			pattern := regexp.MustCompile(`^` + regexp.QuoteMeta(tt.cfgName) + `[0-9a-f]{6}$`)
			if !pattern.MatchString(firstName) || !pattern.MatchString(secondName) {
				t.Fatalf("expanded names %q, %q do not match %s", firstName, secondName, pattern)
			}
			if firstName == secondName {
				t.Fatalf("two runs reused the same generated name %q", firstName)
			}
			firstOutPattern := regexp.MustCompile(`^/data/projects/ws/runs/` + regexp.QuoteMeta(firstName) + `/\d{8}t\d{6}z-[0-9a-f]{24}$`)
			secondOutPattern := regexp.MustCompile(`^/data/projects/ws/runs/` + regexp.QuoteMeta(secondName) + `/\d{8}t\d{6}z-[0-9a-f]{24}$`)
			if !firstOutPattern.MatchString(firstOutput) {
				t.Fatalf("first workspace output = %q, want match %s", firstOutput, firstOutPattern)
			}
			if !secondOutPattern.MatchString(secondOutput) {
				t.Fatalf("second workspace output = %q, want match %s", secondOutput, secondOutPattern)
			}
			if firstOutput == secondOutput {
				t.Fatalf("two generated runs reused the same output directory %q", firstOutput)
			}
		})
	}
}

func renderedManifestContainerEnvForTest(t *testing.T, obj map[string]any) map[string]string {
	t.Helper()
	spec := obj["spec"].(map[string]any)
	var containers []any
	if tpl, ok := spec["template"].(map[string]any); ok {
		podSpec := tpl["spec"].(map[string]any)
		containers = podSpec["containers"].([]any)
	} else if raySpec, ok := spec["rayClusterSpec"].(map[string]any); ok {
		headSpec := raySpec["headGroupSpec"].(map[string]any)
		headTpl := headSpec["template"].(map[string]any)
		podSpec := headTpl["spec"].(map[string]any)
		containers = podSpec["containers"].([]any)
	} else {
		t.Fatalf("unsupported manifest spec for env extraction: %#v", spec)
	}
	container := containers[0].(map[string]any)
	out := map[string]string{}
	for _, rawEnv := range container["env"].([]any) {
		item := rawEnv.(map[string]any)
		name, _ := item["name"].(string)
		value, _ := item["value"].(string)
		out[name] = value
	}
	return out
}

func TestRunGenerateNameCollisionGetsDistinctOutputAndNsysProfileDirs(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "train.py")
	if err := os.WriteFile(script, []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	prevExpand := expandRunGenerateName
	expandRunGenerateName = func(prefix string) (string, error) {
		return prefix + "a1b2c3", nil
	}
	t.Cleanup(func() { expandRunGenerateName = prevExpand })

	type renderedRun struct {
		name         string
		resultPath   string
		profilerPath string
		env          map[string]string
	}
	renderOnce := func(t *testing.T, configPath, outputRoot string) renderedRun {
		t.Helper()
		cmd := newConnectedRunConfigTestCommand(t, []string{"run", "--config", configPath, "--dry-run=client"})
		baseFetcher := fetchRunWorkspace
		fetchRunWorkspace = func(c *cobra.Command, kubeContext, systemNamespace, name string) (tauworkspace.Workspace, error) {
			ws, err := baseFetcher(c, kubeContext, systemNamespace, name)
			if err != nil {
				return ws, err
			}
			ws.Spec.Defaults.OutputRoot = outputRoot
			return ws, nil
		}
		var out, stderr bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&stderr)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("tau run dry-run failed: %v\nstderr:\n%s", err, stderr.String())
		}
		var obj map[string]any
		if err := yaml.Unmarshal(out.Bytes(), &obj); err != nil {
			t.Fatalf("decode rendered manifest: %v\n%s", err, out.String())
		}
		meta := obj["metadata"].(map[string]any)
		annotations := meta["annotations"].(map[string]any)
		resultPath, _ := annotations[workloadmeta.AnnotationResultPath].(string)
		profilerPath, _ := annotations[workloadmeta.AnnotationProfilerPath].(string)
		return renderedRun{
			name:         meta["name"].(string),
			resultPath:   resultPath,
			profilerPath: profilerPath,
			env:          renderedManifestContainerEnvForTest(t, obj),
		}
	}

	tests := []struct {
		name           string
		configYAML     string
		outputRoot     string
		wantPrefix     string
		expectProfiler bool
		expectExplicit string
	}{
		{
			name:           "job nsys workspace output root",
			outputRoot:     "/data/projects/ws/runs",
			wantPrefix:     "/data/projects/ws/runs/puffer5-breakout-a1b2c3/",
			expectProfiler: true,
			configYAML: `name: puffer5-breakout-
engine: job
entrypoint: train.py
runtime:
  image: python:3.12
compute:
  gpus: 1
storage:
  data_pvc: workspace-data
profiler:
  mode: nsys
`,
		},
		{
			name:           "job nsys default pvc output without workspace root",
			outputRoot:     "",
			wantPrefix:     "/data/checkpoints/workflows/puffer5-breakout-a1b2c3/",
			expectProfiler: true,
			configYAML: `name: puffer5-breakout-
engine: job
entrypoint: train.py
runtime:
  image: python:3.12
compute:
  gpus: 1
storage:
  data_pvc: workspace-data
profiler:
  mode: nsys
`,
		},
		{
			name:           "job nsys custom volume mount without workspace root",
			outputRoot:     "",
			wantPrefix:     "/mnt/out/puffer5-breakout-a1b2c3/",
			expectProfiler: true,
			configYAML: `name: puffer5-breakout-
engine: job
entrypoint: train.py
runtime:
  image: python:3.12
compute:
  gpus: 1
storage:
  volumes:
    - results=pvc:workspace-data
  mounts:
    - results:/mnt/out
profiler:
  mode: nsys
`,
		},
		{
			name:           "rayjob default pvc output without workspace root",
			outputRoot:     "",
			wantPrefix:     "/data/puffer5-breakout-a1b2c3/",
			expectProfiler: false,
			configYAML: `name: puffer5-breakout-
engine: rayjob
entrypoint: train.py
runtime:
  image: python:3.12
compute:
  workers: 1
  gpus_per_worker: 0
storage:
  data_pvc: workspace-data
`,
		},
		{
			name:           "job explicit storage.output preserved",
			outputRoot:     "/data/projects/ws/runs",
			expectProfiler: true,
			expectExplicit: "/data/projects/ws/runs/fixed-capture",
			configYAML: `name: puffer5-breakout-
engine: job
entrypoint: train.py
runtime:
  image: python:3.12
compute:
  gpus: 1
storage:
  data_pvc: workspace-data
  output: /data/projects/ws/runs/fixed-capture
profiler:
  mode: nsys
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configPath := filepath.Join(dir, strings.ReplaceAll(tt.name, " ", "_")+".yaml")
			if err := os.WriteFile(configPath, []byte(tt.configYAML), 0o644); err != nil {
				t.Fatal(err)
			}
			first := renderOnce(t, configPath, tt.outputRoot)
			second := renderOnce(t, configPath, tt.outputRoot)
			if first.name != "puffer5-breakout-a1b2c3" || second.name != "puffer5-breakout-a1b2c3" {
				t.Fatalf("names = %q, %q; want colliding puffer5-breakout-a1b2c3", first.name, second.name)
			}
			if tt.expectExplicit != "" {
				if first.resultPath != tt.expectExplicit || second.resultPath != tt.expectExplicit {
					t.Fatalf("explicit outputs = %q, %q; want %q", first.resultPath, second.resultPath, tt.expectExplicit)
				}
				if first.profilerPath != tt.expectExplicit+"/profile" {
					t.Fatalf("explicit profiler path = %q", first.profilerPath)
				}
				return
			}
			if !strings.HasPrefix(first.resultPath, tt.wantPrefix) || !strings.HasPrefix(second.resultPath, tt.wantPrefix) {
				t.Fatalf("result paths = %q, %q; want prefix %q", first.resultPath, second.resultPath, tt.wantPrefix)
			}
			if first.resultPath == second.resultPath {
				t.Fatalf("fresh runs with colliding 6-hex name reused output dir %q", first.resultPath)
			}
			if first.env["TAU_OUTPUT_DIR"] != first.resultPath || second.env["TAU_OUTPUT_DIR"] != second.resultPath {
				t.Fatalf("TAU_OUTPUT_DIR = %q, %q; want %q, %q", first.env["TAU_OUTPUT_DIR"], second.env["TAU_OUTPUT_DIR"], first.resultPath, second.resultPath)
			}
			if tt.expectProfiler {
				if first.profilerPath != first.resultPath+"/profile" || second.profilerPath != second.resultPath+"/profile" {
					t.Fatalf("profiler paths = %q, %q; want %q/profile and %q/profile", first.profilerPath, second.profilerPath, first.resultPath, second.resultPath)
				}
				if first.profilerPath == second.profilerPath {
					t.Fatalf("fresh runs reused profiler path %q", first.profilerPath)
				}
				if first.env["TAU_PROFILE_OUT_DIR"] != first.profilerPath || second.env["TAU_PROFILE_OUT_DIR"] != second.profilerPath {
					t.Fatalf("TAU_PROFILE_OUT_DIR = %q, %q", first.env["TAU_PROFILE_OUT_DIR"], second.env["TAU_PROFILE_OUT_DIR"])
				}
				if first.env["TAU_PROFILE_OUT"] == second.env["TAU_PROFILE_OUT"] {
					t.Fatalf("fresh runs collided on TAU_PROFILE_OUT %q", first.env["TAU_PROFILE_OUT"])
				}
			}
		})
	}
}

func TestRunRetryReusesExpandedGenerateName(t *testing.T) {
	expanded, err := runconfig.ExpandGenerateName("puffer5-breakout-")
	if err != nil {
		t.Fatal(err)
	}
	defaultOutName, err := runconfig.NewRunOutputDirName(expanded)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "train.py")
	if err := os.WriteFile(script, []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("job with data_pvc and nsys", func(t *testing.T) {
		oneGPU := 1
		options := defaultRunDispatchOptions()
		options.engine = "job"
		options.script = script
		options.image = "python:3.12"
		options.jobGPUs = &oneGPU
		options.dataPVC = "workspace-data"
		options.defaultOutputName = defaultOutName
		options.profiler = "nsys"
		options.dryRun = "client"
		options.namespace = "research"
		options.selectedWorkloadProfile = nil
		attachAuthoritativeProfileForTest(&options)

		initial, err := resolveRunTarget(options, expanded)
		if err != nil {
			t.Fatal(err)
		}
		retry, err := resolveRunTarget(options, expanded)
		if err != nil {
			t.Fatal(err)
		}
		initialJob := resolvedJobRequestForTest(initial)
		retryJob := resolvedJobRequestForTest(retry)
		if initialJob == nil || retryJob == nil {
			t.Fatalf("expected job requests, got %#v and %#v", initial, retry)
		}
		wantOut := defaultRunOutputPath(defaultOutName)
		if initialJob.Name != expanded || retryJob.Name != expanded {
			t.Fatalf("names = %q and %q, want stable expanded name %q", initialJob.Name, retryJob.Name, expanded)
		}
		if initialJob.Options.output != wantOut || retryJob.Options.output != wantOut {
			t.Fatalf("outputs = %q and %q, want %q", initialJob.Options.output, retryJob.Options.output, wantOut)
		}

		var initialBuf, retryBuf, stderr bytes.Buffer
		if err := executeRunJob(t.Context(), &initialBuf, &stderr, initialJob, "tau run"); err != nil {
			t.Fatalf("initial render: %v", err)
		}
		if err := executeRunJob(t.Context(), &retryBuf, &stderr, retryJob, "tau run (retry 1/2)"); err != nil {
			t.Fatalf("retry render: %v", err)
		}
		var initialObj, retryObj map[string]any
		if err := yaml.Unmarshal(initialBuf.Bytes(), &initialObj); err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(retryBuf.Bytes(), &retryObj); err != nil {
			t.Fatal(err)
		}
		initialEnv := renderedManifestContainerEnvForTest(t, initialObj)
		retryEnv := renderedManifestContainerEnvForTest(t, retryObj)
		if initialEnv["TAU_OUTPUT_DIR"] != wantOut || retryEnv["TAU_OUTPUT_DIR"] != wantOut {
			t.Fatalf("TAU_OUTPUT_DIR = %q and %q, want %q", initialEnv["TAU_OUTPUT_DIR"], retryEnv["TAU_OUTPUT_DIR"], wantOut)
		}
		if initialEnv["TAU_PROFILE_OUT"] != wantOut+"/profile/rank-0.nsys-rep" || retryEnv["TAU_PROFILE_OUT"] != initialEnv["TAU_PROFILE_OUT"] {
			t.Fatalf("TAU_PROFILE_OUT = %q and %q, want %q", initialEnv["TAU_PROFILE_OUT"], retryEnv["TAU_PROFILE_OUT"], wantOut+"/profile/rank-0.nsys-rep")
		}
	})

	t.Run("job with volumes and mounts", func(t *testing.T) {
		oneGPU := 1
		options := defaultRunDispatchOptions()
		options.engine = "job"
		options.script = script
		options.image = "python:3.12"
		options.jobGPUs = &oneGPU
		options.volumeSpecs = []string{"results=pvc:workspace-data"}
		options.mountSpecs = []string{"results:/mnt/out"}
		options.defaultOutputName = defaultOutName
		options.profiler = "nsys"
		options.dryRun = "client"
		options.namespace = "research"
		options.selectedWorkloadProfile = nil
		attachAuthoritativeProfileForTest(&options)

		initial, err := resolveRunTarget(options, expanded)
		if err != nil {
			t.Fatal(err)
		}
		retry, err := resolveRunTarget(options, expanded)
		if err != nil {
			t.Fatal(err)
		}
		var initialBuf, retryBuf, stderr bytes.Buffer
		if err := executeRunJob(t.Context(), &initialBuf, &stderr, resolvedJobRequestForTest(initial), "tau run"); err != nil {
			t.Fatalf("initial render: %v", err)
		}
		if err := executeRunJob(t.Context(), &retryBuf, &stderr, resolvedJobRequestForTest(retry), "tau run (retry 1/2)"); err != nil {
			t.Fatalf("retry render: %v", err)
		}
		var initialObj, retryObj map[string]any
		if err := yaml.Unmarshal(initialBuf.Bytes(), &initialObj); err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(retryBuf.Bytes(), &retryObj); err != nil {
			t.Fatal(err)
		}
		wantOut := "/mnt/out/" + defaultOutName
		initialEnv := renderedManifestContainerEnvForTest(t, initialObj)
		retryEnv := renderedManifestContainerEnvForTest(t, retryObj)
		if initialEnv["TAU_OUTPUT_DIR"] != wantOut || retryEnv["TAU_OUTPUT_DIR"] != wantOut {
			t.Fatalf("TAU_OUTPUT_DIR = %q and %q, want %q", initialEnv["TAU_OUTPUT_DIR"], retryEnv["TAU_OUTPUT_DIR"], wantOut)
		}
		if initialEnv["TAU_PROFILE_OUT"] != wantOut+"/profile/rank-0.nsys-rep" || retryEnv["TAU_PROFILE_OUT"] != initialEnv["TAU_PROFILE_OUT"] {
			t.Fatalf("TAU_PROFILE_OUT = %q and %q", initialEnv["TAU_PROFILE_OUT"], retryEnv["TAU_PROFILE_OUT"])
		}
	})

	t.Run("rayjob with data_pvc", func(t *testing.T) {
		options := defaultRunDispatchOptions()
		options.engine = "rayjob"
		options.script = script
		options.image = "python:3.12"
		options.workers = 1
		options.gpusPerWorker = 0
		options.dataPVC = "workspace-data"
		options.defaultOutputName = defaultOutName
		options.dryRun = "client"
		options.namespace = "research"
		options.selectedWorkloadProfile = nil
		attachAuthoritativeProfileForTest(&options)

		initial, err := resolveRunTarget(options, expanded)
		if err != nil {
			t.Fatal(err)
		}
		retry, err := resolveRunTarget(options, expanded)
		if err != nil {
			t.Fatal(err)
		}
		var initialBuf, retryBuf, stderr bytes.Buffer
		if err := executeRunRayJob(t.Context(), &initialBuf, &stderr, resolvedRayJobRequestForTest(initial), "tau run"); err != nil {
			t.Fatalf("initial render: %v", err)
		}
		if err := executeRunRayJob(t.Context(), &retryBuf, &stderr, resolvedRayJobRequestForTest(retry), "tau run (retry 1/2)"); err != nil {
			t.Fatalf("retry render: %v", err)
		}
		var initialObj, retryObj map[string]any
		if err := yaml.Unmarshal(initialBuf.Bytes(), &initialObj); err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(retryBuf.Bytes(), &retryObj); err != nil {
			t.Fatal(err)
		}
		wantOut := "/data/" + defaultOutName
		initialAnn := initialObj["metadata"].(map[string]any)["annotations"].(map[string]any)
		retryAnn := retryObj["metadata"].(map[string]any)["annotations"].(map[string]any)
		if initialAnn[workloadmeta.AnnotationResultPath] != wantOut || retryAnn[workloadmeta.AnnotationResultPath] != wantOut {
			t.Fatalf("result paths = %q and %q, want %q", initialAnn[workloadmeta.AnnotationResultPath], retryAnn[workloadmeta.AnnotationResultPath], wantOut)
		}
	})
}

func TestRunNameCollisionErrorSuggestsTrailingHyphen(t *testing.T) {
	err := (&runNameCollisionError{
		Resource:  "job",
		Name:      "puffer5-breakout",
		Namespace: "research",
	}).Error()
	if !strings.Contains(err, "end `name:` with `-`") {
		t.Fatalf("collision error missing generateName hint: %q", err)
	}
}

func writeShmSizeConfig(t *testing.T, engine string, gpus int, shmSize string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "train.py"), []byte("print('train')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("name: shm-size\nengine: ")
	b.WriteString(engine)
	b.WriteString("\nentrypoint: train.py\nruntime:\n  image: example.com/research/train:v1\n")
	if shmSize != "" {
		b.WriteString("  shm_size: ")
		b.WriteString(shmSize)
		b.WriteByte('\n')
	}
	if engine == "job" && gpus > 0 {
		b.WriteString("compute:\n  gpus: ")
		b.WriteString(string(rune('0' + gpus)))
		b.WriteByte('\n')
	}
	b.WriteString("policy:\n  namespace: tests\n  queue: team-a\n  disable_default_priorities: true\n")
	config := filepath.Join(dir, "tau.yaml")
	if err := os.WriteFile(config, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return config
}

func TestRunConfigShmSizeDryRun(t *testing.T) {
	for _, tc := range []struct {
		engine string
		kind   string
	}{
		{engine: "job", kind: "kind: Job"},
		{engine: "rayjob", kind: "kind: RayJob"},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			config := writeShmSizeConfig(t, tc.engine, 1, "48Gi")
			rendered := executeTauConfigDryRun(t, []string{"run", "--config", config, "--dry-run=client"})
			for _, want := range []string{tc.kind, "name: dshm", "medium: Memory", "sizeLimit: 48Gi", "mountPath: /dev/shm"} {
				if !strings.Contains(rendered, want) {
					t.Fatalf("%s dry-run missing %q:\n%s", tc.engine, want, rendered)
				}
			}
		})
	}
}

func TestRunConfigMultiGPUDirectJobDefaultsDevShm(t *testing.T) {
	config := writeShmSizeConfig(t, "job", 8, "")
	rendered := executeTauConfigDryRun(t, []string{"run", "--config", config, "--dry-run=client"})
	for _, want := range []string{"kind: Job", "name: dshm", "medium: Memory", "sizeLimit: 16Gi", "mountPath: /dev/shm"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("multi-GPU direct Job dry-run missing %q:\n%s", want, rendered)
		}
	}
}

func TestRunConfigShmSizeRejectedForManagedWorkflow(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "train.py"), []byte("print('train')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "tau.yaml")
	if err := os.WriteFile(config, []byte(`schema_version: 1
name: shm-size-managed
run:
  entrypoint: train.py
compute: { gpus: 1 }
runtime:
  shm_size: 32Gi
  pip:
    - torch==2.4.0
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := newConnectedRunConfigTestCommand(t, []string{"run", "--config", config, "--dry-run=client"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "runtime.shm_size") {
		t.Fatalf("expected managed workflow shm_size rejection, got %v", err)
	}
}

func TestRunGenerateNameCollisionGetsDistinctCheckpointDirs(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "train.py")
	if err := os.WriteFile(script, []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	prevExpand := expandRunGenerateName
	expandRunGenerateName = func(prefix string) (string, error) {
		return prefix + "a1b2c3", nil
	}
	t.Cleanup(func() { expandRunGenerateName = prevExpand })

	renderCheckpoint := func(t *testing.T, configPath string) (string, string) {
		t.Helper()
		cmd := newConnectedRunConfigTestCommand(t, []string{"run", "--config", configPath, "--dry-run=client"})
		var out, stderr bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&stderr)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("tau run dry-run failed: %v\nstderr:\n%s", err, stderr.String())
		}
		var obj map[string]any
		if err := yaml.Unmarshal(out.Bytes(), &obj); err != nil {
			t.Fatalf("decode rendered manifest: %v\n%s", err, out.String())
		}
		meta := obj["metadata"].(map[string]any)
		annotations := meta["annotations"].(map[string]any)
		checkpointDir, _ := annotations[workloadmeta.AnnotationCheckpointDir].(string)
		return checkpointDir, out.String()
	}

	for _, tc := range []struct {
		name       string
		configYAML string
	}{
		{
			name: "job with default output and checkpoint",
			configYAML: `name: puffer5-breakout-
engine: job
entrypoint: train.py
runtime:
  image: python:3.12
compute:
  gpus: 0
  cpu_request: 100m
storage:
  data_pvc: workspace-data
  checkpoint: last.safetensors
`,
		},
		{
			name: "job with explicit output and checkpoint",
			configYAML: `name: puffer5-breakout-
engine: job
entrypoint: train.py
runtime:
  image: python:3.12
compute:
  gpus: 0
  cpu_request: 100m
storage:
  data_pvc: workspace-data
  output: /data/fixed-output
  checkpoint: last.safetensors
`,
		},
		{
			name: "rayjob with checkpoint",
			configYAML: `name: puffer5-breakout-
engine: rayjob
entrypoint: train.py
runtime:
  image: python:3.12
compute:
  workers: 1
  gpus_per_worker: 0
storage:
  data_pvc: workspace-data
  checkpoint: last.safetensors
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configPath := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".yaml")
			if err := os.WriteFile(configPath, []byte(tc.configYAML), 0o644); err != nil {
				t.Fatal(err)
			}
			firstDir, firstRaw := renderCheckpoint(t, configPath)
			secondDir, secondRaw := renderCheckpoint(t, configPath)
			wantPrefix := "/data/checkpoints/finetunes/puffer5-breakout-a1b2c3/"
			if !strings.HasPrefix(firstDir, wantPrefix) || !strings.HasPrefix(secondDir, wantPrefix) {
				t.Fatalf("checkpoint dirs = %q, %q; want prefix %q", firstDir, secondDir, wantPrefix)
			}
			if firstDir == secondDir {
				t.Fatalf("fresh runs with colliding 6-hex name reused checkpoint dir %q", firstDir)
			}
			firstRel := strings.TrimPrefix(firstDir, "/data/checkpoints/finetunes/")
			secondRel := strings.TrimPrefix(secondDir, "/data/checkpoints/finetunes/")
			if !strings.Contains(firstRaw, "TAU_ARTIFACT_RUN_DIR='"+firstRel+"'") {
				t.Fatalf("first render missing TAU_ARTIFACT_RUN_DIR=%q", firstRel)
			}
			if !strings.Contains(secondRaw, "TAU_ARTIFACT_RUN_DIR='"+secondRel+"'") {
				t.Fatalf("second render missing TAU_ARTIFACT_RUN_DIR=%q", secondRel)
			}
		})
	}
}

func TestRunRetryReusesGeneratedCheckpointDir(t *testing.T) {
	expanded := "puffer5-breakout-a1b2c3"
	checkpointRunDir := expanded + "/20261216t080000z-0123456789abcdef01234567"
	dir := t.TempDir()
	script := filepath.Join(dir, "train.py")
	if err := os.WriteFile(script, []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, engine := range []string{"job", "rayjob"} {
		t.Run(engine, func(t *testing.T) {
			options := defaultRunDispatchOptions()
			options.engine = engine
			options.script = script
			options.image = "python:3.12"
			if engine == "job" {
				zeroGPUs := 0
				options.jobGPUs = &zeroGPUs
				options.cpuRequest = "100m"
			} else {
				options.workers = 1
				options.gpusPerWorker = 0
			}
			options.dataPVC = "workspace-data"
			options.checkpointArtifact = "last.safetensors"
			options.checkpointRunDir = checkpointRunDir
			options.dryRun = "client"
			options.namespace = "research"
			options.selectedWorkloadProfile = nil
			attachAuthoritativeProfileForTest(&options)

			render := func() string {
				target, err := resolveRunTarget(options, expanded)
				if err != nil {
					t.Fatal(err)
				}
				var out, stderr bytes.Buffer
				if engine == "job" {
					if err := executeRunJob(t.Context(), &out, &stderr, resolvedJobRequestForTest(target), "tau run"); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := executeRunRayJob(t.Context(), &out, &stderr, resolvedRayJobRequestForTest(target), "tau run"); err != nil {
						t.Fatal(err)
					}
				}
				return out.String()
			}

			initial := render()
			retry := render()
			wantEnv := "TAU_ARTIFACT_RUN_DIR='" + checkpointRunDir + "'"
			wantAnn := workloadmeta.AnnotationCheckpointDir + ": /data/checkpoints/finetunes/" + checkpointRunDir
			for label, manifest := range map[string]string{"initial": initial, "retry": retry} {
				if !strings.Contains(manifest, wantEnv) || !strings.Contains(manifest, wantAnn) {
					t.Fatalf("%s %s render missing %q or %q", label, engine, wantEnv, wantAnn)
				}
			}
		})
	}
}

func decodeRenderedYAMLDocuments(t *testing.T, rendered string) []map[string]any {
	t.Helper()
	dec := yaml.NewDecoder(strings.NewReader(rendered))
	var docs []map[string]any
	for {
		var doc map[string]any
		err := dec.Decode(&doc)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("decode rendered YAML: %v\n%s", err, rendered)
		}
		if len(doc) > 0 {
			docs = append(docs, doc)
		}
	}
	return docs
}

func findRenderedWorkloadDoc(t *testing.T, rendered, kind string) map[string]any {
	t.Helper()
	for _, doc := range decodeRenderedYAMLDocuments(t, rendered) {
		if fmt.Sprint(doc["kind"]) == kind {
			return doc
		}
	}
	t.Fatalf("rendered YAML missing kind %q:\n%s", kind, rendered)
	return nil
}

func extractUniqueContainerEnv(t *testing.T, container map[string]any) map[string]string {
	t.Helper()
	rawEnv, ok := container["env"].([]any)
	if !ok {
		t.Fatalf("container missing env list: %#v", container)
	}
	out := make(map[string]string, len(rawEnv))
	for _, item := range rawEnv {
		entry, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("unexpected env item: %#v", item)
		}
		name, _ := entry["name"].(string)
		if _, exists := out[name]; exists {
			t.Fatalf("duplicate env var %q in rendered container env: %#v", name, rawEnv)
		}
		if value, hasValue := entry["value"].(string); hasValue {
			out[name] = value
		} else {
			out[name] = ""
		}
	}
	return out
}

func jobFirstContainer(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	spec := doc["spec"].(map[string]any)
	template := spec["template"].(map[string]any)
	podSpec := template["spec"].(map[string]any)
	containers := podSpec["containers"].([]any)
	return containers[0].(map[string]any)
}

func rayJobContainers(t *testing.T, doc map[string]any) (map[string]any, map[string]any) {
	t.Helper()
	spec := doc["spec"].(map[string]any)
	cluster := spec["rayClusterSpec"].(map[string]any)
	headGroup := cluster["headGroupSpec"].(map[string]any)
	headTemplate := headGroup["template"].(map[string]any)
	headPodSpec := headTemplate["spec"].(map[string]any)
	headContainer := headPodSpec["containers"].([]any)[0].(map[string]any)

	workerGroups := cluster["workerGroupSpecs"].([]any)
	workerGroup := workerGroups[0].(map[string]any)
	workerTemplate := workerGroup["template"].(map[string]any)
	workerPodSpec := workerTemplate["spec"].(map[string]any)
	workerContainer := workerPodSpec["containers"].([]any)[0].(map[string]any)
	return headContainer, workerContainer
}

func workloadAnnotations(t *testing.T, doc map[string]any) map[string]string {
	t.Helper()
	meta := doc["metadata"].(map[string]any)
	rawAnnotations, _ := meta["annotations"].(map[string]any)
	out := make(map[string]string, len(rawAnnotations))
	for key, value := range rawAnnotations {
		out[key] = fmt.Sprint(value)
	}
	return out
}

func writeEnvOverrideConfig(t *testing.T, engine string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "train.py"), []byte("print('train')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("name: puffer\nengine: ")
	b.WriteString(engine)
	b.WriteString("\nentrypoint: train.py\nruntime:\n  image: example.com/research/puffer:v1\n  env:\n    PUFFER_ENV: pong\n    KEEP_ME: from-config\n")
	if engine == "job" {
		b.WriteString("compute:\n  gpus: 1\n")
	}
	b.WriteString("policy:\n  namespace: tests\n  queue: team-a\n  disable_default_priorities: true\n")
	config := filepath.Join(dir, "tau.yaml")
	if err := os.WriteFile(config, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return config
}

func TestRunEnvOverrideDirectJob(t *testing.T) {
	config := writeEnvOverrideConfig(t, "job")
	baseRendered := executeTauConfigDryRun(t, []string{"run", "--config", config, "--dry-run=client"})
	baseDoc := findRenderedWorkloadDoc(t, baseRendered, "Job")
	baseHash := workloadAnnotations(t, baseDoc)[workloadmeta.AnnotationConfigHash]

	overrideArgs := []string{
		"run", "--config", config, "--dry-run=client",
		"--env", "PUFFER_ENV=breakout",
		"--env", "PUFFER_ENV=snake",
		"--env", "PUFFER_ARGS=--env.continuous=1 --train.learning_rate=0.003",
		"--env", "CUDA_VISIBLE_DEVICES=0,1",
		"--env", "EMPTY_FLAG=",
	}
	rendered := executeTauConfigDryRun(t, overrideArgs)
	doc := findRenderedWorkloadDoc(t, rendered, "Job")
	env := extractUniqueContainerEnv(t, jobFirstContainer(t, doc))

	for key, want := range map[string]string{
		"PUFFER_ENV":           "snake",
		"KEEP_ME":              "from-config",
		"PUFFER_ARGS":          "--env.continuous=1 --train.learning_rate=0.003",
		"CUDA_VISIBLE_DEVICES": "0,1",
		"EMPTY_FLAG":           "",
	} {
		if got, ok := env[key]; !ok || got != want {
			t.Fatalf("Job env[%q] = %q (present=%v), want %q; env=%v", key, got, ok, want, env)
		}
	}

	annotations := workloadAnnotations(t, doc)
	if annotations[workloadmeta.AnnotationConfigHash] == "" || annotations[workloadmeta.AnnotationConfigHash] == baseHash {
		t.Fatalf("config hash did not reflect --env override: base=%q override=%q", baseHash, annotations[workloadmeta.AnnotationConfigHash])
	}
	if strings.Contains(annotations[workloadmeta.AnnotationTauCommand], "--train.learning_rate=0.003") {
		t.Fatalf("--env value leaked into command annotation: %q", annotations[workloadmeta.AnnotationTauCommand])
	}
}

func TestRunEnvOverrideDirectRayJob(t *testing.T) {
	config := writeEnvOverrideConfig(t, "rayjob")
	rendered := executeTauConfigDryRun(t, []string{
		"run", "--config", config, "--dry-run=client",
		"--env", "PUFFER_ENV=g2048",
		"--env", "PUFFER_ARGS=--env.continuous=1 --train.learning_rate=0.003",
		"--env", "CUDA_VISIBLE_DEVICES=0,1",
	})
	doc := findRenderedWorkloadDoc(t, rendered, "RayJob")
	headContainer, workerContainer := rayJobContainers(t, doc)

	for role, container := range map[string]map[string]any{
		"head":   headContainer,
		"worker": workerContainer,
	} {
		env := extractUniqueContainerEnv(t, container)
		for key, want := range map[string]string{
			"PUFFER_ENV":           "g2048",
			"KEEP_ME":              "from-config",
			"PUFFER_ARGS":          "--env.continuous=1 --train.learning_rate=0.003",
			"CUDA_VISIBLE_DEVICES": "0,1",
		} {
			if got, ok := env[key]; !ok || got != want {
				t.Fatalf("RayJob %s env[%q] = %q (present=%v), want %q", role, key, got, ok, want)
			}
		}
	}
}

func TestRunEnvOverrideManagedWorkflowInlineAndWrapper(t *testing.T) {
	t.Run("inline", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "train.py"), []byte("print('train')\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		config := filepath.Join(dir, "tau.yaml")
		if err := os.WriteFile(config, []byte(`schema_version: 1
name: puffer-managed
run:
  entrypoint: train.py
policy:
  namespace: tests
  queue: team-a
compute:
  gpus: 1
runtime:
  pip:
    - torch==2.4.0
  env:
    - name: PUFFER_ENV
      value: pong
    - name: KEEP_ME
      value: from-manifest
`), 0o644); err != nil {
			t.Fatal(err)
		}
		baseRendered := executeTauConfigDryRun(t, []string{"run", "--config", config, "--dry-run=client"})
		baseHash := workloadAnnotations(t, findRenderedWorkloadDoc(t, baseRendered, "Job"))[workloadmeta.AnnotationConfigHash]

		rendered := executeTauConfigDryRun(t, []string{
			"run", "--config", config, "--dry-run=client",
			"--env", "PUFFER_ENV=snake",
			"--env", "PUFFER_ARGS=--env.continuous=1 --train.learning_rate=0.003",
			"--env", "CUDA_VISIBLE_DEVICES=0,1",
		})
		doc := findRenderedWorkloadDoc(t, rendered, "Job")
		env := extractUniqueContainerEnv(t, jobFirstContainer(t, doc))
		for key, want := range map[string]string{
			"PUFFER_ENV":           "snake",
			"KEEP_ME":              "from-manifest",
			"PUFFER_ARGS":          "--env.continuous=1 --train.learning_rate=0.003",
			"CUDA_VISIBLE_DEVICES": "0,1",
		} {
			if got, ok := env[key]; !ok || got != want {
				t.Fatalf("inline managed workflow env[%q] = %q (present=%v), want %q", key, got, ok, want)
			}
		}
		overrideHash := workloadAnnotations(t, doc)[workloadmeta.AnnotationConfigHash]
		if overrideHash == "" || overrideHash == baseHash {
			t.Fatalf("inline managed workflow config hash did not change: base=%q override=%q", baseHash, overrideHash)
		}
	})

	t.Run("workflow_file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "train.py"), []byte("print('train')\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		manifestPath := filepath.Join(dir, "workflow.yaml")
		if err := os.WriteFile(manifestPath, []byte(`schema_version: 1
name: puffer-wrapper
compute:
  gpus: 1
runtime:
  pip:
    - torch==2.4.0
  env:
    - name: PUFFER_ENV
      value: pong
    - name: MANIFEST_ONLY
      value: kept
`), 0o644); err != nil {
			t.Fatal(err)
		}
		config := filepath.Join(dir, "tau.yaml")
		if err := os.WriteFile(config, []byte(`workflow:
  file: workflow.yaml
run:
  entrypoint: train.py
policy:
  namespace: tests
  queue: team-a
runtime:
  env:
    WRAPPER_ONLY: kept
`), 0o644); err != nil {
			t.Fatal(err)
		}
		rendered := executeTauConfigDryRun(t, []string{
			"run", "--config", config, "--dry-run=client",
			"--env", "PUFFER_ENV=breakout",
			"--env", "CUDA_VISIBLE_DEVICES=0,1",
		})
		doc := findRenderedWorkloadDoc(t, rendered, "Job")
		env := extractUniqueContainerEnv(t, jobFirstContainer(t, doc))
		for key, want := range map[string]string{
			"PUFFER_ENV":           "breakout",
			"MANIFEST_ONLY":        "kept",
			"WRAPPER_ONLY":         "kept",
			"CUDA_VISIBLE_DEVICES": "0,1",
		} {
			if got, ok := env[key]; !ok || got != want {
				t.Fatalf("workflow.file managed workflow env[%q] = %q (present=%v), want %q", key, got, ok, want)
			}
		}
	})
}

func TestRunEnvOverrideValidationAndConflicts(t *testing.T) {
	config := writeEnvOverrideConfig(t, "job")
	for _, tc := range []struct {
		name    string
		envArg  string
		wantErr string
	}{
		{name: "missing_equals", envArg: "PUFFER_ENV", wantErr: "expected KEY=VAL"},
		{name: "empty_key", envArg: "=snake", wantErr: "expected KEY=VAL"},
		{name: "leading_digit_key", envArg: "123BAD=snake", wantErr: "C_IDENTIFIER"},
		{name: "hyphen_key", envArg: "BAD-KEY=snake", wantErr: "C_IDENTIFIER"},
		{name: "reserved_tau_key", envArg: "TAU_PROFILE=custom", wantErr: "Tau-managed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newConnectedRunConfigTestCommand(t, []string{"run", "--config", config, "--dry-run=client", "--env", tc.envArg})
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("env %q: got error %v, want substring %q", tc.envArg, err, tc.wantErr)
			}
		})
	}

	t.Run("direct_env_secret_conflict", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "train.py"), []byte("print('train')\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		secretConfig := filepath.Join(dir, "tau.yaml")
		if err := os.WriteFile(secretConfig, []byte(`name: secret-conflict
engine: job
entrypoint: train.py
compute:
  gpus: 1
runtime:
  image: example.com/research/train:v1
  env_secret:
    HF_TOKEN: hf-secret:token
policy:
  namespace: tests
  queue: team-a
  disable_default_priorities: true
`), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := newConnectedRunConfigTestCommand(t, []string{"run", "--config", secretConfig, "--dry-run=client", "--env", "HF_TOKEN=plain"})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "runtime.env_secret.HF_TOKEN conflicts") {
			t.Fatalf("expected env_secret conflict error, got %v", err)
		}
	})

	t.Run("managed_env_kv_conflict", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "train.py"), []byte("print('train')\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		kvConfig := filepath.Join(dir, "tau.yaml")
		if err := os.WriteFile(kvConfig, []byte(`schema_version: 1
name: kv-conflict
run:
  entrypoint: train.py
compute:
  gpus: 1
policy:
  namespace: tests
  queue: team-a
runtime:
  pip:
    - torch==2.4.0
  env_kv:
    HF_TOKEN: my-vault/hf-token
`), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := newConnectedRunConfigTestCommand(t, []string{"run", "--config", kvConfig, "--dry-run=client", "--env", "HF_TOKEN=plain"})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "runtime.env_kv.HF_TOKEN conflicts") {
			t.Fatalf("expected env_kv conflict error, got %v", err)
		}
	})

	t.Run("managed_secret_ref_conflict", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "train.py"), []byte("print('train')\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		secretRefConfig := filepath.Join(dir, "tau.yaml")
		if err := os.WriteFile(secretRefConfig, []byte(`schema_version: 1
name: secret-ref-conflict
run:
  entrypoint: train.py
compute:
  gpus: 1
policy:
  namespace: tests
  queue: team-a
runtime:
  pip:
    - torch==2.4.0
  env:
    - name: HF_TOKEN
      valueFrom:
        secretKeyRef:
          name: hf-secret
          key: token
`), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := newConnectedRunConfigTestCommand(t, []string{"run", "--config", secretRefConfig, "--dry-run=client", "--env", "HF_TOKEN=plain"})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "secretKeyRef HF_TOKEN conflicts") {
			t.Fatalf("expected secretKeyRef conflict error, got %v", err)
		}
	})

	t.Run("workflow_file_env_kv_conflict", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "train.py"), []byte("print('train')\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		manifestPath := filepath.Join(dir, "workflow.yaml")
		if err := os.WriteFile(manifestPath, []byte(`schema_version: 1
name: wrapper-kv-conflict
compute:
  gpus: 1
runtime:
  pip:
    - torch==2.4.0
  env_kv:
    HF_TOKEN: my-vault/hf-token
`), 0o644); err != nil {
			t.Fatal(err)
		}
		wrapperConfig := filepath.Join(dir, "tau.yaml")
		if err := os.WriteFile(wrapperConfig, []byte(`workflow:
  file: workflow.yaml
run:
  entrypoint: train.py
policy:
  namespace: tests
  queue: team-a
`), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := newConnectedRunConfigTestCommand(t, []string{"run", "--config", wrapperConfig, "--dry-run=client", "--env", "HF_TOKEN=plain"})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "runtime.env_kv.HF_TOKEN conflicts") {
			t.Fatalf("expected workflow.file env_kv conflict error, got %v", err)
		}
	})

	t.Run("managed_reserved_tau_key", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "train.py"), []byte("print('train')\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		managedConfig := filepath.Join(dir, "tau.yaml")
		if err := os.WriteFile(managedConfig, []byte(`schema_version: 1
name: managed-reserved
run:
  entrypoint: train.py
compute:
  gpus: 1
policy:
  namespace: tests
  queue: team-a
runtime:
  pip:
    - torch==2.4.0
`), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := newConnectedRunConfigTestCommand(t, []string{"run", "--config", managedConfig, "--dry-run=client", "--env", "TAU_METRICS_HISTORY=/tmp/evil.jsonl"})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "Tau-managed") {
			t.Fatalf("expected Tau-managed reserved key error on managed workflow, got %v", err)
		}
	})
}

func TestRunResumeEnvOverrideMatchesConfigHash(t *testing.T) {
	config := writeEnvOverrideConfig(t, "job")
	runOpts, _, err := loadRunConfigWithEnv(config, []string{"PUFFER_ENV=snake"})
	if err != nil {
		t.Fatalf("loadRunConfigWithEnv: %v", err)
	}
	routing, restore, err := resolveResumeRoutingWithEnv(
		&cobra.Command{},
		filepath.Dir(config),
		"",
		config,
		[]string{"PUFFER_ENV=snake"},
		"test-ctx",
		"tests",
		true,
		true,
		nil,
	)
	if err != nil {
		t.Fatalf("resolveResumeRoutingWithEnv: %v", err)
	}
	defer restore()
	if routing.TargetOptions.configHash != runOpts.configHash {
		t.Fatalf("resume configHash = %q, want %q", routing.TargetOptions.configHash, runOpts.configHash)
	}
	if !slices.Contains(routing.TargetOptions.env, "PUFFER_ENV=snake") {
		t.Fatalf("resume env missing overridden PUFFER_ENV=snake: %v", routing.TargetOptions.env)
	}
}

func TestRunValidateEnvOverride(t *testing.T) {
	config := writeEnvOverrideConfig(t, "job")
	out := executeTauCommand(t, []string{
		"run", "validate", "--config", config,
		"--env", "PUFFER_ENV=snake",
		"--env", "CUDA_VISIBLE_DEVICES=0,1",
	})
	if !strings.Contains(out, config+" is valid") {
		t.Fatalf("validate with --env output = %q", out)
	}

	cmd := NewRoot()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"run", "validate", "--config", config, "--env", "INVALID"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "expected KEY=VAL") {
		t.Fatalf("expected invalid --env rejection in validate, got %v", err)
	}
}
