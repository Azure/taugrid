// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Azure/taugrid/cli/internal/artifactindex"
	"github.com/Azure/taugrid/cli/internal/resume"
	"github.com/Azure/taugrid/cli/internal/storage"
	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/cli/internal/workspaceconnection"
	"github.com/Azure/taugrid/core/experiment"
	"github.com/Azure/taugrid/core/kube"
	"github.com/Azure/taugrid/core/status"
	"github.com/Azure/taugrid/core/workloadmeta"
)

func newRunResumeCmdWithConnectionFactory(connectionFactory runConnectionEnsurerFactory) *cobra.Command {
	return newRunResumeCmdWithDependencies(connectionFactory, resumeCommandHooks{})
}

func newRunResumeCmdWithDependencies(
	connectionFactory runConnectionEnsurerFactory,
	hooks resumeCommandHooks,
) *cobra.Command {
	var (
		configPath   string
		namespace    string
		kubeContext  string
		dryRun       string
		envOverrides []string
		from         string
		force        bool
	)
	cmd := &cobra.Command{
		Use:   "resume <name> --config tau.yaml",
		Short: "Resume a failed job from its last checkpoint",
		Long: `Resume a training job that failed due to preemption, OOM, eviction, or
other transient errors. The command inspects the failed workload, discovers
the durable checkpoint directory, injects TAU_RESUME_FROM into the pod
env, deletes the old workload, and re-submits with the same config.

The trainer reads TAU_RESUME_FROM at startup and loads the latest
checkpoint from that directory to continue training.

For MultiKueue jobs, tau deletes the manager-cluster Job/RayJob and waits for
the manager-side Workload finalizer proof before resubmitting. It never calls
worker clusters directly during resume.

Requirements:
  - The workload must exist and be in a failed state.
  - --config is required (the original config cannot be recovered from
    the cluster without a lockfile registry).
  - If the failure was OOM, --force is required (same config = same OOM
    unless you also change compute resources).`,
		Example: `  tau run resume lora-7b-001 --config tau.yaml -n ray
  tau run resume lora-7b-001 --config tau.yaml --from /data/checkpoints/custom
  tau run resume lora-7b-001 --config tau.yaml --force -n ray
  tau run resume lora-7b-001 --config tau.yaml --dry-run=client`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if _, err := parseRunEnvOverrides(envOverrides); err != nil {
				return err
			}
			if from != "" && !strings.HasPrefix(from, "/") {
				return fmt.Errorf("--from must be an absolute path (starts with /); got %q", from)
			}
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			projectName, err := cmd.Flags().GetString("project")
			if err != nil {
				return fmt.Errorf("read inherited --project flag: %w", err)
			}
			routing, restore, err := resolveResumeRoutingWithEnv(
				cmd,
				cwd,
				projectName,
				configPath,
				envOverrides,
				kubeContext,
				namespace,
				runContextExplicit(cmd),
				cmd.Flags().Changed("namespace"),
				connectionFactory(cmd),
			)
			if err != nil {
				return err
			}
			defer restore()
			return runResumeCommand(
				cmd,
				name,
				routing,
				from,
				dryRun,
				force,
				hooks,
			)
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "path to Tau experiment config (required)")
	_ = cmd.MarkFlagRequired("config")
	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", workloadNamespaceHelp)
	cmd.Flags().StringVar(&kubeContext, "context", defaultKubeContext(), kubeContextHelp())
	cmd.Flags().StringVar(&dryRun, "dry-run", "", "client|server (default: actually apply)")
	cmd.Flags().StringArrayVar(&envOverrides, "env", nil, "override or add a runtime.env KEY=VAL entry (repeatable; CLI wins over config)")
	cmd.Flags().StringVar(&from, "from", "", "checkpoint directory override (default: /data/checkpoints/finetunes/<name>)")
	cmd.Flags().BoolVar(&force, "force", false, "resume even after OOM (use with resource increases)")
	return cmd
}

type resumeRouting struct {
	ConfigPath    string
	ConfigName    string
	KubeContext   string
	Namespace     string
	TargetOptions unresolvedRunOptions
}

