// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	tauv1alpha1 "github.com/Azure/taugrid/controllers/tau-core/api/v1alpha1"
	"github.com/Azure/taugrid/controllers/tau-core/internal/labelkeys"
	"github.com/Azure/taugrid/core/workloadmeta"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	nvidiaGPUResourceName    = "nvidia.com/gpu"
	torchrunHostSlotResource = workloadmeta.ResourceTorchrunHostSlot
)

type discoveredGPUFlavor struct {
	name             string
	gpuClass         string
	capacity         resource.Quantity
	hostSlots        resource.Quantity
	nodeLabels       map[string]string
	nodeTaints       []corev1.Taint
	customNodeTaints bool
}

func (r *TauClusterReconciler) reconcileDiscoveredGPUFlavors(
	ctx context.Context,
	cluster *tauv1alpha1.TauCluster,
	mutate bool,
) ([]tauv1alpha1.TauManagedResourceStatus, []tauv1alpha1.TauResourceCapacityStatus, bool, error) {
	unlock := lockTeamQuota()
	defer unlock()
	var reader client.Reader = r.Client
	if r.APIReader != nil {
		reader = r.APIReader
	}
	if cluster.Spec.Queues.CapacityTeamRef != nil || cluster.Spec.Queues.ShareTeamQuotas {
		inventory, err := discoveredPoolInventory(ctx, reader, cluster)
		if err != nil {
			return nil, nil, false, err
		}
		var managed []tauv1alpha1.TauManagedResourceStatus
		var capacity []tauv1alpha1.TauResourceCapacityStatus
		drifted := false
		for _, flavor := range inventory.flavors {
			object, changed, err := r.reconcileDiscoveredGPUFlavor(ctx, flavor, mutate)
			if err != nil {
				return managed, capacity, true, err
			}
			drifted = drifted || changed
			if object != nil && object.GetLabels()[labelManagedBy] == labelManagedByValue {
				managed = append(managed, managedResourceStatus(resourceFlavorGVK, object))
			}
		}
		for _, quota := range inventory.quotas {
			capacity = append(capacity, tauv1alpha1.TauResourceCapacityStatus{
				Flavor: quota.Flavor, Resource: quota.Resource, Capacity: quota.NominalQuota.DeepCopy(),
			})
		}
		return managed, capacity, drifted, nil
	}
	queueNames, err := r.discoveredGPUFlavorQueueNames(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	if len(queueNames) == 0 {
		return nil, nil, false, nil
	}
	if err := validateRetainedCapacityPools(ctx, reader, ""); err != nil {
		return nil, nil, false, err
	}

	flavors, err := r.discoverGPUFlavors(ctx)
	if err != nil {
		return nil, nil, false, err
	}

	managed := make([]tauv1alpha1.TauManagedResourceStatus, 0, len(flavors))
	capacity := make([]tauv1alpha1.TauResourceCapacityStatus, 0, len(flavors))
	drifted := false
	for _, flavor := range flavors {
		capacity = append(capacity, tauv1alpha1.TauResourceCapacityStatus{
			Flavor:   flavor.name,
			Resource: nvidiaGPUResourceName,
			Capacity: flavor.capacity.DeepCopy(),
		})
		object, changed, err := r.reconcileDiscoveredGPUFlavor(ctx, flavor, mutate)
		if err != nil {
			return managed, capacity, true, err
		}
		drifted = drifted || changed
		if object != nil && object.GetLabels()[labelManagedBy] == labelManagedByValue {
			managed = append(managed, managedResourceStatus(resourceFlavorGVK, object))
		}
	}
	// Preserve the v0 baseline queue contract for installations that explicitly
	// opt into discovery. Team-backed workspaces never use this path: operators
	// assign their quota through TauTeam and TauWorkspace resources.
	for _, queueName := range queueNames {
		changed, err := r.reconcileLegacyDiscoveredGPUQuota(ctx, queueName, flavors, mutate)
		if err != nil {
			return managed, capacity, true, err
		}
		drifted = drifted || changed
	}
	return managed, capacity, drifted, nil
}

func (r *TauClusterReconciler) discoveredGPUFlavorQueueNames(ctx context.Context) ([]string, error) {
	queues := &unstructured.UnstructuredList{}
	queues.SetGroupVersionKind(clusterQueueGVK.GroupVersion().WithKind("ClusterQueueList"))
	if err := r.List(ctx, queues, client.MatchingLabels{labelDiscoverGPUFlavors: "true"}); err != nil {
		return nil, fmt.Errorf("list ClusterQueues enabled for GPU flavor discovery: %w", err)
	}
	names := make([]string, 0, len(queues.Items))
	for i := range queues.Items {
		names = append(names, queues.Items[i].GetName())
	}
	sort.Strings(names)
	return names, nil
}

func (r *TauClusterReconciler) discoverGPUFlavors(ctx context.Context) ([]discoveredGPUFlavor, error) {
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		return nil, fmt.Errorf("list nodes for GPU flavor discovery: %w", err)
	}

	capacityByClass := make(map[string]resource.Quantity)
	hostSlotsByClass := make(map[string]resource.Quantity)
	nodesByClass := make(map[string][]*corev1.Node)
	for i := range nodes.Items {
		node := &nodes.Items[i]
		gpuClass := strings.TrimSpace(node.Labels[labelkeys.LabelGPUClass])
		capacity := node.Status.Allocatable[corev1.ResourceName(nvidiaGPUResourceName)]
		if gpuClass == "" || capacity.Sign() <= 0 {
			continue
		}
		nodesByClass[gpuClass] = append(nodesByClass[gpuClass], node)
		total := capacityByClass[gpuClass]
		total.Add(capacity)
		capacityByClass[gpuClass] = total
		hostSlot := node.Status.Allocatable[corev1.ResourceName(torchrunHostSlotResource)]
		if hostSlot.Cmp(resource.MustParse("1")) == 0 {
			slots := hostSlotsByClass[gpuClass]
			slots.Add(resource.MustParse("1"))
			hostSlotsByClass[gpuClass] = slots
		}
	}

	classes := make([]string, 0, len(capacityByClass))
	for gpuClass := range capacityByClass {
		classes = append(classes, gpuClass)
	}
	sort.Strings(classes)

	flavors := make([]discoveredGPUFlavor, 0, len(classes))
	for _, gpuClass := range classes {
		nodeTaints, customNodeTaints := discoveredFlavorNodeTaints(nodesByClass[gpuClass])
		flavors = append(flavors, discoveredGPUFlavor{
			name:             discoveredGPUFlavorName(gpuClass),
			gpuClass:         gpuClass,
			capacity:         capacityByClass[gpuClass],
			hostSlots:        hostSlotsByClass[gpuClass],
			nodeTaints:       nodeTaints,
			customNodeTaints: customNodeTaints,
		})
	}
	return flavors, nil
}

