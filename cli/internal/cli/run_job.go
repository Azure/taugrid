// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/taugrid/cli/internal/artifactpublish"
	"github.com/Azure/taugrid/cli/internal/jobrender"
	"github.com/Azure/taugrid/cli/internal/metricsoffload"
	"github.com/Azure/taugrid/cli/internal/secretpreflight"
	"github.com/Azure/taugrid/cli/internal/storage"
	"github.com/Azure/taugrid/core/experiment"
	"github.com/Azure/taugrid/core/exptelemetry"
	"github.com/Azure/taugrid/core/kube"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/runconfig"
	runtopology "github.com/Azure/taugrid/core/topology"
	"github.com/Azure/taugrid/core/workloadmeta"
)

type runJobRequest struct {
	Name    string
	Options resolvedRunJobOptions
}

const (
	directMetricsReadyFile              = "/var/run/tau/metrics-ready"
	directMetricsDoneFile               = "/var/run/tau/metrics-done"
	clientDryRunSourceDigestPlaceholder = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	sourceImageBase                     = "busybox:1.36.1@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662"
	sourceImagePlatforms                = "linux/amd64,linux/arm64"
	sourceImageStagePath                = "/tau-stage"
)

var newRunJobKubeRunner = func(kubeContext string) runSubmissionCleanupRunner {
	return newKubernetesRunSubmissionRunner(kube.New(kubeContext))
}

