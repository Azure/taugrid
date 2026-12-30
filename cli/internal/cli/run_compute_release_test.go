// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Azure/taugrid/core/status"
)

type computeReleaseRunner struct {
	clusters    []string
	pods        []string
	jobPods     []string
	calls       []string
	polls       int
	jobPodPolls int
	onPoll      func(r *computeReleaseRunner, poll int)
	onJobPoll   func(r *computeReleaseRunner, poll int)
	errs        map[string]error
}

func (r *computeReleaseRunner) Raw(_ context.Context, args []string, _ []byte) (string, error) {
	joined := strings.Join(args, " ")
	r.calls = append(r.calls, joined)
	for fragment, err := range r.errs {
		if strings.Contains(joined, fragment) {
			return "", err
		}
	}
	switch {
	case strings.Contains(joined, "get rayclusters.ray.io"):
		if r.onPoll != nil {
			r.onPoll(r, r.polls)
		}
		r.polls++
		return jsonList(r.clusters), nil
	case strings.Contains(joined, "get pods -l "+jobNameLabel+"="):
		if r.onJobPoll != nil {
			r.onJobPoll(r, r.jobPodPolls)
		}
		r.jobPodPolls++
		return jsonList(r.jobPods), nil
	case strings.Contains(joined, "get pods"):
		return jsonList(r.pods), nil
	}
	return "", errors.New("unexpected kubectl args: " + joined)
}

func (r *computeReleaseRunner) sawCall(fragment string) bool {
	for _, c := range r.calls {
		if strings.Contains(c, fragment) {
			return true
		}
	}
	return false
}

func jsonList(items []string) string {
	return `{"items":[` + strings.Join(items, ",") + `]}`
}

func rayClusterJSON(name, origin string) string {
	return `{"metadata":{"name":"` + name + `","labels":{"` + rayOriginLabel + `":"` + origin + `"}}}`
}

func rayPodJSON(name, cluster, node string) string {
	return `{"metadata":{"name":"` + name + `","labels":{"` + rayClusterLabel + `":"` + cluster + `"}},` +
		`"spec":{"nodeName":"` + node + `"},"status":{"phase":"Running"}}`
}

func jobPodJSON(name, job, node, phase string, terminating bool) string {
	deletion := ""
	if terminating {
		deletion = `,"deletionTimestamp":"2026-12-16T00:00:00Z"`
	}
	return `{"metadata":{"name":"` + name + `"` + deletion + `,"labels":{"` + jobNameLabel + `":"` + job + `","` + batchJobNameLabel + `":"` + job + `"}},` +
		`"spec":{"nodeName":"` + node + `"},"status":{"phase":"` + phase + `"}}`
}

func testComputeReleaseHooks() computeReleaseHooks {
	now := time.Unix(0, 0)
	return computeReleaseHooks{
		wait: func(_ context.Context, d time.Duration) error {
			now = now.Add(d)
			return nil
		},
		now: func() time.Time { return now },
	}
}

func TestWaitForComputeRelease_BlocksUntilPodsAreActuallyGone(t *testing.T) {
	r := &computeReleaseRunner{
		clusters: []string{rayClusterJSON("run-a-raycluster", "run-a")},
		pods: []string{
			rayPodJSON("head", "run-a-raycluster", "node-1"),
			rayPodJSON("worker-0", "run-a-raycluster", "node-1"),
		},
		onPoll: func(r *computeReleaseRunner, poll int) {
			if poll == 1 {
				r.clusters = nil
			}
			if poll == 2 {
				r.pods = nil
			}
		},
	}
	var out strings.Builder
	err := waitForComputeRelease(context.Background(), r, "ray", "run-a", "run-a-raycluster", &out,
		computeReleaseOptions{Enabled: true, Wait: true, Timeout: time.Minute, Interval: time.Second},
		testComputeReleaseHooks())
	if err != nil {
		t.Fatalf("waitForComputeRelease() error = %v", err)
	}
	if r.polls < 3 {
		t.Fatalf("expected to keep polling until pods drained, polled %d times", r.polls)
	}
	got := out.String()
	if !strings.Contains(got, "waiting for run-a to release compute") {
		t.Fatalf("expected progress output naming the run, got %q", got)
	}
	if !strings.Contains(got, "2 pod(s) still holding capacity") || !strings.Contains(got, "node-1") {
		t.Fatalf("expected pod count and node in progress output, got %q", got)
	}
	if !strings.Contains(got, "compute released") {
		t.Fatalf("expected an explicit release confirmation, got %q", got)
	}
}

