// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Azure/taugrid/cli/internal/artifactpublish"
	"github.com/Azure/taugrid/cli/internal/jobrender"
	"github.com/Azure/taugrid/cli/internal/manifest"
	"github.com/Azure/taugrid/cli/internal/metricsoffload"
	"github.com/Azure/taugrid/cli/internal/projectzip"
	"github.com/Azure/taugrid/cli/internal/rayjobrender"
	"github.com/Azure/taugrid/cli/internal/secretpreflight"
	"github.com/Azure/taugrid/cli/internal/storage"
	"github.com/Azure/taugrid/core/experiment"
	"github.com/Azure/taugrid/core/kube"
	"github.com/Azure/taugrid/core/runconfig"
	runtopology "github.com/Azure/taugrid/core/topology"
	"github.com/Azure/taugrid/core/workloadmeta"
)

const maxProjectArchiveInputBytes = 8 << 20

type runRayJobRequest struct {
	Name    string
	Options resolvedRunRayJobOptions
}

func validateRunRayJobStorageConfig(o unresolvedRunOptions) error {
	if o.resultPVC != "" && o.dataPVC != "" && o.resultPVC != o.dataPVC {
		return fmt.Errorf("storage.result_pvc cannot differ from storage.data_pvc for RayJob run configs")
	}
	if len(o.volumeSpecs) > 0 || len(o.mountSpecs) > 0 {
		return fmt.Errorf("RayJob run configs support storage.data_pvc/output, but not storage.volumes/mounts")
	}
	return nil
}

func resolveRunRayJobDataPVC(o resolvedRunRayJobOptions) (string, error) {
	return cleanStorageFlag("storage.data_pvc", firstNonEmpty(o.dataPVC, o.resultPVC))
}

func resolveRunRayJobOutput(o resolvedRunRayJobOptions, name string) (string, resolvedRunOutput, error) {
	dataPVC, err := resolveRunRayJobDataPVC(o)
	if err != nil {
		return "", resolvedRunOutput{}, err
	}
	out, err := resolveOutputLocation(firstNonEmpty(o.defaultOutputName, name), o.output, dataPVC, nil, nil)
	if err != nil {
		return "", resolvedRunOutput{}, err
	}
	return dataPVC, out, nil
}

func newRunRayJobRequest(options unresolvedRunOptions, name string) (runRayJobRequest, error) {
	if name == "" {
		return runRayJobRequest{}, fmt.Errorf("RayJob runs require NAME")
	}
	if options.script == "" {
		return runRayJobRequest{}, fmt.Errorf("engine=rayjob requires run.entrypoint")
	}
	if err := validateRunRayJobStorageConfig(options); err != nil {
		return runRayJobRequest{}, err
	}
	if strings.TrimSpace(options.workingDir.jobContainerPath()) != "" {
		return runRayJobRequest{}, fmt.Errorf("runtime.working_dir requires engine: job")
	}
	return runRayJobRequest{Name: name, Options: resolveRunRayJobOptions(options)}, nil
}

