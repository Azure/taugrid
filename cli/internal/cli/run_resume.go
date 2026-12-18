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

Resume restores the TauWorkspace recorded on the failed workload when permitted
by the repository's project assignment and workspace connection, then applies
that workspace's current routing and team through the namespace and identity
checks.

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
	ConfigPath        string
	ConfigName        string
	KubeContext       string
	Namespace         string
	NamespaceExplicit bool
	Connection        workspaceconnection.ActiveConnection
	ProjectWorkspace  string
	BoundWorkspace    string
	TargetOptions     unresolvedRunOptions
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
	explicitNamespaceSet := namespaceExplicit && strings.TrimSpace(namespace) != ""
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
			ConfigPath:        resolution.Input.ConfigPath,
			ConfigName:        configName,
			KubeContext:       kubeContext,
			Namespace:         resolvedNamespace,
			NamespaceExplicit: explicitNamespaceSet,
			TargetOptions:     targetOptions,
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
	discovery := descriptorFor(resolution.Connection)
	descriptorWorkspace := ""
	if discovery != nil {
		descriptorWorkspace = strings.TrimSpace(discovery.Descriptor.Workspace)
		if strings.TrimSpace(connection.SystemNamespace) == "" {
			if descriptorContext := strings.TrimSpace(discovery.Descriptor.Cluster.ContextName); descriptorContext == "" || descriptorContext == resolvedContext {
				connection.SystemNamespace = discovery.Descriptor.ResolvedSystemNamespace()
			}
		}
	}
	projectWorkspace := strings.TrimSpace(resolution.Connection.Workspace)
	boundWorkspace := workspaceForSource(resolution.Connection, firstNonEmpty(connection.Workspace, descriptorWorkspace))
	resolvedNamespace := namespace
	restore, err := useKubeconfig(connection.KubeconfigPath)
	if err != nil {
		return resumeRouting{}, nil, err
	}
	if projectWorkspace != "" {
		placement, placementErr := fetchReadyWorkspacePlacement(
			cmd,
			resolvedContext,
			systemNamespaceForConnection(cmd, connection),
			projectWorkspace,
			connectionForWorkspaceSelection(connection, projectWorkspace),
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
	if projectWorkspace != "" && strings.TrimSpace(connection.Workspace) != "" {
		connection = connectionForWorkspaceSelection(connection, projectWorkspace)
	}
	return resumeRouting{
		ConfigPath:        resolution.Input.ConfigPath,
		ConfigName:        configName,
		KubeContext:       resolvedContext,
		Namespace:         resolvedNamespace,
		NamespaceExplicit: explicitNamespaceSet,
		Connection:        connection,
		ProjectWorkspace:  projectWorkspace,
		BoundWorkspace:    boundWorkspace,
		TargetOptions:     resolvedOptions,
	}, restore, nil
}

type resumePlan struct {
	Reason        resume.FailureReason
	CheckpointDir string
	ConfigWarning string
}

func resumePreflight(snap status.Snapshot, name, configHash, from string, force bool) (resumePlan, error) {
	if !snap.JobFound && !snap.RayJob.Found {
		return resumePlan{}, fmt.Errorf("no Job or RayJob %q found in namespace %q", name, snap.Namespace)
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
		checkpointDir = storage.DurableFinetuneDir(name)
	}

	return resumePlan{
		Reason:        reason,
		CheckpointDir: checkpointDir,
		ConfigWarning: configWarning,
	}, nil
}

func isRayJobRunning(snap status.Snapshot) bool {
	if !snap.RayJob.Found {
		return false
	}
	s := strings.ToLower(strings.TrimSpace(snap.RayJob.JobDeploymentStatus))
	return s == "running"
}

type resumeCommandHooks struct {
	fetchStatus           func(context.Context, string, string, string) (status.Snapshot, error)
	fetchWorkspace        func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error)
	verifyCompatibleQueue func(context.Context, string, string, string, string) (string, error)
	validateTarget        func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error
	validatePermissions   func(context.Context, string, string, string, status.Snapshot) error
	deleteOld             func(context.Context, string, string, string, io.Writer) error
	executeTarget         func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error
	resolveProfile        func(context.Context, unresolvedRunOptions) (unresolvedRunOptions, error)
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
	kubeContext, systemNamespace, name string,
) (tauworkspace.Workspace, error) {
	if h.fetchWorkspace != nil {
		return h.fetchWorkspace(cmd, kubeContext, systemNamespace, name)
	}
	return fetchWorkspace(cmd, kubeContext, systemNamespace, name)
}

