// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"time"

	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/runconfig"
)

type runDispatchInput struct {
	engine         string
	file           string
	workloadKind   string
	nameFromConfig bool
}

type runRouting struct {
	namespace              string
	workspace              string
	kubeContext            string
	dryRun                 string
	workspaceResultScope   string
	submissionID           string
	configHash             string
	workspaceQueueResolved bool
	workspaceClusterQueue  string
	workspaceTeam          string
}

type runRoutingInput struct {
	workspaceExplicit   bool
	kubeContextExplicit bool
	kubeContextFromFlag bool
}

type runPlacement struct {
	profileName               string
	profileNameExplicit       bool
	queue                     string
	workloadProfileSnapshot   string
	selectedWorkloadProfile   *selectedWorkloadProfile
	deferHotVolumeCapacity    bool
	directJobProfile          *profile.Profile
	team                      string
	lane                      string
	gpuClass                  string
	mode                      string
	topology                  string
	shape                     string
	priorityTier              string
	workloadPriorityClass     string
	podPriorityClass          string
	podPreemptionPolicy       string
	nodeSelectors             []string
	clearNodeSelector         bool
	disableDefaultPriorities  bool
	disablePrioritiesExplicit bool
	explicitPolicyFields      map[string]bool
	gpuResourceMode           string
	migProfile                string
}

type runPayloadInput struct {
	script       string
	mainScript   string
	configDir    string
	workingDir   dispatchWorkingDir
	source       *runconfig.Source
	extraScripts []string
}

type workingDirKind uint8

const (
	workingDirUnset workingDirKind = iota
	workingDirRayProject
	workingDirJobContainer
)

type dispatchWorkingDir struct {
	kind     workingDirKind
	path     string
	excludes []string
}

func rayProjectWorkingDirectory(path string, excludes []string) dispatchWorkingDir {
	return dispatchWorkingDir{
		kind:     workingDirRayProject,
		path:     path,
		excludes: append([]string{}, excludes...),
	}
}

func jobContainerWorkingDirectory(path string) dispatchWorkingDir {
	return dispatchWorkingDir{kind: workingDirJobContainer, path: path}
}

func (w dispatchWorkingDir) rayProjectPath() string {
	if w.kind != workingDirRayProject {
		return ""
	}
	return w.path
}

func (w dispatchWorkingDir) jobContainerPath() string {
	if w.kind != workingDirJobContainer {
		return ""
	}
	return w.path
}

type runContainerRuntime struct {
	image                 string
	env                   []string
	envSecrets            []string
	securityMode          string
	rdma                  runconfig.RDMA
	serviceAccountName    string
	azureWorkloadIdentity bool
}

type runRuntimeInput struct {
	runContainerRuntime

	runtimePip        []string
	envKV             []string
	keyVault          string
	kvTenantID        string
	kvClientID        string
	secretPayloadPath string
}

type runDirectStorage struct {
	dataPVC               string
	resultPVC             string
	output                string
	outputPublish         string
	checkpointArtifact    string
	hotSize               string
	artifactPublicationID string
}

type runStorageInput struct {
	runDirectStorage

	volumeSpecs []string
	mountSpecs  []string
	imageAssets []runconfig.ImageAsset
}

type runResourceLimits struct {
	cpuRequest    string
	memoryRequest string
	cpuPerGPU     string
	memoryPerGPU  string
	cpuLimit      string
	memoryLimit   string
}

func (r runResourceLimits) scalePerGPU(gpus int, workerCPU, workerMem string) (string, string, error) {
	return runconfig.Compute{
		CPURequest:    r.cpuRequest,
		MemoryRequest: r.memoryRequest,
		CPUPerGPU:     r.cpuPerGPU,
		MemoryPerGPU:  r.memoryPerGPU,
		WorkerCPUReq:  workerCPU,
		WorkerMemReq:  workerMem,
	}.ScalePerGPU(gpus)
}

type runRayJobResources struct {
	headCPURequest      string
	headMemoryRequest   string
	headCPULimit        string
	headMemoryLimit     string
	workerCPURequest    string
	workerMemoryRequest string
	workerCPULimit      string
	workerMemoryLimit   string
	workers             int
	gpusPerWorker       int
}

type runComputeInput struct {
	runResourceLimits
	runRayJobResources

	cpuWorkers            int
	jobGPUs               *int
	jobGPUsExplicit       bool
	workersExplicit       bool
	gpusPerWorkerExplicit bool
}

type runProfile struct {
	profiler        string
	profileRank     string
	profileWarmup   string
	profileDuration string
}

type runDirectMetrics struct {
	metricsHistory                      []string
	metricsSessionID                    string
	metricsOffloadEnabled               bool
	metricsOffloadRuntime               string
	metricsOffloadImage                 string
	metricsOffloadOut                   string
	metricsOffloadDeliveryMode          string
	metricsOffloadADXClusterURI         string
	metricsOffloadADXDatabase           string
	metricsOffloadADXTable              string
	metricsOffloadADXMapping            string
	metricsOffloadADXClientID           string
	metricsOffloadADXMaxAttempts        int
	metricsOffloadADXRetryBackoff       string
	metricsOffloadADXFinalStatusTimeout string
	checkpointPath                      string
	experiment                          runExperimentMetadata
}

type runObservabilityInput struct {
	runProfile
	runDirectMetrics
}

type runRayJobTuning struct {
	tuneMetric              string
	tuneMode                string
	tuneParamSpace          string
	tuneNumSamples          int
	tuneMaxConcurrentTrials int
	allowNCCLOverride       bool
}

type runExecutionInput struct {
	runRayJobTuning

	launcher                string
	processesPerNode        int
	nodes                   int
	nodesExplicit           bool
	ttlSecondsAfterFinished int64
	ttlExplicit             bool
	configs                 map[string]any
	smokePairs              int
	upstreamCheckpoint      string
}

type runResilienceInput struct {
	maxRetries     int
	retryOn        []string
	backoffInitial time.Duration
	backoffMax     time.Duration
}

type unresolvedRunOptions struct {
	runDispatchInput
	runRouting
	runRoutingInput
	runPlacement
	runPayloadInput
	runRuntimeInput
	runStorageInput
	runComputeInput
	runObservabilityInput
	runExecutionInput
	runResilienceInput
}

func defaultRunDispatchOptions() unresolvedRunOptions {
	o := unresolvedRunOptions{}
	o.workers = 1
	o.gpusPerWorker = 1
	return o
}
