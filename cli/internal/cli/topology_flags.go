// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/Azure/taugrid/cli/internal/jobrender"
	"github.com/Azure/taugrid/cli/internal/queueresolve"
	"github.com/Azure/taugrid/core/kueueapi"
	runqueue "github.com/Azure/taugrid/core/queue"
	"github.com/Azure/taugrid/core/resourceprofile"
	runtopology "github.com/Azure/taugrid/core/topology"
	"github.com/Azure/taugrid/core/workloadmeta"
)

type topologyFlags struct {
	team                     string
	lane                     string
	mode                     string
	topology                 string
	shape                    string
	gpuClass                 string
	queue                    string
	priorityTier             string
	workloadPriorityClass    string
	podPriorityClass         string
	podPreemptionPolicy      string
	disableDefaultPriorities bool
}

func (f topologyFlags) applyWithChanged(o *jobrender.Options, changed func(string) bool) ([]string, error) {
	return f.applyWithChangedAndWorkspaceQueue(o, changed, false)
}

func (f topologyFlags) applyWithChangedAndWorkspaceQueue(o *jobrender.Options, changed func(string) bool, _ bool) ([]string, error) {
	warnings := []string{}

	override := func(flag, raw string, set func(string)) {
		if !changed(flag) {
			return
		}
		set(raw)
	}
	override("team", f.team, func(v string) { o.Team = v })
	override("lane", f.lane, func(v string) { o.Lane = v })
	override("mode", f.mode, func(v string) { o.Mode = v })
	override("topology", f.topology, func(v string) { o.Topology = v })
	override("shape", f.shape, func(v string) { o.Shape = v })
	override("gpu-class", f.gpuClass, func(v string) { o.GPUClass = v })
	override("queue", f.queue, func(v string) { o.QueueName = v })
	override("priority-tier", f.priorityTier, func(v string) {
		o.PriorityTier = v
		o.WorkloadPriorityClassName = ""
		o.PodPriorityClassName = ""
	})
	override("workload-priority-class", f.workloadPriorityClass, func(v string) { o.WorkloadPriorityClassName = v })
	override("pod-priority-class", f.podPriorityClass, func(v string) { o.PodPriorityClassName = v })

	jobrender.ApplyTopologyOptions(o, runtopology.Options{
		Team:                      f.team,
		Lane:                      f.lane,
		Mode:                      f.mode,
		Placement:                 f.topology,
		Shape:                     f.shape,
		GPUClass:                  f.gpuClass,
		QueueName:                 f.queue,
		PriorityTier:              f.priorityTier,
		WorkloadPriorityClassName: f.workloadPriorityClass,
		PodPriorityClassName:      f.podPriorityClass,
		PodPreemptionPolicy:       f.podPreemptionPolicy,
		DisableDefaultPriorities:  f.disableDefaultPriorities,
	})
	if changed("disable-default-priorities") {
		o.DisableDefaultPriorities = f.disableDefaultPriorities
	}
	if o.Topology == profile.PlacementSameNetworkDomain {
		warnings = append(warnings,
			"warning: policy.topology \"same-network-domain\" requires one topology domain but does not by itself require InfiniBand or distinct hosts; nodes without an authoritative shared fabric use singleton domains, so a multi-host workload may remain pending while workers that fit on one node may still run")
	}
	if o.Topology == profile.PlacementSameAcceleratorDomain {
		warnings = append(warnings,
			"warning: policy.topology \"same-accelerator-domain\" requires one provider-declared accelerator island but does not guarantee distinct hosts; nodes without an authoritative shared accelerator domain use singleton domains, so the workload remains pending when it cannot fit")
	}
	return warnings, nil
}

func configureGPUQueueModeWithChanged(gpuResourceMode string, o *jobrender.Options, changed func(string) bool) {
	switch gpuResourceMode {
	case "dra":
		o.GPUResourceName = runqueue.GPUResource
		o.DisableKueueTopologyAnnotations = true
		if !changed("queue") {
			queueName := strings.TrimSpace(o.QueueName)
			if queueName == "" || queueName == runtopology.SharedGPUQueueName {
				o.QueueName = runtopology.SharedDRAQueueName
			}
		}
	case "device-plugin":
		o.GPUResourceName = runqueue.GPUResourceDevicePlugin
	}
}

