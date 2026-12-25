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
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/Azure/taugrid/core/status"
)

func TestRunStatusRegistersRunProfileFlag(t *testing.T) {
	if flag := newRunStatusCmd().Flags().Lookup("run-profile"); flag == nil {
		t.Fatal("tau run status must support the --run-profile handoff")
	}
}

func TestRunStatusRegistersDiagnosticHintsFlag(t *testing.T) {
	if flag := newRunStatusCmd().Flags().Lookup("diagnostic-hints"); flag == nil {
		t.Fatal("tau run status must support --diagnostic-hints")
	}
}

func TestRunStatusRegistersMachineReadableOutputFlag(t *testing.T) {
	flag := newRunStatusCmd().Flags().Lookup("output")
	if flag == nil {
		t.Fatal("tau run status must support --output")
	}
	if flag.DefValue != "table" {
		t.Fatalf("tau run status --output default = %q, want table", flag.DefValue)
	}
}

func TestRunStatusRegistersUntilFlag(t *testing.T) {
	flag := newRunStatusCmd().Flags().Lookup("until")
	if flag == nil {
		t.Fatal("tau run status must support --until")
	}
	if flag.DefValue != "ready" {
		t.Fatalf("tau run status --until default = %q, want ready", flag.DefValue)
	}
}

func TestRunStatusUntilFlagValidation(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "invalid until with watch",
			args:    []string{"train-001", "--watch", "--until", "done"},
			wantErr: "--until must be one of: ready, complete",
		},
		{
			name:    "empty until with watch",
			args:    []string{"train-001", "--watch", "--until", ""},
			wantErr: "--until must be one of: ready, complete",
		},
		{
			name:    "invalid until without watch",
			args:    []string{"train-001", "--until", "done"},
			wantErr: "--until must be one of: ready, complete",
		},
		{
			name:    "until complete without watch",
			args:    []string{"train-001", "--until", "complete"},
			wantErr: "--until requires --watch",
		},
		{
			name:    "explicit until ready without watch",
			args:    []string{"train-001", "--until", "ready"},
			wantErr: "--until requires --watch",
		},
		{
			name:    "until complete with watch and json output",
			args:    []string{"train-001", "--watch", "--until", "complete", "--output", "json"},
			wantErr: "--output json cannot be used with --watch",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			cmd := newRunStatusCmd()
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Execute(%v) error = %v, want substring %q", tt.args, err, tt.wantErr)
			}
		})
	}
}

func TestValidateStatusRunOptionsAllowsTableAndJSONModes(t *testing.T) {
	tests := []struct {
		name string
		opts statusRunOptions
	}{
		{
			name: "default table snapshot",
			opts: statusRunOptions{Output: "table", Until: watchUntilReady},
		},
		{
			name: "default json snapshot",
			opts: statusRunOptions{Output: "json", Until: watchUntilReady},
		},
		{
			name: "watch table until ready",
			opts: statusRunOptions{Watch: true, Output: "table", Until: watchUntilReady},
		},
		{
			name: "watch table until complete",
			opts: statusRunOptions{Watch: true, Output: "table", Until: watchUntilComplete},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateStatusRunOptions(newRunStatusCmd(), tt.opts); err != nil {
				t.Fatalf("validateStatusRunOptions(%+v) unexpected error: %v", tt.opts, err)
			}
		})
	}
}

func TestRunStatusHelpDistinguishesSummaryAndCompleteJSON(t *testing.T) {
	help := newRunStatusCmd().Long
	for _, want := range []string{
		"decision-oriented lifecycle summary",
		"--output json for the complete versioned record",
		"Kueue admission details",
	} {
		if !strings.Contains(help, want) {
			t.Fatalf("status help missing %q:\n%s", want, help)
		}
	}
}

func TestResolveRunStatusConnectionKeepsJSONStdoutClean(t *testing.T) {
	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	_, _, _, err := resolveRunStatusConnection(cmd, "json", func(cmd *cobra.Command) (string, string, func(), error) {
		_, _ = io.WriteString(cmd.OutOrStdout(), "Activating workspace connection...\n")
		return "research", "ray", func() {}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(cmd.OutOrStdout(), `{"kind":"RunStatus"}`)
	var document map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, stdout.String())
	}
	if got := stderr.String(); !strings.Contains(got, "Activating workspace connection") {
		t.Fatalf("connection progress was not redirected to stderr: %q", got)
	}
}

