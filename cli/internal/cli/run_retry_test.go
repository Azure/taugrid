// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/Azure/taugrid/cli/internal/resume"
	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/cli/internal/workspaceconnection"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/runconfig"
	"github.com/Azure/taugrid/core/status"
	"github.com/Azure/taugrid/core/workloadmeta"
)

func preemptedSnapshot() status.Snapshot {
	return status.Snapshot{
		Name:      "test-job",
		Namespace: "ray",
		JobFound:  true,
		JobConditions: []status.Condition{
			{Type: "Failed", Status: "True"},
		},
		Pods: []status.Pod{
			{
				Phase: "Failed",
				Conditions: []status.Condition{
					{Type: "DisruptionTarget", Status: "True"},
				},
			},
		},
	}
}

func oomSnapshot() status.Snapshot {
	return status.Snapshot{
		Name:      "test-job",
		Namespace: "ray",
		JobFound:  true,
		JobConditions: []status.Condition{
			{Type: "Failed", Status: "True"},
		},
		Pods: []status.Pod{
			{Phase: "Failed", OOMKilled: true},
		},
	}
}

func successSnapshot() status.Snapshot {
	return status.Snapshot{
		Name:      "test-job",
		Namespace: "ray",
		JobFound:  true,
		JobConditions: []status.Condition{
			{Type: "Complete", Status: "True"},
		},
	}
}

func multiKueueRetryCleanupSnapshot(name string, workloadNames ...string) status.Snapshot {
	workloads := make([]status.Workload, 0, len(workloadNames))
	for _, workloadName := range workloadNames {
		workloads = append(workloads, status.Workload{
			Name:        workloadName,
			ClusterName: "worker-a",
		})
	}
	return status.Snapshot{
		Name:         name,
		Namespace:    "ray",
		JobFound:     true,
		JobManagedBy: "kueue.x-k8s.io/multikueue",
		Workloads:    workloads,
	}
}

func baseRetryOpts() retryLoopOptions {
	return retryLoopOptions{
		name:           "test-job",
		namespace:      "ray",
		maxRetries:     2,
		retryOn:        []string{"Preempted", "Evicted"},
		backoffInitial: time.Millisecond,
		backoffMax:     10 * time.Millisecond,
	}
}

type recordedRetryEvent struct {
	attempt int
	reason  string
	message string
}

func TestRetryLoop_SuccessFirstAttempt(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			return successSnapshot(), terminalSuccess, nil
		},
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}
	if !strings.Contains(buf.String(), "completed successfully") {
		t.Fatalf("expected success message, got:\n%s", buf.String())
	}
}

func TestRetryLoop_RetryableFailureThenSuccess(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	call := 0
	resubmitCount := 0
	var events []recordedRetryEvent
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			call++
			if call == 1 {
				return preemptedSnapshot(), terminalFailed, nil
			}
			return successSnapshot(), terminalSuccess, nil
		},
		deleteWorkload: func() error { return nil },
		resubmit: func(attempt int, reason string) error {
			resubmitCount++
			if reason != "Preempted" {
				t.Errorf("expected Preempted reason, got %s", reason)
			}
			return nil
		},
		emitEvent: func(attempt int, reason string, message string) error {
			events = append(events, recordedRetryEvent{attempt: attempt, reason: reason, message: message})
			return nil
		},
		sleep: func(d time.Duration) error { return nil },
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if err != nil {
		t.Fatalf("expected success after retry, got: %v", err)
	}
	if resubmitCount != 1 {
		t.Fatalf("expected 1 resubmit, got %d", resubmitCount)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 retry events, got %d", len(events))
	}
	if events[0].reason != retryEventReasonAttempt {
		t.Fatalf("expected first event reason %s, got %s", retryEventReasonAttempt, events[0].reason)
	}
	if !strings.Contains(events[0].message, "submission_id=test-job") || !strings.Contains(events[0].message, "attempt=1/2") || !strings.Contains(events[0].message, "failure=Preempted") {
		t.Fatalf("unexpected retry attempt event message: %s", events[0].message)
	}
	if events[1].reason != retryEventReasonSucceeded {
		t.Fatalf("expected success event reason %s, got %s", retryEventReasonSucceeded, events[1].reason)
	}
	if !strings.Contains(events[1].message, "recovered_after_attempt=1") || !strings.Contains(events[1].message, "last_failure=Preempted") {
		t.Fatalf("unexpected retry success event message: %s", events[1].message)
	}
}

func TestPollForTerminalPreservesDeletedOOMPodEvidence(t *testing.T) {
	calls := 0
	fetch := func() (status.Snapshot, error) {
		calls++
		if calls == 1 {
			return status.Snapshot{
				RayJob: status.RayJob{
					Found:               true,
					JobDeploymentStatus: "Running",
				},
				Pods: []status.Pod{
					{Name: "worker", UID: "worker-uid", Phase: "Failed", OOMKilled: true},
				},
			}, nil
		}
		return status.Snapshot{
			RayJob: status.RayJob{
				Found:               true,
				JobDeploymentStatus: "Failed",
			},
		}, nil
	}

	snap, terminal, err := pollForTerminalWithFetch(context.Background(), fetch, 0)
	if err != nil {
		t.Fatal(err)
	}
	if terminal != terminalFailed {
		t.Fatalf("terminal=%v, want failed", terminal)
	}
	if got := resume.ClassifyFailure(snap); got != resume.ReasonOOMKilled {
		t.Fatalf("failure reason=%v, want OOMKilled", got)
	}
}

func TestRetryLoop_RejectsNotReadyReplacementBeforeDeletingFailedWorkload(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	deleteCalls := 0
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			return preemptedSnapshot(), terminalFailed, nil
		},
		prepareResubmit: func(int, string) error {
			return errors.New(`workload profile "research-profile" condition Ready is False`)
		},
		deleteWorkload: func() error {
			deleteCalls++
			return nil
		},
		sleep: func(time.Duration) error { return nil },
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if err == nil ||
		!strings.Contains(err.Error(), "condition Ready is False") ||
		!strings.Contains(err.Error(), "before deleting failed workload") {
		t.Fatalf("prepare error = %v", err)
	}
	if deleteCalls != 0 {
		t.Fatalf("failed workload was deleted before replacement validation (%d calls)", deleteCalls)
	}
}