func executeRunRayJob(ctx context.Context, stdout, stderr io.Writer, request *runRayJobRequest, captureCommand string) error {
	if err := ensureSubmissionIDValue(request.Options.dryRun, &request.Options.submissionID); err != nil {
		return err
	}
	o := request.Options
	name := request.Name
	kubeContext := firstNonEmpty(o.kubeContext, defaultKubeContext())
	if o.dryRun != "" && o.dryRun != "client" && o.dryRun != "server" {
		return fmt.Errorf("--dry-run must be one of: client, server")
	}

	scriptBytes, err := os.ReadFile(o.script)
	if err != nil {
		return fmt.Errorf("run.entrypoint: %w", err)
	}
	env, err := parseEnvKV(o.env)
	if err != nil {
		return err
	}
	envSecrets, err := parseEnvSecretKV(o.envSecrets)
	if err != nil {
		return err
	}
	nodeSelector, err := parseNodeSelectors(o.nodeSelectors)
	if err != nil {
		return err
	}
	dataPVC, err := resolveRunRayJobDataPVC(o)
	if err != nil {
		return err
	}

	gpuResourceMode := o.gpuResourceMode
	if o.migProfile != "" && gpuResourceMode != "mig" {
		gpuResourceMode = "mig"
	}
	normalizedGPUResourceMode, err := manifest.NormalizeGPUResourceMode(gpuResourceMode)
	if err != nil {
		return fmt.Errorf("compute.gpu_resource_mode: %w", err)
	}

	namespaceExplicit := strings.TrimSpace(o.namespace) != ""
	namespace := strings.TrimSpace(o.namespace)

	topo := resolvedRunTopologyFlags(o.runPlacement)
	topoChanged := func(flag string) bool { return resolvedRunTopologyFieldSet(o.runPlacement, flag) }
	selected := o.selectedWorkloadProfile
	if err := validateSelectedWorkloadProfileMode(selected, o.dryRun); err != nil {
		return err
	}
	warnings := []string{}
	topologyHolder := jobrender.Options{}
	topoWarnings, err := topo.applyWithChangedAndWorkspaceQueue(&topologyHolder, topoChanged, o.workspaceQueueResolved)
	if err != nil {
		return err
	}
	configureGPUQueueModeWithChanged(normalizedGPUResourceMode, &topologyHolder, topoChanged)
	nodeSelector, err = mergeNodeSelectors(nodeSelector, topologyHolder.NodeSelector)
	if err != nil {
		return err
	}
	warnings = append(warnings, topoWarnings...)

	p := selected.Render
	topologyHolder.GPUClass = runtopology.ResolveGPUClass(p, topologyHolder.GPUClass)
	var runner *kube.Runner
	if o.dryRun != "client" {
		runner = kube.New(kubeContext)
	}
	allowImplicitAuto := false
	resolveWarnings, err := resolveAccessibleQueueNamespace(ctx, runner, namespaceExplicit, &namespace, &topologyHolder, o.dryRun, "rayjobs.ray.io", allowImplicitAuto)
	if err == nil && o.dryRun == "client" && strings.TrimSpace(namespace) == "" {
		namespace = clientDryRunNamespacePlaceholder
		warnings = append(warnings, clientDryRunPlaceholderWarning("namespace"))
	}
	if err == nil {
		namespace, err = requireWorkloadNamespace(namespace)
	}
	if err != nil {
		return err
	}
	request.Options.namespace = namespace
	if o.dryRun != "client" {
		if err := secretpreflight.ValidateRequiredEnv(ctx, runner, namespace, envSecrets); err != nil {
			return err
		}
	}
	warnings = append(warnings, resolveWarnings...)
	explicitAuto, implicitAuto := prepareAutoQueueRender(&topologyHolder, allowImplicitAuto, o.dryRun)

	capture := buildRayJobCaptureMetadata(ctx, captureCommand, name, namespace, o.image, o.workers, o.gpusPerWorker, dataPVC, o.configHash)
	capture = addRunWorkspaceMetadata(capture, o.workspace, o.workspaceResultScope)
	capture = addLaunchMetadata(capture, topologyHolder.GPUClass, selected.Selection.Profile.Name, o.script, o.launcher, o.workers, o.gpusPerWorker)
	capture = addLaunchGPUResources(capture, normalizedGPUResourceMode, o.migProfile)
	labels, annotations := experiment.MergeMetadata(topologyHolder.Labels, topologyHolder.Annotations, capture)
	labels = workloadmeta.StampWorkspace(labels, o.workspace)
	if o.submissionID != "" {
		annotations[workloadmeta.AnnotationSubmissionID] = o.submissionID
	}
	_, resolvedOutput, err := resolveRunRayJobOutput(o, name)
	if err != nil {
		return err
	}
	resultAnnotations, outputDir, outputWritable := outputAnnotationsFromLocation(resolvedOutput.location)
	if o.workspaceResultScope != "" && outputDir != "" {
		if err := validateRunOutputScope(outputDir, o.workspaceResultScope); err != nil {
			return fmt.Errorf("storage.output %q is outside TauWorkspace %q result scope %q", outputDir, o.workspace, o.workspaceResultScope)
		}
	}
	for key, value := range resultAnnotations {
		annotations[key] = value
	}
	artifactPublication := artifactpublish.Runtime{
		Mode:          o.outputPublish,
		OutputDir:     outputDir,
		StagingDir:    filepath.ToSlash(filepath.Join(storage.HotRoot, "tau-output", name)),
		PublicationID: o.artifactPublicationID,
	}
	if artifactPublication.Enabled() {
		if !outputWritable {
			return fmt.Errorf("storage.publish=staged requires storage.output backed by a writable PVC")
		}
		if err := artifactPublication.Validate(); err != nil {
			return err
		}
		annotations[workloadmeta.AnnotationArtifactPublication] = artifactPublication.Mode
		annotations[workloadmeta.AnnotationArtifactPublicationID] = artifactPublication.PublicationID
	}
	var metricsRuntime metricsoffload.Runtime
	if o.metricsOffloadEnabled {
		metricsRuntime, err = resolveResolvedMetricsOffload(o.resolvedDirectRunOptions, name, namespace, kubeContext, outputDir, outputWritable, annotations)
		if err != nil {
			return err
		}
		metricsRuntime.Tags = addStableMetricsLaunchTag(metricsRuntime.Tags, capture)
		annotations[experiment.AnnotationExperimentSource] = "stellar"
		annotations[workloadmeta.AnnotationMetricsSession] = o.metricsSessionID
	}
	labels, annotations, err = stampSelectedWorkloadProfile(labels, annotations, selected)
	if err != nil {
		return err
	}

	projectArchive, scriptName, err := buildResolvedProjectArchive(o)
	if err != nil {
		return err
	}

	renderRayJob := func() ([]byte, error) {
		return rayjobrender.Render(rayjobrender.Options{
			Name:                    name,
			Namespace:               namespace,
			ServiceAccountName:      o.serviceAccountName,
			ScriptName:              scriptName,
			Script:                  scriptBytes,
			ProjectArchive:          projectArchive,
			Image:                   o.image,
			Workers:                 o.workers,
			GPUsPerWorker:           o.gpusPerWorker,
			Launcher:                o.launcher,
			GPUResourceMode:         normalizedGPUResourceMode,
			MIGProfile:              o.migProfile,
			RuntimePip:              o.runtimePip,
			Env:                     env,
			EnvSecrets:              envSecrets,
			RedactSecrets:           o.dryRun == "client",
			SecurityMode:            o.securityMode,
			ShmSize:                 o.shmSize,
			RDMA:                    runconfig.NormalizeRDMA(o.rdma),
			TTLSecondsAfterFinished: o.ttlSecondsAfterFinished,
			DataPVC:                 dataPVC,
			Profile:                 p,
			TopologyOptions:         topologyOptionsFromSubmit(topologyHolder),
			NodeSelector:            nodeSelector,
			Labels:                  labels,
			Annotations:             annotations,
			OutputDir:               outputDir,
			ArtifactPublish:         artifactPublication,
			CheckpointArtifact:      o.checkpointArtifact,
			CheckpointRunDir:        o.checkpointRunDir,
			HotSize:                 o.hotSize,
			MetricsOffload:          metricsRuntime,
			Resources: rayjobrender.Resources{
				CPURequest:    o.cpuRequest,
				MemoryRequest: o.memoryRequest,
				CPULimit:      o.cpuLimit,
				MemoryLimit:   o.memoryLimit,
				Head: rayjobrender.ResourceOverrides{
					CPURequest:    o.headCPURequest,
					MemoryRequest: o.headMemoryRequest,
					CPULimit:      o.headCPULimit,
					MemoryLimit:   o.headMemoryLimit,
				},
				Worker: rayjobrender.ResourceOverrides{
					CPURequest:    o.workerCPURequest,
					MemoryRequest: o.workerMemoryRequest,
					CPULimit:      o.workerCPULimit,
					MemoryLimit:   o.workerMemoryLimit,
				},
			},

			TuneMetric:              o.tuneMetric,
			TuneMode:                o.tuneMode,
			TuneNumSamples:          o.tuneNumSamples,
			TuneMaxConcurrentTrials: o.tuneMaxConcurrentTrials,
			TuneParamSpace:          o.tuneParamSpace,

			AllowNCCLOverride: o.allowNCCLOverride,

			RayTrainConfig:        rayTrainConfigForRender(o),
			AzureWorkloadIdentity: o.azureWorkloadIdentity,
		})
	}
	rendered, err := renderRayJob()
	if err != nil {
		return fmt.Errorf("render: %w", err)
	}
	autoWarnings, err := topo.resolveAutoQueueFromManifest(ctx, runner, namespace, &topologyHolder, rendered, o.dryRun, explicitAuto, implicitAuto)
	if err != nil {
		return err
	}
	if explicitAuto || implicitAuto {
		rendered, err = renderRayJob()
		if err != nil {
			return fmt.Errorf("render: %w", err)
		}
	}
	warnings = append(warnings, autoWarnings...)
	if o.dryRun != "client" {
		if err := validateRenderedPodPreemptionPolicy(ctx, runner, rendered, o.podPreemptionPolicy); err != nil {
			return err
		}
		rendered, err = prepareGeneratedQueueTopology(
			ctx,
			runner,
			namespace,
			rendered,
			&topologyHolder,
			queueValidationPolicy{ClusterQueue: selected.ClusterQueue},
			renderRayJob,
		)
		if err != nil {
			return err
		}
	}
	for _, warning := range warnings {
		fmt.Fprintln(stderr, warning)
	}
	if o.dryRun == "client" {
		_, err := stdout.Write(rendered)
		return err
	}
	if runner == nil {
		runner = kube.New(kubeContext)
	}
	result, err := submitRunWorkload(ctx, runner, runSubmission{
		Resource:     "rayjob.ray.io",
		Name:         name,
		Namespace:    namespace,
		SubmissionID: o.submissionID,
		Manifest:     rendered,
		DryRun:       o.dryRun,
	})
	fmt.Fprint(stdout, result.Output)
	if err != nil {
		return err
	}
	if o.dryRun == "" {
		fmt.Fprint(stdout, formatRayJobSubmitHandoff(name, namespace, kubeContext))
	}
	return nil
}

