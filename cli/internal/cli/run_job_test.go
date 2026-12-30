// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/Azure/taugrid/cli/internal/jobrender"
	"github.com/Azure/taugrid/cli/internal/metricsoffload"
	"github.com/Azure/taugrid/core/runconfig"
	"github.com/Azure/taugrid/core/workloadmeta"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/types"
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

func TestRunSourceDirClientDryRunSkipsDockerAndPinsPlaceholder(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(srcDir, "kernels"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "kernels", "train.py"), []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "tau.yaml")
	if err := os.WriteFile(configPath, []byte(`name: rl-source-dir
engine: job
entrypoint: kernels/train.py
runtime:
  image: mcr.microsoft.com/azurelinux/base/python:3.12
compute:
  gpus: 0
  cpu_request: 100m
run:
  source:
    dir: ./src
    image: example.azurecr.io/rl-src:dev
`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, o, name, _, err := readRunConfig(configPath)
	if err != nil {
		t.Fatalf("readRunConfig: %v", err)
	}
	if o.source == nil || o.source.Dir != srcDir || o.source.Path != runconfig.DefaultSourcePath {
		t.Fatalf("resolved source = %+v, want dir=%q path=%q", o.source, srcDir, runconfig.DefaultSourcePath)
	}
	o.dryRun = "client"
	o.profileName = "tau-cpu-smoke"
	attachAuthoritativeProfileForTest(&o)
	setAuthoritativeProfileCardinalityForTest(&o, 0, 1)

	origBuilder := buildAndPushSourceImage
	t.Cleanup(func() { buildAndPushSourceImage = origBuilder })
	buildAndPushSourceImage = func(context.Context, io.Writer, string, string, string, string) (string, error) {
		t.Fatal("docker buildx must not run during --dry-run=client")
		return "", nil
	}

	var stdout, stderr bytes.Buffer
	if err := executeRunJob(context.Background(), &stdout, &stderr, &runJobRequest{
		Name:    name,
		Options: resolveRunJobOptions(o),
	}, "tau run --config tau.yaml --dry-run client"); err != nil {
		t.Fatalf("executeRunJob client dry-run: %v\nstderr:\n%s", err, stderr.String())
	}
	rendered := stdout.String()
	wantImage := "example.azurecr.io/rl-src@" + clientDryRunSourceDigestPlaceholder
	for _, want := range []string{
		"name: tau-source",
		"image: " + wantImage,
		"- /workspace",
		"- kernels/train.py",
		"mountPath: /tau/source",
		"workingDir: /tau/source",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered Job missing %q:\n%s", want, rendered)
		}
	}
}

type testRunJobCleanupRunner struct {
	raw    func(context.Context, []string, []byte) (string, error)
	delete func(context.Context, runSubmission, types.UID) error
}

func (r testRunJobCleanupRunner) Raw(ctx context.Context, args []string, stdin []byte) (string, error) {
	return r.raw(ctx, args, stdin)
}

func (r testRunJobCleanupRunner) DeleteWithUID(ctx context.Context, submission runSubmission, uid types.UID) error {
	if r.delete == nil {
		return nil
	}
	return r.delete(ctx, submission, uid)
}

func TestRunSourceDirLiveRunBuildsAndPinsDigest(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "cuda-rl")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "train.py"), []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var submitted []byte
	origRunner := newRunJobKubeRunner
	t.Cleanup(func() { newRunJobKubeRunner = origRunner })
	newRunJobKubeRunner = func(string) runSubmissionCleanupRunner {
		return testRunJobCleanupRunner{
			raw: func(_ context.Context, args []string, stdin []byte) (string, error) {
				joined := strings.Join(args, " ")
				switch {
				case strings.Contains(joined, "get localqueue"):
					return `{"metadata":{"name":"jobqueue","namespace":"test-workspace"},"spec":{"clusterQueue":"test-cluster-queue"},"status":{"conditions":[{"type":"Active","status":"True"}]}}` + "\n", nil
				case strings.Contains(joined, "get clusterqueue"):
					return `{"metadata":{"name":"test-cluster-queue"},"spec":{"resourceGroups":[{"coveredResources":["cpu","memory"],"flavors":[{"name":"default-flavor"}]}]},"status":{"conditions":[{"type":"Active","status":"True"}]}}` + "\n", nil
				case strings.Contains(joined, "get resourceflavor"):
					return `{"metadata":{"name":"default-flavor"},"spec":{}}` + "\n", nil
				case strings.Contains(joined, "create") || strings.Contains(joined, "apply"):
					submitted = append([]byte(nil), stdin...)
					return "job.batch/rl-live created\n", nil
				default:
					return "{}\n", nil
				}
			},
		}
	}

	wantDigest := "sha256:" + strings.Repeat("a", 64)
	var gotDir, gotImage, gotPath, gotEntrypoint string
	origBuilder := buildAndPushSourceImage
	t.Cleanup(func() { buildAndPushSourceImage = origBuilder })
	buildAndPushSourceImage = func(_ context.Context, _ io.Writer, buildDir, image, sourcePath, entrypoint string) (string, error) {
		gotDir, gotImage, gotPath, gotEntrypoint = buildDir, image, sourcePath, entrypoint
		return wantDigest, nil
	}

	zeroGPUs := 0
	o := defaultRunDispatchOptions()
	o.engine = "job"
	o.profileName = "tau-cpu-smoke"
	o.image = "mcr.microsoft.com/azurelinux/base/python:3.12"
	o.script = "train.py"
	o.jobGPUs = &zeroGPUs
	o.cpuRequest = "100m"
	o.namespace = "test-workspace"
	o.queue = "jobqueue"
	o.disableDefaultPriorities = true
	o.source = &runconfig.Source{
		Dir:   srcDir,
		Image: "example.azurecr.io/rl-src:dev",
		Path:  "/opt/rl",
	}
	attachAuthoritativeProfileForTest(&o)
	setAuthoritativeProfileCardinalityForTest(&o, 0, 1)
	o.selectedWorkloadProfile.ClusterQueue = "test-cluster-queue"

	var stdout, stderr bytes.Buffer
	request := &runJobRequest{
		Name:    "rl-live",
		Options: resolveRunJobOptions(o),
	}
	preparedSource, err := executeRunJobSubmission(context.Background(), &stdout, &stderr, request, "tau run --config tau.yaml")
	if err != nil {
		t.Fatalf("executeRunJobSubmission live: %v\nstderr:\n%s", err, stderr.String())
	}
	if gotDir != srcDir || gotImage != "example.azurecr.io/rl-src:dev" || gotPath != "/opt/rl" || gotEntrypoint != "train.py" {
		t.Fatalf("builder args = (%q, %q, %q, %q), want (%q, %q, %q, %q)", gotDir, gotImage, gotPath, gotEntrypoint, srcDir, "example.azurecr.io/rl-src:dev", "/opt/rl", "train.py")
	}
	if preparedSource == nil || preparedSource.Dir != "" || preparedSource.Image != "example.azurecr.io/rl-src@"+wantDigest || preparedSource.Path != "/opt/rl" {
		t.Fatalf("preparedSource = %+v, want pinned digest with empty dir", preparedSource)
	}
	if request.Options.source == nil || request.Options.source.Dir != srcDir || request.Options.source.Image != "example.azurecr.io/rl-src:dev" {
		t.Fatalf("request.Options.source should remain unmutated, got %+v", request.Options.source)
	}
	if len(submitted) == 0 {
		t.Fatal("expected submitted manifest to be captured")
	}
	rendered := string(submitted)
	for _, want := range []string{
		"image: example.azurecr.io/rl-src@" + wantDigest,
		"- /opt/rl",
		workloadmeta.AnnotationPayloadDigest + ":",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("submitted manifest missing %q:\n%s", want, rendered)
		}
	}
}