func resolveResumeRouting(
	cmd *cobra.Command,
	cwd, projectName, configPath, kubeContext, namespace string,
	contextExplicit, namespaceExplicit bool,
	ensurer runConnectionEnsurer,
) (resumeRouting, func(), error) {
	return resolveResumeRoutingWithEnv(
		cmd,
		cwd,
		projectName,
		configPath,
		nil,
		kubeContext,
		namespace,
		contextExplicit,
		namespaceExplicit,
		ensurer,
	)
}

func resolveResumeRoutingWithEnv(
	cmd *cobra.Command,
	cwd, projectName, configPath string,
	envOverrides []string,
	kubeContext, namespace string,
	contextExplicit, namespaceExplicit bool,
	ensurer runConnectionEnsurer,
) (resumeRouting, func(), error) {
	kubeContext = strings.TrimSpace(kubeContext)
	resolution, err := resolveRunRequest(cwd, projectName, configPath, "")
	if err != nil {
		return resumeRouting{}, nil, err
	}
	targetOptions, configName, err := loadRunConfigWithEnv(resolution.Input.ConfigPath, envOverrides)
	if err != nil {
		return resumeRouting{}, nil, err
	}
	if contextExplicit && kubeContext != "" {
		targetOptions.kubeContext = kubeContext
		targetOptions.kubeContextExplicit = true
	}
	if !resolution.Connection.Git {
		hasExplicitContext := contextExplicit && kubeContext != ""
		if !hasExplicitContext && !namespaceExplicit {
			return resumeRouting{}, nil, fmt.Errorf("lifecycle commands outside a Git repository require explicit --context or --namespace")
		}
		resolvedNamespace, err := requireWorkloadNamespace(namespace)
		if err != nil {
			return resumeRouting{}, nil, err
		}
		return resumeRouting{
			ConfigPath:    resolution.Input.ConfigPath,
			ConfigName:    configName,
			KubeContext:   kubeContext,
			Namespace:     resolvedNamespace,
			TargetOptions: targetOptions,
		}, func() {}, nil
	}
	resolvedOptions := targetOptions
	connection := workspaceconnection.ActiveConnection{}
	if resolution.Connection.Catalog {
		if resolution.Project != nil && strings.TrimSpace(resolution.Project.Workspace) != "" {
			if err := checkCatalogWorkspaceConflict(targetOptions, resolution.Connection, resolution.Connection.Discovery); err != nil {
				return resumeRouting{}, nil, err
			}
		}
		if resolvedOptions.workspace == "" {
			resolvedOptions.workspace = strings.TrimSpace(resolution.Connection.Workspace)
		}
		resolvedOptions, connection, err = applyAutomaticRunConnection(
			cmd.Context(),
			resolvedOptions,
			resolution.Connection,
			false,
			ensurer,
		)
		if err != nil {
			return resumeRouting{}, nil, err
		}
	} else if !targetOptions.kubeContextExplicit {
		connection, err = ensureRunConnection(cmd.Context(), ensurer, resolution.Connection)
		if err != nil {
			if !errors.Is(err, workspaceconnection.ErrDescriptorNotFound) {
				return resumeRouting{}, nil, err
			}
			connection = workspaceconnection.ActiveConnection{}
		}
		if connection.ContextName != "" {
			resolvedOptions.kubeContext = connection.ContextName
		}
	}
	resolvedContext := firstNonEmpty(resolvedOptions.kubeContext, kubeContext)
	resolvedNamespace := namespace
	restore, err := useKubeconfig(connection.KubeconfigPath)
	if err != nil {
		return resumeRouting{}, nil, err
	}
	if workspaceName := strings.TrimSpace(resolution.Connection.Workspace); workspaceName != "" {
		placement, placementErr := fetchReadyWorkspacePlacement(
			cmd,
			resolvedContext,
			systemNamespaceForConnection(cmd, connection),
			workspaceName,
			connectionForWorkspaceSelection(connection, workspaceName),
		)
		if placementErr != nil {
			restore()
			return resumeRouting{}, nil, placementErr
		}
		if explicitNamespace := strings.TrimSpace(namespace); namespaceExplicit &&
			explicitNamespace != "" &&
			explicitNamespace != placement.Namespace {
			restore()
			return resumeRouting{}, nil, fmt.Errorf(
				"namespace %q conflicts with TauWorkspace %q target namespace %q",
				explicitNamespace,
				placement.Workspace,
				placement.Namespace,
			)
		}
		resolvedNamespace = placement.Namespace
	} else if !namespaceExplicit && connection.Namespace != "" {
		resolvedNamespace = connection.Namespace
	}
	resolvedNamespace, err = requireWorkloadNamespace(resolvedNamespace)
	if err != nil {
		restore()
		return resumeRouting{}, nil, err
	}
	return resumeRouting{
		ConfigPath:    resolution.Input.ConfigPath,
		ConfigName:    configName,
		KubeContext:   resolvedContext,
		Namespace:     resolvedNamespace,
		TargetOptions: resolvedOptions,
	}, restore, nil
}

