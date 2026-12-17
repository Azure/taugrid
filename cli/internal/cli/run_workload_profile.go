// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/taugrid/cli/internal/manifest"
	"github.com/Azure/taugrid/core/kueueapi"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/runconfig"
	runtopology "github.com/Azure/taugrid/core/topology"
	"github.com/Azure/taugrid/core/workloadmeta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	hotVolumeCapacityWaitTimeout  = 10 * time.Minute
	hotVolumeCapacityPollInterval = 5 * time.Second
)

type selectedWorkloadProfile struct {
	Selection    profile.Selection
	Render       profile.Profile
	ClusterQueue string
}

func resolveSnapshotRunWorkloadProfile(ctx context.Context, o unresolvedRunOptions) (unresolvedRunOptions, error) {
	if strings.TrimSpace(o.workloadProfileSnapshot) == "" {
		return o, fmt.Errorf("policy.workload_profile_snapshot is required for snapshot profile resolution")
	}
	if o.dryRun != "client" {
		return o, fmt.Errorf(
			"policy.workload_profile_snapshot requires --dry-run=client; snapshots cannot be used for server dry-run or apply",
		)
	}
	for _, scope := range []struct {
		field string
		value string
	}{
		{field: "policy.namespace", value: o.namespace},
		{field: "policy.team", value: o.team},
		{field: "policy.lane", value: o.lane},
	} {
		if strings.TrimSpace(scope.value) == "" {
			return o, fmt.Errorf(
				"%s is required with policy.workload_profile_snapshot so offline profile selection has explicit namespace/team/lane authorization scope",
				scope.field,
			)
		}
	}
	data, err := os.ReadFile(o.workloadProfileSnapshot)
	if err != nil {
		return o, fmt.Errorf("read policy.workload_profile_snapshot %q: %w", o.workloadProfileSnapshot, err)
	}
	provider, err := profile.DecodeSnapshotProvider(data)
	if err != nil {
		return o, fmt.Errorf("load policy.workload_profile_snapshot %q: %w", o.workloadProfileSnapshot, err)
	}
	return selectRunWorkloadProfile(ctx, o, provider)
}

func resolveClusterRunWorkloadProfile(ctx context.Context, o unresolvedRunOptions) (unresolvedRunOptions, error) {
	kubeContext := firstNonEmpty(o.kubeContext, defaultKubeContext())
	client, err := newClusterProfileClient(kubeContext)
	if err != nil {
		return o, err
	}
	if o.workspaceTeam != "" && !o.profileNameExplicit && o.workloadProfileSnapshot == "" && o.file == "" && o.engine == runconfig.EngineJob {
		cluster, err := client.Resource(profile.TauClusterGVR).Get(ctx, profile.TauClusterName, metav1.GetOptions{})
		if err != nil {
			return o, fmt.Errorf("resolve direct job capacity policy: %w", err)
		}
		team, _, err := unstructured.NestedString(cluster.Object, "spec", "queues", "capacityTeamRef", "name")
		if err != nil {
			return o, err
		}
		shared, _, err := unstructured.NestedBool(cluster.Object, "spec", "queues", "shareTeamQuotas")
		if err != nil {
			return o, err
		}
		if shared && team != "" {
			return o, fmt.Errorf("shareTeamQuotas and capacityTeamRef are mutually exclusive")
		}
		profiles, _, err := unstructured.NestedSlice(cluster.Object, "spec", "workloadProfiles")
		if err != nil {
			return o, err
		}
		if (shared || team == o.workspaceTeam) && len(profiles) == 0 {
			return resolveCapacityJob(o, cluster, shared)
		}
	}
	return selectRunWorkloadProfile(ctx, o, profile.NewClusterProvider(client))
}