func TestActiveKubeconfigPathRequiresSingleResolvedPath(t *testing.T) {
	t.Setenv("KUBECONFIG", "/tmp/resolved-kubeconfig")
	if got := activeKubeconfigPath(); got != "/tmp/resolved-kubeconfig" {
		t.Fatalf("active kubeconfig = %q", got)
	}
	t.Setenv("KUBECONFIG", strings.Join([]string{"/tmp/first", "/tmp/second"}, string(os.PathListSeparator)))
	if got := activeKubeconfigPath(); got != "" {
		t.Fatalf("multi-file kubeconfig must not become --kubeconfig: %q", got)
	}
}

func TestRenderKubectlDiagnosticHintsUsesResolvedPodAndContainer(t *testing.T) {
	got := renderKubectlDiagnosticHints("research'admin", "/tmp/research kube'config", "tau-default", "external-batch-job", status.Snapshot{
		Pods: []status.Pod{{
			Name: "external-batch-pod",
			Containers: []status.Container{{
				Name: "trainer", State: "running", RestartCount: 1,
			}},
		}},
	})
	for _, want := range []string{
		`'--context' 'research'"'"'admin'`,
		`'--kubeconfig' '/tmp/research kube'"'"'config'`,
		`'top' 'pod' 'external-batch-pod' '--containers'`,
		`'logs' 'external-batch-pod' '-c' 'trainer' '--previous' '--timestamps=true'`,
		`'exec' '-it' 'external-batch-pod' '-c' 'trainer' '--' '/bin/sh'`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("hints %q missing %q", got, want)
		}
	}
}

func TestRenderKubectlDiagnosticHintsUsesRayPodNamesAndCurrentLogs(t *testing.T) {
	got := renderKubectlDiagnosticHints("", "", "ray", "train", status.Snapshot{
		RayJob: status.RayJob{Found: true, RayClusterName: "train-cluster"},
		Pods: []status.Pod{{
			Name:       "train-worker",
			Containers: []status.Container{{Name: "ray-worker", State: "running"}},
		}, {
			Name:       "train-head",
			Containers: []status.Container{{Name: "ray-head", State: "running"}},
		}},
	})
	if !strings.Contains(got, "'top' 'pod' 'train-worker' '--containers'") ||
		!strings.Contains(got, "'top' 'pod' 'train-head' '--containers'") ||
		strings.Contains(got, "'train-worker' 'train-head'") {
		t.Fatalf("Ray top hint = %q", got)
	}
	if !strings.Contains(got, "'logs' 'train-worker' '-c' 'ray-worker' '--timestamps=true'") || strings.Contains(got, "'--previous'") {
		t.Fatalf("Ray log hint = %q", got)
	}
}

func TestRenderKubectlDiagnosticHintsPrefersCurrentFailureOverPreviousAttempt(t *testing.T) {
	exitCode := int32(1)
	lastExitCode := int32(2)
	got := renderKubectlDiagnosticHints("", "", "tau-default", "external-batch-job", status.Snapshot{
		Pods: []status.Pod{{
			Name: "external-batch-pod",
			Containers: []status.Container{{
				Name: "restarted-worker", RestartCount: 1, LastExitCode: &lastExitCode,
			}, {
				Name: "failed-worker", ExitCode: &exitCode,
			}},
		}},
	})
	if !strings.Contains(got, "'logs' 'external-batch-pod' '-c' 'failed-worker' '--timestamps=true'") {
		t.Fatalf("hints must target current failed container: %q", got)
	}
	if strings.Contains(got, "'--previous'") {
		t.Fatalf("hints must not request previous logs while a current failure exists: %q", got)
	}
}

func TestRenderKubectlDiagnosticHintsUsesCurrentLogsForRestartedFinalFailure(t *testing.T) {
	exitCode := int32(1)
	lastExitCode := int32(2)
	got := renderKubectlDiagnosticHints("", "", "tau-default", "external-batch-job", status.Snapshot{
		Pods: []status.Pod{{
			Name: "external-batch-pod",
			Containers: []status.Container{{
				Name: "failed-worker", RestartCount: 1, ExitCode: &exitCode, LastExitCode: &lastExitCode,
			}},
		}},
	})
	if !strings.Contains(got, "'logs' 'external-batch-pod' '-c' 'failed-worker' '--timestamps=true'") {
		t.Fatalf("hints must target current failed container: %q", got)
	}
	if strings.Contains(got, "'--previous'") {
		t.Fatalf("hints must not request previous logs for a final current failure: %q", got)
	}
}