type resumePlan struct {
	Reason        resume.FailureReason
	CheckpointDir string
	ConfigWarning string
}

func resumePreflight(snap status.Snapshot, name, configHash, from string, force bool) (resumePlan, error) {
	rayJob := status.CanonicalRayJob(snap)
	if !snap.JobFound && !rayJob.Found {
		return resumePlan{}, fmt.Errorf("no Job or RayJob %q found in namespace %q", name, snap.Namespace)
	}
	if snap.JobFound && rayJob.Found {
		return resumePlan{}, fmt.Errorf("workload %q in namespace %q is ambiguous: both Job and RayJob exist; delete or rename the stale resource before resuming", name, snap.Namespace)
	}
	if snap.JobActive > 0 || isRayJobRunning(snap) {
		return resumePlan{}, fmt.Errorf("workload %q is still running — cancel it first or wait for it to fail", name)
	}
	if status.StartupComplete(snap) {
		return resumePlan{}, fmt.Errorf("workload %q completed successfully — nothing to resume", name)
	}
	if !status.StartupFailed(snap) {
		return resumePlan{}, fmt.Errorf("workload %q is still running — cancel it first or wait for it to fail", name)
	}

	reason := resume.ClassifyFailure(snap)
	if !resume.IsRetryable(reason) {
		return resumePlan{}, fmt.Errorf(
			"workload %q failed with non-retryable reason %s — inspect logs/status before resubmitting manually",
			name, reason)
	}
	if resume.IsOOM(reason) && !force {
		return resumePlan{}, fmt.Errorf(
			"workload %q failed with OOM — the same config will likely OOM again.\n"+
				"Increase compute resources in your config, then resume with --force",
			name)
	}

	var configWarning string
	if configHash != "" {
		if oldHash, ok := snap.Annotations[experiment.AnnotationConfigHash]; ok && oldHash != "" {
			if configHash != oldHash {
				oldPrefix := oldHash
				if len(oldPrefix) > 8 {
					oldPrefix = oldPrefix[:8]
				}
				newPrefix := configHash
				if len(newPrefix) > 8 {
					newPrefix = newPrefix[:8]
				}
				configWarning = fmt.Sprintf("config hash changed (%s → %s) — the resumed workload may behave differently",
					oldPrefix, newPrefix)
			}
		}
	}

	checkpointDir := from
	if checkpointDir == "" {
		if recorded := recordedCheckpointRunDir(snap.Annotations); recorded != "" {
			checkpointDir = storage.DurableFinetuneDir(recorded)
		} else {
			checkpointDir = storage.DurableFinetuneDir(name)
		}
	}

	return resumePlan{
		Reason:        reason,
		CheckpointDir: checkpointDir,
		ConfigWarning: configWarning,
	}, nil
}

func isRayJobRunning(snap status.Snapshot) bool {
	rj := status.CanonicalRayJob(snap)
	if !rj.Found {
		return false
	}
	s := strings.ToLower(strings.TrimSpace(rj.JobDeploymentStatus))
	return s == "running"
}

type resumeCommandHooks struct {
	fetchStatus         func(context.Context, string, string, string) (status.Snapshot, error)
	fetchWorkspace      func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error)
	validateTarget      func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error
	validatePermissions func(context.Context, string, string, string, status.Snapshot) error
	deleteOld           func(context.Context, string, string, string, io.Writer) error
	executeTarget       func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error
	resolveProfile      func(context.Context, unresolvedRunOptions) (unresolvedRunOptions, error)
}

func (h resumeCommandHooks) fetch(
	ctx context.Context,
	kubeContext, namespace, name string,
) (status.Snapshot, error) {
	if h.fetchStatus != nil {
		return h.fetchStatus(ctx, kubeContext, namespace, name)
	}
	return status.Fetch(ctx, kube.New(kubeContext), namespace, name)
}

