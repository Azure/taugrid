// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Azure/taugrid/cli/internal/storage"
	"github.com/Azure/taugrid/core/envspec"
	"github.com/Azure/taugrid/core/experiment"
	"github.com/Azure/taugrid/core/runconfig"
)

var defaultRunConfigFiles = runconfig.DefaultFiles

type runInputDiscovery struct {
	ConfigPath     string
	ExplicitConfig bool
}

func discoverRunInput(startDir, explicit, target string) (runInputDiscovery, error) {
	if strings.TrimSpace(startDir) == "" {
		var err error
		startDir, err = os.Getwd()
		if err != nil {
			return runInputDiscovery{}, fmt.Errorf("get current directory: %w", err)
		}
	}
	if strings.TrimSpace(explicit) != "" {
		checkPath := explicit
		if !filepath.IsAbs(checkPath) {
			checkPath = filepath.Join(startDir, checkPath)
		}
		if _, err := os.Stat(checkPath); err != nil {
			return runInputDiscovery{}, fmt.Errorf("--config %s: %w", explicit, err)
		}
		return runInputDiscovery{ConfigPath: filepath.Clean(explicit), ExplicitConfig: true}, nil
	}
	target = strings.TrimSpace(target)
	if target != "" {
		if err := validateRunTargetName(target); err != nil {
			return runInputDiscovery{}, err
		}
		var matches []string
		for _, extension := range []string{".yaml", ".yml"} {
			candidate := filepath.Join(startDir, "tau", target+extension)
			if _, err := os.Stat(candidate); err == nil {
				matches = append(matches, candidate)
			} else if !os.IsNotExist(err) {
				return runInputDiscovery{}, fmt.Errorf("check %s: %w", candidate, err)
			}
		}
		if len(matches) > 1 {
			return runInputDiscovery{}, fmt.Errorf(
				"run target %q has both tau/%s.yaml and tau/%s.yml; keep exactly one extension",
				target,
				target,
				target,
			)
		}
		if len(matches) == 1 {
			return runInputDiscovery{ConfigPath: matches[0]}, nil
		}
		return runInputDiscovery{}, fmt.Errorf("run target %q not found; expected tau/%s.yaml or pass --config", target, target)
	}
	for _, candidate := range defaultRunConfigFiles {
		path := filepath.Join(startDir, candidate)
		if _, err := os.Stat(path); err == nil {
			return runInputDiscovery{ConfigPath: path}, nil
		} else if !os.IsNotExist(err) {
			return runInputDiscovery{}, fmt.Errorf("check %s: %w", path, err)
		}
	}
	return runInputDiscovery{}, nil
}

func discoverRunConfig(explicit string) (string, bool, error) {
	discovery, err := discoverRunInput("", explicit, "")
	if err != nil {
		return "", strings.TrimSpace(explicit) != "", err
	}
	return discovery.ConfigPath, discovery.ExplicitConfig, nil
}

func loadRunConfig(path string) (unresolvedRunOptions, string, error) {
	return loadRunConfigWithEnv(path, nil)
}

func loadRunConfigWithEnv(path string, envOverrides []string) (unresolvedRunOptions, string, error) {
	_, options, name, warnings, err := readRunConfigWithEnv(path, envOverrides)
	if err != nil {
		return unresolvedRunOptions{}, "", err
	}
	emitConfigWarnings(os.Stderr, warnings)
	return options, name, nil
}

func emitConfigWarnings(w io.Writer, warnings []string) {
	for _, warning := range warnings {
		fmt.Fprintln(w, warning)
	}
}

func readRunConfig(path string) (runconfig.Config, unresolvedRunOptions, string, []string, error) {
	return readRunConfigWithEnv(path, nil)
}

