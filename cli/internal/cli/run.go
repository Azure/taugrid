// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	cryptorand "crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Azure/taugrid/cli/internal/artifactpublish"
	"github.com/Azure/taugrid/cli/internal/manifest"
	"github.com/Azure/taugrid/cli/internal/onboarding"
	"github.com/Azure/taugrid/core/experiment"
	"github.com/Azure/taugrid/core/runconfig"
	runtopology "github.com/Azure/taugrid/core/topology"
)

var fetchRunWorkspace = fetchWorkspace

func newRunCmd() *cobra.Command {
	return newRunCmdWithConnectionFactory(defaultRunConnectionEnsurer)
}

func newRunCmdWithConnectionFactory(connectionFactory runConnectionEnsurerFactory) *cobra.Command {
	var (
		configPath         string
		namespace          string
		workspace          string
		kubeContext        string
		dryRun             string
		keyVault           string
		kvTenantID         string
		kvClientID         string
		serviceAccountName string
		projectName        string
		systemNamespace    string
		replace            bool
		uniqueName         bool
	)

	cmd := &cobra.Command{
		Use:   "run [TARGET] [--config tau.yaml]",
		Short: "Run a Tau workload",
		Long: `Run a Tau workload from an experiment config.

In a Tau-enabled repository, TARGET resolves tau/TARGET.yaml. The config
describes the entrypoint, runtime, compute, storage, and profiler intent;
workspace policy and cluster access come from tau/workspace.connection.yaml.

Evaluation is not a separate command or config shape: an eval is just a run
whose image evaluates instead of trains. Point script/image at your eval
entrypoint, pass model and output paths through runtime.env, and set
storage.output so "tau run get" can fetch the results.

Connected runs, including --dry-run=client, select a ready workload profile
from the configured cluster's TauCluster. On an automatic-capacity cluster with
no workload profiles, team-linked workspaces also support direct engine: job
runs with explicit compute.gpus (0 for CPU jobs). Workspace routing and live
cluster readiness are still required; no profile identity is invented.
Offline rendering is explicit:
policy.workload_profile_snapshot must name a TauWorkloadProfileSnapshot and is
accepted only with --dry-run=client; Tau never falls back to an environment or
embedded profile catalog.
See: tau run explain-config`,
		Example: `  tau run train
  tau run
  tau run mc-rl --config experiments/mc-rl/tau.yaml
  tau run --dry-run=client
  tau run --config examples/market-policy/tau.yaml --dry-run=client
  tau run --config examples/ray-tune-smoke/tau.yaml --dry-run=client
  tau run status mc-rl`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (runErr error) {
			defer func() {
				runErr = onboarding.Explain(runErr)
			}()
			if replace && uniqueName {
				return fmt.Errorf("--replace and --unique-name are mutually exclusive; choose one")
			}
			requestedTarget := ""
			if len(args) == 1 {
				requestedTarget = args[0]
			}
			startDir, err := os.Getwd()
			if err != nil {
				return err
			}
			resolution, err := resolveRunRequest(
				startDir,
				projectName,
				configPath,
				requestedTarget,
			)
			if err != nil {
				return err
			}
			input := resolution.Input
			resolvedConfigPath := input.ConfigPath
			if resolvedConfigPath == "" {
				return fmt.Errorf("no Tau run config found; create tau.yaml or pass --config")
			}
			targetOptions, configName, err := loadRunConfig(resolvedConfigPath)
			if err != nil {
				return err
			}
			outputExplicit := strings.TrimSpace(targetOptions.output) != ""
			targetOptions.replace = replace
			if uniqueName && targetOptions.file != "" {
				return fmt.Errorf("--unique-name is only supported for direct Job and RayJob runs, not managed workflow.file configs")
			}
			configWorkspace := strings.TrimSpace(targetOptions.workspace)
			name := ""
			if input.ExplicitConfig {
				name = requestedTarget
			}
			if name == "" {
				name = configName
				targetOptions.nameFromConfig = name != ""
			}
			if cmd.Flags().Changed("namespace") {
				targetOptions.namespace = namespace
			}
			if cmd.Flags().Changed("workspace") {
				if err := validateWorkspaceSelection(
					resolution.Connection,
					configWorkspace,
					strings.TrimSpace(workspace),
				); err != nil {
					return err
				}
				targetOptions.workspace = workspace
				targetOptions.workspaceExplicit = strings.TrimSpace(workspace) != ""
			} else if err := validateWorkspaceSelection(
				resolution.Connection,
				configWorkspace,
				"",
			); err != nil {
				return err
			} else if catalogWorkspace := strings.TrimSpace(resolution.Connection.Workspace); catalogWorkspace != "" {
				targetOptions.workspace = catalogWorkspace
			}
			if runContextExplicit(cmd) {
				targetOptions.kubeContext = kubeContext
				targetOptions.kubeContextExplicit = strings.TrimSpace(kubeContext) != ""
				targetOptions.kubeContextFromFlag = cmd.Flags().Changed("context")
			}
			if cmd.Flags().Changed("dry-run") {
				targetOptions.dryRun = dryRun
			}
			targetOptions.keyVault = keyVault
			targetOptions.kvTenantID = kvTenantID
			targetOptions.kvClientID = kvClientID
			targetOptions.serviceAccountName = serviceAccountName
			if strings.TrimSpace(targetOptions.workloadProfileSnapshot) != "" {
				targetOptions, err = resolveSnapshotRunWorkloadProfile(cmd.Context(), targetOptions)
				if err != nil {
					return err
				}
			} else {
				workspaceResolver := newActiveWorkspaceResolver(connectionFactory, fetchRunWorkspace)
				activeWorkspace, resolveErr := workspaceResolver.Resolve(cmd, activeWorkspaceRequest{
					Source:              resolution.Connection,
					Workspace:           targetOptions.workspace,
					WorkspaceExplicit:   targetOptions.workspaceExplicit,
					KubeContext:         targetOptions.kubeContext,
					KubeContextExplicit: targetOptions.kubeContextExplicit,
					KubeContextFromFlag: targetOptions.kubeContextFromFlag,
					Namespace:           targetOptions.namespace,
					Queue:               targetOptions.queue,
				})
				err = resolveErr
				if err != nil {
					return err
				}
				defer activeWorkspace.Restore()
				connection := activeWorkspace.Connection
				targetOptions.workspace = firstNonEmpty(activeWorkspace.Placement.Workspace, targetOptions.workspace)
				targetOptions.kubeContext = firstNonEmpty(activeWorkspace.Context, targetOptions.kubeContext)
				if activeWorkspace.Connected {
					targetOptions, err = applyWorkspaceDefaultsWithConnection(
						targetOptions,
						activeWorkspace.Workspace,
						name,
						connection,
					)
					if err != nil {
						return err
					}
				} else if strings.TrimSpace(targetOptions.workspace) == "" && targetOptions.dryRun != "client" {
					discovered, derr := discoverPrimaryWorkspace(cmd, targetOptions.kubeContext)
					if derr != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not resolve this cluster's workspace automatically: %v\n", derr)
					} else {
						targetOptions.workspace = discovered.Metadata.Name
					}
				}
				if !activeWorkspace.Connected && targetOptions.workspace != "" {
					workspaceStatus, err := fetchRunWorkspace(
						cmd,
						targetOptions.kubeContext,
						systemNamespaceForConnection(cmd, connection),
						targetOptions.workspace,
					)
					if err != nil {
						return err
					}
					targetOptions, err = applyWorkspaceDefaultsWithConnection(targetOptions, workspaceStatus, name, connection)
					if err != nil {
						return err
					}
				}
				if strings.TrimSpace(targetOptions.namespace) == "" {
					targetOptions.namespace = strings.TrimSpace(connection.Namespace)
				}
				targetOptions, err = resolveClusterRunWorkloadProfile(cmd.Context(), targetOptions)
				if err != nil {
					return err
				}
			}
			if targetOptions.dryRun == "client" && strings.TrimSpace(targetOptions.serviceAccountName) == "" {
				targetOptions.serviceAccountName = clientDryRunServiceAccountPlaceholder
				fmt.Fprintln(
					cmd.ErrOrStderr(),
					"client dry-run resolved workload policy but leaves the service account as a placeholder; use --dry-run=server to resolve live submission defaults",
				)
			}
			if uniqueName {
				engine, err := resolveDirectRunEngine(targetOptions)
				if err != nil {
					return err
				}
				unique, err := uniqueRunName(name, engine, targetOptions.nodes)
				if err != nil {
					return err
				}
				if !outputExplicit && targetOptions.workspaceResultScope != "" && name != "" && targetOptions.output == path.Join(targetOptions.workspaceResultScope, name) {
					targetOptions.output = path.Join(targetOptions.workspaceResultScope, unique)
				}
				name = unique
			}
			if err := validateRunDispatchOptions(targetOptions); err != nil {
				return err
			}
			if targetOptions.metricsOffloadEnabled && strings.TrimSpace(targetOptions.metricsSessionID) == "" {
				targetOptions.metricsSessionID, err = newMetricsSessionID()
				if err != nil {
					return err
				}
			}
			if err := ensureArtifactPublicationID(targetOptions.outputPublish, &targetOptions.artifactPublicationID); err != nil {
				return err
			}
			captureCommand := buildRunCaptureCommand(cmd, name, targetOptions.nameFromConfig, resolvedConfigPath)
			target, err := resolveRunTarget(targetOptions, name)
			if err != nil {
				return err
			}
			if err := executeRunTarget(cmd, target, captureCommand, targetOptions.experiment); err != nil {
				return err
			}
			if targetOptions.maxRetries > 0 && targetOptions.dryRun == "" {
				retryDispatch := targetOptions
				retryDispatch.namespace = target.namespace()
				retryNS := retryDispatch.namespace
				return retryLoop(cmd, retryLoopOptions{
					name:           name,
					namespace:      retryNS,
					kubeContext:    targetOptions.kubeContext,
					configPath:     resolvedConfigPath,
					maxRetries:     targetOptions.maxRetries,
					retryOn:        targetOptions.retryOn,
					checkpointPath: targetOptions.checkpointPath,
					backoffInitial: targetOptions.backoffInitial,
					backoffMax:     targetOptions.backoffMax,
					cleanup: managerCleanupOptions{
						Timeout:  defaultManagerCleanupTimeout,
						Interval: defaultManagerCleanupInterval,
					},
					dispatch: retryDispatch,
				})
			}
			return nil
		},
	}

	cmd.Flags().StringVarP(&configPath, "config", "c", "", "explicit Tau experiment config (default: tau.yaml; named targets use tau/TARGET.yaml)")
	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "namespace (default: config, connection, workspace, or workload profile)")
	cmd.Flags().StringVar(&workspace, "workspace", "", "TauWorkspace name to use for namespace, queue, priority, output, and workload identity defaults")
	cmd.Flags().StringVar(&kubeContext, "context", defaultKubeContext(), kubeContextHelp())
	cmd.Flags().StringVar(&dryRun, "dry-run", "", "client|server (default: actually apply)")
	cmd.Flags().StringVar(&keyVault, "key-vault", "", "Azure Key Vault name for runtime.env_kv secret references")
	cmd.Flags().StringVar(&kvTenantID, "tenant-id", "", "Azure AD tenant ID for Key Vault workload identity")
	cmd.Flags().StringVar(&kvClientID, "workload-identity-client-id", "", "Managed identity client ID for Key Vault workload identity")
	cmd.Flags().StringVar(&serviceAccountName, "service-account", "", "pod ServiceAccount for workload cloud identity (overrides the TauWorkspace default; authorization remains server-side)")
	cmd.Flags().BoolVar(&replace, "replace", false, "delete an existing finished (Complete/Failed) workload with the same name before submitting")
	cmd.Flags().BoolVar(&uniqueName, "unique-name", false, "append a short unique suffix to the run name before rendering and submitting")
	cmd.PersistentFlags().StringVar(&projectName, "project", "", "Tau project name from the repository's tau.projects.yaml")
	cmd.PersistentFlags().StringVar(&systemNamespace, "system-namespace", defaultSystemNamespace(), systemNamespaceHelp())

	cmd.AddCommand(newRunValidateCmd(), newRunSchemaCmd(), newRunExplainConfigCmd(), newRunGetCmd(), newRunListCmd(), newRunStatusCmd(), newRunLogsCmd(), newRunCancelCmd(), newRunResumeCmdWithConnectionFactory(connectionFactory), newRunHistoryCmd())
	return cmd
}

