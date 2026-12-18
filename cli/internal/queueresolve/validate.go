// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package queueresolve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/Azure/taugrid/core/kueueapi"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/topology"
)

type RawRunner interface {
	Raw(context.Context, []string, []byte) (string, error)
}

type ValidationOptions struct {
	Namespace               string
	QueueName               string
	Team                    string
	Lane                    string
	GPUClass                string
	ExecutionTarget         profile.ExecutionTarget
	GPUClassCapabilities    []profile.ResolvedGPUClassCapability
	ClusterQueue            string
	ResourceFlavor          string
	TopologyName            string
	CatalogTopologyContract bool
	TopologyRequest         bool
	NodeSelector            map[string]string
	PodTolerations          [][]kueueapi.Toleration
	GPUCount                int
	GPUResourceName         string
	RequestedResources      []string
}

type ValidationReport struct {
	Namespace      string   `json:"namespace"`
	QueueName      string   `json:"queueName,omitempty"`
	ClusterQueue   string   `json:"clusterQueue,omitempty"`
	ResourceFlavor string   `json:"resourceFlavor,omitempty"`
	TopologyName   string   `json:"topologyName,omitempty"`
	GPUMax         int64    `json:"gpuMax,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
}

type validationTarget struct {
	Namespace               string
	QueueName               string
	Team                    string
	Lane                    string
	GPUClass                string
	ExecutionTarget         profile.ExecutionTarget
	GPUClassCapabilities    []profile.ResolvedGPUClassCapability
	gpuClassLookup          gpuClassCapabilityLookup
	ClusterQueue            string
	ResourceFlavor          string
	TopologyName            string
	CatalogTopologyContract bool
	TopologyRequest         bool
	NodeSelector            map[string]string
	PodTolerations          [][]kueueapi.Toleration
	GPUCount                int
	GPUResourceName         string
	RequestedResources      []string
}

type gpuClassCapabilityLookup struct {
	published bool
	flavors   map[string]gpuClassFlavorLookup
}

type gpuClassFlavorLookup struct {
	classes    map[string]struct{}
	unobserved bool
}

func normalizeFlavorKey(value string) string {
	return strings.Trim(strings.ReplaceAll(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(value)), "_", "-"), " ", "-"), ".")
}

func newGPUClassCapabilityLookup(
	clusterQueue, gpuResourceName string,
	capabilities []profile.ResolvedGPUClassCapability,
) gpuClassCapabilityLookup {
	if clusterQueue == "" || gpuResourceName == "" || len(capabilities) == 0 {
		return gpuClassCapabilityLookup{}
	}
	resolved := profile.ResolvedWorkloadProfile{GPUClassCapabilities: capabilities}
	cap, published := resolved.GPUClassCapabilityFor(clusterQueue, gpuResourceName)
	if !published {
		return gpuClassCapabilityLookup{}
	}
	flavors := make(map[string]gpuClassFlavorLookup, len(cap.Flavors))
	for _, flavor := range cap.Flavors {
		key := normalizeFlavorKey(flavor.ResourceFlavor)
		if key == "" {
			continue
		}
		classes := make(map[string]struct{}, len(flavor.GPUClasses))
		for _, c := range flavor.GPUClasses {
			classes[c] = struct{}{}
		}
		flavors[key] = gpuClassFlavorLookup{
			classes:    classes,
			unobserved: flavor.Unobserved,
		}
	}
	return gpuClassCapabilityLookup{
		published: true,
		flavors:   flavors,
	}
}

func (l gpuClassCapabilityLookup) flavorAllowsGPUClass(flavorName, gpuClass string) bool {
	flavor, ok := l.flavors[normalizeFlavorKey(flavorName)]
	if !ok {
		return false
	}
	if flavor.unobserved {
		return true
	}
	_, allowed := flavor.classes[gpuClass]
	return allowed
}

func (t *validationTarget) bindGPUClassCapability() {
	t.gpuClassLookup = newGPUClassCapabilityLookup(t.ClusterQueue, t.GPUResourceName, t.GPUClassCapabilities)
}

func (t validationTarget) allowUnlabeledGPUClass(flavorName, gpuClass string) bool {
	class := topology.NormalizeGPUClass(strings.TrimSpace(gpuClass))
	if class == "" || class == topology.GPUClassAny {
		return false
	}
	if t.ExecutionTarget == profile.ExecutionTargetMultiKueue {
		return true
	}
	return t.gpuClassLookup.published && t.gpuClassLookup.flavorAllowsGPUClass(flavorName, class)
}

func (t validationTarget) allowsFlexibleGPUClassLabel() bool {
	return t.ExecutionTarget == profile.ExecutionTargetMultiKueue || t.gpuClassLookup.published
}

func ValidateSelection(ctx context.Context, r RawRunner, opts ValidationOptions) (ValidationReport, error) {
	requireActiveClusterQueue := strings.TrimSpace(opts.ClusterQueue) != ""
	target := opts.resolve()
	report := ValidationReport{
		Namespace:      target.Namespace,
		QueueName:      target.QueueName,
		ClusterQueue:   target.ClusterQueue,
		ResourceFlavor: target.ResourceFlavor,
	}
	if target.QueueName == "" {
		return report, nil
	}
	lq, err := getLocalQueue(ctx, r, target.Namespace, target.QueueName)
	if err != nil {
		return report, missingLocalQueueError(target, err.Error())
	}
	if err := validateOptionalTopologyLabels("LocalQueue", target.QueueName, lq.Metadata.Labels, target); err != nil {
		return report, err
	}
	actualClusterQueue := strings.TrimSpace(lq.Spec.ClusterQueue)
	if actualClusterQueue == "" {
		return report, fmt.Errorf("LocalQueue %q in namespace %q has empty spec.clusterQueue; ask the platform owner to inspect that LocalQueue on the workspace cluster and repair it", target.QueueName, target.Namespace)
	}
	if target.ClusterQueue != "" && actualClusterQueue != target.ClusterQueue {
		return report, fmt.Errorf("LocalQueue %q in namespace %q points to ClusterQueue %q, but the selected workload profile expects %q; ask the platform owner to inspect that LocalQueue on the workspace cluster or select a matching profile", target.QueueName, target.Namespace, actualClusterQueue, target.ClusterQueue)
	}
	target.ClusterQueue = firstNonEmpty(target.ClusterQueue, actualClusterQueue)
	report.ClusterQueue = target.ClusterQueue
	target.bindGPUClassCapability()

	cq, err := getClusterQueue(ctx, r, target.ClusterQueue)
	if err != nil {
		return report, fmt.Errorf("LocalQueue %q in namespace %q points to ClusterQueue %q, but it was not found (%s); ask the platform owner to inspect and repair that ClusterQueue on the workspace cluster", target.QueueName, target.Namespace, target.ClusterQueue, err)
	}
	if requireActiveClusterQueue {
		if err := validateClusterQueueActive(cq); err != nil {
			return report, fmt.Errorf(
				"authoritative workload profile ClusterQueue %q is not ready: %w; ask the platform owner to inspect its Active condition",
				target.ClusterQueue,
				err,
			)
		}
	}
	if err := validateOptionalTopologyLabels("ClusterQueue", target.ClusterQueue, cq.Metadata.Labels, target); err != nil {
		return report, err
	}

	rfCache := map[string]cachedResourceFlavor{}
	policyTopologyContract := target.CatalogTopologyContract
	if policyTopologyContract {
		capabilityFlavor, _, err := findCatalogTopologyFlavor(ctx, r, cq, target, rfCache)
		if err != nil {
			return report, err
		}
		if capabilityFlavor == "" {
			return report, fmt.Errorf(
				"ClusterQueue %q does not provide topology %q through any ResourceFlavor with quota for resource %q that matches gpu_class %q and the rendered pod constraints; choose a topology-capable workspace queue or ask the platform owner to update its ResourceFlavors",
				target.ClusterQueue, target.TopologyName, target.GPUResourceName, target.GPUClass)
		}
		target.ResourceFlavor = capabilityFlavor
		report.ResourceFlavor = capabilityFlavor
		report.TopologyName = target.TopologyName
		if target.GPUCount > 0 && !target.TopologyRequest {
			return report, fmt.Errorf(
				"GPU workload profile uses topology %q, but rendered pods do not declare policy.topology; choose unconstrained, same-host, same-accelerator-domain, same-network-domain, or same-site",
				target.TopologyName)
		}
	}
	if !policyTopologyContract &&
		target.ResourceFlavor == "" &&
		target.GPUCount > 0 &&
		target.GPUResourceName != "" {
		if err := validateQueueTopologyIntent(ctx, r, cq, target, rfCache); err != nil {
			return report, err
		}
		allowedFlavors, err := gpuClassAllowedFlavors(ctx, r, cq, target, rfCache)
		if err != nil {
			return report, err
		}
		flavor, _, ok := cq.BestGPUFlavor(allowedFlavors, target.GPUResourceName)
		if !ok {
			if target.GPUClass == "" || target.GPUClass == topology.GPUClassAny {
				return report, fmt.Errorf(
					"ClusterQueue %q has no GPU quota flavor for resource %q compatible with the rendered pod selectors, tolerations, requested resource groups, and topology requirements; choose another queue or ask the platform owner to repair its ResourceFlavors",
					target.ClusterQueue, target.GPUResourceName)
			}
			if target.ExecutionTarget == profile.ExecutionTargetMultiKueue {
				return report, fmt.Errorf(
					"ClusterQueue %q has no compatible MultiKueue GPU quota flavor for gpu_class %q and resource %q matching the rendered pod constraints and requested resource groups; choose another queue or ask the platform owner to inspect its ResourceFlavors",
					target.ClusterQueue, target.GPUClass, target.GPUResourceName)
			}
			if target.allowsFlexibleGPUClassLabel() {
				return report, fmt.Errorf(
					"ClusterQueue %q has no compatible GPU quota flavor for gpu_class %q and resource %q matching the rendered pod constraints and requested resource groups; choose another queue or ask the platform owner to inspect its ResourceFlavors",
					target.ClusterQueue, target.GPUClass, target.GPUResourceName)
			}
			return report, fmt.Errorf(
				"ClusterQueue %q has no compatible GPU quota flavor with exact node label %s=%q for resource %q and the rendered pod constraints; choose another queue or ask the platform owner to label a matching ResourceFlavor and GPU nodes",
				target.ClusterQueue, topology.NodeLabelGPUClass, target.GPUClass, target.GPUResourceName)
		}
		target.ResourceFlavor = flavor
		report.ResourceFlavor = flavor
	}
	if target.ResourceFlavor != "" {
		if !cq.HasResourceFlavor(target.ResourceFlavor) {
			return report, fmt.Errorf("ClusterQueue %q does not include required ResourceFlavor %q; ask the platform owner to inspect that ClusterQueue on the workspace cluster", target.ClusterQueue, target.ResourceFlavor)
		}
		if !policyTopologyContract {
			rf, err := getResourceFlavorCached(ctx, r, target.ResourceFlavor, rfCache)
			if err != nil {
				return report, fmt.Errorf("required ResourceFlavor %q was not found (%s); ask the platform owner to inspect and repair that ResourceFlavor on the workspace cluster", target.ResourceFlavor, err)
			}
			if err := validateResourceFlavor(rf, target); err != nil {
				return report, err
			}
			if err := validateResourceFlavorTopologyIntent(rf, target); err != nil {
				return report, err
			}
			if target.GPUCount > 0 && target.GPUResourceName != "" {
				gpuGroupIdx := resourceGroupIndexForFlavor(cq, target.ResourceFlavor, target.GPUResourceName)
				ok, unreadable := flavorCompatibleWithRequestedResourceGroups(ctx, r, cq, gpuGroupIdx, rf, target, rfCache)
				if !ok {
					if len(unreadable) > 0 {
						return report, fmt.Errorf(
							"cannot validate requested resource groups for ResourceFlavor %q in ClusterQueue %q because ResourceFlavor capabilities could not be read: %s",
							target.ResourceFlavor, target.ClusterQueue, strings.Join(unreadable, ", "))
					}
					return report, fmt.Errorf(
						"ClusterQueue %q has no compatible flavor across all requested resource groups for ResourceFlavor %q and the rendered pod constraints",
						target.ClusterQueue, target.ResourceFlavor)
				}
			}
			report.TopologyName = strings.TrimSpace(rf.Spec.TopologyName)
		}
	}
	gpuCap, maxOK := cq.GPUCapacity(target.ResourceFlavor, target.GPUResourceName)
	if maxOK && !gpuCap.Unbounded {
		report.GPUMax = gpuCap.Limit
	}
	if target.GPUCount > 0 && target.GPUResourceName != "" && !maxOK {
		return report, fmt.Errorf("LocalQueue %q in namespace %q points to ClusterQueue %q, but that queue has no quota for GPU resource %q; choose a queue that matches the workload GPU resource mode", target.QueueName, target.Namespace, target.ClusterQueue, target.GPUResourceName)
	}
	if target.GPUCount > 0 && maxOK && !gpuCap.CanAdmit(int64(target.GPUCount)) {
		return report, fmt.Errorf("LocalQueue %q in namespace %q points to ClusterQueue %q, but that queue can admit at most %d NVIDIA GPU(s) for this flavor and the workload requests %d; choose a queue with enough GPU quota or use policy.queue: auto", target.QueueName, target.Namespace, target.ClusterQueue, gpuCap.Limit, target.GPUCount)
	}
	return report, nil
}

func validateClusterQueueActive(clusterQueue kueueapi.ClusterQueue) error {
	for _, condition := range clusterQueue.Status.Conditions {
		if condition.Type != "Active" {
			continue
		}
		if condition.Status == "True" {
			return nil
		}
		detail := strings.TrimSpace(condition.Reason)
		if message := strings.TrimSpace(condition.Message); message != "" {
			if detail != "" {
				detail += ": "
			}
			detail += message
		}
		if detail != "" {
			return fmt.Errorf("Active=%s (%s)", condition.Status, detail)
		}
		return fmt.Errorf("Active=%s", condition.Status)
	}
	return errors.New("Active condition is not reported")
}

func findCatalogTopologyFlavor(
	ctx context.Context,
	r RawRunner,
	cq kueueapi.ClusterQueue,
	target validationTarget,
	rfCache map[string]cachedResourceFlavor,
) (string, []kueueapi.ResourceFlavor, error) {
	var fittingTopology []kueueapi.ResourceFlavor
	var assignable []kueueapi.ResourceFlavor
	fallback := ""
	var fallbackCapacity int64
	seen := map[string]bool{}
	var unreadable []string
	for groupIdx, group := range cq.Spec.ResourceGroups {
		if target.GPUResourceName != "" && !group.CoversResource(target.GPUResourceName) {
			continue
		}
		for _, flavor := range group.Flavors {
			if seen[flavor.Name] {
				continue
			}
			seen[flavor.Name] = true
			capacity, ok := cq.GPUCapacity(flavor.Name, target.GPUResourceName)
			if !ok || !capacity.HasCapacity() {
				continue
			}
			rf, err := getResourceFlavorCached(ctx, r, flavor.Name, rfCache)
			if err != nil {
				unreadable = append(unreadable, fmt.Sprintf("%s (%s)", flavor.Name, err))
				continue
			}
			if !resourceFlavorMatchesTargetNodeSelector(rf, target) ||
				!resourceFlavorMatchesPodTolerations(rf, target.PodTolerations) {
				continue
			}
			if !resourceFlavorMatchesTargetGPUClass(rf, target) {
				continue
			}
			groupsOK, groupUnreadable := flavorCompatibleWithRequestedResourceGroups(ctx, r, cq, groupIdx, rf, target, rfCache)
			if !groupsOK {
				unreadable = append(unreadable, groupUnreadable...)
				continue
			}
			if capacity.CanAdmit(int64(target.GPUCount)) {
				assignable = append(assignable, rf)
				if strings.TrimSpace(rf.Spec.TopologyName) == target.TopologyName {
					fittingTopology = append(fittingTopology, rf)
				}
				continue
			}
			if strings.TrimSpace(rf.Spec.TopologyName) == target.TopologyName &&
				(fallback == "" || capacity.Limit > fallbackCapacity || capacity.Limit == fallbackCapacity && flavor.Name < fallback) {
				fallback = flavor.Name
				fallbackCapacity = capacity.Limit
			}
		}
	}
	if len(unreadable) > 0 {
		return "", nil, fmt.Errorf(
			"cannot resolve topology %q in ClusterQueue %q because ResourceFlavor capabilities could not be read: %s",
			target.TopologyName, target.ClusterQueue, strings.Join(unreadable, ", "))
	}
	sort.Slice(fittingTopology, func(i, j int) bool {
		return fittingTopology[i].Metadata.Name < fittingTopology[j].Metadata.Name
	})
	sort.Slice(assignable, func(i, j int) bool {
		return assignable[i].Metadata.Name < assignable[j].Metadata.Name
	})
	if len(fittingTopology) > 0 {
		return fittingTopology[0].Metadata.Name, assignable, nil
	}
	if fallback != "" {
		return fallback, nil, nil
	}
	return "", nil, nil
}

func (o ValidationOptions) resolve() validationTarget {
	ns := strings.TrimSpace(o.Namespace)
	gpuClass := topology.NormalizeGPUClass(o.GPUClass)
	target := validationTarget{
		Namespace:               ns,
		QueueName:               strings.TrimSpace(o.QueueName),
		Team:                    strings.TrimSpace(o.Team),
		Lane:                    strings.TrimSpace(o.Lane),
		GPUClass:                gpuClass,
		ExecutionTarget:         o.ExecutionTarget,
		GPUClassCapabilities:    o.GPUClassCapabilities,
		ClusterQueue:            strings.TrimSpace(o.ClusterQueue),
		ResourceFlavor:          strings.TrimSpace(o.ResourceFlavor),
		TopologyName:            strings.TrimSpace(o.TopologyName),
		CatalogTopologyContract: o.CatalogTopologyContract,
		TopologyRequest:         o.TopologyRequest,
		NodeSelector:            o.NodeSelector,
		PodTolerations:          o.PodTolerations,
		GPUCount:                o.GPUCount,
		GPUResourceName:         strings.TrimSpace(o.GPUResourceName),
		RequestedResources:      normalizeRequestedResources(o.RequestedResources),
	}
	if target.Namespace == "" {
		target.Namespace = topology.DefaultLocalQueueNamespace
	}
	return target
}

func normalizeRequestedResources(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func getLocalQueue(ctx context.Context, r RawRunner, namespace, queueName string) (kueueapi.LocalQueue, error) {
	out, err := r.Raw(ctx, []string{"-n", namespace, "get", "localqueue.kueue.x-k8s.io", queueName, "-o", "json"}, nil)
	if err != nil {
		return kueueapi.LocalQueue{}, err
	}
	var item kueueapi.LocalQueue
	if err := json.Unmarshal([]byte(out), &item); err != nil {
		return kueueapi.LocalQueue{}, fmt.Errorf("parse LocalQueue %s/%s: %w", namespace, queueName, err)
	}
	if item.Metadata.Name == "" {
		return kueueapi.LocalQueue{}, fmt.Errorf("empty response")
	}
	return item, nil
}

func getClusterQueue(ctx context.Context, r RawRunner, name string) (kueueapi.ClusterQueue, error) {
	out, err := r.Raw(ctx, []string{"get", "clusterqueue.kueue.x-k8s.io", name, "-o", "json"}, nil)
	if err != nil {
		return kueueapi.ClusterQueue{}, err
	}
	var item kueueapi.ClusterQueue
	if err := json.Unmarshal([]byte(out), &item); err != nil {
		return kueueapi.ClusterQueue{}, fmt.Errorf("parse ClusterQueue %s: %w", name, err)
	}
	if item.Metadata.Name == "" {
		return kueueapi.ClusterQueue{}, fmt.Errorf("empty response")
	}
	return item, nil
}

func getResourceFlavor(ctx context.Context, r RawRunner, name string) (kueueapi.ResourceFlavor, error) {
	out, err := r.Raw(ctx, []string{"get", "resourceflavor.kueue.x-k8s.io", name, "-o", "json"}, nil)
	if err != nil {
		return kueueapi.ResourceFlavor{}, err
	}
	var item kueueapi.ResourceFlavor
	if err := json.Unmarshal([]byte(out), &item); err != nil {
		return kueueapi.ResourceFlavor{}, fmt.Errorf("parse ResourceFlavor %s: %w", name, err)
	}
	if item.Metadata.Name == "" {
		return kueueapi.ResourceFlavor{}, fmt.Errorf("empty response")
	}
	return item, nil
}

type cachedResourceFlavor struct {
	rf  kueueapi.ResourceFlavor
	err error
}

func getResourceFlavorCached(ctx context.Context, r RawRunner, name string, cache map[string]cachedResourceFlavor) (kueueapi.ResourceFlavor, error) {
	if cache != nil {
		if entry, ok := cache[name]; ok {
			return entry.rf, entry.err
		}
	}
	rf, err := getResourceFlavor(ctx, r, name)
	if cache != nil {
		cache[name] = cachedResourceFlavor{rf: rf, err: err}
	}
	return rf, err
}

func gpuClassAllowedFlavors(
	ctx context.Context,
	r RawRunner,
	cq kueueapi.ClusterQueue,
	target validationTarget,
	rfCache map[string]cachedResourceFlavor,
) (map[string]bool, error) {
	class := topology.NormalizeGPUClass(strings.TrimSpace(target.GPUClass))
	allowed := map[string]bool{}
	seen := map[string]bool{}
	var unreadable []string
	for groupIdx, rg := range cq.Spec.ResourceGroups {
		if target.GPUResourceName != "" && !rg.CoversResource(target.GPUResourceName) {
			continue
		}
		for _, f := range rg.Flavors {
			if seen[f.Name] {
				continue
			}
			seen[f.Name] = true
			if cap, ok := cq.GPUCapacity(f.Name, target.GPUResourceName); !ok || !cap.HasCapacity() {
				continue
			}
			rf, err := getResourceFlavorCached(ctx, r, f.Name, rfCache)
			if err != nil {
				unreadable = append(unreadable, f.Name)
				continue
			}
			classMatches := resourceFlavorMatchesTargetGPUClass(rf, target)
			hasTopology := strings.TrimSpace(rf.Spec.TopologyName) != ""
			topologyMatches := hasTopology == target.TopologyRequest
			if classMatches && topologyMatches &&
				resourceFlavorMatchesTargetNodeSelector(rf, target) &&
				resourceFlavorMatchesPodTolerations(rf, target.PodTolerations) {
				groupsOK, groupUnreadable := flavorCompatibleWithRequestedResourceGroups(ctx, r, cq, groupIdx, rf, target, rfCache)
				if !groupsOK {
					unreadable = append(unreadable, groupUnreadable...)
					continue
				}
				allowed[f.Name] = true
			}
		}
	}
	if len(allowed) == 0 && len(unreadable) > 0 {
		return nil, fmt.Errorf("ResourceFlavor(s) %s could not be read while matching gpu_class=%q", strings.Join(unreadable, ", "), class)
	}
	return allowed, nil
}

type AutoSelectOptions struct {
	Namespace          string
	GPUCount           int
	GPUClass           string
	NodeSelector       map[string]string
	PodTolerations     [][]kueueapi.Toleration
	TopologyRequest    bool
	GPUResourceName    string
	RequestedResources []string
}

type QueueCandidate struct {
	QueueName      string
	ClusterQueue   string
	ResourceFlavor string
	GPUMax         int64
	Unbounded      bool
	Score          int
	Reason         string
}

func SelectQueue(ctx context.Context, r RawRunner, opts AutoSelectOptions) (QueueCandidate, []QueueCandidate, error) {
	ns := strings.TrimSpace(opts.Namespace)
	if ns == "" {
		ns = topology.DefaultLocalQueueNamespace
	}
	gpuClass := topology.NormalizeGPUClass(opts.GPUClass)
	lqs, err := listLocalQueues(ctx, r, ns)
	if err != nil {
		return QueueCandidate{}, nil, fmt.Errorf("list LocalQueues in namespace %q for policy.queue=auto: %w", ns, err)
	}
	var candidates []QueueCandidate
	for _, lq := range lqs.Items {
		name := strings.TrimSpace(lq.Metadata.Name)
		cqName := strings.TrimSpace(lq.Spec.ClusterQueue)
		if name == "" || cqName == "" {
			continue
		}
		cq, err := getClusterQueue(ctx, r, cqName)
		if err != nil {
			candidates = append(candidates, QueueCandidate{QueueName: name, ClusterQueue: cqName, Reason: "ClusterQueue not readable"})
			continue
		}
		topologyRequest := opts.TopologyRequest
		selectTarget := validationTarget{
			ClusterQueue:       cqName,
			GPUClass:           gpuClass,
			NodeSelector:       opts.NodeSelector,
			PodTolerations:     opts.PodTolerations,
			TopologyRequest:    topologyRequest,
			GPUCount:           opts.GPUCount,
			GPUResourceName:    opts.GPUResourceName,
			RequestedResources: normalizeRequestedResources(opts.RequestedResources),
		}
		rfCache := map[string]cachedResourceFlavor{}
		if !topologyRequest {
			err = validateQueueTopologyIntent(ctx, r, cq, selectTarget, rfCache)
			if err != nil {
				candidates = append(candidates, QueueCandidate{
					QueueName:    name,
					ClusterQueue: cqName,
					Reason:       err.Error(),
				})
				continue
			}
		}
		allowedFlavors, err := gpuClassAllowedFlavors(ctx, r, cq, selectTarget, rfCache)
		if err != nil {
			candidates = append(candidates, QueueCandidate{QueueName: name, ClusterQueue: cqName, Reason: err.Error()})
			continue
		}
		flavor, gpuCap, ok := cq.BestGPUFlavor(allowedFlavors, opts.GPUResourceName)
		c := QueueCandidate{
			QueueName:      name,
			ClusterQueue:   cqName,
			ResourceFlavor: flavor,
			GPUMax:         gpuCap.Limit,
			Unbounded:      gpuCap.Unbounded,
		}
		if !ok {
			if gpuClass != "" && gpuClass != topology.GPUClassAny {
				c.Reason = fmt.Sprintf("no GPU quota flavor has %s=%q", topology.NodeLabelGPUClass, gpuClass)
			} else {
				c.Reason = "no matching GPU quota found"
			}
			candidates = append(candidates, c)
			continue
		}
		if opts.GPUCount > 0 && !gpuCap.CanAdmit(int64(opts.GPUCount)) {
			c.Reason = fmt.Sprintf("max %d GPU(s) < requested %d", gpuCap.Limit, opts.GPUCount)
			candidates = append(candidates, c)
			continue
		}
		c.Score = 100
		c.Reason = "fits requested GPU count"
		candidates = append(candidates, c)
	}
	fits := make([]QueueCandidate, 0, len(candidates))
	for _, c := range candidates {
		if c.Score > 0 {
			fits = append(fits, c)
		}
	}
	sort.SliceStable(fits, func(i, j int) bool {
		if fits[i].Score != fits[j].Score {
			return fits[i].Score > fits[j].Score
		}
		if fits[i].Unbounded != fits[j].Unbounded {
			return !fits[i].Unbounded
		}
		if fits[i].GPUMax != fits[j].GPUMax {
			return fits[i].GPUMax < fits[j].GPUMax
		}
		return fits[i].QueueName < fits[j].QueueName
	})
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Score != candidates[j].Score {
			return candidates[i].Score > candidates[j].Score
		}
		if candidates[i].Unbounded != candidates[j].Unbounded {
			return candidates[i].Unbounded
		}
		if candidates[i].GPUMax != candidates[j].GPUMax {
			return candidates[i].GPUMax > candidates[j].GPUMax
		}
		return candidates[i].QueueName < candidates[j].QueueName
	})
	if len(fits) == 0 {
		if gpuClass != "" && gpuClass != topology.GPUClassAny {
			return QueueCandidate{}, candidates, fmt.Errorf(
				"no visible LocalQueue in namespace %q provides gpu_class %q with enough quota for %d requested GPU(s)",
				ns, gpuClass, opts.GPUCount)
		}
		return QueueCandidate{}, candidates, fmt.Errorf("no visible LocalQueue in namespace %q can fit %d requested GPU(s)", ns, opts.GPUCount)
	}
	return fits[0], candidates, nil
}

func listLocalQueues(ctx context.Context, r RawRunner, namespace string) (kueueapi.LocalQueueList, error) {
	out, err := r.Raw(ctx, []string{"-n", namespace, "get", "localqueues.kueue.x-k8s.io", "-o", "json"}, nil)
	if err != nil {
		return kueueapi.LocalQueueList{}, err
	}
	var items kueueapi.LocalQueueList
	if err := json.Unmarshal([]byte(out), &items); err != nil {
		return kueueapi.LocalQueueList{}, fmt.Errorf("parse LocalQueues in namespace %s: %w", namespace, err)
	}
	return items, nil
}

func validateOptionalTopologyLabels(kind, name string, labels map[string]string, target validationTarget) error {
	for _, check := range []struct {
		key  string
		want string
	}{
		{topology.LabelTeam, target.Team},
		{topology.LabelLane, target.Lane},
		{topology.LabelGPUClass, target.GPUClass},
	} {
		if check.want == "" {
			continue
		}
		got := strings.TrimSpace(labels[check.key])
		if got == "" {
			continue
		}
		if got != check.want {
			return fmt.Errorf("%s %q label %s=%q conflicts with selected value %q; queue ownership labels must match the resolved preset/team/lane", kind, name, check.key, got, check.want)
		}
	}
	return nil
}

func validateResourceFlavor(rf kueueapi.ResourceFlavor, target validationTarget) error {
	if !resourceFlavorMatchesTargetGPUClass(rf, target) {
		got, hasLabel := rf.Spec.NodeLabels[topology.NodeLabelGPUClass]
		if hasLabel && strings.TrimSpace(got) != target.GPUClass && target.allowsFlexibleGPUClassLabel() {
			return fmt.Errorf(
				"ResourceFlavor %q has conflicting %s=%q for gpu_class %q; choose a matching ResourceFlavor or update its nodeLabels",
				rf.Metadata.Name, topology.NodeLabelGPUClass, strings.TrimSpace(got), target.GPUClass)
		}
		if target.allowsFlexibleGPUClassLabel() {
			return fmt.Errorf(
				"ResourceFlavor %q does not provide gpu_class %q for resource %q in ClusterQueue %q; choose a matching ResourceFlavor",
				rf.Metadata.Name, target.GPUClass, target.GPUResourceName, target.ClusterQueue)
		}
		return fmt.Errorf(
			"ResourceFlavor %q has %s=%q, but gpu_class %q requires an exact node-label match; ask the platform owner to label the ResourceFlavor and matching GPU nodes",
			rf.Metadata.Name, topology.NodeLabelGPUClass, strings.TrimSpace(got), target.GPUClass)
	}
	if target.TopologyName != "" {
		got := strings.TrimSpace(rf.Spec.TopologyName)
		if got != target.TopologyName {
			return fmt.Errorf("ResourceFlavor %q topologyName=%q, but the authoritative workload profile expects %q", target.ResourceFlavor, got, target.TopologyName)
		}
	}
	if target.GPUCount > 0 && !resourceFlavorMatchesTargetNodeSelector(rf, target) {
		return fmt.Errorf("ResourceFlavor %q node labels conflict with the rendered workload node selector", rf.Metadata.Name)
	}
	if target.GPUCount > 0 && !resourceFlavorMatchesPodTolerations(rf, target.PodTolerations) {
		return fmt.Errorf("ResourceFlavor %q node taints are not tolerated by the rendered GPU pods or the ResourceFlavor", rf.Metadata.Name)
	}
	return nil
}

func validateQueueTopologyIntent(
	ctx context.Context,
	r RawRunner,
	cq kueueapi.ClusterQueue,
	target validationTarget,
	rfCache map[string]cachedResourceFlavor,
) error {
	if target.GPUCount <= 0 ||
		target.GPUResourceName == "" ||
		target.TopologyRequest ||
		target.ResourceFlavor != "" {
		return nil
	}

	flavors := compatibleGPUFlavorNames(cq, target)
	if len(flavors) == 0 {
		return nil
	}
	var tasOnly []kueueapi.ResourceFlavor
	var unreadable []string
	for _, name := range flavors {
		rf, err := getResourceFlavorCached(ctx, r, name, rfCache)
		if err != nil {
			unreadable = append(unreadable, fmt.Sprintf("%s (%s)", name, err))
			continue
		}
		if !resourceFlavorMatchesTargetNodeSelector(rf, target) ||
			!resourceFlavorMatchesTargetGPUClass(rf, target) {
			continue
		}
		if !resourceFlavorMatchesPodTolerations(rf, target.PodTolerations) {
			continue
		}
		gpuGroupIdx := resourceGroupIndexForFlavor(cq, name, target.GPUResourceName)
		groupsOK, groupUnreadable := flavorCompatibleWithRequestedResourceGroups(ctx, r, cq, gpuGroupIdx, rf, target, rfCache)
		if !groupsOK {
			unreadable = append(unreadable, groupUnreadable...)
			continue
		}
		if strings.TrimSpace(rf.Spec.TopologyName) == "" {
			return nil
		}
		tasOnly = append(tasOnly, rf)
	}
	if len(unreadable) > 0 {
		return fmt.Errorf(
			"cannot determine whether GPU request without policy.topology is compatible with ClusterQueue %q because ResourceFlavor capabilities could not be read: %s; grant read access to ResourceFlavors or ask the platform owner to inspect the queue",
			target.ClusterQueue, strings.Join(unreadable, ", "))
	}
	if len(tasOnly) == 0 {
		return nil
	}
	names := make([]string, 0, len(tasOnly))
	for _, rf := range tasOnly {
		names = append(names, rf.Metadata.Name)
	}
	sort.Strings(names)
	return fmt.Errorf(
		"GPU request has no policy.topology, but compatible ResourceFlavors in ClusterQueue %q use TopologyAwareScheduling (%s); choose unconstrained, same-host, same-accelerator-domain, same-network-domain, or same-site",
		target.ClusterQueue, strings.Join(names, ", "))
}

func compatibleGPUFlavorNames(cq kueueapi.ClusterQueue, target validationTarget) []string {
	seen := map[string]struct{}{}
	var names []string
	for _, group := range cq.Spec.ResourceGroups {
		if target.GPUResourceName != "" && !group.CoversResource(target.GPUResourceName) {
			continue
		}
		for _, flavor := range group.Flavors {
			if _, ok := seen[flavor.Name]; ok {
				continue
			}
			capacity, ok := cq.GPUCapacity(flavor.Name, target.GPUResourceName)
			if !ok || !capacity.CanAdmit(int64(target.GPUCount)) {
				continue
			}
			seen[flavor.Name] = struct{}{}
			names = append(names, flavor.Name)
		}
	}
	sort.Strings(names)
	return names
}

func resourceGroupIndexForFlavor(cq kueueapi.ClusterQueue, flavorName, gpuResourceName string) int {
	for idx, rg := range cq.Spec.ResourceGroups {
		if gpuResourceName != "" && !rg.CoversResource(gpuResourceName) {
			continue
		}
		for _, f := range rg.Flavors {
			if f.Name == flavorName {
				return idx
			}
		}
	}
	return -1
}

func effectivePodNodeSelector(target validationTarget) map[string]string {
	selector := make(map[string]string, len(target.NodeSelector)+1)
	for key, value := range target.NodeSelector {
		selector[key] = value
	}
	if target.GPUClass != "" && target.GPUClass != topology.GPUClassAny {
		if _, exists := selector[topology.NodeLabelGPUClass]; !exists {
			selector[topology.NodeLabelGPUClass] = target.GPUClass
		}
	}
	return selector
}

func nodeLabelsCompatible(a, b map[string]string) bool {
	for key, va := range a {
		if vb, exists := b[key]; exists && va != vb {
			return false
		}
	}
	return true
}

func requestedResourcesInGroup(rg kueueapi.ClusterQueueResourceGroup, requested []string) []string {
	var matched []string
	for _, resName := range requested {
		if rg.CoversResource(resName) {
			matched = append(matched, resName)
		}
	}
	return matched
}

func flavorCoversAllResources(cq kueueapi.ClusterQueue, rg kueueapi.ClusterQueueResourceGroup, f kueueapi.ClusterQueueFlavorQuota, resources []string) bool {
	for _, resName := range resources {
		if !cq.FlavorCoversResource(rg, f, resName) {
			return false
		}
	}
	return true
}

func flavorCompatibleWithRequestedResourceGroups(
	ctx context.Context,
	r RawRunner,
	cq kueueapi.ClusterQueue,
	gpuGroupIdx int,
	gpuRF kueueapi.ResourceFlavor,
	target validationTarget,
	rfCache map[string]cachedResourceFlavor,
) (bool, []string) {
	if len(target.RequestedResources) == 0 {
		return true, nil
	}
	podSelector := effectivePodNodeSelector(target)
	for idx, rg := range cq.Spec.ResourceGroups {
		needed := requestedResourcesInGroup(rg, target.RequestedResources)
		if len(needed) == 0 {
			continue
		}
		if idx == gpuGroupIdx {
			for _, f := range rg.Flavors {
				if f.Name == gpuRF.Metadata.Name {
					if !flavorCoversAllResources(cq, rg, f, needed) {
						return false, nil
					}
					break
				}
			}
			continue
		}
		matched := false
		var groupUnreadable []string
		for _, f := range rg.Flavors {
			if !flavorCoversAllResources(cq, rg, f, needed) {
				continue
			}
			otherRF, err := getResourceFlavorCached(ctx, r, f.Name, rfCache)
			if err != nil {
				groupUnreadable = append(groupUnreadable, fmt.Sprintf("%s (%s)", f.Name, err))
				continue
			}
			if !nodeLabelsCompatible(otherRF.Spec.NodeLabels, podSelector) ||
				!nodeLabelsCompatible(otherRF.Spec.NodeLabels, gpuRF.Spec.NodeLabels) ||
				!resourceFlavorMatchesPodTolerations(otherRF, target.PodTolerations) {
				continue
			}
			matched = true
			break
		}
		if !matched {
			return false, groupUnreadable
		}
	}
	return true, nil
}

func resourceFlavorMatchesTargetGPUClass(rf kueueapi.ResourceFlavor, target validationTarget) bool {
	class := topology.NormalizeGPUClass(strings.TrimSpace(target.GPUClass))
	if class == "" || class == topology.GPUClassAny {
		return true
	}
	if target.ExecutionTarget == profile.ExecutionTargetMultiKueue {
		return resourceFlavorMatchesGPUClass(rf, class, true)
	}
	if target.gpuClassLookup.published {
		if !target.gpuClassLookup.flavorAllowsGPUClass(rf.Metadata.Name, class) {
			return false
		}
		return resourceFlavorMatchesGPUClass(rf, class, true)
	}
	return resourceFlavorMatchesGPUClass(rf, class, false)
}

func resourceFlavorMatchesTargetNodeSelector(rf kueueapi.ResourceFlavor, target validationTarget) bool {
	selected := strings.TrimSpace(target.NodeSelector[topology.NodeLabelGPUClass])
	allowUnlabeled := selected != "" && target.allowUnlabeledGPUClass(rf.Metadata.Name, selected)
	return resourceFlavorMatchesNodeSelector(rf, target.NodeSelector, allowUnlabeled)
}

func resourceFlavorMatchesGPUClass(rf kueueapi.ResourceFlavor, gpuClass string, allowUnlabeled bool) bool {
	class := topology.NormalizeGPUClass(strings.TrimSpace(gpuClass))
	if class == "" || class == topology.GPUClassAny {
		return true
	}
	got, hasLabel := rf.Spec.NodeLabels[topology.NodeLabelGPUClass]
	if allowUnlabeled && !hasLabel {
		return true
	}
	return strings.TrimSpace(got) == class
}

func resourceFlavorMatchesNodeSelector(rf kueueapi.ResourceFlavor, selector map[string]string, allowUnlabeledGPUClass bool) bool {
	if selected := strings.TrimSpace(selector[topology.NodeLabelGPUClass]); selected != "" && !allowUnlabeledGPUClass {
		if strings.TrimSpace(rf.Spec.NodeLabels[topology.NodeLabelGPUClass]) != selected {
			return false
		}
	}
	for key, flavorValue := range rf.Spec.NodeLabels {
		if selectedValue, ok := selector[key]; ok && selectedValue != flavorValue {
			return false
		}
	}
	return true
}

func resourceFlavorMatchesPodTolerations(rf kueueapi.ResourceFlavor, podTolerations [][]kueueapi.Toleration) bool {
	if len(rf.Spec.NodeTaints) == 0 {
		return true
	}
	if len(podTolerations) == 0 {
		podTolerations = [][]kueueapi.Toleration{nil}
	}
	for _, tolerations := range podTolerations {
		for _, taint := range rf.Spec.NodeTaints {
			if taint.Effect != "NoSchedule" && taint.Effect != "NoExecute" {
				continue
			}
			if !podToleratesTaint(tolerations, taint) && !podToleratesTaint(rf.Spec.Tolerations, taint) {
				return false
			}
		}
	}
	return true
}

func podToleratesTaint(tolerations []kueueapi.Toleration, taint kueueapi.Taint) bool {
	for _, toleration := range tolerations {
		if toleration.Effect != "" && toleration.Effect != taint.Effect {
			continue
		}
		switch toleration.Operator {
		case "Exists":
			if toleration.Key == "" || toleration.Key == taint.Key {
				return true
			}
		case "", "Equal":
			if toleration.Key == taint.Key && toleration.Value == taint.Value {
				return true
			}
		case "Lt", "Gt":
			if toleration.Key != taint.Key {
				continue
			}
			tolerationValue, tolerationErr := strconv.ParseInt(toleration.Value, 10, 64)
			taintValue, taintErr := strconv.ParseInt(taint.Value, 10, 64)
			if tolerationErr != nil || taintErr != nil {
				continue
			}
			if toleration.Operator == "Lt" && taintValue < tolerationValue ||
				toleration.Operator == "Gt" && taintValue > tolerationValue {
				return true
			}
		}
	}
	return false
}

func validateResourceFlavorTopologyIntent(rf kueueapi.ResourceFlavor, target validationTarget) error {
	if target.GPUCount <= 0 || target.GPUResourceName == "" {
		return nil
	}
	hasTopology := strings.TrimSpace(rf.Spec.TopologyName) != ""
	if target.TopologyRequest {
		if hasTopology {
			return nil
		}
		return fmt.Errorf(
			"GPU request sets policy.topology, but ResourceFlavor %q in ClusterQueue %q does not support TopologyAwareScheduling; choose a topology-capable queue or ask the platform owner to set spec.topologyName",
			rf.Metadata.Name, target.ClusterQueue)
	}
	if !hasTopology {
		return nil
	}
	return fmt.Errorf(
		"GPU request has no policy.topology, but ResourceFlavor %q in ClusterQueue %q uses TopologyAwareScheduling; choose unconstrained, same-host, same-accelerator-domain, same-network-domain, or same-site",
		rf.Metadata.Name, target.ClusterQueue)
}

func missingLocalQueueError(target validationTarget, detail string) error {
	return fmt.Errorf("LocalQueue %q in namespace %q was not found (%s); choose a different --queue or ask the platform owner to inspect and repair that LocalQueue on the workspace cluster", target.QueueName, target.Namespace, detail)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