func (h resumeCommandHooks) verifyQueue(
	ctx context.Context,
	kubeContext, kubeconfigPath, namespace, queue string,
) (string, error) {
	if h.verifyCompatibleQueue != nil {
		return h.verifyCompatibleQueue(ctx, kubeContext, kubeconfigPath, namespace, queue)
	}
	return verifyCompatibleQueueWithKubectl(ctx, kubeContext, kubeconfigPath, namespace, queue)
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
	if targetOptions.metricsOffloadEnabled {
		targetOptions.metricsSessionID = strings.TrimSpace(snap.Annotations[workloadmeta.AnnotationMetricsSession])
		if targetOptions.metricsSessionID == "" {
			targetOptions.metricsSessionID, err = newMetricsSessionID()
			if err != nil {
				return err
			}
		}
	}

	plan, err := resumePreflight(snap, name, targetOptions.configHash, from, force)
	if err != nil {
		return err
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

	targetOptions.workspace, err = effectiveResumeWorkspace(routing, targetOptions.workspace, snap)
	if err != nil {
		return err
	}
	if targetOptions.workspace != "" {
		currentWorkspace, err := hooks.workspace(
			cmd,
			routing.KubeContext,
			systemNamespaceForConnection(cmd, routing.Connection),
			targetOptions.workspace,
		)
		if err != nil {
			return fmt.Errorf("refreshing TauWorkspace %q before resume: %w", targetOptions.workspace, err)
		}
		workspaceConnection, err := revalidateResumeWorkspaceConnection(
			cmd.Context(),
			routing,
			currentWorkspace,
			targetOptions,
			snap,
			hooks,
		)
		if err != nil {
			return fmt.Errorf("revalidating TauWorkspace %q queue routing before resume: %w", targetOptions.workspace, err)
		}
		placement, err := resolveWorkspacePlacement(currentWorkspace, workspaceConnection)
		if err != nil {
			return fmt.Errorf("applying current TauWorkspace routing before resume: %w", err)
		}
		if routing.Namespace != "" && routing.Namespace != placement.Namespace {
			return fmt.Errorf(
				"failed workload is in namespace %q but TauWorkspace %q now targets namespace %q; refusing to delete it",
				routing.Namespace,
				targetOptions.workspace,
				placement.Namespace,
			)
		}
		if routing.NamespaceExplicit && strings.TrimSpace(routing.Namespace) != "" {
			targetOptions.namespace = strings.TrimSpace(routing.Namespace)
		}
		targetOptions, err = applyWorkspaceDefaultsWithConnection(
			targetOptions,
			currentWorkspace,
			name,
			workspaceConnection,
		)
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
	if !options.metricsOffloadEnabled ||
		strings.TrimSpace(snapshot.Annotations[workloadmeta.AnnotationMetricsSession]) == "" {
		return nil
	}
	previousOutput := strings.TrimSpace(snapshot.Annotations[experiment.AnnotationResultPath])
	currentOutput := strings.TrimSpace(options.output)
	if currentOutput == "" && firstNonEmpty(options.dataPVC, options.resultPVC) != "" {
		currentOutput = defaultRunOutputPath(name)
	}
	if previousOutput != "" && currentOutput != "" && path.Clean(previousOutput) != path.Clean(currentOutput) {
		return fmt.Errorf(
			"metrics-enabled resume cannot change storage.output from %q to %q because telemetry checkpoints are session-scoped beneath the original output; start a fresh run instead",
			previousOutput,
			currentOutput,
		)
	}
	previousPVC := strings.TrimSpace(snapshot.Annotations[experiment.AnnotationResultPVC])
	currentPVC := strings.TrimSpace(firstNonEmpty(options.dataPVC, options.resultPVC))
	if previousPVC != "" && currentPVC != "" && previousPVC != currentPVC {
		return fmt.Errorf(
			"metrics-enabled resume cannot change the output PVC from %q to %q because telemetry checkpoints must remain on the original volume; start a fresh run instead",
			previousPVC,
			currentPVC,
		)
	}
	return nil
}

func boundResumeWorkspace(routing resumeRouting) string {
	return firstNonEmpty(
		routing.ProjectWorkspace,
		routing.BoundWorkspace,
		routing.Connection.Workspace,
	)
}

func effectiveResumeWorkspace(
	routing resumeRouting,
	configured string,
	snapshot status.Snapshot,
) (string, error) {
	configured = strings.TrimSpace(configured)
	recorded := strings.TrimSpace(snapshot.Labels[workloadmeta.LabelWorkspace])
	bound := boundResumeWorkspace(routing)
	if recorded != "" {
		if bound != "" && recorded != bound {
			return "", fmt.Errorf(
				"failed workload is labeled with TauWorkspace %q, which conflicts with repository workspace %q; refusing to delete it",
				recorded,
				bound,
			)
		}
		return recorded, nil
	}
	if configured != "" && bound != "" && configured != bound {
		return "", fmt.Errorf(
			"run config policy.workspace %q conflicts with repository workspace %q; refusing to delete failed workload",
			configured,
			bound,
		)
	}
	return configured, nil
}

func resumeWorkspaceConnection(
	routing resumeRouting,
	workspace string,
) workspaceconnection.ActiveConnection {
	connection := routing.Connection
	if strings.TrimSpace(connection.Workspace) == "" {
		return connection
	}
	projectWorkspace := strings.TrimSpace(routing.ProjectWorkspace)
	if projectWorkspace != "" && projectWorkspace == strings.TrimSpace(workspace) {
		return connectionForWorkspaceSelection(connection, projectWorkspace)
	}
	return connection
}

func revalidateResumeWorkspaceConnection(
	ctx context.Context,
	routing resumeRouting,
	currentWorkspace tauworkspace.Workspace,
	targetOptions unresolvedRunOptions,
	snapshot status.Snapshot,
	hooks resumeCommandHooks,
) (workspaceconnection.ActiveConnection, error) {
	connection := resumeWorkspaceConnection(routing, targetOptions.workspace)
	if strings.TrimSpace(connection.Queue) != "" {
		return revalidateCachedWorkspaceQueueConnection(
			ctx,
			routing.KubeContext,
			routing.Namespace,
			currentWorkspace,
			connection,
			hooks.verifyQueue,
		)
	}
	if !tauworkspace.Ready(currentWorkspace) ||
		currentWorkspace.Spec.TeamRef == nil ||
		connection.QueueVerified {
		return connection, nil
	}
	workspaceNamespace := firstNonEmpty(
		currentWorkspace.Status.Target.ResolvedNamespace,
		currentWorkspace.Spec.Target.Namespace,
		currentWorkspace.Metadata.Name,
	)
	if workspaceNamespace == "" || (routing.Namespace != "" && routing.Namespace != workspaceNamespace) {
		return connection, nil
	}
	queueRoute := tauworkspace.ClassifyQueueRoute(currentWorkspace)
	if !queueRoute.AllowsCompatibleAlias() {
		return connection, nil
	}
	requestedQueue := strings.TrimSpace(targetOptions.queue)
	candidateQueue := resumeCandidateCompatibleQueue(
		queueRoute,
		requestedQueue,
		snapshot.EffectiveLocalQueue(),
	)
	if candidateQueue == "" {
		return connection, nil
	}
	clusterQueue, err := hooks.verifyQueue(
		ctx,
		routing.KubeContext,
		connection.KubeconfigPath,
		workspaceNamespace,
		candidateQueue,
	)
	if err != nil {
		if requestedQueue == candidateQueue {
			return connection, fmt.Errorf("LocalQueue %s/%s: %w", workspaceNamespace, candidateQueue, err)
		}
		return connection, nil
	}
	clusterQueue = strings.TrimSpace(clusterQueue)
	if clusterQueue == "" {
		if requestedQueue == candidateQueue {
			return connection, fmt.Errorf("LocalQueue %s/%s has no backing ClusterQueue", workspaceNamespace, candidateQueue)
		}
		return connection, nil
	}
	connection.Namespace = workspaceNamespace
	connection.Queue = candidateQueue
	connection.ClusterQueue = clusterQueue
	connection.QueueVerified = true
	return connection, nil
}

func resumeCandidateCompatibleQueue(
	queueRoute tauworkspace.QueueRouteClassification,
	requestedQueue, recordedQueue string,
) string {
	requestedQueue = strings.TrimSpace(requestedQueue)
	if strings.EqualFold(requestedQueue, "auto") {
		return ""
	}
	defaultQueue := queueRoute.LocalQueue
	if requestedQueue == defaultQueue {
		return ""
	}
	recordedQueue = strings.TrimSpace(recordedQueue)
	if recordedQueue != "" {
		if recordedQueue == defaultQueue {
			return ""
		}
		return recordedQueue
	}
	if requestedQueue != "" && requestedQueue == queueRoute.SpecQueue {
		return queueRoute.SpecQueue
	}
	return ""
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