func resolveRunTarget(o unresolvedRunOptions, name string) (resolvedRunTarget, error) {
	if err := ensureSubmissionID(&o); err != nil {
		return nil, err
	}
	if o.file != "" {
		return resolveManagedRunTarget(o, name)
	}
	return resolveDirectRunTarget(o, name)
}

func resolveManagedRunTarget(o unresolvedRunOptions, name string) (resolvedRunTarget, error) {
	if o.outputPublish != "" {
		return nil, fmt.Errorf("storage.publish is not supported for managed workflow configs")
	}
	if o.hotSize != "" {
		return nil, fmt.Errorf("storage.hot_size is not supported for managed workflow configs")
	}
	if name != "" && !o.nameFromConfig {
		return nil, fmt.Errorf("managed workflow configs take the run name from the config file; remove positional NAME")
	}
	managed, err := newRunManagedWorkflowRequest(o)
	if err != nil {
		return nil, err
	}
	return &managed, nil
}

type directRunEngine string

const (
	directRunEngineJob    directRunEngine = runconfig.EngineJob
	directRunEngineRayJob directRunEngine = runconfig.EngineRayJob
)

var (
	directWorkloadKindAliases = map[string]directRunEngine{
		"":          "",
		"job":       directRunEngineJob,
		"ray":       directRunEngineRayJob,
		"rayjob":    directRunEngineRayJob,
		"ray-train": directRunEngineRayJob,
		"ray_train": directRunEngineRayJob,
	}
	directRunResolvers = map[directRunEngine]func(unresolvedRunOptions, string) (resolvedRunTarget, error){
		directRunEngineJob:    resolveJobRunTarget,
		directRunEngineRayJob: resolveRayJobRunTarget,
	}
)

