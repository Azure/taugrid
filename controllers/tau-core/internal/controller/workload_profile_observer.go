// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	tauv1alpha1 "github.com/Azure/taugrid/controllers/tau-core/api/v1alpha1"
	"github.com/Azure/taugrid/controllers/tau-core/internal/labelkeys"
	"github.com/Azure/taugrid/core/kueueapi"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/workloadmeta"
	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	multiKueueAdmissionCheckController = "kueue.x-k8s.io/multikueue"
	draGPUResourceName                 = "gpu.nvidia.com"
)

var (
	resourceSliceV1GVK      = schema.GroupVersionKind{Group: "resource.k8s.io", Version: "v1", Kind: "ResourceSliceList"}
	resourceSliceV1Beta1GVK = schema.GroupVersionKind{Group: "resource.k8s.io", Version: "v1beta1", Kind: "ResourceSliceList"}
)

type profileObservationState struct {
	status    profile.ProfileSetStatus
	condition metav1.Condition
}

type profileObservationInventory struct {
	reconciler *TauClusterReconciler

	nodesLoaded bool
	nodes       corev1.NodeList
	nodesErr    error

	draNodesLoaded bool
	draNodes       map[string]int64
	draNodesErr    error

	csiCapacitiesLoaded bool
	csiCapacities       storagev1.CSIStorageCapacityList
	csiCapacitiesErr    error
}

func (inv *profileObservationInventory) listNodes(ctx context.Context) (*corev1.NodeList, error) {
	if !inv.nodesLoaded {
		inv.nodesErr = inv.reconciler.List(ctx, &inv.nodes)
		inv.nodesLoaded = true
	}
	if inv.nodesErr != nil {
		return nil, inv.nodesErr
	}
	return &inv.nodes, nil
}

func (inv *profileObservationInventory) listDRAGPUNodes(ctx context.Context) (map[string]int64, error) {
	if !inv.draNodesLoaded {
		inv.draNodes, inv.draNodesErr = inv.reconciler.listDRAGPUNodes(ctx)
		inv.draNodesLoaded = true
	}
	if inv.draNodesErr != nil {
		return nil, inv.draNodesErr
	}
	return inv.draNodes, nil
}

func (inv *profileObservationInventory) listCSIStorageCapacities(ctx context.Context) (*storagev1.CSIStorageCapacityList, error) {
	if !inv.csiCapacitiesLoaded {
		inv.csiCapacitiesErr = inv.reconciler.List(ctx, &inv.csiCapacities)
		inv.csiCapacitiesLoaded = true
	}
	if inv.csiCapacitiesErr != nil {
		return nil, inv.csiCapacitiesErr
	}
	return &inv.csiCapacities, nil
}

func (r *TauClusterReconciler) observeWorkloadProfiles(
	ctx context.Context,
	cluster *tauv1alpha1.TauCluster,
) (profileObservationState, error) {
	generation := cluster.Generation
	state := profileObservationState{
		status: profile.ProfileSetStatus{
			ObservedGeneration: generation,
			Observed:           int32(len(cluster.Spec.WorkloadProfiles)),
			Profiles:           []profile.ResolvedWorkloadProfile{},
		},
	}
	inventory := &profileObservationInventory{reconciler: r}
	var observationErr error
	for _, declared := range cluster.Spec.WorkloadProfiles {
		resolved, err := r.observeWorkloadProfile(ctx, cluster, declared, inventory)
		observationErr = errors.Join(observationErr, err)
		if previous := previousResolvedProfile(cluster.Status.WorkloadProfiles.Profiles, resolved.Name); previous != nil {
			resolved.Conditions = mergeConditions(previous.Conditions, resolved.Conditions)
		}
		if readyCondition := findCondition(resolved.Conditions, profile.ConditionReady); readyCondition != nil &&
			readyCondition.Status == metav1.ConditionTrue {
			state.status.Ready++
		} else {
			state.status.Drifted++
		}
		state.status.Profiles = append(state.status.Profiles, resolved)
	}
	sort.Slice(state.status.Profiles, func(i, j int) bool {
		return state.status.Profiles[i].Name < state.status.Profiles[j].Name
	})

	hash, hashErr := profile.ProfileSetHash(state.status.Profiles)
	if hashErr == nil {
		state.status.ProfileSetHash = hash
	}

	switch {
	case state.status.Observed == 0:
		state.condition = condition(
			tauv1alpha1.ConditionWorkloadProfilesReady,
			metav1.ConditionTrue,
			"NoWorkloadProfiles",
			"no workload profiles are declared",
			generation,
		)
	case state.status.Drifted == 0:
		state.condition = condition(
			tauv1alpha1.ConditionWorkloadProfilesReady,
			metav1.ConditionTrue,
			"WorkloadProfilesReady",
			fmt.Sprintf("%d workload profiles resolved successfully", state.status.Ready),
			generation,
		)
	default:
		state.condition = condition(
			tauv1alpha1.ConditionWorkloadProfilesReady,
			metav1.ConditionFalse,
			"WorkloadProfilesNotReady",
			fmt.Sprintf("%d of %d workload profiles are not ready", state.status.Drifted, state.status.Observed),
			generation,
		)
	}
	return state, observationErr
}