func (h resumeCommandHooks) workspace(
	cmd *cobra.Command,
	kubeContext, name string,
) (tauworkspace.Workspace, error) {
	if h.fetchWorkspace != nil {
		return h.fetchWorkspace(cmd, kubeContext, systemNamespaceFromCommand(cmd), name)
	}
	return fetchWorkspace(cmd, kubeContext, systemNamespaceFromCommand(cmd), name)
}

func (h resumeCommandHooks) delete(
	ctx context.Context,
	kubeContext, namespace, name string,
	output io.Writer,
) error {
	if h.deleteOld != nil {
		return h.deleteOld(ctx, kubeContext, namespace, name, output)
	}
	runner := kube.New(kubeContext)
	return deleteWorkloadAndWaitForManagerCleanup(ctx, runner, name, namespace, output, managerCleanupOptions{
		Timeout:  defaultManagerCleanupTimeout,
		Interval: defaultManagerCleanupInterval,
	}, newManagerCleanupHooks(runner, namespace, name))
}

func (h resumeCommandHooks) execute(
	parent *cobra.Command,
	target resolvedRunTarget,
	captureCommand string,
	experiment runExperimentMetadata,
) error {
	if h.executeTarget != nil {
		return h.executeTarget(parent, target, captureCommand, experiment)
	}
	return executeRunTarget(parent, target, captureCommand, experiment)
}

func (h resumeCommandHooks) validate(
	parent *cobra.Command,
	target resolvedRunTarget,
	captureCommand string,
	experiment runExperimentMetadata,
) error {
	if h.validateTarget != nil {
		return h.validateTarget(parent, target, captureCommand, experiment)
	}
	return executeRunTarget(parent, target, captureCommand, experiment)
}

func (h resumeCommandHooks) permissions(
	ctx context.Context,
	kubeContext, namespace, name string,
	snapshot status.Snapshot,
) error {
	if h.validatePermissions != nil {
		return h.validatePermissions(ctx, kubeContext, namespace, name, snapshot)
	}
	if h.deleteOld != nil {
		return nil
	}
	return validateResumeCleanupPermissions(ctx, kube.New(kubeContext), namespace, name, snapshot)
}

func validateResumeCleanupPermissions(
	ctx context.Context,
	r kubeRawRunner,
	namespace, name string,
	snapshot status.Snapshot,
) error {
	resources := make([]string, 0, 2)
	if snapshot.RayJob.Found {
		resources = append(resources, "rayjobs.ray.io")
	}
	if snapshot.JobFound {
		resources = append(resources, "jobs.batch")
	}
	for _, resource := range resources {
		namedResource := resource + "/" + name
		out, err := r.Raw(ctx, []string{
			"-n", namespace,
			"auth", "can-i", "delete", namedResource,
		}, nil)
		if err != nil {
			return fmt.Errorf(
				"checking permission to delete %s in namespace %s: %w; no workload was deleted",
				namedResource,
				namespace,
				err,
			)
		}
		if strings.TrimSpace(out) != "yes" {
			return fmt.Errorf(
				"resume requires permission to delete %s in namespace %s before cleanup; no workload was deleted",
				namedResource,
				namespace,
			)
		}
	}
	return nil
}

func (h resumeCommandHooks) profile(
	ctx context.Context,
	options unresolvedRunOptions,
) (unresolvedRunOptions, error) {
	if h.resolveProfile != nil {
		return h.resolveProfile(ctx, options)
	}
	if strings.TrimSpace(options.workloadProfileSnapshot) != "" {
		return resolveSnapshotRunWorkloadProfile(ctx, options)
	}
	return resolveClusterRunWorkloadProfile(ctx, options)
}