func TestRenderKubectlDiagnosticHintsOmitsExecForTerminalContainer(t *testing.T) {
	exitCode := int32(1)
	got := renderKubectlDiagnosticHints("", "", "tau-default", "external-batch-job", status.Snapshot{
		Pods: []status.Pod{{
			Name: "external-batch-pod",
			Containers: []status.Container{{
				Name: "failed-worker", State: "terminated", ExitCode: &exitCode,
			}},
		}},
	})
	if !strings.Contains(got, "'logs' 'external-batch-pod' '-c' 'failed-worker' '--timestamps=true'") {
		t.Fatalf("terminal hints must retain current logs: %q", got)
	}
	if strings.Contains(got, "'exec'") {
		t.Fatalf("terminal hints must not emit an unusable exec command: %q", got)
	}
}

func TestRenderKubectlDiagnosticHintsWithoutPodsStaysSelectorBased(t *testing.T) {
	got := renderKubectlDiagnosticHints("", "", "tau-default", "external-batch-job", status.Snapshot{})
	if !strings.Contains(got, "'logs' '-l' 'job-name=external-batch-job' '--all-containers=true'") {
		t.Fatalf("hints = %q", got)
	}
	if strings.Contains(got, "'exec'") {
		t.Fatalf("hints should not render exec without a pod: %q", got)
	}
}

func TestRenderKubectlDiagnosticHintsUsesJobPrecedenceForSameNameCollision(t *testing.T) {
	got := renderKubectlDiagnosticHints("", "", "tau-default", "shared-name", status.Snapshot{
		JobFound: true,
		RayJob:   status.RayJob{Found: true, RayClusterName: "shared-name-cluster"},
		Pods: []status.Pod{{
			Name:       "batch-pod",
			Containers: []status.Container{{Name: "worker", State: "running"}},
		}, {
			Name:       "ray-pod",
			Containers: []status.Container{{Name: "ray-worker", State: "running"}},
		}},
	})
	if !strings.Contains(got, "'job-name=shared-name'") {
		t.Fatalf("collision hints must use Job selector: %q", got)
	}
	for _, unwanted := range []string{"ray.io/cluster", "batch-pod", "ray-pod", "'exec'"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("collision hints must not contain %q: %q", unwanted, got)
		}
	}
}

func TestRunLogsRegistersDetailedBatchFlags(t *testing.T) {
	cmd := newRunLogsCmd()
	for _, name := range []string{"container", "all-containers", "previous", "timestamps", "prefix"} {
		if cmd.Flags().Lookup(name) == nil {
			t.Fatalf("tau run logs missing --%s", name)
		}
	}
}

func TestRunLifecycleQueriesRegisterWorkspaceFlag(t *testing.T) {
	tests := map[string]func() *cobra.Command{
		"status": newRunStatusCmd,
		"logs":   newRunLogsCmd,
		"get":    newRunGetCmd,
		"cancel": newRunCancelCmd,
	}
	for name, build := range tests {
		t.Run(name, func(t *testing.T) {
			cmd := build()
			flag := cmd.Flags().Lookup("workspace")
			if flag == nil {
				t.Fatalf("tau run %s must accept --workspace", name)
			}
			if flag.DefValue != "" {
				t.Fatalf("tau run %s --workspace default = %q, want empty", name, flag.DefValue)
			}
			if err := cmd.Flags().Set("workspace", "research"); err != nil {
				t.Fatalf("set tau run %s --workspace: %v", name, err)
			}
			if got, err := cmd.Flags().GetString("workspace"); err != nil || got != "research" {
				t.Fatalf("tau run %s --workspace = %q, %v", name, got, err)
			}
		})
	}
}

