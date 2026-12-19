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
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/client-go/dynamic"

	"github.com/Azure/taugrid/cli/internal/metricsoffload"
	"github.com/Azure/taugrid/cli/internal/raylogoffload"
	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/cli/internal/workspaceconnection"
	"github.com/Azure/taugrid/core/kube"
)

func marshalJobLogPodList(t *testing.T, pods ...jobLogPod) string {
	t.Helper()
	raw, err := json.Marshal(jobLogPodList{Items: pods})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func makeJobLogPod(name, phase string, annotations map[string]string, initSpecs, containerSpecs []string, initStatuses, containerStatuses []jobLogContainerStatus) jobLogPod {
	var pod jobLogPod
	pod.Metadata.Name = name
	pod.Metadata.Annotations = annotations
	for _, n := range initSpecs {
		pod.Spec.InitContainers = append(pod.Spec.InitContainers, jobLogContainerSpec{Name: n})
	}
	for _, n := range containerSpecs {
		pod.Spec.Containers = append(pod.Spec.Containers, jobLogContainerSpec{Name: n})
	}
	pod.Status.Phase = phase
	pod.Status.InitContainerStatuses = initStatuses
	pod.Status.ContainerStatuses = containerStatuses
	return pod
}

func waitingContainerStatus(name, reason, message string) jobLogContainerStatus {
	var cs jobLogContainerStatus
	cs.Name = name
	cs.State.Waiting = &struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}{Reason: reason, Message: message}
	return cs
}

func runningContainerStatus(name string) jobLogContainerStatus {
	var cs jobLogContainerStatus
	cs.Name = name
	cs.State.Running = &struct {
		StartedAt string `json:"startedAt"`
	}{StartedAt: "2026-12-15T00:00:00Z"}
	return cs
}

func terminatedContainerStatus(name string, exitCode int32, reason, message string) jobLogContainerStatus {
	var cs jobLogContainerStatus
	cs.Name = name
	cs.State.Terminated = &struct {
		Reason   string `json:"reason"`
		Message  string `json:"message"`
		ExitCode int32  `json:"exitCode"`
	}{Reason: reason, Message: message, ExitCode: exitCode}
	return cs
}

func TestWaitForJobLogPodWaitsThroughPendingInitContainerCreatingToRunning(t *testing.T) {
	states := []string{
		marshalJobLogPodList(t),
		marshalJobLogPodList(t, makeJobLogPod(
			"train-001-abc", "Pending", nil,
			[]string{"tau-source"}, []string{"main"},
			nil, nil,
		)),
		marshalJobLogPodList(t, makeJobLogPod(
			"train-001-abc", "Pending", nil,
			[]string{"tau-source"}, []string{"main"},
			[]jobLogContainerStatus{runningContainerStatus("tau-source")},
			[]jobLogContainerStatus{waitingContainerStatus("main", "PodInitializing", "")},
		)),
		marshalJobLogPodList(t, makeJobLogPod(
			"train-001-abc", "Pending", nil,
			[]string{"tau-source"}, []string{"main"},
			[]jobLogContainerStatus{terminatedContainerStatus("tau-source", 0, "Completed", "")},
			[]jobLogContainerStatus{waitingContainerStatus("main", "ContainerCreating", "")},
		)),
		marshalJobLogPodList(t, makeJobLogPod(
			"train-001-abc", "Running", nil,
			[]string{"tau-source"}, []string{"main"},
			[]jobLogContainerStatus{terminatedContainerStatus("tau-source", 0, "Completed", "")},
			[]jobLogContainerStatus{runningContainerStatus("main")},
		)),
	}

	var podQueries int
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "get pods -l job-name=train-001 -o json"):
			idx := podQueries
			if idx >= len(states) {
				idx = len(states) - 1
			}
			podQueries++
			return states[idx], nil
		case strings.Contains(joined, "get job train-001"):
			return "job.batch/train-001", nil
		default:
			t.Fatalf("unexpected args: %v", args)
			return "", nil
		}
	})

	var errOut bytes.Buffer
	resolved, err := waitForJobLogPod(context.Background(), runner, "ray", "train-001", runLogsOptions{
		ErrOut: &errOut,
	}, time.Millisecond)
	if err != nil {
		t.Fatalf("waitForJobLogPod: %v", err)
	}
	if resolved != "" {
		t.Fatalf("resolved container = %q, want empty for single-container pod", resolved)
	}
	if podQueries != len(states) {
		t.Fatalf("pod queries = %d, want %d", podQueries, len(states))
	}
	stderr := errOut.String()
	for _, want := range []string{
		"waiting for batch Job train-001 pod to be created",
		"waiting for pod train-001-abc (Pending)",
		"init container tau-source running",
		"main: ContainerCreating",
	} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr %q missing %q", stderr, want)
		}
	}
}

