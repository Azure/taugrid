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

	"github.com/Azure/taugrid/cli/internal/projectcatalog"
	"github.com/Azure/taugrid/cli/internal/resume"
	"github.com/Azure/taugrid/cli/internal/storage"
	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/cli/internal/workspaceconnection"
	"github.com/Azure/taugrid/core/experiment"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/status"
	"github.com/Azure/taugrid/core/workloadmeta"
	"gopkg.in/yaml.v3"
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

func TestResumeReusesRecordedOutputDirectoryForGeneratedName(t *testing.T) {
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	withRunRoutingCWD(t, root)
	configureRunRoutingProfile(t)
	script := filepath.Join(root, "train.py")
	writeRunRoutingFile(t, script, "print('resume')\n")
	config := filepath.Join(root, "tau.yaml")
	writeRunRoutingFile(t, config, `name: puffer5-breakout-
engine: job
entrypoint: train.py
compute:
  gpus: 1
runtime:
  image: python:3.12
storage:
  data_pvc: workspace-data
profiler:
  mode: nsys
policy:
  profile: test-routing
  workspace: sample
`)
	recordedOutput := "/data/workspaces/sample/puffer5-breakout-a1b2c3/20261214t153045z-0123456789abcdef01234567"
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
	resolvedProfile := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, 11)
	resolvedProfile.Name = "test-routing"
	resolvedProfile.Applicability.Namespaces = []string{"catalog-namespace"}
	resolvedProfile.Applicability.Teams = nil
	resolvedProfile.Applicability.Lanes = nil
	resolvedProfile.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace: "catalog-namespace", Name: "jobqueue", ClusterQueue: "legacy-cq",
	}}

	var resumedJob *runJobRequest
	command := newResumeTestCommand(
		func(*cobra.Command) runConnectionEnsurer { return ensurer },
		resumeCommandHooks{
			fetchStatus: func(_ context.Context, _, _, name string) (status.Snapshot, error) {
				snapshot := failedJobSnapshot(name)
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				snapshot.Annotations = map[string]string{
					workloadmeta.AnnotationResultPath: recordedOutput,
					workloadmeta.AnnotationResultPVC:  "workspace-data",
				}
				return snapshot, nil
			},
			fetchWorkspace: func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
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
				job := resolvedJobRequestForTest(target)
				if job == nil || job.Options.output != recordedOutput {
					t.Fatalf("preflight target output = %#v, want %q", target, recordedOutput)
				}
				return nil
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				return nil
			},
			executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
				resumedJob = resolvedJobRequestForTest(target)
				return nil
			},
		},
	)
	command.SetArgs([]string{"resume", "puffer5-breakout-a1b2c3", "--config", config})
	if err := command.Execute(); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if resumedJob == nil {
		t.Fatal("resume did not execute a Job target")
	}
	if resumedJob.Name != "puffer5-breakout-a1b2c3" {
		t.Fatalf("resumed Job name = %q, want puffer5-breakout-a1b2c3", resumedJob.Name)
	}
	if resumedJob.Options.output != recordedOutput {
		t.Fatalf("resumed Job output = %q, want %q", resumedJob.Options.output, recordedOutput)
	}
	dryRunJob := *resumedJob
	dryRunJob.Options.dryRun = "client"
	var rendered, stderr bytes.Buffer
	if err := executeRunJob(t.Context(), &rendered, &stderr, &dryRunJob, "tau run resume puffer5-breakout-a1b2c3 --config tau.yaml"); err != nil {
		t.Fatalf("render resumed Job: %v", err)
	}
	var obj map[string]any
	if err := yaml.Unmarshal(rendered.Bytes(), &obj); err != nil {
		t.Fatalf("decode rendered resumed manifest: %v", err)
	}
	annotations := obj["metadata"].(map[string]any)["annotations"].(map[string]any)
	if annotations[workloadmeta.AnnotationResultPath] != recordedOutput {
		t.Fatalf("resumed result-path = %v, want %q", annotations[workloadmeta.AnnotationResultPath], recordedOutput)
	}
	if annotations[workloadmeta.AnnotationProfilerPath] != recordedOutput+"/profile" {
		t.Fatalf("resumed profiler-path = %v, want %q", annotations[workloadmeta.AnnotationProfilerPath], recordedOutput+"/profile")
	}
	env := renderedManifestContainerEnvForTest(t, obj)
	if env["TAU_OUTPUT_DIR"] != recordedOutput {
		t.Fatalf("TAU_OUTPUT_DIR = %q, want %q", env["TAU_OUTPUT_DIR"], recordedOutput)
	}
	if env["TAU_PROFILE_OUT_DIR"] != recordedOutput+"/profile" {
		t.Fatalf("TAU_PROFILE_OUT_DIR = %q, want %q", env["TAU_PROFILE_OUT_DIR"], recordedOutput+"/profile")
	}
	if env["TAU_PROFILE_OUT"] != recordedOutput+"/profile/rank-0.nsys-rep" {
		t.Fatalf("TAU_PROFILE_OUT = %q, want %q", env["TAU_PROFILE_OUT"], recordedOutput+"/profile/rank-0.nsys-rep")
	}
}

