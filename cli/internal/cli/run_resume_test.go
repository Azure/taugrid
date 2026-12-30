// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/client-go/dynamic"

	"github.com/Azure/taugrid/cli/internal/projectcatalog"
	"github.com/Azure/taugrid/cli/internal/resume"
	"github.com/Azure/taugrid/cli/internal/storage"
	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/cli/internal/workspaceconnection"
	"github.com/Azure/taugrid/core/experiment"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/status"
	"github.com/Azure/taugrid/core/workloadmeta"
)

func failedJobSnapshot(name string) status.Snapshot {
	return status.Snapshot{
		Name:      name,
		Namespace: "ray",
		JobFound:  true,
		JobConditions: []status.Condition{
			{Type: "Failed", Status: "True"},
		},
		Pods: []status.Pod{
			{Phase: "Failed"},
		},
	}
}

func multiKueueResumeCleanupSnapshot(name string, workloadNames ...string) status.Snapshot {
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

func TestResumePreflightNotFound(t *testing.T) {
	snap := status.Snapshot{Name: "missing", Namespace: "ray"}
	_, err := resumePreflight(snap, "missing", "", "", false)
	if err == nil {
		t.Fatal("expected error for missing workload")
	}
	if got := err.Error(); !strings.Contains(got, "no Job or RayJob") {
		t.Fatalf("unexpected error: %s", got)
	}
}

func TestResolveResumeRoutingVerifiesProjectBeforeConnection(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	config := filepath.Join(root, "alpha", "experiments", "resume", "tau.yaml")
	writeRunRoutingFile(t, config, "name: resume-job\n")
	command := &cobra.Command{}
	command.SetContext(context.Background())
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		ContextName: "catalog-context",
		Namespace:   "catalog-namespace",
	}}

	_, _, err := resolveResumeRouting(
		command,
		root,
		"beta",
		config,
		"ambient-context",
		"",
		false,
		false,
		ensurer,
	)
	if err == nil || !strings.Contains(err.Error(), "does not own") {
		t.Fatalf("expected project/config mismatch, got %v", err)
	}
	if ensurer.calls != 0 {
		t.Fatalf("resume mismatch contacted connection manager %d times", ensurer.calls)
	}

	routing, restore, err := resolveResumeRouting(
		command,
		root,
		"alpha",
		config,
		"ambient-context",
		"",
		false,
		false,
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if routing.ConfigPath != config ||
		routing.KubeContext != "catalog-context" ||
		routing.Namespace != "catalog-namespace" {
		t.Fatalf("routing = %#v", routing)
	}
	if ensurer.calls != 1 || len(ensurer.discoveries) != 1 {
		t.Fatalf("calls=%d discoveries=%d", ensurer.calls, len(ensurer.discoveries))
	}
}

func TestResumeWorkspaceConflictHasNoRemoteSideEffects(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	withRunRoutingCWD(t, root)
	configureRunRoutingProfile(t)
	script := filepath.Join(root, "alpha", "resume.sh")
	writeRunRoutingFile(t, script, "#!/bin/sh\necho resume\n")
	config := filepath.Join(root, "alpha", "experiments", "resume-conflict.yaml")
	writeRunRoutingFile(t, config, `name: resume-job
engine: job
entrypoint: ../resume.sh
compute:
  gpus: 0
runtime:
  image: busybox:1.36
policy:
  profile: test-routing
  workspace: other
`)
	ensurer := &fakeRunConnectionEnsurer{}
	fetchCalls := 0
	deleteCalls := 0
	executeCalls := 0
	command := newResumeTestCommand(
		func(*cobra.Command) runConnectionEnsurer { return ensurer },
		resumeCommandHooks{
			fetchStatus: func(context.Context, string, string, string) (status.Snapshot, error) {
				fetchCalls++
				return status.Snapshot{}, nil
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				deleteCalls++
				return nil
			},
			executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				executeCalls++
				return nil
			},
		},
	)
	command.SetArgs([]string{"resume", "resume-job", "--project", "alpha", "--config", config})
	err := command.Execute()
	if err == nil || !strings.Contains(err.Error(), `policy.workspace "other"`) {
		t.Fatalf("expected workspace conflict, got %v", err)
	}
	if ensurer.calls != 0 || fetchCalls != 0 || deleteCalls != 0 || executeCalls != 0 {
		t.Fatalf(
			"workspace conflict made ensurer=%d fetch=%d delete=%d execute=%d calls",
			ensurer.calls,
			fetchCalls,
			deleteCalls,
			executeCalls,
		)
	}
}

func TestResumeMatchingWorkspaceActivatesBeforeRemoteWork(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	withRunRoutingCWD(t, root)
	configureRunRoutingProfile(t)
	script := filepath.Join(root, "alpha", "resume.sh")
	writeRunRoutingFile(t, script, "#!/bin/sh\necho resume\n")
	config := filepath.Join(root, "alpha", "experiments", "resume-match.yaml")
	writeRunRoutingFile(t, config, `name: resume-job
engine: job
entrypoint: ../resume.sh
compute:
  gpus: 0
runtime:
  image: busybox:1.36
policy:
  profile: test-routing
  workspace: sample
`)
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace:   "sample",
		ContextName: "catalog-context",
		Namespace:   "catalog-namespace",
	}}
	fetchCalls := 0
	workspaceCalls := 0
	validateCalls := 0
	deleteCalls := 0
	executeCalls := 0
	currentWorkspace := readyWorkspace()
	currentWorkspace.Spec.Queue = "jobqueue"
	currentWorkspace.Spec.Target.Namespace = "catalog-namespace"
	currentWorkspace.Spec.Defaults.OutputRoot = "/data/workspaces/sample"
	currentWorkspace.Status.Target.ResolvedNamespace = "catalog-namespace"
	currentWorkspace.Status.Queue.LocalQueue = "tau-ws-sample"
	currentWorkspace.Status.Queue.ClusterQueue = "legacy-cq"
	resolvedProfile := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 0, 1, 11)
	resolvedProfile.Name = "test-routing"
	resolvedProfile.Applicability.Namespaces = []string{"catalog-namespace"}
	resolvedProfile.Applicability.Teams = nil
	resolvedProfile.Applicability.Lanes = nil
	resolvedProfile.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace: "catalog-namespace", Name: "jobqueue", ClusterQueue: "legacy-cq",
	}}
	command := newResumeTestCommand(
		func(*cobra.Command) runConnectionEnsurer { return ensurer },
		resumeCommandHooks{
			fetchStatus: func(_ context.Context, kubeContext, namespace, name string) (status.Snapshot, error) {
				fetchCalls++
				if kubeContext != "catalog-context" || namespace != "catalog-namespace" || name != "resume-job" {
					t.Fatalf("fetch route context=%q namespace=%q name=%q", kubeContext, namespace, name)
				}
				snapshot := failedJobSnapshot(name)
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				return snapshot, nil
			},
			fetchWorkspace: func(_ *cobra.Command, kubeContext, namespace, name string) (tauworkspace.Workspace, error) {
				workspaceCalls++
				if kubeContext != "catalog-context" || namespace != tauworkspace.SystemNamespace || name != "sample" {
					t.Fatalf("workspace route context=%q namespace=%q name=%q", kubeContext, namespace, name)
				}
				return currentWorkspace, nil
			},
			resolveProfile: func(ctx context.Context, options unresolvedRunOptions) (unresolvedRunOptions, error) {
				return selectRunWorkloadProfile(
					ctx,
					options,
					testRunProviderForResolved(t, 11, resolvedProfile),
				)
			},
			validateTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
				validateCalls++
				job := resolvedJobRequestForTest(target)
				if job == nil {
					t.Fatal("resume preflight did not resolve a typed Job target")
				}
				options := job.Options
				if options.dryRun != "client" ||
					options.workspace != "sample" ||
					options.workspaceResultScope != "/data/workspaces/sample" ||
					options.queue != "tau-ws-sample" ||
					options.selectedWorkloadProfile == nil ||
					options.selectedWorkloadProfile.ClusterQueue != "legacy-cq" {
					t.Fatalf("preflight Job options = %#v", options)
				}
				return nil
			},
			deleteOld: func(_ context.Context, kubeContext, namespace, name string, _ io.Writer) error {
				deleteCalls++
				if kubeContext != "catalog-context" || namespace != "catalog-namespace" || name != "resume-job" {
					t.Fatalf("delete route context=%q namespace=%q name=%q", kubeContext, namespace, name)
				}
				return nil
			},
			executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				executeCalls++
				return nil
			},
		},
	)
	command.SetArgs([]string{"resume", "resume-job", "--project", "alpha", "--config", config})
	if err := command.Execute(); err != nil {
		t.Fatalf("matching workspace resume: %v", err)
	}
	if ensurer.calls != 1 || fetchCalls != 1 || workspaceCalls != 1 || validateCalls != 1 || deleteCalls != 1 || executeCalls != 1 {
		t.Fatalf(
			"matching workspace made ensurer=%d fetch=%d workspace=%d validate=%d delete=%d execute=%d calls",
			ensurer.calls,
			fetchCalls,
			workspaceCalls,
			validateCalls,
			deleteCalls,
			executeCalls,
		)
	}
}

func TestResumeObservesExistingWorkloadBeforeReplacementProfileApplicabilityFailure(t *testing.T) {
	config := filepath.Join(t.TempDir(), "tau.yaml")
	writeRunRoutingFile(t, config, "name: resume-job\n")
	command := &cobra.Command{}
	command.SetContext(context.Background())
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	fetchCalls := 0
	profileCalls := 0
	deleteCalls := 0
	err := runResumeCommand(
		command,
		"resume-job",
		resumeRouting{
			ConfigPath:  config,
			KubeContext: "test-context",
			Namespace:   "ray",
			TargetOptions: runDispatchOptions{
				runDispatchInput: runDispatchInput{engine: "job"},
				runPayloadInput:  runPayloadInput{script: "train.py"},
			},
		},
		"",
		"client",
		true,
		resumeCommandHooks{
			fetchStatus: func(context.Context, string, string, string) (status.Snapshot, error) {
				fetchCalls++
				snapshot := failedJobSnapshot("resume-job")
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				return snapshot, nil
			},
			resolveProfile: func(context.Context, unresolvedRunOptions) (unresolvedRunOptions, error) {
				profileCalls++
				return unresolvedRunOptions{}, fmt.Errorf(`workload profile "research-profile" does not authorize namespace "ray"`)
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				deleteCalls++
				return nil
			},
		},
	)
	if err == nil || !strings.Contains(err.Error(), `does not authorize namespace "ray"`) {
		t.Fatalf("profile applicability error = %v", err)
	}
	if fetchCalls != 1 || profileCalls != 1 || deleteCalls != 0 {
		t.Fatalf("fetch=%d profile=%d delete=%d", fetchCalls, profileCalls, deleteCalls)
	}
}