func TestWaitForJobLogPodReturnsNotFoundWhenJobDisappears(t *testing.T) {
	runner := rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "get pods"):
			return `{"items":[]}`, nil
		case strings.Contains(joined, "get job missing-job"):
			return "", nil
		default:
			t.Fatalf("unexpected args: %v", args)
			return "", nil
		}
	})
	_, err := waitForJobLogPod(context.Background(), runner, "ray", "missing-job", runLogsOptions{}, time.Millisecond)
	if !errors.Is(err, errJobLogTargetNotFound) {
		t.Fatalf("error = %v, want errJobLogTargetNotFound", err)
	}
}

func TestWaitForJobLogPodSucceedsWhenContainerAlreadyTerminated(t *testing.T) {
	pod := makeJobLogPod(
		"fast-job-abc", "Succeeded", nil,
		nil, []string{"main"},
		nil, []jobLogContainerStatus{terminatedContainerStatus("main", 0, "Completed", "")},
	)
	runner := rawRunnerFunc(func(context.Context, []string, []byte) (string, error) {
		return marshalJobLogPodList(t, pod), nil
	})
	var errOut bytes.Buffer
	resolved, err := waitForJobLogPod(context.Background(), runner, "ray", "fast-job", runLogsOptions{ErrOut: &errOut}, time.Millisecond)
	if err != nil {
		t.Fatalf("waitForJobLogPod: %v", err)
	}
	if resolved != "" {
		t.Fatalf("resolved = %q, want empty", resolved)
	}
	if errOut.Len() != 0 {
		t.Fatalf("expected no waiting status on immediately ready pod, got %q", errOut.String())
	}
}