func isExternalGPUFlavorNode(node *corev1.Node) bool {
	return isExternalAzureNode(node) ||
		strings.TrimSpace(node.Labels[labelUnboundedSite]) != "" ||
		strings.TrimSpace(node.Labels[labelFlexSite]) != ""
}

func discoveredFlavorNodeTaints(nodes []*corev1.Node) ([]corev1.Taint, bool) {
	if len(nodes) == 0 {
		return nil, false
	}
	hasExternal := false
	for _, node := range nodes {
		if isExternalGPUFlavorNode(node) {
			hasExternal = true
			break
		}
	}
	if !hasExternal {
		return nil, false
	}
	var common []corev1.Taint
	for _, candidate := range gpuAdmissionTaints(nodes[0]) {
		shared := true
		for _, node := range nodes[1:] {
			if !nodeHasGPUAdmissionTaint(node, candidate) {
				shared = false
				break
			}
		}
		if shared {
			common = append(common, candidate)
		}
	}
	sort.Slice(common, func(i, j int) bool {
		if common[i].Key != common[j].Key {
			return common[i].Key < common[j].Key
		}
		if common[i].Value != common[j].Value {
			return common[i].Value < common[j].Value
		}
		return common[i].Effect < common[j].Effect
	})
	return common, true
}

func gpuAdmissionTaints(node *corev1.Node) []corev1.Taint {
	seen := make(map[string]struct{})
	var taints []corev1.Taint
	for _, taint := range node.Spec.Taints {
		if !isGPUAdmissionTaint(taint) {
			continue
		}
		key := taint.Key + "\x00" + taint.Value + "\x00" + string(taint.Effect)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		taints = append(taints, corev1.Taint{
			Key:    taint.Key,
			Value:  taint.Value,
			Effect: taint.Effect,
		})
	}
	return taints
}