func mergeNodeSelectors(base, required map[string]string) (map[string]string, error) {
	if len(required) == 0 {
		return base, nil
	}
	if base == nil {
		base = map[string]string{}
	}
	for key, value := range required {
		if current := base[key]; current != "" && current != value {
			return nil, fmt.Errorf("node selector %s=%s conflicts with required value %s", key, current, value)
		}
		base[key] = value
	}
	return base, nil
}

func prepareAutoQueueRender(o *jobrender.Options, allowImplicit bool, dryRun string) (bool, bool) {
	if o == nil {
		return false, false
	}
	explicit := strings.EqualFold(strings.TrimSpace(o.QueueName), "auto")
	implicit := dryRun != "client" && allowImplicit && strings.TrimSpace(o.QueueName) == ""
	if implicit {
		o.QueueName = "auto"
	}
	return explicit, implicit
}

func (f topologyFlags) resolveAutoQueueFromManifest(
	ctx context.Context,
	r kubeRawRunner,
	namespace string,
	o *jobrender.Options,
	rendered []byte,
	dryRun string,
	explicitAuto bool,
	implicitAuto bool,
) ([]string, error) {
	if o == nil || (!explicitAuto && !implicitAuto) {
		return nil, nil
	}
	if dryRun == "client" {
		if explicitAuto {
			return nil, fmt.Errorf("--queue=auto requires live Kueue queue discovery; use --dry-run=server or omit --dry-run")
		}
		return nil, nil
	}
	if r == nil {
		return nil, fmt.Errorf("automatic queue selection requires cluster access")
	}

	contract, err := renderedQueueContractFromManifest(rendered)
	if err != nil {
		return nil, fmt.Errorf("read rendered scheduling contract for automatic queue selection: %w", err)
	}
	if contract.GPUCount <= 0 {
		if explicitAuto {
			return nil, fmt.Errorf("--queue=auto requires a positive GPU request")
		}
		return nil, nil
	}
	gpuResourceName := strings.TrimSpace(contract.GPUResourceName)
	if gpuResourceName == "" {
		gpuResourceName = "nvidia.com/gpu"
	}
	gpuClass := strings.TrimSpace(contract.GPUClass)
	if gpuClass == "" {
		gpuClass = runtopology.GPUClassAny
	}

	selected, candidates, err := queueresolve.SelectQueue(ctx, r, queueresolve.AutoSelectOptions{
		Namespace:       namespace,
		GPUCount:        contract.GPUCount,
		GPUClass:        gpuClass,
		NodeSelector:    contract.NodeSelector,
		PodTolerations:  contract.PodTolerations,
		TopologyRequest: contract.TopologyRequest,
		GPUResourceName: gpuResourceName,
	})
	if err != nil {
		prefix := "policy.queue: auto"
		if explicitAuto {
			prefix = "--queue=auto"
		}
		return nil, fmt.Errorf("%s: %w%s", prefix, err, formatQueueCandidates(candidates))
	}
	o.QueueName = selected.QueueName
	return []string{fmt.Sprintf("selected queue %s -> %s/%s for %d GPU(s)", selected.QueueName, selected.ClusterQueue, selected.ResourceFlavor, contract.GPUCount)}, nil
}

func resolveAccessibleQueueNamespace(ctx context.Context, r kubeRawRunner, namespaceExplicit bool, namespace *string, o *jobrender.Options, dryRun, workloadResource string, preserveImplicitAuto bool) ([]string, error) {
	if namespaceExplicit || dryRun == "client" || r == nil {
		return nil, nil
	}
	queueName := strings.TrimSpace(o.QueueName)
	explicitAuto := strings.EqualFold(queueName, "auto")
	preserveQueue := explicitAuto || preserveImplicitAuto && queueName == ""
	if explicitAuto {
		queueName = ""
	}
	selected, candidates, err := queueresolve.ResolveAccessibleQueue(ctx, r, queueresolve.ResolveAccessibleQueueOptions{
		QueueName:        queueName,
		Team:             o.Team,
		WorkloadResource: workloadResource,
	})
	if err != nil {
		return nil, fmt.Errorf("resolve queue namespace: %w%s", err, formatAccessibleQueueCandidates(candidates))
	}
	*namespace = selected.Namespace
	if strings.TrimSpace(o.QueueName) == "" && !preserveQueue {
		o.QueueName = selected.QueueName
	}
	return []string{fmt.Sprintf("resolved queue %s/%s via Kubernetes RBAC", selected.Namespace, selected.QueueName)}, nil
}