func TestRunSourceDirRetryReusesSubmittedDigestWithoutRebuilding(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "cuda-rl")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "train.py"), []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var submittedManifests []string
	origRunner := newRunJobKubeRunner
	t.Cleanup(func() { newRunJobKubeRunner = origRunner })
	newRunJobKubeRunner = func(string) runSubmissionCleanupRunner {
		return testRunJobCleanupRunner{
			raw: func(_ context.Context, args []string, stdin []byte) (string, error) {
				joined := strings.Join(args, " ")
				switch {
				case strings.Contains(joined, "get localqueue"):
					return `{"metadata":{"name":"jobqueue","namespace":"test-workspace"},"spec":{"clusterQueue":"test-cluster-queue"},"status":{"conditions":[{"type":"Active","status":"True"}]}}` + "\n", nil
				case strings.Contains(joined, "get clusterqueue"):
					return `{"metadata":{"name":"test-cluster-queue"},"spec":{"resourceGroups":[{"coveredResources":["cpu","memory"],"flavors":[{"name":"default-flavor"}]}]},"status":{"conditions":[{"type":"Active","status":"True"}]}}` + "\n", nil
				case strings.Contains(joined, "get resourceflavor"):
					return `{"metadata":{"name":"default-flavor"},"spec":{}}` + "\n", nil
				case strings.Contains(joined, "create"):
					submittedManifests = append(submittedManifests, string(stdin))
					return "job.batch/rl-retry created\n", nil
				default:
					return "{}\n", nil
				}
			},
		}
	}

	wantDigest := "sha256:" + strings.Repeat("c", 64)
	buildCalls := 0
	origBuilder := buildAndPushSourceImage
	t.Cleanup(func() { buildAndPushSourceImage = origBuilder })
	buildAndPushSourceImage = func(_ context.Context, _ io.Writer, _, _, _, _ string) (string, error) {
		buildCalls++
		if buildCalls > 1 {
			t.Fatal("automatic retry must not rebuild run.source.dir")
		}
		return wantDigest, nil
	}

	zeroGPUs := 0
	o := defaultRunDispatchOptions()
	o.engine = "job"
	o.profileName = "tau-cpu-smoke"
	o.image = "mcr.microsoft.com/azurelinux/base/python:3.12"
	o.script = "train.py"
	o.jobGPUs = &zeroGPUs
	o.cpuRequest = "100m"
	o.namespace = "test-workspace"
	o.queue = "jobqueue"
	o.disableDefaultPriorities = true
	o.source = &runconfig.Source{
		Dir:   srcDir,
		Image: "example.azurecr.io/rl-src:dev",
		Path:  "/opt/rl",
	}
	attachAuthoritativeProfileForTest(&o)
	setAuthoritativeProfileCardinalityForTest(&o, 0, 1)
	o.selectedWorkloadProfile.ClusterQueue = "test-cluster-queue"

	initialTarget, err := resolveRunTarget(o, "rl-retry")
	if err != nil {
		t.Fatalf("resolveRunTarget initial: %v", err)
	}
	var stdout, stderr bytes.Buffer
	result, err := initialTarget.execute(context.Background(), &stdout, &stderr, "tau run --config tau.yaml")
	if err != nil {
		t.Fatalf("initial execute: %v\nstderr:\n%s", err, stderr.String())
	}
	if result.preparedSource == nil || result.preparedSource.Dir != "" || result.preparedSource.Image != "example.azurecr.io/rl-src@"+wantDigest || result.preparedSource.Path != "/opt/rl" {
		t.Fatalf("result.preparedSource = %+v, want pinned digest without dir", result.preparedSource)
	}

	if err := os.RemoveAll(srcDir); err != nil {
		t.Fatal(err)
	}
	retryDispatch := o
	retryDispatch.submissionID = ""
	retryTarget, _, err := finalizeRetryTarget(retryDispatch, "rl-retry", result.preparedSource)
	if err != nil {
		t.Fatalf("finalizeRetryTarget: %v", err)
	}
	if o.source.Dir != srcDir {
		t.Fatalf("base dispatch source was mutated: %+v", o.source)
	}
	if _, err := retryTarget.execute(context.Background(), &stdout, &stderr, "tau run --config tau.yaml (retry 1/2)"); err != nil {
		t.Fatalf("retry execute: %v\nstderr:\n%s", err, stderr.String())
	}
	if buildCalls != 1 {
		t.Fatalf("buildAndPushSourceImage calls = %d, want 1", buildCalls)
	}
	if len(submittedManifests) != 2 {
		t.Fatalf("submitted manifest count = %d, want 2", len(submittedManifests))
	}
	for i, manifest := range submittedManifests {
		for _, want := range []string{"image: example.azurecr.io/rl-src@" + wantDigest, "- /opt/rl"} {
			if !strings.Contains(manifest, want) {
				t.Fatalf("submission %d missing %q:\n%s", i+1, want, manifest)
			}
		}
	}
}