func TestResumeRecoversWorkspaceTeamFromFailedWorkload(t *testing.T) {
	t.Run("implicit team-scoped profile", func(t *testing.T) {
		config := filepath.Join(t.TempDir(), "tau.yaml")
		writeRunRoutingFile(t, config, "name: resume-job\n")
		command := &cobra.Command{}
		command.SetContext(context.Background())
		command.SetOut(io.Discard)
		command.SetErr(io.Discard)
		currentWorkspace := readyWorkspace()
		currentWorkspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "research"}
		resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, 4)
		resolved.Applicability.Namespaces = []string{"sample"}
		resolved.Applicability.Teams = []string{"research"}
		resolved.Applicability.Lanes = []string{"training"}
		resolved.LocalQueues = []profile.ResolvedLocalQueue{{Namespace: "sample", Name: "sample", ClusterQueue: "gpu-cq"}}
		var selected unresolvedRunOptions
		err := runResumeCommand(
			command,
			"resume-job",
			resumeRouting{
				ConfigPath:  config,
				KubeContext: "test-context",
				Namespace:   "sample",
				TargetOptions: runDispatchOptions{
					runDispatchInput: runDispatchInput{engine: "rayjob"},
					runPayloadInput:  runPayloadInput{script: "train.py"},
					runPlacement:     runPlacement{lane: "training"},
				},
			},
			"",
			"client",
			true,
			resumeCommandHooks{
				fetchStatus: func(context.Context, string, string, string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot("resume-job")
					snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "sample"}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(_ *cobra.Command, _, _, name string) (tauworkspace.Workspace, error) {
					if name != "sample" {
						t.Fatalf("workspace = %q, want sample", name)
					}
					return currentWorkspace, nil
				},
				resolveProfile: func(ctx context.Context, options unresolvedRunOptions) (unresolvedRunOptions, error) {
					var err error
					selected, err = selectRunWorkloadProfile(ctx, options, testRunProviderForResolved(t, 4, resolved))
					return selected, err
				},
				executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
					return nil
				},
			},
		)
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		if selected.workspace != "sample" || selected.team != "research" || selected.selectedWorkloadProfile == nil {
			t.Fatalf("workspace=%q team=%q selected=%#v", selected.workspace, selected.team, selected.selectedWorkloadProfile)
		}
	})

	t.Run("named multi-team profile", func(t *testing.T) {
		dir := t.TempDir()
		writeRunRoutingFile(t, filepath.Join(dir, "train.sh"), "#!/bin/sh\necho train\n")
		config := filepath.Join(dir, "tau.yaml")
		writeRunRoutingFile(t, config, `name: resume-job
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  profile: azure.research.large-memory.xl
`)
		currentWorkspace := readyWorkspace()
		currentWorkspace.Metadata.Name = "development"
		currentWorkspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "research"}
		currentWorkspace.Spec.Target.Namespace = "development"
		currentWorkspace.Status.Target.ResolvedNamespace = "development"
		currentWorkspace.Spec.Queue = "jobqueue"
		currentWorkspace.Status.Queue.LocalQueue = "jobqueue"
		currentWorkspace.Status.Queue.ClusterQueue = "gpu-cq"
		resolved := testLargeMemoryResolvedProfile([]string{"ml", "research"}, []string{"large-memory"}, "development")
		originalClient := newClusterProfileClient
		t.Cleanup(func() { newClusterProfileClient = originalClient })
		newClusterProfileClient = func(string) (dynamic.Interface, error) {
			return readyClusterProfileClientForProfiles(t, 11, false, resolved), nil
		}

		var executed resolvedRunJobOptions
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
			resumeCommandHooks{
				fetchStatus: func(context.Context, string, string, string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot("resume-job")
					snapshot.Namespace = "development"
					snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "development"}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(_ *cobra.Command, _, _, name string) (tauworkspace.Workspace, error) {
					if name != "development" {
						t.Fatalf("workspace = %q, want development", name)
					}
					return currentWorkspace, nil
				},
				resolveProfile: resolveClusterRunWorkloadProfile,
				executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
					job := resolvedJobRequestForTest(target)
					if job == nil {
						t.Fatal("resume did not resolve a Job target")
					}
					executed = job.Options
					return nil
				},
			},
		)
		command.SetArgs([]string{
			"resume", "resume-job",
			"--config", config,
			"--context", "test-context",
			"--namespace", "development",
			"--dry-run=client",
		})
		if err := command.Execute(); err != nil {
			t.Fatalf("resume named multi-team profile: %v", err)
		}
		if executed.workspace != "development" ||
			executed.team != "research" ||
			executed.lane != "large-memory" ||
			executed.selectedWorkloadProfile == nil ||
			executed.selectedWorkloadProfile.Selection.Profile.Name != resolved.Name {
			t.Fatalf("executed options = %#v", executed)
		}
	})
}

func TestResumeConfigInConnectedRepoFromOtherDirectoryUsesConnectionSystemNamespace(t *testing.T) {
	callerDir := t.TempDir()
	initRunRoutingRepo(t, callerDir)
	writeRunRoutingFile(t, filepath.Join(callerDir, "tau", "workspace.connection.yaml"), `schema: tau.workspace.connection.v1
workspace: caller-workspace
cluster:
  contextName: caller-context
  systemNamespace: caller-system
`)
	withRunRoutingCWD(t, callerDir)

	repoDir := t.TempDir()
	initRunRoutingRepo(t, repoDir)
	writeRunRoutingFile(t, filepath.Join(repoDir, "train.sh"), "#!/bin/sh\necho train\n")
	config := filepath.Join(repoDir, "tau.yaml")
	writeRunRoutingFile(t, config, `name: resume-job
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  lane: training
`)

	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace:       "dev-ws",
		WorkspaceUID:    "dev-uid",
		ContextName:     "repo-context",
		SystemNamespace: "custom-tau-system",
		Namespace:       "dev-ns",
		Queue:           "verified-queue",
		ClusterQueue:    "verified-cq",
		QueueVerified:   true,
	}}
	currentWorkspace := readyTestWorkspace("dev-ws", "dev-uid", "dev-ns", "tau-ws-dev-ws")
	currentWorkspace.Spec.Queue = "verified-queue"
	currentWorkspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "research"}
	resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, 11)
	resolved.Applicability.Namespaces = []string{"dev-ns"}
	resolved.Applicability.Teams = []string{"research"}
	resolved.Applicability.Lanes = []string{"training"}
	resolved.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace:    "dev-ns",
		Name:         "verified-queue",
		ClusterQueue: "verified-cq",
	}}

	var fetchedSystemNamespace string
	var executed resolvedRunJobOptions
	command := newResumeTestCommand(
		func(*cobra.Command) runConnectionEnsurer { return ensurer },
		resumeCommandHooks{
			fetchStatus: func(_ context.Context, kubeContext, namespace, name string) (status.Snapshot, error) {
				if kubeContext != "repo-context" || namespace != "dev-ns" || name != "resume-job" {
					t.Fatalf("fetch route context=%q namespace=%q name=%q", kubeContext, namespace, name)
				}
				snapshot := failedJobSnapshot(name)
				snapshot.Namespace = namespace
				snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "dev-ws"}
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				return snapshot, nil
			},
			fetchWorkspace: func(_ *cobra.Command, kubeContext, systemNamespace, name string) (tauworkspace.Workspace, error) {
				if kubeContext != "repo-context" || name != "dev-ws" {
					t.Fatalf("workspace route context=%q name=%q", kubeContext, name)
				}
				fetchedSystemNamespace = systemNamespace
				return currentWorkspace, nil
			},
			verifyCompatibleQueue: func(_ context.Context, kubeContext, _, namespace, queue string) (string, error) {
				if kubeContext != "repo-context" || namespace != "dev-ns" || queue != "verified-queue" {
					t.Fatalf("verifyCompatibleQueue(%q, %q, %q)", kubeContext, namespace, queue)
				}
				return "verified-cq", nil
			},
			resolveProfile: func(ctx context.Context, options unresolvedRunOptions) (unresolvedRunOptions, error) {
				return selectRunWorkloadProfile(ctx, options, testRunProviderForResolved(t, 11, resolved))
			},
			executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
				job := resolvedJobRequestForTest(target)
				if job == nil {
					t.Fatal("resume did not resolve a Job target")
				}
				executed = job.Options
				return nil
			},
		},
	)
	command.SetArgs([]string{"resume", "resume-job", "--config", config, "--dry-run=client"})
	if err := command.Execute(); err != nil {
		t.Fatalf("cross-directory connected resume failed: %v", err)
	}
	if fetchedSystemNamespace != "custom-tau-system" {
		t.Fatalf("workspace lookup systemNamespace = %q, want custom-tau-system", fetchedSystemNamespace)
	}
	if executed.workspace != "dev-ws" ||
		executed.team != "research" ||
		executed.queue != "verified-queue" ||
		executed.workspaceClusterQueue != "verified-cq" ||
		executed.selectedWorkloadProfile == nil {
		t.Fatalf("executed options = %#v", executed)
	}

	t.Run("rejects workspace UID drift against active connection", func(t *testing.T) {
		deleteCalls := 0
		driftedWorkspace := readyTestWorkspace("dev-ws", "other-uid", "dev-ns", "default-queue")
		driftedWorkspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "research"}
		driftCmd := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return ensurer },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "dev-ws"}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(_ *cobra.Command, _, systemNamespace, _ string) (tauworkspace.Workspace, error) {
					if systemNamespace != "custom-tau-system" {
						t.Fatalf("workspace lookup systemNamespace = %q, want custom-tau-system", systemNamespace)
					}
					return driftedWorkspace, nil
				},
				deleteOld: func(context.Context, string, string, string, io.Writer) error {
					deleteCalls++
					return nil
				},
			},
		)
		driftCmd.SetArgs([]string{"resume", "resume-job", "--config", config})
		err := driftCmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "active connection workspace UID") {
			t.Fatalf("expected active connection UID conflict, got %v", err)
		}
		if deleteCalls != 0 {
			t.Fatalf("UID conflict deleted workload %d times", deleteCalls)
		}
	})
}

func TestResumeRestoresExplicitWorkspaceOverrideOutsideCatalog(t *testing.T) {
	dir := t.TempDir()
	writeRunRoutingFile(t, filepath.Join(dir, "train.sh"), "#!/bin/sh\necho train\n")
	config := filepath.Join(dir, "tau.yaml")
	writeRunRoutingFile(t, config, `name: resume-job
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  workspace: workspace-a
  lane: training
`)

	t.Run("uses recorded workspace override and its team", func(t *testing.T) {
		workspaceB := readyTestWorkspace("workspace-b", "uid-b", "ns-b", "queue-b")
		workspaceB.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "team-b"}
		resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, 11)
		resolved.Applicability.Namespaces = []string{"ns-b"}
		resolved.Applicability.Teams = []string{"team-b"}
		resolved.Applicability.Lanes = []string{"training"}
		resolved.LocalQueues = []profile.ResolvedLocalQueue{{
			Namespace:    "ns-b",
			Name:         "queue-b",
			ClusterQueue: "queue-b-cq",
		}}
		var executed resolvedRunJobOptions
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					if namespace != "ns-b" {
						t.Fatalf("status namespace = %q, want ns-b", namespace)
					}
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "workspace-b"}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(_ *cobra.Command, _, _, name string) (tauworkspace.Workspace, error) {
					if name != "workspace-b" {
						t.Fatalf("workspace = %q, want workspace-b", name)
					}
					return workspaceB, nil
				},
				resolveProfile: func(ctx context.Context, options unresolvedRunOptions) (unresolvedRunOptions, error) {
					return selectRunWorkloadProfile(ctx, options, testRunProviderForResolved(t, 11, resolved))
				},
				executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
					job := resolvedJobRequestForTest(target)
					if job == nil {
						t.Fatal("resume did not resolve a Job target")
					}
					executed = job.Options
					return nil
				},
			},
		)
		command.SetArgs([]string{
			"resume", "resume-job",
			"--config", config,
			"--context", "test-context",
			"-n", "ns-b",
			"--dry-run=client",
		})
		if err := command.Execute(); err != nil {
			t.Fatalf("resume with recorded workspace override: %v", err)
		}
		if executed.workspace != "workspace-b" ||
			executed.team != "team-b" ||
			executed.namespace != "ns-b" ||
			executed.queue != "queue-b" ||
			executed.selectedWorkloadProfile == nil {
			t.Fatalf("executed options = %#v", executed)
		}
	})

	t.Run("keeps namespace check when overridden workspace targets a different namespace", func(t *testing.T) {
		workspaceB := readyTestWorkspace("workspace-b", "uid-b", "ns-b-drifted", "queue-b")
		workspaceB.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "team-b"}
		deleteCalls := 0
		executeCalls := 0
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "workspace-b"}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(_ *cobra.Command, _, _, name string) (tauworkspace.Workspace, error) {
					if name != "workspace-b" {
						t.Fatalf("workspace = %q, want workspace-b", name)
					}
					return workspaceB, nil
				},
				deleteOld: func(context.Context, string, string, string, io.Writer) error {
					deleteCalls++
					return nil
				},
				executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
					executeCalls++
					return nil
				},
			},
		)
		command.SetArgs([]string{
			"resume", "resume-job",
			"--config", config,
			"--context", "test-context",
			"-n", "ns-b",
		})
		err := command.Execute()
		if err == nil || !strings.Contains(err.Error(), "refusing to delete it") {
			t.Fatalf("expected namespace mismatch refusal, got %v", err)
		}
		if deleteCalls != 0 || executeCalls != 0 {
			t.Fatalf("namespace mismatch made delete=%d execute=%d calls", deleteCalls, executeCalls)
		}
	})

	t.Run("assigned project workspace rejects conflicting recorded workload label", func(t *testing.T) {
		_, err := effectiveResumeWorkspace(
			resumeRouting{ProjectWorkspace: "alpha-workspace"},
			"alpha-workspace",
			status.Snapshot{Labels: map[string]string{workloadmeta.LabelWorkspace: "other-workspace"}},
		)
		if err == nil || !strings.Contains(err.Error(), `conflicts with repository workspace "alpha-workspace"`) {
			t.Fatalf("effectiveResumeWorkspace() error = %v", err)
		}
	})
}