func TestWaitForJobLogPodFailsOnTerminalWaitingErrors(t *testing.T) {
	tests := []struct {
		name      string
		pod       jobLogPod
		opts      runLogsOptions
		wantParts []string
	}{
		{
			name: "CreateContainerConfigError on main container",
			pod: makeJobLogPod(
				"bad-cfg-abc", "Pending", nil,
				nil, []string{"main"},
				nil, []jobLogContainerStatus{
					waitingContainerStatus("main", "CreateContainerConfigError", `secret "missing-secret" not found`),
				},
			),
			wantParts: []string{"bad-cfg-abc", "container main", "CreateContainerConfigError", "missing-secret"},
		},
		{
			name: "InvalidImageName on main container",
			pod: makeJobLogPod(
				"bad-img-abc", "Pending", nil,
				nil, []string{"main"},
				nil, []jobLogContainerStatus{
					waitingContainerStatus("main", "InvalidImageName", "Failed to apply default image tag"),
				},
			),
			wantParts: []string{"bad-img-abc", "container main", "InvalidImageName", "Failed to apply default image tag"},
		},
		{
			name: "CreateContainerError on init container",
			pod: makeJobLogPod(
				"bad-init-abc", "Pending", nil,
				[]string{"tau-source"}, []string{"main"},
				[]jobLogContainerStatus{
					waitingContainerStatus("tau-source", "CreateContainerError", "failed to create containerd task"),
				},
				[]jobLogContainerStatus{
					waitingContainerStatus("main", "PodInitializing", ""),
				},
			),
			wantParts: []string{"bad-init-abc", "init container tau-source", "CreateContainerError", "containerd task"},
		},
		{
			name: "Failed pod with non-zero init container exit",
			pod: makeJobLogPod(
				"init-fail-abc", "Failed", nil,
				[]string{"tau-source"}, []string{"main"},
				[]jobLogContainerStatus{
					terminatedContainerStatus("tau-source", 1, "Error", "cp: source missing"),
				},
				[]jobLogContainerStatus{
					waitingContainerStatus("main", "PodInitializing", ""),
				},
			),
			wantParts: []string{"init-fail-abc", "init container tau-source", "exited with code 1", "source missing"},
		},
		{
			name: "Requested container does not exist",
			pod: makeJobLogPod(
				"train-abc", "Running", nil,
				nil, []string{"main"},
				nil, []jobLogContainerStatus{runningContainerStatus("main")},
			),
			opts:      runLogsOptions{Container: "nonexistent"},
			wantParts: []string{`container "nonexistent" not found`, "train-abc"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := rawRunnerFunc(func(context.Context, []string, []byte) (string, error) {
				return marshalJobLogPodList(t, tc.pod), nil
			})
			_, err := waitForJobLogPod(context.Background(), runner, "ray", "job-x", tc.opts, time.Millisecond)
			if err == nil {
				t.Fatal("expected terminal error, got nil")
			}
			for _, want := range tc.wantParts {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q missing %q", err, want)
				}
			}
		})
	}
}

func TestWaitForJobLogPodMultiContainerResolution(t *testing.T) {
	tests := []struct {
		name          string
		pod           jobLogPod
		opts          runLogsOptions
		wantContainer string
	}{
		{
			name: "defaults to primary workload container when metrics-offload sidecar present",
			pod: makeJobLogPod(
				"metrics-job-abc", "Running", nil,
				nil, []string{"main", metricsoffload.SidecarContainerName},
				nil, []jobLogContainerStatus{
					runningContainerStatus("main"),
					waitingContainerStatus(metricsoffload.SidecarContainerName, "ContainerCreating", ""),
				},
			),
			wantContainer: "main",
		},
		{
			name: "skips metrics-offload even when listed first in pod spec",
			pod: makeJobLogPod(
				"sidecar-first-abc", "Running", nil,
				nil, []string{metricsoffload.SidecarContainerName, "trainer"},
				nil, []jobLogContainerStatus{
					runningContainerStatus(metricsoffload.SidecarContainerName),
					runningContainerStatus("trainer"),
				},
			),
			wantContainer: "trainer",
		},
		{
			name: "respects kubectl default-container annotation",
			pod: makeJobLogPod(
				"annotated-abc", "Running",
				map[string]string{defaultContainerAnnotation: "worker"},
				nil, []string{"helper", "worker"},
				nil, []jobLogContainerStatus{
					runningContainerStatus("helper"),
					runningContainerStatus("worker"),
				},
			),
			wantContainer: "worker",
		},
		{
			name: "respects explicit sidecar container selection",
			pod: makeJobLogPod(
				"metrics-job-abc", "Running", nil,
				nil, []string{"main", metricsoffload.SidecarContainerName},
				nil, []jobLogContainerStatus{
					waitingContainerStatus("main", "ContainerCreating", ""),
					runningContainerStatus(metricsoffload.SidecarContainerName),
				},
			),
			opts:          runLogsOptions{Container: metricsoffload.SidecarContainerName},
			wantContainer: metricsoffload.SidecarContainerName,
		},
		{
			name: "respects explicit init container selection",
			pod: makeJobLogPod(
				"init-job-abc", "Pending", nil,
				[]string{"tau-source"}, []string{"main"},
				[]jobLogContainerStatus{runningContainerStatus("tau-source")},
				[]jobLogContainerStatus{waitingContainerStatus("main", "PodInitializing", "")},
			),
			opts:          runLogsOptions{Container: "tau-source"},
			wantContainer: "tau-source",
		},
		{
			name: "respects --all-containers when every container is ready",
			pod: makeJobLogPod(
				"all-job-abc", "Running", nil,
				nil, []string{"main", metricsoffload.SidecarContainerName},
				nil, []jobLogContainerStatus{
					runningContainerStatus("main"),
					runningContainerStatus(metricsoffload.SidecarContainerName),
				},
			),
			opts:          runLogsOptions{AllContainers: true},
			wantContainer: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := rawRunnerFunc(func(context.Context, []string, []byte) (string, error) {
				return marshalJobLogPodList(t, tc.pod), nil
			})
			got, err := waitForJobLogPod(context.Background(), runner, "ray", "job-x", tc.opts, time.Millisecond)
			if err != nil {
				t.Fatalf("waitForJobLogPod: %v", err)
			}
			if got != tc.wantContainer {
				t.Fatalf("resolved container = %q, want %q", got, tc.wantContainer)
			}
		})
	}
}