func resolveCapacityJob(o unresolvedRunOptions, cluster *unstructured.Unstructured, shared bool) (unresolvedRunOptions, error) {
	phase, _, err := unstructured.NestedString(cluster.Object, "status", "phase")
	if err != nil {
		return o, err
	}
	observed, _, err := unstructured.NestedInt64(cluster.Object, "status", "observedGeneration")
	if err != nil {
		return o, err
	}
	mode, _, err := unstructured.NestedString(cluster.Object, "spec", "managementMode")
	if err != nil {
		return o, err
	}
	if phase != "Ready" || cluster.GetGeneration() < 1 || observed != cluster.GetGeneration() || mode != "Reconcile" || cluster.GetDeletionTimestamp() != nil {
		return o, fmt.Errorf("direct jobs require a Ready TauCluster with current observedGeneration in Reconcile mode")
	}
	canonicalQueue := managedWorkspaceClusterQueueName(o.workspace)
	if !o.workspaceQueueResolved || canonicalQueue == "" || o.queue == "" || o.workspaceClusterQueue != canonicalQueue || (!shared && o.queue != canonicalQueue) {
		return o, fmt.Errorf("direct jobs require verified team-managed TauWorkspace LocalQueue and ClusterQueue routing")
	}
	if o.team != "" && o.team != o.workspaceTeam {
		return o, fmt.Errorf("policy.team %q conflicts with TauWorkspace team %q", o.team, o.workspaceTeam)
	}
	if !jobGPUsWereExplicit(o) || o.jobGPUs == nil || *o.jobGPUs < 0 {
		return o, fmt.Errorf("direct jobs require explicit non-negative compute.gpus (use 0 for CPU jobs)")
	}
	if o.shape != "" {
		return o, fmt.Errorf("direct jobs use explicit compute.gpus, not policy.shape")
	}
	if o.priorityTier != "" && (o.workloadPriorityClass != "" || o.podPriorityClass != "" || o.disableDefaultPriorities) {
		return o, fmt.Errorf("priority tier cannot be combined with explicit priority classes or disabled default priorities")
	}
	o.team = o.workspaceTeam
	o.directJobProfile = &profile.Profile{
		Queue:     o.queue,
		Topology:  profile.Topology{Placement: profile.PlacementUnconstrained},
		Resources: profile.Resources{GPU: profile.GPUContract{Count: *o.jobGPUs}},
	}
	return o, nil
}

func selectRunWorkloadProfile(
	ctx context.Context,
	o unresolvedRunOptions,
	provider *profile.Provider,
) (unresolvedRunOptions, error) {
	profileName := o.profileName
	if !o.profileNameExplicit && (o.explicitPolicyFields != nil || o.selectedWorkloadProfile != nil) {
		profileName = ""
	}
	selection, err := provider.Select(ctx, profile.SelectionRequest{
		Name:          profileName,
		Namespace:     o.namespace,
		Team:          o.team,
		Lane:          o.lane,
		GPUsPerWorker: requestedProfileGPUs(o),

		DeferHotVolumeCapacity: o.deferHotVolumeCapacity,
	})
	if err != nil {
		return o, err
	}
	renderProfile, err := selection.Profile.RenderProfile(o.namespace, o.team, o.lane)
	if err != nil {
		return o, fmt.Errorf("convert workload profile %q for rendering: %w", selection.Profile.Name, err)
	}
	return applySelectedWorkloadProfile(o, selection, renderProfile)
}

func hotVolumeCapacityDeferred(o unresolvedRunOptions) bool {
	return o.selectedWorkloadProfile != nil && o.selectedWorkloadProfile.Selection.HotVolumeCapacityDeferred
}

func awaitHotVolumeCapacity(
	ctx context.Context,
	w io.Writer,
	resolve func(context.Context, unresolvedRunOptions) (unresolvedRunOptions, error),
	o unresolvedRunOptions,
	timeout, interval time.Duration,
) (unresolvedRunOptions, error) {
	o.deferHotVolumeCapacity = true
	deadline := time.Now().Add(timeout)
	for waited := false; ; waited = true {
		resolved, err := resolve(ctx, o)
		if err != nil {
			return resolved, err
		}
		if !hotVolumeCapacityDeferred(resolved) {
			return resolved, nil
		}
		name := resolved.selectedWorkloadProfile.Selection.Profile.Name
		if !waited {
			fmt.Fprintf(w, "waiting up to %s for hot-volume capacity on workload profile %q...\n", timeout, name)
		}
		if !time.Now().Before(deadline) {
			return resolved, fmt.Errorf("workload profile %q still has no free hot-volume capacity after %s", name, timeout)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return resolved, ctx.Err()
		case <-timer.C:
		}
	}
}