func nodeHasGPUAdmissionTaint(node *corev1.Node, target corev1.Taint) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Key == target.Key && taint.Value == target.Value && taint.Effect == target.Effect {
			return true
		}
	}
	return false
}

func isGPUAdmissionTaint(taint corev1.Taint) bool {
	if taint.Effect != corev1.TaintEffectNoSchedule {
		return false
	}
	return (taint.Key == "sku" && taint.Value == "gpu") || taint.Key == nvidiaGPUResourceName
}

func discoveredGPUFlavorName(gpuClass string) string {
	return networkDomainLabel("taugrid-gpu", gpuClass)
}

func desiredDiscoveredGPUFlavor(flavor discoveredGPUFlavor) *unstructured.Unstructured {
	object := newQueueObject(resourceFlavorGVK)
	object.SetName(flavor.name)
	object.SetLabels(map[string]string{
		labelManagedBy:          labelManagedByValue,
		labelkeys.LabelGPUClass: flavor.gpuClass,
	})
	spec := map[string]any{
		"nodeLabels": map[string]any{
			"kubernetes.io/os":      "linux",
			labelkeys.LabelGPUClass: flavor.gpuClass,
		},
		"topologyName": tauGPUNodeTopologyName,
	}
	if !flavor.customNodeTaints {
		spec["nodeTaints"] = []any{
			map[string]any{
				"key":    "sku",
				"value":  "gpu",
				"effect": string(corev1.TaintEffectNoSchedule),
			},
		}
	} else if len(flavor.nodeTaints) > 0 {
		taints := make([]any, 0, len(flavor.nodeTaints))
		for _, taint := range flavor.nodeTaints {
			entry := map[string]any{
				"key":    taint.Key,
				"effect": string(taint.Effect),
			}
			if taint.Value != "" {
				entry["value"] = taint.Value
			}
			taints = append(taints, entry)
		}
		spec["nodeTaints"] = taints
	}
	object.Object["spec"] = spec
	for key, value := range flavor.nodeLabels {
		spec["nodeLabels"].(map[string]any)[key] = value
	}
	return object
}

func (r *TauClusterReconciler) reconcileDiscoveredGPUFlavor(
	ctx context.Context,
	flavor discoveredGPUFlavor,
	mutate bool,
) (*unstructured.Unstructured, bool, error) {
	current := newQueueObject(resourceFlavorGVK)
	err := r.Get(ctx, client.ObjectKey{Name: flavor.name}, current)
	if apierrors.IsNotFound(err) {
		desired := desiredDiscoveredGPUFlavor(flavor)
		if !mutate {
			return desired, true, nil
		}
		if err := r.Create(ctx, desired); err != nil {
			return nil, true, fmt.Errorf("create discovered ResourceFlavor %q: %w", flavor.name, err)
		}
		return desired, false, nil
	}
	if err != nil {
		return nil, true, fmt.Errorf("get discovered ResourceFlavor %q: %w", flavor.name, err)
	}
	if err := validateDiscoveredGPUFlavor(current, flavor); err != nil {
		return current, true, err
	}
	return current, false, nil
}

func validateDiscoveredGPUFlavor(current *unstructured.Unstructured, flavor discoveredGPUFlavor) error {
	if current.GetLabels()[labelManagedBy] != labelManagedByValue {
		return fmt.Errorf(
			"ResourceFlavor %q exists but is not owned by %s",
			flavor.name,
			labelManagedByValue,
		)
	}

	desiredSpec, _, _ := unstructured.NestedMap(desiredDiscoveredGPUFlavor(flavor).Object, "spec")
	currentSpec, _, _ := unstructured.NestedMap(current.Object, "spec")
	if !reflect.DeepEqual(currentSpec, desiredSpec) {
		return fmt.Errorf(
			"ResourceFlavor %q has immutable drift from discovered GPU class %q",
			flavor.name,
			flavor.gpuClass,
		)
	}
	return nil
}