func TestWaitForComputeRelease_ReturnsImmediatelyWhenAlreadyClean(t *testing.T) {
	r := &computeReleaseRunner{}
	var out strings.Builder
	err := waitForComputeRelease(context.Background(), r, "ray", "run-a", "run-a-raycluster", &out,
		computeReleaseOptions{Enabled: true, Wait: true, Timeout: time.Minute, Interval: time.Second},
		testComputeReleaseHooks())
	if err != nil {
		t.Fatalf("waitForComputeRelease() error = %v", err)
	}
	if out.String() != "" {
		t.Fatalf("expected no output when nothing was left, got %q", out.String())
	}
}

func TestWaitForComputeRelease_TimeoutNamesClusterPodsAndRecovery(t *testing.T) {
	r := &computeReleaseRunner{
		clusters: []string{rayClusterJSON("run-a-raycluster", "run-a")},
		pods:     []string{rayPodJSON("head", "run-a-raycluster", "node-1")},
	}
	var out strings.Builder
	err := waitForComputeRelease(context.Background(), r, "ray", "run-a", "run-a-raycluster", &out,
		computeReleaseOptions{Enabled: true, Wait: true, Timeout: 10 * time.Second, Interval: time.Second},
		testComputeReleaseHooks())
	if err == nil {
		t.Fatal("expected a non-nil error when compute was never released")
	}
	msg := err.Error()
	for _, want := range []string{
		"timed out",
		"run-a-raycluster",
		"1 pod(s) still holding capacity",
		"do NOT resubmit yet",
		"kubectl -n ray delete rayclusters.ray.io run-a-raycluster",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("expected timeout error to contain %q, got %q", want, msg)
		}
	}
}