func applySelectedWorkloadProfile(
	o unresolvedRunOptions,
	selection profile.Selection,
	renderProfile profile.Profile,
) (unresolvedRunOptions, error) {
	profileQueue := strings.TrimSpace(renderProfile.Queue)
	if o.workspaceQueueResolved {
		workspaceQueue := strings.TrimSpace(o.queue)
		if workspaceQueue == "" {
			return o, fmt.Errorf("verified TauWorkspace routing has no LocalQueue")
		}
		profileClusterQueue, err := selection.Profile.ClusterQueueFor(o.namespace, profileQueue)
		if err != nil {
			return o, fmt.Errorf("resolve workload profile queue binding: %w", err)
		}
		workspaceClusterQueue := strings.TrimSpace(o.workspaceClusterQueue)
		managedWorkspaceClusterQueue := managedWorkspaceClusterQueueName(o.workspace)
		if workspaceQueue == profileQueue && workspaceClusterQueue != managedWorkspaceClusterQueue {
			workspaceClusterQueue = strings.TrimSpace(profileClusterQueue)
		}
		if workspaceClusterQueue == "" {
			return o, fmt.Errorf(
				"verified TauWorkspace LocalQueue %q differs from workload profile %q queue %q but has no resolved ClusterQueue",
				workspaceQueue,
				selection.Profile.Name,
				profileQueue,
			)
		}
		if workspaceClusterQueue != strings.TrimSpace(profileClusterQueue) &&
			(workspaceQueue != profileQueue || workspaceClusterQueue != managedWorkspaceClusterQueue) {
			return o, fmt.Errorf(
				"verified TauWorkspace LocalQueue %q resolves to ClusterQueue %q and cannot replace %s workload profile %q queue %q bound to ClusterQueue %q",
				workspaceQueue,
				workspaceClusterQueue,
				selection.Profile.ExecutionTarget,
				selection.Profile.Name,
				profileQueue,
				profileClusterQueue,
			)
		}
		o.workspaceClusterQueue = workspaceClusterQueue
		renderProfile.Queue = workspaceQueue
	}
	if strings.TrimSpace(o.priorityTier) != "" &&
		(strings.TrimSpace(o.workloadPriorityClass) != "" ||
			strings.TrimSpace(o.podPriorityClass) != "" ||
			o.disableDefaultPriorities) {
		return o, fmt.Errorf(
			"priority tier cannot be combined with explicit priority classes or disabled default priorities",
		)
	}
	conflicts := []struct {
		field    string
		key      string
		explicit string
		selected string
	}{
		{field: "policy.queue", key: "queue", explicit: o.queue, selected: renderProfile.Queue},
		{field: "policy.mode", key: "mode", explicit: o.mode, selected: renderProfile.Topology.Mode},
		{field: "policy.topology", key: "topology", explicit: o.topology, selected: renderProfile.Topology.Placement},
		{field: "policy.workload_priority_class", key: "workload_priority_class", explicit: o.workloadPriorityClass, selected: renderProfile.Topology.WorkloadPriorityClassName},
		{field: "policy.pod_priority_class", key: "pod_priority_class", explicit: o.podPriorityClass, selected: renderProfile.Topology.PodPriorityClassName},
	}
	for _, conflict := range conflicts {
		explicit := strings.TrimSpace(conflict.explicit)
		if conflict.key == "queue" && !o.workspaceQueueResolved && strings.EqualFold(explicit, "auto") {
			continue
		}
		wasExplicit := policyFieldWasExplicit(o, conflict.key, explicit != "")
		if conflict.key == "queue" && o.workspaceQueueResolved {
			wasExplicit = true
		}
		if wasExplicit && explicit != "" &&
			explicit != strings.TrimSpace(conflict.selected) {
			return o, fmt.Errorf(
				"%s=%q conflicts with authoritative workload profile %q value %q",
				conflict.field,
				explicit,
				selection.Profile.Name,
				conflict.selected,
			)
		}
	}
	if o.disablePrioritiesExplicit &&
		o.disableDefaultPriorities != renderProfile.Topology.DisableDefaultPriorities {
		return o, fmt.Errorf(
			"policy.disable_default_priorities=%t conflicts with authoritative workload profile %q value %t",
			o.disableDefaultPriorities,
			selection.Profile.Name,
			renderProfile.Topology.DisableDefaultPriorities,
		)
	}
	for _, unsupported := range []struct {
		field string
		key   string
		set   bool
	}{
		{field: "policy.shape", key: "shape", set: strings.TrimSpace(o.shape) != ""},
		{field: "policy.node_selector", key: "node_selector", set: len(o.nodeSelectors) > 0},
		{field: "policy.clear_node_selector", key: "clear_node_selector", set: o.clearNodeSelector},
	} {
		if policyFieldWasExplicit(o, unsupported.key, unsupported.set) {
			return o, fmt.Errorf(
				"%s cannot be combined with authoritative workload profile %q; select a profile with the required platform placement",
				unsupported.field,
				selection.Profile.Name,
			)
		}
	}

	rawGPUClass := runtopology.NormalizeGPUClass(o.gpuClass)
	if rawGPUClass != "" && rawGPUClass != runtopology.GPUClassAny {
		if selection.Profile.GPUsPerWorker == 0 {
			return o, fmt.Errorf("policy.gpu_class %q cannot be used with CPU-only workload profile %q", rawGPUClass, selection.Profile.Name)
		}
		if !runtopology.IsSupportedGPUClass(rawGPUClass) {
			return o, fmt.Errorf("unsupported policy.gpu_class %q; use one of %s", o.gpuClass, strings.Join(runtopology.SupportedGPUClasses(), ", "))
		}
	}
	if rawGPUClass != "" {
		if err := runtopology.ValidateGPUClassNodeSelector(rawGPUClass, renderProfile.NodeSelector); err != nil {
			return o, fmt.Errorf("policy.gpu_class conflicts with authoritative workload profile %q: %w", selection.Profile.Name, err)
		}
	}
	gpuClass := rawGPUClass
	if gpuClass == runtopology.GPUClassAny {
		gpuClass = ""
	}
	o.gpuClass = gpuClass

	profileWorkers := int(selection.Profile.WorkerCount)
	profileGPUs := int(selection.Profile.GPUsPerWorker)
	if o.file != "" {
		if o.workersExplicit && o.workers != profileWorkers {
			return o, profileCardinalityConflict(selection.Profile.Name, "compute.workers", o.workers, profileWorkers)
		}
		if jobGPUsWereExplicit(o) && o.jobGPUs != nil && *o.jobGPUs != profileGPUs {
			return o, profileCardinalityConflict(selection.Profile.Name, "compute.gpus", *o.jobGPUs, profileGPUs)
		}
		if o.gpusPerWorkerExplicit && o.gpusPerWorker != profileGPUs {
			return o, profileCardinalityConflict(selection.Profile.Name, "compute.gpus_per_worker", o.gpusPerWorker, profileGPUs)
		}
		o.workers = profileWorkers
		o.gpusPerWorker = profileGPUs
	} else {
		engine, err := resolveDirectRunEngine(o)
		if err != nil {
			return o, err
		}
		switch engine {
		case directRunEngineJob:
			if jobGPUsWereExplicit(o) && o.jobGPUs != nil && *o.jobGPUs != profileGPUs {
				return o, profileCardinalityConflict(selection.Profile.Name, "compute.gpus", *o.jobGPUs, profileGPUs)
			}
			if o.nodesExplicit && o.nodes != profileWorkers {
				return o, profileCardinalityConflict(selection.Profile.Name, "execution.nodes", o.nodes, profileWorkers)
			}
			gpus := profileGPUs
			o.jobGPUs = &gpus
			o.nodes = profileWorkers
		case directRunEngineRayJob:
			if o.workersExplicit && o.workers != profileWorkers {
				return o, profileCardinalityConflict(selection.Profile.Name, "compute.workers", o.workers, profileWorkers)
			}
			if o.gpusPerWorkerExplicit && o.gpusPerWorker != profileGPUs {
				return o, profileCardinalityConflict(selection.Profile.Name, "compute.gpus_per_worker", o.gpusPerWorker, profileGPUs)
			}
			o.workers = profileWorkers
			o.gpusPerWorker = profileGPUs
		}
	}

	o.profileName = selection.Profile.Name
	o.queue = renderProfile.Queue
	o.mode = renderProfile.Topology.Mode
	o.topology = renderProfile.Topology.Placement
	if strings.TrimSpace(o.priorityTier) != "" {
		o.workloadPriorityClass = ""
		o.podPriorityClass = ""
		o.disableDefaultPriorities = false
	} else {
		o.workloadPriorityClass = renderProfile.Topology.WorkloadPriorityClassName
		o.podPriorityClass = renderProfile.Topology.PodPriorityClassName
		o.disableDefaultPriorities = renderProfile.Topology.DisableDefaultPriorities
	}
	clusterQueue := ""
	if o.workspaceQueueResolved && strings.TrimSpace(o.workspaceClusterQueue) != "" {
		clusterQueue = o.workspaceClusterQueue
	} else if o.selectedWorkloadProfile != nil {
		clusterQueue = o.selectedWorkloadProfile.ClusterQueue
	}
	if clusterQueue == "" {
		resolvedClusterQueue, err := selection.Profile.ClusterQueueFor(o.namespace, renderProfile.Queue)
		if err != nil {
			return o, fmt.Errorf("resolve authoritative workload profile queue binding: %w", err)
		}
		clusterQueue = resolvedClusterQueue
	}
	if managedClusterQueue := managedWorkspaceClusterQueueName(o.workspace); managedClusterQueue != "" &&
		strings.TrimSpace(o.workspaceClusterQueue) == managedClusterQueue {
		clusterQueue = managedClusterQueue
	}
	if o.file != "" {
		effectiveMode, err := resolveManagedWorkflowGPUResourceMode(o.gpuResourceMode, o.migProfile)
		if err != nil {
			return o, err
		}
		o.gpuResourceMode = effectiveMode
	}
	if gpuClass != "" && selection.Profile.ExecutionTarget != profile.ExecutionTargetMultiKueue {
		if err := validateSelectedWorkloadProfileGPUClass(o, selection.Profile, clusterQueue, gpuClass); err != nil {
			return o, err
		}
	}
	o.selectedWorkloadProfile = &selectedWorkloadProfile{
		Selection:    selection,
		Render:       renderProfile,
		ClusterQueue: clusterQueue,
	}
	return o, nil
}