func TestRunSourceDirServerDryRunSkipsPushAndUsesPlaceholder(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "train.py"), []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, serverErr := range []error{nil, errors.New("admission webhook denied")} {
		name := "accepted"
		if serverErr != nil {
			name = "rejected"
		}
		t.Run(name, func(t *testing.T) {
			var submitted []byte
			var createArgs []string
			origRunner := newRunJobKubeRunner
			t.Cleanup(func() { newRunJobKubeRunner = origRunner })
			newRunJobKubeRunner = func(string) runSubmissionCleanupRunner {
				return testRunJobCleanupRunner{
					raw: func(_ context.Context, args []string, stdin []byte) (string, error) {
						joined := strings.Join(args, " ")
						switch {
						case strings.Contains(joined, "get localqueue"):
							return `{"metadata":{"name":"jobqueue","namespace":"test-workspace"},"spec":{"clusterQueue":"test-cluster-queue"},"status":{"conditions":[{"type":"Active","status":"True"}]}}` + "\n", nil
						case strings.Contains(joined, "get clusterqueue"):
							return `{"metadata":{"name":"test-cluster-queue"},"spec":{"resourceGroups":[{"coveredResources":["cpu","memory"],"flavors":[{"name":"default-flavor"}]}]},"status":{"conditions":[{"type":"Active","status":"True"}]}}` + "\n", nil
						case strings.Contains(joined, "get resourceflavor"):
							return `{"metadata":{"name":"default-flavor"},"spec":{}}` + "\n", nil
						case strings.Contains(joined, "create"):
							createArgs = append([]string(nil), args...)
							submitted = append([]byte(nil), stdin...)
							if serverErr != nil {
								return "", serverErr
							}
							return "job.batch/rl-dryrun created (server dry run)\n", nil
						default:
							return "{}\n", nil
						}
					},
				}
			}

			origBuilder := buildAndPushSourceImage
			t.Cleanup(func() { buildAndPushSourceImage = origBuilder })
			buildAndPushSourceImage = func(context.Context, io.Writer, string, string, string, string) (string, error) {
				t.Fatal("docker buildx must not push during --dry-run=server")
				return "", nil
			}

			zeroGPUs := 0
			o := defaultRunDispatchOptions()
			o.engine = "job"
			o.profileName = "tau-cpu-smoke"
			o.image = "mcr.microsoft.com/azurelinux/base/python:3.12"
			o.script = "train.py"
			o.jobGPUs = &zeroGPUs
			o.cpuRequest = "100m"
			o.namespace = "test-workspace"
			o.queue = "jobqueue"
			o.dryRun = "server"
			o.disableDefaultPriorities = true
			o.source = &runconfig.Source{
				Dir:   srcDir,
				Image: "example.azurecr.io/rl-src:dev",
			}
			attachAuthoritativeProfileForTest(&o)
			setAuthoritativeProfileCardinalityForTest(&o, 0, 1)
			o.selectedWorkloadProfile.ClusterQueue = "test-cluster-queue"

			var stdout, stderr bytes.Buffer
			err := executeRunJob(context.Background(), &stdout, &stderr, &runJobRequest{
				Name:    "rl-dryrun",
				Options: resolveRunJobOptions(o),
			}, "tau run --config tau.yaml --dry-run server")
			if serverErr == nil && err != nil {
				t.Fatalf("executeRunJob server dry-run: %v\nstderr:\n%s", err, stderr.String())
			}
			if serverErr != nil && (err == nil || !strings.Contains(err.Error(), serverErr.Error())) {
				t.Fatalf("executeRunJob error = %v, want %v", err, serverErr)
			}
			if !slices.Contains(createArgs, "--dry-run=server") {
				t.Fatalf("kubectl create args = %q, want --dry-run=server", createArgs)
			}
			wantImage := "image: example.azurecr.io/rl-src@" + clientDryRunSourceDigestPlaceholder
			if !strings.Contains(string(submitted), wantImage) {
				t.Fatalf("server dry-run manifest missing placeholder image %q:\n%s", wantImage, string(submitted))
			}
			if !strings.Contains(stderr.String(), "placeholder digest") {
				t.Fatalf("stderr = %q, want placeholder digest warning", stderr.String())
			}
		})
	}
}