func formatAccessibleQueueCandidates(candidates []queueresolve.AccessibleQueue) string {
	if len(candidates) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nauthorized queue namespaces:")
	for _, c := range candidates {
		fmt.Fprintf(&b, "\n- %s/%s", c.Namespace, c.QueueName)
		if c.Team != "" {
			fmt.Fprintf(&b, " team=%s", c.Team)
		}
	}
	return b.String()
}

func formatQueueCandidates(candidates []queueresolve.QueueCandidate) string {
	if len(candidates) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nvisible queues:")
	for _, c := range candidates {
		fmt.Fprintf(&b, "\n- %s -> %s/%s max_gpu=%d", c.QueueName, c.ClusterQueue, c.ResourceFlavor, c.GPUMax)
		if c.Reason != "" {
			fmt.Fprintf(&b, " (%s)", c.Reason)
		}
	}
	return b.String()
}

type kubeRawRunner interface {
	Raw(context.Context, []string, []byte) (string, error)
}

type renderedQueueContract struct {
	QueueName       string
	GPUClass        string
	GPUCount        int
	CPURequest      bool
	CPUPodSets      []queueresolve.CPUPodSet
	GPUResourceName string
	NodeSelector    map[string]string
	PodTolerations  [][]kueueapi.Toleration
	TopologyRequest bool
}

type queueValidationPolicy struct {
	TopologyName            string
	CatalogTopologyContract bool
	ClusterQueue            string
}

func inspectRenderedQueue(ctx context.Context, r kubeRawRunner, namespace string, manifest []byte, opts jobrender.Options, policy queueValidationPolicy) (queueresolve.ValidationReport, error) {
	contract, err := renderedQueueContractFromManifest(manifest)
	if err != nil {
		return queueresolve.ValidationReport{}, err
	}
	queueName := contract.QueueName
	if queueName == "" {
		queueName = opts.QueueName
	}
	if queueName == "" {
		return queueresolve.ValidationReport{}, nil
	}
	nodeSelector := opts.NodeSelector
	if len(contract.NodeSelector) > 0 {
		nodeSelector = contract.NodeSelector
	}
	cpuPodSets := contract.CPUPodSets
	if len(opts.NodeSelector) > 0 && len(cpuPodSets) > 0 {
		anyPodSelector := false
		for _, ps := range cpuPodSets {
			if len(ps.NodeSelector) > 0 {
				anyPodSelector = true
				break
			}
		}
		if !anyPodSelector {
			updated := make([]queueresolve.CPUPodSet, len(cpuPodSets))
			for i, ps := range cpuPodSets {
				ps.NodeSelector = opts.NodeSelector
				updated[i] = ps
			}
			cpuPodSets = updated
		}
	}
	gpuResourceName := opts.GPUResourceName
	if contract.GPUResourceName != "" {
		gpuResourceName = contract.GPUResourceName
	}
	gpuClass := opts.GPUClass
	if contract.GPUClass != "" {
		gpuClass = contract.GPUClass
	}
	validationOpts := queueresolve.ValidationOptions{
		Namespace:               namespace,
		QueueName:               queueName,
		ClusterQueue:            policy.ClusterQueue,
		Team:                    opts.Team,
		Lane:                    opts.Lane,
		GPUClass:                gpuClass,
		NodeSelector:            nodeSelector,
		PodTolerations:          contract.PodTolerations,
		GPUCount:                contract.GPUCount,
		CPURequest:              contract.CPURequest,
		CPUPodSets:              cpuPodSets,
		GPUResourceName:         gpuResourceName,
		TopologyRequest:         contract.TopologyRequest,
		TopologyName:            policy.TopologyName,
		CatalogTopologyContract: policy.CatalogTopologyContract,
	}
	report, err := queueresolve.ValidateSelection(ctx, r, validationOpts)
	if err != nil && contract.GPUCount > 0 {
		_, candidates, selectErr := queueresolve.SelectQueue(ctx, r, queueresolve.AutoSelectOptions{
			Namespace:       namespace,
			GPUCount:        contract.GPUCount,
			GPUClass:        gpuClass,
			NodeSelector:    nodeSelector,
			PodTolerations:  contract.PodTolerations,
			GPUResourceName: gpuResourceName,
		})
		if selectErr == nil || len(candidates) > 0 {
			return report, fmt.Errorf("%w%s", err, formatQueueCandidates(candidates))
		}
	}
	return report, err
}