func TestRetryLoop_DeletesFailedWorkloadBeforeWaitingForHotVolumeCapacity(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	opts.maxRetries = 1
	var calls []string
	terminalCalls := 0
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			terminalCalls++
			if terminalCalls == 1 {
				return preemptedSnapshot(), terminalFailed, nil
			}
			return status.Snapshot{}, terminalSuccess, nil
		},
		prepareResubmit: func(int, string) error {
			calls = append(calls, "prepare")
			return nil
		},
		deleteWorkload: func() error {
			calls = append(calls, "delete")
			return nil
		},
		awaitCapacity: func() error {
			calls = append(calls, "await")
			return nil
		},
		resubmit: func(int, string) error {
			calls = append(calls, "resubmit")
			return nil
		},
		sleep: func(time.Duration) error { return nil },
	}
	if err := retryLoopWithHooks(&buf, opts, hooks); err != nil {
		t.Fatalf("retryLoopWithHooks() error = %v", err)
	}
	if got := strings.Join(calls, " "); got != "prepare delete await resubmit" {
		t.Fatalf("retry calls = %q", got)
	}

	calls = nil
	terminalCalls = 0
	hooks.awaitCapacity = func() error {
		calls = append(calls, "await")
		return errors.New(`workload profile "hot" still has no free hot-volume capacity after 10m0s`)
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if err == nil || !strings.Contains(err.Error(), "waiting for hot-volume capacity for retry 1/1") {
		t.Fatalf("await error = %v", err)
	}
	if got := strings.Join(calls, " "); got != "prepare delete await" {
		t.Fatalf("retry calls after capacity timeout = %q", got)
	}
}

func TestRetryLoop_NonRetryableFailure(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			return oomSnapshot(), terminalFailed, nil
		},
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if err == nil {
		t.Fatal("expected error for non-retryable failure")
	}
	if !strings.Contains(err.Error(), "not in retry_on") {
		t.Fatalf("expected 'not in retry_on' error, got: %v", err)
	}
}

func TestRetryLoop_MaxRetriesExhausted(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	opts.maxRetries = 2
	resubmitCount := 0
	var events []recordedRetryEvent
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			return preemptedSnapshot(), terminalFailed, nil
		},
		deleteWorkload: func() error { return nil },
		resubmit: func(attempt int, reason string) error {
			resubmitCount++
			return nil
		},
		emitEvent: func(attempt int, reason string, message string) error {
			events = append(events, recordedRetryEvent{attempt: attempt, reason: reason, message: message})
			return nil
		},
		sleep: func(d time.Duration) error { return nil },
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if err == nil {
		t.Fatal("expected exhaustion error")
	}
	if !strings.Contains(err.Error(), "exhausted all 2 retries") {
		t.Fatalf("expected exhaustion message, got: %v", err)
	}
	if resubmitCount != 2 {
		t.Fatalf("expected 2 resubmits before exhaustion, got %d", resubmitCount)
	}
	if len(events) != 3 {
		t.Fatalf("expected 3 retry events, got %d", len(events))
	}
	last := events[len(events)-1]
	if last.reason != retryEventReasonExhausted {
		t.Fatalf("expected final event reason %s, got %s", retryEventReasonExhausted, last.reason)
	}
	if !strings.Contains(last.message, "retries_exhausted=2") || !strings.Contains(last.message, "final_failure=Preempted") {
		t.Fatalf("unexpected exhausted event message: %s", last.message)
	}
}

func TestRetryLoop_FinalRetrySucceeds(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	opts.maxRetries = 2
	call := 0
	resubmitCount := 0
	var events []recordedRetryEvent
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			call++
			if call <= 2 {
				return preemptedSnapshot(), terminalFailed, nil
			}
			return successSnapshot(), terminalSuccess, nil
		},
		deleteWorkload: func() error { return nil },
		resubmit: func(attempt int, reason string) error {
			resubmitCount++
			return nil
		},
		emitEvent: func(attempt int, reason string, message string) error {
			events = append(events, recordedRetryEvent{attempt: attempt, reason: reason, message: message})
			return nil
		},
		sleep: func(d time.Duration) error { return nil },
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if err != nil {
		t.Fatalf("expected success on final retry, got: %v", err)
	}
	if resubmitCount != 2 {
		t.Fatalf("expected exactly 2 resubmits, got %d", resubmitCount)
	}
	if len(events) != 3 {
		t.Fatalf("expected 3 retry events, got %d", len(events))
	}
	if events[2].reason != retryEventReasonSucceeded {
		t.Fatalf("expected final event reason %s, got %s", retryEventReasonSucceeded, events[2].reason)
	}
}

func TestRetryLoop_EmitEventFailureNonFatal(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	call := 0
	resubmitCount := 0
	eventCalls := 0
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			call++
			if call == 1 {
				return preemptedSnapshot(), terminalFailed, nil
			}
			return successSnapshot(), terminalSuccess, nil
		},
		deleteWorkload: func() error { return nil },
		resubmit: func(attempt int, reason string) error {
			resubmitCount++
			return nil
		},
		emitEvent: func(attempt int, reason string, message string) error {
			eventCalls++
			return errors.New("event create failed")
		},
		sleep: func(d time.Duration) error { return nil },
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if err != nil {
		t.Fatalf("expected retry loop success, got: %v", err)
	}
	if resubmitCount != 1 {
		t.Fatalf("expected 1 resubmit, got %d", resubmitCount)
	}
	if eventCalls != 2 {
		t.Fatalf("expected 2 event emission attempts, got %d", eventCalls)
	}
	if !strings.Contains(buf.String(), "warning: failed to emit retry event") {
		t.Fatalf("expected warning in output, got:\n%s", buf.String())
	}
}