func TestLocalJobLogsFollowSelectsPrimaryContainerForMultiContainerPod(t *testing.T) {
	podJSON := marshalJobLogPodList(t, makeJobLogPod(
		"metrics-job-abc", "Running", nil,
		nil, []string{"main", metricsoffload.SidecarContainerName},
		nil, []jobLogContainerStatus{
			runningContainerStatus("main"),
			runningContainerStatus(metricsoffload.SidecarContainerName),
		},
	))
	r := fakeKubectlRunner(t, `#!/bin/sh
case "$*" in
  *"get pods -l job-name=metrics-job -o json"*)
    printf '%s\n' '`+podJSON+`' ;;
  *"logs -l job-name=metrics-job -c main -f --tail=-1"*)
    printf 'epoch 1 loss=0.42\n' ;;
  *) echo "unexpected: $*" >&2; exit 3 ;;
esac
`)
	var out, errOut bytes.Buffer
	opts := runLogsOptions{
		Follow: true,
		Tail:   -1,
		ErrOut: &errOut,
	}
	if err := localJobLogsFollow(context.Background(), r, "ray", "metrics-job", opts, &out); err != nil {
		t.Fatalf("localJobLogsFollow: %v", err)
	}
	if out.String() != "epoch 1 loss=0.42\n" {
		t.Fatalf("stdout = %q, want pure log line", out.String())
	}
	if errOut.Len() != 0 {
		t.Fatalf("stderr = %q, want empty when immediately ready", errOut.String())
	}
}

func TestLocalJobLogsFollowWaitsForContainerCreatingThenStreamsPureStdout(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "poll-count")
	creatingJSON := marshalJobLogPodList(t, makeJobLogPod(
		"train-001-abc", "Pending", nil,
		nil, []string{"main"},
		nil, []jobLogContainerStatus{waitingContainerStatus("main", "ContainerCreating", "")},
	))
	runningJSON := marshalJobLogPodList(t, makeJobLogPod(
		"train-001-abc", "Running", nil,
		nil, []string{"main"},
		nil, []jobLogContainerStatus{runningContainerStatus("main")},
	))
	r := fakeKubectlRunner(t, `#!/bin/sh
case "$*" in
  *"get pods -l job-name=train-001 -o json"*)
    if [ ! -f "`+stateFile+`" ]; then
      : > "`+stateFile+`"
      printf '%s\n' '`+creatingJSON+`'
    else
      printf '%s\n' '`+runningJSON+`'
    fi ;;
  *"logs -l job-name=train-001 -f --tail=-1"*)
    printf 'step 1\nstep 2\n' ;;
  *) echo "unexpected: $*" >&2; exit 3 ;;
esac
`)
	var out, errOut bytes.Buffer
	opts := runLogsOptions{
		Follow: true,
		Tail:   -1,
		ErrOut: &errOut,
	}
	if err := localJobLogsFollow(context.Background(), r, "ray", "train-001", opts, &out); err != nil {
		t.Fatalf("localJobLogsFollow: %v", err)
	}
	if out.String() != "step 1\nstep 2\n" {
		t.Fatalf("stdout = %q, want pure log output", out.String())
	}
	if !strings.Contains(errOut.String(), "ContainerCreating") {
		t.Fatalf("stderr = %q, want waiting status on stderr", errOut.String())
	}
}

