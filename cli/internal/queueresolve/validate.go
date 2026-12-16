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

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/Azure/taugrid/core/kueueapi"
	"github.com/Azure/taugrid/core/topology"
)

type RawRunner interface {
	Raw(context.Context, []string, []byte) (string, error)
}

type CPUPodSet struct {
	Requests        map[string]resource.Quantity
	NodeSelector    map[string]string
	Tolerations     []kueueapi.Toleration
	TopologyRequest bool
}

type ValidationOptions struct {
	Namespace               string
	QueueName               string
	Team                    string
	Lane                    string
	GPUClass                string
	ClusterQueue            string
	ResourceFlavor          string
	TopologyName            string
	CatalogTopologyContract bool
	TopologyRequest         bool
	NodeSelector            map[string]string
	PodTolerations          [][]kueueapi.Toleration
	GPUCount                int
	CPURequest              bool
	CPURequestQuantity      resource.Quantity
	CPUPodSets              []CPUPodSet
	GPUResourceName         string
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
	ClusterQueue            string
	ResourceFlavor          string
	TopologyName            string
	CatalogTopologyContract bool
	TopologyRequest         bool
	NodeSelector            map[string]string
	PodTolerations          [][]kueueapi.Toleration
	GPUCount                int
	CPURequest              bool
	CPURequestQuantity      resource.Quantity
	CPUPodSets              []CPUPodSet
	GPUResourceName         string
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
	if err := validateCPUQueueTopologyIntent(ctx, r, cq, target); err != nil {
		return report, err
	}

	policyTopologyContract := target.CatalogTopologyContract
	if policyTopologyContract {
		capabilityFlavor, _, err := findCatalogTopologyFlavor(ctx, r, cq, target)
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
		if err := validateQueueTopologyIntent(ctx, r, cq, target); err != nil {
			return report, err
		}
		allowedFlavors, err := gpuClassAllowedFlavors(
			ctx, r, cq, target.GPUClass, target.GPUResourceName, target.NodeSelector, target.PodTolerations, target.TopologyRequest)
		if err != nil {
			return report, err
		}
		flavor, _, ok := cq.BestGPUFlavorFor(allowedFlavors, target.GPUResourceName)
		if !ok {
			if target.GPUClass == "" || target.GPUClass == topology.GPUClassAny {
				return report, fmt.Errorf(
					"ClusterQueue %q has no GPU quota flavor for resource %q compatible with the rendered pod selectors, tolerations, and topology requirements; choose another queue or ask the platform owner to repair its ResourceFlavors",
					target.ClusterQueue, target.GPUResourceName)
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
			rf, err := getResourceFlavor(ctx, r, target.ResourceFlavor)
			if err != nil {
				return report, fmt.Errorf("required ResourceFlavor %q was not found (%s); ask the platform owner to inspect and repair that ResourceFlavor on the workspace cluster", target.ResourceFlavor, err)
			}
			if err := validateResourceFlavor(rf, target); err != nil {
				return report, err
			}
			if err := validateResourceFlavorTopologyIntent(rf, target); err != nil {
				return report, err
			}
			report.TopologyName = strings.TrimSpace(rf.Spec.TopologyName)
		}
	}
	maxGPU, maxOK := cq.MaxGPUCapacity(target.ResourceFlavor, target.GPUResourceName)
	if maxOK {
		report.GPUMax = maxGPU
	}
	if target.GPUCount > 0 && target.GPUResourceName != "" && !maxOK {
		return report, fmt.Errorf("LocalQueue %q in namespace %q points to ClusterQueue %q, but that queue has no quota for GPU resource %q; choose a queue that matches the workload GPU resource mode", target.QueueName, target.Namespace, target.ClusterQueue, target.GPUResourceName)
	}
	if target.GPUCount > 0 && maxOK && int64(target.GPUCount) > maxGPU {
		return report, fmt.Errorf("LocalQueue %q in namespace %q points to ClusterQueue %q, but that queue can admit at most %d NVIDIA GPU(s) for this flavor and the workload requests %d; choose a queue with enough GPU quota or use policy.queue: auto", target.QueueName, target.Namespace, target.ClusterQueue, maxGPU, target.GPUCount)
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

func findCatalogTopologyFlavor(ctx context.Context, r RawRunner, cq kueueapi.ClusterQueue, target validationTarget) (string, []kueueapi.ResourceFlavor, error) {
	var fittingTopology []kueueapi.ResourceFlavor
	var assignable []kueueapi.ResourceFlavor
	fallback := ""
	var fallbackCapacity int64
	seen := map[string]bool{}
	var unreadable []string
	for _, group := range cq.Spec.ResourceGroups {
		for _, flavor := range group.Flavors {
			if seen[flavor.Name] {
				continue
			}
			seen[flavor.Name] = true
			capacity, ok := cq.MaxGPUCapacity(flavor.Name, target.GPUResourceName)
			if !ok || capacity <= 0 {
				continue
			}
			rf, err := getResourceFlavor(ctx, r, flavor.Name)
			if err != nil {
				unreadable = append(unreadable, fmt.Sprintf("%s (%s)", flavor.Name, err))
				continue
			}
			if !resourceFlavorMatchesNodeSelector(rf, target.NodeSelector) ||
				!resourceFlavorMatchesPodTolerations(rf, target.PodTolerations) {
				continue
			}
			if target.GPUClass != "" && target.GPUClass != topology.GPUClassAny &&
				strings.TrimSpace(rf.Spec.NodeLabels[topology.NodeLabelGPUClass]) != target.GPUClass {
				continue
			}
			if int64(target.GPUCount) <= capacity {
				assignable = append(assignable, rf)
				if strings.TrimSpace(rf.Spec.TopologyName) == target.TopologyName {
					fittingTopology = append(fittingTopology, rf)
				}
				continue
			}
			if strings.TrimSpace(rf.Spec.TopologyName) == target.TopologyName &&
				(fallback == "" || capacity > fallbackCapacity || capacity == fallbackCapacity && flavor.Name < fallback) {
				fallback = flavor.Name
				fallbackCapacity = capacity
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
		ClusterQueue:            strings.TrimSpace(o.ClusterQueue),
		ResourceFlavor:          strings.TrimSpace(o.ResourceFlavor),
		TopologyName:            strings.TrimSpace(o.TopologyName),
		CatalogTopologyContract: o.CatalogTopologyContract,
		TopologyRequest:         o.TopologyRequest,
		NodeSelector:            o.NodeSelector,
		PodTolerations:          o.PodTolerations,
		GPUCount:                o.GPUCount,
		CPURequest:              o.CPURequest || o.CPURequestQuantity.Sign() > 0 || len(o.CPUPodSets) > 0,
		CPURequestQuantity:      o.CPURequestQuantity.DeepCopy(),
		CPUPodSets:              cloneCPUPodSets(o.CPUPodSets),
		GPUResourceName:         strings.TrimSpace(o.GPUResourceName),
	}
	if target.Namespace == "" {
		target.Namespace = topology.DefaultLocalQueueNamespace
	}
	return target
}

func cloneCPUPodSets(src []CPUPodSet) []CPUPodSet {
	if len(src) == 0 {
		return nil
	}
	out := make([]CPUPodSet, 0, len(src))
	for _, ps := range src {
		var reqs map[string]resource.Quantity
		if len(ps.Requests) > 0 {
			reqs = make(map[string]resource.Quantity, len(ps.Requests))
			for k, v := range ps.Requests {
				reqs[k] = v.DeepCopy()
			}
		}
		var sel map[string]string
		if len(ps.NodeSelector) > 0 {
			sel = make(map[string]string, len(ps.NodeSelector))
			for k, v := range ps.NodeSelector {
				sel[k] = v
			}
		}
		var tols []kueueapi.Toleration
		if len(ps.Tolerations) > 0 {
			tols = append([]kueueapi.Toleration(nil), ps.Tolerations...)
		}
		out = append(out, CPUPodSet{
			Requests:        reqs,
			NodeSelector:    sel,
			Tolerations:     tols,
			TopologyRequest: ps.TopologyRequest,
		})
	}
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

func gpuClassAllowedFlavors(
	ctx context.Context,
	r RawRunner,
	cq kueueapi.ClusterQueue,
	gpuClass, resourceName string,
	nodeSelector map[string]string,
	podTolerations [][]kueueapi.Toleration,
	topologyRequest bool,
) (map[string]bool, error) {
	class := topology.NormalizeGPUClass(strings.TrimSpace(gpuClass))
	allowed := map[string]bool{}
	seen := map[string]bool{}
	var unreadable []string
	for _, rg := range cq.Spec.ResourceGroups {
		for _, f := range rg.Flavors {
			if seen[f.Name] {
				continue
			}
			seen[f.Name] = true
			if cap, ok := cq.MaxGPUCapacity(f.Name, resourceName); !ok || cap <= 0 {
				continue
			}
			rf, err := getResourceFlavor(ctx, r, f.Name)
			if err != nil {
				unreadable = append(unreadable, f.Name)
				continue
			}
			classMatches := class == "" || class == topology.GPUClassAny ||
				strings.TrimSpace(rf.Spec.NodeLabels[topology.NodeLabelGPUClass]) == class
			hasTopology := strings.TrimSpace(rf.Spec.TopologyName) != ""
			topologyMatches := hasTopology == topologyRequest
			if classMatches && topologyMatches &&
				resourceFlavorMatchesNodeSelector(rf, nodeSelector) &&
				resourceFlavorMatchesPodTolerations(rf, podTolerations) {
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
	Namespace       string
	GPUCount        int
	GPUClass        string
	NodeSelector    map[string]string
	PodTolerations  [][]kueueapi.Toleration
	TopologyRequest bool
	GPUResourceName string
}

type QueueCandidate struct {
	QueueName      string
	ClusterQueue   string
	ResourceFlavor string
	GPUMax         int64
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
		if !topologyRequest {
			err = validateQueueTopologyIntent(ctx, r, cq, validationTarget{
				ClusterQueue:    cqName,
				GPUClass:        gpuClass,
				NodeSelector:    opts.NodeSelector,
				PodTolerations:  opts.PodTolerations,
				GPUCount:        opts.GPUCount,
				GPUResourceName: opts.GPUResourceName,
			})
			if err != nil {
				candidates = append(candidates, QueueCandidate{
					QueueName:    name,
					ClusterQueue: cqName,
					Reason:       err.Error(),
				})
				continue
			}
		}
		allowedFlavors, err := gpuClassAllowedFlavors(
			ctx, r, cq, gpuClass, opts.GPUResourceName, opts.NodeSelector, opts.PodTolerations, topologyRequest)
		if err != nil {
			candidates = append(candidates, QueueCandidate{QueueName: name, ClusterQueue: cqName, Reason: err.Error()})
			continue
		}
		flavor, maxGPU, ok := cq.BestGPUFlavorFor(allowedFlavors, opts.GPUResourceName)
		c := QueueCandidate{
			QueueName:      name,
			ClusterQueue:   cqName,
			ResourceFlavor: flavor,
			GPUMax:         maxGPU,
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
		if opts.GPUCount > 0 && int64(opts.GPUCount) > maxGPU {
			c.Reason = fmt.Sprintf("max %d GPU(s) < requested %d", maxGPU, opts.GPUCount)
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
		if fits[i].GPUMax != fits[j].GPUMax {
			return fits[i].GPUMax < fits[j].GPUMax
		}
		return fits[i].QueueName < fits[j].QueueName
	})
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Score != candidates[j].Score {
			return candidates[i].Score > candidates[j].Score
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
	if target.GPUClass != "" && target.GPUClass != topology.GPUClassAny {
		got := strings.TrimSpace(rf.Spec.NodeLabels[topology.NodeLabelGPUClass])
		if got != target.GPUClass {
			return fmt.Errorf(
				"ResourceFlavor %q has %s=%q, but gpu_class %q requires an exact node-label match; ask the platform owner to label the ResourceFlavor and matching GPU nodes",
				rf.Metadata.Name, topology.NodeLabelGPUClass, got, target.GPUClass)
		}
	}
	if target.TopologyName != "" {
		got := strings.TrimSpace(rf.Spec.TopologyName)
		if got != target.TopologyName {
			return fmt.Errorf("ResourceFlavor %q topologyName=%q, but the authoritative workload profile expects %q", target.ResourceFlavor, got, target.TopologyName)
		}
	}
	if target.GPUCount > 0 && !resourceFlavorMatchesNodeSelector(rf, target.NodeSelector) {
		return fmt.Errorf("ResourceFlavor %q node labels conflict with the rendered workload node selector", rf.Metadata.Name)
	}
	if target.GPUCount > 0 && !resourceFlavorMatchesPodTolerations(rf, target.PodTolerations) {
		return fmt.Errorf("ResourceFlavor %q node taints are not tolerated by the rendered GPU pods or the ResourceFlavor", rf.Metadata.Name)
	}
	return nil
}

func validateQueueTopologyIntent(ctx context.Context, r RawRunner, cq kueueapi.ClusterQueue, target validationTarget) error {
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
		rf, err := getResourceFlavor(ctx, r, name)
		if err != nil {
			unreadable = append(unreadable, fmt.Sprintf("%s (%s)", name, err))
			continue
		}
		if !resourceFlavorMatchesNodeSelector(rf, target.NodeSelector) {
			continue
		}
		if !resourceFlavorMatchesPodTolerations(rf, target.PodTolerations) {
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

type cpuPodSetCheck struct {
	requests        map[string]resource.Quantity
	nodeSelector    map[string]string
	podTolerations  [][]kueueapi.Toleration
	topologyRequest bool
}

type cpuResourceQuota struct {
	nominalQuota   kueueapi.Quantity
	borrowingLimit kueueapi.Quantity
}

type cpuFlavorQuota struct {
	name      string
	resources map[string]cpuResourceQuota
}

type readableCPUFlavor struct {
	quota cpuFlavorQuota
	rf    kueueapi.ResourceFlavor
}

type savedQuantity struct {
	qty     resource.Quantity
	existed bool
}

func (t validationTarget) resolvedCPUPodSets() []cpuPodSetCheck {
	if len(t.CPUPodSets) > 0 {
		out := make([]cpuPodSetCheck, 0, len(t.CPUPodSets))
		for _, ps := range t.CPUPodSets {
			if len(ps.Requests) == 0 {
				continue
			}
			out = append(out, cpuPodSetCheck{
				requests:        ps.Requests,
				nodeSelector:    ps.NodeSelector,
				podTolerations:  [][]kueueapi.Toleration{ps.Tolerations},
				topologyRequest: ps.TopologyRequest,
			})
		}
		return out
	}
	if !t.CPURequest && t.CPURequestQuantity.Sign() <= 0 {
		return nil
	}
	return []cpuPodSetCheck{{
		requests:        map[string]resource.Quantity{"cpu": t.CPURequestQuantity.DeepCopy()},
		nodeSelector:    t.NodeSelector,
		podTolerations:  t.PodTolerations,
		topologyRequest: t.TopologyRequest,
	}}
}

func validateCPUQueueTopologyIntent(ctx context.Context, r RawRunner, cq kueueapi.ClusterQueue, target validationTarget) error {
	if target.GPUCount > 0 || !target.TopologyRequest {
		return nil
	}
	podSets := target.resolvedCPUPodSets()
	if len(podSets) == 0 {
		return nil
	}
	hasAnyTopologyPodSet := false
	for _, ps := range podSets {
		if ps.topologyRequest {
			hasAnyTopologyPodSet = true
			break
		}
	}
	if !hasAnyTopologyPodSet {
		return nil
	}

	inCohort := cq.Cohort() != ""
	rfCache := map[string]kueueapi.ResourceFlavor{}
	rfErrCache := map[string]error{}
	readFlavor := func(name string) (kueueapi.ResourceFlavor, error) {
		if rf, ok := rfCache[name]; ok {
			return rf, nil
		}
		if err, ok := rfErrCache[name]; ok {
			return kueueapi.ResourceFlavor{}, err
		}
		rf, err := getResourceFlavor(ctx, r, name)
		if err != nil {
			rfErrCache[name] = err
			return kueueapi.ResourceFlavor{}, err
		}
		rfCache[name] = rf
		return rf, nil
	}

	matchedAnyGroup := false
	for _, group := range cq.Spec.ResourceGroups {
		metered := map[string]struct{}{}
		flavorByName := map[string]cpuFlavorQuota{}
		for _, flavor := range group.Flavors {
			for _, res := range flavor.Resources {
				metered[res.Name] = struct{}{}
			}
			if target.ResourceFlavor != "" && flavor.Name != target.ResourceFlavor {
				continue
			}
			if _, seen := flavorByName[flavor.Name]; seen {
				continue
			}
			resMap := make(map[string]cpuResourceQuota, len(flavor.Resources))
			for _, res := range flavor.Resources {
				resMap[res.Name] = cpuResourceQuota{
					nominalQuota:   res.NominalQuota,
					borrowingLimit: res.BorrowingLimit,
				}
			}
			flavorByName[flavor.Name] = cpuFlavorQuota{
				name:      flavor.Name,
				resources: resMap,
			}
		}
		if len(metered) == 0 {
			continue
		}

		var activePodSets []cpuPodSetCheck
		hasTopologyPodSet := false
		for _, ps := range podSets {
			if !podSetOverlapsMetered(ps.requests, metered) {
				continue
			}
			activePodSets = append(activePodSets, ps)
			if ps.topologyRequest {
				hasTopologyPodSet = true
			}
		}
		if !hasTopologyPodSet {
			continue
		}
		matchedAnyGroup = true

		if target.ResourceFlavor != "" && len(flavorByName) == 0 {
			if err := validatePinnedCPUFlavor(target.ClusterQueue, target.ResourceFlavor, activePodSets, readFlavor); err != nil {
				return err
			}
			continue
		}

		groupFlavors := make([]cpuFlavorQuota, 0, len(flavorByName))
		for _, fl := range flavorByName {
			groupFlavors = append(groupFlavors, fl)
		}
		sort.Slice(groupFlavors, func(i, j int) bool {
			return groupFlavors[i].name < groupFlavors[j].name
		})

		if err := validateCPUResourceGroup(inCohort, target.ClusterQueue, metered, activePodSets, groupFlavors, readFlavor); err != nil {
			return err
		}
	}

	if !matchedAnyGroup && target.ResourceFlavor != "" {
		return validatePinnedCPUFlavor(target.ClusterQueue, target.ResourceFlavor, podSets, readFlavor)
	}
	return nil
}

func validatePinnedCPUFlavor(
	clusterQueue, flavorName string,
	podSets []cpuPodSetCheck,
	readFlavor func(string) (kueueapi.ResourceFlavor, error),
) error {
	rf, err := readFlavor(flavorName)
	if err != nil {
		return fmt.Errorf(
			"cannot verify CPU policy.topology compatibility with ClusterQueue %q because ResourceFlavor capabilities could not be read: %s (%s); grant read access to ResourceFlavors or ask the platform owner to inspect the queue",
			clusterQueue,
			flavorName,
			err,
		)
	}
	for _, ps := range podSets {
		if !resourceFlavorMatchesNodeSelector(rf, ps.nodeSelector) ||
			!resourceFlavorMatchesPodTolerations(rf, ps.podTolerations) {
			return fmt.Errorf(
				"CPU workload sets policy.topology, but compatible CPU ResourceFlavors in ClusterQueue %q do not support TopologyAwareScheduling; use a topology-capable CPU flavor or omit independent/unconstrained topology for this queue",
				clusterQueue,
			)
		}
		if ps.topologyRequest && strings.TrimSpace(rf.Spec.TopologyName) == "" {
			return fmt.Errorf(
				"CPU workload sets policy.topology, but compatible CPU ResourceFlavors in ClusterQueue %q do not support TopologyAwareScheduling; use a topology-capable CPU flavor or omit independent/unconstrained topology for this queue",
				clusterQueue,
			)
		}
	}
	return nil
}

func validateCPUResourceGroup(
	inCohort bool,
	clusterQueue string,
	metered map[string]struct{},
	activePodSets []cpuPodSetCheck,
	groupFlavors []cpuFlavorQuota,
	readFlavor func(string) (kueueapi.ResourceFlavor, error),
) error {
	var candidates []cpuFlavorQuota
	podSetHasCandidate := make([]bool, len(activePodSets))
	for _, fl := range groupFlavors {
		fitsAny := false
		for i, ps := range activePodSets {
			if flavorFitsSinglePodSet(inCohort, fl, metered, ps.requests) {
				podSetHasCandidate[i] = true
				fitsAny = true
			}
		}
		if fitsAny {
			candidates = append(candidates, fl)
		}
	}
	for _, ok := range podSetHasCandidate {
		if !ok {
			return fmt.Errorf(
				"CPU workload sets policy.topology, but no ResourceFlavor in ClusterQueue %q has enough capacity to support TopologyAwareScheduling; use a topology-capable flavor with sufficient quota or omit independent/unconstrained topology for this queue",
				clusterQueue,
			)
		}
	}

	var readable []readableCPUFlavor
	var unreadable []string
	for _, fl := range candidates {
		rf, err := readFlavor(fl.name)
		if err != nil {
			unreadable = append(unreadable, fmt.Sprintf("%s (%s)", fl.name, err))
			continue
		}
		readable = append(readable, readableCPUFlavor{quota: fl, rf: rf})
		if canAssignCPUPodSets(inCohort, activePodSets, metered, readable) {
			return nil
		}
	}
	if len(unreadable) > 0 {
		return fmt.Errorf(
			"cannot verify CPU policy.topology compatibility with ClusterQueue %q because ResourceFlavor capabilities could not be read: %s; grant read access to ResourceFlavors or ask the platform owner to inspect the queue",
			clusterQueue,
			strings.Join(unreadable, ", "),
		)
	}
	if allTopologyPodSetsHaveCompatibleTASFlavor(inCohort, activePodSets, metered, readable) {
		return fmt.Errorf(
			"CPU workload sets policy.topology, but no ResourceFlavor in ClusterQueue %q has enough capacity to support TopologyAwareScheduling; use a topology-capable flavor with sufficient quota or omit independent/unconstrained topology for this queue",
			clusterQueue,
		)
	}
	return fmt.Errorf(
		"CPU workload sets policy.topology, but compatible CPU ResourceFlavors in ClusterQueue %q do not support TopologyAwareScheduling; use a topology-capable CPU flavor or omit independent/unconstrained topology for this queue",
		clusterQueue,
	)
}

func podSetOverlapsMetered(requests map[string]resource.Quantity, metered map[string]struct{}) bool {
	for resName := range requests {
		if _, ok := metered[resName]; ok {
			return true
		}
	}
	return false
}

func flavorFitsSinglePodSet(inCohort bool, fl cpuFlavorQuota, metered map[string]struct{}, requests map[string]resource.Quantity) bool {
	for resName, reqQty := range requests {
		if _, ok := metered[resName]; !ok {
			continue
		}
		res, ok := fl.resources[resName]
		if !ok {
			return false
		}
		if !flavorResourceFitsRequest(inCohort, res.nominalQuota, res.borrowingLimit, reqQty) {
			return false
		}
	}
	return true
}

func flavorEligibleForCPUPodSet(inCohort bool, fl readableCPUFlavor, metered map[string]struct{}, ps cpuPodSetCheck) bool {
	if ps.topologyRequest && strings.TrimSpace(fl.rf.Spec.TopologyName) == "" {
		return false
	}
	if !resourceFlavorMatchesNodeSelector(fl.rf, ps.nodeSelector) {
		return false
	}
	if !resourceFlavorMatchesPodTolerations(fl.rf, ps.podTolerations) {
		return false
	}
	return flavorFitsSinglePodSet(inCohort, fl.quota, metered, ps.requests)
}

func allTopologyPodSetsHaveCompatibleTASFlavor(
	inCohort bool,
	podSets []cpuPodSetCheck,
	metered map[string]struct{},
	flavors []readableCPUFlavor,
) bool {
	for _, ps := range podSets {
		if !ps.topologyRequest {
			continue
		}
		found := false
		for _, fl := range flavors {
			if flavorEligibleForCPUPodSet(inCohort, fl, metered, ps) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func canAssignCPUPodSets(
	inCohort bool,
	podSets []cpuPodSetCheck,
	metered map[string]struct{},
	flavors []readableCPUFlavor,
) bool {
	if len(podSets) == 0 {
		return true
	}
	eligible := make([][]int, len(podSets))
	for i, ps := range podSets {
		for j, fl := range flavors {
			if flavorEligibleForCPUPodSet(inCohort, fl, metered, ps) {
				eligible[i] = append(eligible[i], j)
			}
		}
		if len(eligible[i]) == 0 {
			return false
		}
	}
	order := make([]int, len(podSets))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool {
		return len(eligible[order[a]]) < len(eligible[order[b]])
	})

	used := make([]map[string]resource.Quantity, len(flavors))
	for i := range used {
		used[i] = map[string]resource.Quantity{}
	}

	var backtrack func(step int) bool
	backtrack = func(step int) bool {
		if step == len(order) {
			return true
		}
		ps := podSets[order[step]]
		for _, flavorIdx := range eligible[order[step]] {
			fl := flavors[flavorIdx]
			if !canAddPodSetToFlavor(inCohort, fl.quota, metered, used[flavorIdx], ps.requests) {
				continue
			}
			prev := applyPodSetDemand(used[flavorIdx], metered, ps.requests)
			if backtrack(step + 1) {
				return true
			}
			restorePodSetDemand(used[flavorIdx], prev)
		}
		return false
	}
	return backtrack(0)
}

func canAddPodSetToFlavor(
	inCohort bool,
	quota cpuFlavorQuota,
	metered map[string]struct{},
	current map[string]resource.Quantity,
	requests map[string]resource.Quantity,
) bool {
	for resName, reqQty := range requests {
		if _, ok := metered[resName]; !ok {
			continue
		}
		res, ok := quota.resources[resName]
		if !ok {
			return false
		}
		total := current[resName].DeepCopy()
		total.Add(reqQty)
		if !flavorResourceFitsRequest(inCohort, res.nominalQuota, res.borrowingLimit, total) {
			return false
		}
	}
	return true
}

func applyPodSetDemand(used map[string]resource.Quantity, metered map[string]struct{}, requests map[string]resource.Quantity) map[string]savedQuantity {
	prev := make(map[string]savedQuantity, len(requests))
	for resName, reqQty := range requests {
		if _, ok := metered[resName]; !ok {
			continue
		}
		cur, existed := used[resName]
		prev[resName] = savedQuantity{qty: cur.DeepCopy(), existed: existed}
		if existed {
			cur.Add(reqQty)
			used[resName] = cur
		} else {
			used[resName] = reqQty.DeepCopy()
		}
	}
	return prev
}

func restorePodSetDemand(used map[string]resource.Quantity, prev map[string]savedQuantity) {
	for resName, saved := range prev {
		if saved.existed {
			used[resName] = saved.qty
		} else {
			delete(used, resName)
		}
	}
}

func flavorResourceFitsRequest(inCohort bool, nominalQuota, borrowingLimit kueueapi.Quantity, requested resource.Quantity) bool {
	if inCohort && !borrowingLimit.IsSet() {
		return true
	}
	ceiling, _ := nominalQuota.Parse()
	if borrowing, ok := borrowingLimit.Parse(); ok {
		ceiling.Add(borrowing)
	}
	if ceiling.Sign() <= 0 {
		return false
	}
	if requested.Sign() > 0 && ceiling.Cmp(requested) < 0 {
		return false
	}
	return true
}

func compatibleGPUFlavorNames(cq kueueapi.ClusterQueue, target validationTarget) []string {
	seen := map[string]struct{}{}
	var names []string
	for _, group := range cq.Spec.ResourceGroups {
		for _, flavor := range group.Flavors {
			if _, ok := seen[flavor.Name]; ok {
				continue
			}
			capacity, ok := cq.MaxGPUCapacity(flavor.Name, target.GPUResourceName)
			if !ok || capacity < int64(target.GPUCount) {
				continue
			}
			seen[flavor.Name] = struct{}{}
			names = append(names, flavor.Name)
		}
	}
	sort.Strings(names)
	return names
}

func resourceFlavorMatchesNodeSelector(rf kueueapi.ResourceFlavor, selector map[string]string) bool {
	if selected := strings.TrimSpace(selector[topology.NodeLabelGPUClass]); selected != "" {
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