func runResumeCommand(
	cmd *cobra.Command,
	name string,
	routing resumeRouting,
	from, dryRun string,
	force bool,
	hooks resumeCommandHooks,
) error {
	w := cmd.OutOrStdout()
	targetOptions := routing.TargetOptions
	if routing.ConfigName != "" && routing.ConfigName != name {
		fmt.Fprintf(w, "note: config names job %q but resuming %q\n", routing.ConfigName, name)
	}

	snap, err := hooks.fetch(cmd.Context(), routing.KubeContext, routing.Namespace, name)
	if err != nil {
		return fmt.Errorf("fetching workload status: %w", err)
	}
	plan, err := resumePreflight(snap, name, targetOptions.configHash, from, force)
	if err != nil {
		return err
	}
	if targetOptions.metricsOffloadEnabled {
		targetOptions.metricsSessionID = strings.TrimSpace(snap.Annotations[workloadmeta.AnnotationMetricsSession])
		if targetOptions.metricsSessionID == "" {
			targetOptions.metricsSessionID, err = newMetricsSessionID()
			if err != nil {
				return err
			}
		}
	}

	fmt.Fprintf(w, "failure reason: %s\n", plan.Reason)
	if plan.ConfigWarning != "" {
		fmt.Fprintf(w, "warning: %s\n", plan.ConfigWarning)
	}
	fmt.Fprintf(w, "checkpoint: %s\n", plan.CheckpointDir)

	filtered := targetOptions.env[:0]
	for _, e := range targetOptions.env {
		if !strings.HasPrefix(e, "TAU_RESUME_FROM=") {
			filtered = append(filtered, e)
		}
	}
	targetOptions.env = append(filtered, "TAU_RESUME_FROM="+plan.CheckpointDir)
	targetOptions.nameFromConfig = true

	if strings.TrimSpace(targetOptions.output) == "" && workspaceCanSetOutput(targetOptions) && workspaceHasDurableOutputMount(targetOptions) {
		if previousOutput := strings.TrimSpace(snap.Annotations[workloadmeta.AnnotationResultPath]); previousOutput != "" {
			targetOptions.output = previousOutput
		}
	}
	if strings.TrimSpace(targetOptions.checkpointRunDir) == "" && strings.TrimSpace(targetOptions.checkpointArtifact) != "" {
		if recorded := recordedCheckpointRunDir(snap.Annotations); recorded != "" {
			targetOptions.checkpointRunDir = recorded
		}
	}

	if targetOptions.workspace != "" {
		currentWorkspace, err := hooks.workspace(cmd, routing.KubeContext, targetOptions.workspace)
		if err != nil {
			return fmt.Errorf("refreshing TauWorkspace %q before resume: %w", targetOptions.workspace, err)
		}
		targetOptions, err = applyWorkspaceDefaults(targetOptions, currentWorkspace, name)
		if err != nil {
			return fmt.Errorf("applying current TauWorkspace routing before resume: %w", err)
		}
		if routing.Namespace != "" && routing.Namespace != targetOptions.namespace {
			return fmt.Errorf(
				"failed workload is in namespace %q but TauWorkspace %q now targets namespace %q; refusing to delete it",
				routing.Namespace,
				targetOptions.workspace,
				targetOptions.namespace,
			)
		}
	}
	if err := validateMetricsResumeStateLocation(snap, targetOptions, name); err != nil {
		return err
	}
	applyResumeOverrides(&targetOptions, routing.Namespace, routing.KubeContext, dryRun)
	productionExecution := hooks.executeTarget == nil && hooks.validateTarget == nil
	profileInput := targetOptions
	profileInput.deferHotVolumeCapacity = dryRun == ""
	if hooks.resolveProfile != nil || productionExecution {
		targetOptions, err = hooks.profile(cmd.Context(), profileInput)
		if err != nil {
			return fmt.Errorf("resolving current workload profile for replacement: %w", err)
		}
	}
	if err := validateRunDispatchOptions(targetOptions); err != nil {
		return err
	}

	captureCommand := fmt.Sprintf("tau run resume %s --config %s", name, routing.ConfigPath)
	if force {
		captureCommand += " --force"
	}
	if from != "" {
		captureCommand += " --from " + from
	}

	if dryRun == "" {
		preflightOptions := targetOptions
		preflightOptions.dryRun = "client"
		preflightTarget, err := resolveRunTarget(preflightOptions, name)
		if err != nil {
			return fmt.Errorf("resolving replacement workload for validation: %w", err)
		}
		preflightParent := &cobra.Command{}
		preflightParent.SetContext(cmd.Context())
		preflightParent.SetIn(cmd.InOrStdin())
		preflightParent.SetOut(io.Discard)
		preflightParent.SetErr(io.Discard)
		if err := hooks.validate(preflightParent, preflightTarget, captureCommand, targetOptions.experiment); err != nil {
			return fmt.Errorf("validating replacement workload before deleting old workload: %w", err)
		}
		if err := hooks.permissions(cmd.Context(), routing.KubeContext, routing.Namespace, name, snap); err != nil {
			return fmt.Errorf("validating cleanup permissions before deleting old workload: %w", err)
		}

		fmt.Fprintf(w, "deleting failed workload %s/%s...\n", routing.Namespace, name)
		if err := hooks.delete(cmd.Context(), routing.KubeContext, routing.Namespace, name, w); err != nil {
			return fmt.Errorf("deleting old workload: %w", err)
		}
		if hotVolumeCapacityDeferred(targetOptions) {
			targetOptions, err = awaitHotVolumeCapacity(cmd.Context(), w, hooks.profile, profileInput,
				hotVolumeCapacityWaitTimeout, hotVolumeCapacityPollInterval)
			if err != nil {
				return fmt.Errorf("waiting for hot-volume capacity before submitting the replacement: %w", err)
			}
			if err := validateRunDispatchOptions(targetOptions); err != nil {
				return err
			}
		}
	}

	target, err := resolveRunTarget(targetOptions, name)
	if err != nil {
		return fmt.Errorf("resolving run target: %w", err)
	}
	return hooks.execute(cmd, target, captureCommand, targetOptions.experiment)
}