func resolveDirectRunTarget(o unresolvedRunOptions, name string) (resolvedRunTarget, error) {
	if len(o.envKV) > 0 || o.keyVault != "" || o.kvTenantID != "" || o.kvClientID != "" {
		return nil, fmt.Errorf("runtime.env_kv is only supported for workflow.file managed configs; direct Job/RayJob configs must remove runtime.env_kv or use workflow.file")
	}
	if err := ensureArtifactPublicationID(o.outputPublish, &o.artifactPublicationID); err != nil {
		return nil, err
	}
	engine, err := resolveDirectRunEngine(o)
	if err != nil {
		return nil, err
	}
	if err := runconfig.ValidateRunName(name, string(engine), o.nodes); err != nil {
		return nil, err
	}
	if err := validateDirectMetricsOffloadDispatch(o, engine); err != nil {
		return nil, err
	}
	return directRunResolvers[engine](o, name)
}

func resolveRayJobRunTarget(o unresolvedRunOptions, name string) (resolvedRunTarget, error) {
	if o.jobGPUs != nil {
		return nil, fmt.Errorf("compute.gpus is only supported for engine: job; use compute.gpus_per_worker for RayJob")
	}
	if o.nodes > 1 {
		return nil, fmt.Errorf("execution.nodes > 1 requires engine: job; cannot combine with RayJob dispatch")
	}
	rayjob, err := newRunRayJobRequest(o, name)
	if err != nil {
		return nil, err
	}
	return &rayjob, nil
}