func TestRunSourceDirRejectsProfileDefaultRuntimeImageCollisionBeforePush(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "train.py"), []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	origRunner := newRunJobKubeRunner
	t.Cleanup(func() { newRunJobKubeRunner = origRunner })
	newRunJobKubeRunner = func(string) runSubmissionCleanupRunner {
		return testRunJobCleanupRunner{
			raw: func(_ context.Context, args []string, _ []byte) (string, error) {
				joined := strings.Join(args, " ")
				switch {
				case strings.Contains(joined, "get localqueue"):
					return `{"metadata":{"name":"jobqueue","namespace":"test-workspace"},"spec":{"clusterQueue":"test-cluster-queue"},"status":{"conditions":[{"type":"Active","status":"True"}]}}` + "\n", nil
				default:
					return "{}\n", nil
				}
			},
		}
	}

	origBuilder := buildAndPushSourceImage
	t.Cleanup(func() { buildAndPushSourceImage = origBuilder })
	buildAndPushSourceImage = func(context.Context, io.Writer, string, string, string, string) (string, error) {
		t.Fatal("buildAndPushSourceImage must not run when push target collides with profile runtime image")
		return "", nil
	}

	zeroGPUs := 0
	o := defaultRunDispatchOptions()
	o.engine = "job"
	o.profileName = "tau-cpu-smoke"
	o.image = ""
	o.script = "train.py"
	o.jobGPUs = &zeroGPUs
	o.namespace = "test-workspace"
	o.queue = "jobqueue"
	o.disableDefaultPriorities = true
	o.source = &runconfig.Source{
		Dir:   srcDir,
		Image: "example.azurecr.io/profile-trainer",
	}
	attachAuthoritativeProfileForTest(&o)
	setAuthoritativeProfileCardinalityForTest(&o, 0, 1)
	o.selectedWorkloadProfile.Render.Runtime.Image = "example.azurecr.io/profile-trainer:latest"
	o.selectedWorkloadProfile.ClusterQueue = "test-cluster-queue"

	var stdout, stderr bytes.Buffer
	err := executeRunJob(context.Background(), &stdout, &stderr, &runJobRequest{
		Name:    "rl-collision",
		Options: resolveRunJobOptions(o),
	}, "tau run --config tau.yaml")
	if err == nil || !strings.Contains(err.Error(), "same image tag") {
		t.Fatalf("error = %v, want same image tag collision", err)
	}
}

func TestRunSourceDirRejectsMetricsCollectorImageCollisionBeforePush(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "train.py"), []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name        string
		configImage string
		envImage    string
		sourceImage string
	}{
		{
			name:        "config metrics collector image",
			configImage: "example.azurecr.io/taugrid/collector:v1.0.0",
			sourceImage: "example.azurecr.io/taugrid/collector:v1.0.0",
		},
		{
			name:        "env override metrics collector image",
			configImage: "example.azurecr.io/taugrid/collector:v0.9.0",
			envImage:    "example.azurecr.io/taugrid/collector:v2.0.0",
			sourceImage: "example.azurecr.io/taugrid/collector:v2.0.0",
		},
		{
			name:        "explicit 443 source matches omitted port env override collector image",
			configImage: "example.azurecr.io/taugrid/collector:v0.9.0",
			envImage:    "example.azurecr.io/taugrid/collector:v2.0.0",
			sourceImage: "example.azurecr.io:443/taugrid/collector:v2.0.0",
		},
		{
			name:        "ipv6 explicit 443 source matches expanded ipv6 env override collector image",
			configImage: "example.azurecr.io/taugrid/collector:v0.9.0",
			envImage:    "[2001:db8:0:0:0:0:0:1]/taugrid/collector:v2.0.0",
			sourceImage: "[2001:db8::1]:443/taugrid/collector:v2.0.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TAU_METRICS_OFFLOAD_IMAGE", tt.envImage)
			t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLUSTER_URI", "https://example.kusto.windows.net")
			t.Setenv("TAU_METRICS_OFFLOAD_ADX_DATABASE", "TauGrid")
			t.Setenv("TAU_METRICS_OFFLOAD_ADX_CLIENT_ID", "00000000-0000-0000-0000-000000000001")

			origRunner := newRunJobKubeRunner
			t.Cleanup(func() { newRunJobKubeRunner = origRunner })
			newRunJobKubeRunner = func(string) runSubmissionCleanupRunner {
				return testRunJobCleanupRunner{
					raw: func(_ context.Context, args []string, _ []byte) (string, error) {
						joined := strings.Join(args, " ")
						if strings.Contains(joined, "get localqueue") {
							return `{"metadata":{"name":"jobqueue","namespace":"test-workspace"},"spec":{"clusterQueue":"test-cluster-queue"},"status":{"conditions":[{"type":"Active","status":"True"}]}}` + "\n", nil
						}
						return "{}\n", nil
					},
				}
			}

			origBuilder := buildAndPushSourceImage
			t.Cleanup(func() { buildAndPushSourceImage = origBuilder })
			buildAndPushSourceImage = func(context.Context, io.Writer, string, string, string, string) (string, error) {
				t.Fatal("buildAndPushSourceImage must not run when push target collides with metrics collector image")
				return "", nil
			}

			zeroGPUs := 0
			o := defaultRunDispatchOptions()
			o.engine = "job"
			o.profileName = "tau-cpu-smoke"
			o.workspace = "research-workspace"
			o.image = "mcr.microsoft.com/azurelinux/base/python:3.12"
			o.script = "train.py"
			o.jobGPUs = &zeroGPUs
			o.namespace = "test-workspace"
			o.queue = "jobqueue"
			o.dataPVC = "research-pvc"
			o.output = "/data/research-workspace/rl-metrics-collision"
			o.metricsOffloadEnabled = true
			o.metricsOffloadImage = tt.configImage
			o.metricsSessionID = "session-collision"
			o.disableDefaultPriorities = true
			o.source = &runconfig.Source{
				Dir:   srcDir,
				Image: tt.sourceImage,
			}
			attachAuthoritativeProfileForTest(&o)
			setAuthoritativeProfileCardinalityForTest(&o, 0, 1)
			o.selectedWorkloadProfile.ClusterQueue = "test-cluster-queue"

			var stdout, stderr bytes.Buffer
			err := executeRunJob(context.Background(), &stdout, &stderr, &runJobRequest{
				Name:    "rl-metrics-collision",
				Options: resolveRunJobOptions(o),
			}, "tau run --config tau.yaml")
			if err == nil || !strings.Contains(err.Error(), "metrics collector image") {
				t.Fatalf("error = %v, want metrics collector image collision", err)
			}
		})
	}
}