func TestResumeEnforcesRepositoryWorkspaceConstraintAgainstRecordedWorkspace(t *testing.T) {
	t.Run("non-catalog connected repository rejects recorded workspace outside active connection", func(t *testing.T) {
		repoDir := t.TempDir()
		initRunRoutingRepo(t, repoDir)
		withRunRoutingCWD(t, repoDir)
		writeRunRoutingFile(t, filepath.Join(repoDir, "train.sh"), "#!/bin/sh\necho train\n")
		config := filepath.Join(repoDir, "tau.yaml")
		writeRunRoutingFile(t, config, `name: resume-job
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  workspace: workspace-a
  lane: training
`)
		ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
			Workspace:       "workspace-a",
			WorkspaceUID:    "uid-a",
			ContextName:     "repo-context",
			SystemNamespace: tauworkspace.SystemNamespace,
			Namespace:       "shared-ns",
		}}
		workspaceCalls := 0
		deleteCalls := 0
		executeCalls := 0
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return ensurer },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "workspace-b"}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
					workspaceCalls++
					return readyTestWorkspace("workspace-b", "uid-b", "shared-ns", "queue-b"), nil
				},
				deleteOld: func(context.Context, string, string, string, io.Writer) error {
					deleteCalls++
					return nil
				},
				executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
					executeCalls++
					return nil
				},
			},
		)
		command.SetArgs([]string{"resume", "resume-job", "--config", config})
		err := command.Execute()
		if err == nil ||
			!strings.Contains(err.Error(), `labeled with TauWorkspace "workspace-b"`) ||
			!strings.Contains(err.Error(), `conflicts with repository workspace "workspace-a"`) {
			t.Fatalf("expected repository workspace conflict, got %v", err)
		}
		if workspaceCalls != 0 || deleteCalls != 0 || executeCalls != 0 {
			t.Fatalf("conflict made workspace=%d delete=%d execute=%d calls", workspaceCalls, deleteCalls, executeCalls)
		}
	})

	t.Run("unassigned catalog project restores descriptor-matching override and rejects non-matching recorded workspace", func(t *testing.T) {
		root := multiProjectRunRoutingRepo(t)
		withRunRoutingCWD(t, root)
		writeRunRoutingFile(t, filepath.Join(root, "alpha", "train.sh"), "#!/bin/sh\necho train\n")
		config := filepath.Join(root, "alpha", "tau", "train.yaml")
		writeRunRoutingFile(t, config, `name: resume-job
engine: job
entrypoint: ../train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  workspace: workspace-a
  namespace: ns-a
  lane: training
`)
		sampleWorkspace := readyTestWorkspace("sample", "uid-sample", "ns-sample", "queue-sample")
		sampleWorkspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "team-sample"}
		resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, 11)
		resolved.Applicability.Namespaces = []string{"ns-sample"}
		resolved.Applicability.Teams = []string{"team-sample"}
		resolved.Applicability.Lanes = []string{"training"}
		resolved.LocalQueues = []profile.ResolvedLocalQueue{{
			Namespace:    "ns-sample",
			Name:         "queue-sample",
			ClusterQueue: "queue-sample-cq",
		}}

		var executed resolvedRunJobOptions
		ensurer := &fakeRunConnectionEnsurer{}
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return ensurer },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "sample"}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(_ *cobra.Command, kubeContext, systemNamespace, name string) (tauworkspace.Workspace, error) {
					if kubeContext != "taugrid-flex" || systemNamespace != tauworkspace.SystemNamespace || name != "sample" {
						t.Fatalf("workspace route context=%q systemNamespace=%q name=%q", kubeContext, systemNamespace, name)
					}
					return sampleWorkspace, nil
				},
				resolveProfile: func(ctx context.Context, options unresolvedRunOptions) (unresolvedRunOptions, error) {
					return selectRunWorkloadProfile(ctx, options, testRunProviderForResolved(t, 11, resolved))
				},
				executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
					job := resolvedJobRequestForTest(target)
					if job == nil {
						t.Fatal("resume did not resolve a Job target")
					}
					executed = job.Options
					return nil
				},
			},
		)
		command.SetArgs([]string{
			"resume", "resume-job",
			"--project", "alpha",
			"--config", config,
			"--context", "taugrid-flex",
			"-n", "ns-sample",
			"--dry-run=client",
		})
		if err := command.Execute(); err != nil {
			t.Fatalf("unassigned catalog descriptor-matching resume failed: %v", err)
		}
		if ensurer.calls != 0 {
			t.Fatalf("explicit context activated connection %d times", ensurer.calls)
		}
		if executed.workspace != "sample" ||
			executed.team != "team-sample" ||
			executed.namespace != "ns-sample" ||
			executed.queue != "queue-sample" ||
			executed.selectedWorkloadProfile == nil {
			t.Fatalf("executed options = %#v", executed)
		}

		deleteCalls := 0
		rejectCmd := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return ensurer },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "workspace-c"}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				deleteOld: func(context.Context, string, string, string, io.Writer) error {
					deleteCalls++
					return nil
				},
			},
		)
		rejectCmd.SetArgs([]string{
			"resume", "resume-job",
			"--project", "alpha",
			"--config", config,
			"--context", "taugrid-flex",
			"-n", "ns-sample",
		})
		err := rejectCmd.Execute()
		if err == nil ||
			!strings.Contains(err.Error(), `labeled with TauWorkspace "workspace-c"`) ||
			!strings.Contains(err.Error(), `conflicts with repository workspace "sample"`) {
			t.Fatalf("expected non-matching recorded workspace error, got %v", err)
		}
		if deleteCalls != 0 {
			t.Fatalf("non-matching recorded workspace deleted workload %d times", deleteCalls)
		}
	})
}

func TestResumeExplicitNamespaceOverridesConfigPolicyNamespaceBeforeWorkspaceValidation(t *testing.T) {
	dir := t.TempDir()
	writeRunRoutingFile(t, filepath.Join(dir, "train.sh"), "#!/bin/sh\necho train\n")
	config := filepath.Join(dir, "tau.yaml")
	writeRunRoutingFile(t, config, `name: resume-job
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  workspace: workspace-a
  namespace: ns-a
  lane: training
`)
	workspaceB := readyTestWorkspace("workspace-b", "uid-b", "ns-b", "queue-b")
	workspaceB.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "team-b"}
	resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, 11)
	resolved.Applicability.Namespaces = []string{"ns-b"}
	resolved.Applicability.Teams = []string{"team-b"}
	resolved.Applicability.Lanes = []string{"training"}
	resolved.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace:    "ns-b",
		Name:         "queue-b",
		ClusterQueue: "queue-b-cq",
	}}

	t.Run("resumes with explicit namespace overriding policy.namespace", func(t *testing.T) {
		var executed resolvedRunJobOptions
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "workspace-b"}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(_ *cobra.Command, _, _, name string) (tauworkspace.Workspace, error) {
					if name != "workspace-b" {
						t.Fatalf("workspace = %q, want workspace-b", name)
					}
					return workspaceB, nil
				},
				resolveProfile: func(ctx context.Context, options unresolvedRunOptions) (unresolvedRunOptions, error) {
					return selectRunWorkloadProfile(ctx, options, testRunProviderForResolved(t, 11, resolved))
				},
				executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
					job := resolvedJobRequestForTest(target)
					if job == nil {
						t.Fatal("resume did not resolve a Job target")
					}
					executed = job.Options
					return nil
				},
			},
		)
		command.SetArgs([]string{
			"resume", "resume-job",
			"--config", config,
			"--context", "test-context",
			"-n", "ns-b",
			"--dry-run=client",
		})
		if err := command.Execute(); err != nil {
			t.Fatalf("resume with explicit namespace override failed: %v", err)
		}
		if executed.workspace != "workspace-b" ||
			executed.namespace != "ns-b" ||
			executed.team != "team-b" ||
			executed.queue != "queue-b" {
			t.Fatalf("executed options = %#v", executed)
		}
	})

	t.Run("still refuses when overridden workspace drifted away from failed workload namespace", func(t *testing.T) {
		drifted := readyTestWorkspace("workspace-b", "uid-b", "ns-b-drifted", "queue-b")
		drifted.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "team-b"}
		deleteCalls := 0
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "workspace-b"}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
					return drifted, nil
				},
				deleteOld: func(context.Context, string, string, string, io.Writer) error {
					deleteCalls++
					return nil
				},
			},
		)
		command.SetArgs([]string{
			"resume", "resume-job",
			"--config", config,
			"--context", "test-context",
			"-n", "ns-b",
		})
		err := command.Execute()
		if err == nil || !strings.Contains(err.Error(), "refusing to delete it") {
			t.Fatalf("expected namespace drift refusal, got %v", err)
		}
		if deleteCalls != 0 {
			t.Fatalf("namespace drift deleted workload %d times", deleteCalls)
		}
	})
}

func TestResumeExplicitContextUsesConfigDescriptorDefaultSystemNamespaceAndPreservesFlagOverride(t *testing.T) {
	callerDir := t.TempDir()
	initRunRoutingRepo(t, callerDir)
	writeRunRoutingFile(t, filepath.Join(callerDir, "tau", "workspace.connection.yaml"), `schema: tau.workspace.connection.v1
workspace: caller-workspace
cluster:
  contextName: caller-context
  systemNamespace: caller-system
access:
  method: kubeconfig
authorization:
  mode: cluster-wide
requirements:
  minTauVersion: 0.1.0
`)
	withRunRoutingCWD(t, callerDir)

	repoDir := t.TempDir()
	initRunRoutingRepo(t, repoDir)
	writeRunRoutingFile(t, filepath.Join(repoDir, "tau", "workspace.connection.yaml"), `schema: tau.workspace.connection.v1
workspace: dev-ws
cluster:
  contextName: repo-context
access:
  method: kubeconfig
authorization:
  mode: cluster-wide
requirements:
  minTauVersion: 0.1.0
`)
	writeRunRoutingFile(t, filepath.Join(repoDir, "train.sh"), "#!/bin/sh\necho train\n")
	config := filepath.Join(repoDir, "tau.yaml")
	writeRunRoutingFile(t, config, `name: resume-job
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  lane: training
`)
	currentWorkspace := readyTestWorkspace("dev-ws", "dev-uid", "dev-ns", "dev-queue")
	currentWorkspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "research"}
	resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, 11)
	resolved.Applicability.Namespaces = []string{"dev-ns"}
	resolved.Applicability.Teams = []string{"research"}
	resolved.Applicability.Lanes = []string{"training"}
	resolved.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace:    "dev-ns",
		Name:         "dev-queue",
		ClusterQueue: "dev-queue-cq",
	}}

	for _, tc := range []struct {
		name         string
		extraArgs    []string
		wantSystemNS string
	}{
		{
			name:         "omitted descriptor systemNamespace defaults to tau-system instead of caller systemNamespace",
			wantSystemNS: tauworkspace.SystemNamespace,
		},
		{
			name:         "explicit --system-namespace flag override is preserved",
			extraArgs:    []string{"--system-namespace", "override-system"},
			wantSystemNS: "override-system",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotSystemNS string
			command := newResumeTestCommand(
				func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
				resumeCommandHooks{
					fetchStatus: func(_ context.Context, kubeContext, namespace, name string) (status.Snapshot, error) {
						if kubeContext != "repo-context" || namespace != "dev-ns" {
							t.Fatalf("status route context=%q namespace=%q", kubeContext, namespace)
						}
						snapshot := failedJobSnapshot(name)
						snapshot.Namespace = namespace
						snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "dev-ws"}
						snapshot.Events = []status.Event{{Reason: "Evicted"}}
						return snapshot, nil
					},
					fetchWorkspace: func(_ *cobra.Command, kubeContext, systemNamespace, name string) (tauworkspace.Workspace, error) {
						if kubeContext != "repo-context" || name != "dev-ws" {
							t.Fatalf("workspace route context=%q name=%q", kubeContext, name)
						}
						gotSystemNS = systemNamespace
						return currentWorkspace, nil
					},
					resolveProfile: func(ctx context.Context, options unresolvedRunOptions) (unresolvedRunOptions, error) {
						return selectRunWorkloadProfile(ctx, options, testRunProviderForResolved(t, 11, resolved))
					},
					executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
						return nil
					},
				},
			)
			args := append([]string{
				"resume", "resume-job",
				"--config", config,
				"--context", "repo-context",
				"-n", "dev-ns",
				"--dry-run=client",
			}, tc.extraArgs...)
			command.SetArgs(args)
			if err := command.Execute(); err != nil {
				t.Fatalf("resume failed: %v", err)
			}
			if gotSystemNS != tc.wantSystemNS {
				t.Fatalf("workspace lookup systemNamespace = %q, want %q", gotSystemNS, tc.wantSystemNS)
			}
		})
	}
}