func TestWatchStatusCommand_MultiKueueProgressesUntilReady(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	snapshots := []status.Snapshot{
		multiKueueWatchSnapshot(status.MultiKueueStatePending),
		multiKueueWatchSnapshot(status.MultiKueueStateNominated),
		multiKueueWatchSnapshot(status.MultiKueueStateSelected),
		multiKueueWatchSnapshot(status.MultiKueueStateRetry),
		multiKueueWatchSnapshot(status.MultiKueueStateReady),
	}
	calls := 0
	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace: "ray",
		Interval:  time.Millisecond,
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			snap := snapshots[calls]
			calls++
			return snap, nil
		},
		wait:        func(context.Context, time.Duration) error { return nil },
		clearScreen: func(io.Writer) {},
	})
	if err != nil {
		t.Fatalf("watch should stop on Ready, got %v", err)
	}
	if calls != len(snapshots) {
		t.Fatalf("expected %d snapshots, got %d", len(snapshots), calls)
	}
}

func TestWatchStatusCommand_MultiKueueRejectedFails(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace: "ray",
		Interval:  time.Millisecond,
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			return multiKueueWatchSnapshot(status.MultiKueueStateRejected), nil
		},
		wait:        func(context.Context, time.Duration) error { return nil },
		clearScreen: func(io.Writer) {},
	})
	if err == nil || !strings.Contains(err.Error(), "startup phase failed") {
		t.Fatalf("expected rejected placement failure, got %v", err)
	}
}

func TestWatchStatusCommand_MultiKueueManagerViewWithoutLocalPodsDoesNotExitEarly(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	calls := 0
	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace:     "ray",
		Interval:      time.Millisecond,
		MaxIterations: 2,
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			calls++
			return multiKueueWatchSnapshot(status.MultiKueueStateSelected), nil
		},
		wait:        func(context.Context, time.Duration) error { return nil },
		clearScreen: func(io.Writer) {},
	})
	if err != nil {
		t.Fatalf("selected manager-view status should keep watching until max iterations, got %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected watch to continue through max iterations, got %d fetches", calls)
	}
}

func TestWatchStatusCommand_GenericAdmissionChecksDoNotTriggerMultiKueueTermination(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	calls := 0
	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace:     "ray",
		Interval:      time.Millisecond,
		MaxIterations: 2,
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			calls++
			return status.Snapshot{
				Name:      "train-001",
				Namespace: "ray",
				JobFound:  true,
				Workloads: []status.Workload{{
					Name: "train-001",
					AdmissionChecks: []status.AdmissionCheck{
						{Name: "quota-check", State: "Rejected", Message: "quota full"},
					},
				}},
			}, nil
		},
		wait:        func(context.Context, time.Duration) error { return nil },
		clearScreen: func(io.Writer) {},
	})
	if err != nil {
		t.Fatalf("generic admission checks should not be treated as MultiKueue watch failure, got %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected watch to continue through max iterations, got %d fetches", calls)
	}
}

func TestWatchStatusCommand_MultiKueueReadyPlusGenericPendingKeepsWatching(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	calls := 0
	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace:     "ray",
		Interval:      time.Millisecond,
		MaxIterations: 2,
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			calls++
			snap := multiKueueWatchSnapshot(status.MultiKueueStateReady)
			snap.JobActive = 0
			snap.Workloads[0].AdmissionChecks = append(snap.Workloads[0].AdmissionChecks,
				status.AdmissionCheck{Name: "quota-check", State: "Pending", ControllerName: "kueue.x-k8s.io/provisioning"},
			)
			return snap, nil
		},
		wait:        func(context.Context, time.Duration) error { return nil },
		clearScreen: func(io.Writer) {},
	})
	if err != nil {
		t.Fatalf("generic pending admission checks should keep watching, got %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected watch to continue through max iterations, got %d fetches", calls)
	}
}

func TestWatchStatusCommand_MultiKueueReadyPlusGenericRejectedFails(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace: "ray",
		Interval:  time.Millisecond,
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			snap := multiKueueWatchSnapshot(status.MultiKueueStateReady)
			snap.JobActive = 0
			snap.Workloads[0].AdmissionChecks = append(snap.Workloads[0].AdmissionChecks,
				status.AdmissionCheck{Name: "quota-check", State: "Rejected", ControllerName: "kueue.x-k8s.io/provisioning"},
			)
			return snap, nil
		},
		wait:        func(context.Context, time.Duration) error { return nil },
		clearScreen: func(io.Writer) {},
	})
	if err == nil || !strings.Contains(err.Error(), "startup phase failed") {
		t.Fatalf("generic rejected admission checks should fail watch even when placement is ready, got %v", err)
	}
}