func TestRetryLoop_ContextCancelled(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			return preemptedSnapshot(), terminalFailed, nil
		},
		sleep: func(d time.Duration) error {
			return context.Canceled
		},
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
}

func TestRetryLoop_DeleteFails(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			return preemptedSnapshot(), terminalFailed, nil
		},
		deleteWorkload: func() error {
			return errors.New("kube delete failed")
		},
		sleep: func(d time.Duration) error { return nil },
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if err == nil || !strings.Contains(err.Error(), "deleting workload") {
		t.Fatalf("expected delete error, got: %v", err)
	}
}

func TestRetryLoop_DeleteWaitsForMultiKueueCleanup(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	call := 0
	runner := &scriptedRawRunner{
		steps: map[string][]scriptedRawResponse{
			fakeRawKey("-n", "ray", "delete", "rayjob.ray.io", "test-job", "--ignore-not-found"): {{out: "rayjob.ray.io \"test-job\" deleted\n"}},
			fakeRawKey("-n", "ray", "delete", "job", "test-job", "--ignore-not-found"):           {{out: "job.batch \"test-job\" deleted\n"}},
			fakeRawKey("-n", "ray", "get", "workloads.kueue.x-k8s.io", "wl-a", "-o", "json"): {
				{out: `{"metadata":{"name":"wl-a"}}`},
				{err: errors.New("Error from server (NotFound): workloads.kueue.x-k8s.io \"wl-a\" not found")},
			},
			fakeRawKey("-n", "ray", "get", "workloads.kueue.x-k8s.io", "-l", workloadmeta.LabelJob+"=test-job", "-o", "json"): {
				{out: `{"items":[]}`},
				{out: `{"items":[]}`},
			},
		},
	}
	fetchCalls := 0
	waitCalls := 0
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			call++
			if call == 1 {
				return preemptedSnapshot(), terminalFailed, nil
			}
			return successSnapshot(), terminalSuccess, nil
		},
		deleteWorkload: func() error {
			return deleteWorkloadAndWaitForManagerCleanup(context.Background(), runner, "test-job", "ray", io.Discard, managerCleanupOptions{
				Timeout:  30 * time.Second,
				Interval: time.Second,
			}, managerCleanupHooks{
				fetchSnapshot: func(context.Context) (status.Snapshot, error) {
					fetchCalls++
					if fetchCalls == 1 {
						return multiKueueRetryCleanupSnapshot("test-job", "wl-a"), nil
					}
					return status.Snapshot{Name: "test-job", Namespace: "ray"}, nil
				},
				wait: func(context.Context, time.Duration) error { waitCalls++; return nil },
				now:  time.Now,
			})
		},
		resubmit: func(int, string) error { return nil },
		sleep:    func(time.Duration) error { return nil },
	}
	if err := retryLoopWithHooks(&buf, opts, hooks); err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if waitCalls != 2 {
		t.Fatalf("expected one exact-name wait plus one selector absence proof wait, got %d", waitCalls)
	}
	for _, call := range runner.joinedCalls() {
		if strings.Contains(call, "worker-a") || strings.Contains(call, "pods") || strings.Contains(call, "events") {
			t.Fatalf("retry cleanup should stay manager-side, got call %q", call)
		}
	}
}

func TestRetryLoop_DeleteGetsFullCleanupBudgetAfterDelete(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	call := 0
	base := time.Date(2026, 7, 10, 14, 30, 0, 0, time.UTC)
	current := base
	runner := &scriptedRawRunner{
		steps: map[string][]scriptedRawResponse{
			fakeRawKey("-n", "ray", "delete", "rayjob.ray.io", "test-job", "--ignore-not-found"): {{out: "rayjob.ray.io \"test-job\" deleted\n"}},
			fakeRawKey("-n", "ray", "delete", "job", "test-job", "--ignore-not-found"):           {{out: "job.batch \"test-job\" deleted\n"}},
			fakeRawKey("-n", "ray", "get", "workloads.kueue.x-k8s.io", "wl-a", "-o", "json"): {
				{out: `{"metadata":{"name":"wl-a"}}`},
				{err: errors.New("Error from server (NotFound): workloads.kueue.x-k8s.io \"wl-a\" not found")},
			},
			fakeRawKey("-n", "ray", "get", "workloads.kueue.x-k8s.io", "-l", workloadmeta.LabelJob+"=test-job", "-o", "json"): {
				{out: `{"items":[]}`},
				{out: `{"items":[]}`},
			},
		},
	}
	fetchCalls := 0
	waitCalls := 0
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			call++
			if call == 1 {
				return preemptedSnapshot(), terminalFailed, nil
			}
			return successSnapshot(), terminalSuccess, nil
		},
		deleteWorkload: func() error {
			return deleteWorkloadAndWaitForManagerCleanup(context.Background(), runner, "test-job", "ray", io.Discard, managerCleanupOptions{
				Timeout:  30 * time.Second,
				Interval: time.Second,
			}, managerCleanupHooks{
				fetchSnapshot: func(context.Context) (status.Snapshot, error) {
					fetchCalls++
					if fetchCalls == 1 {
						current = base.Add(31 * time.Second)
						return multiKueueRetryCleanupSnapshot("test-job", "wl-a"), nil
					}
					return status.Snapshot{Name: "test-job", Namespace: "ray"}, nil
				},
				wait: func(_ context.Context, d time.Duration) error {
					waitCalls++
					current = current.Add(d)
					return nil
				},
				now: func() time.Time { return current },
			})
		},
		resubmit: func(int, string) error { return nil },
		sleep:    func(time.Duration) error { return nil },
	}
	if err := retryLoopWithHooks(&buf, opts, hooks); err != nil {
		t.Fatalf("expected retry to succeed with full post-delete cleanup budget, got %v", err)
	}
	if waitCalls != 2 {
		t.Fatalf("expected one exact-name wait plus one selector absence proof wait after delete, got %d", waitCalls)
	}
}