func TestWaitForComputeRelease_NoWaitSaysTeardownIsAsynchronous(t *testing.T) {
	r := &computeReleaseRunner{
		clusters: []string{rayClusterJSON("run-a-raycluster", "run-a")},
		pods:     []string{rayPodJSON("head", "run-a-raycluster", "node-1")},
	}
	var out strings.Builder
	err := waitForComputeRelease(context.Background(), r, "ray", "run-a", "run-a-raycluster", &out,
		computeReleaseOptions{Enabled: true, Wait: false, Timeout: time.Minute, Interval: time.Second},
		testComputeReleaseHooks())
	if err != nil {
		t.Fatalf("--wait=false must not fail, got %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "teardown is asynchronous and NOT complete") {
		t.Fatalf("expected an explicit async-teardown notice, got %q", got)
	}
	if !strings.Contains(got, "still hold their nodes") {
		t.Fatalf("expected the resubmit hazard to be stated, got %q", got)
	}
	if r.sawCall("delete rayclusters.ray.io") {
		t.Fatal("--wait=false must not delete anything")
	}
}

func TestWaitForComputeRelease_DisabledIsANoop(t *testing.T) {
	r := &computeReleaseRunner{}
	if err := waitForComputeRelease(context.Background(), r, "ray", "run-a", "", &strings.Builder{},
		computeReleaseOptions{}, testComputeReleaseHooks()); err != nil {
		t.Fatalf("waitForComputeRelease() error = %v", err)
	}
	if len(r.calls) != 0 {
		t.Fatalf("expected no kubectl calls when disabled, got %v", r.calls)
	}
}

func TestWaitForComputeRelease_MissingRayCRDIsTolerated(t *testing.T) {
	r := &computeReleaseRunner{
		errs: map[string]error{
			"get rayclusters.ray.io": errors.New(`the server doesn't have a resource type "rayclusters"`),
		},
	}
	if err := waitForComputeRelease(context.Background(), r, "ray", "run-a", "", &strings.Builder{},
		computeReleaseOptions{Enabled: true, Wait: true, Timeout: time.Minute, Interval: time.Second},
		testComputeReleaseHooks()); err != nil {
		t.Fatalf("expected missing Ray CRD to be tolerated, got %v", err)
	}
}

type cancelFlowRunner struct {
	computeReleaseRunner
	rayDeleteOut string
	jobDeleteOut string
}

func (r *cancelFlowRunner) Raw(ctx context.Context, args []string, stdin []byte) (string, error) {
	joined := strings.Join(args, " ")
	switch {
	case strings.HasPrefix(joined, "-n ray delete rayjob.ray.io"):
		r.calls = append(r.calls, joined)
		if err, ok := r.errs["delete rayjob.ray.io"]; ok {
			return "", err
		}
		return r.rayDeleteOut, nil
	case strings.HasPrefix(joined, "-n ray delete job"):
		r.calls = append(r.calls, joined)
		if err, ok := r.errs["delete job"]; ok {
			return "", err
		}
		return r.jobDeleteOut, nil
	case strings.HasPrefix(joined, "-n ray delete service"):
		r.calls = append(r.calls, joined)
		return "", nil
	}
	return r.computeReleaseRunner.Raw(ctx, args, stdin)
}

func TestDeleteWorkloadAndWaitForManagerCleanup_CapturesRayClusterNameBeforeDelete(t *testing.T) {
	r := &cancelFlowRunner{computeReleaseRunner: computeReleaseRunner{
		clusters: []string{`{"metadata":{"name":"captured-raycluster","creationTimestamp":"2024-01-01T00:00:00Z"}}`},
		pods:     []string{rayPodJSON("head", "captured-raycluster", "node-1")},
		onPoll: func(r *computeReleaseRunner, poll int) {
			if poll == 1 {
				r.clusters = nil
				r.pods = nil
			}
		},
	}}
	clock := testComputeReleaseHooks()
	var out strings.Builder
	err := deleteWorkloadAndWaitForManagerCleanup(context.Background(), r, "run-a", "ray", &out,
		managerCleanupOptions{
			Timeout:  time.Minute,
			Interval: time.Second,
			Release:  computeReleaseOptions{Enabled: true, Wait: true, Timeout: time.Minute, Interval: time.Second},
		},
		managerCleanupHooks{
			fetchSnapshot: func(context.Context) (status.Snapshot, error) {
				return status.Snapshot{
					Name:      "run-a",
					Namespace: "ray",
					RayJob:    status.RayJob{Found: true, RayClusterName: "captured-raycluster"},
				}, nil
			},
			wait: clock.wait,
			now:  clock.now,
		})
	if err != nil {
		t.Fatalf("deleteWorkloadAndWaitForManagerCleanup() error = %v", err)
	}
	if !strings.Contains(out.String(), "captured-raycluster") {
		t.Fatalf("expected the pre-delete RayCluster name to be used after delete, got %q", out.String())
	}
	if !r.sawCall("get rayclusters.ray.io") {
		t.Fatalf("expected compute release to run on the unqueued path, calls: %v", r.calls)
	}
	deleteIdx, listIdx := -1, -1
	for i, c := range r.calls {
		if deleteIdx < 0 && strings.Contains(c, "delete rayjob.ray.io") {
			deleteIdx = i
		}
		if listIdx < 0 && strings.Contains(c, "get rayclusters.ray.io") {
			listIdx = i
		}
	}
	if deleteIdx < 0 || listIdx < deleteIdx {
		t.Fatalf("expected the release check to run after the delete, calls: %v", r.calls)
	}
}

func TestDeleteWorkloadAndWaitForManagerCleanup_FailsWhenComputeIsNeverReleased(t *testing.T) {
	r := &cancelFlowRunner{computeReleaseRunner: computeReleaseRunner{
		clusters: []string{rayClusterJSON("run-a-raycluster", "run-a")},
		pods:     []string{rayPodJSON("head", "run-a-raycluster", "node-1")},
	}}
	clock := testComputeReleaseHooks()
	err := deleteWorkloadAndWaitForManagerCleanup(context.Background(), r, "run-a", "ray", &strings.Builder{},
		managerCleanupOptions{
			Timeout:  time.Minute,
			Interval: time.Second,
			Release:  computeReleaseOptions{Enabled: true, Wait: true, Timeout: 5 * time.Second, Interval: time.Second},
		},
		managerCleanupHooks{
			fetchSnapshot: func(context.Context) (status.Snapshot, error) {
				return status.Snapshot{Name: "run-a", Namespace: "ray"}, nil
			},
			wait: clock.wait,
			now:  clock.now,
		})
	if err == nil || !strings.Contains(err.Error(), "release compute") {
		t.Fatalf("expected cancel to fail rather than report success, got %v", err)
	}
}

func TestRunCancelCmd_ExposesWaitAndTeardownTimeoutFlags(t *testing.T) {
	cmd := newRunCancelCmd()
	wait := cmd.Flags().Lookup("wait")
	if wait == nil {
		t.Fatal("expected a --wait flag")
	}
	if wait.DefValue != "true" {
		t.Fatalf("--wait must default to true; the failure mode of not waiting is a silent multi-hour stall, got %q", wait.DefValue)
	}
	if !strings.Contains(wait.Usage, "Job pods") || !strings.Contains(wait.Usage, "RayCluster") {
		t.Fatalf("expected --wait help to mention both Job pods and RayCluster, got %q", wait.Usage)
	}
	teardownTimeout := cmd.Flags().Lookup("teardown-timeout")
	if teardownTimeout == nil {
		t.Fatal("expected a --teardown-timeout flag")
	}
	if !strings.Contains(teardownTimeout.Usage, "Job pods") || !strings.Contains(teardownTimeout.Usage, "RayCluster") {
		t.Fatalf("expected --teardown-timeout help to mention both Job pods and RayCluster, got %q", teardownTimeout.Usage)
	}
	interval := cmd.Flags().Lookup("interval")
	if interval == nil {
		t.Fatal("expected an --interval flag")
	}
	if !strings.Contains(interval.Usage, "Job pods") || !strings.Contains(interval.Usage, "RayCluster") {
		t.Fatalf("expected --interval help to mention both Job pods and RayCluster, got %q", interval.Usage)
	}
}

func TestWaitForComputeReleaseTarget_JobPodsWaitWhileRunningAndTerminatingUntilGone(t *testing.T) {
	r := &computeReleaseRunner{
		jobPods: []string{
			jobPodJSON("train-001-abc", "train-001", "node-gpu-0", "Running", false),
			jobPodJSON("train-001-def", "train-001", "node-gpu-1", "Running", true),
			jobPodJSON("other-job-xyz", "other-job", "node-gpu-2", "Running", false),
		},
		onJobPoll: func(r *computeReleaseRunner, poll int) {
			switch poll {
			case 1:
				r.jobPods = []string{
					jobPodJSON("train-001-def", "train-001", "node-gpu-1", "Running", true),
					jobPodJSON("train-001-done", "train-001", "node-gpu-0", "Succeeded", false),
				}
			case 2:
				r.jobPods = nil
			}
		},
	}
	var out strings.Builder
	err := waitForComputeReleaseTarget(context.Background(), r, "ray", "train-001",
		computeReleaseTarget{CheckJobPods: true},
		&out,
		computeReleaseOptions{Enabled: true, Wait: true, Timeout: time.Minute, Interval: time.Second},
		testComputeReleaseHooks())
	if err != nil {
		t.Fatalf("waitForComputeReleaseTarget() error = %v", err)
	}
	if r.jobPodPolls != 3 {
		t.Fatalf("expected 3 Job pod polls until gone, got %d", r.jobPodPolls)
	}
	if r.sawCall("get rayclusters.ray.io") || r.sawCall("get pods -l "+rayClusterLabel) {
		t.Fatalf("Job-only wait must not query Ray resources, calls: %v", r.calls)
	}
	got := out.String()
	for _, want := range []string{
		"waiting for train-001 to release compute",
		"2 pod(s) still holding capacity",
		"node-gpu-0,node-gpu-1",
		"compute released: no pods remain for train-001",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected output to contain %q, got %q", want, got)
		}
	}
	if strings.Contains(got, "node-gpu-2") {
		t.Fatalf("must ignore unrelated Job pods, got %q", got)
	}
}