func (r *TauClusterReconciler) observeWorkloadProfile(
	ctx context.Context,
	cluster *tauv1alpha1.TauCluster,
	declared profile.WorkloadProfile,
	inventory *profileObservationInventory,
) (profile.ResolvedWorkloadProfile, error) {
	generation := cluster.Generation
	normalized := profile.NormalizeWorkloadProfile(declared)
	resolved := profile.ResolvedWorkloadProfile{WorkloadProfile: normalized}
	if err := profile.ValidateWorkloadProfile(normalized); err != nil {
		message := fmt.Sprintf("invalid workload profile %q: %v", normalized.Name, err)
		resolved.Conditions = []metav1.Condition{
			condition(profile.ConditionLocalQueuesResolved, metav1.ConditionUnknown, "ValidationSkipped", message, generation),
			condition(profile.ConditionClusterQueuesReady, metav1.ConditionUnknown, "ValidationSkipped", message, generation),
			condition(profile.ConditionResourceFlavorsReady, metav1.ConditionUnknown, "ValidationSkipped", message, generation),
			condition(profile.ConditionTopologiesReady, metav1.ConditionUnknown, "ValidationSkipped", message, generation),
			condition(profile.ConditionPriorityClassesReady, metav1.ConditionUnknown, "ValidationSkipped", message, generation),
			condition(profile.ConditionExecutionReady, metav1.ConditionUnknown, "ValidationSkipped", message, generation),
		}
		if normalized.HotVolume != nil {
			resolved.Conditions = append(resolved.Conditions,
				condition(profile.ConditionHotVolumeReady, metav1.ConditionUnknown, "ValidationSkipped", message, generation))
		}
		resolved.Conditions = append(resolved.Conditions,
			condition(profile.ConditionReady, metav1.ConditionFalse, "InvalidWorkloadProfile", message, generation))
		return resolved, nil
	}

	namespaces := applicableQueueNamespaces(cluster, normalized)
	localOK := len(namespaces) > 0
	localIssues := make([]string, 0)
	if !localOK {
		localIssues = append(localIssues, fmt.Sprintf(
			"profile has global namespace applicability but spec.queues.sharedLocalQueues declares no %q LocalQueue",
			normalized.DefaultLocalQueue,
		))
	}
	clusterQueueNames := make(map[string]struct{})
	var observationErr error
	for _, namespace := range namespaces {
		localQueue := newQueueObject(localQueueGVK)
		key := client.ObjectKey{Namespace: namespace, Name: normalized.DefaultLocalQueue}
		if err := r.Get(ctx, key, localQueue); err != nil {
			localOK = false
			if apierrors.IsNotFound(err) {
				localIssues = append(localIssues, fmt.Sprintf("LocalQueue %s/%s does not exist", namespace, normalized.DefaultLocalQueue))
			} else {
				localIssues = append(localIssues, fmt.Sprintf("cannot read LocalQueue %s/%s: %v", namespace, normalized.DefaultLocalQueue, err))
				observationErr = errors.Join(observationErr, fmt.Errorf("read LocalQueue %s/%s: %w", namespace, normalized.DefaultLocalQueue, err))
			}
			continue
		}
		clusterQueueName, err := requiredNestedString(localQueue, "spec", "clusterQueue")
		if err != nil {
			localOK = false
			localIssues = append(localIssues, fmt.Sprintf("LocalQueue %s/%s is malformed: %v", namespace, normalized.DefaultLocalQueue, err))
			continue
		}
		resolved.LocalQueues = append(resolved.LocalQueues, profile.ResolvedLocalQueue{
			Namespace: namespace, Name: normalized.DefaultLocalQueue, ClusterQueue: clusterQueueName,
		})
		clusterQueueNames[clusterQueueName] = struct{}{}
	}
	resolved.Conditions = append(resolved.Conditions, observationCondition(
		profile.ConditionLocalQueuesResolved,
		localOK,
		"LocalQueuesResolved",
		"LocalQueuesNotResolved",
		fmt.Sprintf("%d applicable LocalQueues resolved", len(resolved.LocalQueues)),
		localIssues,
		generation,
	))

	clusterQueueOK := localOK
	clusterQueueIssues := make([]string, 0)
	flavorNames := make(map[string]struct{})
	clusterQueues := make(map[string]kueueapi.ClusterQueue, len(clusterQueueNames))
	executionObservations := make([]clusterQueueExecutionObservation, 0, len(clusterQueueNames))
	for _, name := range sortedSet(clusterQueueNames) {
		clusterQueue := newQueueObject(clusterQueueGVK)
		if err := r.Get(ctx, client.ObjectKey{Name: name}, clusterQueue); err != nil {
			clusterQueueOK = false
			if apierrors.IsNotFound(err) {
				clusterQueueIssues = append(clusterQueueIssues, fmt.Sprintf("ClusterQueue %s does not exist", name))
			} else {
				clusterQueueIssues = append(clusterQueueIssues, fmt.Sprintf("cannot read ClusterQueue %s: %v", name, err))
				observationErr = errors.Join(observationErr, fmt.Errorf("read ClusterQueue %s: %w", name, err))
			}
			continue
		}
		resolved.ClusterQueues = append(resolved.ClusterQueues, name)
		executionObservation, err := r.observeClusterQueueExecution(
			ctx,
			name,
			clusterQueue,
		)
		executionObservations = append(executionObservations, executionObservation)
		observationErr = errors.Join(observationErr, err)
		active, detail, err := clusterQueueActive(clusterQueue)
		if err != nil {
			clusterQueueOK = false
			clusterQueueIssues = append(clusterQueueIssues, fmt.Sprintf("ClusterQueue %s has malformed status: %v", name, err))
		} else if !active {
			clusterQueueOK = false
			clusterQueueIssues = append(clusterQueueIssues, fmt.Sprintf("ClusterQueue %s is inactive%s", name, detail))
		}
		decodedCQ, err := kueueapi.ClusterQueueFromUnstructured(clusterQueue)
		if err != nil {
			clusterQueueOK = false
			clusterQueueIssues = append(clusterQueueIssues, fmt.Sprintf("ClusterQueue %s has malformed resource flavors: %v", name, err))
			continue
		}
		clusterQueues[name] = decodedCQ
		for _, group := range decodedCQ.Spec.ResourceGroups {
			for _, flavor := range group.Flavors {
				flavorNames[flavor.Name] = struct{}{}
			}
		}
	}
	resolved.Conditions = append(resolved.Conditions, observationCondition(
		profile.ConditionClusterQueuesReady,
		clusterQueueOK,
		"ClusterQueuesReady",
		"ClusterQueuesNotReady",
		fmt.Sprintf("%d ClusterQueues are readable and active", len(resolved.ClusterQueues)),
		clusterQueueIssues,
		generation,
	))
	executionCondition := workloadProfileExecutionCondition(
		cluster,
		normalized,
		clusterQueueOK,
		len(clusterQueueNames),
		executionObservations,
		generation,
	)
	resolved.Conditions = append(resolved.Conditions, executionCondition)

	flavorsOK := clusterQueueOK
	flavorIssues := make([]string, 0)
	topologyNames := make(map[string]struct{})
	flavorNodeLabels := make(map[string]map[string]string)
	flavorTopologyNames := make(map[string]string)
	for _, name := range sortedSet(flavorNames) {
		flavor := newQueueObject(resourceFlavorGVK)
		if err := r.Get(ctx, client.ObjectKey{Name: name}, flavor); err != nil {
			flavorsOK = false
			if apierrors.IsNotFound(err) {
				flavorIssues = append(flavorIssues, fmt.Sprintf("ResourceFlavor %s does not exist", name))
			} else {
				flavorIssues = append(flavorIssues, fmt.Sprintf("cannot read ResourceFlavor %s: %v", name, err))
				observationErr = errors.Join(observationErr, fmt.Errorf("read ResourceFlavor %s: %w", name, err))
			}
			continue
		}
		resolved.ResourceFlavors = append(resolved.ResourceFlavors, name)
		topologyName, err := optionalNestedString(flavor, "spec", "topologyName")
		if err != nil {
			flavorsOK = false
			flavorIssues = append(flavorIssues, fmt.Sprintf("ResourceFlavor %s has malformed topologyName: %v", name, err))
			continue
		}
		if topologyName != "" {
			topologyNames[topologyName] = struct{}{}
		}
		flavorTopologyNames[name] = topologyName
		nodeLabels, _, err := unstructured.NestedStringMap(flavor.Object, "spec", "nodeLabels")
		if err != nil {
			flavorsOK = false
			flavorIssues = append(flavorIssues, fmt.Sprintf("ResourceFlavor %s has malformed nodeLabels: %v", name, err))
			continue
		}
		flavorNodeLabels[name] = nodeLabels
	}
	resolved.Conditions = append(resolved.Conditions, observationCondition(
		profile.ConditionResourceFlavorsReady,
		flavorsOK,
		"ResourceFlavorsReady",
		"ResourceFlavorsNotReady",
		fmt.Sprintf("%d ResourceFlavors are readable", len(resolved.ResourceFlavors)),
		flavorIssues,
		generation,
	))

	topologiesOK := flavorsOK
	topologyIssues := make([]string, 0)
	for _, name := range sortedSet(topologyNames) {
		topology := newQueueObject(topologyGVK)
		if err := r.Get(ctx, client.ObjectKey{Name: name}, topology); err != nil {
			topologiesOK = false
			if apierrors.IsNotFound(err) {
				topologyIssues = append(topologyIssues, fmt.Sprintf("Topology %s does not exist", name))
			} else {
				topologyIssues = append(topologyIssues, fmt.Sprintf("cannot read Topology %s: %v", name, err))
				observationErr = errors.Join(observationErr, fmt.Errorf("read Topology %s: %w", name, err))
			}
			continue
		}
		resolved.Topologies = append(resolved.Topologies, name)
	}
	resolved.Conditions = append(resolved.Conditions, observationCondition(
		profile.ConditionTopologiesReady,
		topologiesOK,
		"TopologiesReady",
		"TopologiesNotReady",
		fmt.Sprintf("%d Topologies are readable", len(resolved.Topologies)),
		topologyIssues,
		generation,
	))

	prioritiesOK := true
	priorityIssues := make([]string, 0)
	if !normalized.Priorities.DisableDefaultPriorities {
		workloadPriority := newQueueObject(workloadPriorityClassGVK)
		workloadName := normalized.Priorities.WorkloadPriorityClassName
		if err := r.Get(ctx, client.ObjectKey{Name: workloadName}, workloadPriority); err != nil {
			prioritiesOK = false
			if apierrors.IsNotFound(err) {
				priorityIssues = append(priorityIssues, fmt.Sprintf("WorkloadPriorityClass %s does not exist", workloadName))
			} else {
				priorityIssues = append(priorityIssues, fmt.Sprintf("cannot read WorkloadPriorityClass %s: %v", workloadName, err))
				observationErr = errors.Join(observationErr, fmt.Errorf("read WorkloadPriorityClass %s: %w", workloadName, err))
			}
		} else {
			resolved.WorkloadPriorityClasses = []string{workloadName}
		}

		var podPriority schedulingv1.PriorityClass
		podName := normalized.Priorities.PodPriorityClassName
		if err := r.Get(ctx, client.ObjectKey{Name: podName}, &podPriority); err != nil {
			prioritiesOK = false
			if apierrors.IsNotFound(err) {
				priorityIssues = append(priorityIssues, fmt.Sprintf("PriorityClass %s does not exist", podName))
			} else {
				priorityIssues = append(priorityIssues, fmt.Sprintf("cannot read PriorityClass %s: %v", podName, err))
				observationErr = errors.Join(observationErr, fmt.Errorf("read PriorityClass %s: %w", podName, err))
			}
		} else {
			resolved.PodPriorityClasses = []string{podName}
		}
	}
	resolved.Conditions = append(resolved.Conditions, observationCondition(
		profile.ConditionPriorityClassesReady,
		prioritiesOK,
		"PriorityClassesReady",
		"PriorityClassesNotReady",
		"referenced priority classes are readable",
		priorityIssues,
		generation,
	))

	hotVolumeOK := true
	if normalized.HotVolume != nil {
		hotCondition, err := r.observeHotVolume(ctx, normalized, flavorsOK, clusterQueues,
			flavorNodeLabels, flavorTopologyNames, generation, inventory)
		observationErr = errors.Join(observationErr, err)
		hotVolumeOK = hotCondition.Status == metav1.ConditionTrue
		resolved.Conditions = append(resolved.Conditions, hotCondition)
	}

	if flavorsOK && normalized.ExecutionTarget == profile.ExecutionTargetSingleCluster && normalized.GPUsPerWorker > 0 {
		capabilities, err := r.observeGPUClassCapabilities(
			ctx,
			normalized,
			cluster.Spec.Nodes.LabelRules,
			clusterQueues,
			flavorNodeLabels,
			inventory,
		)
		observationErr = errors.Join(observationErr, err)
		if err == nil {
			resolved.GPUClassCapabilities = capabilities
		}
	}

	ready := localOK && clusterQueueOK && flavorsOK && topologiesOK && prioritiesOK && hotVolumeOK &&
		executionCondition.Status == metav1.ConditionTrue
	readyMessage := "all workload profile dependencies are ready"
	if !ready {
		readyMessage = "one or more workload profile dependencies are not ready"
	}
	resolved.Conditions = append(resolved.Conditions, boolCondition(
		profile.ConditionReady,
		ready,
		map[bool]string{true: "WorkloadProfileReady", false: "WorkloadProfileNotReady"}[ready],
		readyMessage,
		generation,
	))
	return resolved, observationErr
}