func TestDirectMetricsOffloadImageSelectorMatchesEnvPolicy(t *testing.T) {
	tests := []struct {
		name       string
		configured string
		envValue   string
		want       string
	}{
		{
			name:       "configured image without env override",
			configured: " example.azurecr.io/taugrid/collector:v1.0.0 ",
			want:       "example.azurecr.io/taugrid/collector:v1.0.0",
		},
		{
			name:       "env override takes precedence over configured image",
			configured: "example.azurecr.io/taugrid/collector:v1.0.0",
			envValue:   " example.azurecr.io/taugrid/collector:v2.0.0 ",
			want:       "example.azurecr.io/taugrid/collector:v2.0.0",
		},
		{
			name:       "whitespace env falls back to configured image",
			configured: "example.azurecr.io/taugrid/collector:v1.0.0",
			envValue:   "   ",
			want:       "example.azurecr.io/taugrid/collector:v1.0.0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TAU_METRICS_OFFLOAD_IMAGE", tt.envValue)
			if got := selectDirectMetricsOffloadImage(false, tt.configured); got != "" {
				t.Fatalf("selectDirectMetricsOffloadImage(disabled) = %q, want empty", got)
			}
			gotSelected := selectDirectMetricsOffloadImage(true, tt.configured)
			opts := metricsoffload.Options{Image: tt.configured}
			if err := applyDirectMetricsOffloadEnvPolicy(&opts); err != nil {
				t.Fatalf("applyDirectMetricsOffloadEnvPolicy: %v", err)
			}
			if gotSelected != tt.want || opts.Image != tt.want || gotSelected != opts.Image {
				t.Fatalf("selected=%q policy=%q want=%q", gotSelected, opts.Image, tt.want)
			}
		})
	}
}

func TestRunSourceDirRejectsWorkingDirExcludesInNewRunJobRequest(t *testing.T) {
	options := defaultRunDispatchOptions()
	options.engine = "job"
	options.script = "train.py"
	options.source = &runconfig.Source{
		Dir:   "./src",
		Image: "example.azurecr.io/rl-src:dev",
	}
	options.workingDir = rayProjectWorkingDirectory("", []string{".venv"})

	_, err := newRunJobRequest(options, "rl-excludes")
	if err == nil || !strings.Contains(err.Error(), ".dockerignore") {
		t.Fatalf("newRunJobRequest error = %v, want .dockerignore guidance", err)
	}
}