func TestWaitForComputeReleaseTarget_JobPodsTerminalPhasesDoNotBlock(t *testing.T) {
	r := &computeReleaseRunner{
		jobPods: []string{
			jobPodJSON("train-001-ok", "train-001", "node-gpu-0", "Succeeded", false),
			jobPodJSON("train-001-fail", "train-001", "node-gpu-1", "Failed", false),
		},
	}
	var out strings.Builder
	hooks := testComputeReleaseHooks()
	hooks.wait = func(context.Context, time.Duration) error {
		t.Fatal("must not sleep when only terminal Job pods remain")
		return nil
	}
	err := waitForComputeReleaseTarget(context.Background(), r, "ray", "train-001",
		computeReleaseTarget{CheckJobPods: true},
		&out,
		computeReleaseOptions{Enabled: true, Wait: true, Timeout: time.Minute, Interval: time.Second},
		hooks)
	if err != nil {
		t.Fatalf("waitForComputeReleaseTarget() error = %v", err)
	}
	if out.String() != "" {
		t.Fatalf("expected no output when only terminal pods remain, got %q", out.String())
	}
}

func TestDeleteWorkloadAndWaitForManagerCleanup_BatchJobWaitsForTerminatingPod(t *testing.T) {
	r := &cancelFlowRunner{
		jobDeleteOut: "job.batch \"train-001\" deleted\n",
		computeReleaseRunner: computeReleaseRunner{
			errs: map[string]error{
				"delete rayjob.ray.io": errors.New(`the server doesn't have a resource type "rayjob"`),
			},
			jobPods: []string{
				jobPodJSON("train-001-pod", "train-001", "node-gpu-0", "Running", true),
			},
			onJobPoll: func(r *computeReleaseRunner, poll int) {
				if poll == 2 {
					r.jobPods = nil
				}
			},
		},
	}
	clock := testComputeReleaseHooks()
	var out strings.Builder
	err := deleteWorkloadAndWaitForManagerCleanup(context.Background(), r, "train-001", "ray", &out,
		managerCleanupOptions{
			Timeout:  time.Minute,
			Interval: time.Second,
			Release:  computeReleaseOptions{Enabled: true, Wait: true, Timeout: time.Minute, Interval: time.Second},
		},
		managerCleanupHooks{
			fetchSnapshot: func(context.Context) (status.Snapshot, error) {
				return status.Snapshot{
					Name:      "train-001",
					Namespace: "ray",
					JobFound:  true,
				}, nil
			},
			wait: clock.wait,
			now:  clock.now,
		})
	if err != nil {
		t.Fatalf("deleteWorkloadAndWaitForManagerCleanup() error = %v", err)
	}
	if r.jobPodPolls != 3 {
		t.Fatalf("expected polling until Job pod finished terminating, got %d polls", r.jobPodPolls)
	}
	if r.sawCall("get rayclusters.ray.io") || r.sawCall("get pods -l "+rayClusterLabel) {
		t.Fatalf("batch/v1 Job cancel must not query Ray resources, calls: %v", r.calls)
	}
	deleteIdx, podListIdx := -1, -1
	for i, c := range r.calls {
		if deleteIdx < 0 && strings.Contains(c, "delete job train-001") {
			deleteIdx = i
		}
		if podListIdx < 0 && strings.Contains(c, "get pods -l job-name=train-001") {
			podListIdx = i
		}
	}
	if deleteIdx < 0 || podListIdx < deleteIdx {
		t.Fatalf("expected Job pod polling to run after delete job, calls: %v", r.calls)
	}
	got := out.String()
	for _, want := range []string{
		`job.batch "train-001" deleted`,
		"waiting for train-001 to release compute",
		"1 pod(s) still holding capacity",
		"node-gpu-0",
		"compute released",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected output to contain %q, got %q", want, got)
		}
	}
}