func recordedCheckpointRunDir(annotations map[string]string) string {
	recorded := strings.TrimSpace(annotations[workloadmeta.AnnotationCheckpointDir])
	if recorded == "" {
		return ""
	}
	clean := path.Clean(recorded)
	prefix := storage.DurableCheckpointsDir + "/finetunes/"
	if !strings.HasPrefix(clean, prefix) {
		return ""
	}
	rel := strings.TrimPrefix(clean, prefix)
	if err := artifactindex.ValidateRunDir(rel); err != nil {
		return ""
	}
	return rel
}

func validateMetricsResumeStateLocation(snapshot status.Snapshot, options unresolvedRunOptions, name string) error {
	sessionID := strings.TrimSpace(snapshot.Annotations[workloadmeta.AnnotationMetricsSession])
	if !options.metricsOffloadEnabled || sessionID == "" {
		return nil
	}
	previousOutput := strings.TrimSpace(snapshot.Annotations[experiment.AnnotationResultPath])
	previousPVC := strings.TrimSpace(snapshot.Annotations[experiment.AnnotationResultPVC])
	if explicitOutput := strings.TrimSpace(options.output); previousOutput != "" && explicitOutput != "" && path.Clean(previousOutput) != path.Clean(explicitOutput) {
		return fmt.Errorf(
			"metrics-enabled resume cannot change storage.output from %q to %q because telemetry checkpoints are session-scoped beneath the original output; start a fresh run instead",
			previousOutput,
			explicitOutput,
		)
	}
	currentOut, err := resolveRunOutputForOptions(options, name)
	if err != nil {
		return err
	}
	currentLoc := currentOut.location
	if previousOutput != "" && currentLoc.path != "" && path.Clean(previousOutput) != path.Clean(currentLoc.path) {
		return fmt.Errorf(
			"metrics-enabled resume cannot change storage.output from %q to %q because telemetry checkpoints are session-scoped beneath the original output; start a fresh run instead",
			previousOutput,
			currentLoc.path,
		)
	}
	rawMounts := strings.TrimSpace(snapshot.Annotations[experiment.AnnotationStorageMounts])
	hasRecordedMounts := rawMounts != ""
	var recordedMounts []mountedPVC
	if hasRecordedMounts {
		recordedMounts, err = parseRecordedMountedPVCs(rawMounts)
		if err != nil {
			return fmt.Errorf(
				"metrics-enabled resume cannot verify the original PVC mount path: invalid %s annotation: %w",
				experiment.AnnotationStorageMounts,
				err,
			)
		}
	}
	previousMountPath := ""
	hasPreviousMount := false
	if previousOutput != "" {
		recordedPVC, mountPath, found, err := resolveRecordedMetricsOutputLocation(recordedMounts, hasRecordedMounts, previousOutput, previousPVC)
		if err != nil {
			return err
		}
		if previousPVC == "" && recordedPVC != "" {
			previousPVC = recordedPVC
		}
		previousMountPath = mountPath
		hasPreviousMount = found
	}
	if previousPVC != "" && currentLoc.pvc == "" {
		return fmt.Errorf(
			"metrics-enabled resume requires the output path to remain backed by PVC %q because telemetry checkpoints must remain on the original volume; start a fresh run instead",
			previousPVC,
		)
	}
	if previousPVC != "" && currentLoc.pvc != "" && previousPVC != currentLoc.pvc {
		return fmt.Errorf(
			"metrics-enabled resume cannot change the output PVC from %q to %q because telemetry checkpoints must remain on the original volume; start a fresh run instead",
			previousPVC,
			currentLoc.pvc,
		)
	}
	if hasPreviousMount && currentLoc.path != "" && currentLoc.pvc != "" && currentLoc.mountPath != "" {
		previousRel, prevOK := relativePathUnderMount(previousOutput, previousMountPath)
		currentRel, currOK := relativePathUnderMount(currentLoc.path, currentLoc.mountPath)
		if prevOK && currOK && previousRel != currentRel {
			return fmt.Errorf(
				"metrics-enabled resume cannot change the output path on PVC %q from %q (mount %q) to %q (mount %q) because telemetry checkpoints must remain at the same location on the original volume; start a fresh run instead",
				currentLoc.pvc,
				previousRel,
				previousMountPath,
				currentRel,
				currentLoc.mountPath,
			)
		}
	}

	effectiveOut := effectiveMetricsOffloadOutOption(options.metricsOffloadOut)
	var previousOutDir, currentOutDir string
	if options.file != "" {
		previousOutDir = firstNonEmpty(effectiveOut, storage.DurableFinetuneDir(name)+"/metrics-offload")
		currentOutDir = previousOutDir
	} else {
		previousOutDir = resolveDirectMetricsOffloadOutPath(previousOutput, sessionID, effectiveOut)
		currentOutDir = resolveDirectMetricsOffloadOutPath(currentLoc.path, sessionID, effectiveOut)
	}
	return validateMetricsCollectorOutLocation(
		previousOutDir,
		currentOutDir,
		previousPVC,
		recordedMounts,
		hasRecordedMounts,
		currentOut.mounted,
	)
}