func (r *TauClusterReconciler) reconcileLegacyDiscoveredGPUQuota(
	ctx context.Context,
	queueName string,
	flavors []discoveredGPUFlavor,
	mutate bool,
) (bool, error) {
	queue := newQueueObject(clusterQueueGVK)
	if err := r.Get(ctx, client.ObjectKey{Name: queueName}, queue); err != nil {
		return true, fmt.Errorf("get legacy ClusterQueue %q for GPU discovery: %w", queueName, err)
	}
	if queue.GetLabels()[labelDiscoverGPUFlavors] != "true" {
		return true, fmt.Errorf("refusing to update ClusterQueue %q without %s=true", queueName, labelDiscoverGPUFlavors)
	}

	groups, found, err := unstructured.NestedSlice(queue.Object, "spec", "resourceGroups")
	if err != nil || !found {
		return true, fmt.Errorf("ClusterQueue %q has no readable resourceGroups", queueName)
	}
	groupIndex := gpuResourceGroupIndex(groups)
	if groupIndex < 0 {
		return true, fmt.Errorf("ClusterQueue %q does not cover %s", queueName, nvidiaGPUResourceName)
	}

	group, ok := groups[groupIndex].(map[string]any)
	if !ok {
		return true, fmt.Errorf("ClusterQueue %q GPU resource group is malformed", queueName)
	}
	queueFlavors, _, err := unstructured.NestedSlice(group, "flavors")
	if err != nil {
		return true, fmt.Errorf("ClusterQueue %q GPU flavors are malformed: %w", queueName, err)
	}

	changed := ensureCoveredResource(group, torchrunHostSlotResource)
	if changed {
		var flavorChanged bool
		queueFlavors, flavorChanged, err = ensureAllFlavorResourceQuota(
			queueFlavors,
			torchrunHostSlotResource,
			resource.Quantity{},
		)
		if err != nil {
			return true, fmt.Errorf("ClusterQueue %q host-slot quota: %w", queueName, err)
		}
		changed = changed || flavorChanged
	}
	for _, flavor := range flavors {
		var flavorChanged bool
		queueFlavors, flavorChanged, err = ensureQueueFlavorCapacity(queueFlavors, flavor)
		if err != nil {
			return true, fmt.Errorf("ClusterQueue %q flavor %q: %w", queueName, flavor.name, err)
		}
		changed = changed || flavorChanged
	}
	if !changed || !mutate {
		return changed, nil
	}

	group["flavors"] = queueFlavors
	groups[groupIndex] = group
	if err := unstructured.SetNestedSlice(queue.Object, groups, "spec", "resourceGroups"); err != nil {
		return true, fmt.Errorf("set ClusterQueue %q discovered GPU flavors: %w", queueName, err)
	}
	if err := r.Update(ctx, queue); err != nil {
		return true, fmt.Errorf("update ClusterQueue %q discovered GPU flavors: %w", queueName, err)
	}
	return false, nil
}

func gpuResourceGroupIndex(groups []any) int {
	for i, raw := range groups {
		group, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		resources, _, _ := unstructured.NestedStringSlice(group, "coveredResources")
		for _, name := range resources {
			if name == nvidiaGPUResourceName {
				return i
			}
		}
	}
	return -1
}

func ensureQueueFlavorCapacity(
	queueFlavors []any,
	discovered discoveredGPUFlavor,
) ([]any, bool, error) {
	for i, raw := range queueFlavors {
		flavor, ok := raw.(map[string]any)
		if !ok || flavor["name"] != discovered.name {
			continue
		}
		resources, _, err := unstructured.NestedSlice(flavor, "resources")
		if err != nil {
			return queueFlavors, false, err
		}
		resources, changed, err := ensureResourceQuota(resources, nvidiaGPUResourceName, discovered.capacity, true)
		if err != nil {
			return queueFlavors, false, err
		}
		var slotChanged bool
		resources, slotChanged, err = ensureResourceQuota(resources, torchrunHostSlotResource, discovered.hostSlots, false)
		if err != nil {
			return queueFlavors, false, err
		}
		if !changed && !slotChanged {
			return queueFlavors, false, nil
		}
		flavor["resources"] = resources
		queueFlavors[i] = flavor
		return queueFlavors, true, nil
	}

	resources, err := discoveredFlavorResources(queueFlavors, discovered)
	if err != nil {
		return queueFlavors, false, err
	}
	return append(queueFlavors, map[string]any{
		"name":      discovered.name,
		"resources": resources,
	}), true, nil
}