var runSourceImageDocker = func(ctx context.Context, stdout, stderr io.Writer, args []string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func sourceImageDockerfile(sourcePath, entrypoint string) (string, error) {
	if err := runconfig.ValidateLocalSourcePath(sourcePath); err != nil {
		return "", err
	}
	if strings.TrimSpace(entrypoint) == "" {
		return "", fmt.Errorf("run.source.dir requires entrypoint")
	}
	runArgs, err := json.Marshal([]string{
		"/bin/sh",
		"-c",
		`set -e; if [ ! -f "$1/$2" ]; then echo "run.source.dir build context is missing entrypoint $2 (check run.entrypoint and .dockerignore)" >&2; exit 1; fi; find "$1" -type d -exec chmod a+rx {} +; find "$1" -type f -exec chmod a+r {} +; find "$1" -type f -perm -0100 -exec chmod a+x {} +`,
		"tau-source-stage",
		sourceImageStagePath,
		entrypoint,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(
		"FROM --platform=$BUILDPLATFORM %s AS stage\nCOPY . %s\nRUN %s\nFROM %s\nCOPY --from=stage %s %s\n",
		sourceImageBase,
		sourceImageStagePath,
		string(runArgs),
		sourceImageBase,
		sourceImageStagePath,
		sourcePath,
	), nil
}

var buildAndPushSourceImage = func(ctx context.Context, stderr io.Writer, dir, image, sourcePath, entrypoint string) (string, error) {
	tmpDir, err := os.MkdirTemp("", "tau-source-*")
	if err != nil {
		return "", fmt.Errorf("create temp dir for run.source build: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	dockerfile, err := sourceImageDockerfile(sourcePath, entrypoint)
	if err != nil {
		return "", fmt.Errorf("render run.source Dockerfile: %w", err)
	}
	dockerfilePath := filepath.Join(tmpDir, "Dockerfile")
	if err := os.WriteFile(dockerfilePath, []byte(dockerfile), 0o600); err != nil {
		return "", fmt.Errorf("write run.source Dockerfile: %w", err)
	}
	metadataPath := filepath.Join(tmpDir, "metadata.json")
	args := []string{"buildx", "build", "--platform", sourceImagePlatforms, "--push", "--metadata-file", metadataPath, "-f", dockerfilePath, "-t", image, dir}
	if err := runSourceImageDocker(ctx, stderr, stderr, args); err != nil {
		return "", fmt.Errorf("build and push run.source image %q from %q: %w", image, dir, err)
	}
	raw, err := os.ReadFile(metadataPath)
	if err != nil {
		return "", fmt.Errorf("read buildx metadata for %q: %w", image, err)
	}
	var meta struct {
		Digest string `json:"containerimage.digest"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return "", fmt.Errorf("parse buildx metadata for %q: %w", image, err)
	}
	digest := strings.TrimSpace(meta.Digest)
	if digest == "" {
		return "", fmt.Errorf("buildx metadata for %q missing containerimage.digest", image)
	}
	return digest, nil
}

func prepareRunJobSource(
	ctx context.Context,
	stderr io.Writer,
	source *runconfig.Source,
	entrypoint string,
	runtimeImage string,
	metricsCollectorImage string,
	dryRun string,
) (*runconfig.Source, error) {
	if source == nil || source.Dir == "" {
		return cloneRunSource(source), nil
	}
	if err := source.Validate(); err != nil {
		return nil, err
	}
	if err := source.ValidateEntrypoint(entrypoint); err != nil {
		return nil, err
	}
	if err := source.ValidatePushTarget(runtimeImage); err != nil {
		return nil, err
	}
	if err := source.ValidatePushTargetAgainst("metrics collector image", metricsCollectorImage); err != nil {
		return nil, err
	}
	if info, err := os.Stat(source.Dir); err != nil {
		return nil, fmt.Errorf("run.source.dir: %w", err)
	} else if !info.IsDir() {
		return nil, fmt.Errorf("run.source.dir %q is not a directory", source.Dir)
	}
	entrypointPath := filepath.Join(source.Dir, filepath.FromSlash(entrypoint))
	if info, err := os.Stat(entrypointPath); err != nil {
		return nil, fmt.Errorf("run.entrypoint %q inside run.source.dir %q: %w", entrypoint, source.Dir, err)
	} else if info.IsDir() {
		return nil, fmt.Errorf("run.entrypoint %q inside run.source.dir %q is a directory", entrypoint, source.Dir)
	}
	sourcePath := firstNonEmpty(source.Path, runconfig.DefaultSourcePath)
	digest := clientDryRunSourceDigestPlaceholder
	if dryRun == "" {
		var err error
		digest, err = buildAndPushSourceImage(ctx, stderr, source.Dir, source.Image, sourcePath, entrypoint)
		if err != nil {
			return nil, err
		}
	}
	pinned, err := source.PinDigest(digest)
	if err != nil {
		return nil, err
	}
	return &runconfig.Source{Image: pinned, Path: sourcePath}, nil
}

func selectDirectMetricsOffloadImage(enabled bool, configuredImage string) string {
	if !enabled {
		return ""
	}
	if envImage := strings.TrimSpace(os.Getenv("TAU_METRICS_OFFLOAD_IMAGE")); envImage != "" {
		return envImage
	}
	return strings.TrimSpace(configuredImage)
}

func effectiveRunJobRuntimeImage(o unresolvedRunOptions) string {
	if strings.TrimSpace(o.image) != "" {
		return o.image
	}
	if o.selectedWorkloadProfile != nil && strings.TrimSpace(o.selectedWorkloadProfile.Render.Runtime.Image) != "" {
		return o.selectedWorkloadProfile.Render.Runtime.Image
	}
	if o.directJobProfile != nil && strings.TrimSpace(o.directJobProfile.Runtime.Image) != "" {
		return o.directJobProfile.Runtime.Image
	}
	return ""
}

func newRunJobRequest(options unresolvedRunOptions, name string) (runJobRequest, error) {
	if strings.TrimSpace(name) == "" {
		return runJobRequest{}, fmt.Errorf("job runs require NAME")
	}
	if err := validateRunJobStorageConfig(options); err != nil {
		return runJobRequest{}, err
	}
	if strings.TrimSpace(options.workingDir.rayProjectPath()) != "" {
		return runJobRequest{}, fmt.Errorf(
			"run.working_dir is not supported with engine: job.\n" +
				"It is delivered through Ray's runtime_env, so it applies to engine: rayjob only.\n" +
				"Either switch to engine: rayjob to ship the project directory, or remove run.working_dir " +
				"and keep the run to a single self-contained entrypoint.")
	}
	if options.source != nil && options.source.Dir != "" && len(options.workingDir.excludes) > 0 {
		return runJobRequest{}, fmt.Errorf(
			"run.source.dir cannot be combined with run.working_dir_excludes; " +
				"run.working_dir_excludes applies only to Ray run.working_dir packaging; " +
				"exclude files from local source image builds with a .dockerignore file in run.source.dir instead",
		)
	}
	if options.output == "" && firstNonEmpty(options.dataPVC, options.resultPVC) != "" {
		options.output = defaultRunOutputPath(name)
	}
	if options.metricsOffloadEnabled && strings.TrimSpace(options.metricsSessionID) == "" {
		sessionID, err := newMetricsSessionID()
		if err != nil {
			return runJobRequest{}, err
		}
		options.metricsSessionID = sessionID
	}
	if options.metricsOffloadEnabled {
		if err := validateMetricsSessionID(options.metricsSessionID); err != nil {
			return runJobRequest{}, err
		}
	}
	if err := ensureArtifactPublicationID(options.outputPublish, &options.artifactPublicationID); err != nil {
		return runJobRequest{}, err
	}
	return runJobRequest{Name: name, Options: resolveRunJobOptions(options)}, nil
}

func executeRunJob(ctx context.Context, stdout, stderr io.Writer, request *runJobRequest, captureCommand string) error {
	_, err := executeRunJobSubmission(ctx, stdout, stderr, request, captureCommand)
	return err
}

func executeRunJobSubmission(ctx context.Context, stdout, stderr io.Writer, request *runJobRequest, captureCommand string) (*runconfig.Source, error) {
	if err := ensureSubmissionIDValue(request.Options.dryRun, &request.Options.submissionID); err != nil {
		return nil, err
	}
	o := request.Options
	kubeContext := firstNonEmpty(o.kubeContext, defaultKubeContext())
	if o.dryRun != "" && o.dryRun != "client" && o.dryRun != "server" {
		return nil, fmt.Errorf("--dry-run must be one of: client, server")
	}
	if o.script != "" && o.source == nil {
		if _, err := os.Stat(o.script); err != nil {
			return nil, fmt.Errorf("run.entrypoint: %w", err)
		}
	}

	profiler, err := validateProfiler(o.profiler)
	if err != nil {
		return nil, err
	}
	profileWarmup, err := parseRunJobDuration("profiler.warmup", o.profileWarmup)
	if err != nil {
		return nil, err
	}
	profileDuration, err := parseRunJobDuration("profiler.duration", o.profileDuration)
	if err != nil {
		return nil, err
	}
	if profiler != "nsys" {
		if strings.TrimSpace(o.profileWarmup) != "" {
			return nil, fmt.Errorf("profiler.warmup currently applies only to profiler.mode=nsys")
		}
		if strings.TrimSpace(o.profileDuration) != "" {
			return nil, fmt.Errorf("profiler.duration currently applies only to profiler.mode=nsys")
		}
	} else if strings.TrimSpace(o.profileDuration) == "" {
		profileDuration = 2 * time.Minute
	}

	topo := resolvedRunTopologyFlags(o.runPlacement)
	selected := o.selectedWorkloadProfile
	var p profile.Profile
	resolvedProfileName := ""
	expectedClusterQueue := o.workspaceClusterQueue
	if selected != nil {
		if err := validateSelectedWorkloadProfileMode(selected, o.dryRun); err != nil {
			return nil, err
		}
		p = selected.Render
		resolvedProfileName = selected.Selection.Profile.Name
		expectedClusterQueue = selected.ClusterQueue
	} else if o.directJobProfile != nil {
		p = *o.directJobProfile
	} else {
		return nil, fmt.Errorf("no TauCluster workload profile or verified direct job capacity policy was resolved")
	}
	warnings := []string{}

	jobGPUCount, err := resolveDirectJobGPUCount(o.jobGPUs, topo.shape)
	if err != nil {
		return nil, err
	}
	namespaceExplicit := strings.TrimSpace(o.namespace) != ""
	ns := o.namespace
	if ns == "" {
		ns = defaultRenderNamespace
	}
	pvcMount, volumes, volumeMounts, err := resolveRunJobStorage(o)
	if err != nil {
		return nil, err
	}
	env, err := parseEnvKV(o.env)
	if err != nil {
		return nil, err
	}
	envSecrets, err := parseEnvSecretKV(o.envSecrets)
	if err != nil {
		return nil, err
	}
	nodeSelector, err := parseRunJobNodeSelectors(o.nodeSelectors)
	if err != nil {
		return nil, err
	}
	annotations, outputDir, outputWritable, err := buildRunJobOutputAnnotations(request.Name, o.output, pvcMount, volumes, volumeMounts)
	if err != nil {
		return nil, err
	}
	artifactPublication := artifactpublish.Runtime{
		Mode:          o.outputPublish,
		OutputDir:     outputDir,
		StagingDir:    path.Join(storage.HotRoot, "tau-output", request.Name),
		PublicationID: o.artifactPublicationID,
	}
	if artifactPublication.Enabled() {
		if !outputWritable {
			return nil, fmt.Errorf("storage.publish=staged requires storage.output backed by a writable PVC")
		}
		if err := artifactPublication.Validate(); err != nil {
			return nil, err
		}
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[workloadmeta.AnnotationArtifactPublication] = artifactPublication.Mode
		annotations[workloadmeta.AnnotationArtifactPublicationID] = artifactPublication.PublicationID
	}
	profileOptions := jobrender.ProfileOptions{
		Mode:     profiler,
		Rank:     firstNonEmpty(o.profileRank, "0"),
		Warmup:   profileWarmup,
		Duration: profileDuration,
	}
	if profiler != "" {
		if annotations == nil {
			annotations = map[string]string{}
		}
		if outputDir == "" || annotations[workloadmeta.AnnotationResultPVC] == "" {
			return nil, fmt.Errorf("profiler requires durable PVC output; configure storage.data_pvc, storage.volumes/mounts, or profile spec.resources.persistence")
		}
		for k, v := range buildRunJobProfileAnnotations(outputDir, annotations[workloadmeta.AnnotationResultPVC], profileOptions) {
			annotations[k] = v
		}
	}

	opts := jobrender.Options{
		Name:                    request.Name,
		Namespace:               ns,
		Image:                   o.image,
		GPUNodePool:             o.directJobProfile != nil,
		ServiceAccountName:      o.serviceAccountName,
		AzureWorkloadIdentity:   o.azureWorkloadIdentity,
		ScriptPath:              o.script,
		WorkingDir:              o.workingDir,
		Launcher:                o.launcher,
		ProcessesPerNode:        o.processesPerNode,
		Nodes:                   o.nodes,
		ExtraFlags:              stringifyConfigs(o.configs),
		CPURequest:              o.cpuRequest,
		MemoryRequest:           o.memoryRequest,
		CPULimit:                o.cpuLimit,
		MemoryLimit:             o.memoryLimit,
		PVCMount:                pvcMount,
		Volumes:                 volumes,
		VolumeMounts:            volumeMounts,
		ImageAssets:             append([]runconfig.ImageAsset{}, o.imageAssets...),
		Env:                     env,
		EnvSecrets:              envSecrets,
		RedactSecrets:           o.dryRun == "client",
		SecurityMode:            o.securityMode,
		ShmSize:                 o.shmSize,
		RDMA:                    runconfig.NormalizeRDMA(o.rdma),
		Profile:                 profileOptions,
		NodeSelector:            nodeSelector,
		ClearNodeSelector:       o.clearNodeSelector,
		OutputDir:               outputDir,
		ArtifactPublish:         artifactPublication,
		CheckpointArtifact:      o.checkpointArtifact,
		HotSize:                 o.hotSize,
		TTLSecondsAfterFinished: o.ttlSecondsAfterFinished,
		TTLExplicit:             o.ttlExplicit,
		Annotations:             annotations,
	}
	topoWarnings, err := topo.applyWithChangedAndWorkspaceQueue(&opts, func(flag string) bool {
		return resolvedRunTopologyFieldSet(o.runPlacement, flag)
	}, o.workspaceQueueResolved)
	if err != nil {
		return nil, err
	}
	if jobGPUCount > 0 {
		configureGPUQueueModeWithChanged("device-plugin", &opts, func(string) bool { return false })
	}
	opts.GPUClass = runtopology.ResolveGPUClass(p, opts.GPUClass)
	warnings = append(warnings, topoWarnings...)

	var runner runSubmissionCleanupRunner
	if o.dryRun != "client" {
		runner = newRunJobKubeRunner(kubeContext)
		if runner == nil {
			return nil, fmt.Errorf("run job Kubernetes runner is required")
		}
	}
	allowImplicitAuto := false
	resolveWarnings, err := resolveAccessibleQueueNamespace(ctx, runner, namespaceExplicit, &ns, &opts, o.dryRun, "jobs.batch", allowImplicitAuto)
	if err != nil {
		return nil, err
	}
	if o.dryRun == "client" {
		var unresolved []string
		if strings.TrimSpace(opts.QueueName) == "" {
			opts.QueueName = clientDryRunQueuePlaceholder
			unresolved = append(unresolved, "queue")
		}
		if strings.TrimSpace(ns) == "" || (!namespaceExplicit && ns == defaultRenderNamespace) {
			ns = clientDryRunNamespacePlaceholder
			unresolved = append(unresolved, "namespace")
		}
		if len(unresolved) > 0 {
			warnings = append(warnings, clientDryRunPlaceholderWarning(unresolved...))
		}
	}
	ns, err = requireWorkloadNamespace(ns)
	if err != nil {
		return nil, err
	}
	opts.Namespace = ns
	request.Options.namespace = ns
	warnings = append(warnings, resolveWarnings...)
	explicitAuto, implicitAuto := prepareAutoQueueRender(&opts, allowImplicitAuto, o.dryRun)
	if o.dryRun != "client" {
		if err := secretpreflight.ValidateRequiredEnv(ctx, runner, ns, envSecrets); err != nil {
			return nil, err
		}
	}
	if o.metricsOffloadEnabled {
		runtime, err := resolveResolvedMetricsOffload(o.resolvedDirectRunOptions, request.Name, ns, kubeContext, outputDir, outputWritable, annotations)
		if err != nil {
			return nil, err
		}
		opts.MetricsOffload = runtime
		if opts.Annotations == nil {
			opts.Annotations = map[string]string{}
		}
		opts.Annotations[experiment.AnnotationExperimentSource] = "stellar"
	}
	if o.dryRun == "" && !opts.DisableDefaultPriorities {
		disabled, warning := autoDisableMissingDefaultPriorities(ctx, runner)
		if disabled {
			opts.DisableDefaultPriorities = true
		}
		if warning != "" {
			warnings = append(warnings, warning)
		}
	}

	preparedSource := cloneRunSource(o.source)
	if preparedSource != nil && preparedSource.Dir != "" {
		if o.dryRun == "server" {
			warnings = append(warnings, fmt.Sprintf("warning: --dry-run=server skipped building and pushing run.source.dir %q to %q and validated with a placeholder digest", preparedSource.Dir, preparedSource.Image))
		}
		preparedSource, err = prepareRunJobSource(
			ctx,
			stderr,
			preparedSource,
			o.script,
			firstNonEmpty(o.image, p.Runtime.Image),
			opts.MetricsOffload.Image,
			o.dryRun,
		)
		if err != nil {
			return nil, err
		}
	}
	opts.Source = preparedSource

	payloadKey, payloadDigest, err := directJobPayloadAnnotation(o.script, preparedSource)
	if err != nil {
		return nil, err
	}
	if opts.Annotations == nil {
		opts.Annotations = map[string]string{}
	}
	opts.Annotations[payloadKey] = payloadDigest
	capture := buildJobCaptureMetadata(
		ctx,
		captureCommand,
		request.Name,
		ns,
		o.image,
		pvcMount,
		p,
		volumes,
		volumeMounts,
		o.configHash,
	)
	capture = addRunWorkspaceMetadata(capture, o.workspace, o.workspaceResultScope)
	capture = addLaunchMetadata(capture, opts.GPUClass, resolvedProfileName, o.script, o.launcher, max(1, o.nodes), gpuCountFromProfile(p))
	capture = addLaunchGPUResources(capture, "device-plugin", "")
	opts.MetricsOffload.Tags = addStableMetricsLaunchTag(opts.MetricsOffload.Tags, capture)
	opts.Labels, opts.Annotations = experiment.MergeMetadata(opts.Labels, opts.Annotations, capture)
	opts.Labels = workloadmeta.StampWorkspace(opts.Labels, o.workspace)
	if o.submissionID != "" {
		opts.Annotations[workloadmeta.AnnotationSubmissionID] = o.submissionID
	}
	if o.metricsOffloadEnabled {
		opts.Annotations[workloadmeta.AnnotationMetricsSession] = o.metricsSessionID
	}
	if selected != nil {
		opts.Labels, opts.Annotations, err = stampSelectedWorkloadProfile(
			opts.Labels,
			opts.Annotations,
			selected,
		)
		if err != nil {
			return nil, err
		}
	}
	renderJob := func() ([]byte, error) {
		return jobrender.Render(p, opts)
	}
	manifest, err := renderJob()
	if err != nil {
		return nil, err
	}
	autoWarnings, err := topo.resolveAutoQueueFromManifest(ctx, runner, ns, &opts, manifest, o.dryRun, explicitAuto, implicitAuto)
	if err != nil {
		return nil, err
	}
	if explicitAuto || implicitAuto {
		manifest, err = renderJob()
		if err != nil {
			return nil, err
		}
	}
	warnings = append(warnings, autoWarnings...)
	if o.dryRun != "client" {
		if err := validateRenderedPodPreemptionPolicy(ctx, runner, manifest, o.podPreemptionPolicy); err != nil {
			return nil, err
		}
		manifest, err = prepareGeneratedQueueTopology(
			ctx,
			runner,
			ns,
			manifest,
			&opts,
			queueValidationPolicy{ClusterQueue: expectedClusterQueue},
			renderJob,
		)
		if err != nil {
			return nil, err
		}
	}
	for _, warning := range warnings {
		fmt.Fprintln(stderr, warning)
	}

	if o.dryRun == "client" {
		_, err := stdout.Write(manifest)
		return preparedSource, err
	}
	if o.nodes > 1 && o.dryRun == "" {
		if err := createMultiNodeRunJobManifest(ctx, runner, manifest, ns, request.Name, o.submissionID, stdout); err != nil {
			return nil, err
		}
	} else {
		result, err := submitRunWorkload(ctx, runner, runSubmission{
			Resource:     "job",
			Name:         request.Name,
			Namespace:    ns,
			SubmissionID: o.submissionID,
			Manifest:     manifest,
			DryRun:       o.dryRun,
		})
		fmt.Fprint(stdout, result.Output)
		if err != nil {
			return nil, err
		}
	}

	if o.dryRun == "" {
		fmt.Fprint(stdout, formatRunJobSubmission(request.Name, resolvedProfileName, ns, kubeContext))
		if profiler != "" {
			fmt.Fprintf(stdout, "profile artifacts: stored under %s on PVC %s\n", outputDir, annotations[workloadmeta.AnnotationResultPVC])
		}
	}
	return preparedSource, nil
}

func resolveDirectJobGPUCount(explicit *int, shape string) (int, error) {
	effectiveShape := strings.TrimSpace(shape)
	if effectiveShape != "" {
		shapeCount, ok, err := runtopology.GPUCountFromShape(effectiveShape)
		if err != nil {
			return 0, fmt.Errorf("policy.shape: %w", err)
		}
		if explicit != nil && ok && shapeCount != *explicit {
			return 0, fmt.Errorf("compute.gpus=%d conflicts with policy shape %q (%d GPUs)", *explicit, effectiveShape, shapeCount)
		}
		if explicit == nil && ok {
			return shapeCount, nil
		}
	}
	if explicit == nil {
		return 0, nil
	}
	return *explicit, nil
}

func parseRunJobDuration(field, value string) (time.Duration, error) {
	if strings.TrimSpace(value) == "" {
		return 0, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	return parsed, nil
}

func runJobTopologyFlags(o unresolvedRunOptions) topologyFlags {
	return resolvedRunTopologyFlags(o.runPlacement)
}

func resolvedRunTopologyFlags(o runPlacement) topologyFlags {
	return topologyFlags{
		team:                     o.team,
		lane:                     o.lane,
		mode:                     o.mode,
		topology:                 o.topology,
		shape:                    o.shape,
		gpuClass:                 o.gpuClass,
		queue:                    o.queue,
		priorityTier:             o.priorityTier,
		workloadPriorityClass:    o.workloadPriorityClass,
		podPriorityClass:         o.podPriorityClass,
		podPreemptionPolicy:      o.podPreemptionPolicy,
		disableDefaultPriorities: o.disableDefaultPriorities,
	}
}

func runJobTopologyFieldSet(o unresolvedRunOptions, flag string) bool {
	return resolvedRunTopologyFieldSet(o.runPlacement, flag)
}

var runPlacementValue = map[string]func(runPlacement) string{
	"team":                    func(o runPlacement) string { return o.team },
	"lane":                    func(o runPlacement) string { return o.lane },
	"mode":                    func(o runPlacement) string { return o.mode },
	"topology":                func(o runPlacement) string { return o.topology },
	"shape":                   func(o runPlacement) string { return o.shape },
	"gpu-class":               func(o runPlacement) string { return o.gpuClass },
	"queue":                   func(o runPlacement) string { return o.queue },
	"priority-tier":           func(o runPlacement) string { return o.priorityTier },
	"workload-priority-class": func(o runPlacement) string { return o.workloadPriorityClass },
	"pod-priority-class":      func(o runPlacement) string { return o.podPriorityClass },
}

func resolvedRunTopologyFieldSet(o runPlacement, flag string) bool {
	if flag == "disable-default-priorities" {
		return o.disableDefaultPriorities
	}
	value := runPlacementValue[flag]
	return value != nil && strings.TrimSpace(value(o)) != ""
}

func validateRunJobStorageConfig(o unresolvedRunOptions) error {
	if o.resultPVC != "" && o.dataPVC != "" && o.resultPVC != o.dataPVC {
		return fmt.Errorf("storage.result_pvc cannot differ from storage.data_pvc for job run configs")
	}
	if firstNonEmpty(o.dataPVC, o.resultPVC) != "" && len(o.volumeSpecs) > 0 {
		return fmt.Errorf("storage.data_pvc cannot be combined with storage.volumes for job run configs")
	}
	return nil
}

func resolveRunJobStorage(o resolvedRunJobOptions) (string, []jobrender.Volume, []jobrender.VolumeMount, error) {
	volumeSpecs := append([]string{}, o.volumeSpecs...)
	if dataPVC := firstNonEmpty(o.dataPVC, o.resultPVC); dataPVC != "" {
		volumeSpecs = append([]string{"data=pvc:" + dataPVC}, volumeSpecs...)
	}
	return resolvePVCMounts(volumeSpecs, o.mountSpecs)
}

func resolveMetricsOffload(o unresolvedRunOptions, runID, namespace, cluster, outputDir string, outputWritable bool, annotations map[string]string) (metricsoffload.Runtime, error) {
	return resolveResolvedMetricsOffload(resolveDirectRunOptions(o), runID, namespace, cluster, outputDir, outputWritable, annotations)
}

func resolveResolvedMetricsOffload(o resolvedDirectRunOptions, runID, namespace, cluster, outputDir string, outputWritable bool, annotations map[string]string) (metricsoffload.Runtime, error) {
	if strings.TrimSpace(o.workspace) == "" {
		return metricsoffload.Runtime{}, fmt.Errorf("metrics.offload.enabled requires a resolved TauWorkspace; set policy.workspace, --workspace, or a workspace connection")
	}
	outputDir = path.Clean(strings.TrimSpace(outputDir))
	if outputDir == "." || (outputDir != storage.DurableRoot && !strings.HasPrefix(outputDir, storage.DurableRoot+"/")) {
		return metricsoffload.Runtime{}, fmt.Errorf("metrics.offload.enabled requires storage.output on a writable PVC mounted under %s", storage.DurableRoot)
	}
	if !outputWritable || strings.TrimSpace(annotations[workloadmeta.AnnotationResultPVC]) == "" {
		return metricsoffload.Runtime{}, fmt.Errorf("metrics.offload.enabled requires storage.output backed by a writable PVC")
	}

	policy := metricsoffload.Options{
		Runtime:        strings.TrimSpace(o.metricsOffloadRuntime),
		Image:          strings.TrimSpace(o.metricsOffloadImage),
		Out:            strings.TrimSpace(o.metricsOffloadOut),
		DeliveryMode:   strings.TrimSpace(o.metricsOffloadDeliveryMode),
		ADXClusterURI:  strings.TrimSpace(o.metricsOffloadADXClusterURI),
		ADXDatabase:    strings.TrimSpace(o.metricsOffloadADXDatabase),
		ADXTable:       strings.TrimSpace(o.metricsOffloadADXTable),
		ADXMapping:     strings.TrimSpace(o.metricsOffloadADXMapping),
		ADXClientID:    strings.TrimSpace(o.metricsOffloadADXClientID),
		ADXMaxAttempts: o.metricsOffloadADXMaxAttempts,
	}
	if raw := strings.TrimSpace(o.metricsOffloadADXRetryBackoff); raw != "" {
		value, err := time.ParseDuration(raw)
		if err != nil || value <= 0 {
			return metricsoffload.Runtime{}, fmt.Errorf("metrics.offload.adx_retry_backoff must be a positive duration (got %q)", raw)
		}
		policy.ADXRetryBackoff = value
	}
	if raw := strings.TrimSpace(o.metricsOffloadADXFinalStatusTimeout); raw != "" {
		value, err := time.ParseDuration(raw)
		if err != nil || value <= 0 {
			return metricsoffload.Runtime{}, fmt.Errorf("metrics.offload.adx_final_status_timeout must be a positive duration (got %q)", raw)
		}
		policy.ADXFinalStatusTimeout = value
	}
	if err := applyDirectMetricsOffloadEnvPolicy(&policy); err != nil {
		return metricsoffload.Runtime{}, err
	}
	runtime, err := metricsoffload.ResolveRuntime(policy.Runtime)
	if err != nil {
		return metricsoffload.Runtime{}, err
	}
	if strings.TrimSpace(policy.Image) == "" {
		return metricsoffload.Runtime{}, fmt.Errorf("metrics.offload.enabled requires metrics.offload.image or TAU_METRICS_OFFLOAD_IMAGE")
	}
	if err := metricsoffload.ValidateRuntimeImage(runtime, policy.Image); err != nil {
		return metricsoffload.Runtime{}, err
	}

	history := make([]string, 0, len(o.metricsHistory))
	for _, raw := range o.metricsHistory {
		clean := path.Clean(strings.TrimSpace(raw))
		if !path.IsAbs(clean) {
			clean = path.Join(outputDir, clean)
		}
		if clean != storage.DurableRoot && !strings.HasPrefix(clean, storage.DurableRoot+"/") {
			return metricsoffload.Runtime{}, fmt.Errorf("metrics.history %q must resolve under %s", raw, storage.DurableRoot)
		}
		history = append(history, clean)
	}

	protected := map[string]string{
		exptelemetry.TauWorkspaceTag: o.workspace,
		exptelemetry.TauNamespaceTag: namespace,
	}
	if cluster = strings.TrimSpace(cluster); cluster != "" {
		protected[exptelemetry.TauClusterTag] = cluster
	}
	tags := metricsoffload.MergeTags(policy.Tags, o.experiment.Tags, protected)
	interval := policy.Interval
	if interval == 0 {
		interval = metricsoffload.DefaultInterval
	}
	source := firstNonEmpty(policy.Source, metricsoffload.DefaultSource)
	group := firstNonEmpty(o.experiment.RunGroupID, policy.Group, "default")
	checkpointURI := strings.TrimSpace(o.checkpointPath)
	if err := validateMetricsSessionID(o.metricsSessionID); err != nil {
		return metricsoffload.Runtime{}, err
	}
	runtimeRoot := path.Join(metricsoffload.RuntimeMountPath, "metrics", o.metricsSessionID)
	durableRoot := path.Join(outputDir, ".tau", "metrics", o.metricsSessionID)
	doneTimeout, err := metricsoffload.TerminalDrainTimeout(
		policy.ADXMaxAttempts,
		policy.ADXRetryBackoff,
		policy.ADXFinalStatusTimeout,
	)
	if err != nil {
		return metricsoffload.Runtime{}, err
	}

	return metricsoffload.Runtime{
		Runtime:                 runtime,
		Image:                   policy.Image,
		RunID:                   runID,
		Project:                 o.experiment.Project,
		Experiment:              o.experiment.ExperimentID,
		Group:                   group,
		Tags:                    tags,
		Source:                  source,
		Store:                   path.Join(runtimeRoot, "expstore"),
		Out:                     firstNonEmpty(policy.Out, path.Join(durableRoot, "offload")),
		History:                 history,
		CompletionFile:          "/var/run/tau/metrics-completion.json",
		Interval:                interval,
		ArtifactURI:             outputDir,
		CheckpointURI:           checkpointURI,
		BaselineExistingHistory: true,
		ReadyFile:               directMetricsReadyFile,
		ReadyTimeout:            doneTimeout,
		DoneFile:                directMetricsDoneFile,
		DoneTimeout:             doneTimeout,
		DeliveryMode:            policy.DeliveryMode,
		ADXClusterURI:           policy.ADXClusterURI,
		ADXDatabase:             policy.ADXDatabase,
		ADXTable:                policy.ADXTable,
		ADXMapping:              policy.ADXMapping,
		ADXClientID:             policy.ADXClientID,
		ADXMaxAttempts:          policy.ADXMaxAttempts,
		ADXRetryBackoff:         policy.ADXRetryBackoff,
		ADXFinalStatusTimeout:   policy.ADXFinalStatusTimeout,
	}, nil
}

func validateMetricsSessionID(sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return fmt.Errorf("metrics offload session ID is required")
	}
	if len(sessionID) > 64 {
		return fmt.Errorf("metrics offload session ID must not exceed 64 characters")
	}
	for _, r := range sessionID {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return fmt.Errorf("metrics offload session ID %q must contain only lowercase letters, digits, and '-'", sessionID)
		}
	}
	return nil
}

func applyDirectMetricsOffloadEnvPolicy(opts *metricsoffload.Options) error {
	opts.Image = selectDirectMetricsOffloadImage(true, opts.Image)
	for env, target := range map[string]*string{
		"TAU_METRICS_OFFLOAD_RUNTIME":         &opts.Runtime,
		"TAU_METRICS_OFFLOAD_SOURCE":          &opts.Source,
		"TAU_METRICS_OFFLOAD_OUT":             &opts.Out,
		"TAU_METRICS_OFFLOAD_DELIVERY_MODE":   &opts.DeliveryMode,
		"TAU_METRICS_OFFLOAD_ADX_CLUSTER_URI": &opts.ADXClusterURI,
		"TAU_METRICS_OFFLOAD_ADX_DATABASE":    &opts.ADXDatabase,
		"TAU_METRICS_OFFLOAD_ADX_TABLE":       &opts.ADXTable,
		"TAU_METRICS_OFFLOAD_ADX_MAPPING":     &opts.ADXMapping,
		"TAU_METRICS_OFFLOAD_ADX_CLIENT_ID":   &opts.ADXClientID,
	} {
		if value := strings.TrimSpace(os.Getenv(env)); value != "" {
			*target = value
		}
	}
	if value := strings.TrimSpace(os.Getenv("TAU_METRICS_OFFLOAD_INTERVAL")); value != "" {
		interval, err := time.ParseDuration(value)
		if err != nil {
			return fmt.Errorf("TAU_METRICS_OFFLOAD_INTERVAL: %w", err)
		}
		opts.Interval = interval
	}
	if value := strings.TrimSpace(os.Getenv("TAU_METRICS_OFFLOAD_ADX_MAX_ATTEMPTS")); value != "" {
		attempts, err := strconv.Atoi(value)
		if err != nil || attempts <= 0 || attempts > metricsoffload.MaxADXAttempts {
			return fmt.Errorf("TAU_METRICS_OFFLOAD_ADX_MAX_ATTEMPTS must be between 1 and %d (got %q)", metricsoffload.MaxADXAttempts, value)
		}
		opts.ADXMaxAttempts = attempts
	}
	for env, target := range map[string]*time.Duration{
		"TAU_METRICS_OFFLOAD_ADX_RETRY_BACKOFF":        &opts.ADXRetryBackoff,
		"TAU_METRICS_OFFLOAD_ADX_FINAL_STATUS_TIMEOUT": &opts.ADXFinalStatusTimeout,
	} {
		if value := strings.TrimSpace(os.Getenv(env)); value != "" {
			duration, err := time.ParseDuration(value)
			if err != nil || duration <= 0 {
				return fmt.Errorf("%s must be a positive duration (got %q)", env, value)
			}
			*target = duration
		}
	}
	return nil
}

func resolvePVCMounts(volumeSpecs, mountSpecs []string) (string, []jobrender.Volume, []jobrender.VolumeMount, error) {
	volumes, err := parseVolumeSpecs(volumeSpecs)
	if err != nil {
		return "", nil, nil, err
	}
	mounts, err := parseMountSpecs(mountSpecs)
	if err != nil {
		return "", nil, nil, err
	}
	if len(volumes) == 0 {
		if len(mounts) > 0 {
			return "", nil, nil, fmt.Errorf("--mount requires at least one --volume")
		}
		return "", nil, nil, nil
	}
	for _, volume := range volumes {
		if volume.PVC == "" {
			return "", nil, nil, fmt.Errorf("--volume currently supports pvc volumes only; %q is not pvc-backed", volume.Name)
		}
	}
	if len(mounts) == 0 {
		if len(volumes) != 1 {
			return "", nil, nil, fmt.Errorf("--volume without --mount requires exactly one pvc volume")
		}
		return volumes[0].PVC, nil, nil, nil
	}
	if err := validateMountsAgainstVolumes(mounts, volumes); err != nil {
		return "", nil, nil, err
	}
	outVolumes := make([]jobrender.Volume, 0, len(volumes))
	for _, volume := range volumes {
		outVolumes = append(outVolumes, jobrender.Volume{Name: volume.Name, PVC: volume.PVC})
	}
	outMounts := make([]jobrender.VolumeMount, 0, len(mounts))
	for _, mount := range mounts {
		outMounts = append(outMounts, jobrender.VolumeMount{Name: mount.Name, MountPath: mount.MountPath, ReadOnly: mount.ReadOnly})
	}
	return "", outVolumes, outMounts, nil
}

func parseRunJobNodeSelectors(values []string) (map[string]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(values))
	for _, value := range values {
		i := indexEq(value)
		if i <= 0 || i == len(value)-1 {
			return nil, fmt.Errorf("policy.node_selector: expected KEY=VALUE, got %q", value)
		}
		out[value[:i]] = value[i+1:]
	}
	return out, nil
}

type priorityChecker interface {
	Raw(context.Context, []string, []byte) (string, error)
}

func autoDisableMissingDefaultPriorities(ctx context.Context, runner priorityChecker) (bool, string) {
	workloadOK := priorityResourceExists(ctx, runner, "workloadpriorityclass.kueue.x-k8s.io", "taugrid-default")
	podOK := priorityResourceExists(ctx, runner, "priorityclass", "taugrid-default")
	if workloadOK && podOK {
		return false, ""
	}
	missing := []string{}
	if !workloadOK {
		missing = append(missing, "Kueue WorkloadPriorityClass taugrid-default")
	}
	if !podOK {
		missing = append(missing, "Kubernetes PriorityClass taugrid-default")
	}
	return true, fmt.Sprintf("warning: cluster is missing %s; omitting Tau default priority classes for this run (set policy.disable_default_priorities: true to make this explicit)", strings.Join(missing, " and "))
}

func priorityResourceExists(ctx context.Context, runner priorityChecker, kind, name string) bool {
	out, err := runner.Raw(ctx, []string{"get", kind, name, "-o", "name"}, nil)
	return err == nil && strings.TrimSpace(out) != ""
}

func validateProfiler(mode string) (string, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "", "ncu", "nsys":
		return mode, nil
	default:
		return "", fmt.Errorf("profiler %q: must be nsys|ncu", mode)
	}
}

func formatRunJobSubmission(name, profileName, namespace, kubeContext string) string {
	if profileName == "" {
		return fmt.Sprintf(
			"submitted %s (ns=%s)\nstatus:  tau run status %s -n %s%s\nlogs:    tau logs %s -n %s -f%s\n",
			name, namespace, name, namespace, contextFlag(kubeContext), name, namespace, contextFlag(kubeContext),
		)
	}
	return fmt.Sprintf(
		"submitted %s (profile=%s, ns=%s)\nstatus:  tau run status %s -n %s%s\nlogs:    tau logs %s -n %s -f%s\nprofile: tau run status %s -n %s --run-profile%s\n",
		name, profileName, namespace,
		name, namespace, contextFlag(kubeContext),
		name, namespace, contextFlag(kubeContext),
		name, namespace, contextFlag(kubeContext),
	)
}

func buildRunJobProfileAnnotations(outputDir, pvc string, profileOptions jobrender.ProfileOptions) map[string]string {
	path := strings.TrimRight(outputDir, "/") + "/profile"
	annotations := map[string]string{
		workloadmeta.AnnotationProfilerMode: profileOptions.Mode,
		workloadmeta.AnnotationProfilerPath: path,
		workloadmeta.AnnotationProfilerPVC:  pvc,
		workloadmeta.AnnotationProfilerRank: profileOptions.Rank,
	}
	if profileOptions.Warmup > 0 {
		annotations[workloadmeta.AnnotationProfilerWarmup] = profileOptions.Warmup.String()
	}
	if profileOptions.Duration > 0 {
		annotations[workloadmeta.AnnotationProfilerDuration] = profileOptions.Duration.String()
	}
	return annotations
}

type mountedPVC struct {
	path     string
	pvc      string
	readOnly bool
}

func parseRecordedMountedPVCs(raw string) ([]mountedPVC, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var recorded []experiment.StorageMount
	if err := json.Unmarshal([]byte(raw), &recorded); err != nil {
		return nil, err
	}
	mounted := make([]mountedPVC, 0, len(recorded))
	for _, m := range recorded {
		if !strings.EqualFold(strings.TrimSpace(m.Source), "pvc") {
			continue
		}
		pvc := strings.TrimSpace(m.SourceRef)
		mountPath := strings.TrimSpace(m.Path)
		if pvc == "" || mountPath == "" {
			continue
		}
		mounted = append(mounted, mountedPVC{
			path:     mountPath,
			pvc:      pvc,
			readOnly: m.ReadOnly,
		})
	}
	return mounted, nil
}

func relativePathUnderMount(targetPath, mountPath string) (string, bool) {
	cleanTarget := path.Clean(targetPath)
	cleanMount := path.Clean(mountPath)
	if !path.IsAbs(cleanTarget) || !path.IsAbs(cleanMount) {
		return "", false
	}
	if cleanTarget == cleanMount {
		return ".", true
	}
	if cleanMount == "/" {
		return strings.TrimPrefix(cleanTarget, "/"), true
	}
	if strings.HasPrefix(cleanTarget, cleanMount+"/") {
		return strings.TrimPrefix(cleanTarget, cleanMount+"/"), true
	}
	return "", false
}

func translatePathToHelperMount(targetPath, mountPath string) (string, bool) {
	rel, ok := relativePathUnderMount(targetPath, mountPath)
	if !ok {
		return "", false
	}
	if rel == "." {
		return storage.DurableRoot, true
	}
	return path.Join(storage.DurableRoot, rel), true
}

func matchLongestPVCMount(targetPath string, mounted []mountedPVC) (mountedPVC, bool) {
	cleanTarget := path.Clean(targetPath)
	bestIdx := -1
	bestLen := -1
	for i, mount := range mounted {
		base := path.Clean(mount.path)
		if _, ok := relativePathUnderMount(cleanTarget, base); ok {
			if len(base) > bestLen {
				bestIdx = i
				bestLen = len(base)
			}
		}
	}
	if bestIdx < 0 {
		return mountedPVC{}, false
	}
	return mounted[bestIdx], true
}

func buildRunJobOutputAnnotations(name, output, pvcMount string, volumes []jobrender.Volume, mounts []jobrender.VolumeMount) (map[string]string, string, bool, error) {
	var mounted []mountedPVC
	if pvcMount != "" {
		mounted = append(mounted, mountedPVC{path: storage.DurableRoot, pvc: pvcMount})
	}
	if len(volumes) > 0 && len(mounts) > 0 {
		pvcByName := make(map[string]string, len(volumes))
		for _, volume := range volumes {
			pvcByName[volume.Name] = volume.PVC
		}
		for _, mount := range mounts {
			if pvc := pvcByName[mount.Name]; pvc != "" {
				mounted = append(mounted, mountedPVC{path: mount.MountPath, pvc: pvc, readOnly: mount.ReadOnly})
			}
		}
	}
	if output == "" {
		if len(mounted) == 0 {
			return nil, "", false, nil
		}
		mount := mounted[0]
		defaultOutput := path.Clean(path.Join(mount.path, name))
		return map[string]string{
			workloadmeta.AnnotationResultPath: defaultOutput,
			workloadmeta.AnnotationResultPVC:  mount.pvc,
		}, defaultOutput, !mount.readOnly, nil
	}
	if !path.IsAbs(output) {
		return nil, "", false, fmt.Errorf("storage.output %q: must be an absolute path", output)
	}
	if len(mounted) == 0 {
		return nil, "", false, fmt.Errorf("storage.output %q: no PVC supplied by storage.data_pvc or storage.volumes/mounts; output cannot be retrieved by `tau run get`", output)
	}
	cleanOutput := path.Clean(output)
	for _, mount := range mounted {
		base := path.Clean(mount.path)
		if cleanOutput == base || strings.HasPrefix(cleanOutput, base+"/") {
			return map[string]string{
				workloadmeta.AnnotationResultPath: cleanOutput,
				workloadmeta.AnnotationResultPVC:  mount.pvc,
			}, cleanOutput, !mount.readOnly, nil
		}
	}
	paths := make([]string, 0, len(mounted))
	for _, mount := range mounted {
		paths = append(paths, mount.path)
	}
	return nil, "", false, fmt.Errorf("storage.output %q: not under any mounted PVC path %v", output, paths)
}

func buildPrimaryPVCOutputAnnotations(name, output, pvc string) (map[string]string, string, bool, error) {
	return buildRunJobOutputAnnotations(name, output, pvc, nil, nil)
}

func patchRunJobHeadlessServiceOwnerRef(ctx context.Context, runner kubeRawRunner, namespace, jobName string) error {
	serviceName := jobName + jobrender.HeadlessSuffix
	uidOut, err := runner.Raw(ctx, []string{
		"get", "job", jobName, "-n", namespace,
		"-o", "jsonpath={.metadata.uid}",
	}, nil)
	if err != nil {
		return fmt.Errorf("get Job uid: %w", err)
	}
	uid := strings.TrimSpace(uidOut)
	if uid == "" {
		return fmt.Errorf("empty uid for Job/%s", jobName)
	}
	patch := fmt.Sprintf(`{"metadata":{"ownerReferences":[{"apiVersion":"batch/v1","kind":"Job","name":%q,"uid":%q,"controller":true,"blockOwnerDeletion":true}]}}`,
		jobName, uid)
	_, err = runner.Raw(ctx, []string{
		"patch", "service", serviceName, "-n", namespace,
		"--type=merge", "-p", patch,
	}, nil)
	if err != nil {
		return fmt.Errorf("patch service %s: %w", serviceName, err)
	}
	return nil
}

func createMultiNodeRunJobManifest(ctx context.Context, runner runSubmissionCleanupRunner, manifest []byte, namespace, name, submissionID string, stdout io.Writer) error {
	serviceName := name + jobrender.HeadlessSuffix
	separator := []byte("\n---\n")
	index := bytes.Index(manifest, separator)
	if index < 0 {
		return fmt.Errorf("multi-node manifest missing YAML document separator")
	}
	serviceDocument := manifest[:index+1]
	jobDocument := manifest[index+len(separator):]
	jobResult, err := submitRunWorkload(ctx, runner, runSubmission{
		Resource:     "job",
		Name:         name,
		Namespace:    namespace,
		SubmissionID: submissionID,
		Manifest:     jobDocument,
	})
	fmt.Fprint(stdout, jobResult.Output)
	if err != nil {
		return fmt.Errorf("create job: %w", err)
	}
	serviceResult, err := submitRunWorkload(ctx, runner, runSubmission{
		Resource:     "service",
		Name:         serviceName,
		Namespace:    namespace,
		SubmissionID: submissionID,
		Manifest:     serviceDocument,
	})
	fmt.Fprint(stdout, serviceResult.Output)
	if err != nil {
		return withRunSubmissionCleanup(fmt.Errorf("create headless service: %w", err), runner, runSubmission{
			Resource:     "job",
			Name:         name,
			Namespace:    namespace,
			SubmissionID: submissionID,
		})
	}
	if err := patchRunJobHeadlessServiceOwnerRef(ctx, runner, namespace, name); err != nil {
		return withRunSubmissionCleanup(fmt.Errorf("headless service ownerRef patch failed: %w", err), runner,
			runSubmission{Resource: "service", Name: serviceName, Namespace: namespace, SubmissionID: submissionID},
			runSubmission{Resource: "job", Name: name, Namespace: namespace, SubmissionID: submissionID},
		)
	}
	return nil
}

func stringifyConfigs(configs map[string]any) map[string]string {
	if len(configs) == 0 {
		return nil
	}
	out := make(map[string]string, len(configs))
	for k, v := range configs {
		out[k] = fmt.Sprint(v)
	}
	return out
}