func validateMetricsCollectorOutLocation(
	previousOutDir, currentOutDir, previousPVC string,
	recordedMounts []mountedPVC,
	hasRecordedMounts bool,
	currentMounts []mountedPVC,
) error {
	if previousOutDir == "" && currentOutDir == "" {
		return nil
	}
	var previousMount mountedPVC
	hasPrevious := false
	if previousOutDir != "" {
		cleanPrev := path.Clean(previousOutDir)
		if path.IsAbs(cleanPrev) {
			if hasRecordedMounts {
				previousMount, hasPrevious = matchLongestPVCMount(cleanPrev, recordedMounts)
			} else if previousPVC != "" {
				if _, ok := relativePathUnderMount(cleanPrev, storage.DurableRoot); ok {
					previousMount = mountedPVC{path: storage.DurableRoot, pvc: previousPVC}
					hasPrevious = true
				}
			}
		}
	}
	var currentMount mountedPVC
	hasCurrent := false
	if currentOutDir != "" {
		cleanCurr := path.Clean(currentOutDir)
		if path.IsAbs(cleanCurr) {
			currentMount, hasCurrent = matchLongestPVCMount(cleanCurr, currentMounts)
		}
	}
	if !hasPrevious {
		if hasRecordedMounts && hasCurrent {
			return fmt.Errorf(
				"metrics-enabled resume cannot move the metrics collector --out directory %q onto PVC %q (mount %q) because telemetry spool state must remain at the original location; start a fresh run instead",
				currentOutDir,
				currentMount.pvc,
				path.Clean(currentMount.path),
			)
		}
		return nil
	}
	if !hasCurrent {
		return fmt.Errorf(
			"metrics-enabled resume requires the metrics collector --out directory %q to remain backed by PVC %q because telemetry spool state must remain on the original volume; start a fresh run instead",
			currentOutDir,
			previousMount.pvc,
		)
	}
	if currentMount.readOnly {
		return fmt.Errorf(
			"metrics-enabled resume requires the metrics collector --out directory %q on PVC %q (mount %q) to be writable; start a fresh run instead",
			currentOutDir,
			currentMount.pvc,
			path.Clean(currentMount.path),
		)
	}
	if previousMount.pvc != currentMount.pvc {
		return fmt.Errorf(
			"metrics-enabled resume cannot change the metrics collector --out PVC from %q to %q because telemetry spool state must remain on the original volume; start a fresh run instead",
			previousMount.pvc,
			currentMount.pvc,
		)
	}
	prevMountPath := path.Clean(previousMount.path)
	currMountPath := path.Clean(currentMount.path)
	previousRel, prevOK := relativePathUnderMount(previousOutDir, prevMountPath)
	currentRel, currOK := relativePathUnderMount(currentOutDir, currMountPath)
	if prevOK && currOK && previousRel != currentRel {
		return fmt.Errorf(
			"metrics-enabled resume cannot change the metrics collector --out path on PVC %q from %q (mount %q) to %q (mount %q) because telemetry spool state must remain at the same location on the original volume; start a fresh run instead",
			currentMount.pvc,
			previousRel,
			prevMountPath,
			currentRel,
			currMountPath,
		)
	}
	return nil
}