func TestRetryLoop_DeleteNamespaceNotFoundPropagates(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			return preemptedSnapshot(), terminalFailed, nil
		},
		deleteWorkload: func() error {
			return errors.New("Error from server (NotFound): namespaces \"ray\" not found")
		},
		sleep: func(d time.Duration) error { return nil },
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if err == nil || !strings.Contains(err.Error(), "namespaces \"ray\" not found") {
		t.Fatalf("expected namespace not found delete error, got: %v", err)
	}
}

func TestRetryLoop_DeleteTimeoutPropagates(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	base := time.Date(2026, 7, 10, 14, 0, 0, 0, time.UTC)
	nowValues := []time.Time{
		base,
		base,
		base,
		base.Add(31 * time.Second),
	}
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			return preemptedSnapshot(), terminalFailed, nil
		},
		deleteWorkload: func() error {
			runner := &scriptedRawRunner{
				steps: map[string][]scriptedRawResponse{
					fakeRawKey("-n", "ray", "delete", "rayjob.ray.io", "test-job", "--ignore-not-found"): {{out: "rayjob.ray.io \"test-job\" deleted\n"}},
					fakeRawKey("-n", "ray", "delete", "job", "test-job", "--ignore-not-found"):           {{out: "job.batch \"test-job\" deleted\n"}},
					fakeRawKey("-n", "ray", "get", "workloads.kueue.x-k8s.io", "wl-a", "-o", "json"):     {{out: `{"metadata":{"name":"wl-a"}}`}},
				},
			}
			return deleteWorkloadAndWaitForManagerCleanup(context.Background(), runner, "test-job", "ray", io.Discard, managerCleanupOptions{
				Timeout:  30 * time.Second,
				Interval: time.Second,
			}, managerCleanupHooks{
				fetchSnapshot: func(context.Context) (status.Snapshot, error) {
					return multiKueueRetryCleanupSnapshot("test-job", "wl-a"), nil
				},
				wait: func(context.Context, time.Duration) error { return nil },
				now: func() time.Time {
					if len(nowValues) == 0 {
						return base.Add(time.Hour)
					}
					cur := nowValues[0]
					nowValues = nowValues[1:]
					return cur
				},
			})
		},
		sleep: func(time.Duration) error { return nil },
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if err == nil || !strings.Contains(err.Error(), "timed out after 30s") {
		t.Fatalf("expected manager cleanup timeout, got %v", err)
	}
}

func TestRetryLoop_ResubmitFails(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			return preemptedSnapshot(), terminalFailed, nil
		},
		deleteWorkload: func() error { return nil },
		resubmit: func(attempt int, reason string) error {
			return errors.New("submission failed")
		},
		sleep: func(d time.Duration) error { return nil },
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if err == nil || !strings.Contains(err.Error(), "submitting retry") {
		t.Fatalf("expected submit error, got: %v", err)
	}
}

func TestRetryLoop_WaitForTerminalError(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			return status.Snapshot{}, 0, errors.New("kube unreachable")
		},
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if err == nil || !strings.Contains(err.Error(), "kube unreachable") {
		t.Fatalf("expected kube error, got: %v", err)
	}
}

func TestRetryLoop_AttemptCountInResubmit(t *testing.T) {
	var buf bytes.Buffer
	opts := baseRetryOpts()
	opts.maxRetries = 3
	call := 0
	var attempts []int
	hooks := retryHooks{
		waitForTerminal: func() (status.Snapshot, terminalState, error) {
			call++
			if call <= 3 {
				return preemptedSnapshot(), terminalFailed, nil
			}
			return successSnapshot(), terminalSuccess, nil
		},
		deleteWorkload: func() error { return nil },
		resubmit: func(attempt int, reason string) error {
			attempts = append(attempts, attempt)
			return nil
		},
		sleep: func(d time.Duration) error { return nil },
	}
	err := retryLoopWithHooks(&buf, opts, hooks)
	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}
	if len(attempts) != 3 {
		t.Fatalf("expected 3 attempts, got %v", attempts)
	}
	for i, want := range []int{1, 2, 3} {
		if attempts[i] != want {
			t.Errorf("attempt[%d] = %d, want %d", i, attempts[i], want)
		}
	}
}

func TestRetryOnMatch(t *testing.T) {
	tests := []struct {
		name    string
		retryOn []string
		reason  resume.FailureReason
		want    bool
	}{
		{"preempted in list", []string{"Preempted", "Evicted"}, resume.ReasonPreempted, true},
		{"evicted in list", []string{"Preempted", "Evicted"}, resume.ReasonEvicted, true},
		{"oom not in list", []string{"Preempted", "Evicted"}, resume.ReasonOOMKilled, false},
		{"oom opt-in", []string{"OOMKilled"}, resume.ReasonOOMKilled, true},
		{"unknown not in list", []string{"Preempted"}, resume.ReasonUnknown, false},
		{"case insensitive", []string{"preempted"}, resume.ReasonPreempted, true},
		{"empty list", []string{}, resume.ReasonPreempted, false},
		{"completed never retries", []string{"Preempted", "Evicted", "OOMKilled"}, resume.ReasonCompleted, false},
		{"running never retries", []string{"Preempted", "Evicted", "OOMKilled"}, resume.ReasonRunning, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := retryOnMatch(tt.retryOn, tt.reason)
			if got != tt.want {
				t.Errorf("retryOnMatch(%v, %v) = %v, want %v", tt.retryOn, tt.reason, got, tt.want)
			}
		})
	}
}