func rayTrainConfigForRender(o resolvedRunRayJobOptions) map[string]any {
	if o.tuneParamSpace != "" || len(o.configs) == 0 {
		return nil
	}
	return o.configs
}

func buildProjectArchive(o unresolvedRunOptions) ([]byte, string, error) {
	return buildResolvedProjectArchive(resolveRunRayJobOptions(o))
}

func buildResolvedProjectArchive(o resolvedRunRayJobOptions) ([]byte, string, error) {
	dir := strings.TrimSpace(o.workingDir)
	if dir == "" {
		return nil, filepath.Base(o.script), nil
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, "", fmt.Errorf("run.working_dir: %w", err)
	}
	scriptAbs, err := filepath.Abs(o.script)
	if err != nil {
		return nil, "", fmt.Errorf("run.entrypoint: %w", err)
	}
	rel, err := filepath.Rel(root, scriptAbs)
	if err != nil || strings.HasPrefix(rel, "..") {
		return nil, "", fmt.Errorf(
			"run.entrypoint %s must live inside run.working_dir %s; Ray unpacks the project archive as the working directory, so an entrypoint outside it would not be shipped",
			o.script, dir)
	}

	archive, files, err := projectzip.Build(projectzip.Options{
		Dir:      root,
		Excludes: o.workingDirExcludes,
		MaxBytes: maxProjectArchiveInputBytes,
	})
	if err != nil {
		if len(files) > 0 {
			return nil, "", fmt.Errorf("run.working_dir: %w\n\nLargest files:%s\n\nExclude what the run does not need with run.working_dir_excludes, or keep large data on a PVC instead of in the project directory.",
				err, projectzip.DescribeLargest(files, 5))
		}
		return nil, "", fmt.Errorf("run.working_dir: %w", err)
	}
	if len(archive) > rayjobrender.MaxProjectArchiveBytes {
		return nil, "", fmt.Errorf(
			"run.working_dir %s packages to %d bytes, which exceeds the limit of %d bytes (%d KiB).\n"+
				"The archive ships in the head and every worker pod template, so it counts more than once "+
				"against the Kubernetes object-size budget.\n\nLargest files:%s\n\n"+
				"Exclude what the run does not need with run.working_dir_excludes, keep large inputs on a PVC, "+
				"or bake heavy dependencies into a custom Ray image.",
			dir, len(archive), rayjobrender.MaxProjectArchiveBytes, rayjobrender.MaxProjectArchiveBytes>>10,
			projectzip.DescribeLargest(files, 5))
	}
	return archive, filepath.ToSlash(rel), nil
}