func policyFieldWasExplicit(o unresolvedRunOptions, field string, fallback bool) bool {
	if o.explicitPolicyFields != nil {
		return o.explicitPolicyFields[field]
	}
	return o.selectedWorkloadProfile == nil && fallback
}

func requestedProfileGPUs(o unresolvedRunOptions) *int32 {
	jobGPUs := func() *int32 {
		if jobGPUsWereExplicit(o) && o.jobGPUs != nil {
			gpus := int32(*o.jobGPUs)
			return &gpus
		}
		return nil
	}
	gpusPerWorker := func() *int32 {
		if o.gpusPerWorkerExplicit {
			gpus := int32(o.gpusPerWorker)
			return &gpus
		}
		return nil
	}
	if o.file != "" {
		if gpus := jobGPUs(); gpus != nil {
			return gpus
		}
		return gpusPerWorker()
	}
	engine, err := resolveDirectRunEngine(o)
	if err != nil {
		return nil
	}
	switch engine {
	case directRunEngineJob:
		return jobGPUs()
	case directRunEngineRayJob:
		return gpusPerWorker()
	}
	return nil
}

func jobGPUsWereExplicit(o unresolvedRunOptions) bool {
	return o.jobGPUsExplicit || o.selectedWorkloadProfile == nil && o.jobGPUs != nil
}