func TestDeleteWorkloadAndWaitForManagerCleanup_BatchJobDetectedFromDeleteOutput(t *testing.T) {
	r := &cancelFlowRunner{
		jobDeleteOut: "job.batch \"train-001\" deleted\n",
		computeReleaseRunner: computeReleaseRunner{
			jobPods: []string{
				jobPodJSON("train-001-pod", "train-001", "node-gpu-0", "Running", true),
			},
			onJobPoll: func(r *computeReleaseRunner, poll int) {
				if poll == 1 {
					r.jobPods = nil
				}
			},
		},
	}
	clock := testComputeReleaseHooks()
	var out strings.Builder
	err := deleteWorkloadAndWaitForManagerCleanup(context.Background(), r, "train-001", "ray", &out,
		managerCleanupOptions{
			Timeout:  time.Minute,
			Interval: time.Second,
			Release:  computeReleaseOptions{Enabled: true, Wait: true, Timeout: time.Minute, Interval: time.Second},
		},
		managerCleanupHooks{
			fetchSnapshot: func(context.Context) (status.Snapshot, error) {
				return status.Snapshot{Name: "train-001", Namespace: "ray"}, nil
			},
			wait: clock.wait,
			now:  clock.now,
		})
	if err != nil {
		t.Fatalf("deleteWorkloadAndWaitForManagerCleanup() error = %v", err)
	}
	if r.jobPodPolls != 2 {
		t.Fatalf("expected 2 Job pod polls when Job was detected from delete output, got %d", r.jobPodPolls)
	}
	if !strings.Contains(out.String(), "compute released") {
		t.Fatalf("expected compute release confirmation, got %q", out.String())
	}
}