func TestWatchStatusCommand_MultiKueueReadyStopsWithoutWaitingForMirroredRayJobRunning(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	calls := 0
	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace: "ray",
		Interval:  time.Millisecond,
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			calls++
			return status.Snapshot{
				Name:      "train-001",
				Namespace: "ray",
				RayJob: status.RayJob{
					Found:               true,
					Name:                "train-001",
					ManagedBy:           "kueue.x-k8s.io/multikueue",
					JobDeploymentStatus: "Initializing",
				},
				Workloads: []status.Workload{{
					Name:        "train-001",
					Admitted:    true,
					Phase:       "Admitted",
					ClusterName: "worker-a",
					AdmissionChecks: []status.AdmissionCheck{
						{Name: "multikueue", State: "Ready", Message: "reservation acquired", ControllerName: "kueue.x-k8s.io/multikueue"},
					},
				}},
			}, nil
		},
		wait:        func(context.Context, time.Duration) error { return nil },
		clearScreen: func(io.Writer) {},
	})
	if err != nil {
		t.Fatalf("watch should stop on MultiKueue placement Ready, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected ready placement to stop after one snapshot, got %d fetches", calls)
	}
}

func TestWatchStatusCommand_MultiKueueSuspendedRayJobKeepsWatching(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	calls := 0
	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace:     "ray",
		Interval:      time.Millisecond,
		MaxIterations: 2,
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			calls++
			return status.Snapshot{
				Name:      "train-001",
				Namespace: "ray",
				RayJob: status.RayJob{
					Found:               true,
					Name:                "train-001",
					ManagedBy:           "kueue.x-k8s.io/multikueue",
					JobDeploymentStatus: "Suspended",
				},
			}, nil
		},
		wait:        func(context.Context, time.Duration) error { return nil },
		clearScreen: func(io.Writer) {},
	})
	if err != nil {
		t.Fatalf("suspended manager-view RayJob should keep watching until max iterations, got %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected watch to continue through max iterations, got %d fetches", calls)
	}
}

func TestWatchStatusCommand_MultiKueueSuspendedReadyRayJobKeepsWatching(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	calls := 0
	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace:     "ray",
		Interval:      time.Millisecond,
		MaxIterations: 2,
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			calls++
			return status.Snapshot{
				Name:      "train-001",
				Namespace: "ray",
				RayJob: status.RayJob{
					Found:               true,
					Name:                "train-001",
					ManagedBy:           "kueue.x-k8s.io/multikueue",
					JobDeploymentStatus: "Suspended",
				},
				Workloads: []status.Workload{{
					Name:        "train-001",
					ClusterName: "worker-a",
					AdmissionChecks: []status.AdmissionCheck{
						{Name: "multikueue", State: "Ready", Message: "reservation acquired", ControllerName: "kueue.x-k8s.io/multikueue"},
					},
				}},
			}, nil
		},
		wait:        func(context.Context, time.Duration) error { return nil },
		clearScreen: func(io.Writer) {},
	})
	if err != nil {
		t.Fatalf("suspended manager-view RayJob with ready placement should keep watching until max iterations, got %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected watch to continue through max iterations, got %d fetches", calls)
	}
}