type clusterQueueExecutionObservation struct {
	clusterQueue              string
	referencedAdmissionChecks []string
	multiKueueChecks          []string
	otherChecks               []string
	issues                    []string
}

func (o clusterQueueExecutionObservation) usesOnlyMultiKueue() bool {
	return len(o.referencedAdmissionChecks) > 0 &&
		len(o.multiKueueChecks) == len(o.referencedAdmissionChecks) &&
		len(o.issues) == 0
}

func (r *TauClusterReconciler) observeClusterQueueExecution(
	ctx context.Context,
	clusterQueueName string,
	clusterQueue *unstructured.Unstructured,
) (clusterQueueExecutionObservation, error) {
	observation := clusterQueueExecutionObservation{clusterQueue: clusterQueueName}
	names, err := clusterQueueAdmissionCheckNames(clusterQueue)
	if err != nil {
		observation.issues = append(observation.issues, fmt.Sprintf(
			"ClusterQueue %s has malformed admission-check references: %v",
			clusterQueueName,
			err,
		))
		return observation, nil
	}
	observation.referencedAdmissionChecks = names

	var observationErr error
	for _, name := range names {
		admissionCheck := newQueueObject(admissionCheckGVK)
		if err := r.Get(ctx, client.ObjectKey{Name: name}, admissionCheck); err != nil {
			if apierrors.IsNotFound(err) {
				observation.issues = append(observation.issues, fmt.Sprintf(
					"AdmissionCheck %s referenced by ClusterQueue %s does not exist",
					name,
					clusterQueueName,
				))
			} else {
				observation.issues = append(observation.issues, fmt.Sprintf(
					"cannot read AdmissionCheck %s referenced by ClusterQueue %s: %v",
					name,
					clusterQueueName,
					err,
				))
				observationErr = errors.Join(observationErr, fmt.Errorf("read AdmissionCheck %s: %w", name, err))
			}
			continue
		}
		controllerName, err := admissionCheckControllerName(admissionCheck)
		if err != nil {
			observation.issues = append(observation.issues, fmt.Sprintf(
				"AdmissionCheck %s referenced by ClusterQueue %s is malformed: %v",
				name,
				clusterQueueName,
				err,
			))
			continue
		}
		if controllerName == multiKueueAdmissionCheckController {
			observation.multiKueueChecks = append(observation.multiKueueChecks, name)
			ready, issue, err := (&KubernetesMultiKueuePrerequisites{Reader: r.Client}).
				admissionCheckReady(ctx, admissionCheck)
			if err != nil {
				observationErr = errors.Join(observationErr, fmt.Errorf(
					"validate AdmissionCheck %s prerequisites: %w",
					name,
					err,
				))
			}
			if !ready {
				observation.issues = append(observation.issues, issue)
			}
		} else {
			observation.otherChecks = append(observation.otherChecks, name)
		}
	}
	return observation, observationErr
}

func workloadProfileExecutionCondition(
	cluster *tauv1alpha1.TauCluster,
	workloadProfile profile.WorkloadProfile,
	clusterQueuesReady bool,
	referencedClusterQueues int,
	observations []clusterQueueExecutionObservation,
	generation int64,
) metav1.Condition {
	var lookupIssues []string
	var multiKueueChecks []string
	for _, observation := range observations {
		lookupIssues = append(lookupIssues, observation.issues...)
		multiKueueChecks = append(multiKueueChecks, observation.multiKueueChecks...)
	}
	if workloadProfile.ExecutionTarget == profile.ExecutionTargetMultiKueue {
		if notReady := multiKueueCapabilityNotReadyCondition(cluster, generation); notReady != nil {
			return *notReady
		}
	}
	if len(lookupIssues) > 0 {
		sort.Strings(lookupIssues)
		return condition(
			profile.ConditionExecutionReady,
			metav1.ConditionFalse,
			"AdmissionChecksNotReady",
			strings.Join(lookupIssues, "; "),
			generation,
		)
	}

	if workloadProfile.ExecutionTarget == profile.ExecutionTargetSingleCluster {
		if len(multiKueueChecks) > 0 {
			sort.Strings(multiKueueChecks)
			return condition(
				profile.ConditionExecutionReady,
				metav1.ConditionFalse,
				"UnexpectedMultiKueueAdmissionCheck",
				fmt.Sprintf(
					"singleCluster profile resolves to MultiKueue AdmissionCheck(s) %s; set executionTarget=multiKueue or remove the wiring",
					strings.Join(multiKueueChecks, ", "),
				),
				generation,
			)
		}
		return condition(
			profile.ConditionExecutionReady,
			metav1.ConditionTrue,
			"Ready",
			"resolved ClusterQueues do not use MultiKueue",
			generation,
		)
	}

	wiringIssues := make([]string, 0)
	if !clusterQueuesReady || len(observations) != referencedClusterQueues || referencedClusterQueues == 0 {
		wiringIssues = append(wiringIssues, "all referenced ClusterQueues must be readable and active")
	}
	for _, observation := range observations {
		switch {
		case len(observation.referencedAdmissionChecks) == 0:
			wiringIssues = append(wiringIssues, fmt.Sprintf(
				"ClusterQueue %s has no admission checks",
				observation.clusterQueue,
			))
		case !observation.usesOnlyMultiKueue():
			wiringIssues = append(wiringIssues, fmt.Sprintf(
				"ClusterQueue %s does not use only MultiKueue AdmissionChecks; non-MultiKueue checks: %s",
				observation.clusterQueue,
				strings.Join(observation.otherChecks, ", "),
			))
		}
	}
	if len(wiringIssues) > 0 {
		sort.Strings(wiringIssues)
		return condition(
			profile.ConditionExecutionReady,
			metav1.ConditionFalse,
			"MultiKueueWiringNotReady",
			strings.Join(wiringIssues, "; "),
			generation,
		)
	}

	return condition(
		profile.ConditionExecutionReady,
		metav1.ConditionTrue,
		"Ready",
		"all ClusterQueues use MultiKueue and the TauCluster capability is current and ready",
		generation,
	)
}

func multiKueueCapabilityNotReadyCondition(
	cluster *tauv1alpha1.TauCluster,
	generation int64,
) *metav1.Condition {
	capability := findCondition(cluster.Status.Conditions, tauv1alpha1.ConditionMultiKueueReady)
	if capability == nil {
		result := condition(
			profile.ConditionExecutionReady,
			metav1.ConditionFalse,
			"PrerequisitesNotReady",
			"TauCluster has no MultiKueueReady capability condition",
			generation,
		)
		return &result
	}
	if capability.ObservedGeneration != generation {
		result := condition(
			profile.ConditionExecutionReady,
			metav1.ConditionFalse,
			"PrerequisitesNotReady",
			fmt.Sprintf(
				"TauCluster MultiKueueReady condition observed generation %d, want current generation %d",
				capability.ObservedGeneration,
				generation,
			),
			generation,
		)
		return &result
	}
	if capability.Status != metav1.ConditionTrue {
		reason := capability.Reason
		if reason == "" {
			reason = "PrerequisitesNotReady"
		}
		message := strings.TrimSpace(capability.Message)
		if message == "" {
			message = "TauCluster MultiKueue capability is not ready"
		}
		result := condition(profile.ConditionExecutionReady, metav1.ConditionFalse, reason, message, generation)
		return &result
	}
	return nil
}

func applicableQueueNamespaces(cluster *tauv1alpha1.TauCluster, workloadProfile profile.WorkloadProfile) []string {
	if len(workloadProfile.Applicability.Namespaces) > 0 {
		return append([]string(nil), workloadProfile.Applicability.Namespaces...)
	}
	namespaces := make(map[string]struct{})
	for _, ref := range cluster.Spec.Queues.SharedLocalQueues {
		if strings.EqualFold(strings.TrimSpace(ref.Name), workloadProfile.DefaultLocalQueue) {
			namespace := strings.ToLower(strings.TrimSpace(ref.Namespace))
			if namespace != "" {
				namespaces[namespace] = struct{}{}
			}
		}
	}
	return sortedSet(namespaces)
}

func previousResolvedProfile(profiles []profile.ResolvedWorkloadProfile, name string) *profile.ResolvedWorkloadProfile {
	for i := range profiles {
		if profiles[i].Name == name {
			return &profiles[i]
		}
	}
	return nil
}