func TestResumeExplicitContextRevalidatesTeamWorkspaceQueueBacking(t *testing.T) {
	repoDir := t.TempDir()
	initRunRoutingRepo(t, repoDir)
	withRunRoutingCWD(t, repoDir)
	writeRunRoutingFile(t, filepath.Join(repoDir, "tau", "workspace.connection.yaml"), `schema: tau.workspace.connection.v1
workspace: dev-ws
cluster:
  contextName: repo-context
access:
  method: kubeconfig
authorization:
  mode: cluster-wide
requirements:
  minTauVersion: 0.1.0
`)
	writeRunRoutingFile(t, filepath.Join(repoDir, "train.sh"), "#!/bin/sh\necho train\n")
	config := filepath.Join(repoDir, "tau.yaml")
	writeRunRoutingFile(t, config, `name: resume-job
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  queue: jobqueue
  lane: training
`)
	currentWorkspace := readyTestWorkspace("dev-ws", "dev-uid", "dev-ns", "tau-ws-dev-ws")
	currentWorkspace.Spec.Queue = "jobqueue"
	currentWorkspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "research"}
	currentWorkspace.Status.Queue = tauworkspace.WorkspaceQueueStatus{
		LocalQueue:   "tau-ws-dev-ws",
		ClusterQueue: "tau-ws-dev-ws",
	}
	resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, 11)
	resolved.Applicability.Namespaces = []string{"dev-ns"}
	resolved.Applicability.Teams = []string{"research"}
	resolved.Applicability.Lanes = []string{"training"}
	resolved.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace:    "dev-ns",
		Name:         "jobqueue",
		ClusterQueue: "legacy-cq",
	}}

	t.Run("preserves verified non-default policy.queue on explicit descriptor context", func(t *testing.T) {
		ensurer := &fakeRunConnectionEnsurer{}
		verifyCalls := 0
		var executed resolvedRunJobOptions
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return ensurer },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "dev-ws"}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
					return currentWorkspace, nil
				},
				verifyCompatibleQueue: func(_ context.Context, kubeContext, _, namespace, queue string) (string, error) {
					verifyCalls++
					if kubeContext != "repo-context" || namespace != "dev-ns" || queue != "jobqueue" {
						t.Fatalf("verify queue args context=%q namespace=%q queue=%q", kubeContext, namespace, queue)
					}
					return "legacy-cq", nil
				},
				resolveProfile: func(ctx context.Context, options unresolvedRunOptions) (unresolvedRunOptions, error) {
					return selectRunWorkloadProfile(ctx, options, testRunProviderForResolved(t, 11, resolved))
				},
				executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
					job := resolvedJobRequestForTest(target)
					if job == nil {
						t.Fatal("resume did not resolve a Job target")
					}
					executed = job.Options
					return nil
				},
			},
		)
		command.SetArgs([]string{
			"resume", "resume-job",
			"--config", config,
			"--context", "repo-context",
			"-n", "dev-ns",
			"--dry-run=client",
		})
		if err := command.Execute(); err != nil {
			t.Fatalf("resume with verified team queue on explicit context failed: %v", err)
		}
		if ensurer.calls != 0 {
			t.Fatalf("explicit context activated connection %d times", ensurer.calls)
		}
		if verifyCalls != 1 {
			t.Fatalf("verifyCompatibleQueue calls = %d, want 1", verifyCalls)
		}
		if executed.queue != "jobqueue" ||
			executed.workspaceClusterQueue != "legacy-cq" ||
			executed.selectedWorkloadProfile == nil ||
			executed.selectedWorkloadProfile.ClusterQueue != "legacy-cq" {
			t.Fatalf("executed options = %#v", executed)
		}
	})

	t.Run("rejects unbacked non-default policy.queue before deleting workload", func(t *testing.T) {
		deleteCalls := 0
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "dev-ws"}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
					return currentWorkspace, nil
				},
				verifyCompatibleQueue: func(context.Context, string, string, string, string) (string, error) {
					return "", errors.New("localqueue not found")
				},
				deleteOld: func(context.Context, string, string, string, io.Writer) error {
					deleteCalls++
					return nil
				},
			},
		)
		command.SetArgs([]string{
			"resume", "resume-job",
			"--config", config,
			"--context", "repo-context",
			"-n", "dev-ns",
		})
		err := command.Execute()
		if err == nil || !strings.Contains(err.Error(), "localqueue not found") {
			t.Fatalf("expected queue verification failure, got %v", err)
		}
		if deleteCalls != 0 {
			t.Fatalf("queue verification failure deleted workload %d times", deleteCalls)
		}
	})

	t.Run("rejects changed policy.queue instead of verifying it over recorded launch queue", func(t *testing.T) {
		changedConfig := filepath.Join(repoDir, "tau-changed-queue.yaml")
		writeRunRoutingFile(t, changedConfig, `name: resume-job
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  queue: queue-b
  lane: training
`)
		var verifiedQueues []string
		deleteCalls := 0
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{
						workloadmeta.LabelWorkspace: "dev-ws",
						"kueue.x-k8s.io/queue-name": "queue-a",
					}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
					return currentWorkspace, nil
				},
				verifyCompatibleQueue: func(_ context.Context, _, _, _, queue string) (string, error) {
					verifiedQueues = append(verifiedQueues, queue)
					return "legacy-cq", nil
				},
				resolveProfile: func(ctx context.Context, options unresolvedRunOptions) (unresolvedRunOptions, error) {
					return selectRunWorkloadProfile(ctx, options, testRunProviderForResolved(t, 11, resolved))
				},
				deleteOld: func(context.Context, string, string, string, io.Writer) error {
					deleteCalls++
					return nil
				},
			},
		)
		command.SetArgs([]string{
			"resume", "resume-job",
			"--config", changedConfig,
			"--context", "repo-context",
			"-n", "dev-ns",
		})
		err := command.Execute()
		if err == nil ||
			!strings.Contains(err.Error(), `queue "queue-b" conflicts with TauWorkspace "dev-ws" LocalQueue "queue-a"`) {
			t.Fatalf("expected changed queue rejection against recorded route, got %v", err)
		}
		if len(verifiedQueues) != 1 || verifiedQueues[0] != "queue-a" {
			t.Fatalf("verified queues = %v, want [queue-a] (must not verify queue-b)", verifiedQueues)
		}
		if deleteCalls != 0 {
			t.Fatalf("changed queue rejection deleted workload %d times", deleteCalls)
		}
	})

	t.Run("rejects arbitrary unrecorded policy.queue without verifying it", func(t *testing.T) {
		changedConfig := filepath.Join(repoDir, "tau-unrecorded-queue.yaml")
		writeRunRoutingFile(t, changedConfig, `name: resume-job
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  queue: queue-b
  lane: training
`)
		verifyCalls := 0
		deleteCalls := 0
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{workloadmeta.LabelWorkspace: "dev-ws"}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
					return currentWorkspace, nil
				},
				verifyCompatibleQueue: func(context.Context, string, string, string, string) (string, error) {
					verifyCalls++
					return "legacy-cq", nil
				},
				deleteOld: func(context.Context, string, string, string, io.Writer) error {
					deleteCalls++
					return nil
				},
			},
		)
		command.SetArgs([]string{
			"resume", "resume-job",
			"--config", changedConfig,
			"--context", "repo-context",
			"-n", "dev-ns",
		})
		err := command.Execute()
		if err == nil ||
			!strings.Contains(err.Error(), `queue "queue-b" conflicts with TauWorkspace "dev-ws" LocalQueue "tau-ws-dev-ws"`) {
			t.Fatalf("expected unrecorded arbitrary queue rejection, got %v", err)
		}
		if verifyCalls != 0 {
			t.Fatalf("verifyCompatibleQueue calls = %d, want 0", verifyCalls)
		}
		if deleteCalls != 0 {
			t.Fatalf("unrecorded queue rejection deleted workload %d times", deleteCalls)
		}
	})

	t.Run("rejects retained queue with drifted ClusterQueue backing before deleting workload", func(t *testing.T) {
		deleteCalls := 0
		executeCalls := 0
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{
						workloadmeta.LabelWorkspace: "dev-ws",
						"kueue.x-k8s.io/queue-name": "jobqueue",
					}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
					return currentWorkspace, nil
				},
				verifyCompatibleQueue: func(context.Context, string, string, string, string) (string, error) {
					return "drifted-cq", nil
				},
				resolveProfile: func(ctx context.Context, options unresolvedRunOptions) (unresolvedRunOptions, error) {
					return selectRunWorkloadProfile(ctx, options, testRunProviderForResolved(t, 11, resolved))
				},
				deleteOld: func(context.Context, string, string, string, io.Writer) error {
					deleteCalls++
					return nil
				},
				executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
					executeCalls++
					return nil
				},
			},
		)
		command.SetArgs([]string{
			"resume", "resume-job",
			"--config", config,
			"--context", "repo-context",
			"-n", "dev-ns",
		})
		err := command.Execute()
		if err == nil ||
			!strings.Contains(err.Error(), `"drifted-cq"`) ||
			!strings.Contains(err.Error(), `"legacy-cq"`) {
			t.Fatalf("expected drifted ClusterQueue rejection, got %v", err)
		}
		if deleteCalls != 0 || executeCalls != 0 {
			t.Fatalf("drifted ClusterQueue deleted=%d executed=%d, want 0/0", deleteCalls, executeCalls)
		}
	})

	t.Run("preserves managed workspace ClusterQueue exception on retained queue matching profile name", func(t *testing.T) {
		var executed resolvedRunJobOptions
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{
						workloadmeta.LabelWorkspace: "dev-ws",
						"kueue.x-k8s.io/queue-name": "jobqueue",
					}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
					return currentWorkspace, nil
				},
				verifyCompatibleQueue: func(context.Context, string, string, string, string) (string, error) {
					return "tau-ws-dev-ws", nil
				},
				resolveProfile: func(ctx context.Context, options unresolvedRunOptions) (unresolvedRunOptions, error) {
					return selectRunWorkloadProfile(ctx, options, testRunProviderForResolved(t, 11, resolved))
				},
				executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
					job := resolvedJobRequestForTest(target)
					if job == nil {
						t.Fatal("resume did not resolve a Job target")
					}
					executed = job.Options
					return nil
				},
			},
		)
		command.SetArgs([]string{
			"resume", "resume-job",
			"--config", config,
			"--context", "repo-context",
			"-n", "dev-ns",
			"--dry-run=client",
		})
		if err := command.Execute(); err != nil {
			t.Fatalf("managed workspace ClusterQueue exception failed: %v", err)
		}
		if executed.queue != "jobqueue" ||
			executed.workspaceClusterQueue != "tau-ws-dev-ws" ||
			executed.selectedWorkloadProfile == nil ||
			executed.selectedWorkloadProfile.ClusterQueue != "tau-ws-dev-ws" {
			t.Fatalf("executed options = %#v", executed)
		}
	})

	t.Run("does not retain queue alias when team workspace defaulted to a non-managed queue", func(t *testing.T) {
		defaultedWorkspace := readyTestWorkspace("dev-ws", "dev-uid", "dev-ns", "default-b")
		defaultedWorkspace.Spec.Queue = ""
		defaultedWorkspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "research"}
		defaultedWorkspace.Status.Queue = tauworkspace.WorkspaceQueueStatus{
			LocalQueue:   "default-b",
			ClusterQueue: "default-b",
		}
		verifyCalls := 0
		deleteCalls := 0
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{
						workloadmeta.LabelWorkspace: "dev-ws",
						"kueue.x-k8s.io/queue-name": "jobqueue",
					}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
					return defaultedWorkspace, nil
				},
				verifyCompatibleQueue: func(context.Context, string, string, string, string) (string, error) {
					verifyCalls++
					return "legacy-cq", nil
				},
				deleteOld: func(context.Context, string, string, string, io.Writer) error {
					deleteCalls++
					return nil
				},
			},
		)
		command.SetArgs([]string{
			"resume", "resume-job",
			"--config", config,
			"--context", "repo-context",
			"-n", "dev-ns",
		})
		err := command.Execute()
		if err == nil ||
			!strings.Contains(err.Error(), `queue "jobqueue" conflicts with TauWorkspace "dev-ws" LocalQueue "default-b"`) {
			t.Fatalf("expected defaulted team queue conflict, got %v", err)
		}
		if verifyCalls != 0 || deleteCalls != 0 {
			t.Fatalf("defaulted team queue called verify=%d delete=%d, want 0/0", verifyCalls, deleteCalls)
		}
	})

	t.Run("rejects stale cached queue when team workspace switches explicit queue before cleanup", func(t *testing.T) {
		switchedWorkspace := readyTestWorkspace("dev-ws", "dev-uid", "dev-ns", "queue-b")
		switchedWorkspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "research"}
		cachedEnsurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
			Workspace:     "dev-ws",
			WorkspaceUID:  "dev-uid",
			ContextName:   "repo-context",
			Namespace:     "dev-ns",
			Queue:         "queue-a",
			ClusterQueue:  "cq-a",
			QueueVerified: true,
		}}
		plainConfig := filepath.Join(repoDir, "tau-no-queue.yaml")
		writeRunRoutingFile(t, plainConfig, `name: resume-job
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  lane: training
`)
		verifyCalls := 0
		deleteCalls := 0
		executeCalls := 0
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return cachedEnsurer },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = namespace
					snapshot.Labels = map[string]string{
						workloadmeta.LabelWorkspace: "dev-ws",
						"kueue.x-k8s.io/queue-name": "queue-a",
					}
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					return snapshot, nil
				},
				fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
					return switchedWorkspace, nil
				},
				verifyCompatibleQueue: func(context.Context, string, string, string, string) (string, error) {
					verifyCalls++
					return "cq-a", nil
				},
				resolveProfile: func(ctx context.Context, options unresolvedRunOptions) (unresolvedRunOptions, error) {
					return selectRunWorkloadProfile(ctx, options, testRunProviderForResolved(t, 11, resolved))
				},
				deleteOld: func(context.Context, string, string, string, io.Writer) error {
					deleteCalls++
					return nil
				},
				executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
					executeCalls++
					return nil
				},
			},
		)
		command.SetArgs([]string{
			"resume", "resume-job",
			"--config", plainConfig,
		})
		err := command.Execute()
		if err == nil ||
			!strings.Contains(err.Error(), `active connection LocalQueue "queue-a" conflicts with TauWorkspace "dev-ws" LocalQueue "queue-b"`) {
			t.Fatalf("expected switched explicit queue rejection, got %v", err)
		}
		if verifyCalls != 0 || deleteCalls != 0 || executeCalls != 0 {
			t.Fatalf("switched explicit queue called verify=%d delete=%d execute=%d, want 0/0/0", verifyCalls, deleteCalls, executeCalls)
		}
	})

	t.Run("revalidates cached compatible queue backing before deleting failed workload", func(t *testing.T) {
		cachedEnsurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
			Workspace:     "dev-ws",
			WorkspaceUID:  "dev-uid",
			ContextName:   "repo-context",
			Namespace:     "dev-ns",
			Queue:         "jobqueue",
			ClusterQueue:  "legacy-cq",
			QueueVerified: true,
		}}

		t.Run("rejects retired cached queue before cleanup", func(t *testing.T) {
			deleteCalls := 0
			command := newResumeTestCommand(
				func(*cobra.Command) runConnectionEnsurer { return cachedEnsurer },
				resumeCommandHooks{
					fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
						snapshot := failedJobSnapshot(name)
						snapshot.Namespace = namespace
						snapshot.Labels = map[string]string{
							workloadmeta.LabelWorkspace: "dev-ws",
							"kueue.x-k8s.io/queue-name": "jobqueue",
						}
						snapshot.Events = []status.Event{{Reason: "Evicted"}}
						return snapshot, nil
					},
					fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
						return currentWorkspace, nil
					},
					verifyCompatibleQueue: func(_ context.Context, _, _, _, queue string) (string, error) {
						if queue != "jobqueue" {
							t.Fatalf("verified queue = %q, want jobqueue", queue)
						}
						return "", errors.New("localqueue retired")
					},
					deleteOld: func(context.Context, string, string, string, io.Writer) error {
						deleteCalls++
						return nil
					},
				},
			)
			command.SetArgs([]string{"resume", "resume-job", "--config", config})
			err := command.Execute()
			if err == nil || !strings.Contains(err.Error(), "localqueue retired") {
				t.Fatalf("expected retired cached queue rejection, got %v", err)
			}
			if deleteCalls != 0 {
				t.Fatalf("retired cached queue deleted workload %d times", deleteCalls)
			}
		})

		t.Run("rejects drifted cached queue backing before cleanup", func(t *testing.T) {
			deleteCalls := 0
			executeCalls := 0
			command := newResumeTestCommand(
				func(*cobra.Command) runConnectionEnsurer { return cachedEnsurer },
				resumeCommandHooks{
					fetchStatus: func(_ context.Context, _, namespace, name string) (status.Snapshot, error) {
						snapshot := failedJobSnapshot(name)
						snapshot.Namespace = namespace
						snapshot.Labels = map[string]string{
							workloadmeta.LabelWorkspace: "dev-ws",
							"kueue.x-k8s.io/queue-name": "jobqueue",
						}
						snapshot.Events = []status.Event{{Reason: "Evicted"}}
						return snapshot, nil
					},
					fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
						return currentWorkspace, nil
					},
					verifyCompatibleQueue: func(context.Context, string, string, string, string) (string, error) {
						return "drifted-cq", nil
					},
					resolveProfile: func(ctx context.Context, options unresolvedRunOptions) (unresolvedRunOptions, error) {
						return selectRunWorkloadProfile(ctx, options, testRunProviderForResolved(t, 11, resolved))
					},
					deleteOld: func(context.Context, string, string, string, io.Writer) error {
						deleteCalls++
						return nil
					},
					executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
						executeCalls++
						return nil
					},
				},
			)
			command.SetArgs([]string{"resume", "resume-job", "--config", config})
			err := command.Execute()
			if err == nil ||
				!strings.Contains(err.Error(), `"drifted-cq"`) ||
				!strings.Contains(err.Error(), `"legacy-cq"`) {
				t.Fatalf("expected drifted cached queue backing rejection, got %v", err)
			}
			if deleteCalls != 0 || executeCalls != 0 {
				t.Fatalf("drifted cached queue backing deleted=%d executed=%d, want 0/0", deleteCalls, executeCalls)
			}
		})
	})
}