func TestRayJobFollowWaitsUntilDriverReadyThenStreams(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "ray-poll")
	r := fakeKubectlRunner(t, `#!/bin/sh
case "$*" in
  *status.jobId*)
    if [ ! -f "`+stateFile+`" ]; then
      : > "`+stateFile+`"
      exit 0
    fi
    printf '%s' 'raysubmit_abc123' ;;
  *status.jobDeploymentStatus*)
    printf 'Initializing\nPENDING' ;;
  *status.rayClusterName*)
    printf '%s' 'demo-train-tzqst' ;;
  *"get pods"*)
    printf '%s' 'demo-train-tzqst-head-v7ctq' ;;
  *"`+raylogoffload.SidecarContainerName+` --tail=-1 -f"*)
    printf 'ray driver line 1\n' ;;
  *) echo "unexpected: $*" >&2; exit 3 ;;
esac
`)
	var out, errOut bytes.Buffer
	if err := rayJobFollowWithOptions(context.Background(), r, "ray", "demo-train", -1, &out, &errOut, time.Millisecond); err != nil {
		t.Fatalf("rayJobFollowWithOptions: %v", err)
	}
	if out.String() != "ray driver line 1\n" {
		t.Fatalf("stdout = %q", out.String())
	}
	if !strings.Contains(errOut.String(), "waiting for RayJob demo-train") {
		t.Fatalf("stderr = %q", errOut.String())
	}
}

func TestRayJobFollowStopsWaitingWhenRayJobIsTerminal(t *testing.T) {
	r := fakeKubectlRunner(t, `#!/bin/sh
case "$*" in
  *status.jobId*)
    printf '%s' 'raysubmit_abc123' ;;
  *status.rayClusterName*)
    printf '%s' 'demo-train-tzqst' ;;
  *"get pods"*)
    exit 0 ;;
  *status.jobDeploymentStatus*)
    printf 'Complete\nSUCCEEDED' ;;
  *) echo "unexpected: $*" >&2; exit 3 ;;
esac
`)
	err := rayJobFollowWithOptions(context.Background(), r, "ray", "demo-train", -1, &bytes.Buffer{}, &bytes.Buffer{}, time.Millisecond)
	if !errors.Is(err, errRayJobNotReady) {
		t.Fatalf("error = %v, want errRayJobNotReady", err)
	}
}

func TestRunCmdRegistersFollowFlag(t *testing.T) {
	cmd := newRunCmd()
	flag := cmd.Flags().Lookup("follow")
	if flag == nil {
		t.Fatal("tau run missing --follow flag")
	}
	if flag.Shorthand != "f" {
		t.Fatalf("--follow shorthand = %q, want f", flag.Shorthand)
	}
	if flag.DefValue != "false" {
		t.Fatalf("--follow default = %q, want false", flag.DefValue)
	}
	if !strings.Contains(cmd.Example, "tau run train -f") {
		t.Fatalf("tau run examples missing -f example:\n%s", cmd.Example)
	}
}

func TestRunFollowRejectsDryRun(t *testing.T) {
	for _, dryRunMode := range []string{"client", "server"} {
		t.Run(dryRunMode, func(t *testing.T) {
			cmd := newRunCmd()
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs([]string{"--dry-run=" + dryRunMode, "-f"})
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), "--follow cannot be used with --dry-run") {
				t.Fatalf("error = %v, want --follow/--dry-run conflict", err)
			}
		})
	}
}