func discoveredFlavorResources(queueFlavors []any, discovered discoveredGPUFlavor) ([]any, error) {
	if len(queueFlavors) == 0 {
		return nil, fmt.Errorf("cannot derive non-GPU quotas without an existing base flavor")
	}
	base, ok := queueFlavors[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("base flavor is malformed")
	}
	resources, _, err := unstructured.NestedSlice(base, "resources")
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(resources)+1)
	foundResources := map[string]bool{}
	for _, raw := range resources {
		resourceQuota, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("base flavor resource quota is malformed")
		}
		copied := make(map[string]any, len(resourceQuota))
		for key, value := range resourceQuota {
			copied[key] = value
		}
		switch copied["name"] {
		case nvidiaGPUResourceName:
			copied["nominalQuota"] = discovered.capacity.String()
			foundResources[nvidiaGPUResourceName] = true
		case torchrunHostSlotResource:
			copied["nominalQuota"] = discovered.hostSlots.String()
			foundResources[torchrunHostSlotResource] = true
		}
		out = append(out, copied)
	}
	if !foundResources[nvidiaGPUResourceName] {
		out = append(out, map[string]any{
			"name":         nvidiaGPUResourceName,
			"nominalQuota": discovered.capacity.String(),
		})
	}
	if !foundResources[torchrunHostSlotResource] {
		out = append(out, map[string]any{
			"name":         torchrunHostSlotResource,
			"nominalQuota": discovered.hostSlots.String(),
		})
	}
	return out, nil
}

func ensureCoveredResource(group map[string]any, name string) bool {
	rawResources, _, _ := unstructured.NestedSlice(group, "coveredResources")
	resources := make([]string, 0, len(rawResources))
	for _, raw := range rawResources {
		if value, ok := raw.(string); ok {
			resources = append(resources, value)
		}
	}
	if slices.Contains(resources, name) {
		return false
	}
	group["coveredResources"] = append(rawResources, name)
	return true
}

func ensureResourceQuota(resources []any, name string, desired resource.Quantity, growOnly bool) ([]any, bool, error) {
	for i, raw := range resources {
		resourceQuota, ok := raw.(map[string]any)
		if !ok || resourceQuota["name"] != name {
			continue
		}

		current, err := resource.ParseQuantity(fmt.Sprint(resourceQuota["nominalQuota"]))
		if err != nil {
			return resources, false, fmt.Errorf("invalid %s nominalQuota: %w", name, err)
		}
		if current.Cmp(desired) == 0 || (growOnly && current.Cmp(desired) > 0) {
			return resources, false, nil
		}
		resourceQuota["nominalQuota"] = desired.String()
		resources[i] = resourceQuota
		return resources, true, nil
	}
	return append(resources, map[string]any{
		"name":         name,
		"nominalQuota": desired.String(),
	}), true, nil
}

func ensureAllFlavorResourceQuota(
	queueFlavors []any,
	name string,
	desired resource.Quantity,
) ([]any, bool, error) {
	changed := false
	for i, raw := range queueFlavors {
		flavor, ok := raw.(map[string]any)
		if !ok {
			return queueFlavors, false, fmt.Errorf("flavor entry %d is malformed", i)
		}
		resources, _, err := unstructured.NestedSlice(flavor, "resources")
		if err != nil {
			return queueFlavors, false, fmt.Errorf("flavor %q resources are malformed: %w", flavor["name"], err)
		}
		resources, resourceChanged, err := ensureResourceQuota(resources, name, desired, true)
		if err != nil {
			return queueFlavors, false, err
		}
		if resourceChanged {
			flavor["resources"] = resources
			queueFlavors[i] = flavor
			changed = true
		}
	}
	return queueFlavors, changed, nil
}

func managedResourceStatus(
	gvk schema.GroupVersionKind,
	object *unstructured.Unstructured,
) tauv1alpha1.TauManagedResourceStatus {
	return tauv1alpha1.TauManagedResourceStatus{
		APIVersion: gvk.GroupVersion().String(),
		Kind:       gvk.Kind,
		Name:       object.GetName(),
		UID:        string(object.GetUID()),
		Ownership:  tauv1alpha1.ClusterOwnershipManage,
	}
}