func TestRunResumeReconstructsDottedJobName(t *testing.T) {
	zeroGPUs := 0
	config := filepath.Join(t.TempDir(), "tau.yaml")
	writeRunRoutingFile(t, config, "name: train.v1\nengine: job\nentrypoint: train.py\n")
	command := &cobra.Command{}
	command.SetContext(context.Background())
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	var replacementName string
	err := runResumeCommand(
		command,
		"train.v1",
		resumeRouting{
			ConfigPath:  config,
			KubeContext: "test-context",
			Namespace:   "ray",
			TargetOptions: runDispatchOptions{
				runDispatchInput: runDispatchInput{engine: "job"},
				runPayloadInput:  runPayloadInput{script: "train.py"},
				runComputeInput:  runComputeInput{jobGPUs: &zeroGPUs},
			},
		},
		"/data/train.v1/checkpoints",
		"client",
		true,
		resumeCommandHooks{
			fetchStatus: func(context.Context, string, string, string) (status.Snapshot, error) {
				snapshot := failedJobSnapshot("train.v1")
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				return snapshot, nil
			},
			executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
				replacement := resolvedJobRequestForTest(target)
				if replacement == nil {
					t.Fatal("resume did not reconstruct a direct Job")
				}
				replacementName = replacement.Name
				return nil
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if replacementName != "train.v1" {
		t.Fatalf("replacement name = %q, want train.v1", replacementName)
	}
}

func TestRunResumePreservesMetricsSessionFromFailedJob(t *testing.T) {
	zeroGPUs := 0
	config := filepath.Join(t.TempDir(), "tau.yaml")
	writeRunRoutingFile(t, config, "name: resume-job\n")
	command := &cobra.Command{}
	command.SetContext(context.Background())
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	var gotSession string
	err := runResumeCommand(
		command,
		"resume-job",
		resumeRouting{
			ConfigPath:  config,
			KubeContext: "test-context",
			Namespace:   "ray",
			TargetOptions: runDispatchOptions{
				runDispatchInput: runDispatchInput{engine: "job"},
				runPayloadInput:  runPayloadInput{script: "train.py"},
				runComputeInput: runComputeInput{
					runRayJobResources: runRayJobResources{workers: 1, gpusPerWorker: 1},
					jobGPUs:            &zeroGPUs,
				},
				runObservabilityInput: runObservabilityInput{
					runDirectMetrics: runDirectMetrics{metricsOffloadEnabled: true},
				},
			},
		},
		"/data/resume-job/checkpoints",
		"client",
		true,
		resumeCommandHooks{
			fetchStatus: func(context.Context, string, string, string) (status.Snapshot, error) {
				snapshot := failedJobSnapshot("resume-job")
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				snapshot.Annotations = map[string]string{
					workloadmeta.AnnotationMetricsSession: "session-from-failed-job",
				}
				return snapshot, nil
			},
			executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
				job := resolvedJobRequestForTest(target)
				if job == nil {
					t.Fatal("resume did not resolve a direct Job")
				}
				gotSession = job.Options.metricsSessionID
				return nil
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if gotSession != "session-from-failed-job" {
		t.Fatalf("resumed metrics session = %q", gotSession)
	}
}

func TestValidateMetricsResumeStateLocationRejectsOutputDrift(t *testing.T) {
	snapshot := status.Snapshot{Annotations: map[string]string{
		workloadmeta.AnnotationMetricsSession: "session-from-failed-job",
		experiment.AnnotationResultPath:       "/data/runs/original",
		experiment.AnnotationResultPVC:        "original-pvc",
	}}
	options := runDispatchOptions{
		runStorageInput: runStorageInput{
			runDirectStorage: runDirectStorage{
				output:  "/data/runs/changed",
				dataPVC: "original-pvc",
			},
		},
		runObservabilityInput: runObservabilityInput{
			runDirectMetrics: runDirectMetrics{metricsOffloadEnabled: true},
		},
	}
	if err := validateMetricsResumeStateLocation(snapshot, options, "resume-job"); err == nil ||
		!strings.Contains(err.Error(), "cannot change storage.output") {
		t.Fatalf("output drift error = %v", err)
	}

	options.output = "/data/runs/original"
	options.dataPVC = "changed-pvc"
	if err := validateMetricsResumeStateLocation(snapshot, options, "resume-job"); err == nil ||
		!strings.Contains(err.Error(), "cannot change the output PVC") {
		t.Fatalf("PVC drift error = %v", err)
	}

	options.dataPVC = "original-pvc"
	if err := validateMetricsResumeStateLocation(snapshot, options, "resume-job"); err != nil {
		t.Fatalf("unchanged telemetry storage rejected: %v", err)
	}
}

func TestResumeDoesNotDeleteWhenReplacementValidationFails(t *testing.T) {
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	withRunRoutingCWD(t, root)
	configureRunRoutingProfile(t)
	script := filepath.Join(root, "resume.sh")
	writeRunRoutingFile(t, script, "#!/bin/sh\necho resume\n")
	config := filepath.Join(root, "tau.yaml")
	writeRunRoutingFile(t, config, `name: resume-job
engine: job
entrypoint: resume.sh
compute:
  gpus: 0
runtime:
  image: busybox:1.36
policy:
  profile: test-routing
`)
	deleteCalls := 0
	executeCalls := 0
	command := newResumeTestCommand(
		func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
		resumeCommandHooks{
			fetchStatus: func(context.Context, string, string, string) (status.Snapshot, error) {
				snapshot := failedJobSnapshot("resume-job")
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				return snapshot, nil
			},
			validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				return errors.New("replacement render failed")
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				deleteCalls++
				return nil
			},
			executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				executeCalls++
				return nil
			},
		},
	)
	command.SetArgs([]string{"resume", "resume-job", "--config", config, "--context", "test", "--namespace", "ray"})
	err := command.Execute()
	if err == nil || !strings.Contains(err.Error(), "validating replacement workload") {
		t.Fatalf("expected replacement validation error, got %v", err)
	}
	if deleteCalls != 0 || executeCalls != 0 {
		t.Fatalf("validation failure made delete=%d execute=%d calls", deleteCalls, executeCalls)
	}
}

func TestValidateResumeCleanupPermissionsChecksEveryExistingNamedWorkload(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{
			fakeRawKey("-n", "ray", "auth", "can-i", "delete", "rayjobs.ray.io/resume-job"): "yes\n",
			fakeRawKey("-n", "ray", "auth", "can-i", "delete", "jobs.batch/resume-job"):     "no\n",
		},
		errors: map[string]error{},
	}
	err := validateResumeCleanupPermissions(
		context.Background(),
		runner,
		"ray",
		"resume-job",
		status.Snapshot{
			JobFound: true,
			RayJob:   status.RayJob{Found: true},
		},
	)
	if err == nil || !strings.Contains(err.Error(), "jobs.batch/resume-job") ||
		!strings.Contains(err.Error(), "no workload was deleted") {
		t.Fatalf("expected named Job permission failure before cleanup, got %v", err)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("permission checks=%v, want RayJob and Job", runner.calls)
	}
}

func TestValidateResumeCleanupPermissionsReportsSafeFailureWhenAuthorizationCheckErrors(t *testing.T) {
	key := fakeRawKey("-n", "ray", "auth", "can-i", "delete", "jobs.batch/resume-job")
	runner := &fakeRawRunner{
		outputs: map[string]string{},
		errors: map[string]error{
			key: errors.New("authorization API unavailable"),
		},
	}
	err := validateResumeCleanupPermissions(
		context.Background(),
		runner,
		"ray",
		"resume-job",
		status.Snapshot{JobFound: true},
	)
	if err == nil || !strings.Contains(err.Error(), "jobs.batch/resume-job") ||
		!strings.Contains(err.Error(), "authorization API unavailable") ||
		!strings.Contains(err.Error(), "no workload was deleted") {
		t.Fatalf("expected safe named permission-check failure, got %v", err)
	}
	if len(runner.calls) != 1 || fakeRawKey(runner.calls[0]...) != key {
		t.Fatalf("permission checks=%v, want only the existing named Job", runner.calls)
	}
}

func TestResumeDoesNotDeleteWhenNamedCleanupPermissionIsMissing(t *testing.T) {
	config := filepath.Join(t.TempDir(), "tau.yaml")
	writeRunRoutingFile(t, config, "name: resume-job\n")
	command := &cobra.Command{}
	command.SetContext(context.Background())
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	deleteCalls := 0
	executeCalls := 0
	zeroGPUs := 0
	targetOptions := defaultRunDispatchOptions()
	targetOptions.engine = "job"
	targetOptions.jobGPUs = &zeroGPUs
	err := runResumeCommand(
		command,
		"resume-job",
		resumeRouting{
			ConfigPath:    config,
			KubeContext:   "test-context",
			Namespace:     "ray",
			TargetOptions: targetOptions,
		},
		"",
		"",
		false,
		resumeCommandHooks{
			fetchStatus: func(context.Context, string, string, string) (status.Snapshot, error) {
				snapshot := failedJobSnapshot("resume-job")
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				return snapshot, nil
			},
			validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				return nil
			},
			validatePermissions: func(context.Context, string, string, string, status.Snapshot) error {
				return errors.New("missing named delete permission")
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				deleteCalls++
				return nil
			},
			executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				executeCalls++
				return nil
			},
		},
	)
	if err == nil || !strings.Contains(err.Error(), "validating cleanup permissions") {
		t.Fatalf("expected cleanup permission error, got %v", err)
	}
	if deleteCalls != 0 || executeCalls != 0 {
		t.Fatalf("permission failure made delete=%d execute=%d calls", deleteCalls, executeCalls)
	}
}