func TestWatchStatusCommand_MultiKueueTerminalPrecedence(t *testing.T) {
	tests := []struct {
		name    string
		snap    status.Snapshot
		wantErr string
	}{
		{
			name: "complete beats rejected placement",
			snap: status.Snapshot{
				Name:          "train-001",
				Namespace:     "ray",
				JobFound:      true,
				JobConditions: []status.Condition{{Type: "Complete", Status: "True"}},
				Workloads: []status.Workload{{
					Name: "train-001",
					AdmissionChecks: []status.AdmissionCheck{
						{Name: "multikueue", State: "Rejected", Message: "quota exceeded", ControllerName: "kueue.x-k8s.io/multikueue"},
					},
				}},
			},
		},
		{
			name: "failed beats ready placement",
			snap: status.Snapshot{
				Name:          "train-001",
				Namespace:     "ray",
				JobFound:      true,
				JobConditions: []status.Condition{{Type: "Failed", Status: "True", Reason: "BackoffLimitExceeded"}},
				Workloads: []status.Workload{{
					Name: "train-001",
					AdmissionChecks: []status.AdmissionCheck{
						{Name: "multikueue", State: "Ready", Message: "reservation acquired", ControllerName: "kueue.x-k8s.io/multikueue"},
					},
				}},
			},
			wantErr: "startup phase failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&buf)
			cmd.SetErr(&buf)
			cmd.SetContext(context.Background())
			err := watchStatusCommandWithHooks(cmd, statusRunOptions{
				Namespace: "ray",
				Interval:  time.Millisecond,
			}, "train-001", watchStatusHooks{
				fetch: func(context.Context) (status.Snapshot, error) {
					return tt.snap, nil
				},
				wait:        func(context.Context, time.Duration) error { return nil },
				clearScreen: func(io.Writer) {},
			})
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected success, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func multiKueueWatchSnapshot(state status.MultiKueueState) status.Snapshot {
	snap := status.Snapshot{
		Name:         "train-001",
		Namespace:    "ray",
		JobFound:     true,
		JobManagedBy: "kueue.x-k8s.io/multikueue",
	}
	workload := status.Workload{Name: "train-001"}
	switch state {
	case status.MultiKueueStateNominated:
		workload.NominatedClusterNames = []string{"worker-a", "worker-b"}
	case status.MultiKueueStateSelected:
		workload.ClusterName = "worker-a"
	case status.MultiKueueStateRetry:
		workload.ClusterName = "worker-a"
		workload.AdmissionChecks = []status.AdmissionCheck{{Name: "multikueue", State: "Retry", Message: "retrying reservation", ControllerName: "kueue.x-k8s.io/multikueue"}}
	case status.MultiKueueStateReady:
		snap.JobActive = 1
		workload.Admitted = true
		workload.Phase = "Admitted"
		workload.ClusterName = "worker-a"
		workload.AdmissionChecks = []status.AdmissionCheck{{Name: "multikueue", State: "Ready", Message: "reservation acquired", ControllerName: "kueue.x-k8s.io/multikueue"}}
	case status.MultiKueueStateRejected:
		workload.AdmissionChecks = []status.AdmissionCheck{{Name: "multikueue", State: "Rejected", Message: "quota exceeded", ControllerName: "kueue.x-k8s.io/multikueue"}}
	}
	if state != status.MultiKueueStatePending {
		snap.Workloads = []status.Workload{workload}
	}
	return snap
}

func batchJobWatchSnapshot(state string) status.Snapshot {
	snap := status.Snapshot{
		Name:      "train-001",
		Namespace: "ray",
		JobFound:  true,
	}
	switch state {
	case "pending":
		snap.JobSuspended = true
		snap.Workloads = []status.Workload{{Name: "train-001", Queue: "research", Phase: "Pending", Admitted: false}}
	case "running":
		snap.JobActive = 1
		snap.Workloads = []status.Workload{{Name: "train-001", Queue: "research", Phase: "Admitted", Admitted: true}}
		snap.Pods = []status.Pod{{
			Name:  "train-001-worker-0",
			Phase: "Running",
			Node:  "node-0",
			Ready: "1/1",
			Conditions: []status.Condition{{
				Type:   "Ready",
				Status: "True",
			}},
			Containers: []status.Container{{
				Name:  "trainer",
				State: "running",
				Ready: true,
			}},
		}}
	case "complete":
		snap.JobSucceeded = 1
		snap.JobConditions = []status.Condition{{Type: "Complete", Status: "True"}}
		snap.Workloads = []status.Workload{{Name: "train-001", Queue: "research", Phase: "Finished", Admitted: true}}
	case "failed":
		snap.JobFailed = 1
		snap.JobConditions = []status.Condition{{Type: "Failed", Status: "True", Reason: "BackoffLimitExceeded"}}
		snap.Workloads = []status.Workload{{Name: "train-001", Queue: "research", Phase: "Finished", Admitted: true}}
	}
	return snap
}

func TestWatchStatusCommand_DefaultUntilReadyStopsOnRunning(t *testing.T) {
	for _, until := range []string{"", watchUntilReady} {
		name := until
		if name == "" {
			name = "default"
		}
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&buf)
			cmd.SetErr(&buf)
			cmd.SetContext(context.Background())

			snapshots := []status.Snapshot{
				batchJobWatchSnapshot("pending"),
				batchJobWatchSnapshot("running"),
				batchJobWatchSnapshot("complete"),
			}
			calls := 0
			err := watchStatusCommandWithHooks(cmd, statusRunOptions{
				Namespace: "ray",
				Interval:  time.Millisecond,
				Until:     until,
			}, "train-001", watchStatusHooks{
				fetch: func(context.Context) (status.Snapshot, error) {
					snap := snapshots[calls]
					calls++
					return snap, nil
				},
				wait:        func(context.Context, time.Duration) error { return nil },
				clearScreen: func(io.Writer) {},
			})
			if err != nil {
				t.Fatalf("watch until ready should stop cleanly on Running, got %v", err)
			}
			if calls != 2 {
				t.Fatalf("expected watch until ready to stop on Running after 2 fetches, got %d", calls)
			}
		})
	}
}