func TestResumeReusesRecordedOutputDirectoryWithoutWorkspace(t *testing.T) {
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	withRunRoutingCWD(t, root)
	configureRunRoutingProfile(t)
	script := filepath.Join(root, "train.py")
	writeRunRoutingFile(t, script, "print('resume')\n")
	config := filepath.Join(root, "tau.yaml")
	writeRunRoutingFile(t, config, `name: puffer5-breakout-
engine: job
entrypoint: train.py
compute:
  gpus: 0
runtime:
  image: python:3.12
storage:
  data_pvc: workspace-data
policy:
  profile: test-routing
`)
	recordedOutput := "/data/checkpoints/workflows/puffer5-breakout-a1b2c3/20261214t153045z-0123456789abcdef01234567"
	var gotOutput string
	command := newResumeTestCommand(
		func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
		resumeCommandHooks{
			fetchStatus: func(_ context.Context, _, _, name string) (status.Snapshot, error) {
				snapshot := failedJobSnapshot(name)
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				snapshot.Annotations = map[string]string{
					workloadmeta.AnnotationResultPath: recordedOutput,
					workloadmeta.AnnotationResultPVC:  "workspace-data",
				}
				return snapshot, nil
			},
			validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				return nil
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				return nil
			},
			executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
				job := resolvedJobRequestForTest(target)
				if job == nil {
					t.Fatalf("expected job target, got %#v", target)
				}
				gotOutput = job.Options.output
				return nil
			},
		},
	)
	command.SetArgs([]string{"resume", "puffer5-breakout-a1b2c3", "--config", config, "-n", "research"})
	if err := command.Execute(); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if gotOutput != recordedOutput {
		t.Fatalf("resumed output without workspace = %q, want %q", gotOutput, recordedOutput)
	}
}

func TestResumePreservesExplicitStorageOutputOverRecordedResultPath(t *testing.T) {
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	withRunRoutingCWD(t, root)
	configureRunRoutingProfile(t)
	script := filepath.Join(root, "train.py")
	writeRunRoutingFile(t, script, "print('resume')\n")
	config := filepath.Join(root, "tau.yaml")
	writeRunRoutingFile(t, config, `name: puffer5-breakout-
engine: job
entrypoint: train.py
compute:
  gpus: 0
runtime:
  image: python:3.12
storage:
  data_pvc: workspace-data
  output: /data/explicit-resume-output
policy:
  profile: test-routing
`)
	var gotOutput string
	command := newResumeTestCommand(
		func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
		resumeCommandHooks{
			fetchStatus: func(_ context.Context, _, _, name string) (status.Snapshot, error) {
				snapshot := failedJobSnapshot(name)
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				snapshot.Annotations = map[string]string{
					workloadmeta.AnnotationResultPath: "/data/checkpoints/workflows/puffer5-breakout-a1b2c3/20261214t153045z-0123456789abcdef01234567",
					workloadmeta.AnnotationResultPVC:  "workspace-data",
				}
				return snapshot, nil
			},
			validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				return nil
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				return nil
			},
			executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
				job := resolvedJobRequestForTest(target)
				if job == nil {
					t.Fatalf("expected job target, got %#v", target)
				}
				gotOutput = job.Options.output
				return nil
			},
		},
	)
	command.SetArgs([]string{"resume", "puffer5-breakout-a1b2c3", "--config", config, "-n", "research"})
	if err := command.Execute(); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if gotOutput != "/data/explicit-resume-output" {
		t.Fatalf("explicit resumed output = %q, want /data/explicit-resume-output", gotOutput)
	}
}

func TestValidateMetricsResumeStateLocationChecksVolumesBackingPVC(t *testing.T) {
	snapshot := status.Snapshot{Annotations: map[string]string{
		workloadmeta.AnnotationMetricsSession: "session-from-failed-job",
		experiment.AnnotationResultPath:       "/data/runs/original",
		experiment.AnnotationResultPVC:        "original-pvc",
	}}

	newOptions := func(output string, volumes, mounts []string) runDispatchOptions {
		options := defaultRunDispatchOptions()
		options.engine = "job"
		options.output = output
		options.volumeSpecs = volumes
		options.mountSpecs = mounts
		options.metricsOffloadEnabled = true
		return options
	}

	t.Run("different PVC via storage.volumes and mounts rejected", func(t *testing.T) {
		options := newOptions("/data/runs/original", []string{"results=pvc:different-pvc"}, []string{"results:/data"})
		err := validateMetricsResumeStateLocation(snapshot, options, "resume-job")
		if err == nil || !strings.Contains(err.Error(), "cannot change the output PVC") {
			t.Fatalf("error = %v, want output PVC drift error", err)
		}
	})

	t.Run("different PVC via single storage.volumes default /data mount rejected", func(t *testing.T) {
		options := newOptions("/data/runs/original", []string{"results=pvc:different-pvc"}, nil)
		err := validateMetricsResumeStateLocation(snapshot, options, "resume-job")
		if err == nil || !strings.Contains(err.Error(), "cannot change the output PVC") {
			t.Fatalf("error = %v, want output PVC drift error", err)
		}
	})

	t.Run("different PVC via nested mount over original PVC rejected", func(t *testing.T) {
		options := newOptions(
			"/data/runs/original",
			[]string{"base=pvc:original-pvc", "nested=pvc:different-pvc"},
			[]string{"base:/data", "nested:/data/runs"},
		)
		err := validateMetricsResumeStateLocation(snapshot, options, "resume-job")
		if err == nil || !strings.Contains(err.Error(), "cannot change the output PVC") {
			t.Fatalf("error = %v, want output PVC drift error", err)
		}
	})

	t.Run("volume mounted away from restored output path rejected", func(t *testing.T) {
		options := newOptions("/data/runs/original", []string{"results=pvc:original-pvc"}, []string{"results:/mnt/other"})
		err := validateMetricsResumeStateLocation(snapshot, options, "resume-job")
		if err == nil || !strings.Contains(err.Error(), "not under any mounted PVC path") {
			t.Fatalf("error = %v, want mounted PVC path error", err)
		}
	})

	t.Run("missing PVC when previous result PVC recorded rejected", func(t *testing.T) {
		options := newOptions("", nil, nil)
		err := validateMetricsResumeStateLocation(snapshot, options, "resume-job")
		if err == nil || !strings.Contains(err.Error(), "remain backed by PVC") {
			t.Fatalf("error = %v, want missing backing PVC error", err)
		}
	})

	t.Run("same PVC via storage.volumes and mounts accepted", func(t *testing.T) {
		options := newOptions("/data/runs/original", []string{"results=pvc:original-pvc"}, []string{"results:/data"})
		if err := validateMetricsResumeStateLocation(snapshot, options, "resume-job"); err != nil {
			t.Fatalf("matching volume PVC rejected: %v", err)
		}
	})
}