func TestResumeDoesNotDeleteWhenWorkspaceNamespaceChanged(t *testing.T) {
	config := filepath.Join(t.TempDir(), "tau.yaml")
	writeRunRoutingFile(t, config, "name: resume-job\n")
	command := &cobra.Command{}
	command.SetContext(context.Background())
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	currentWorkspace := readyWorkspace()
	currentWorkspace.Spec.Target.Namespace = "sample-new"
	currentWorkspace.Status.Target.ResolvedNamespace = "sample-new"
	deleteCalls := 0
	executeCalls := 0
	err := runResumeCommand(
		command,
		"resume-job",
		resumeRouting{
			ConfigPath:  config,
			KubeContext: "test-context",
			Namespace:   "sample-old",
			TargetOptions: runDispatchOptions{
				runRouting: runRouting{workspace: "sample"},
			},
		},
		"",
		"",
		false,
		resumeCommandHooks{
			fetchStatus: func(context.Context, string, string, string) (status.Snapshot, error) {
				snapshot := failedJobSnapshot("resume-job")
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				return snapshot, nil
			},
			fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
				return currentWorkspace, nil
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				deleteCalls++
				return nil
			},
			executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				executeCalls++
				return nil
			},
		},
	)
	if err == nil || !strings.Contains(err.Error(), "refusing to delete it") {
		t.Fatalf("expected namespace drift refusal, got %v", err)
	}
	if deleteCalls != 0 || executeCalls != 0 {
		t.Fatalf("namespace drift made delete=%d execute=%d calls", deleteCalls, executeCalls)
	}
}

func TestResumeEmptyExplicitContextDoesNotBypassNoGitGuard(t *testing.T) {
	for _, kubeContext := range []string{"", " \t "} {
		t.Run(fmt.Sprintf("context-%q", kubeContext), func(t *testing.T) {
			root := t.TempDir()
			config := filepath.Join(root, "tau.yaml")
			writeRunRoutingFile(t, config, "name: resume-job\n")
			command := &cobra.Command{}
			command.SetContext(context.Background())
			ensurer := &fakeRunConnectionEnsurer{}
			_, _, err := resolveResumeRouting(
				command,
				root,
				"",
				config,
				kubeContext,
				"ray",
				true,
				false,
				ensurer,
			)
			if err == nil || !strings.Contains(err.Error(), "outside a Git repository") {
				t.Fatalf("expected no-Git routing error, got %v", err)
			}
			if ensurer.calls != 0 {
				t.Fatalf("empty explicit context activated connection %d times", ensurer.calls)
			}
		})
	}
}

func TestResumeNoCatalogWorkspaceStillActivatesDescriptor(t *testing.T) {
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	config := filepath.Join(root, "tau.yaml")
	writeRunRoutingFile(t, config, `name: resume-job
policy:
  workspace: legacy-workspace
`)
	command := &cobra.Command{}
	command.SetContext(context.Background())
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace:   "descriptor-workspace",
		ContextName: "descriptor-context",
		Namespace:   "descriptor-namespace",
	}}
	routing, restore, err := resolveResumeRouting(
		command,
		root,
		"",
		config,
		defaultKubeContext(),
		"ray",
		false,
		false,
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if ensurer.calls != 1 {
		t.Fatalf("descriptor activation calls = %d", ensurer.calls)
	}
	if routing.KubeContext != "descriptor-context" || routing.Namespace != "descriptor-namespace" {
		t.Fatalf("routing = %#v", routing)
	}
	if routing.TargetOptions.workspace != "legacy-workspace" {
		t.Fatalf("config workspace was not preserved: %#v", routing.TargetOptions)
	}
}

func TestResumeCatalogProjectResolvesSelectedWorkspaceNamespace(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	writeRunRoutingCatalog(t, root, map[string]projectcatalog.ProjectSpec{
		"alpha": {Path: "alpha", Connection: "connections/shared.yaml", Workspace: "alpha-workspace"},
	})
	config := filepath.Join(root, "alpha", "tau", "train.yaml")
	command := &cobra.Command{}
	command.SetContext(context.Background())
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace:       "descriptor-workspace",
		WorkspaceUID:    "descriptor-uid",
		ContextName:     "catalog-context",
		SystemNamespace: defaultSystemNamespace(),
		KubeconfigPath:  filepath.Join(t.TempDir(), "kubeconfig"),
		Namespace:       "descriptor-namespace",
		Queue:           "descriptor-queue",
	}}
	runLifecycleWorkspaceFetcherOverride = func(
		_ *cobra.Command,
		kubeContext, namespace, name string,
	) (tauworkspace.Workspace, error) {
		if kubeContext != "catalog-context" || namespace != defaultSystemNamespace() || name != "alpha-workspace" {
			t.Fatalf("fetch workspace context=%q namespace=%q name=%q", kubeContext, namespace, name)
		}
		return readyTestWorkspace("alpha-workspace", "alpha-uid", "alpha-namespace", "alpha-queue"), nil
	}
	t.Cleanup(func() { runLifecycleWorkspaceFetcherOverride = nil })

	routing, restore, err := resolveResumeRouting(
		command,
		root,
		"alpha",
		config,
		"",
		"",
		false,
		false,
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if routing.KubeContext != "catalog-context" || routing.Namespace != "alpha-namespace" {
		t.Fatalf("routing = %#v", routing)
	}
	if routing.TargetOptions.workspace != "alpha-workspace" {
		t.Fatalf("catalog workspace was not propagated: %#v", routing.TargetOptions)
	}
}

func TestResumeSelectedWorkspaceAllowsExpiredUnreadyDescriptorCache(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	writeRunRoutingCatalog(t, root, map[string]projectcatalog.ProjectSpec{
		"alpha": {Path: "alpha", Connection: "connections/shared.yaml", Workspace: "alpha-workspace"},
	})
	config := filepath.Join(root, "alpha", "tau", "train.yaml")
	installCachedRoutingConnection(t, root, "descriptor-namespace")
	command := &cobra.Command{}
	command.SetContext(context.Background())
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	manager := defaultRunConnectionManager(command)
	manager.Verifier = workspaceconnection.KubectlVerifier{
		NewRunner: func(contextName, kubeconfigPath string) workspaceconnection.RawRunner {
			if contextName != "taugrid-flex" || kubeconfigPath == "" {
				t.Fatalf("verifier context=%q kubeconfig=%q", contextName, kubeconfigPath)
			}
			return rawRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
				joined := strings.Join(args, " ")
				switch {
				case joined == "-n tau-system get workspace.tau.azure.com sample -o json":
					return `{"metadata":{"name":"sample","uid":"workspace-uid","generation":1},"spec":{"queue":"jobqueue","authorization":{"mode":"workspace-rbac"},"role":"tau-researcher-v1"},"status":{"phase":"Degraded","observedGeneration":1,"target":{"resolvedNamespace":"descriptor-namespace"},"queue":{"localQueue":"jobqueue","clusterQueue":"tau-cq"}}}`, nil
				case joined == "-n descriptor-namespace get localqueue.kueue.x-k8s.io jobqueue -o name":
					return "localqueue.kueue.x-k8s.io/jobqueue\n", nil
				case strings.Contains(joined, " auth can-i "):
					return "yes\n", nil
				default:
					return "", fmt.Errorf("unexpected verifier args: %s", joined)
				}
			})
		},
	}
	runLifecycleWorkspaceFetcherOverride = func(
		_ *cobra.Command,
		kubeContext, namespace, name string,
	) (tauworkspace.Workspace, error) {
		if kubeContext != "taugrid-flex" || namespace != defaultSystemNamespace() || name != "alpha-workspace" {
			t.Fatalf("fetch workspace context=%q namespace=%q name=%q", kubeContext, namespace, name)
		}
		return readyTestWorkspace("alpha-workspace", "alpha-uid", "alpha-namespace", "alpha-queue"), nil
	}
	t.Cleanup(func() { runLifecycleWorkspaceFetcherOverride = nil })

	routing, restore, err := resolveResumeRouting(
		command,
		root,
		"alpha",
		config,
		"",
		"",
		false,
		false,
		manager,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if routing.KubeContext != "taugrid-flex" ||
		routing.Namespace != "alpha-namespace" ||
		routing.TargetOptions.workspace != "alpha-workspace" {
		t.Fatalf("routing = %#v", routing)
	}
}

func TestResumeCatalogProjectWithExplicitContextPropagatesWorkspace(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	writeRunRoutingCatalog(t, root, map[string]projectcatalog.ProjectSpec{
		"alpha": {Path: "alpha", Connection: "connections/shared.yaml", Workspace: "alpha-workspace"},
	})
	config := filepath.Join(root, "alpha", "tau", "train.yaml")
	command := &cobra.Command{}
	command.SetContext(context.Background())
	ensurer := &fakeRunConnectionEnsurer{}
	runLifecycleWorkspaceFetcherOverride = func(
		_ *cobra.Command,
		kubeContext, namespace, name string,
	) (tauworkspace.Workspace, error) {
		if kubeContext != "taugrid-flex" || namespace != defaultSystemNamespace() || name != "alpha-workspace" {
			t.Fatalf("fetch workspace context=%q namespace=%q name=%q", kubeContext, namespace, name)
		}
		return readyTestWorkspace("alpha-workspace", "alpha-uid", "alpha-namespace", "alpha-queue"), nil
	}
	t.Cleanup(func() { runLifecycleWorkspaceFetcherOverride = nil })

	routing, restore, err := resolveResumeRouting(
		command,
		root,
		"alpha",
		config,
		"taugrid-flex",
		"",
		true,
		false,
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if ensurer.calls != 0 {
		t.Fatalf("explicit context activated connection %d times", ensurer.calls)
	}
	if routing.KubeContext != "taugrid-flex" ||
		routing.Namespace != "alpha-namespace" ||
		routing.TargetOptions.workspace != "alpha-workspace" {
		t.Fatalf("routing = %#v", routing)
	}
}

func TestResumeUnboundCatalogProjectWithExplicitContextPreservesConfigWorkspace(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	writeRunRoutingCatalog(t, root, map[string]projectcatalog.ProjectSpec{
		"alpha": {Path: "alpha", Connection: "connections/shared.yaml"},
	})
	config := filepath.Join(root, "alpha", "tau", "train.yaml")
	writeRunRoutingFile(t, config, `name: resume-job
policy:
  workspace: config-workspace
`)
	command := &cobra.Command{}
	command.SetContext(context.Background())
	ensurer := &fakeRunConnectionEnsurer{}

	routing, restore, err := resolveResumeRouting(
		command,
		root,
		"alpha",
		config,
		"taugrid-flex",
		"config-namespace",
		true,
		true,
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if ensurer.calls != 0 {
		t.Fatalf("explicit context activated connection %d times", ensurer.calls)
	}
	if routing.KubeContext != "taugrid-flex" ||
		routing.Namespace != "config-namespace" ||
		routing.TargetOptions.workspace != "config-workspace" {
		t.Fatalf("routing = %#v", routing)
	}
}

func TestResumeExternalSymlinkToNoCatalogRepoCannotUseAmbientCluster(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup requires elevated privileges on Windows")
	}
	repo := t.TempDir()
	initRunRoutingRepo(t, repo)
	actual := filepath.Join(repo, "tau.yaml")
	writeRunRoutingFile(t, actual, "name: resume-job\n")
	externalDir := t.TempDir()
	link := filepath.Join(externalDir, "tau.yaml")
	if err := os.Symlink(actual, link); err != nil {
		t.Fatal(err)
	}
	command := &cobra.Command{}
	command.SetContext(context.Background())
	ensurer := &fakeRunConnectionEnsurer{}
	_, _, err := resolveResumeRouting(
		command,
		externalDir,
		"",
		link,
		defaultKubeContext(),
		"ray",
		false,
		false,
		ensurer,
	)
	if err == nil || !strings.Contains(err.Error(), "outside a Git repository") {
		t.Fatalf("expected external symlink no-Git guard, got %v", err)
	}
	if ensurer.calls != 0 {
		t.Fatalf("external no-catalog symlink activated connection %d times", ensurer.calls)
	}
}

func TestResumeInternalDirectorySymlinkToNoGitCannotUseAmbientCluster(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup requires elevated privileges on Windows")
	}
	repo := t.TempDir()
	initRunRoutingRepo(t, repo)
	outside := t.TempDir()
	writeRunRoutingFile(t, filepath.Join(outside, "tau.yaml"), "name: resume-job\n")
	linkDir := filepath.Join(repo, "linked")
	if err := os.Symlink(outside, linkDir); err != nil {
		t.Fatal(err)
	}
	command := &cobra.Command{}
	command.SetContext(context.Background())
	ensurer := &fakeRunConnectionEnsurer{}
	_, _, err := resolveResumeRouting(
		command,
		repo,
		"",
		filepath.Join(linkDir, "tau.yaml"),
		defaultKubeContext(),
		"ray",
		false,
		false,
		ensurer,
	)
	if err == nil || !strings.Contains(err.Error(), "outside a Git repository") {
		t.Fatalf("expected mixed-boundary no-Git guard, got %v", err)
	}
	if ensurer.calls != 0 {
		t.Fatalf("mixed-boundary resume activated connection %d times", ensurer.calls)
	}
}