func validateRenderedQueue(ctx context.Context, r kubeRawRunner, namespace string, manifest []byte, opts jobrender.Options, policy queueValidationPolicy) error {
	_, err := inspectRenderedQueue(ctx, r, namespace, manifest, opts, policy)
	return err
}

func prepareGeneratedQueueTopology(
	ctx context.Context,
	r kubeRawRunner,
	namespace string,
	rendered []byte,
	opts *jobrender.Options,
	policy queueValidationPolicy,
	_ func() ([]byte, error),
) ([]byte, error) {
	if err := validateRenderedQueue(ctx, r, namespace, rendered, *opts, policy); err != nil {
		return nil, err
	}
	return rendered, nil
}

type renderedPodConstraints struct {
	gpuTopologyRequest bool
	gpuSelectors       []map[string]string
	gpuTolerations     [][]kueueapi.Toleration
	cpuPodSets         []queueresolve.CPUPodSet
}

func renderedQueueContractFromManifest(manifest []byte) (renderedQueueContract, error) {
	dec := yaml.NewDecoder(bytes.NewReader(manifest))
	var out renderedQueueContract
	var gpuSelectors []map[string]string
	var gpuTolerations [][]kueueapi.Toleration
	var gpuTopologyRequest bool
	for {
		var obj map[string]any
		err := dec.Decode(&obj)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return renderedQueueContract{}, fmt.Errorf("parse rendered manifest for queue validation: %w", err)
		}
		if len(obj) == 0 {
			continue
		}
		var docPods renderedPodConstraints
		collectRenderedPodConstraints(obj, &docPods)
		if docPods.gpuTopologyRequest {
			gpuTopologyRequest = true
		}
		gpuSelectors = append(gpuSelectors, docPods.gpuSelectors...)
		gpuTolerations = append(gpuTolerations, docPods.gpuTolerations...)

		resourceNames := map[string]struct{}{}
		collectRenderedGPUResourceNames(obj, resourceNames)
		for resourceName := range resourceNames {
			if out.GPUResourceName != "" && out.GPUResourceName != resourceName {
				return renderedQueueContract{}, fmt.Errorf("rendered workload requests multiple GPU resource types %q and %q", out.GPUResourceName, resourceName)
			}
			out.GPUResourceName = resourceName
		}

		meta, _ := obj["metadata"].(map[string]any)
		labels, _ := meta["labels"].(map[string]any)
		if out.QueueName == "" {
			if queueName, _ := labels[runtopology.QueueLabel].(string); strings.TrimSpace(queueName) != "" {
				out.QueueName = strings.TrimSpace(queueName)
			}
		}
		if out.GPUClass == "" {
			if gpuClass, _ := labels[workloadmeta.LabelGPUClass].(string); strings.TrimSpace(gpuClass) != "" {
				out.GPUClass = runtopology.NormalizeGPUClass(gpuClass)
			}
		}
		if kind, _ := obj["kind"].(string); kind == "RayJob" {
			out.GPUCount = maxInt(out.GPUCount, collectRenderedRayJobGPUCount(obj))
			out.CPUPodSets = append(out.CPUPodSets, collectRenderedRayJobCPUPodSets(obj)...)
		} else if kind == "Job" {
			out.GPUCount = maxInt(out.GPUCount, collectRenderedJobGPUCount(obj))
			out.CPUPodSets = append(out.CPUPodSets, collectRenderedJobCPUPodSets(obj)...)
		} else {
			out.GPUCount = maxInt(out.GPUCount, collectRenderedGPUCount(obj))
			out.CPUPodSets = append(out.CPUPodSets, docPods.cpuPodSets...)
		}
	}
	out.CPURequest = len(out.CPUPodSets) > 0
	if out.GPUCount > 0 {
		out.TopologyRequest = gpuTopologyRequest
		for _, selector := range gpuSelectors {
			var err error
			out.NodeSelector, err = mergeNodeSelectors(out.NodeSelector, selector)
			if err != nil {
				return renderedQueueContract{}, fmt.Errorf("rendered GPU pod selectors: %w", err)
			}
		}
		out.PodTolerations = gpuTolerations
	} else if out.CPURequest {
		for _, ps := range out.CPUPodSets {
			if ps.TopologyRequest {
				out.TopologyRequest = true
				break
			}
		}
	}
	return out, nil
}