func TestRunFollowRejectsMaxRetries(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "train.sh"), []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "tau.yaml")
	if err := os.WriteFile(config, []byte(`name: retry-follow
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
resilience:
  max_retries: 2
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := newRunCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--config", config, "--follow"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "resilience.max_retries > 0") {
		t.Fatalf("error = %v, want max_retries conflict", err)
	}
}

func installFakeRunSubmitKubectl(t *testing.T, jobName string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake kubectl uses a POSIX shell script")
	}
	binDir := t.TempDir()
	kubectlPath := filepath.Join(binDir, "kubectl")
	script := `#!/bin/sh
case "$*" in
  *"get workloadpriorityclass.kueue.x-k8s.io "*|*"get priorityclass "*)
    printf 'taugrid-default\n' ;;
  *localqueue*)
    printf '{"metadata":{"name":"jobqueue"},"spec":{"clusterQueue":"gpu-cq"},"status":{"conditions":[{"type":"Active","status":"True"}]}}\n' ;;
  *clusterqueue*)
    printf '{"metadata":{"name":"gpu-cq"},"spec":{"resourceGroups":[{"coveredResources":["cpu","memory","nvidia.com/gpu"],"flavors":[{"name":"gpu-flavor","resources":[{"name":"cpu","nominalQuota":"16"},{"name":"memory","nominalQuota":"64Gi"},{"name":"nvidia.com/gpu","nominalQuota":"8"}]}]}]},"status":{"conditions":[{"type":"Active","status":"True"}]}}\n' ;;
  *resourceflavor*)
    printf '{"metadata":{"name":"gpu-flavor"},"spec":{"topologyName":"default"}}\n' ;;
  *"create -n alpha -f -"*)
    printf 'job.batch/` + jobName + ` created\n' ;;
  *)
    echo "unexpected kubectl: $*" >&2
    exit 1 ;;
esac
`
	if err := os.WriteFile(kubectlPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestRunFollowStreamsLogsAfterSubmission(t *testing.T) {
	installFakeRunSubmitKubectl(t, "follow-demo")

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "train.sh"), []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "tau.yaml")
	if err := os.WriteFile(config, []byte(`name: follow-demo
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  profile: research-1gpu
  namespace: alpha
  team: research
  lane: training
`), 0o644); err != nil {
		t.Fatal(err)
	}

	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace:       "sample",
		WorkspaceUID:    "workspace-uid",
		ContextName:     "connected-context",
		Namespace:       "alpha",
		Queue:           "jobqueue",
		SystemNamespace: "verified-system",
	}}
	originalWorkspaceFetcher := fetchRunWorkspace
	fetchRunWorkspace = func(_ *cobra.Command, _, _, _ string) (tauworkspace.Workspace, error) {
		workspace := readyWorkspace()
		workspace.Metadata.UID = "workspace-uid"
		workspace.Spec.Target.Namespace = "alpha"
		workspace.Spec.Queue = "jobqueue"
		workspace.Status.Target.ResolvedNamespace = "alpha"
		workspace.Status.Queue.LocalQueue = "jobqueue"
		return workspace, nil
	}
	t.Cleanup(func() { fetchRunWorkspace = originalWorkspaceFetcher })

	originalClient := newClusterProfileClient
	newClusterProfileClient = func(string) (dynamic.Interface, error) {
		return readyClusterProfileClient(t, 9, false), nil
	}
	t.Cleanup(func() { newClusterProfileClient = originalClient })

	var (
		followCalled bool
		gotRunner    *kube.Runner
		gotName      string
		gotOpts      runLogsOptions
	)
	originalFollow := followSubmittedRunLogs
	followSubmittedRunLogs = func(ctx context.Context, out io.Writer, r *kube.Runner, name string, opts runLogsOptions) error {
		followCalled = true
		gotRunner = r
		gotName = name
		gotOpts = opts
		_, err := io.WriteString(out, "streamed training output\n")
		return err
	}
	t.Cleanup(func() { followSubmittedRunLogs = originalFollow })

	cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer { return ensurer })
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--config", config, "-f"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("tau run -f: %v\nstderr:\n%s", err, stderr.String())
	}
	if !followCalled {
		t.Fatal("expected followSubmittedRunLogs to be invoked")
	}
	if gotName != "follow-demo" {
		t.Fatalf("follow name = %q, want follow-demo", gotName)
	}
	if gotOpts.Namespace != "alpha" {
		t.Fatalf("follow namespace = %q, want alpha", gotOpts.Namespace)
	}
	if gotOpts.SystemNamespace != "verified-system" {
		t.Fatalf("follow systemNamespace = %q, want verified-system", gotOpts.SystemNamespace)
	}
	if !gotOpts.Follow || gotOpts.Tail != -1 {
		t.Fatalf("follow opts = Follow:%v Tail:%d, want Follow:true Tail:-1", gotOpts.Follow, gotOpts.Tail)
	}
	if gotOpts.ErrOut != &stderr {
		t.Fatal("expected follow opts ErrOut to be wired to command stderr")
	}
	if gotRunner == nil || gotRunner.Context != "connected-context" {
		t.Fatalf("follow runner = %#v, want context connected-context", gotRunner)
	}
	output := stdout.String()
	summaryIdx := strings.Index(output, "submitted follow-demo")
	logsIdx := strings.Index(output, "streamed training output\n")
	if summaryIdx < 0 || logsIdx < 0 || summaryIdx >= logsIdx {
		t.Fatalf("expected submission summary before streamed logs, got:\n%s", output)
	}
}

func TestRunFollowRespectsContextCancellation(t *testing.T) {
	installFakeRunSubmitKubectl(t, "cancel-demo")

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "train.sh"), []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "tau.yaml")
	if err := os.WriteFile(config, []byte(`name: cancel-demo
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  profile: research-1gpu
  namespace: alpha
  team: research
  lane: training