func TestRetryBackoff(t *testing.T) {
	initial := 30 * time.Second
	max := 5 * time.Minute

	tests := []struct {
		attempt int
		want    time.Duration
	}{
		{1, 30 * time.Second},
		{4, 240 * time.Second},
		{5, 5 * time.Minute},
		{10, 5 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("attempt_%d", tt.attempt), func(t *testing.T) {
			got := retryBackoff(initial, max, tt.attempt)
			if got != tt.want {
				t.Errorf("retryBackoff(30s, 5m, %d) = %v, want %v", tt.attempt, got, tt.want)
			}
		})
	}
}

func TestAppendRetryEnv(t *testing.T) {
	base := []string{"FOO=bar", "BAZ=qux"}
	got := appendRetryEnv(base, "/data/checkpoints/finetunes/test-job", 2, 3, "Preempted")

	want := map[string]bool{
		"FOO=bar": true,
		"BAZ=qux": true,
		"TAU_RESUME_FROM=/data/checkpoints/finetunes/test-job": true,
		"TAU_RETRY_ATTEMPT=2":        true,
		"TAU_RETRY_MAX=3":            true,
		"TAU_RETRY_REASON=Preempted": true,
	}
	if len(got) != len(want) {
		t.Fatalf("got %d env vars, want %d: %v", len(got), len(want), got)
	}
	for _, v := range got {
		if !want[v] {
			t.Errorf("unexpected env var: %s", v)
		}
	}
}

func TestAppendRetryEnvDedup(t *testing.T) {
	base := []string{"TAU_RESUME_FROM=/old/path", "TAU_RETRY_ATTEMPT=1", "OTHER=keep"}
	got := appendRetryEnv(base, "/new/path", 2, 3, "Evicted")

	resumeCount := 0
	attemptCount := 0
	for _, v := range got {
		if v == "TAU_RESUME_FROM=/old/path" {
			t.Error("old TAU_RESUME_FROM should be replaced")
		}
		if v == "TAU_RESUME_FROM=/new/path" {
			resumeCount++
		}
		if v == "TAU_RETRY_ATTEMPT=2" {
			attemptCount++
		}
	}
	if resumeCount != 1 {
		t.Errorf("expected exactly 1 TAU_RESUME_FROM, got %d in %v", resumeCount, got)
	}
	if attemptCount != 1 {
		t.Errorf("expected exactly 1 TAU_RETRY_ATTEMPT, got %d in %v", attemptCount, got)
	}
}

type retryPlacementTestFixture struct {
	cmd              *cobra.Command
	launchWorkspace  tauworkspace.Workspace
	launchConnection workspaceconnection.ActiveConnection
}

type retryHookSpec struct {
	workspace   tauworkspace.Workspace
	profiles    []profile.ResolvedWorkloadProfile
	verifyQueue compatibleQueueVerifyFunc
	onProfile   func(unresolvedRunOptions)
}

type retryLaunchSpec struct {
	explicitTeam    string
	explicitQueue   string
	implicitProfile bool
	launchProfile   *profile.ResolvedWorkloadProfile
	clearConnQueue  bool
	noWorkspace     bool
}

func newRetryPlacementTestFixture() retryPlacementTestFixture {
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())

	launchWorkspace := readyTestWorkspace("training", "ws-uid", "team-alpha", "jobqueue")
	launchWorkspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "research"}
	launchWorkspace.Status.Queue.ClusterQueue = "old-cq"

	return retryPlacementTestFixture{
		cmd:             cmd,
		launchWorkspace: launchWorkspace,
		launchConnection: workspaceconnection.ActiveConnection{
			Workspace:       "training",
			WorkspaceUID:    "ws-uid",
			ContextName:     "retry-context",
			SystemNamespace: "custom-tau-system",
			Namespace:       "team-alpha",
			Queue:           "jobqueue",
			ClusterQueue:    "old-cq",
			QueueVerified:   true,
		},
	}
}

func (f retryPlacementTestFixture) profile(generation int64, clusterQueue string, teams ...string) profile.ResolvedWorkloadProfile {
	return f.namedProfile("azure.research.training.s", "jobqueue", generation, clusterQueue, teams...)
}

func (f retryPlacementTestFixture) namedProfile(
	name, localQueue string,
	generation int64,
	clusterQueue string,
	teams ...string,
) profile.ResolvedWorkloadProfile {
	if len(teams) == 0 {
		teams = []string{"research"}
	}
	resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, generation)
	resolved.Name = name
	resolved.Applicability.Namespaces = []string{"team-alpha"}
	resolved.Applicability.Teams = teams
	resolved.Applicability.Lanes = []string{"training"}
	resolved.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace:    "team-alpha",
		Name:         localQueue,
		ClusterQueue: clusterQueue,
	}}
	return resolved
}

func (f retryPlacementTestFixture) retryOpts(t *testing.T, spec retryLaunchSpec) retryLoopOptions {
	t.Helper()
	launchProfile := f.profile(11, "old-cq")
	if spec.launchProfile != nil {
		launchProfile = *spec.launchProfile
	}
	profileName := launchProfile.Name
	if spec.implicitProfile {
		profileName = ""
	}
	launchOptions, err := configToDispatch(runconfig.Config{
		Run: runconfig.Run{Engine: runconfig.EngineJob},
		Policy: runconfig.Policy{
			Namespace: "team-alpha",
			Profile:   profileName,
			Queue:     spec.explicitQueue,
			Team:      spec.explicitTeam,
			Lane:      "training",
		},
	}, "tau.yaml")
	if err != nil {
		t.Fatalf("configToDispatch: %v", err)
	}
	conn := f.launchConnection
	if spec.clearConnQueue {
		conn.Queue = ""
		conn.ClusterQueue = ""
		conn.QueueVerified = false
	}
	if !spec.noWorkspace {
		launchOptions, err = applyWorkspaceDefaultsWithConnection(launchOptions, f.launchWorkspace, "train", conn)
		if err != nil {
			t.Fatalf("applyWorkspaceDefaultsWithConnection: %v", err)
		}
	}
	launchOptions, err = selectRunWorkloadProfile(
		context.Background(),
		launchOptions,
		testRunProviderForResolved(t, 11, launchProfile),
	)
	if err != nil {
		t.Fatalf("initial selectRunWorkloadProfile: %v", err)
	}

	opts := baseRetryOpts()
	opts.namespace = "team-alpha"
	opts.kubeContext = "retry-context"
	opts.systemNamespace = "custom-tau-system"
	opts.connection = conn
	opts.dispatch = launchOptions
	return opts
}