func TestResumeStillRequiresExplicitConfig(t *testing.T) {
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	writeRunRoutingFile(t, filepath.Join(root, "tau.yaml"), "name: inferred-default\n")
	withRunRoutingCWD(t, root)
	ensurer := &fakeRunConnectionEnsurer{}
	fetchCalls := 0
	deleteCalls := 0
	command := newResumeTestCommand(
		func(*cobra.Command) runConnectionEnsurer { return ensurer },
		resumeCommandHooks{
			fetchStatus: func(context.Context, string, string, string) (status.Snapshot, error) {
				fetchCalls++
				return status.Snapshot{}, nil
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				deleteCalls++
				return nil
			},
		},
	)
	command.SetArgs([]string{"resume", "resume-job"})
	err := command.Execute()
	if err == nil || !strings.Contains(err.Error(), `required flag(s) "config" not set`) {
		t.Fatalf("expected required --config error, got %v", err)
	}
	if ensurer.calls != 0 || fetchCalls != 0 || deleteCalls != 0 {
		t.Fatalf("missing config made ensurer=%d fetch=%d delete=%d calls", ensurer.calls, fetchCalls, deleteCalls)
	}
}

func newResumeTestCommand(
	connectionFactory runConnectionEnsurerFactory,
	hooks resumeCommandHooks,
) *cobra.Command {
	parent := &cobra.Command{Use: "run"}
	parent.PersistentFlags().String("project", "", "")
	parent.PersistentFlags().String("system-namespace", defaultSystemNamespace(), "")
	parent.AddCommand(newRunResumeCmdWithDependencies(connectionFactory, hooks))
	parent.SetContext(context.Background())
	parent.SetOut(io.Discard)
	parent.SetErr(io.Discard)
	return parent
}

func TestResumePreflightCompleted(t *testing.T) {
	snap := status.Snapshot{
		Name:      "done",
		Namespace: "ray",
		JobFound:  true,
		JobConditions: []status.Condition{
			{Type: "Complete", Status: "True"},
		},
	}
	_, err := resumePreflight(snap, "done", "", "", false)
	if err == nil {
		t.Fatal("expected error for completed workload")
	}
	if got := err.Error(); !strings.Contains(got, "completed successfully") {
		t.Fatalf("unexpected error: %s", got)
	}
}

func TestResumePreflightRunning(t *testing.T) {
	snap := status.Snapshot{
		Name:      "running",
		Namespace: "ray",
		JobFound:  true,
		JobActive: 1,
	}
	_, err := resumePreflight(snap, "running", "", "", false)
	if err == nil {
		t.Fatal("expected error for running workload")
	}
	if got := err.Error(); !strings.Contains(got, "still running") {
		t.Fatalf("unexpected error: %s", got)
	}
}

func TestResumePreflightOOMBlocked(t *testing.T) {
	snap := failedJobSnapshot("oom-job")
	snap.Pods[0].OOMKilled = true
	_, err := resumePreflight(snap, "oom-job", "", "", false)
	if err == nil {
		t.Fatal("expected error for OOM without --force")
	}
	if got := err.Error(); !strings.Contains(got, "OOM") {
		t.Fatalf("unexpected error: %s", got)
	}
}

func TestResumePreflightOOMForced(t *testing.T) {
	snap := failedJobSnapshot("oom-job")
	snap.Pods[0].OOMKilled = true
	plan, err := resumePreflight(snap, "oom-job", "", "", true)
	if err != nil {
		t.Fatalf("--force should allow OOM resume: %v", err)
	}
	if plan.Reason != resume.ReasonOOMKilled {
		t.Fatalf("expected OOMKilled reason, got %v", plan.Reason)
	}
}

func TestResumePreflightPreempted(t *testing.T) {
	snap := failedJobSnapshot("preempted-job")
	snap.Pods[0].Conditions = []status.Condition{
		{Type: "DisruptionTarget", Status: "True"},
	}
	plan, err := resumePreflight(snap, "preempted-job", "", "", false)
	if err != nil {
		t.Fatalf("preempted should be resumable: %v", err)
	}
	if plan.Reason != resume.ReasonPreempted {
		t.Fatalf("expected Preempted reason, got %v", plan.Reason)
	}
}

func TestResumePreflightEvicted(t *testing.T) {
	snap := failedJobSnapshot("evicted-job")
	snap.Events = []status.Event{
		{Reason: "Evicted"},
	}
	plan, err := resumePreflight(snap, "evicted-job", "", "", false)
	if err != nil {
		t.Fatalf("evicted should be resumable: %v", err)
	}
	if plan.Reason != resume.ReasonEvicted {
		t.Fatalf("expected Evicted reason, got %v", plan.Reason)
	}
}