func TestMultiNodeRunJobUsesInjectedCleanupRunnerWithoutFallback(t *testing.T) {
	var calls []string
	var deleted []runSubmission
	var deletedUIDs []types.UID
	origRunner := newRunJobKubeRunner
	t.Cleanup(func() { newRunJobKubeRunner = origRunner })
	newRunJobKubeRunner = func(string) runSubmissionCleanupRunner {
		return testRunJobCleanupRunner{
			raw: func(_ context.Context, args []string, stdin []byte) (string, error) {
				joined := strings.Join(args, " ")
				calls = append(calls, joined)
				switch {
				case strings.Contains(joined, "get localqueue"):
					return `{"metadata":{"name":"jobqueue","namespace":"test-workspace"},"spec":{"clusterQueue":"test-cluster-queue"},"status":{"conditions":[{"type":"Active","status":"True"}]}}` + "\n", nil
				case strings.Contains(joined, "get clusterqueue"):
					return `{"metadata":{"name":"test-cluster-queue"},"spec":{"resourceGroups":[{"coveredResources":["cpu","memory"],"flavors":[{"name":"default-flavor"}]}]},"status":{"conditions":[{"type":"Active","status":"True"}]}}` + "\n", nil
				case strings.Contains(joined, "get resourceflavor"):
					return `{"metadata":{"name":"default-flavor"},"spec":{}}` + "\n", nil
				case strings.Contains(joined, "create"):
					if strings.Contains(string(stdin), "kind: Service") {
						return "", errors.New("service quota exceeded")
					}
					return "job.batch/mn-job created\n", nil
				case strings.Contains(joined, "get service"):
					return "", errors.New(`Error from server (NotFound): services "mn-job-headless" not found`)
				case strings.Contains(joined, "get job"):
					return fmt.Sprintf(`{"metadata":{"name":"mn-job","uid":"job-uid-123","annotations":{%q:"sub-123"}}}`, workloadmeta.AnnotationSubmissionID) + "\n", nil
				default:
					return "{}\n", nil
				}
			},
			delete: func(_ context.Context, submission runSubmission, uid types.UID) error {
				deleted = append(deleted, submission)
				deletedUIDs = append(deletedUIDs, uid)
				return nil
			},
		}
	}

	dir := t.TempDir()
	script := filepath.Join(dir, "train.py")
	if err := os.WriteFile(script, []byte("print('ok')\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	zeroGPUs := 0
	o := defaultRunDispatchOptions()
	o.engine = "job"
	o.profileName = "tau-cpu-smoke"
	o.image = "mcr.microsoft.com/azurelinux/base/python:3.12"
	o.script = script
	o.launcher = "torchrun"
	o.nodes = 2
	o.jobGPUs = &zeroGPUs
	o.cpuRequest = "100m"
	o.namespace = "test-workspace"
	o.queue = "jobqueue"
	o.submissionID = "sub-123"
	o.disableDefaultPriorities = true
	attachAuthoritativeProfileForTest(&o)
	setAuthoritativeProfileCardinalityForTest(&o, 0, 2)
	o.selectedWorkloadProfile.ClusterQueue = "test-cluster-queue"

	var stdout, stderr bytes.Buffer
	err := executeRunJob(context.Background(), &stdout, &stderr, &runJobRequest{
		Name:    "mn-job",
		Options: resolveRunJobOptions(o),
	}, "tau run --config tau.yaml")
	if err == nil || !strings.Contains(err.Error(), "service quota exceeded") {
		t.Fatalf("error = %v, want service quota exceeded", err)
	}
	if len(deleted) != 1 || deleted[0].Resource != "job" || deleted[0].Name != "mn-job" || deletedUIDs[0] != "job-uid-123" {
		t.Fatalf("cleanup deletes = %+v uids=%+v, want job mn-job with job-uid-123", deleted, deletedUIDs)
	}

	newRunJobKubeRunner = func(string) runSubmissionCleanupRunner {
		return nil
	}
	err = executeRunJob(context.Background(), &stdout, &stderr, &runJobRequest{
		Name:    "mn-job",
		Options: resolveRunJobOptions(o),
	}, "tau run --config tau.yaml")
	if err == nil || !strings.Contains(err.Error(), "runner is required") {
		t.Fatalf("nil runner error = %v, want runner is required", err)
	}
}

func TestRunSourceDirMissingOrNotDirectoryFails(t *testing.T) {
	dir := t.TempDir()
	regularFile := filepath.Join(dir, "not-a-dir.txt")
	if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	emptyDir := filepath.Join(dir, "empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dirEntrypointRoot := filepath.Join(dir, "dir-entrypoint")
	if err := os.MkdirAll(filepath.Join(dirEntrypointRoot, "train.py"), 0o755); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		sourceDir string
		want      string
	}{
		{name: "missing", sourceDir: filepath.Join(dir, "does-not-exist"), want: "run.source.dir"},
		{name: "file", sourceDir: regularFile, want: "not a directory"},
		{name: "missing entrypoint", sourceDir: emptyDir, want: `run.entrypoint "train.py"`},
		{name: "directory entrypoint", sourceDir: dirEntrypointRoot, want: "is a directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			zeroGPUs := 0
			o := defaultRunDispatchOptions()
			o.engine = "job"
			o.profileName = "tau-cpu-smoke"
			o.image = "mcr.microsoft.com/azurelinux/base/python:3.12"
			o.script = "train.py"
			o.jobGPUs = &zeroGPUs
			o.dryRun = "client"
			o.source = &runconfig.Source{Dir: tt.sourceDir, Image: "example.azurecr.io/rl-src:dev"}
			attachAuthoritativeProfileForTest(&o)
			setAuthoritativeProfileCardinalityForTest(&o, 0, 1)

			var stdout, stderr bytes.Buffer
			err := executeRunJob(context.Background(), &stdout, &stderr, &runJobRequest{
				Name:    "bad-dir",
				Options: resolveRunJobOptions(o),
			}, "tau run --dry-run client")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestBuildAndPushSourceImageInvokesDockerBuildx(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wantDigest := "sha256:" + strings.Repeat("b", 64)
	fakeDigest := wantDigest
	var gotArgs []string
	var gotDockerfile string
	origDocker := runSourceImageDocker
	t.Cleanup(func() { runSourceImageDocker = origDocker })
	runSourceImageDocker = func(_ context.Context, _, _ io.Writer, args []string) error {
		gotArgs = append([]string(nil), args...)
		var metaPath, dockerfilePath string
		for i := 0; i < len(args)-1; i++ {
			switch args[i] {
			case "--metadata-file":
				metaPath = args[i+1]
			case "-f":
				dockerfilePath = args[i+1]
			}
		}
		dfBytes, err := os.ReadFile(dockerfilePath)
		if err != nil {
			return err
		}
		gotDockerfile = string(dfBytes)
		return os.WriteFile(metaPath, []byte(fmt.Sprintf(`{"containerimage.digest":%q}`+"\n", fakeDigest)), 0o600)
	}

	var stderr bytes.Buffer
	gotDigest, err := buildAndPushSourceImage(context.Background(), &stderr, srcDir, "example.azurecr.io/rl-src:dev", "/workspace", "train.py")
	if err != nil {
		t.Fatalf("buildAndPushSourceImage: %v", err)
	}
	if gotDigest != wantDigest {
		t.Fatalf("digest = %q, want %q", gotDigest, wantDigest)
	}
	wantDockerfile, err := sourceImageDockerfile("/workspace", "train.py")
	if err != nil {
		t.Fatal(err)
	}
	if gotDockerfile != wantDockerfile {
		t.Fatalf("Dockerfile = %q, want %q", gotDockerfile, wantDockerfile)
	}
	if len(gotArgs) != 12 ||
		gotArgs[0] != "buildx" ||
		gotArgs[1] != "build" ||
		gotArgs[2] != "--platform" ||
		gotArgs[3] != sourceImagePlatforms ||
		gotArgs[4] != "--push" ||
		gotArgs[5] != "--metadata-file" ||
		gotArgs[7] != "-f" ||
		gotArgs[9] != "-t" ||
		gotArgs[10] != "example.azurecr.io/rl-src:dev" ||
		gotArgs[11] != srcDir {
		t.Fatalf("docker args = %q", gotArgs)
	}

	fakeDigest = " "
	if _, err := buildAndPushSourceImage(context.Background(), &stderr, srcDir, "example.azurecr.io/rl-src:dev", "/workspace", "train.py"); err == nil || !strings.Contains(err.Error(), "missing containerimage.digest") {
		t.Fatalf("expected missing digest error, got %v", err)
	}
}

func TestBuildAndPushSourceImageCrossArchitectureBuilderAndWorker(t *testing.T) {
	tests := []struct {
		name        string
		builderArch string
		workerArch  string
	}{
		{name: "arm64 builder targeting amd64 worker", builderArch: "linux/arm64", workerArch: "linux/amd64"},
		{name: "amd64 builder targeting arm64 worker", builderArch: "linux/amd64", workerArch: "linux/arm64"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srcDir := t.TempDir()
			wantDigest := "sha256:" + strings.Repeat("d", 64)
			origDocker := runSourceImageDocker
			t.Cleanup(func() { runSourceImageDocker = origDocker })
			runSourceImageDocker = func(_ context.Context, _, _ io.Writer, args []string) error {
				var platforms, metaPath, dockerfilePath string
				for i := 0; i < len(args)-1; i++ {
					switch args[i] {
					case "--platform":
						platforms = args[i+1]
					case "--metadata-file":
						metaPath = args[i+1]
					case "-f":
						dockerfilePath = args[i+1]
					}
				}
				built := []string{tt.builderArch}
				if platforms != "" {
					built = strings.Split(platforms, ",")
				}
				if !slices.Contains(built, tt.workerArch) {
					return fmt.Errorf("built platforms %v do not include worker architecture %s", built, tt.workerArch)
				}
				dfBytes, err := os.ReadFile(dockerfilePath)
				if err != nil {
					return err
				}
				df := string(dfBytes)
				if !strings.Contains(df, "FROM --platform=$BUILDPLATFORM "+sourceImageBase+" AS stage\nCOPY . "+sourceImageStagePath+"\n") {
					t.Fatalf("Dockerfile must stage checkout in isolated directory %s:\n%s", sourceImageStagePath, df)
				}
				if !strings.Contains(df, "\nFROM "+sourceImageBase+"\nCOPY --from=stage "+sourceImageStagePath+" /opt/rl\n") {
					t.Fatalf("Dockerfile missing target-platform final stage copying from isolated staging dir:\n%s", df)
				}
				return os.WriteFile(metaPath, []byte(fmt.Sprintf(`{"containerimage.digest":%q}`+"\n", wantDigest)), 0o600)
			}

			var stderr bytes.Buffer
			gotDigest, err := buildAndPushSourceImage(context.Background(), &stderr, srcDir, "example.azurecr.io/rl-src:dev", "/opt/rl", "train.py")
			if err != nil {
				t.Fatalf("buildAndPushSourceImage: %v", err)
			}
			if gotDigest != wantDigest {
				t.Fatalf("digest = %q, want %q", gotDigest, wantDigest)
			}
		})
	}
}

func TestSourceImageDockerfileSetsReadableModesPreservingExecutables(t *testing.T) {
	df, err := sourceImageDockerfile("/workspace", "private/helper.py")
	if err != nil {
		t.Fatal(err)
	}
	var runLine string
	for _, line := range strings.Split(df, "\n") {
		if strings.HasPrefix(line, "RUN ") {
			runLine = strings.TrimPrefix(line, "RUN ")
			break
		}
	}
	if runLine == "" {
		t.Fatalf("Dockerfile missing RUN instruction:\n%s", df)
	}
	var argv []string
	if err := json.Unmarshal([]byte(runLine), &argv); err != nil {
		t.Fatalf("parse RUN JSON exec form %q: %v", runLine, err)
	}
	if len(argv) != 6 || argv[0] != "/bin/sh" || argv[1] != "-c" || argv[4] != sourceImageStagePath || argv[5] != "private/helper.py" {
		t.Fatalf("unexpected RUN argv = %q", argv)
	}
	if runtime.GOOS == "windows" {
		return
	}

	root := t.TempDir()
	nestedDir := filepath.Join(root, "private")
	if err := os.MkdirAll(nestedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(root, "config.py")
	if err := os.WriteFile(secretFile, []byte("x = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nestedFile := filepath.Join(nestedDir, "helper.py")
	if err := os.WriteFile(nestedFile, []byte("y = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	execFile := filepath.Join(root, "run.sh")
	if err := os.WriteFile(execFile, []byte("#!/bin/sh\necho ok\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(secretFile, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(nestedFile, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(execFile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(nestedDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(argv[0], argv[1], argv[2], argv[3], root, argv[5])
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("stage script failed: %v\noutput:\n%s", err, string(out))
	}

	checkMode := func(p string, wantPerm os.FileMode) {
		t.Helper()
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != wantPerm {
			t.Fatalf("%s mode = %04o, want %04o", p, got, wantPerm)
		}
	}
	checkMode(nestedDir, 0o755)
	checkMode(secretFile, 0o644)
	checkMode(nestedFile, 0o644)
	checkMode(execFile, 0o755)

	// Simulate .dockerignore excluding the configured entrypoint from the copied build context.
	excludedRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(excludedRoot, "other.py"), []byte("z = 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	excludedCmd := exec.Command(argv[0], argv[1], argv[2], argv[3], excludedRoot, argv[5])
	out, err := excludedCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected stage script to fail when entrypoint is excluded from build context; output:\n%s", string(out))
	}
	if !strings.Contains(string(out), ".dockerignore") || !strings.Contains(string(out), "private/helper.py") {
		t.Fatalf("stage script error = %q, want entrypoint and .dockerignore guidance", string(out))
	}

	// Entrypoint path resolving to a directory in the build context must also fail.
	dirEntrypointRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirEntrypointRoot, "private", "helper.py"), 0o755); err != nil {
		t.Fatal(err)
	}
	dirCmd := exec.Command(argv[0], argv[1], argv[2], argv[3], dirEntrypointRoot, argv[5])
	if out, err := dirCmd.CombinedOutput(); err == nil {
		t.Fatalf("expected stage script to reject directory entrypoint; output:\n%s", string(out))
	}
}

func TestSourceImageDockerfileRejectsUnsafeDestinationPaths(t *testing.T) {
	tests := []struct {
		name       string
		sourcePath string
		want       string
	}{
		{name: "variable expansion", sourcePath: "/opt/$PROJECT/src", want: "variable expansion"},
		{name: "braced variable expansion", sourcePath: "/opt/${PROJECT}/src", want: "variable expansion"},
		{name: "double quotes", sourcePath: `/opt/"proj"/src`, want: "quotes"},
		{name: "single quotes", sourcePath: "/opt/'proj'/src", want: "quotes"},
		{name: "whitespace", sourcePath: "/opt/my project", want: "whitespace"},
		{name: "system path", sourcePath: "/bin", want: "system path /bin"},
		{name: "staging volume", sourcePath: "/tau-source/app", want: "staging volume"},
		{name: "relative path", sourcePath: "opt/src", want: "clean absolute path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := sourceImageDockerfile(tt.sourcePath, "train.py"); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("sourceImageDockerfile(%q) error = %v, want %q", tt.sourcePath, err, tt.want)
			}
		})
	}
}

func TestRunSourceDirRejectsVariableExpansionPathBeforePush(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "train.py"), []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	origRunner := newRunJobKubeRunner
	t.Cleanup(func() { newRunJobKubeRunner = origRunner })
	newRunJobKubeRunner = func(string) runSubmissionCleanupRunner {
		return testRunJobCleanupRunner{
			raw: func(_ context.Context, args []string, _ []byte) (string, error) {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "get localqueue") {
					return `{"metadata":{"name":"jobqueue","namespace":"test-workspace"},"spec":{"clusterQueue":"test-cluster-queue"},"status":{"conditions":[{"type":"Active","status":"True"}]}}` + "\n", nil
				}
				if strings.Contains(joined, "create") || strings.Contains(joined, "apply") {
					t.Fatalf("must not submit Job when run.source.path contains variable expansion: %s", joined)
				}
				return "{}\n", nil
			},
		}
	}

	origBuilder := buildAndPushSourceImage
	t.Cleanup(func() { buildAndPushSourceImage = origBuilder })
	buildAndPushSourceImage = func(context.Context, io.Writer, string, string, string, string) (string, error) {
		t.Fatal("buildAndPushSourceImage must not run when run.source.path contains variable expansion")
		return "", nil
	}

	zeroGPUs := 0
	o := defaultRunDispatchOptions()
	o.engine = "job"
	o.profileName = "tau-cpu-smoke"
	o.image = "mcr.microsoft.com/azurelinux/base/python:3.12"
	o.script = "train.py"
	o.jobGPUs = &zeroGPUs
	o.namespace = "test-workspace"
	o.queue = "jobqueue"
	o.disableDefaultPriorities = true
	o.source = &runconfig.Source{
		Dir:   srcDir,
		Image: "example.azurecr.io/rl-src:dev",
		Path:  "/opt/$PROJECT/src",
	}
	attachAuthoritativeProfileForTest(&o)
	setAuthoritativeProfileCardinalityForTest(&o, 0, 1)
	o.selectedWorkloadProfile.ClusterQueue = "test-cluster-queue"

	var stdout, stderr bytes.Buffer
	err := executeRunJob(context.Background(), &stdout, &stderr, &runJobRequest{
		Name:    "rl-var-path",
		Options: resolveRunJobOptions(o),
	}, "tau run --config tau.yaml")
	if err == nil || !strings.Contains(err.Error(), "variable expansion") {
		t.Fatalf("error = %v, want variable expansion rejection", err)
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