func (f retryPlacementTestFixture) hooks(t *testing.T, spec retryHookSpec) retryResolutionHooks {
	t.Helper()
	return retryResolutionHooks{
		fetchWorkspace: func(_ *cobra.Command, kubeContext, systemNamespace, name string) (tauworkspace.Workspace, error) {
			if kubeContext != "retry-context" || systemNamespace != "custom-tau-system" || name != "training" {
				t.Fatalf("unexpected fetchWorkspace(%q, %q, %q)", kubeContext, systemNamespace, name)
			}
			return spec.workspace, nil
		},
		verifyCompatibleQueue: func(ctx context.Context, kubeContext, kubeconfigPath, namespace, queue string) (string, error) {
			if spec.verifyQueue == nil {
				t.Fatalf("unexpected verifyCompatibleQueue(%q, %q, %q, %q)", kubeContext, kubeconfigPath, namespace, queue)
			}
			return spec.verifyQueue(ctx, kubeContext, kubeconfigPath, namespace, queue)
		},
		resolveProfile: func(ctx context.Context, dispatch unresolvedRunOptions) (unresolvedRunOptions, error) {
			if len(spec.profiles) == 0 {
				t.Fatalf("unexpected resolveProfile call for team=%q queue=%q", dispatch.team, dispatch.queue)
			}
			if spec.onProfile != nil {
				spec.onProfile(dispatch)
			}
			snapshot, err := profile.NewProfileSetSnapshot(12, spec.profiles)
			if err != nil {
				t.Fatalf("NewProfileSetSnapshot: %v", err)
			}
			provider, err := profile.NewSnapshotProvider(snapshot)
			if err != nil {
				t.Fatalf("NewSnapshotProvider: %v", err)
			}
			return selectRunWorkloadProfile(ctx, dispatch, provider)
		},
	}
}