func readRunConfigWithEnv(path string, envOverrides []string) (runconfig.Config, unresolvedRunOptions, string, []string, error) {
	overrides, err := parseRunEnvOverrides(envOverrides)
	if err != nil {
		return runconfig.Config{}, unresolvedRunOptions{}, "", nil, err
	}
	cfg, warnings, err := runconfig.LoadWithDiagnostics(path)
	if err != nil {
		return runconfig.Config{}, unresolvedRunOptions{}, "", nil, err
	}
	cfg, err = mergeRunEnvOverrides(cfg, overrides)
	if err != nil {
		return runconfig.Config{}, unresolvedRunOptions{}, "", nil, err
	}
	engine := firstNonEmpty(cfg.Run.Engine, cfg.Engine)
	if err := cfg.ValidateExecution(engine); err != nil {
		return runconfig.Config{}, unresolvedRunOptions{}, "", nil, err
	}
	opts, err := configToDispatch(cfg, path)
	if err != nil {
		return runconfig.Config{}, unresolvedRunOptions{}, "", nil, err
	}
	opts.configHash, err = runConfigHash(cfg, path, opts.file, overrides)
	if err != nil {
		return runconfig.Config{}, unresolvedRunOptions{}, "", nil, fmt.Errorf("hash %s: %w", path, err)
	}
	return cfg, opts, firstNonEmpty(cfg.Run.Name, cfg.Name), warnings, nil
}

func parseRunEnvOverrides(raw []string) (map[string]string, error) {
	overrides, err := parseEnvKV(raw)
	if err != nil {
		return nil, err
	}
	if len(overrides) == 0 {
		return nil, nil
	}
	if _, err := envspec.Merge(envspec.FromMap(overrides)); err != nil {
		return nil, fmt.Errorf("--env: %w", err)
	}
	return overrides, nil
}

func mergeRunEnvOverrides(cfg runconfig.Config, overrides map[string]string) (runconfig.Config, error) {
	if len(overrides) == 0 {
		return cfg, nil
	}
	merged := make(map[string]string, len(cfg.Runtime.Env)+len(overrides))
	for key, value := range cfg.Runtime.Env {
		merged[key] = value
	}
	for key, value := range overrides {
		merged[key] = value
	}
	cfg.Runtime.Env = merged
	if err := cfg.Runtime.ValidateEnvSecrets(); err != nil {
		return runconfig.Config{}, err
	}
	if err := cfg.Runtime.ValidateEnvKV(); err != nil {
		return runconfig.Config{}, err
	}
	if !cfg.LooksLikeManagedWorkflow() && strings.TrimSpace(cfg.Workflow.File) == "" {
		if err := cfg.Runtime.ValidateReservedEnvKeys(cfg.Execution.AllowNCCLOverride); err != nil {
			return runconfig.Config{}, err
		}
	} else {
		if err := (runconfig.Runtime{Env: overrides}).ValidateReservedEnvKeys(true); err != nil {
			return runconfig.Config{}, err
		}
	}
	if err := runconfig.ValidateLiteralEnvPayloads(cfg.Runtime.Env); err != nil {
		return runconfig.Config{}, err
	}
	return cfg, nil
}

func runConfigHash(cfg runconfig.Config, path, manifestPath string, envOverrides map[string]string) (string, error) {
	if strings.TrimSpace(cfg.Workflow.File) != "" {
		wrapperHash, err := cfg.Hash()
		if err != nil {
			return "", err
		}
		manifestHash, err := experiment.HashFile(manifestPath)
		if err != nil {
			return "", err
		}
		return experiment.HashJSON(struct {
			Wrapper  string `json:"wrapper"`
			Manifest string `json:"manifest"`
		}{Wrapper: wrapperHash, Manifest: manifestHash})
	}
	if cfg.LooksLikeManagedWorkflow() {
		manifestHash, err := experiment.HashFile(path)
		if err != nil {
			return "", err
		}
		if len(envOverrides) == 0 {
			return manifestHash, nil
		}
		return experiment.HashJSON(struct {
			Manifest string            `json:"manifest"`
			Env      map[string]string `json:"env"`
		}{Manifest: manifestHash, Env: envOverrides})
	}
	return cfg.Hash()
}