func TestDeleteWorkloadAndWaitForManagerCleanup_BatchJobNoWaitSkipsWaitAndPrintsNotice(t *testing.T) {
	r := &cancelFlowRunner{
		jobDeleteOut: "job.batch \"train-001\" deleted\n",
		computeReleaseRunner: computeReleaseRunner{
			jobPods: []string{
				jobPodJSON("train-001-pod", "train-001", "node-gpu-0", "Running", true),
			},
		},
	}
	var out strings.Builder
	err := deleteWorkloadAndWaitForManagerCleanup(context.Background(), r, "train-001", "ray", &out,
		managerCleanupOptions{
			Timeout:  time.Minute,
			Interval: time.Second,
			Release:  computeReleaseOptions{Enabled: true, Wait: false, Timeout: time.Minute, Interval: time.Second},
		},
		managerCleanupHooks{
			fetchSnapshot: func(context.Context) (status.Snapshot, error) {
				return status.Snapshot{
					Name:      "train-001",
					Namespace: "ray",
					JobFound:  true,
				}, nil
			},
			wait: func(context.Context, time.Duration) error {
				t.Fatal("--wait=false must not sleep or poll")
				return nil
			},
			now: time.Now,
		})
	if err != nil {
		t.Fatalf("--wait=false must not fail, got %v", err)
	}
	if r.jobPodPolls != 1 {
		t.Fatalf("expected a single non-blocking Job pod check for --wait=false, got %d", r.jobPodPolls)
	}
	got := out.String()
	for _, want := range []string{
		"teardown is asynchronous and NOT complete",
		"1 pod(s) still holding capacity",
		"node-gpu-0",
		"still hold their nodes",
		"Job pods may still be terminating on the node",
		"kubectl -n ray get pods -l job-name=train-001",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected --wait=false output to contain %q, got %q", want, got)
		}
	}
}