func resolveJobRunTarget(o unresolvedRunOptions, name string) (resolvedRunTarget, error) {
	if err := validateExplicitJobRunConfig(o); err != nil {
		return nil, err
	}
	if o.metricsOffloadEnabled && strings.TrimSpace(o.metricsSessionID) == "" {
		metricsSessionID, err := newMetricsSessionID()
		if err != nil {
			return nil, err
		}
		o.metricsSessionID = metricsSessionID
	}
	job, err := newRunJobRequest(o, name)
	if err != nil {
		return nil, err
	}
	return &job, nil
}

func uniqueRunName(base string, engine directRunEngine, nodes int) (string, error) {
	trimmed := strings.TrimSpace(base)
	if trimmed == "" {
		return "", fmt.Errorf("--unique-name requires a run name (set name in config or pass positional NAME)")
	}
	var randBytes [2]byte
	if _, err := cryptorand.Read(randBytes[:]); err != nil {
		return "", fmt.Errorf("generate unique run name suffix: %w", err)
	}
	suffix := fmt.Sprintf("-%s-%s", time.Now().UTC().Format("060102150405"), hex.EncodeToString(randBytes[:]))
	maxLen := runconfig.MaxJobRunNameLength
	if engine == directRunEngineRayJob {
		maxLen = runconfig.MaxRayJobRunNameLength
	} else if nodes > 1 {
		maxLen = runconfig.MaxMultiNodeJobRunNameLength
	}
	if maxPrefix := maxLen - len(suffix); len(trimmed) > maxPrefix {
		trimmed = trimmed[:maxPrefix]
	}
	candidate := strings.TrimRight(trimmed, "-.") + suffix
	if err := runconfig.ValidateRunName(candidate, string(engine), nodes); err != nil {
		return "", err
	}
	return candidate, nil
}