func configToDispatch(c runconfig.Config, configPath string) (unresolvedRunOptions, error) {
	o := defaultRunDispatchOptions()
	baseDir := filepath.Dir(configPath)
	engine, err := runconfig.NormalizeEngine(firstNonEmpty(c.Run.Engine, c.Engine))
	if err != nil {
		return unresolvedRunOptions{}, err
	}
	o.engine = engine
	entrypoint := firstNonEmpty(c.Run.Entrypoint, c.Run.Script, c.Entrypoint, c.Script)
	if c.Run.Source != nil {
		source := *c.Run.Source
		if source.Dir != "" {
			source.Dir = configRelativePath(baseDir, source.Dir)
		}
		o.source = &source
		o.script = strings.TrimSpace(entrypoint)
	} else {
		o.script = configRelativePath(baseDir, entrypoint)
	}
	if c.Run.TTLSecondsAfterFinished != nil {
		o.ttlSecondsAfterFinished = *c.Run.TTLSecondsAfterFinished
		o.ttlExplicit = true
	}
	if mainScript := firstNonEmpty(c.Run.MainScript, c.Workflow.MainScript, c.Workflow.Script); mainScript != "" {
		o.mainScript = configRelativePath(baseDir, mainScript)
	} else {
		o.mainScript = o.script
	}
	o.image = firstNonEmpty(c.Runtime.Image, c.Run.Image, c.Image)
	o.file = configRelativePath(baseDir, c.Workflow.File)
	if o.file == "" && c.LooksLikeManagedWorkflow() {
		o.file = configPath
	}

	o.namespace = c.Policy.Namespace
	o.workspace = c.Policy.Workspace
	o.profileName = c.Policy.Profile
	o.profileNameExplicit = strings.TrimSpace(c.Policy.Profile) != ""
	o.queue = c.Policy.Queue
	o.team = c.Policy.Team
	o.lane = c.Policy.Lane
	o.gpuClass = c.Policy.GPUClass
	o.mode = c.Policy.Mode
	o.topology = c.Policy.Topology
	o.shape = c.Policy.Shape
	o.priorityTier = firstNonEmpty(c.Policy.PriorityTier, c.Policy.Priority)
	o.workloadProfileSnapshot = configRelativePath(baseDir, c.Policy.WorkloadProfileSnapshot)
	o.workloadPriorityClass = c.Policy.WorkloadPriorityClass
	o.podPriorityClass = c.Policy.PodPriorityClass
	o.podPreemptionPolicy = c.Policy.PodPreemptionPolicy
	o.nodeSelectors = mapToKeyValueList(c.Policy.NodeSelector)
	o.clearNodeSelector = c.Policy.ClearNodeSelector
	o.explicitPolicyFields = map[string]bool{
		"queue":                      strings.TrimSpace(c.Policy.Queue) != "",
		"mode":                       strings.TrimSpace(c.Policy.Mode) != "",
		"topology":                   strings.TrimSpace(c.Policy.Topology) != "",
		"workload_priority_class":    strings.TrimSpace(c.Policy.WorkloadPriorityClass) != "",
		"pod_priority_class":         strings.TrimSpace(c.Policy.PodPriorityClass) != "",
		"priority_tier":              strings.TrimSpace(firstNonEmpty(c.Policy.PriorityTier, c.Policy.Priority)) != "",
		"shape":                      strings.TrimSpace(c.Policy.Shape) != "",
		"gpu_class":                  strings.TrimSpace(c.Policy.GPUClass) != "",
		"node_selector":              len(c.Policy.NodeSelector) > 0,
		"clear_node_selector":        c.Policy.ClearNodeSelector,
		"disable_default_priorities": c.Policy.DisableDefaultPriorities != nil,
	}
	if c.Policy.DisableDefaultPriorities != nil {
		o.disableDefaultPriorities = *c.Policy.DisableDefaultPriorities
		o.disablePrioritiesExplicit = true
	}

	o.dataPVC = c.Storage.DataPVC
	o.resultPVC = c.Storage.ResultPVC
	o.output = c.Storage.Output
	o.outputPublish = c.Storage.Publish
	o.checkpointArtifact = c.Storage.Checkpoint
	o.hotSize = c.Storage.HotSize
	o.volumeSpecs = append([]string{}, c.Storage.Volumes...)
	o.mountSpecs = append([]string{}, c.Storage.Mounts...)
	o.imageAssets = append([]runconfig.ImageAsset{}, c.Storage.ImageAssets...)

	if c.Compute.Workers != nil {
		o.workers = *c.Compute.Workers
		o.workersExplicit = true
	}
	if c.Compute.GPUs != nil {
		gpus := *c.Compute.GPUs
		o.jobGPUs = &gpus
		o.jobGPUsExplicit = true
	}
	if c.Compute.GPUsPerWorker != nil {
		o.gpusPerWorker = *c.Compute.GPUsPerWorker
		o.gpusPerWorkerExplicit = true
	}
	if c.Compute.CPUWorkers != nil {
		o.cpuWorkers = *c.Compute.CPUWorkers
	}
	o.workloadKind = firstNonEmpty(c.Workflow.WorkloadKind, c.Run.WorkloadKind, c.Compute.WorkloadKind)
	o.gpuResourceMode = c.Compute.GPUResourceMode
	o.migProfile = c.Compute.MIGProfile
	o.cpuRequest = c.Compute.CPURequest
	o.memoryRequest = c.Compute.MemoryRequest
	o.cpuLimit = c.Compute.CPULimit
	o.memoryLimit = c.Compute.MemoryLimit
	o.headCPURequest = c.Compute.HeadCPURequest
	o.headMemoryRequest = c.Compute.HeadMemRequest
	o.headCPULimit = c.Compute.HeadCPULimit
	o.headMemoryLimit = c.Compute.HeadMemLimit
	o.workerCPURequest = c.Compute.WorkerCPUReq
	o.workerMemoryRequest = c.Compute.WorkerMemReq
	o.workerCPULimit = c.Compute.WorkerCPULimit
	o.workerMemoryLimit = c.Compute.WorkerMemLimit
	o.runtimePip = append([]string{}, c.Runtime.Pip...)
	o.shmSize = c.Runtime.ShmSize
	o.env = mapToKeyValueList(c.Runtime.Env)
	o.envSecrets = mapToKeyValueList(c.Runtime.EnvSecret)
	o.envKV = mapToKeyValueList(c.Runtime.EnvKV)
	o.securityMode = strings.TrimSpace(c.Runtime.Security.Mode)
	o.rdma = c.Runtime.RDMA

	o.upstreamCheckpoint = c.Workflow.UpstreamCheckpoint
	o.secretPayloadPath = configRelativePath(baseDir, c.Workflow.SecretPayload)
	o.extraScripts = configRelativeExtraScripts(baseDir, c.Workflow.ExtraScripts)
	o.configDir = baseDir
	workingDir, err := resolveConfigWorkingDirectory(c, baseDir)
	if err != nil {
		return unresolvedRunOptions{}, err
	}
	o.workingDir = workingDir
	if c.Run.SmokePairs != nil {
		o.smokePairs = *c.Run.SmokePairs
	}
	if c.Workflow.SmokePairs != nil {
		o.smokePairs = *c.Workflow.SmokePairs
	}

	o.profiler = c.Profiler.Mode
	o.profileRank = c.Profiler.Rank
	o.profileWarmup = c.Profiler.Warmup
	o.profileDuration = c.Profiler.Duration
	o.experiment = runConfigExperimentMetadata(c.Experiment)
	if !c.LooksLikeManagedWorkflow() {
		o.metricsHistory = append([]string{}, c.Metrics.History...)
		o.metricsOffloadEnabled = c.Metrics.Offload.Enabled
		o.metricsOffloadRuntime = strings.TrimSpace(c.Metrics.Offload.Runtime)
		o.metricsOffloadImage = strings.TrimSpace(c.Metrics.Offload.Image)
		o.metricsOffloadOut = strings.TrimSpace(c.Metrics.Offload.Out)
		o.metricsOffloadDeliveryMode = strings.TrimSpace(c.Metrics.Offload.DeliveryMode)
		o.metricsOffloadADXClusterURI = strings.TrimSpace(c.Metrics.Offload.ADXClusterURI)
		o.metricsOffloadADXDatabase = strings.TrimSpace(c.Metrics.Offload.ADXDatabase)
		o.metricsOffloadADXTable = strings.TrimSpace(c.Metrics.Offload.ADXTable)
		o.metricsOffloadADXMapping = strings.TrimSpace(c.Metrics.Offload.ADXMapping)
		o.metricsOffloadADXClientID = strings.TrimSpace(c.Metrics.Offload.ADXClientID)
		o.metricsOffloadADXMaxAttempts = c.Metrics.Offload.ADXMaxAttempts
		o.metricsOffloadADXRetryBackoff = strings.TrimSpace(c.Metrics.Offload.ADXRetryBackoff)
		o.metricsOffloadADXFinalStatusTimeout = strings.TrimSpace(c.Metrics.Offload.ADXFinalStatusTimeout)
	}

	if c.Execution.Launcher != nil {
		o.launcher = *c.Execution.Launcher
	}
	if c.Execution.ProcessesPerNode != nil {
		o.processesPerNode = *c.Execution.ProcessesPerNode
	}
	if c.Execution.Nodes != nil {
		o.nodes = *c.Execution.Nodes
		o.nodesExplicit = true
	}
	o.tuneMetric = c.Execution.Metric
	o.tuneMode = c.Execution.Mode
	if c.Execution.NumSamples != nil {
		o.tuneNumSamples = *c.Execution.NumSamples
	}
	if c.Execution.MaxConcurrentTrials != nil {
		o.tuneMaxConcurrentTrials = *c.Execution.MaxConcurrentTrials
	}
	if len(c.Execution.Configs) > 0 {
		o.configs = c.Execution.Configs
		effectiveLauncher := o.launcher
		if effectiveLauncher == "" && strings.EqualFold(o.engine, "ray") {
			effectiveLauncher = "ray-train"
		}
		if effectiveLauncher == "ray-tune" {
			raw, err := json.Marshal(c.Execution.Configs)
			if err != nil {
				return unresolvedRunOptions{}, fmt.Errorf("execution.configs: %w", err)
			}
			o.tuneParamSpace = string(raw)
		}
	}
	o.allowNCCLOverride = c.Execution.AllowNCCLOverride

	o.maxRetries = c.Resilience.MaxRetries
	o.retryOn = append([]string{}, c.Resilience.RetryOn...)
	o.checkpointPath = c.Resilience.CheckpointPath
	if c.Resilience.BackoffInitial.Duration > 0 {
		o.backoffInitial = c.Resilience.BackoffInitial.Duration
	} else {
		o.backoffInitial = 30 * time.Second
	}
	if c.Resilience.BackoffMax.Duration > 0 {
		o.backoffMax = c.Resilience.BackoffMax.Duration
	} else {
		o.backoffMax = 5 * time.Minute
	}
	if len(o.retryOn) == 0 && o.maxRetries > 0 {
		o.retryOn = []string{"Preempted", "Evicted"}
	}

	return o, nil
}