func TestWatchStatusCommand_UntilCompleteContinuesThroughRunningToComplete(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	snapshots := []status.Snapshot{
		batchJobWatchSnapshot("pending"),
		batchJobWatchSnapshot("running"),
		batchJobWatchSnapshot("running"),
		batchJobWatchSnapshot("complete"),
	}
	calls := 0
	var waited []time.Duration
	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace: "ray",
		Interval:  5 * time.Millisecond,
		Until:     watchUntilComplete,
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			snap := snapshots[calls]
			calls++
			return snap, nil
		},
		wait: func(_ context.Context, d time.Duration) error {
			waited = append(waited, d)
			return nil
		},
		clearScreen: func(io.Writer) {},
	})
	if err != nil {
		t.Fatalf("watch until complete should exit nil on Complete, got %v", err)
	}
	if calls != len(snapshots) {
		t.Fatalf("expected %d fetches, got %d", len(snapshots), calls)
	}
	if len(waited) != len(snapshots)-1 {
		t.Fatalf("expected %d waits, got %d", len(snapshots)-1, len(waited))
	}
	for i, d := range waited {
		if d != 5*time.Millisecond {
			t.Fatalf("wait[%d] = %v, want 5ms", i, d)
		}
	}
	if !strings.Contains(buf.String(), "(until complete)") {
		t.Fatalf("expected watch header to display until complete:\n%s", buf.String())
	}
}

func TestWatchStatusCommand_UntilCompleteExitsNonZeroWhenRunningFails(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	snapshots := []status.Snapshot{
		batchJobWatchSnapshot("pending"),
		batchJobWatchSnapshot("running"),
		batchJobWatchSnapshot("failed"),
	}
	calls := 0
	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace: "ray",
		Interval:  time.Millisecond,
		Until:     watchUntilComplete,
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			snap := snapshots[calls]
			calls++
			return snap, nil
		},
		wait:        func(context.Context, time.Duration) error { return nil },
		clearScreen: func(io.Writer) {},
	})
	if err == nil || !strings.Contains(err.Error(), "run failed for ray/train-001") {
		t.Fatalf("expected run failed error, got %v", err)
	}
	if calls != len(snapshots) {
		t.Fatalf("expected %d fetches, got %d", len(snapshots), calls)
	}
}

func TestWatchStatusCommand_UntilCompleteRayJobLifecycle(t *testing.T) {
	tests := []struct {
		name      string
		terminal  status.RayJob
		wantError bool
	}{
		{
			name:      "succeeded rayjob",
			terminal:  status.RayJob{Found: true, Name: "ray-001", JobDeploymentStatus: "Complete", JobStatus: "SUCCEEDED"},
			wantError: false,
		},
		{
			name:      "failed rayjob",
			terminal:  status.RayJob{Found: true, Name: "ray-001", JobDeploymentStatus: "Complete", JobStatus: "FAILED"},
			wantError: true,
		},
		{
			name:      "stopped rayjob",
			terminal:  status.RayJob{Found: true, Name: "ray-001", JobDeploymentStatus: "Complete", JobStatus: "STOPPED"},
			wantError: true,
		},
		{
			name:      "cancelled rayjob",
			terminal:  status.RayJob{Found: true, Name: "ray-001", JobDeploymentStatus: "Failed", JobStatus: "CANCELLED"},
			wantError: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&buf)
			cmd.SetErr(&buf)
			cmd.SetContext(context.Background())

			snapshots := []status.Snapshot{
				{
					Name:      "ray-001",
					Namespace: "ray",
					RayJob:    status.RayJob{Found: true, Name: "ray-001", JobDeploymentStatus: "Initializing"},
				},
				{
					Name:      "ray-001",
					Namespace: "ray",
					RayJob:    status.RayJob{Found: true, Name: "ray-001", JobDeploymentStatus: "Running", JobStatus: "RUNNING"},
				},
				{
					Name:      "ray-001",
					Namespace: "ray",
					RayJob:    tt.terminal,
				},
			}
			calls := 0
			err := watchStatusCommandWithHooks(cmd, statusRunOptions{
				Namespace: "ray",
				Interval:  time.Millisecond,
				Until:     watchUntilComplete,
			}, "ray-001", watchStatusHooks{
				fetch: func(context.Context) (status.Snapshot, error) {
					snap := snapshots[calls]
					calls++
					return snap, nil
				},
				wait:        func(context.Context, time.Duration) error { return nil },
				clearScreen: func(io.Writer) {},
			})
			if calls != len(snapshots) {
				t.Fatalf("expected %d fetches, got %d", len(snapshots), calls)
			}
			if tt.wantError {
				if err == nil || !strings.Contains(err.Error(), "run failed for ray/ray-001") {
					t.Fatalf("expected failure error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected nil error on completion, got %v", err)
			}
		})
	}
}