func resolveRecordedMetricsOutputLocation(recordedMounts []mountedPVC, hasRecordedMounts bool, previousOutput, previousPVC string) (string, string, bool, error) {
	cleanOutput := path.Clean(strings.TrimSpace(previousOutput))
	if !path.IsAbs(cleanOutput) {
		return previousPVC, "", false, nil
	}
	if hasRecordedMounts {
		match, ok := matchLongestPVCMount(cleanOutput, recordedMounts)
		if !ok {
			if previousPVC != "" {
				return "", "", false, fmt.Errorf(
					"metrics-enabled resume cannot verify the original mount path for output %q on PVC %q from %s; start a fresh run instead",
					previousOutput,
					previousPVC,
					experiment.AnnotationStorageMounts,
				)
			}
			return "", "", false, nil
		}
		if previousPVC != "" && match.pvc != previousPVC {
			return "", "", false, fmt.Errorf(
				"metrics-enabled resume recorded output PVC %q conflicts with effective mount PVC %q at %q; start a fresh run instead",
				previousPVC,
				match.pvc,
				path.Clean(match.path),
			)
		}
		return match.pvc, path.Clean(match.path), true, nil
	}
	if previousPVC != "" {
		if _, ok := relativePathUnderMount(cleanOutput, storage.DurableRoot); ok {
			return previousPVC, storage.DurableRoot, true, nil
		}
	}
	return previousPVC, "", false, nil
}

func resolveRunOutputForOptions(options unresolvedRunOptions, name string) (resolvedRunOutput, error) {
	if options.file != "" {
		dataPVC := strings.TrimSpace(firstNonEmpty(options.dataPVC, options.resultPVC))
		var mounted []mountedPVC
		mountPath := ""
		if dataPVC != "" {
			mountPath = storage.DurableRoot
			mounted = []mountedPVC{{path: storage.DurableRoot, pvc: dataPVC}}
		}
		return resolvedRunOutput{
			location: resolvedOutputLocation{
				path:      strings.TrimSpace(options.output),
				pvc:       dataPVC,
				mountPath: mountPath,
				writable:  dataPVC != "",
			},
			mounted: mounted,
		}, nil
	}
	engine, err := resolveDirectRunEngine(options)
	if err != nil {
		return resolvedRunOutput{}, err
	}
	switch engine {
	case directRunEngineRayJob:
		if err := validateRunRayJobStorageConfig(options); err != nil {
			return resolvedRunOutput{}, err
		}
		_, out, err := resolveRunRayJobOutput(resolveRunRayJobOptions(options), name)
		return out, err
	default:
		if err := validateRunJobStorageConfig(options); err != nil {
			return resolvedRunOutput{}, err
		}
		_, _, _, out, err := resolveRunJobOutput(resolveRunJobOptions(options), name)
		return out, err
	}
}

func applyResumeOverrides(o *unresolvedRunOptions, ns, kubeContext, dryRun string) {
	if ns != "" {
		o.namespace = ns
	}
	if kubeContext != "" {
		o.kubeContext = kubeContext
	}
	if dryRun != "" {
		o.dryRun = dryRun
	}
}