func collectRenderedPodConstraints(value any, out *renderedPodConstraints) {
	switch typed := value.(type) {
	case map[string]any:
		if spec, ok := typed["spec"].(map[string]any); ok {
			if collectRenderedDirectPodGPUCount(spec) > 0 {
				if renderedMetadataRequestsTopology(typed) {
					out.gpuTopologyRequest = true
				}
				if selector := renderedNodeSelector(spec["nodeSelector"]); len(selector) > 0 {
					out.gpuSelectors = append(out.gpuSelectors, selector)
				}
				out.gpuTolerations = append(out.gpuTolerations, renderedTolerations(spec["tolerations"]))
			}
			if podSet, ok := renderedCPUPodSet(typed, 1); ok {
				out.cpuPodSets = append(out.cpuPodSets, podSet)
			}
		}
		for _, child := range typed {
			collectRenderedPodConstraints(child, out)
		}
	case []any:
		for _, child := range typed {
			collectRenderedPodConstraints(child, out)
		}
	}
}

func renderedCPUPodSet(template map[string]any, replicas int) (queueresolve.CPUPodSet, bool) {
	return renderedCPUPodSetWithEmpty(template, replicas, false)
}

func renderedCPUPodSetWithEmpty(template map[string]any, replicas int, allowEmptyRequests bool) (queueresolve.CPUPodSet, bool) {
	spec, ok := template["spec"].(map[string]any)
	if !ok {
		return queueresolve.CPUPodSet{}, false
	}
	if replicas <= 0 {
		replicas = 1
	}
	requests := collectRenderedDirectPodRequests(spec)
	if len(requests) == 0 {
		if !allowEmptyRequests || len(renderedContainerList(spec["containers"])) == 0 {
			return queueresolve.CPUPodSet{}, false
		}
		requests = nil
	}
	if replicas > 1 {
		for name, q := range requests {
			requests[name] = scaleResourceQuantity(q, replicas)
		}
	}
	return queueresolve.CPUPodSet{
		Requests:        requests,
		PodCount:        replicas,
		NodeSelector:    renderedNodeSelector(spec["nodeSelector"]),
		Tolerations:     renderedTolerations(spec["tolerations"]),
		TopologyRequest: renderedMetadataRequestsTopology(template),
	}, true
}

func renderedMetadataRequestsTopology(value map[string]any) bool {
	metadata, _ := value["metadata"].(map[string]any)
	annotations, _ := metadata["annotations"].(map[string]any)
	for _, key := range []string{
		"kueue.x-k8s.io/podset-required-topology",
		"kueue.x-k8s.io/podset-preferred-topology",
		"kueue.x-k8s.io/podset-unconstrained-topology",
	} {
		if renderedTopologyAnnotationSet(annotations[key]) {
			return true
		}
	}
	return false
}

func collectRenderedDirectPodRequests(spec map[string]any) map[string]resource.Quantity {
	totals := map[string]resource.Quantity{}
	for _, container := range renderedContainerList(spec["containers"]) {
		for name, q := range renderedContainerResourceRequests(container) {
			addResourceQuantity(totals, name, q)
		}
	}
	sidecarTotals := map[string]resource.Quantity{}
	maxInits := map[string]resource.Quantity{}
	for _, container := range renderedContainerList(spec["initContainers"]) {
		reqs := renderedContainerResourceRequests(container)
		if len(reqs) == 0 {
			continue
		}
		if renderedString(container, "restartPolicy") == "Always" {
			for name, q := range reqs {
				addResourceQuantity(sidecarTotals, name, q)
				addResourceQuantity(totals, name, q)
				sidecar := sidecarTotals[name]
				if sidecar.Cmp(maxInits[name]) > 0 {
					maxInits[name] = sidecar.DeepCopy()
				}
			}
			continue
		}
		for name, q := range reqs {
			candidate := sidecarTotals[name].DeepCopy()
			candidate.Add(q)
			if candidate.Cmp(maxInits[name]) > 0 {
				maxInits[name] = candidate
			}
		}
	}
	for name, q := range maxInits {
		if q.Cmp(totals[name]) > 0 {
			totals[name] = q.DeepCopy()
		}
	}
	return totals
}

func addResourceQuantity(dst map[string]resource.Quantity, name string, q resource.Quantity) {
	if q.Sign() <= 0 {
		return
	}
	if cur, ok := dst[name]; ok {
		cur.Add(q)
		dst[name] = cur
		return
	}
	dst[name] = q.DeepCopy()
}