func TestResolveRetryDispatchRefreshesWorkspacePlacementBeforeProfileSelection(t *testing.T) {
	f := newRetryPlacementTestFixture()

	aliasWorkspace := readyTestWorkspace("training", "ws-uid", "team-alpha", "tau-ws-training")
	aliasWorkspace.Spec.Queue = "jobqueue"
	aliasWorkspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "research"}

	switchedWorkspace := readyTestWorkspace("training", "ws-uid", "team-alpha", "queue-b")
	switchedWorkspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "research"}

	managedWorkspace := f.launchWorkspace
	managedWorkspace.Status.Queue.ClusterQueue = "tau-ws-training"

	movedTeamWorkspace := f.launchWorkspace
	movedTeamWorkspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "platform"}

	teamlessWorkspace := f.launchWorkspace
	teamlessWorkspace.Spec.TeamRef = nil

	newCQProfile := f.profile(12, "new-cq")
	oldCQProfile := f.profile(12, "old-cq")
	multiTeamProfile := f.profile(12, "old-cq", "research", "platform")
	researchAutoProfile := f.namedProfile("azure.research.training.s", "research-queue", 11, "old-cq", "research")
	researchAutoProfileRetry := f.namedProfile("azure.research.training.s", "research-queue", 12, "old-cq", "research")
	platformAutoProfile := f.namedProfile("azure.platform.training.s", "platform-queue", 12, "old-cq", "platform")
	renamedResearchProfile := f.namedProfile("azure.research.training.s", "platform-queue", 12, "old-cq", "research")

	placementCases := []struct {
		name              string
		launch            retryLaunchSpec
		workspace         tauworkspace.Workspace
		profiles          []profile.ResolvedWorkloadProfile
		verifiedQueueCQ   string
		wantProfileInputQ string
		wantQueue         string
		wantQueueAuto     bool
		wantProfileName   string
		wantClusterQueue  string
		wantTeam          string
		wantWorkspaceTeam string
		wantTeamFromWS    bool
		wantErrSubstrings []string
	}{
		{
			name:              "refreshes compatible team queue alias backing",
			workspace:         aliasWorkspace,
			profiles:          []profile.ResolvedWorkloadProfile{newCQProfile},
			verifiedQueueCQ:   "new-cq",
			wantQueue:         "jobqueue",
			wantClusterQueue:  "new-cq",
			wantTeam:          "research",
			wantWorkspaceTeam: "research",
			wantTeamFromWS:    true,
		},
		{
			name:              "rejects compatible team queue alias backing drift",
			workspace:         aliasWorkspace,
			profiles:          []profile.ResolvedWorkloadProfile{newCQProfile},
			verifiedQueueCQ:   "drifted-cq",
			wantErrSubstrings: []string{`"drifted-cq"`, `"new-cq"`},
		},
		{
			name:              "rejects explicit workspace queue switch against carried connection",
			workspace:         switchedWorkspace,
			wantErrSubstrings: []string{`active connection LocalQueue "jobqueue" conflicts with TauWorkspace "training" LocalQueue "queue-b"`},
		},
		{
			name:              "preserves managed workspace ClusterQueue exception on retry",
			workspace:         managedWorkspace,
			profiles:          []profile.ResolvedWorkloadProfile{oldCQProfile},
			wantQueue:         "jobqueue",
			wantClusterQueue:  "tau-ws-training",
			wantTeam:          "research",
			wantWorkspaceTeam: "research",
			wantTeamFromWS:    true,
		},
		{
			name:              "follows moved workspace team when policy.team was omitted",
			workspace:         movedTeamWorkspace,
			profiles:          []profile.ResolvedWorkloadProfile{multiTeamProfile},
			wantQueue:         "jobqueue",
			wantClusterQueue:  "old-cq",
			wantTeam:          "platform",
			wantWorkspaceTeam: "platform",
			wantTeamFromWS:    true,
		},
		{
			name:              "keeps explicit policy.team pinned when workspace moves to another team",
			launch:            retryLaunchSpec{explicitTeam: "research"},
			workspace:         movedTeamWorkspace,
			wantErrSubstrings: []string{`policy.team "research" conflicts with TauWorkspace team "platform"`},
		},
		{
			name:              "clears inherited workspace team when workspace becomes teamless",
			workspace:         teamlessWorkspace,
			profiles:          []profile.ResolvedWorkloadProfile{multiTeamProfile},
			wantErrSubstrings: []string{`does not authorize team ""`},
		},
		{
			name:             "preserves explicit policy.team when workspace becomes teamless",
			launch:           retryLaunchSpec{explicitTeam: "research"},
			workspace:        teamlessWorkspace,
			profiles:         []profile.ResolvedWorkloadProfile{multiTeamProfile},
			wantQueue:        "jobqueue",
			wantClusterQueue: "old-cq",
			wantTeam:         "research",
		},
		{
			name: "preserves policy.queue auto when moved workspace implicit profile selects another LocalQueue on same ClusterQueue",
			launch: retryLaunchSpec{
				explicitQueue:   "auto",
				implicitProfile: true,
				launchProfile:   &researchAutoProfile,
			},
			workspace:         movedTeamWorkspace,
			profiles:          []profile.ResolvedWorkloadProfile{researchAutoProfileRetry, platformAutoProfile},
			wantProfileInputQ: "auto",
			wantQueue:         "platform-queue",
			wantQueueAuto:     true,
			wantProfileName:   "azure.platform.training.s",
			wantClusterQueue:  "old-cq",
			wantTeam:          "platform",
			wantWorkspaceTeam: "platform",
			wantTeamFromWS:    true,
		},
		{
			name: "keeps explicit policy.queue pinned when workspace switches LocalQueue",
			launch: retryLaunchSpec{
				explicitQueue:  "jobqueue",
				clearConnQueue: true,
			},
			workspace:         switchedWorkspace,
			wantErrSubstrings: []string{`queue "jobqueue" conflicts with TauWorkspace "training" LocalQueue "queue-b"`},
		},
		{
			name: "keeps explicit policy.queue pinned when profile selects another LocalQueue on same ClusterQueue",
			launch: retryLaunchSpec{
				explicitTeam:    "research",
				explicitQueue:   "research-queue",
				implicitProfile: true,
				launchProfile:   &researchAutoProfile,
				noWorkspace:     true,
			},
			profiles:          []profile.ResolvedWorkloadProfile{renamedResearchProfile},
			wantErrSubstrings: []string{`policy.queue="research-queue" conflicts with authoritative workload profile "azure.research.training.s" value "platform-queue"`},
		},
	}

	for _, tc := range placementCases {
		t.Run(tc.name, func(t *testing.T) {
			opts := f.retryOpts(t, tc.launch)
			verifyCalls := 0
			var verifyQueue compatibleQueueVerifyFunc
			if tc.verifiedQueueCQ != "" {
				verifyQueue = func(_ context.Context, _, _, namespace, queue string) (string, error) {
					verifyCalls++
					if namespace != "team-alpha" || queue != "jobqueue" {
						t.Fatalf("verifyCompatibleQueue(%q, %q)", namespace, queue)
					}
					return tc.verifiedQueueCQ, nil
				}
			}
			var onProfile func(unresolvedRunOptions)
			if tc.wantProfileInputQ != "" {
				onProfile = func(dispatch unresolvedRunOptions) {
					if dispatch.queue != tc.wantProfileInputQ {
						t.Fatalf("profile input queue = %q, want %q", dispatch.queue, tc.wantProfileInputQ)
					}
				}
			}

			got, err := resolveRetryDispatch(
				context.Background(),
				f.cmd,
				opts,
				opts.dispatch,
				f.hooks(t, retryHookSpec{
					workspace:   tc.workspace,
					profiles:    tc.profiles,
					verifyQueue: verifyQueue,
					onProfile:   onProfile,
				}),
			)
			if tc.verifiedQueueCQ != "" && verifyCalls != 1 {
				t.Fatalf("verifyCompatibleQueue calls = %d, want 1", verifyCalls)
			}
			if len(tc.wantErrSubstrings) > 0 {
				if err == nil {
					t.Fatalf("expected error containing %v, got nil", tc.wantErrSubstrings)
				}
				for _, want := range tc.wantErrSubstrings {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("error %q missing %q", err.Error(), want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveRetryDispatch() unexpected error: %v", err)
			}
			wantProfileName := tc.wantProfileName
			if wantProfileName == "" {
				wantProfileName = "azure.research.training.s"
			}
			if got.queue != tc.wantQueue ||
				got.queueAuto != tc.wantQueueAuto ||
				got.profileName != wantProfileName ||
				got.workspaceClusterQueue != tc.wantClusterQueue ||
				got.selectedWorkloadProfile == nil ||
				got.selectedWorkloadProfile.ClusterQueue != tc.wantClusterQueue ||
				got.team != tc.wantTeam ||
				got.workspaceTeam != tc.wantWorkspaceTeam ||
				got.teamFromWorkspace != tc.wantTeamFromWS ||
				got.teamInferred {
				t.Fatalf(
					"refreshed dispatch = queue:%q auto:%t profile:%q workspaceCQ:%q profileCQ:%v team:%q workspaceTeam:%q fromWS:%t inferred:%t",
					got.queue,
					got.queueAuto,
					got.profileName,
					got.workspaceClusterQueue,
					got.selectedWorkloadProfile,
					got.team,
					got.workspaceTeam,
					got.teamFromWorkspace,
					got.teamInferred,
				)
			}
		})
	}

	t.Run("preserves policy.queue auto across capacity wait when workspace moves teams", func(t *testing.T) {
		opts := f.retryOpts(t, retryLaunchSpec{
			explicitQueue:   "auto",
			implicitProfile: true,
			launchProfile:   &researchAutoProfile,
		})
		// Ensure queueAuto still overrides an explicit queue mark from callers that bypass configToDispatch.
		opts.dispatch.explicitPolicyFields["queue"] = true

		var out bytes.Buffer
		polls := 0
		got, err := awaitHotVolumeCapacity(
			context.Background(),
			&out,
			func(ctx context.Context, dispatch unresolvedRunOptions) (unresolvedRunOptions, error) {
				polls++
				ws := f.launchWorkspace
				if polls >= 2 {
					ws = movedTeamWorkspace
				}
				resolved, err := resolveRetryDispatch(ctx, f.cmd, opts, dispatch, f.hooks(t, retryHookSpec{
					workspace: ws,
					profiles:  []profile.ResolvedWorkloadProfile{researchAutoProfileRetry, platformAutoProfile},
					onProfile: func(in unresolvedRunOptions) {
						if in.queue != "auto" {
							t.Fatalf("poll %d profile input queue = %q, want auto", polls, in.queue)
						}
					},
				}))
				if err != nil {
					return resolved, err
				}
				if polls == 1 {
					selected := *resolved.selectedWorkloadProfile
					selected.Selection.HotVolumeCapacityDeferred = true
					resolved.selectedWorkloadProfile = &selected
				}
				return resolved, nil
			},
			opts.dispatch,
			time.Minute,
			time.Millisecond,
		)
		if err != nil {
			t.Fatalf("awaitHotVolumeCapacity() unexpected error: %v", err)
		}
		if polls != 2 || hotVolumeCapacityDeferred(got) ||
			got.queue != "platform-queue" || !got.queueAuto ||
			got.profileName != "azure.platform.training.s" ||
			got.team != "platform" ||
			got.selectedWorkloadProfile.ClusterQueue != "old-cq" {
			t.Fatalf("capacity wait result = polls:%d queue:%q auto:%t profile:%q team:%q deferred:%t",
				polls, got.queue, got.queueAuto, got.profileName, got.team, hotVolumeCapacityDeferred(got))
		}
	})

	t.Run("accepts recreated LocalQueue when workspace and profile both report new ClusterQueue", func(t *testing.T) {
		opts := f.retryOpts(t, retryLaunchSpec{})
		updatedWorkspace := f.launchWorkspace
		updatedWorkspace.Status.Queue.ClusterQueue = "new-cq"
		updatedProfile := f.profile(12, "new-cq")

		var gotDispatch unresolvedRunOptions
		var buf bytes.Buffer
		terminalCalls := 0
		deleteCalls := 0
		resubmits := 0
		retryErr := retryLoopWithHooks(&buf, opts, retryHooks{
			waitForTerminal: func() (status.Snapshot, terminalState, error) {
				terminalCalls++
				if terminalCalls == 1 {
					return preemptedSnapshot(), terminalFailed, nil
				}
				return successSnapshot(), terminalSuccess, nil
			},
			prepareResubmit: func(int, string) error {
				resolved, err := resolveRetryDispatch(
					context.Background(),
					f.cmd,
					opts,
					opts.dispatch,
					f.hooks(t, retryHookSpec{
						workspace: updatedWorkspace,
						profiles:  []profile.ResolvedWorkloadProfile{updatedProfile},
					}),
				)
				if err != nil {
					return err
				}
				gotDispatch = resolved
				return nil
			},
			deleteWorkload: func() error {
				deleteCalls++
				return nil
			},
			resubmit: func(int, string) error {
				resubmits++
				return nil
			},
			sleep: func(time.Duration) error { return nil },
		})
		if retryErr != nil {
			t.Fatalf("retry with updated LocalQueue backing failed: %v", retryErr)
		}
		if deleteCalls != 1 || resubmits != 1 {
			t.Fatalf("deleteCalls=%d resubmits=%d, want 1 and 1", deleteCalls, resubmits)
		}
		if gotDispatch.queue != "jobqueue" ||
			gotDispatch.workspaceClusterQueue != "new-cq" ||
			gotDispatch.selectedWorkloadProfile == nil ||
			gotDispatch.selectedWorkloadProfile.ClusterQueue != "new-cq" {
			t.Fatalf("refreshed retry dispatch = %#v", gotDispatch)
		}
	})

	t.Run("rejects genuine ClusterQueue mismatch before deleting failed workload", func(t *testing.T) {
		opts := f.retryOpts(t, retryLaunchSpec{})
		driftedWorkspace := f.launchWorkspace
		driftedWorkspace.Status.Queue.ClusterQueue = "drifted-cq"

		var buf bytes.Buffer
		deleteCalls := 0
		retryErr := retryLoopWithHooks(&buf, opts, retryHooks{
			waitForTerminal: func() (status.Snapshot, terminalState, error) {
				return preemptedSnapshot(), terminalFailed, nil
			},
			prepareResubmit: func(int, string) error {
				_, err := resolveRetryDispatch(
					context.Background(),
					f.cmd,
					opts,
					opts.dispatch,
					f.hooks(t, retryHookSpec{
						workspace: driftedWorkspace,
						profiles:  []profile.ResolvedWorkloadProfile{oldCQProfile},
					}),
				)
				return err
			},
			deleteWorkload: func() error {
				deleteCalls++
				return nil
			},
			sleep: func(time.Duration) error { return nil },
		})
		if retryErr == nil ||
			!strings.Contains(retryErr.Error(), `"drifted-cq"`) ||
			!strings.Contains(retryErr.Error(), `"old-cq"`) {
			t.Fatalf("expected ClusterQueue mismatch rejection, got %v", retryErr)
		}
		if deleteCalls != 0 {
			t.Fatalf("mismatch deleted workload %d times", deleteCalls)
		}
	})
}