func TestResumeMetricsJobWithVolumesDifferentPVCFailsBeforeDelete(t *testing.T) {
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	withRunRoutingCWD(t, root)
	configureRunRoutingProfile(t)
	script := filepath.Join(root, "train.py")
	writeRunRoutingFile(t, script, "print('resume')\n")
	config := filepath.Join(root, "tau.yaml")
	writeRunRoutingFile(t, config, `name: puffer5-breakout-
engine: job
entrypoint: train.py
compute:
  gpus: 0
runtime:
  image: python:3.12
storage:
  volumes:
    - results=pvc:replacement-pvc
  mounts:
    - results:/data
experiment:
  project: sample
  name: exp-1
metrics:
  history:
    - metrics.jsonl
  offload:
    enabled: true
policy:
  profile: test-routing
`)
	recordedOutput := "/data/workspaces/sample/puffer5-breakout-a1b2c3/20261214t153045z-0123456789abcdef01234567"
	validateCalls := 0
	deleteCalls := 0
	executeCalls := 0
	command := newResumeTestCommand(
		func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
		resumeCommandHooks{
			fetchStatus: func(_ context.Context, _, _, name string) (status.Snapshot, error) {
				snapshot := failedJobSnapshot(name)
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				snapshot.Annotations = map[string]string{
					workloadmeta.AnnotationMetricsSession: "session-from-failed-job",
					workloadmeta.AnnotationResultPath:     recordedOutput,
					workloadmeta.AnnotationResultPVC:      "original-pvc",
				}
				return snapshot, nil
			},
			validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				validateCalls++
				return nil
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
	command.SetArgs([]string{"resume", "puffer5-breakout-a1b2c3", "--config", config, "-n", "research"})
	err := command.Execute()
	if err == nil || !strings.Contains(err.Error(), `cannot change the output PVC from "original-pvc" to "replacement-pvc"`) {
		t.Fatalf("resume error = %v, want output PVC drift error", err)
	}
	if validateCalls != 0 || deleteCalls != 0 || executeCalls != 0 {
		t.Fatalf("calls validate=%d delete=%d execute=%d, want all 0", validateCalls, deleteCalls, executeCalls)
	}
}

func TestResumeRejectsAmbiguousJobAndRayJobBeforeCleanup(t *testing.T) {
	t.Run("preflight rejects canonical and legacy RayJob flags alongside Job", func(t *testing.T) {
		for _, tt := range []struct {
			name string
			snap status.Snapshot
		}{
			{
				name: "canonical RayJob.Found",
				snap: status.Snapshot{
					Name:      "shared-run",
					Namespace: "research",
					JobFound:  true,
					RayJob:    status.RayJob{Found: true, JobDeploymentStatus: "Failed"},
				},
			},
			{
				name: "legacy RayJobFound",
				snap: status.Snapshot{
					Name:        "shared-run",
					Namespace:   "research",
					JobFound:    true,
					RayJobFound: true,
				},
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				_, err := resumePreflight(tt.snap, "shared-run", "", "", false)
				if err == nil || !strings.Contains(err.Error(), "both Job and RayJob exist") {
					t.Fatalf("resumePreflight error = %v, want ambiguous Job/RayJob error", err)
				}
			})
		}
	})

	t.Run("command rejects before validation or deletion when Job annotations shadow RayJob", func(t *testing.T) {
		root := t.TempDir()
		initRunRoutingRepo(t, root)
		withRunRoutingCWD(t, root)
		configureRunRoutingProfile(t)
		script := filepath.Join(root, "train.py")
		writeRunRoutingFile(t, script, "print('resume ray')\n")
		config := filepath.Join(root, "tau.yaml")
		writeRunRoutingFile(t, config, `name: puffer5-breakout-
engine: rayjob
entrypoint: train.py
compute:
  workers: 1
  gpus_per_worker: 0
runtime:
  image: python:3.12
storage:
  data_pvc: shared-pvc
policy:
  profile: test-routing
`)
		validateCalls := 0
		deleteCalls := 0
		executeCalls := 0
		command := newResumeTestCommand(
			func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
			resumeCommandHooks{
				fetchStatus: func(_ context.Context, _, _, name string) (status.Snapshot, error) {
					snapshot := failedJobSnapshot(name)
					snapshot.Namespace = "research"
					snapshot.Events = []status.Event{{Reason: "Evicted"}}
					snapshot.RayJob = status.RayJob{
						Found:               true,
						Name:                name,
						UID:                 "rayjob-uid-1",
						JobDeploymentStatus: "Failed",
					}
					snapshot.RayJobFound = true
					snapshot.Annotations = map[string]string{
						workloadmeta.AnnotationResultPath: "/data/checkpoints/workflows/" + name + "/20261214t153045z-jobdir",
						workloadmeta.AnnotationResultPVC:  "shared-pvc",
					}
					return snapshot, nil
				},
				validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
					validateCalls++
					return nil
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
		command.SetArgs([]string{"resume", "puffer5-breakout-a1b2c3", "--config", config, "-n", "research"})
		err := command.Execute()
		if err == nil || !strings.Contains(err.Error(), "both Job and RayJob exist") {
			t.Fatalf("resume error = %v, want ambiguous Job/RayJob error", err)
		}
		if validateCalls != 0 || deleteCalls != 0 || executeCalls != 0 {
			t.Fatalf("calls validate=%d delete=%d execute=%d, want all 0", validateCalls, deleteCalls, executeCalls)
		}
	})
}

func TestResumeReusesRecordedOutputDirectoryForRayJob(t *testing.T) {
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	withRunRoutingCWD(t, root)
	configureRunRoutingProfile(t)
	script := filepath.Join(root, "train.py")
	writeRunRoutingFile(t, script, "print('resume ray')\n")
	config := filepath.Join(root, "tau.yaml")
	writeRunRoutingFile(t, config, `name: puffer5-breakout-
engine: rayjob
entrypoint: train.py
compute:
  workers: 1
  gpus_per_worker: 0
runtime:
  image: python:3.12
storage:
  data_pvc: workspace-data
policy:
  profile: test-routing
`)
	recordedOutput := "/data/puffer5-breakout-a1b2c3/20261214t153045z-0123456789abcdef01234567"
	var gotOutput string
	command := newResumeTestCommand(
		func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
		resumeCommandHooks{
			fetchStatus: func(_ context.Context, _, _, name string) (status.Snapshot, error) {
				return status.Snapshot{
					Name:      name,
					Namespace: "research",
					RayJob: status.RayJob{
						Found:               true,
						Name:                name,
						UID:                 "rayjob-uid-1",
						JobDeploymentStatus: "Failed",
					},
					RayJobFound: true,
					Events:      []status.Event{{Reason: "Evicted"}},
					Annotations: map[string]string{
						workloadmeta.AnnotationResultPath: recordedOutput,
						workloadmeta.AnnotationResultPVC:  "workspace-data",
					},
				}, nil
			},
			validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				return nil
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				return nil
			},
			executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
				rayJob := resolvedRayJobRequestForTest(target)
				if rayJob == nil {
					t.Fatalf("expected rayjob target, got %#v", target)
				}
				gotOutput = rayJob.Options.output
				return nil
			},
		},
	)
	command.SetArgs([]string{"resume", "puffer5-breakout-a1b2c3", "--config", config, "-n", "research"})
	if err := command.Execute(); err != nil {
		t.Fatalf("resume rayjob: %v", err)
	}
	if gotOutput != recordedOutput {
		t.Fatalf("resumed rayjob output = %q, want %q", gotOutput, recordedOutput)
	}
}

func TestValidateMetricsResumeStateLocationChecksClaimRelativePath(t *testing.T) {
	newOptions := func(output string, volumes, mounts []string) runDispatchOptions {
		options := defaultRunDispatchOptions()
		options.engine = "job"
		options.output = output
		options.volumeSpecs = volumes
		options.mountSpecs = mounts
		options.metricsOffloadEnabled = true
		return options
	}

	t.Run("moving same PVC from /data to /data/runs rejected", func(t *testing.T) {
		snapshot := status.Snapshot{Annotations: map[string]string{
			workloadmeta.AnnotationMetricsSession: "session-from-failed-job",
			experiment.AnnotationResultPath:       "/data/runs/exp",
			experiment.AnnotationResultPVC:        "original-pvc",
			experiment.AnnotationStorageMounts:    `[{"source":"pvc","path":"/data","source_ref":"original-pvc"}]`,
		}}
		options := newOptions("/data/runs/exp", []string{"results=pvc:original-pvc"}, []string{"results:/data/runs"})
		err := validateMetricsResumeStateLocation(snapshot, options, "exp")
		if err == nil || !strings.Contains(err.Error(), `from "runs/exp" (mount "/data") to "exp" (mount "/data/runs")`) {
			t.Fatalf("error = %v, want claim-relative path drift error", err)
		}
	})

	t.Run("moving same PVC from /data/runs to /data rejected", func(t *testing.T) {
		snapshot := status.Snapshot{Annotations: map[string]string{
			workloadmeta.AnnotationMetricsSession: "session-from-failed-job",
			experiment.AnnotationResultPath:       "/data/runs/exp",
			experiment.AnnotationResultPVC:        "original-pvc",
			experiment.AnnotationStorageMounts:    `[{"source":"pvc","path":"/data/runs","source_ref":"original-pvc"}]`,
		}}
		options := newOptions("/data/runs/exp", []string{"results=pvc:original-pvc"}, []string{"results:/data"})
		err := validateMetricsResumeStateLocation(snapshot, options, "exp")
		if err == nil || !strings.Contains(err.Error(), `from "exp" (mount "/data/runs") to "runs/exp" (mount "/data")`) {
			t.Fatalf("error = %v, want claim-relative path drift error", err)
		}
	})

	t.Run("unchanged same PVC at /data/runs accepted", func(t *testing.T) {
		snapshot := status.Snapshot{Annotations: map[string]string{
			workloadmeta.AnnotationMetricsSession: "session-from-failed-job",
			experiment.AnnotationResultPath:       "/data/runs/exp",
			experiment.AnnotationResultPVC:        "original-pvc",
			experiment.AnnotationStorageMounts:    `[{"source":"pvc","path":"/data/runs","source_ref":"original-pvc"}]`,
		}}
		options := newOptions("/data/runs/exp", []string{"results=pvc:original-pvc"}, []string{"results:/data/runs"})
		if err := validateMetricsResumeStateLocation(snapshot, options, "exp"); err != nil {
			t.Fatalf("unchanged mount rejected: %v", err)
		}
	})

	t.Run("moving same PVC without recorded storage mounts falls back to /data", func(t *testing.T) {
		snapshot := status.Snapshot{Annotations: map[string]string{
			workloadmeta.AnnotationMetricsSession: "session-from-failed-job",
			experiment.AnnotationResultPath:       "/data/runs/exp",
			experiment.AnnotationResultPVC:        "original-pvc",
		}}
		options := newOptions("/data/runs/exp", []string{"results=pvc:original-pvc"}, []string{"results:/data/runs"})
		err := validateMetricsResumeStateLocation(snapshot, options, "exp")
		if err == nil || !strings.Contains(err.Error(), `from "runs/exp" (mount "/data") to "exp" (mount "/data/runs")`) {
			t.Fatalf("error = %v, want claim-relative path drift error", err)
		}
	})
}

func TestResumeMetricsJobMovingSamePVCMountFailsBeforeDelete(t *testing.T) {
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	withRunRoutingCWD(t, root)
	configureRunRoutingProfile(t)
	script := filepath.Join(root, "train.py")
	writeRunRoutingFile(t, script, "print('resume')\n")
	config := filepath.Join(root, "tau.yaml")
	writeRunRoutingFile(t, config, `name: exp
engine: job
entrypoint: train.py
compute:
  gpus: 0
runtime:
  image: python:3.12
storage:
  volumes:
    - results=pvc:original-pvc
  mounts:
    - results:/data/runs
experiment:
  project: sample
  name: exp-1
metrics:
  history:
    - metrics.jsonl
  offload:
    enabled: true
policy:
  profile: test-routing
`)
	validateCalls := 0
	deleteCalls := 0
	executeCalls := 0
	command := newResumeTestCommand(
		func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
		resumeCommandHooks{
			fetchStatus: func(_ context.Context, _, _, name string) (status.Snapshot, error) {
				snapshot := failedJobSnapshot(name)
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				snapshot.Annotations = map[string]string{
					workloadmeta.AnnotationMetricsSession: "session-from-failed-job",
					workloadmeta.AnnotationResultPath:     "/data/runs/exp",
					workloadmeta.AnnotationResultPVC:      "original-pvc",
					workloadmeta.AnnotationStorageMounts:  `[{"source":"pvc","path":"/data","source_ref":"original-pvc"}]`,
				}
				return snapshot, nil
			},
			validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				validateCalls++
				return nil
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
	command.SetArgs([]string{"resume", "exp", "--config", config, "-n", "research"})
	err := command.Execute()
	if err == nil || !strings.Contains(err.Error(), `from "runs/exp" (mount "/data") to "exp" (mount "/data/runs")`) {
		t.Fatalf("resume error = %v, want claim-relative path drift error", err)
	}
	if validateCalls != 0 || deleteCalls != 0 || executeCalls != 0 {
		t.Fatalf("calls validate=%d delete=%d execute=%d, want all 0", validateCalls, deleteCalls, executeCalls)
	}
}

func TestResumeMetricsJobNamedRunsWithNestedMountsAcceptsUnchangedConfig(t *testing.T) {
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	withRunRoutingCWD(t, root)
	configureRunRoutingProfile(t)
	script := filepath.Join(root, "train.py")
	writeRunRoutingFile(t, script, "print('resume')\n")
	config := filepath.Join(root, "tau.yaml")
	writeRunRoutingFile(t, config, `name: runs
engine: job
entrypoint: train.py
compute:
  gpus: 0
runtime:
  image: python:3.12
storage:
  volumes:
    - outer=pvc:outer-pvc
    - inner=pvc:inner-pvc
  mounts:
    - outer:/data
    - inner:/data/runs
experiment:
  project: sample
  name: exp-1
metrics:
  history:
    - metrics.jsonl
  offload:
    enabled: true
policy:
  profile: test-routing
`)

	// Verify initial default output resolution records inner-pvc for /data/runs.
	initialOpts, _, err := loadRunConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	pvcMount, volumes, mounts, err := resolveRunJobStorage(resolveRunJobOptions(initialOpts))
	if err != nil {
		t.Fatal(err)
	}
	initialAnn, initialOut, initialWritable, err := buildRunJobOutputAnnotations("runs", initialOpts.output, pvcMount, volumes, mounts)
	if err != nil {
		t.Fatal(err)
	}
	if !initialWritable || initialOut != "/data/runs" || initialAnn[workloadmeta.AnnotationResultPVC] != "inner-pvc" {
		t.Fatalf("initial output = %q pvc=%q writable=%v, want /data/runs inner-pvc true", initialOut, initialAnn[workloadmeta.AnnotationResultPVC], initialWritable)
	}

	executeCalls := 0
	command := newResumeTestCommand(
		func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
		resumeCommandHooks{
			fetchStatus: func(_ context.Context, _, _, name string) (status.Snapshot, error) {
				snapshot := failedJobSnapshot(name)
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				snapshot.Annotations = map[string]string{
					workloadmeta.AnnotationMetricsSession: "session-from-failed-job",
					workloadmeta.AnnotationResultPath:     initialOut,
					workloadmeta.AnnotationResultPVC:      initialAnn[workloadmeta.AnnotationResultPVC],
					workloadmeta.AnnotationStorageMounts:  `[{"source":"pvc","path":"/data","source_ref":"outer-pvc"},{"source":"pvc","path":"/data/runs","source_ref":"inner-pvc"}]`,
				}
				return snapshot, nil
			},
			validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				return nil
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				return nil
			},
			executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
				executeCalls++
				job := resolvedJobRequestForTest(target)
				if job == nil || job.Options.output != "/data/runs" {
					t.Fatalf("unexpected resumed job target: %#v", target)
				}
				return nil
			},
		},
	)
	command.SetArgs([]string{"resume", "runs", "--config", config, "-n", "research"})
	if err := command.Execute(); err != nil {
		t.Fatalf("resume unchanged nested-mount Job failed: %v", err)
	}
	if executeCalls != 1 {
		t.Fatalf("executeCalls = %d, want 1", executeCalls)
	}
}

func TestResumeReusesRecordedCheckpointDirForJobAndRayJob(t *testing.T) {
	recordedRel := "puffer5-breakout-a1b2c3/20261216t080000z-0123456789abcdef01234567"
	recordedDir := "/data/checkpoints/finetunes/" + recordedRel

	for _, tc := range []struct {
		name       string
		engine     string
		configYAML string
		snapshot   func(name string) status.Snapshot
	}{
		{
			name:   "job",
			engine: "job",
			configYAML: `name: puffer5-breakout-
engine: job
entrypoint: train.py
compute:
  gpus: 0
runtime:
  image: python:3.12
storage:
  data_pvc: workspace-data
  checkpoint: last.safetensors
policy:
  profile: test-routing
`,
			snapshot: func(name string) status.Snapshot {
				snapshot := failedJobSnapshot(name)
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				snapshot.Annotations = map[string]string{
					workloadmeta.AnnotationResultPath:         "/data/checkpoints/workflows/" + recordedRel,
					workloadmeta.AnnotationResultPVC:          "workspace-data",
					workloadmeta.AnnotationCheckpointArtifact: "last.safetensors",
					workloadmeta.AnnotationCheckpointDir:      recordedDir,
				}
				return snapshot
			},
		},
		{
			name:   "rayjob",
			engine: "rayjob",
			configYAML: `name: puffer5-breakout-
engine: rayjob
entrypoint: train.py
compute:
  workers: 1
  gpus_per_worker: 0
runtime:
  image: python:3.12
storage:
  data_pvc: workspace-data
  checkpoint: last.safetensors
policy:
  profile: test-routing
`,
			snapshot: func(name string) status.Snapshot {
				return status.Snapshot{
					Name:      name,
					Namespace: "research",
					RayJob: status.RayJob{
						Found:               true,
						Name:                name,
						UID:                 "rayjob-uid-1",
						JobDeploymentStatus: "Failed",
					},
					RayJobFound: true,
					Events:      []status.Event{{Reason: "Evicted"}},
					Annotations: map[string]string{
						workloadmeta.AnnotationResultPath:         "/data/" + recordedRel,
						workloadmeta.AnnotationResultPVC:          "workspace-data",
						workloadmeta.AnnotationCheckpointArtifact: "last.safetensors",
						workloadmeta.AnnotationCheckpointDir:      recordedDir,
					},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			initRunRoutingRepo(t, root)
			withRunRoutingCWD(t, root)
			configureRunRoutingProfile(t)
			script := filepath.Join(root, "train.py")
			writeRunRoutingFile(t, script, "print('resume')\n")
			config := filepath.Join(root, "tau.yaml")
			writeRunRoutingFile(t, config, tc.configYAML)

			var gotRunDir string
			var gotEnv []string
			command := newResumeTestCommand(
				func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
				resumeCommandHooks{
					fetchStatus: func(_ context.Context, _, _, name string) (status.Snapshot, error) {
						return tc.snapshot(name), nil
					},
					validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
						return nil
					},
					deleteOld: func(context.Context, string, string, string, io.Writer) error {
						return nil
					},
					executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
						if tc.engine == "job" {
							job := resolvedJobRequestForTest(target)
							if job == nil {
								t.Fatalf("expected job target, got %#v", target)
							}
							gotRunDir = job.Options.checkpointRunDir
							gotEnv = job.Options.env
						} else {
							rj := resolvedRayJobRequestForTest(target)
							if rj == nil {
								t.Fatalf("expected rayjob target, got %#v", target)
							}
							gotRunDir = rj.Options.checkpointRunDir
							gotEnv = rj.Options.env
						}
						return nil
					},
				},
			)
			command.SetArgs([]string{"resume", "puffer5-breakout-a1b2c3", "--config", config, "-n", "research"})
			if err := command.Execute(); err != nil {
				t.Fatalf("resume %s: %v", tc.engine, err)
			}
			if gotRunDir != recordedRel {
				t.Fatalf("resumed %s checkpointRunDir = %q, want %q", tc.engine, gotRunDir, recordedRel)
			}
			wantResumeEnv := "TAU_RESUME_FROM=" + recordedDir
			found := false
			for _, kv := range gotEnv {
				if kv == wantResumeEnv {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("resumed %s env = %v, want %q", tc.engine, gotEnv, wantResumeEnv)
			}
		})
	}
}

func TestValidateMetricsResumeStateLocationChecksCollectorOutMount(t *testing.T) {
	t.Setenv("TAU_METRICS_OFFLOAD_OUT", "")
	snapshot := status.Snapshot{Annotations: map[string]string{
		workloadmeta.AnnotationMetricsSession: "session-from-failed-job",
		experiment.AnnotationResultPath:       "/data/runs/exp",
		experiment.AnnotationResultPVC:        "original-pvc",
		experiment.AnnotationStorageMounts:    `[{"source":"pvc","path":"/data","source_ref":"original-pvc"}]`,
	}}
	newOptions := func(volumes, mounts []string) runDispatchOptions {
		options := defaultRunDispatchOptions()
		options.engine = "job"
		options.output = "/data/runs/exp"
		options.volumeSpecs = volumes
		options.mountSpecs = mounts
		options.metricsOffloadEnabled = true
		return options
	}

	t.Run("adding different PVC at <output>/.tau rejected", func(t *testing.T) {
		options := newOptions(
			[]string{"base=pvc:original-pvc", "spool=pvc:other-pvc"},
			[]string{"base:/data", "spool:/data/runs/exp/.tau"},
		)
		err := validateMetricsResumeStateLocation(snapshot, options, "exp")
		if err == nil || !strings.Contains(err.Error(), `cannot change the metrics collector --out PVC from "original-pvc" to "other-pvc"`) {
			t.Fatalf("error = %v, want collector --out PVC drift error", err)
		}
	})

	t.Run("mounting same PVC at <output>/.tau rejected for claim-relative drift", func(t *testing.T) {
		options := newOptions(
			[]string{"base=pvc:original-pvc", "spool=pvc:original-pvc"},
			[]string{"base:/data", "spool:/data/runs/exp/.tau"},
		)
		err := validateMetricsResumeStateLocation(snapshot, options, "exp")
		if err == nil || !strings.Contains(err.Error(), "cannot change the metrics collector --out path on PVC") {
			t.Fatalf("error = %v, want collector --out claim-relative drift error", err)
		}
	})

	t.Run("mounting read-only PVC at <output>/.tau rejected", func(t *testing.T) {
		options := newOptions(
			[]string{"base=pvc:original-pvc", "spool=pvc:original-pvc"},
			[]string{"base:/data", "spool:/data/runs/exp/.tau:ro"},
		)
		err := validateMetricsResumeStateLocation(snapshot, options, "exp")
		if err == nil || !strings.Contains(err.Error(), "to be writable") {
			t.Fatalf("error = %v, want read-only collector --out error", err)
		}
	})

	t.Run("explicit non-PVC metrics.offload.out accepted", func(t *testing.T) {
		options := newOptions(
			[]string{"base=pvc:original-pvc"},
			[]string{"base:/data"},
		)
		options.metricsOffloadOut = "/var/run/tau/metrics-offload"
		if err := validateMetricsResumeStateLocation(snapshot, options, "exp"); err != nil {
			t.Fatalf("non-PVC metrics.offload.out rejected: %v", err)
		}
	})

	t.Run("explicit PVC metrics.offload.out shadowed by new PVC rejected", func(t *testing.T) {
		options := newOptions(
			[]string{"base=pvc:original-pvc", "spool=pvc:other-pvc"},
			[]string{"base:/data", "spool:/data/spool"},
		)
		options.metricsOffloadOut = "/data/spool"
		err := validateMetricsResumeStateLocation(snapshot, options, "exp")
		if err == nil || !strings.Contains(err.Error(), `cannot change the metrics collector --out PVC from "original-pvc" to "other-pvc"`) {
			t.Fatalf("error = %v, want collector --out PVC drift error", err)
		}
	})
}

func TestResumeMetricsJobWithSpoolMountAtDotTauFailsBeforeDelete(t *testing.T) {
	t.Setenv("TAU_METRICS_OFFLOAD_OUT", "")
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	withRunRoutingCWD(t, root)
	configureRunRoutingProfile(t)
	script := filepath.Join(root, "train.py")
	writeRunRoutingFile(t, script, "print('resume')\n")
	config := filepath.Join(root, "tau.yaml")
	writeRunRoutingFile(t, config, `name: exp
engine: job
entrypoint: train.py
compute:
  gpus: 0
runtime:
  image: python:3.12
storage:
  volumes:
    - base=pvc:original-pvc
    - spool=pvc:spool-pvc
  mounts:
    - base:/data
    - spool:/data/runs/exp/.tau
experiment:
  project: sample
  name: exp-1
metrics:
  history:
    - metrics.jsonl
  offload:
    enabled: true
policy:
  profile: test-routing
`)
	validateCalls := 0
	deleteCalls := 0
	executeCalls := 0
	command := newResumeTestCommand(
		func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} },
		resumeCommandHooks{
			fetchStatus: func(_ context.Context, _, _, name string) (status.Snapshot, error) {
				snapshot := failedJobSnapshot(name)
				snapshot.Events = []status.Event{{Reason: "Evicted"}}
				snapshot.Annotations = map[string]string{
					workloadmeta.AnnotationMetricsSession: "session-from-failed-job",
					workloadmeta.AnnotationResultPath:     "/data/runs/exp",
					workloadmeta.AnnotationResultPVC:      "original-pvc",
					workloadmeta.AnnotationStorageMounts:  `[{"source":"pvc","path":"/data","source_ref":"original-pvc"}]`,
				}
				return snapshot, nil
			},
			validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				validateCalls++
				return nil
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
	command.SetArgs([]string{"resume", "exp", "--config", config, "-n", "research"})
	err := command.Execute()
	if err == nil || !strings.Contains(err.Error(), `cannot change the metrics collector --out PVC from "original-pvc" to "spool-pvc"`) {
		t.Fatalf("resume error = %v, want collector --out PVC drift error", err)
	}
	if validateCalls != 0 || deleteCalls != 0 || executeCalls != 0 {
		t.Fatalf("calls validate=%d delete=%d execute=%d, want all 0", validateCalls, deleteCalls, executeCalls)
	}
}

func TestResolveRunOutputForOptionsMatchesSubmissionEngineAndOutput(t *testing.T) {
	t.Run("implicit CPU RayJob (gpusPerWorker=0) matches resolveDirectRunEngine and RayJob default output", func(t *testing.T) {
		options := defaultRunDispatchOptions()
		options.gpusPerWorker = 0
		options.dataPVC = "workspace-data"
		options.metricsOffloadEnabled = true

		engine, err := resolveDirectRunEngine(options)
		if err != nil {
			t.Fatalf("resolveDirectRunEngine: %v", err)
		}
		if engine != directRunEngineRayJob {
			t.Fatalf("engine = %q, want rayjob", engine)
		}
		out, err := resolveRunOutputForOptions(options, "cpu-ray-run")
		if err != nil {
			t.Fatalf("resolveRunOutputForOptions: %v", err)
		}
		if out.location.path != "/data/cpu-ray-run" || out.location.pvc != "workspace-data" {
			t.Fatalf("resolved output = %+v, want /data/cpu-ray-run on workspace-data", out.location)
		}

		// Resume preflight accepts a snapshot recorded by that CPU RayJob without false Job-path drift.
		snapshot := status.Snapshot{Annotations: map[string]string{
			workloadmeta.AnnotationMetricsSession: "session-cpu-ray",
			experiment.AnnotationResultPath:       "/data/cpu-ray-run",
			experiment.AnnotationResultPVC:        "workspace-data",
			experiment.AnnotationStorageMounts:    `[{"source":"pvc","path":"/data","source_ref":"workspace-data"}]`,
		}}
		if err := validateMetricsResumeStateLocation(snapshot, options, "cpu-ray-run"); err != nil {
			t.Fatalf("validateMetricsResumeStateLocation rejected matching CPU RayJob: %v", err)
		}
	})

	t.Run("conflicting engine and workload_kind fails in resume preflight before delete", func(t *testing.T) {
		options := defaultRunDispatchOptions()
		options.engine = "job"
		options.workloadKind = "rayjob"
		options.dataPVC = "workspace-data"
		options.metricsOffloadEnabled = true
		snapshot := status.Snapshot{Annotations: map[string]string{
			workloadmeta.AnnotationMetricsSession: "session-conflict",
			experiment.AnnotationResultPath:       "/data/runs/exp",
			experiment.AnnotationResultPVC:        "workspace-data",
		}}
		err := validateMetricsResumeStateLocation(snapshot, options, "exp")
		if err == nil || !strings.Contains(err.Error(), "conflicts with workload_kind") {
			t.Fatalf("error = %v, want engine/workload_kind conflict error", err)
		}
	})
}