func newMetricsSessionID() (string, error) {
	var value [12]byte
	if _, err := cryptorand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate metrics session ID: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}

func ensureSubmissionID(options *unresolvedRunOptions) error {
	return ensureSubmissionIDValue(options.dryRun, &options.submissionID)
}

func ensureSubmissionIDValue(dryRun string, submissionID *string) error {
	if dryRun != "" || strings.TrimSpace(*submissionID) != "" {
		return nil
	}
	generated, err := newMetricsSessionID()
	if err != nil {
		return fmt.Errorf("generate submission ID: %w", err)
	}
	*submissionID = generated
	return nil
}

func ensureArtifactPublicationID(outputPublish string, artifactPublicationID *string) error {
	if outputPublish != artifactpublish.ModeStaged || strings.TrimSpace(*artifactPublicationID) != "" {
		return nil
	}
	publicationID, err := newMetricsSessionID()
	if err != nil {
		return err
	}
	*artifactPublicationID = publicationID
	return nil
}

func validateDirectMetricsOffloadDispatch(o unresolvedRunOptions, engine directRunEngine) error {
	if !o.metricsOffloadEnabled {
		return nil
	}
	if engine == directRunEngineJob && o.nodes > 1 {
		return fmt.Errorf("metrics.offload.enabled requires a single Job pod; execution.nodes must be unset or 1")
	}
	if strings.TrimSpace(o.script) == "" {
		return fmt.Errorf("metrics.offload.enabled requires run.entrypoint so Tau can record the workload exit status")
	}
	return nil
}

func resolveDirectRunEngine(o unresolvedRunOptions) (directRunEngine, error) {
	engineName := strings.ToLower(strings.TrimSpace(o.engine))
	normalizedEngine, err := runconfig.NormalizeEngine(engineName)
	if err != nil {
		return "", err
	}
	engine := directRunEngine(normalizedEngine)
	workloadKind := strings.ToLower(strings.TrimSpace(o.workloadKind))
	kindEngine, ok := directWorkloadKindAliases[workloadKind]
	if !ok {
		return "", fmt.Errorf("workload_kind must be one of: job, rayjob for non-managed run configs")
	}
	if engine != "" && kindEngine != "" && engine != kindEngine {
		return "", fmt.Errorf("engine=%s conflicts with workload_kind=%s", engineName, workloadKind)
	}
	explicit := firstNonEmpty(string(engine), string(kindEngine))
	if explicit != "" {
		return directRunEngine(explicit), nil
	}
	if o.workers > 1 || o.gpusPerWorker != 1 || o.gpusPerWorkerExplicit || len(o.runtimePip) > 0 {
		return directRunEngineRayJob, nil
	}
	return directRunEngineJob, nil
}