`), 0o644); err != nil {
		t.Fatal(err)
	}

	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace:    "sample",
		WorkspaceUID: "workspace-uid",
		ContextName:  "connected-context",
		Namespace:    "alpha",
		Queue:        "jobqueue",
	}}
	originalWorkspaceFetcher := fetchRunWorkspace
	fetchRunWorkspace = func(_ *cobra.Command, _, _, _ string) (tauworkspace.Workspace, error) {
		workspace := readyWorkspace()
		workspace.Metadata.UID = "workspace-uid"
		workspace.Spec.Target.Namespace = "alpha"
		workspace.Spec.Queue = "jobqueue"
		workspace.Status.Target.ResolvedNamespace = "alpha"
		workspace.Status.Queue.LocalQueue = "jobqueue"
		return workspace, nil
	}
	t.Cleanup(func() { fetchRunWorkspace = originalWorkspaceFetcher })

	originalClient := newClusterProfileClient
	newClusterProfileClient = func(string) (dynamic.Interface, error) {
		return readyClusterProfileClient(t, 9, false), nil
	}
	t.Cleanup(func() { newClusterProfileClient = originalClient })

	ctx, cancel := context.WithCancel(context.Background())
	originalFollow := followSubmittedRunLogs
	followSubmittedRunLogs = func(followCtx context.Context, _ io.Writer, _ *kube.Runner, _ string, _ runLogsOptions) error {
		cancel()
		<-followCtx.Done()
		return followCtx.Err()
	}
	t.Cleanup(func() { followSubmittedRunLogs = originalFollow })

	cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer { return ensurer })
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--config", config, "-f"})
	err := cmd.ExecuteContext(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

func TestWaitForJobLogPodAllContainersWaitsForEveryContainer(t *testing.T) {
	states := []string{
		marshalJobLogPodList(t, makeJobLogPod(
			"metrics-job-abc", "Running", nil,
			nil, []string{"main", metricsoffload.SidecarContainerName},
			nil, []jobLogContainerStatus{
				runningContainerStatus("main"),
				waitingContainerStatus(metricsoffload.SidecarContainerName, "ContainerCreating", ""),
			},
		)),
		marshalJobLogPodList(t, makeJobLogPod(
			"metrics-job-abc", "Running", nil,
			nil, []string{"main", metricsoffload.SidecarContainerName},
			nil, []jobLogContainerStatus{
				runningContainerStatus("main"),
				runningContainerStatus(metricsoffload.SidecarContainerName),
			},
		)),
	}
	var calls int
	runner := rawRunnerFunc(func(context.Context, []string, []byte) (string, error) {
		raw := states[min(calls, len(states)-1)]
		calls++
		return raw, nil
	})
	got, err := waitForJobLogPod(context.Background(), runner, "ray", "metrics-job", runLogsOptions{AllContainers: true}, time.Millisecond)
	if err != nil {
		t.Fatalf("waitForJobLogPod: %v", err)
	}
	if got != "" || calls != 2 {
		t.Fatalf("resolved=%q calls=%d, want empty container and 2 polls", got, calls)
	}
}

func TestWaitForJobLogPodKeepsWaitingWhenReplacementPodIsStarting(t *testing.T) {
	failedPod := makeJobLogPod(
		"retry-job-old", "Failed", nil,
		[]string{"tau-source"}, []string{"main"},
		[]jobLogContainerStatus{terminatedContainerStatus("tau-source", 1, "Error", "transient")},
		[]jobLogContainerStatus{waitingContainerStatus("main", "PodInitializing", "")},
	)
	states := []string{
		marshalJobLogPodList(t, failedPod, makeJobLogPod(
			"retry-job-new", "Pending", nil,
			[]string{"tau-source"}, []string{"main"},
			[]jobLogContainerStatus{terminatedContainerStatus("tau-source", 0, "Completed", "")},
			[]jobLogContainerStatus{waitingContainerStatus("main", "ContainerCreating", "")},
		)),
		marshalJobLogPodList(t, failedPod, makeJobLogPod(
			"retry-job-new", "Running", nil,
			[]string{"tau-source"}, []string{"main"},
			[]jobLogContainerStatus{terminatedContainerStatus("tau-source", 0, "Completed", "")},
			[]jobLogContainerStatus{runningContainerStatus("main")},
		)),
	}
	var calls int
	runner := rawRunnerFunc(func(context.Context, []string, []byte) (string, error) {
		raw := states[min(calls, len(states)-1)]
		calls++
		return raw, nil
	})
	if _, err := waitForJobLogPod(context.Background(), runner, "ray", "retry-job", runLogsOptions{}, time.Millisecond); err != nil {
		t.Fatalf("waitForJobLogPod: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestWaitForJobLogPodPreviousAcceptsLastTerminatedState(t *testing.T) {
	cs := waitingContainerStatus("main", "CrashLoopBackOff", "back-off restarting failed container")
	cs.LastState.Terminated = &struct {
		Reason   string `json:"reason"`
		Message  string `json:"message"`
		ExitCode int32  `json:"exitCode"`
	}{Reason: "Error", ExitCode: 1}
	pod := makeJobLogPod("crash-job-abc", "Running", nil, nil, []string{"main"}, nil, []jobLogContainerStatus{cs})
	runner := rawRunnerFunc(func(context.Context, []string, []byte) (string, error) {
		return marshalJobLogPodList(t, pod), nil
	})
	if _, err := waitForJobLogPod(context.Background(), runner, "ray", "crash-job", runLogsOptions{Previous: true}, time.Millisecond); err != nil {
		t.Fatalf("waitForJobLogPod(--previous): %v", err)
	}
}

func TestResolvedRunTargetExposesRunName(t *testing.T) {
	jobTarget := &runJobRequest{Name: "job-a"}
	rayTarget := &runRayJobRequest{Name: "ray-a"}
	managedTarget := &runManagedWorkflowRequest{submittedName: "managed-a"}
	var targets []resolvedRunTarget = []resolvedRunTarget{jobTarget, rayTarget, managedTarget}
	want := []string{"job-a", "ray-a", "managed-a"}
	for i, target := range targets {
		if got := target.runName(); got != want[i] {
			t.Fatalf("targets[%d].runName() = %q, want %q", i, got, want[i])
		}
	}
}