func (r *TauClusterReconciler) observeHotVolume(
	ctx context.Context,
	workloadProfile profile.WorkloadProfile,
	flavorsOK bool,
	clusterQueues map[string]kueueapi.ClusterQueue,
	flavorNodeLabels map[string]map[string]string,
	flavorTopologyNames map[string]string,
	generation int64,
	inventory *profileObservationInventory,
) (metav1.Condition, error) {
	hot := workloadProfile.HotVolume
	notReady := func(message string) metav1.Condition {
		return condition(profile.ConditionHotVolumeReady, metav1.ConditionFalse, "HotVolumeNotReady", message, generation)
	}
	var storageClass storagev1.StorageClass
	if err := r.Get(ctx, client.ObjectKey{Name: hot.StorageClassName}, &storageClass); err != nil {
		if apierrors.IsNotFound(err) {
			return notReady(fmt.Sprintf("StorageClass %s does not exist", hot.StorageClassName)), nil
		}
		return notReady(fmt.Sprintf("cannot read StorageClass %s: %v", hot.StorageClassName, err)),
			fmt.Errorf("read StorageClass %s: %w", hot.StorageClassName, err)
	}
	if storageClass.VolumeBindingMode == nil || *storageClass.VolumeBindingMode != storagev1.VolumeBindingWaitForFirstConsumer {
		return notReady(fmt.Sprintf("StorageClass %s must use volumeBindingMode %s",
			hot.StorageClassName, storagev1.VolumeBindingWaitForFirstConsumer)), nil
	}
	if !flavorsOK {
		return notReady("hot volume nodes cannot be resolved until ResourceFlavors are ready"), nil
	}

	nodes, err := inventory.listNodes(ctx)
	if err != nil {
		return notReady(fmt.Sprintf("cannot list nodes: %v", err)), fmt.Errorf("list nodes: %w", err)
	}
	capacities, err := inventory.listCSIStorageCapacities(ctx)
	if err != nil {
		return notReady(fmt.Sprintf("cannot list CSIStorageCapacities: %v", err)), fmt.Errorf("list CSIStorageCapacities: %w", err)
	}
	topologies := make([]labels.Selector, 0)
	for i := range capacities.Items {
		capacity := &capacities.Items[i]
		if capacity.StorageClassName != hot.StorageClassName || capacity.NodeTopology == nil || !hasStorageCapacity(capacity) {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(capacity.NodeTopology)
		if err != nil {
			continue
		}
		topologies = append(topologies, selector)
	}
	hasFreeCapacity := func(node *corev1.Node) bool {
		for _, topology := range topologies {
			if topology.Matches(labels.Set(node.Labels)) {
				return true
			}
		}
		return false
	}

	gpuDemand := int64(workloadProfile.GPUsPerWorker) * int64(workloadProfile.WorkerCount)
	rejection := func(cq kueueapi.ClusterQueue, group kueueapi.ClusterQueueResourceGroup, flavor kueueapi.ClusterQueueFlavorQuota) string {
		if slices.Contains(group.CoveredResources, nvidiaGPUResourceName) && gpuDemand > 0 {
			if cap, ok := cq.GPUCapacity(flavor.Name, nvidiaGPUResourceName); !ok {
				return fmt.Sprintf("%s (%s quota %d is below the profile's %d)", flavor.Name, nvidiaGPUResourceName, 0, gpuDemand)
			} else if !cap.CanAdmit(gpuDemand) {
				return fmt.Sprintf("%s (%s quota %d is below the profile's %d)", flavor.Name, nvidiaGPUResourceName, cap.Limit, gpuDemand)
			}
		}
		for _, key := range sortedKeys(workloadProfile.NodeSelector) {
			if flavorValue, found := flavorNodeLabels[flavor.Name][key]; found && flavorValue != workloadProfile.NodeSelector[key] {
				return fmt.Sprintf("%s (nodeLabels %s=%s conflict with the profile's nodeSelector)", flavor.Name, key, flavorValue)
			}
		}
		return ""
	}
	profileSelector := labels.SelectorFromSet(workloadProfile.NodeSelector)

	var configIssues, capacityIssues, skipped []string
	poolNodes := make(map[string]struct{})
	coveredNodes := make(map[string]struct{})
	for _, clusterQueueName := range sortedKeys(clusterQueues) {
		cq := clusterQueues[clusterQueueName]
		required := make([]kueueapi.ClusterQueueResourceGroup, 0)
		for _, group := range cq.Spec.ResourceGroups {
			if resourceGroupRequired(group, workloadProfile.GPUsPerWorker) {
				required = append(required, group)
			}
		}
		for i, group := range required {
			others := make([][]labels.Selector, 0, len(required)-1)
			for j, other := range required {
				if j == i {
					continue
				}
				alternatives := make([]labels.Selector, 0, len(other.Flavors))
				for _, flavor := range other.Flavors {
					if rejection(cq, other, flavor) == "" {
						alternatives = append(alternatives, labels.SelectorFromSet(flavorNodeLabels[flavor.Name]))
					}
				}
				others = append(others, alternatives)
			}
			var candidates, withoutTopology, rejected []string
			for _, flavor := range group.Flavors {
				if reason := rejection(cq, group, flavor); reason != "" {
					rejected = append(rejected, reason)
					continue
				}
				if flavorTopologyNames[flavor.Name] == "" {
					withoutTopology = append(withoutTopology, flavor.Name)
				} else {
					candidates = append(candidates, flavor.Name)
				}
			}
			for _, flavor := range withoutTopology {
				skipped = append(skipped, fmt.Sprintf("%s in ClusterQueue %s", flavor, clusterQueueName))
			}
			if len(candidates) == 0 && len(withoutTopology) == 0 {
				configIssues = append(configIssues, fmt.Sprintf(
					"ClusterQueue %s has a resource group with no ResourceFlavor that can admit the profile's runs: %s",
					clusterQueueName, strings.Join(rejected, ", ")))
				continue
			}
			if len(candidates) == 0 {
				configIssues = append(configIssues, fmt.Sprintf(
					"ClusterQueue %s has a resource group whose ResourceFlavors (%s) all lack a topologyName",
					clusterQueueName, strings.Join(withoutTopology, ", ")))
				continue
			}
			for _, flavor := range candidates {
				selector := labels.SelectorFromSet(flavorNodeLabels[flavor])
				matched, covered := 0, 0
				for n := range nodes.Items {
					node := &nodes.Items[n]
					nodeLabels := labels.Set(node.Labels)
					if !selector.Matches(nodeLabels) || !profileSelector.Matches(nodeLabels) || !nodeSatisfiesResourceGroups(nodeLabels, others) {
						continue
					}
					matched++
					poolNodes[node.Name] = struct{}{}
					if hasFreeCapacity(node) {
						covered++
						coveredNodes[node.Name] = struct{}{}
					}
				}
				switch {
				case matched == 0:
					configIssues = append(configIssues, fmt.Sprintf(
						"ResourceFlavor %s in ClusterQueue %s matches no nodes", flavor, clusterQueueName))
				case covered == 0:
					capacityIssues = append(capacityIssues, fmt.Sprintf(
						"no CSIStorageCapacity for StorageClass %s reports free capacity on any of %d nodes of ResourceFlavor %s in ClusterQueue %s",
						hot.StorageClassName, matched, flavor, clusterQueueName))
				}
			}
		}
	}
	skippedNote := ""
	if len(skipped) > 0 {
		skippedNote = fmt.Sprintf("; Kueue skips ResourceFlavors without a topologyName for runs that request topology placement: %s",
			strings.Join(skipped, ", "))
	}
	switch {
	case len(configIssues) == 0 && len(capacityIssues) == 0 && len(poolNodes) == 0:
		return notReady("no nodes satisfy the resource groups of the profile's ClusterQueues"), nil
	case len(configIssues) > 0:
		return notReady(strings.Join(append(configIssues, capacityIssues...), "; ") + skippedNote), nil
	case len(capacityIssues) > 0:
		return condition(profile.ConditionHotVolumeReady, metav1.ConditionFalse, profile.ReasonHotVolumeCapacityUnavailable,
			strings.Join(capacityIssues, "; ")+skippedNote, generation), nil
	}
	return condition(profile.ConditionHotVolumeReady, metav1.ConditionTrue, "HotVolumeReady",
		fmt.Sprintf("StorageClass %s reports free capacity on %d of %d profile nodes, and in every ResourceFlavor that runs can be admitted to%s",
			hot.StorageClassName, len(coveredNodes), len(poolNodes), skippedNote),
		generation), nil
}

func resourceGroupRequired(group kueueapi.ClusterQueueResourceGroup, gpusPerWorker int32) bool {
	if gpusPerWorker > 0 || len(group.CoveredResources) == 0 {
		return true
	}
	for _, resourceName := range group.CoveredResources {
		if resourceName != nvidiaGPUResourceName && resourceName != torchrunHostSlotResource {
			return true
		}
	}
	return false
}

func nodeSatisfiesResourceGroups(nodeLabels labels.Set, required [][]labels.Selector) bool {
	for _, alternatives := range required {
		matched := false
		for _, selector := range alternatives {
			if selector.Matches(nodeLabels) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func hasStorageCapacity(capacity *storagev1.CSIStorageCapacity) bool {
	return capacity.Capacity != nil && capacity.Capacity.Sign() > 0
}

func observationCondition(
	conditionType string,
	ok bool,
	readyReason string,
	notReadyReason string,
	readyMessage string,
	issues []string,
	generation int64,
) metav1.Condition {
	if ok {
		return condition(conditionType, metav1.ConditionTrue, readyReason, readyMessage, generation)
	}
	sort.Strings(issues)
	return condition(conditionType, metav1.ConditionFalse, notReadyReason, strings.Join(issues, "; "), generation)
}

func requiredNestedString(obj *unstructured.Unstructured, fields ...string) (string, error) {
	value, found, err := unstructured.NestedString(obj.Object, fields...)
	if err != nil {
		return "", err
	}
	if !found || strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("%s is required", strings.Join(fields, "."))
	}
	return strings.TrimSpace(value), nil
}

func optionalNestedString(obj *unstructured.Unstructured, fields ...string) (string, error) {
	value, found, err := unstructured.NestedString(obj.Object, fields...)
	if err != nil {
		return "", err
	}
	if !found {
		return "", nil
	}
	return strings.TrimSpace(value), nil
}

func isObservedGPUResource(name string) bool {
	return name == nvidiaGPUResourceName ||
		name == draGPUResourceName ||
		strings.HasPrefix(name, "nvidia.com/mig-")
}

var knownAzureGPUVMGPUs = map[string]int64{
	"Standard_NV6ads_A10_v5":         1,
	"Standard_NV12ads_A10_v5":        1,
	"Standard_NV18ads_A10_v5":        1,
	"Standard_NV36ads_A10_v5":        1,
	"Standard_NV36adms_A10_v5":       1,
	"Standard_NV72ads_A10_v5":        2,
	"Standard_NC24ads_A100_v4":       1,
	"Standard_NC48ads_A100_v4":       2,
	"Standard_NC96ads_A100_v4":       4,
	"Standard_ND96asr_v4":            8,
	"Standard_ND96amsr_A100_v4":      8,
	"Standard_NC40ads_H100_v5":       1,
	"Standard_NC80adis_H100_v5":      2,
	"Standard_NCC40ads_H100_v5":      1,
	"Standard_ND96isr_H100_v5":       8,
	"Standard_ND96isr_H200_v5":       8,
	"Standard_ND96isr_GB200_v6":      4,
	"Standard_ND128isr_NDR_GB200_v6": 4,
	"Standard_ND128isr_GB300_v6":     4,
	"Standard_ND128isrG5_GB300_v6":   4,
}

var vmSizeLabelKeys = []string{
	azureVMSizeLabel,
	"beta.kubernetes.io/instance-type",
	"aks.azure.com/instance-type",
}

func selectorVMSize(labelMap map[string]string) string {
	for _, key := range vmSizeLabelKeys {
		if vmSize := strings.TrimSpace(labelMap[key]); vmSize != "" {
			return vmSize
		}
	}
	return ""
}

func isVMSizeLabelKey(key string) bool {
	return slices.Contains(vmSizeLabelKeys, key)
}

func isKnownGPUVMSize(vmSize string) bool {
	_, ok := knownAzureGPUVMGPUs[strings.TrimSpace(vmSize)]
	return ok
}

func isGPUNode(node *corev1.Node, draNodes map[string]int64) bool {
	if draNodes[node.Name] > 0 {
		return true
	}
	for resName, qty := range node.Status.Allocatable {
		if isObservedGPUResource(string(resName)) && qty.Sign() > 0 {
			return true
		}
	}
	for resName, qty := range node.Status.Capacity {
		if isObservedGPUResource(string(resName)) && qty.Sign() > 0 {
			return true
		}
	}
	if strings.TrimSpace(node.Labels[labelkeys.LabelGPUClass]) != "" {
		return true
	}
	return isKnownGPUVMSize(selectorVMSize(node.Labels))
}

func nodeResourceGPUs(node *corev1.Node, resourceName string, draNodes map[string]int64) int64 {
	if resourceName == draGPUResourceName {
		return draNodes[node.Name]
	}
	qty := node.Status.Allocatable[corev1.ResourceName(resourceName)]
	return qty.Value()
}

func nodeMaxGPUs(node *corev1.Node, resourceName string, draNodes map[string]int64) int64 {
	if resourceName == draGPUResourceName {
		return draNodes[node.Name]
	}
	alloc := node.Status.Allocatable[corev1.ResourceName(resourceName)]
	cap := node.Status.Capacity[corev1.ResourceName(resourceName)]
	if cap.Cmp(alloc) > 0 {
		return cap.Value()
	}
	return alloc.Value()
}

type ruleCombination struct {
	match          map[string]string
	assigned       map[string]string
	usesVMSizeRule bool
}

type configuredNodePool struct {
	vmSize         string
	matchLabels    map[string]string
	assignedLabels map[string]string
	gpuCapacity    int64
	capacityKnown  bool
}

type conditionalRuleCandidate struct {
	rule       tauv1alpha1.TauNodeLabelRule
	vmSpecific bool
}

func rulesCompatible(a, b tauv1alpha1.TauNodeLabelRule) bool {
	return labelMapsCompatible(a.Match.Labels, b.Match.Labels) &&
		labelMapsCompatible(a.Labels, b.Labels) &&
		labelMapsCompatible(a.Match.Labels, b.Labels) &&
		labelMapsCompatible(b.Match.Labels, a.Labels)
}

func ruleTouchesRelevantKey(rule tauv1alpha1.TauNodeLabelRule, combined map[string]string) bool {
	for k := range rule.Labels {
		if _, ok := combined[k]; ok || k == labelkeys.LabelGPUClass || k == workloadmeta.LabelGPUCount {
			return true
		}
	}
	for k := range rule.Match.Labels {
		if _, ok := combined[k]; ok {
			return true
		}
	}
	return false
}

func compatibleRuleCombinations(
	baseAssigned map[string]string,
	baseHasRules bool,
	baseHasVMSizeRule bool,
	condRules []conditionalRuleCandidate,
) ([]ruleCombination, bool) {
	if len(condRules) == 0 {
		if !baseHasRules {
			return nil, true
		}
		return []ruleCombination{{
			assigned:       mergeLabelMaps(baseAssigned, nil),
			usesVMSizeRule: baseHasVMSizeRule,
		}}, true
	}

	allCompatible := true
	adj := make([][]bool, len(condRules))
	for i := range condRules {
		adj[i] = make([]bool, len(condRules))
		for j := range condRules {
			if i == j {
				continue
			}
			if rulesCompatible(condRules[i].rule, condRules[j].rule) {
				adj[i][j] = true
			} else {
				allCompatible = false
			}
		}
	}

	if allCompatible {
		// If any single conditional rule alone covers its own distinct match
		// labels (e.g. pool-a vs pool-b on the same VM size), keep the merged
		// combination for multi-rule coverage as well as individual pools when
		// their match labels differ.
		merged := ruleCombination{
			match:          map[string]string{},
			assigned:       mergeLabelMaps(baseAssigned, nil),
			usesVMSizeRule: baseHasVMSizeRule,
		}
		distinctMatch := false
		for i, c := range condRules {
			merged.match = mergeLabelMaps(merged.match, c.rule.Match.Labels)
			merged.assigned = mergeLabelMaps(merged.assigned, c.rule.Labels)
			merged.usesVMSizeRule = merged.usesVMSizeRule || c.vmSpecific
			if i > 0 && !equalLabelMaps(condRules[0].rule.Match.Labels, c.rule.Match.Labels) {
				distinctMatch = true
			}
		}
		if !distinctMatch {
			return []ruleCombination{merged}, true
		}
		combos := make([]ruleCombination, 0, len(condRules)+1)
		singleCoversMergedAssigned := false
		for _, c := range condRules {
			single := ruleCombination{
				match:          mergeLabelMaps(c.rule.Match.Labels, nil),
				assigned:       mergeLabelMaps(baseAssigned, c.rule.Labels),
				usesVMSizeRule: baseHasVMSizeRule || c.vmSpecific,
			}
			if equalLabelMaps(single.assigned, merged.assigned) {
				singleCoversMergedAssigned = true
			}
			combos = append(combos, single)
		}
		if !singleCoversMergedAssigned {
			combos = append(combos, merged)
		}
		return combos, true
	}

	const maxRuleCombinations = 64
	var combos []ruleCombination
	conclusive := true

	var bronKerbosch func(r, p, x []int)
	bronKerbosch = func(r, p, x []int) {
		if !conclusive {
			return
		}
		if len(p) == 0 && len(x) == 0 {
			if len(combos) >= maxRuleCombinations {
				conclusive = false
				return
			}
			combo := ruleCombination{
				match:          map[string]string{},
				assigned:       mergeLabelMaps(baseAssigned, nil),
				usesVMSizeRule: baseHasVMSizeRule,
			}
			for _, idx := range r {
				c := condRules[idx]
				combo.match = mergeLabelMaps(combo.match, c.rule.Match.Labels)
				combo.assigned = mergeLabelMaps(combo.assigned, c.rule.Labels)
				combo.usesVMSizeRule = combo.usesVMSizeRule || c.vmSpecific
			}
			combos = append(combos, combo)
			return
		}
		candidates := append([]int(nil), p...)
		for _, v := range candidates {
			var nextP, nextX []int
			for _, u := range p {
				if adj[v][u] {
					nextP = append(nextP, u)
				}
			}
			for _, u := range x {
				if adj[v][u] {
					nextX = append(nextX, u)
				}
			}
			bronKerbosch(append(r, v), nextP, nextX)
			if !conclusive {
				return
			}
			p = slices.DeleteFunc(p, func(u int) bool { return u == v })
			x = append(x, v)
		}
	}

	allIdx := make([]int, len(condRules))
	for i := range condRules {
		allIdx[i] = i
	}
	bronKerbosch(nil, allIdx, nil)
	if !conclusive {
		return nil, false
	}
	return combos, true
}

func configuredCombinationsForVMSize(
	vmSize string,
	rules []tauv1alpha1.TauNodeLabelRule,
	combined map[string]string,
) ([]ruleCombination, map[string]struct{}, bool) {
	managedKeys := make(map[string]struct{})
	baseAssigned := make(map[string]string)
	baseHasRules := false
	baseHasVMSizeRule := false
	var rawCond []conditionalRuleCandidate

	for _, rule := range rules {
		vmSpecific := false
		if vmSize == "" {
			if len(rule.Match.VMSizes) > 0 {
				continue
			}
		} else if len(rule.Match.VMSizes) > 0 {
			matchedVM := false
			for _, candidate := range rule.Match.VMSizes {
				if strings.TrimSpace(candidate) == vmSize {
					matchedVM = true
					break
				}
			}
			if !matchedVM {
				continue
			}
			vmSpecific = true
		}

		for k := range rule.Labels {
			if _, ok := combined[k]; ok {
				managedKeys[k] = struct{}{}
			}
		}

		if len(rule.Match.Labels) == 0 {
			baseHasRules = true
			baseHasVMSizeRule = baseHasVMSizeRule || vmSpecific
			for k, v := range rule.Labels {
				if prev, exists := baseAssigned[k]; exists && prev != v {
					return nil, managedKeys, true
				}
				baseAssigned[k] = v
			}
			continue
		}
		rawCond = append(rawCond, conditionalRuleCandidate{rule: rule, vmSpecific: vmSpecific})
	}

	if !labelMapsCompatible(baseAssigned, combined) {
		return nil, managedKeys, true
	}

	condRules := make([]conditionalRuleCandidate, 0, len(rawCond))
	for _, c := range rawCond {
		if !labelMapsCompatible(c.rule.Match.Labels, combined) ||
			!labelMapsCompatible(c.rule.Labels, combined) ||
			!labelMapsCompatible(c.rule.Match.Labels, baseAssigned) ||
			!labelMapsCompatible(c.rule.Labels, baseAssigned) ||
			!ruleTouchesRelevantKey(c.rule, combined) {
			continue
		}
		condRules = append(condRules, c)
	}

	combos, conclusive := compatibleRuleCombinations(baseAssigned, baseHasRules, baseHasVMSizeRule, condRules)
	if !conclusive {
		return nil, managedKeys, false
	}
	if len(condRules) > 0 && baseHasRules && (vmSize == "" || baseHasVMSizeRule) {
		combos = append(combos, ruleCombination{
			assigned:       mergeLabelMaps(baseAssigned, nil),
			usesVMSizeRule: baseHasVMSizeRule,
		})
	}
	if vmSize == "" {
		return combos, managedKeys, true
	}
	filtered := make([]ruleCombination, 0, len(combos))
	for _, combo := range combos {
		if combo.usesVMSizeRule {
			filtered = append(filtered, combo)
		}
	}
	return filtered, managedKeys, true
}

func sortedRuleVMSizes(rules []tauv1alpha1.TauNodeLabelRule) []string {
	seen := make(map[string]struct{})
	for _, rule := range rules {
		for _, raw := range rule.Match.VMSizes {
			if vmSize := strings.TrimSpace(raw); vmSize != "" {
				seen[vmSize] = struct{}{}
			}
		}
	}
	return sortedSet(seen)
}

func combinedRuleAssignedKeys(combined map[string]string, rules []tauv1alpha1.TauNodeLabelRule) map[string]struct{} {
	keys := make(map[string]struct{})
	for _, rule := range rules {
		for k := range rule.Labels {
			if _, ok := combined[k]; ok {
				keys[k] = struct{}{}
			}
		}
	}
	return keys
}

func combinedRuleReferencedKeys(combined map[string]string, rules []tauv1alpha1.TauNodeLabelRule) map[string]struct{} {
	keys := combinedRuleAssignedKeys(combined, rules)
	for _, rule := range rules {
		for k := range rule.Match.Labels {
			if _, ok := combined[k]; ok {
				keys[k] = struct{}{}
			}
		}
	}
	return keys
}

func comboCoversKeys(combo ruleCombination, combined map[string]string, keys map[string]struct{}) bool {
	for k := range keys {
		want := combined[k]
		if v, ok := combo.assigned[k]; ok && v == want {
			continue
		}
		if mv, ok := combo.match[k]; ok && mv == want {
			continue
		}
		return false
	}
	return true
}

func comboMatchesAnyKey(combo ruleCombination, combined map[string]string, keys map[string]struct{}) bool {
	for k := range keys {
		want := combined[k]
		if v, ok := combo.assigned[k]; ok && v == want {
			return true
		}
		if mv, ok := combo.match[k]; ok && mv == want {
			return true
		}
	}
	return false
}

func poolGPUCapacity(vmSize string, assigned map[string]string, resourceName string) (int64, bool) {
	if resourceName != nvidiaGPUResourceName && resourceName != draGPUResourceName {
		return 0, false
	}
	if rawCount, ok := assigned[workloadmeta.LabelGPUCount]; ok {
		if count, err := strconv.ParseInt(strings.TrimSpace(rawCount), 10, 64); err == nil && count > 0 {
			return count, true
		}
	}
	if vmSize == "" {
		return 0, false
	}
	count, ok := knownAzureGPUVMGPUs[vmSize]
	return count, ok
}

func selectorOnlyTopologyOrVMSize(combined map[string]string) bool {
	for k := range combined {
		if !isDerivedTopologyLabel(k) && !isVMSizeLabelKey(k) {
			return false
		}
	}
	return true
}

func configuredNodeGPUCapacity(
	combined map[string]string,
	labelRules []tauv1alpha1.TauNodeLabelRule,
	resourceName string,
) (int64, bool) {
	if resourceName != nvidiaGPUResourceName && resourceName != draGPUResourceName {
		return 0, false
	}
	if rawCount, ok := combined[workloadmeta.LabelGPUCount]; ok {
		if count, err := strconv.ParseInt(strings.TrimSpace(rawCount), 10, 64); err == nil && count > 0 {
			return count, true
		}
	}
	if vmSize := selectorVMSize(combined); vmSize != "" {
		count, ok := knownAzureGPUVMGPUs[vmSize]
		return count, ok
	}
	if len(labelRules) == 0 || len(combined) == 0 {
		return 0, false
	}
	ruleKeys := combinedRuleAssignedKeys(combined, labelRules)
	if len(ruleKeys) == 0 {
		return 0, false
	}

	// If VM-size-agnostic rules alone can satisfy all rule-managed selector keys
	// (or cannot be bounded conclusively), an unlisted VM size could match.
	agnosticCombos, _, conclusive := configuredCombinationsForVMSize("", labelRules, combined)
	if !conclusive {
		return 0, false
	}
	for _, combo := range agnosticCombos {
		if comboCoversKeys(combo, combined, ruleKeys) {
			return 0, false
		}
	}

	var maxGPUs int64
	matchedAny := false
	for _, vmSize := range sortedRuleVMSizes(labelRules) {
		combos, vmManagedKeys, conclusive := configuredCombinationsForVMSize(vmSize, labelRules, combined)
		if !conclusive {
			return 0, false
		}
		for _, combo := range combos {
			coversAll := comboCoversKeys(combo, combined, ruleKeys)
			coversManagedGPU := !coversAll &&
				len(vmManagedKeys) > 0 &&
				comboCoversKeys(combo, combined, vmManagedKeys) &&
				comboMatchesAnyKey(combo, combined, ruleKeys) &&
				(isKnownGPUVMSize(vmSize) || combo.assigned[labelkeys.LabelGPUClass] != "")
			if !coversAll && !coversManagedGPU {
				continue
			}
			count, ok := poolGPUCapacity(vmSize, combo.assigned, resourceName)
			if !ok {
				return 0, false
			}
			matchedAny = true
			if count > maxGPUs {
				maxGPUs = count
			}
		}
	}
	if !matchedAny {
		return 0, false
	}
	return maxGPUs, true
}

func compatibleConfiguredGPUPools(
	combined map[string]string,
	labelRules []tauv1alpha1.TauNodeLabelRule,
	resourceName string,
) []configuredNodePool {
	if resourceName != nvidiaGPUResourceName && resourceName != draGPUResourceName {
		return nil
	}
	if len(labelRules) == 0 {
		return nil
	}
	explicitVMSize := selectorVMSize(combined)
	ruleKeys := combinedRuleReferencedKeys(combined, labelRules)
	if len(ruleKeys) == 0 && !selectorOnlyTopologyOrVMSize(combined) {
		return nil
	}

	var pools []configuredNodePool
	addPool := func(vmSize string, combo ruleCombination) {
		if vmSize == "" && len(combo.match) == 0 {
			return
		}
		capGPUs, capKnown := poolGPUCapacity(vmSize, combo.assigned, resourceName)
		if !capKnown && combo.assigned[labelkeys.LabelGPUClass] == "" && combined[labelkeys.LabelGPUClass] == "" {
			return
		}
		pools = append(pools, configuredNodePool{
			vmSize:         vmSize,
			matchLabels:    combo.match,
			assignedLabels: combo.assigned,
			gpuCapacity:    capGPUs,
			capacityKnown:  capKnown,
		})
	}

	for _, vmSize := range sortedRuleVMSizes(labelRules) {
		if explicitVMSize != "" && vmSize != explicitVMSize {
			continue
		}
		combos, vmManagedKeys, conclusive := configuredCombinationsForVMSize(vmSize, labelRules, combined)
		if !conclusive {
			continue
		}
		for _, combo := range combos {
			if len(ruleKeys) > 0 {
				coversAll := comboCoversKeys(combo, combined, ruleKeys)
				coversManagedGPU := !coversAll &&
					len(vmManagedKeys) > 0 &&
					comboCoversKeys(combo, combined, vmManagedKeys) &&
					comboMatchesAnyKey(combo, combined, ruleKeys) &&
					(isKnownGPUVMSize(vmSize) || combo.assigned[labelkeys.LabelGPUClass] != "")
				if !coversAll && !coversManagedGPU {
					continue
				}
			}
			addPool(vmSize, combo)
		}
	}

	if explicitVMSize == "" {
		if agnosticCombos, _, conclusive := configuredCombinationsForVMSize("", labelRules, combined); conclusive {
			for _, combo := range agnosticCombos {
				if len(ruleKeys) > 0 && !comboCoversKeys(combo, combined, ruleKeys) {
					continue
				}
				addPool("", combo)
			}
		}
	}

	return pools
}

func configuredPoolHasMatchingNode(
	pool configuredNodePool,
	combined map[string]string,
	nodes []corev1.Node,
	resourceName string,
	draNodes map[string]int64,
) bool {
	for i := range nodes {
		node := &nodes[i]
		if !nodeMatchesExactLabels(node.Labels, combined) || !isGPUNode(node, draNodes) {
			continue
		}
		if !nodeMatchesExactLabels(node.Labels, pool.matchLabels) {
			continue
		}
		if pool.vmSize != "" {
			if vm := selectorVMSize(node.Labels); vm != "" {
				if vm != pool.vmSize {
					continue
				}
				return true
			}
			if !nodeMatchesExactLabels(node.Labels, pool.assignedLabels) {
				continue
			}
			if pool.capacityKnown && nodeMaxGPUs(node, resourceName, draNodes) != pool.gpuCapacity {
				continue
			}
			return true
		}
		if nodeMatchesExactLabels(node.Labels, pool.assignedLabels) {
			return true
		}
	}
	return false
}

func nodeMatchesExactLabels(nodeLabels, required map[string]string) bool {
	for k, want := range required {
		got, exists := nodeLabels[k]
		if !exists || got != want {
			return false
		}
	}
	return true
}

func equalLabelMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func labelMapsCompatible(a, b map[string]string) bool {
	for k, va := range a {
		if vb, exists := b[k]; exists && va != vb {
			return false
		}
	}
	return true
}

func mergeLabelMaps(a, b map[string]string) map[string]string {
	merged := make(map[string]string, len(a)+len(b))
	for k, v := range a {
		merged[k] = v
	}
	for k, v := range b {
		merged[k] = v
	}
	return merged
}

func resourceGroupCoversRequestedResource(group kueueapi.ClusterQueueResourceGroup, requestedResources []string) bool {
	for _, resourceName := range requestedResources {
		if group.CoversResource(resourceName) {
			return true
		}
	}
	return false
}

func matchesRequiredOtherResourceGroups(
	groups []kueueapi.ClusterQueueResourceGroup,
	skipIndex int,
	requestedResources []string,
	flavorNodeLabels map[string]map[string]string,
	matchesFlavor func(map[string]string) bool,
) bool {
	for idx, group := range groups {
		if idx == skipIndex || !resourceGroupCoversRequestedResource(group, requestedResources) || len(group.Flavors) == 0 {
			continue
		}
		matched := false
		for _, flavor := range group.Flavors {
			if matchesFlavor(flavorNodeLabels[flavor.Name]) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func (r *TauClusterReconciler) listDRAGPUNodes(ctx context.Context) (map[string]int64, error) {
	var list unstructured.UnstructuredList
	var listErr error
	for _, gvk := range []schema.GroupVersionKind{resourceSliceV1GVK, resourceSliceV1Beta1GVK} {
		list = unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk)
		listErr = r.List(ctx, &list)
		if listErr == nil {
			break
		}
		if !meta.IsNoMatchError(listErr) && !apierrors.IsNotFound(listErr) {
			return nil, fmt.Errorf("list ResourceSlices: %w", listErr)
		}
	}
	if listErr != nil {
		return nil, nil
	}
	seenByNode := make(map[string]map[string]struct{})
	for _, item := range list.Items {
		driver, _, _ := unstructured.NestedString(item.Object, "spec", "driver")
		nodeName, _, _ := unstructured.NestedString(item.Object, "spec", "nodeName")
		nodeName = strings.TrimSpace(nodeName)
		if nodeName == "" || strings.TrimSpace(driver) != draGPUResourceName {
			continue
		}
		poolName, _, _ := unstructured.NestedString(item.Object, "spec", "pool", "name")
		poolName = strings.TrimSpace(poolName)
		devices, _, _ := unstructured.NestedSlice(item.Object, "spec", "devices")
		for _, rawDevice := range devices {
			dev, ok := rawDevice.(map[string]any)
			if !ok {
				continue
			}
			devName, _, _ := unstructured.NestedString(dev, "name")
			devName = strings.TrimSpace(devName)
			if devName == "" {
				continue
			}
			if seenByNode[nodeName] == nil {
				seenByNode[nodeName] = make(map[string]struct{})
			}
			seenByNode[nodeName][poolName+"\x00"+devName] = struct{}{}
		}
	}
	out := make(map[string]int64, len(seenByNode))
	for nodeName, devs := range seenByNode {
		out[nodeName] = int64(len(devs))
	}
	return out, nil
}

func (r *TauClusterReconciler) observeGPUClassCapabilities(
	ctx context.Context,
	workloadProfile profile.WorkloadProfile,
	labelRules []tauv1alpha1.TauNodeLabelRule,
	clusterQueues map[string]kueueapi.ClusterQueue,
	flavorNodeLabels map[string]map[string]string,
	inventory *profileObservationInventory,
) ([]profile.ResolvedGPUClassCapability, error) {
	requiredGPUs := int64(workloadProfile.GPUsPerWorker)
	cqNames := make([]string, 0, len(clusterQueues))
	for cqName := range clusterQueues {
		cqNames = append(cqNames, cqName)
	}
	sort.Strings(cqNames)

	cqGPUResources := make(map[string][]string, len(cqNames))
	cqDeclaresResources := make(map[string]bool, len(cqNames))
	needNodes := false
	needDRA := false
	for _, cqName := range cqNames {
		resSet := make(map[string]struct{})
		for _, group := range clusterQueues[cqName].Spec.ResourceGroups {
			if len(group.CoveredResources) > 0 {
				cqDeclaresResources[cqName] = true
			}
			for _, res := range group.CoveredResources {
				if isObservedGPUResource(res) {
					resSet[res] = struct{}{}
				}
			}
			for _, fq := range group.Flavors {
				if len(fq.Resources) > 0 {
					cqDeclaresResources[cqName] = true
				}
				for _, res := range fq.Resources {
					if isObservedGPUResource(res.Name) {
						resSet[res.Name] = struct{}{}
					}
				}
			}
		}
		sorted := sortedSet(resSet)
		if len(sorted) > 0 {
			needNodes = true
			if slices.Contains(sorted, draGPUResourceName) {
				needDRA = true
			}
		}
		cqGPUResources[cqName] = sorted
	}

	var nodes *corev1.NodeList
	if needNodes {
		var err error
		nodes, err = inventory.listNodes(ctx)
		if err != nil {
			return nil, fmt.Errorf("list nodes for workload profile GPU classes: %w", err)
		}
	}
	var draNodes map[string]int64
	if needDRA {
		var err error
		draNodes, err = inventory.listDRAGPUNodes(ctx)
		if err != nil {
			return nil, err
		}
	}

	capabilities := make([]profile.ResolvedGPUClassCapability, 0)
	for _, cqName := range cqNames {
		gpuResources := cqGPUResources[cqName]
		if len(gpuResources) == 0 {
			if cqDeclaresResources[cqName] {
				capabilities = append(capabilities, profile.ResolvedGPUClassCapability{
					ClusterQueue: cqName,
					Resource:     nvidiaGPUResourceName,
				})
			}
			continue
		}
		cq := clusterQueues[cqName]
		groups := cq.Spec.ResourceGroups
		for _, resourceName := range gpuResources {
			requestedResources := []string{resourceName}
			available := make(map[string]struct{})
			type flavorCapState struct {
				classes    map[string]struct{}
				unobserved bool
			}
			flavorCaps := make(map[string]*flavorCapState)
			ensureFlavorCap := func(name string) *flavorCapState {
				state := flavorCaps[name]
				if state == nil {
					state = &flavorCapState{classes: make(map[string]struct{})}
					flavorCaps[name] = state
				}
				return state
			}
			for groupIdx, group := range groups {
				for _, fq := range group.Flavors {
					if !cq.FlavorCanAdmitResource(group, fq, resourceName, requiredGPUs) {
						continue
					}
					fLabels := flavorNodeLabels[fq.Name]
					if !labelMapsCompatible(fLabels, workloadProfile.NodeSelector) {
						continue
					}
					combined := mergeLabelMaps(fLabels, workloadProfile.NodeSelector)
					flavorHasGPUNode := false
					for i := range nodes.Items {
						node := &nodes.Items[i]
						if !nodeMatchesExactLabels(node.Labels, combined) {
							continue
						}
						if !isGPUNode(node, draNodes) {
							continue
						}
						flavorHasGPUNode = true
						if !capacityNodeEligible(node) {
							continue
						}
						if !matchesRequiredOtherResourceGroups(groups, groupIdx, requestedResources, flavorNodeLabels, func(otherFlavorLabels map[string]string) bool {
							return nodeMatchesExactLabels(node.Labels, otherFlavorLabels)
						}) {
							continue
						}
						if nodeResourceGPUs(node, resourceName, draNodes) < requiredGPUs {
							continue
						}
						if gpuClass, ok := node.Labels[labelkeys.LabelGPUClass]; ok && gpuClass != "" {
							available[gpuClass] = struct{}{}
							ensureFlavorCap(fq.Name).classes[gpuClass] = struct{}{}
						}
					}
					if !flavorHasGPUNode {
						if shapeGPUs, known := configuredNodeGPUCapacity(combined, labelRules, resourceName); known && shapeGPUs < requiredGPUs {
							continue
						}
						if matchesRequiredOtherResourceGroups(groups, groupIdx, requestedResources, flavorNodeLabels, func(otherFlavorLabels map[string]string) bool {
							return labelMapsCompatible(combined, otherFlavorLabels)
						}) {
							if gpuClass, ok := combined[labelkeys.LabelGPUClass]; ok {
								if gpuClass != "" {
									available[gpuClass] = struct{}{}
									ensureFlavorCap(fq.Name).classes[gpuClass] = struct{}{}
								}
							} else {
								ensureFlavorCap(fq.Name).unobserved = true
							}
						}
						continue
					}
					for _, pool := range compatibleConfiguredGPUPools(combined, labelRules, resourceName) {
						if pool.capacityKnown && pool.gpuCapacity < requiredGPUs {
							continue
						}
						if configuredPoolHasMatchingNode(pool, combined, nodes.Items, resourceName, draNodes) {
							continue
						}
						poolLabels := mergeLabelMaps(combined, mergeLabelMaps(pool.matchLabels, pool.assignedLabels))
						if !matchesRequiredOtherResourceGroups(groups, groupIdx, requestedResources, flavorNodeLabels, func(otherFlavorLabels map[string]string) bool {
							return labelMapsCompatible(poolLabels, otherFlavorLabels)
						}) {
							continue
						}
						if gpuClass, ok := poolLabels[labelkeys.LabelGPUClass]; ok {
							if gpuClass != "" {
								available[gpuClass] = struct{}{}
								ensureFlavorCap(fq.Name).classes[gpuClass] = struct{}{}
							}
						} else {
							ensureFlavorCap(fq.Name).unobserved = true
						}
					}
				}
			}
			flavorNames := make([]string, 0, len(flavorCaps))
			for flavorName := range flavorCaps {
				flavorNames = append(flavorNames, flavorName)
			}
			sort.Strings(flavorNames)
			var flavors []profile.ResolvedGPUClassFlavorCapability
			if len(flavorNames) > 0 {
				flavors = make([]profile.ResolvedGPUClassFlavorCapability, 0, len(flavorNames))
				for _, flavorName := range flavorNames {
					state := flavorCaps[flavorName]
					flavors = append(flavors, profile.ResolvedGPUClassFlavorCapability{
						ResourceFlavor: flavorName,
						GPUClasses:     sortedSet(state.classes),
						Unobserved:     state.unobserved,
					})
				}
			}
			capabilities = append(capabilities, profile.ResolvedGPUClassCapability{
				ClusterQueue: cqName,
				Resource:     resourceName,
				GPUClasses:   sortedSet(available),
				Flavors:      flavors,
			})
		}
	}
	if len(capabilities) == 0 {
		return nil, nil
	}
	return capabilities, nil
}

func clusterQueueAdmissionCheckNames(clusterQueue *unstructured.Unstructured) ([]string, error) {
	legacyChecks, legacyFound, err := unstructured.NestedSlice(clusterQueue.Object, "spec", "admissionChecks")
	if err != nil {
		return nil, err
	}
	strategyChecks, strategyFound, err := unstructured.NestedSlice(
		clusterQueue.Object,
		"spec",
		"admissionChecksStrategy",
		"admissionChecks",
	)
	if err != nil {
		return nil, err
	}
	if legacyFound && strategyFound {
		return nil, errors.New("spec.admissionChecks and spec.admissionChecksStrategy cannot both be set")
	}
	if !legacyFound && !strategyFound {
		return nil, nil
	}
	rawChecks := legacyChecks
	if strategyFound {
		rawChecks = strategyChecks
	}
	names := make([]string, 0, len(rawChecks))
	seen := make(map[string]struct{}, len(rawChecks))
	for index, rawCheck := range rawChecks {
		var name string
		if strategyFound {
			check, ok := rawCheck.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("spec.admissionChecksStrategy.admissionChecks[%d] must be an object", index)
			}
			value, found, err := unstructured.NestedString(check, "name")
			if err != nil {
				return nil, fmt.Errorf("spec.admissionChecksStrategy.admissionChecks[%d].name: %w", index, err)
			}
			if !found {
				return nil, fmt.Errorf("spec.admissionChecksStrategy.admissionChecks[%d].name is required", index)
			}
			name = strings.TrimSpace(value)
		} else {
			value, ok := rawCheck.(string)
			if !ok {
				return nil, fmt.Errorf("spec.admissionChecks[%d] must be a string", index)
			}
			name = strings.TrimSpace(value)
		}
		if name == "" {
			return nil, fmt.Errorf("admission check at index %d has an empty name", index)
		}
		if _, exists := seen[name]; exists {
			return nil, fmt.Errorf("spec.admissionChecks contains duplicate name %q", name)
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

func admissionCheckControllerName(admissionCheck *unstructured.Unstructured) (string, error) {
	controllerName, found, err := unstructured.NestedString(admissionCheck.Object, "spec", "controllerName")
	if err != nil {
		return "", err
	}
	if !found || strings.TrimSpace(controllerName) == "" {
		return "", errors.New("spec.controllerName is required")
	}
	return controllerName, nil
}

func clusterQueueActive(clusterQueue *unstructured.Unstructured) (bool, string, error) {
	conditions, found, err := unstructured.NestedSlice(clusterQueue.Object, "status", "conditions")
	if err != nil {
		return false, "", err
	}
	if !found {
		return false, ": status.conditions is not reported", nil
	}
	for index, rawCondition := range conditions {
		conditionMap, ok := rawCondition.(map[string]any)
		if !ok {
			return false, "", fmt.Errorf("status.conditions[%d] must be an object", index)
		}
		conditionType, _, err := unstructured.NestedString(conditionMap, "type")
		if err != nil {
			return false, "", err
		}
		if conditionType != "Active" {
			continue
		}
		status, found, err := unstructured.NestedString(conditionMap, "status")
		if err != nil {
			return false, "", err
		}
		if !found {
			return false, "", fmt.Errorf("status.conditions[%d].status is required", index)
		}
		if status == string(metav1.ConditionTrue) {
			return true, "", nil
		}
		reason, _, _ := unstructured.NestedString(conditionMap, "reason")
		message, _, _ := unstructured.NestedString(conditionMap, "message")
		detailParts := make([]string, 0, 2)
		for _, part := range []string{reason, message} {
			if part = strings.TrimSpace(part); part != "" {
				detailParts = append(detailParts, part)
			}
		}
		detail := strings.Join(detailParts, ": ")
		if detail != "" {
			detail = ": " + detail
		}
		return false, detail, nil
	}
	return false, ": Active condition is not reported", nil
}

func sortedKeys[V any](values map[string]V) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func sortedSet(values map[string]struct{}) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