func renderedContainerList(value any) []map[string]any {
	items, _ := value.([]any)
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if container, ok := item.(map[string]any); ok {
			out = append(out, container)
		}
	}
	return out
}

func renderedContainerResourceRequests(container map[string]any) map[string]resource.Quantity {
	resources, _ := container["resources"].(map[string]any)
	if len(resources) == 0 {
		return nil
	}
	requests, _ := resources["requests"].(map[string]any)
	limits, _ := resources["limits"].(map[string]any)
	out := map[string]resource.Quantity{}
	seenRequest := map[string]bool{}
	for name, raw := range requests {
		if isRenderedGPUResource(name) {
			continue
		}
		if q, parsed := renderedResourceQuantity(raw); parsed {
			seenRequest[name] = true
			if q.Sign() > 0 {
				out[name] = q
			}
		}
	}
	for name, raw := range limits {
		if seenRequest[name] || isRenderedGPUResource(name) {
			continue
		}
		if q, parsed := renderedResourceQuantity(raw); parsed && q.Sign() > 0 {
			out[name] = q
		}
	}
	return out
}

func renderedResourceQuantity(value any) (resource.Quantity, bool) {
	if value == nil {
		return resource.Quantity{}, false
	}
	var raw string
	switch typed := value.(type) {
	case string:
		raw = strings.TrimSpace(typed)
	case int:
		raw = strconv.Itoa(typed)
	case int64:
		raw = strconv.FormatInt(typed, 10)
	case uint64:
		raw = strconv.FormatUint(typed, 10)
	case float64:
		raw = strconv.FormatFloat(typed, 'f', -1, 64)
	default:
		raw = strings.TrimSpace(fmt.Sprint(value))
	}
	if raw == "" {
		return resource.Quantity{}, false
	}
	parsed, err := resource.ParseQuantity(raw)
	if err != nil {
		return resource.Quantity{}, false
	}
	return parsed, true
}

func renderedNodeSelector(value any) map[string]string {
	rawSelector, ok := value.(map[string]any)
	if !ok || len(rawSelector) == 0 {
		return nil
	}
	selector := make(map[string]string, len(rawSelector))
	for key, val := range rawSelector {
		selector[key] = fmt.Sprint(val)
	}
	return selector
}

func collectRenderedJobCPUPodSets(obj map[string]any) []queueresolve.CPUPodSet {
	spec, _ := obj["spec"].(map[string]any)
	template, _ := spec["template"].(map[string]any)
	parallelism := intFromYAMLScalar(spec["parallelism"])
	if parallelism <= 0 {
		parallelism = 1
	}
	podSet, ok := renderedCPUPodSet(template, parallelism)
	if !ok {
		return nil
	}
	return []queueresolve.CPUPodSet{podSet}
}

func collectRenderedRayJobCPUPodSets(obj map[string]any) []queueresolve.CPUPodSet {
	spec, _ := obj["spec"].(map[string]any)
	cluster, _ := spec["rayClusterSpec"].(map[string]any)
	var out []queueresolve.CPUPodSet
	hasRequests := false
	appendTemplate := func(template map[string]any, replicas int) {
		if podSet, ok := renderedCPUPodSetWithEmpty(template, replicas, true); ok {
			if len(podSet.Requests) > 0 {
				hasRequests = true
			}
			out = append(out, podSet)
		}
	}
	if head, ok := cluster["headGroupSpec"].(map[string]any); ok {
		if template, ok := head["template"].(map[string]any); ok {
			appendTemplate(template, 1)
		}
	}
	if groups, ok := cluster["workerGroupSpecs"].([]any); ok {
		for _, raw := range groups {
			group, _ := raw.(map[string]any)
			replicas := intFromYAMLScalar(group["replicas"])
			if replicas <= 0 {
				replicas = 1
			}
			if template, ok := group["template"].(map[string]any); ok {
				appendTemplate(template, replicas)
			}
		}
	}
	if submitter, ok := spec["submitterPodTemplate"].(map[string]any); ok {
		appendTemplate(submitter, 1)
	}
	if !hasRequests {
		return nil
	}
	return out
}

func scaleResourceQuantity(q resource.Quantity, factor int) resource.Quantity {
	if factor <= 1 || q.Sign() <= 0 {
		return q.DeepCopy()
	}
	scaled := q.DeepCopy()
	scaled.Mul(int64(factor))
	return scaled
}