func TestDeleteWorkloadAndWaitForManagerCleanup_BatchJobTimesOutOnStuckTerminatingPod(t *testing.T) {
	r := &cancelFlowRunner{
		jobDeleteOut: "job.batch \"train-001\" deleted\n",
		computeReleaseRunner: computeReleaseRunner{
			jobPods: []string{
				jobPodJSON("train-001-pod", "train-001", "node-gpu-0", "Running", true),
			},
		},
	}
	clock := testComputeReleaseHooks()
	var out strings.Builder
	err := deleteWorkloadAndWaitForManagerCleanup(context.Background(), r, "train-001", "ray", &out,
		managerCleanupOptions{
			Timeout:  time.Minute,
			Interval: time.Second,
			Release:  computeReleaseOptions{Enabled: true, Wait: true, Timeout: 5 * time.Second, Interval: time.Second},
		},
		managerCleanupHooks{
			fetchSnapshot: func(context.Context) (status.Snapshot, error) {
				return status.Snapshot{
					Name:      "train-001",
					Namespace: "ray",
					JobFound:  true,
				}, nil
			},
			wait: clock.wait,
			now:  clock.now,
		})
	if err == nil {
		t.Fatal("expected timeout error when Job pod stays stuck Terminating")
	}
	msg := err.Error()
	for _, want := range []string{
		"timed out after 5s",
		"ray/train-001 to release compute",
		"1 pod(s) still holding capacity",
		"node-gpu-0",
		"do NOT resubmit yet",
		"kubectl -n ray get pods -l job-name=train-001",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("expected timeout error to contain %q, got %q", want, msg)
		}
	}
	if strings.Contains(msg, "delete rayclusters.ray.io") {
		t.Fatalf("Job-only timeout must not suggest deleting RayClusters, got %q", msg)
	}
}

func TestDeleteWorkloadAndWaitForManagerCleanup_RayJobOnlyDoesNotQueryJobPods(t *testing.T) {
	r := &cancelFlowRunner{
		rayDeleteOut: "rayjob.ray.io \"run-a\" deleted\n",
		computeReleaseRunner: computeReleaseRunner{
			clusters: []string{rayClusterJSON("run-a-raycluster", "run-a")},
			pods:     []string{rayPodJSON("head", "run-a-raycluster", "node-1")},
			onPoll: func(r *computeReleaseRunner, poll int) {
				if poll == 1 {
					r.clusters = nil
					r.pods = nil
				}
			},
		},
	}
	clock := testComputeReleaseHooks()
	err := deleteWorkloadAndWaitForManagerCleanup(context.Background(), r, "run-a", "ray", &strings.Builder{},
		managerCleanupOptions{
			Timeout:  time.Minute,
			Interval: time.Second,
			Release:  computeReleaseOptions{Enabled: true, Wait: true, Timeout: time.Minute, Interval: time.Second},
		},
		managerCleanupHooks{
			fetchSnapshot: func(context.Context) (status.Snapshot, error) {
				return status.Snapshot{
					Name:      "run-a",
					Namespace: "ray",
					RayJob:    status.RayJob{Found: true, RayClusterName: "run-a-raycluster"},
				}, nil
			},
			wait: clock.wait,
			now:  clock.now,
		})
	if err != nil {
		t.Fatalf("deleteWorkloadAndWaitForManagerCleanup() error = %v", err)
	}
	if r.sawCall("get pods -l " + jobNameLabel + "=") {
		t.Fatalf("RayJob-only cancel must not query Job pods, calls: %v", r.calls)
	}
}