func TestResumePreflightDefaultCheckpointPath(t *testing.T) {
	snap := failedJobSnapshot("lora-7b")
	snap.Events = []status.Event{{Reason: "Evicted"}}
	plan, err := resumePreflight(snap, "lora-7b", "", "", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := storage.DurableFinetuneDir("lora-7b")
	if plan.CheckpointDir != want {
		t.Fatalf("checkpoint dir = %q, want %q", plan.CheckpointDir, want)
	}
}

func TestResumePreflightCustomCheckpointPath(t *testing.T) {
	snap := failedJobSnapshot("lora-7b")
	snap.Events = []status.Event{{Reason: "Evicted"}}
	plan, err := resumePreflight(snap, "lora-7b", "", "/data/custom/ckpt", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if plan.CheckpointDir != "/data/custom/ckpt" {
		t.Fatalf("checkpoint dir = %q, want /data/custom/ckpt", plan.CheckpointDir)
	}
}

func TestResumePreflightConfigHashMatch(t *testing.T) {
	hash := hashString("config-content")
	snap := failedJobSnapshot("hash-job")
	snap.Events = []status.Event{{Reason: "Evicted"}}
	snap.Annotations = map[string]string{
		experiment.AnnotationConfigHash: hash,
	}
	plan, err := resumePreflight(snap, "hash-job", hash, "", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if plan.ConfigWarning != "" {
		t.Fatalf("expected no warning for matching hash, got %q", plan.ConfigWarning)
	}
}

func TestResumePreflightConfigHashMismatch(t *testing.T) {
	oldHash := hashString("old-content")
	newHash := hashString("new-content")
	snap := failedJobSnapshot("hash-job")
	snap.Events = []status.Event{{Reason: "Evicted"}}
	snap.Annotations = map[string]string{
		experiment.AnnotationConfigHash: oldHash,
	}
	plan, err := resumePreflight(snap, "hash-job", newHash, "", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if plan.ConfigWarning == "" {
		t.Fatal("expected config hash mismatch warning")
	}
	if !strings.Contains(plan.ConfigWarning, "config hash changed") {
		t.Fatalf("unexpected warning: %s", plan.ConfigWarning)
	}
}

func TestResumePreflightRayJob(t *testing.T) {
	snap := status.Snapshot{
		Name:      "ray-train",
		Namespace: "ray",
		RayJob: status.RayJob{
			Found:               true,
			JobDeploymentStatus: "Failed",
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
	plan, err := resumePreflight(snap, "ray-train", "", "", false)
	if err != nil {
		t.Fatalf("RayJob preempted should be resumable: %v", err)
	}
	if plan.Reason != resume.ReasonPreempted {
		t.Fatalf("expected Preempted, got %v", plan.Reason)
	}
}

func TestResumePreflightUnknownFailure(t *testing.T) {
	snap := failedJobSnapshot("unknown-fail")
	_, err := resumePreflight(snap, "unknown-fail", "", "", false)
	if err == nil {
		t.Fatal("expected unknown failure to be rejected by default")
	}
	if got := err.Error(); !strings.Contains(got, "non-retryable reason Unknown") {
		t.Fatalf("unexpected error: %s", got)
	}
}

func TestDeleteWorkloadSkipsMissingRayJobCRDAndDeletesJob(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{
			fakeRawKey("-n", "ray", "delete", "job", "train", "--ignore-not-found"): "job.batch \"train\" deleted\n",
		},
		errors: map[string]error{
			fakeRawKey("-n", "ray", "delete", "rayjob.ray.io", "train", "--ignore-not-found"): errors.New("the server doesn't have a resource type \"rayjob\""),
		},
	}
	var out strings.Builder
	if err := deleteWorkload(context.Background(), runner, "train", "ray", &out); err != nil {
		t.Fatalf("deleteWorkload should ignore missing RayJob CRD and delete Job: %v", err)
	}
	if len(runner.calls) != 3 {
		t.Fatalf("expected RayJob, Job, and headless Service deletes, got calls=%v", runner.calls)
	}
	if !strings.Contains(out.String(), "job.batch") {
		t.Fatalf("expected job delete output, got %q", out.String())
	}
}

func TestDeleteWorkload_IgnoresExactObjectNotFound(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{},
		errors: map[string]error{
			fakeRawKey("-n", "ray", "delete", "rayjob.ray.io", "train", "--ignore-not-found"): errors.New("Error from server (NotFound): rayjobs.ray.io \"train\" not found"),
			fakeRawKey("-n", "ray", "delete", "job", "train", "--ignore-not-found"):           errors.New("Error from server (NotFound): jobs.batch \"train\" not found"),
		},
	}
	if err := deleteWorkload(context.Background(), runner, "train", "ray", io.Discard); err != nil {
		t.Fatalf("deleteWorkload should ignore exact object not found: %v", err)
	}
}

func TestDeleteWorkload_DoesNotSwallowNamespaceNotFound(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{},
		errors: map[string]error{
			fakeRawKey("-n", "ray", "delete", "rayjob.ray.io", "train", "--ignore-not-found"): errors.New("Error from server (NotFound): namespaces \"ray\" not found"),
			fakeRawKey("-n", "ray", "delete", "job", "train", "--ignore-not-found"):           errors.New("Error from server (NotFound): namespaces \"ray\" not found"),
		},
	}
	err := deleteWorkload(context.Background(), runner, "train", "ray", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "namespaces \"ray\" not found") {
		t.Fatalf("expected namespace not found to propagate, got %v", err)
	}
}

func TestDeleteWorkload_DoesNotSwallowWrongObjectNotFound(t *testing.T) {
	runner := &fakeRawRunner{
		outputs: map[string]string{},
		errors: map[string]error{
			fakeRawKey("-n", "ray", "delete", "rayjob.ray.io", "train", "--ignore-not-found"): errors.New("Error from server (NotFound): rayjobs.ray.io \"other\" not found"),
			fakeRawKey("-n", "ray", "delete", "job", "train", "--ignore-not-found"):           errors.New("Error from server (NotFound): jobs.batch \"other\" not found"),
		},
	}
	err := deleteWorkload(context.Background(), runner, "train", "ray", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "\"other\" not found") {
		t.Fatalf("expected wrong-object not found to propagate, got %v", err)
	}
}

func TestResumeCleanupWaitsForMultiKueueManagerFinalizer(t *testing.T) {
	runner := &scriptedRawRunner{
		steps: map[string][]scriptedRawResponse{
			fakeRawKey("-n", "ray", "delete", "rayjob.ray.io", "resume-job", "--ignore-not-found"): {{out: "rayjob.ray.io \"resume-job\" deleted\n"}},
			fakeRawKey("-n", "ray", "delete", "job", "resume-job", "--ignore-not-found"):           {{out: "job.batch \"resume-job\" deleted\n"}},
			fakeRawKey("-n", "ray", "get", "workloads.kueue.x-k8s.io", "wl-a", "-o", "json"): {
				{out: `{"metadata":{"name":"wl-a"}}`},
				{err: errors.New("Error from server (NotFound): workloads.kueue.x-k8s.io \"wl-a\" not found")},
			},
			fakeRawKey("-n", "ray", "get", "workloads.kueue.x-k8s.io", "-l", workloadmeta.LabelJob+"=resume-job", "-o", "json"): {
				{out: `{"items":[]}`},
				{out: `{"items":[]}`},
			},
		},
	}
	fetchCalls := 0
	waitCalls := 0
	err := deleteWorkloadAndWaitForManagerCleanup(context.Background(), runner, "resume-job", "ray", io.Discard, managerCleanupOptions{
		Timeout:  30 * time.Second,
		Interval: time.Second,
	}, managerCleanupHooks{
		fetchSnapshot: func(context.Context) (status.Snapshot, error) {
			fetchCalls++
			if fetchCalls == 1 {
				return multiKueueResumeCleanupSnapshot("resume-job", "wl-a"), nil
			}
			return status.Snapshot{Name: "resume-job", Namespace: "ray"}, nil
		},
		wait: func(context.Context, time.Duration) error { waitCalls++; return nil },
		now:  time.Now,
	})
	if err != nil {
		t.Fatalf("expected resume cleanup to succeed, got %v", err)
	}
	if waitCalls != 2 {
		t.Fatalf("expected one exact-name wait plus one selector absence proof wait, got %d", waitCalls)
	}
	for _, call := range runner.joinedCalls() {
		if strings.Contains(call, "worker-a") || strings.Contains(call, "pods") || strings.Contains(call, "events") {
			t.Fatalf("resume cleanup should stay manager-side, got call %q", call)
		}
	}
}

func TestResumeCleanupTimeoutUsesCachedSnapshot(t *testing.T) {
	base := time.Date(2026, 7, 10, 15, 0, 0, 0, time.UTC)
	nowValues := []time.Time{
		base,
		base,
		base,
		base.Add(31 * time.Second),
		base.Add(31 * time.Second),
	}
	runner := &scriptedRawRunner{
		steps: map[string][]scriptedRawResponse{
			fakeRawKey("-n", "ray", "delete", "rayjob.ray.io", "resume-job", "--ignore-not-found"): {{out: "rayjob.ray.io \"resume-job\" deleted\n"}},
			fakeRawKey("-n", "ray", "delete", "job", "resume-job", "--ignore-not-found"):           {{out: "job.batch \"resume-job\" deleted\n"}},
			fakeRawKey("-n", "ray", "get", "workloads.kueue.x-k8s.io", "wl-a", "-o", "json"):       {{out: `{"metadata":{"name":"wl-a"}}`}},
		},
	}
	err := deleteWorkloadAndWaitForManagerCleanup(context.Background(), runner, "resume-job", "ray", io.Discard, managerCleanupOptions{
		Timeout:  30 * time.Second,
		Interval: time.Second,
	}, managerCleanupHooks{
		fetchSnapshot: func(context.Context) (status.Snapshot, error) {
			snap := multiKueueResumeCleanupSnapshot("resume-job", "wl-a")
			snap.Workloads[0].Admitted = true
			snap.Workloads[0].Phase = "Admitted"
			return snap, nil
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
	if err == nil || !strings.Contains(err.Error(), "timed out after 30s") {
		t.Fatalf("expected cleanup timeout, got %v", err)
	}
	if !strings.Contains(err.Error(), "selected-worker=worker-a") {
		t.Fatalf("expected cached snapshot detail, got %v", err)
	}
}

func TestResumeCleanup_InconclusivePrefetchStillUsesRediscovery(t *testing.T) {
	base := time.Date(2026, 7, 10, 15, 0, 0, 0, time.UTC)
	current := base
	runner := &scriptedRawRunner{
		steps: map[string][]scriptedRawResponse{
			fakeRawKey("-n", "ray", "delete", "rayjob.ray.io", "resume-job", "--ignore-not-found"): {{out: "rayjob.ray.io \"resume-job\" deleted\n"}},
			fakeRawKey("-n", "ray", "delete", "job", "resume-job", "--ignore-not-found"):           {{out: "job.batch \"resume-job\" deleted\n"}},
			fakeRawKey("-n", "ray", "get", "workloads.kueue.x-k8s.io", "-l", workloadmeta.LabelJob+"=resume-job", "-o", "json"): {
				{out: `{"items":[]}`},
				{out: `{"items":[]}`},
			},
		},
	}
	waitCalls := 0
	err := deleteWorkloadAndWaitForManagerCleanup(context.Background(), runner, "resume-job", "ray", io.Discard, managerCleanupOptions{
		Timeout:  2 * time.Second,
		Interval: time.Second,
	}, managerCleanupHooks{
		fetchSnapshot: func(context.Context) (status.Snapshot, error) {
			return status.Snapshot{Name: "resume-job", Namespace: "ray"}, context.DeadlineExceeded
		},
		wait: func(_ context.Context, d time.Duration) error {
			waitCalls++
			current = current.Add(d)
			return nil
		},
		now: func() time.Time { return current },
	})
	if err == nil {
		t.Fatal("expected cleanup timeout once inconclusive resume rechecks exhaust the deadline")
	}
	for _, want := range []string{
		"timed out after 2s waiting to prove manager workload cleanup",
		"selectors=" + workloadmeta.LabelJob + "=resume-job",
		"snapshot-error=context deadline exceeded",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("expected error to contain %q, got %q", want, err.Error())
		}
	}
	if waitCalls != 2 {
		t.Fatalf("expected inconclusive resume rechecks to keep waiting until the deadline, got %d waits", waitCalls)
	}
}

func TestResumeOOM_FinalSelectorDeadlineRefusesReplacement(t *testing.T) {
	zeroGPUs := 0
	config := filepath.Join(t.TempDir(), "tau.yaml")
	writeRunRoutingFile(t, config, "name: resume-job\n")
	command := &cobra.Command{}
	command.SetContext(context.Background())
	var output strings.Builder
	command.SetOut(&output)
	command.SetErr(io.Discard)

	runner := rawRunnerFunc(func(ctx context.Context, extraArgs []string, _ []byte) (string, error) {
		switch fakeRawKey(extraArgs...) {
		case fakeRawKey("-n", "ray", "delete", "rayjob.ray.io", "resume-job", "--ignore-not-found"):
			return "rayjob.ray.io \"resume-job\" deleted\n", nil
		case fakeRawKey("-n", "ray", "delete", "job", "resume-job", "--ignore-not-found"):
			return "job.batch \"resume-job\" deleted\n", nil
		case fakeRawKey("-n", "ray", "delete", "service", "resume-job-headless", "--ignore-not-found"):
			return "", nil
		case fakeRawKey("-n", "ray", "get", "workloads.kueue.x-k8s.io", "-l", workloadmeta.LabelJob+"=resume-job", "-o", "json"):
			<-ctx.Done()
			return "", errors.New("kubectl get workloads: signal: killed")
		default:
			t.Fatalf("unexpected kubectl args: %v", extraArgs)
			return "", nil
		}
	})

	executeCalls := 0
	err := runResumeCommand(
		command,
		"resume-job",
		resumeRouting{
			ConfigPath:  config,
			KubeContext: "test-context",
			Namespace:   "ray",
			TargetOptions: runDispatchOptions{
				runDispatchInput: runDispatchInput{engine: "job"},
				runPayloadInput:  runPayloadInput{script: "train.py"},
				runComputeInput: runComputeInput{
					runRayJobResources: runRayJobResources{workers: 1, gpusPerWorker: 1},
					jobGPUs:            &zeroGPUs,
				},
			},
		},
		"/data/resume-job/checkpoints/checkpoint-42",
		"",
		true,
		resumeCommandHooks{
			fetchStatus: func(context.Context, string, string, string) (status.Snapshot, error) {
				snapshot := failedJobSnapshot("resume-job")
				snapshot.Pods[0].OOMKilled = true
				return snapshot, nil
			},
			validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				return nil
			},
			deleteOld: func(ctx context.Context, _, namespace, name string, out io.Writer) error {
				return deleteWorkloadAndWaitForManagerCleanup(ctx, runner, name, namespace, out, managerCleanupOptions{
					Timeout:  20 * time.Millisecond,
					Interval: time.Second,
				}, managerCleanupHooks{
					fetchSnapshot: func(context.Context) (status.Snapshot, error) {
						return status.Snapshot{
							Name:         name,
							Namespace:    namespace,
							JobFound:     true,
							JobManagedBy: "kueue.x-k8s.io/multikueue",
						}, nil
					},
					wait: func(context.Context, time.Duration) error { return nil },
					now:  time.Now,
				})
			},
			executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				executeCalls++
				return nil
			},
		},
	)
	if err == nil {
		t.Fatal("expected resume cleanup uncertainty to block replacement")
	}
	for _, want := range []string{
		"deleting old workload: timed out after 20ms waiting to prove MultiKueue manager workload cleanup",
		"failure reason: OOMKilled",
		"checkpoint: /data/resume-job/checkpoints/checkpoint-42",
	} {
		if !strings.Contains(err.Error()+"\n"+output.String(), want) {
			t.Fatalf("expected resume result to contain %q, error=%v output=%q", want, err, output.String())
		}
	}
	if strings.Contains(err.Error(), "signal: killed") {
		t.Fatalf("expected context-killed selector query to use cleanup diagnostic, got %v", err)
	}
	if executeCalls != 0 {
		t.Fatalf("uncertain cleanup submitted %d replacement workloads", executeCalls)
	}
}

func hashString(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestResumeDeletesFailedWorkloadBeforeWaitingForHotVolumeCapacity(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	withRunRoutingCWD(t, root)
	configureRunRoutingProfile(t)
	writeRunRoutingFile(t, filepath.Join(root, "alpha", "resume.sh"), "#!/bin/sh\necho resume\n")
	config := filepath.Join(root, "alpha", "experiments", "resume-hot.yaml")
	writeRunRoutingFile(t, config, `name: resume-job
engine: job
entrypoint: ../resume.sh
compute:
  gpus: 0
runtime:
  image: busybox:1.36
policy:
  profile: test-routing
  workspace: sample
`)
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace:   "sample",
		ContextName: "catalog-context",
		Namespace:   "catalog-namespace",
	}}
	currentWorkspace := readyWorkspace()
	currentWorkspace.Spec.Queue = "jobqueue"
	currentWorkspace.Spec.Target.Namespace = "catalog-namespace"
	currentWorkspace.Spec.Defaults.OutputRoot = "/data/workspaces/sample"
	currentWorkspace.Status.Target.ResolvedNamespace = "catalog-namespace"
	currentWorkspace.Status.Queue.LocalQueue = "tau-ws-sample"
	currentWorkspace.Status.Queue.ClusterQueue = "legacy-cq"
	resolvedProfile := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 0, 1, 11)
	resolvedProfile.Name = "test-routing"
	resolvedProfile.Applicability.Namespaces = []string{"catalog-namespace"}
	resolvedProfile.Applicability.Teams = nil
	resolvedProfile.Applicability.Lanes = nil
	resolvedProfile.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace: "catalog-namespace", Name: "jobqueue", ClusterQueue: "legacy-cq",
	}}
	var calls []string
	profileCalls := 0
	command := newResumeTestCommand(
		func(*cobra.Command) runConnectionEnsurer { return ensurer },
		resumeCommandHooks{
			fetchStatus: func(_ context.Context, _, _, name string) (status.Snapshot, error) {
				snapshot := failedJobSnapshot(name)
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				return snapshot, nil
			},
			fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
				return currentWorkspace, nil
			},
			resolveProfile: func(ctx context.Context, options unresolvedRunOptions) (unresolvedRunOptions, error) {
				profileCalls++
				if !options.deferHotVolumeCapacity {
					t.Fatalf("profile call %d did not defer hot-volume capacity", profileCalls)
				}
				resolved, err := selectRunWorkloadProfile(ctx, options, testRunProviderForResolved(t, 11, resolvedProfile))
				if err != nil {
					return resolved, err
				}
				deferred := profileCalls < 3
				calls = append(calls, fmt.Sprintf("profile(deferred=%t)", deferred))
				selected := *resolved.selectedWorkloadProfile
				selected.Selection.HotVolumeCapacityDeferred = deferred
				resolved.selectedWorkloadProfile = &selected
				return resolved, nil
			},
			validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				calls = append(calls, "validate")
				return nil
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				calls = append(calls, "delete")
				return nil
			},
			executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
				job := resolvedJobRequestForTest(target)
				if job == nil || job.Options.selectedWorkloadProfile == nil ||
					job.Options.selectedWorkloadProfile.Selection.HotVolumeCapacityDeferred {
					t.Fatalf("replacement target was submitted with deferred capacity: %#v", target)
				}
				calls = append(calls, "execute")
				return nil
			},
		},
	)
	command.SetArgs([]string{"resume", "resume-job", "--project", "alpha", "--config", config})
	if err := command.Execute(); err != nil {
		t.Fatalf("resume: %v", err)
	}
	want := "profile(deferred=true) validate delete profile(deferred=true) profile(deferred=false) execute"
	if got := strings.Join(calls, " "); got != want {
		t.Fatalf("resume calls = %q, want %q", got, want)
	}
}