func collectRenderedDirectPodGPUCount(spec map[string]any) int {
	count := collectRenderedGPUCount(spec["containers"])
	count = maxInt(count, collectRenderedGPUCount(spec["initContainers"]))
	return maxInt(count, collectRenderedGPUCount(spec["resourceClaims"]))
}

func renderedTopologyAnnotationSet(value any) bool {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed) != ""
	case bool:
		return typed
	default:
		return value != nil
	}
}

func collectRenderedJobGPUCount(obj map[string]any) int {
	spec, _ := obj["spec"].(map[string]any)
	parallelism := intFromYAMLScalar(spec["parallelism"])
	if parallelism <= 0 {
		parallelism = 1
	}
	return parallelism * collectRenderedGPUCount(spec["template"])
}

func collectRenderedGPUCount(v any) int {
	switch x := v.(type) {
	case map[string]any:
		var maxGPU int
		for k, child := range x {
			if isRenderedGPUResource(k) {
				maxGPU = maxInt(maxGPU, intFromYAMLScalar(child))
				continue
			}
			if k == "resourceClaimTemplateName" {
				maxGPU = maxInt(maxGPU, gpuCountFromClaimName(fmt.Sprint(child)))
				continue
			}
			maxGPU = maxInt(maxGPU, collectRenderedGPUCount(child))
		}
		return maxGPU
	case []any:
		var maxGPU int
		for _, child := range x {
			maxGPU = maxInt(maxGPU, collectRenderedGPUCount(child))
		}
		return maxGPU
	default:
		return 0
	}
}

func collectRenderedGPUResourceNames(v any, names map[string]struct{}) {
	switch x := v.(type) {
	case map[string]any:
		for key, child := range x {
			if isRenderedGPUResource(key) {
				names[key] = struct{}{}
				continue
			}
			if key == "resourceClaimTemplateName" && gpuCountFromClaimName(fmt.Sprint(child)) > 0 {
				names[runqueue.GPUResource] = struct{}{}
				continue
			}
			collectRenderedGPUResourceNames(child, names)
		}
	case []any:
		for _, child := range x {
			collectRenderedGPUResourceNames(child, names)
		}
	}
}

func renderedTolerations(value any) []kueueapi.Toleration {
	items, _ := value.([]any)
	tolerations := make([]kueueapi.Toleration, 0, len(items))
	for _, item := range items {
		raw, _ := item.(map[string]any)
		tolerations = append(tolerations, kueueapi.Toleration{
			Key:      renderedString(raw, "key"),
			Operator: renderedString(raw, "operator"),
			Value:    renderedString(raw, "value"),
			Effect:   renderedString(raw, "effect"),
		})
	}
	return tolerations
}

func renderedString(values map[string]any, key string) string {
	value, ok := values[key]
	if !ok || value == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func isRenderedGPUResource(name string) bool {
	return name == runqueue.GPUResource ||
		name == runqueue.GPUResourceDevicePlugin ||
		strings.HasPrefix(name, "nvidia.com/mig-")
}

func gpuCountFromClaimName(name string) int {
	if strings.TrimSpace(name) == "full-gpu" {
		return 1
	}
	var count int
	if _, err := fmt.Sscanf(strings.TrimSpace(name), "ds-%dgpus", &count); err == nil && count > 0 {
		return count
	}
	return 0
}

func collectRenderedRayJobGPUCount(obj map[string]any) int {
	spec, _ := obj["spec"].(map[string]any)
	cluster, _ := spec["rayClusterSpec"].(map[string]any)
	total := 0
	if head, ok := cluster["headGroupSpec"].(map[string]any); ok {
		total += collectRenderedGPUCount(head)
	}
	if groups, ok := cluster["workerGroupSpecs"].([]any); ok {
		for _, raw := range groups {
			group, _ := raw.(map[string]any)
			replicas := intFromYAMLScalar(group["replicas"])
			if replicas <= 0 {
				replicas = 1
			}
			total += replicas * collectRenderedGPUCount(group)
		}
	}
	return total
}

func intFromYAMLScalar(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		var out int
		if _, err := fmt.Sscanf(x, "%d", &out); err == nil {
			return out
		}
	}
	return 0
}

func maxInt(a, b int) int {
	if b > a {
		return b
	}
	return a
}