func validateExplicitJobRunConfig(o unresolvedRunOptions) error {
	intent := dispatchIntent(o)
	if o.workers > 1 {
		return fmt.Errorf("%s cannot set compute.workers=%d; use engine: rayjob or remove compute.workers", intent, o.workers)
	}
	if o.gpusPerWorkerExplicit {
		return fmt.Errorf("%s cannot set compute.gpus_per_worker; use compute.gpus for a direct Job or switch to engine: rayjob", intent)
	}
	if len(o.runtimePip) > 0 {
		return fmt.Errorf("%s cannot set runtime.pip; use engine: rayjob or bake dependencies into the image", intent)
	}
	for field, value := range map[string]string{
		"compute.head_cpu_request":      o.headCPURequest,
		"compute.head_memory_request":   o.headMemoryRequest,
		"compute.head_cpu_limit":        o.headCPULimit,
		"compute.head_memory_limit":     o.headMemoryLimit,
		"compute.worker_cpu_request":    o.workerCPURequest,
		"compute.worker_memory_request": o.workerMemoryRequest,
		"compute.worker_cpu_limit":      o.workerCPULimit,
		"compute.worker_memory_limit":   o.workerMemoryLimit,
	} {
		if strings.TrimSpace(value) != "" {
			return fmt.Errorf("%s cannot set %s; jobs are single-pod, so use compute.cpu_request, compute.memory_request, compute.cpu_limit, and compute.memory_limit or switch to engine: rayjob", intent, field)
		}
	}
	if o.nodes > 1 && strings.ToLower(strings.TrimSpace(o.launcher)) != "torchrun" {
		return fmt.Errorf("%s with execution.nodes=%d requires execution.launcher=torchrun", intent, o.nodes)
	}
	if strings.TrimSpace(o.migProfile) != "" {
		return fmt.Errorf("%s cannot set compute.mig_profile; switch to engine: rayjob", intent)
	}
	gpuResourceMode, err := manifest.NormalizeGPUResourceMode(o.gpuResourceMode)
	if err != nil {
		return fmt.Errorf("%s has invalid compute.gpu_resource_mode: %w", intent, err)
	}
	if gpuResourceMode != manifest.GPUResourceModeDevicePlugin {
		return fmt.Errorf("%s cannot use compute.gpu_resource_mode=%q; direct Jobs support device-plugin GPUs", intent, o.gpuResourceMode)
	}
	if o.jobGPUs == nil {
		shape := strings.TrimSpace(o.shape)
		if shape == "" {
			return fmt.Errorf("%s has no resolved GPU cardinality; select a ready TauCluster workload profile or set compute.gpus for local config validation", intent)
		}
		if _, ok, err := runtopology.GPUCountFromShape(shape); err != nil {
			return fmt.Errorf("policy.shape: %w", err)
		} else if !ok {
			return fmt.Errorf("policy.shape %q does not prove a direct Job GPU count; set compute.gpus explicitly", shape)
		}
	}
	return nil
}

func dispatchIntent(o unresolvedRunOptions) string {
	parts := make([]string, 0, 2)
	if engine := strings.TrimSpace(o.engine); engine != "" {
		parts = append(parts, "engine="+engine)
	}
	if workloadKind := strings.TrimSpace(o.workloadKind); workloadKind != "" {
		parts = append(parts, "workload_kind="+workloadKind)
	}
	if len(parts) == 0 {
		return "implicit dispatch"
	}
	return strings.Join(parts, "/")
}

func executeRunTarget(parent *cobra.Command, target resolvedRunTarget, captureCommand string, experiment runExperimentMetadata) error {
	ctx := withRunExperimentMetadata(parent.Context(), experiment)
	if target == nil {
		return fmt.Errorf("resolved run target has no executor")
	}
	return target.execute(ctx, parent.OutOrStdout(), parent.ErrOrStderr(), captureCommand)
}

func buildRunCaptureCommand(cmd *cobra.Command, name string, nameFromConfig bool, configPath string) string {
	parts := strings.Fields(cmd.CommandPath())
	if name != "" && !nameFromConfig {
		parts = append(parts, name)
	}
	if configPath != "" {
		parts = append(parts, "--config", configPath)
	}
	for _, flagName := range []string{"namespace", "context", "dry-run"} {
		flag := cmd.Flags().Lookup(flagName)
		if flag == nil || !flag.Changed {
			continue
		}
		parts = append(parts, "--"+flagName, flag.Value.String())
	}
	return experiment.RedactCommandArgs(parts)
}