func TestWatchStatusCommand_UntilCompleteMultiKueueContinuesPastReady(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	completed := multiKueueWatchSnapshot(status.MultiKueueStateReady)
	completed.JobActive = 0
	completed.JobSucceeded = 1
	completed.JobConditions = []status.Condition{{Type: "Complete", Status: "True"}}

	snapshots := []status.Snapshot{
		multiKueueWatchSnapshot(status.MultiKueueStateSelected),
		multiKueueWatchSnapshot(status.MultiKueueStateReady),
		completed,
	}
	calls := 0
	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace: "ray",
		Interval:  time.Millisecond,
		Until:     watchUntilComplete,
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			snap := snapshots[calls]
			calls++
			return snap, nil
		},
		wait:        func(context.Context, time.Duration) error { return nil },
		clearScreen: func(io.Writer) {},
	})
	if err != nil {
		t.Fatalf("expected MultiKueue watch until complete to succeed, got %v", err)
	}
	if calls != len(snapshots) {
		t.Fatalf("expected watch until complete to continue past Ready (%d fetches), got %d", len(snapshots), calls)
	}
}

func TestWatchStatusCommand_UntilCompleteRejectsInvalidUntil(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	calls := 0
	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace: "ray",
		Interval:  time.Millisecond,
		Until:     "finished",
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			calls++
			return batchJobWatchSnapshot("running"), nil
		},
		wait:        func(context.Context, time.Duration) error { return nil },
		clearScreen: func(io.Writer) {},
	})
	if err == nil || !strings.Contains(err.Error(), "--until must be one of: ready, complete") {
		t.Fatalf("expected invalid --until error, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("invalid --until must fail before fetching snapshots, got %d fetches", calls)
	}
}

func TestWatchStatusCommand_UntilCompleteRespectsMaxIterations(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())

	calls := 0
	waits := 0
	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace:     "ray",
		Interval:      time.Millisecond,
		MaxIterations: 3,
		Until:         watchUntilComplete,
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			calls++
			return batchJobWatchSnapshot("running"), nil
		},
		wait: func(context.Context, time.Duration) error {
			waits++
			return nil
		},
		clearScreen: func(io.Writer) {},
	})
	if err != nil {
		t.Fatalf("expected max-iterations to exit nil, got %v", err)
	}
	if calls != 3 {
		t.Fatalf("expected 3 fetches, got %d", calls)
	}
	if waits != 2 {
		t.Fatalf("expected 2 waits, got %d", waits)
	}
}

func TestWatchStatusCommand_UntilCompleteRespectsContextCancellation(t *testing.T) {
	var buf bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(ctx)

	calls := 0
	err := watchStatusCommandWithHooks(cmd, statusRunOptions{
		Namespace: "ray",
		Interval:  time.Millisecond,
		Until:     watchUntilComplete,
	}, "train-001", watchStatusHooks{
		fetch: func(context.Context) (status.Snapshot, error) {
			calls++
			return batchJobWatchSnapshot("running"), nil
		},
		wait: func(waitCtx context.Context, _ time.Duration) error {
			cancel()
			return waitCtx.Err()
		},
		clearScreen: func(io.Writer) {},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 fetch before cancellation, got %d", calls)
	}
}