func runConfigExperimentMetadata(e runconfig.Experiment) runExperimentMetadata {
	return runconfig.ExperimentRunMetadata(e)
}

func resolveConfigWorkingDirectory(c runconfig.Config, baseDir string) (dispatchWorkingDir, error) {
	rayProjectDir := strings.TrimSpace(c.Run.WorkingDir)
	jobContainerDir := strings.TrimSpace(c.Runtime.WorkingDir)
	if rayProjectDir != "" && jobContainerDir != "" {
		return dispatchWorkingDir{}, fmt.Errorf(
			"runtime.working_dir and run.working_dir cannot be used together; runtime.working_dir sets a Job container path while run.working_dir ships a local project through Ray",
		)
	}
	if jobContainerDir != "" {
		return jobContainerWorkingDirectory(c.Runtime.WorkingDir), nil
	}
	if rayProjectDir != "" {
		return rayProjectWorkingDirectory(
			configRelativePath(baseDir, c.Run.WorkingDir),
			c.Run.WorkingDirExcludes,
		), nil
	}
	return dispatchWorkingDir{}, nil
}

func configRelativePath(baseDir, value string) string {
	if strings.TrimSpace(value) == "" || filepath.IsAbs(value) {
		return value
	}
	return filepath.Clean(filepath.Join(baseDir, value))
}

func defaultRunOutputPath(name string) string {
	return path.Join(storage.DurableCheckpointsDir, "workflows", name)
}

func configRelativeExtraScripts(baseDir string, values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		pathPart, dest, hasDest := strings.Cut(value, ":")
		resolved := configRelativePath(baseDir, pathPart)
		if hasDest {
			resolved += ":" + dest
		}
		out = append(out, resolved)
	}
	return out
}

func mapToKeyValueList(values map[string]string) []string {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, key+"="+values[key])
	}
	return out
}