func profileCardinalityConflict(profileName, field string, explicit, selected int) error {
	return fmt.Errorf(
		"%s=%d conflicts with authoritative workload profile %q value %d",
		field,
		explicit,
		profileName,
		selected,
	)
}

func stampSelectedWorkloadProfile(
	labels map[string]string,
	annotations map[string]string,
	selected *selectedWorkloadProfile,
) (map[string]string, map[string]string, error) {
	if selected == nil {
		return labels, annotations, fmt.Errorf("no TauCluster workload profile was selected for rendering")
	}
	if labels == nil {
		labels = map[string]string{}
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	labels[workloadmeta.LabelProfile] = selected.Selection.Profile.Name
	annotations[workloadmeta.AnnotationTauClusterGeneration] = strconv.FormatInt(selected.Selection.Generation, 10)
	annotations[workloadmeta.AnnotationWorkloadProfileSetHash] = selected.Selection.ProfileSetHash
	annotations[workloadmeta.AnnotationWorkloadProfileName] = selected.Selection.Profile.Name
	return labels, annotations, nil
}

func validateSelectedWorkloadProfileMode(selected *selectedWorkloadProfile, dryRun string) error {
	if selected == nil {
		return fmt.Errorf("no TauCluster workload profile was selected for rendering")
	}
	if selected.Selection.Source == profile.ProfileSourceSnapshot && dryRun != "client" {
		return fmt.Errorf(
			"policy.workload_profile_snapshot requires --dry-run=client; snapshots cannot be used for server dry-run or apply",
		)
	}
	return nil
}

func selectedWorkloadProfileQueueValidationPolicy(selected *selectedWorkloadProfile, fallbackClusterQueue string) queueValidationPolicy {
	if selected == nil {
		return queueValidationPolicy{ClusterQueue: fallbackClusterQueue}
	}
	policy := queueValidationPolicy{
		ClusterQueue:    selected.ClusterQueue,
		ExecutionTarget: selected.Selection.Profile.ExecutionTarget,
	}
	if selected.Selection.Profile.ExecutionTarget != profile.ExecutionTargetMultiKueue {
		policy.GPUClassCapabilities = selected.Selection.Profile.GPUClassCapabilities
	}
	return policy
}

func validateSelectedWorkloadProfileGPUClass(
	o unresolvedRunOptions,
	resolved profile.ResolvedWorkloadProfile,
	clusterQueue string,
	gpuClass string,
) error {
	requestedResource, err := requestedWorkloadGPUResource(o)
	if err != nil {
		return err
	}
	cap, published := resolved.GPUClassCapabilityFor(clusterQueue, requestedResource)
	if !published {
		return nil
	}
	if cap.AllowsGPUClass(gpuClass) {
		return nil
	}
	availableDesc := firstNonEmpty(strings.Join(cap.GPUClasses, ", "), "none")
	return fmt.Errorf(
		"policy.gpu_class %q is not available for resource %q on ClusterQueue %q of workload profile %q; available %s values: %s",
		gpuClass,
		requestedResource,
		clusterQueue,
		resolved.Name,
		workloadmeta.NodeLabelGPUClass,
		availableDesc,
	)
}

func resolveManagedWorkflowGPUResourceMode(mode, migProfile string) (string, error) {
	gpuResourceMode, err := manifest.NormalizeGPUResourceMode(firstNonEmpty(mode, defaultGPUResourceMode()))
	if err != nil {
		return "", fmt.Errorf("compute.gpu_resource_mode: %w", err)
	}
	if strings.TrimSpace(migProfile) != "" && gpuResourceMode != manifest.GPUResourceModeMIG {
		gpuResourceMode = manifest.GPUResourceModeMIG
	}
	return gpuResourceMode, nil
}

func requestedWorkloadGPUResource(o unresolvedRunOptions) (string, error) {
	mode := strings.TrimSpace(o.gpuResourceMode)
	migProfile := strings.TrimSpace(o.migProfile)
	var normalized string
	var err error
	if o.file != "" {
		normalized, err = resolveManagedWorkflowGPUResourceMode(mode, migProfile)
		if err != nil {
			return "", err
		}
	} else {
		engine, err := resolveDirectRunEngine(o)
		if err != nil {
			return "", err
		}
		if engine == directRunEngineJob {
			normalized, err = manifest.NormalizeGPUResourceMode(mode)
			if err != nil {
				return "", fmt.Errorf("invalid compute.gpu_resource_mode %q: %w", o.gpuResourceMode, err)
			}
			if normalized != manifest.GPUResourceModeDevicePlugin {
				return "", fmt.Errorf("compute.gpu_resource_mode=%q is not supported for direct Jobs; direct Jobs support device-plugin GPUs", o.gpuResourceMode)
			}
			return "nvidia.com/gpu", nil
		}
		if migProfile != "" && mode != manifest.GPUResourceModeMIG {
			mode = manifest.GPUResourceModeMIG
		}
		normalized, err = manifest.NormalizeGPUResourceMode(mode)
		if err != nil {
			return "", fmt.Errorf("invalid compute.gpu_resource_mode %q: %w", o.gpuResourceMode, err)
		}
	}
	switch normalized {
	case manifest.GPUResourceModeDRA:
		return kueueapi.GPUResource, nil
	case manifest.GPUResourceModeMIG:
		if migProfile == "" {
			return "", fmt.Errorf("compute.gpu_resource_mode=mig requires compute.mig_profile to be set")
		}
		return manifest.MIGResourceName(migProfile), nil
	default:
		return "nvidia.com/gpu", nil
	}
}
