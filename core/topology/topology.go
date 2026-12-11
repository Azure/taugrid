// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package topology

import (
	"fmt"
	"maps"
	"regexp"
	"strings"

	"github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/workloadmeta"
)

const (
	QueueLabel                  = "kueue.x-k8s.io/queue-name"
	workloadPriorityLabel       = "kueue.x-k8s.io/priority-class"
	RequiredTopologyAnnotation  = "kueue.x-k8s.io/podset-required-topology"
	requiredTopologyAnnotation  = RequiredTopologyAnnotation
	preferredTopologyAnnotation = "kueue.x-k8s.io/podset-preferred-topology"
	unconstrainedTopologyAnnot  = "kueue.x-k8s.io/podset-unconstrained-topology"
	hostnameTopology            = "kubernetes.io/hostname"
	acceleratorDomainTopology   = "tau.azure.com/accelerator-domain"
	networkDomainTopology       = "tau.azure.com/network-domain"
	siteTopology                = "tau.azure.com/site"
	defaultElasticPodPriority   = "taugrid-default"
	DefaultElasticWorkloadPrio  = "taugrid-default"
	DefaultTrainPodPriority     = "taugrid-default"
	defaultTrainWorkloadPrio    = "taugrid-default"
	priorityTrainPodPriority    = "taugrid-priority"
	priorityTrainWorkloadPrio   = "taugrid-priority"
	defaultEvalPodPriority      = "taugrid-default"
	defaultEvalWorkloadPrio     = "taugrid-default"
	priorityEvalPodPriority     = "taugrid-priority"
	priorityEvalWorkloadPrio    = "taugrid-priority"
	SharedGPUQueueName          = "jobqueue"
	SharedGPUClusterQueueName   = "tau-cq"
	SharedDRAQueueName          = "jobqueue-dra"
	sharedDRAClusterQueueName   = "tau-dra-cq"
	ManagedGPUSeriesLabel       = "kueue.azure.com/gpu-series"
	NodeLabelGPUClass           = workloadmeta.NodeLabelGPUClass
	AKSNodePoolModeLabel        = "kubernetes.azure.com/mode"
	AKSSystemNodePoolMode       = "system"
	GPUClassAny                 = "any"
	GPUClassA104GB              = "a10-4gb"
	GPUClassA108GB              = "a10-8gb"
	GPUClassA1012GB             = "a10-12gb"
	GPUClassA1024GB             = "a10-24gb"
	GPUClassA10040GB            = "a100-40gb"
	GPUClassA10080GB            = "a100-80gb"
	GPUClassH10080GB            = "h100-80gb"
	GPUClassH10095GB            = "h100-95gb"
	GPUClassH200141GB           = "h200-141gb"
	GPUClassB200180GB           = "b200-180gb"
	GPUClassGB10                = "gb10"
	GPUClassGB200192GB          = "gb200-192gb"
	GPUClassGB300288GB          = "gb300-288gb"
	LabelTeam                   = workloadmeta.LabelTeam
	LabelLane                   = workloadmeta.LabelLane
	LabelGPUClass               = workloadmeta.LabelGPUClass
	LabelShape                  = workloadmeta.LabelShape
	AnnotationTopologyQueue     = workloadmeta.AnnotationTopologyQueue
)

func SystemNodeAffinity() map[string]any {
	return map[string]any{
		"nodeAffinity": map[string]any{
			"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
				"nodeSelectorTerms": []any{
					map[string]any{
						"matchExpressions": []any{
							map[string]any{
								"key":      AKSNodePoolModeLabel,
								"operator": "In",
								"values":   []any{AKSSystemNodePoolMode},
							},
						},
					},
					map[string]any{
						"matchExpressions": []any{
							map[string]any{
								"key":      AKSNodePoolModeLabel,
								"operator": "DoesNotExist",
							},
						},
					},
				},
			},
		},
	}
}

func WithoutKueueTopologyAnnotations(annotations map[string]string) map[string]string {
	out := make(map[string]string, len(annotations))
	for key, value := range annotations {
		switch key {
		case requiredTopologyAnnotation, preferredTopologyAnnotation, unconstrainedTopologyAnnot:
			continue
		default:
			out[key] = value
		}
	}
	return out
}

var labelValueRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9_.]*[a-z0-9])?$`)

var supportedGPUClasses = []string{
	GPUClassAny,
	GPUClassA104GB,
	GPUClassA108GB,
	GPUClassA1012GB,
	GPUClassA1024GB,
	GPUClassA10040GB,
	GPUClassA10080GB,
	GPUClassH10080GB,
	GPUClassH10095GB,
	GPUClassH200141GB,
	GPUClassB200180GB,
	GPUClassGB10,
	GPUClassGB200192GB,
	GPUClassGB300288GB,
}

func SupportedGPUClasses() []string {
	return append([]string(nil), supportedGPUClasses...)
}

func NormalizeGPUClass(v string) string {
	return normalizeLabelValue(v)
}

func IsSupportedGPUClass(v string) bool {
	canonical := NormalizeGPUClass(v)
	for _, supported := range supportedGPUClasses {
		if canonical == supported {
			return true
		}
	}
	return false
}

func ValidateGPUClassNodeSelector(gpuClass string, selector map[string]string) error {
	canonical := NormalizeGPUClass(gpuClass)
	selected := strings.TrimSpace(selector[workloadmeta.NodeLabelGPUClass])
	if selected == "" || canonical == "" {
		return nil
	}
	if canonical == GPUClassAny {
		return fmt.Errorf("gpu_class %q is unconstrained and cannot be combined with node selector %s=%q", canonical, workloadmeta.NodeLabelGPUClass, selected)
	}
	if selected != canonical {
		return fmt.Errorf("gpu_class %q requires %s=%q, but the workload node selector uses %q", canonical, workloadmeta.NodeLabelGPUClass, canonical, selected)
	}
	return nil
}

func ResolveGPUClass(p profile.Profile, override string) string {
	gpuClass := p.Topology.GPUClass
	if override != "" {
		gpuClass = override
	}
	return NormalizeGPUClass(gpuClass)
}

type Options struct {
	Team                            string
	Lane                            string
	Mode                            string
	Placement                       string
	Shape                           string
	GPUClass                        string
	CheckpointEvery                 string
	QueueName                       string
	WorkloadPriorityClassName       string
	PodPriorityClassName            string
	PodPreemptionPolicy             string
	PriorityTier                    string
	DisableKueueTopologyAnnotations bool
	DisableDefaultPriorities        bool
}

func WithNetworkDomainRequirement(p profile.Profile, o Options) Options {
	placement := o.Placement
	if strings.TrimSpace(placement) == "" {
		placement = p.Topology.Placement
	}
	switch normalizeLabelValue(placement) {
	case profile.PlacementSameHost,
		profile.PlacementSameAcceleratorDomain,
		profile.PlacementSameNetworkDomain:
	case "", profile.PlacementUnconstrained, profile.PlacementSameSite:
		o.Placement = profile.PlacementSameNetworkDomain
	}
	o.DisableKueueTopologyAnnotations = false
	return o
}

type Plan struct {
	Labels               map[string]string
	Annotations          map[string]string
	NodeSelector         map[string]string
	QueueName            string
	PodPriorityClassName string
	PodPreemptionPolicy  string
}

func ValidatePodPreemptionPolicy(value string) error {
	switch value {
	case "", "Never", "PreemptLowerPriority":
		return nil
	default:
		return fmt.Errorf("policy.pod_preemption_policy must be Never or PreemptLowerPriority (got %q)", value)
	}
}

func Build(p profile.Profile, o Options) (Plan, error) {
	if err := ValidatePodPreemptionPolicy(o.PodPreemptionPolicy); err != nil {
		return Plan{}, err
	}
	if err := profile.ValidateNodeSelector(p.NodeSelector); err != nil {
		return Plan{}, err
	}
	if p.Topology == (profile.Topology{}) && p.Lane == "" && !o.hasValues() {
		return Plan{PodPreemptionPolicy: o.PodPreemptionPolicy, NodeSelector: maps.Clone(p.NodeSelector)}, nil
	}
	if o.PriorityTier != "" &&
		(o.WorkloadPriorityClassName != "" || o.PodPriorityClassName != "" || o.DisableDefaultPriorities) {
		return Plan{}, fmt.Errorf(
			"priority tier cannot be combined with explicit priority classes or disabled default priorities",
		)
	}

	spec := contractFromProfile(p)
	spec.apply(o)
	spec.normalize()
	spec.defaultMode()
	if spec.priorityTier != "" {
		spec.applyPriorityTierDefaults()
	} else if !spec.disableDefaultPriorities {
		spec.defaultPriorities()
	}

	if err := spec.validate(p.Name); err != nil {
		return Plan{}, err
	}
	if err := ValidateGPUClassNodeSelector(spec.gpuClass, p.NodeSelector); err != nil {
		return Plan{}, err
	}

	plan := Plan{
		Labels:       map[string]string{},
		Annotations:  map[string]string{},
		NodeSelector: map[string]string{},
		QueueName:    spec.queueName(),
	}
	maps.Copy(plan.NodeSelector, p.NodeSelector)
	if spec.gpuClass != "" {
		plan.Labels[LabelGPUClass] = spec.gpuClass
		if spec.gpuClass != GPUClassAny {
			plan.NodeSelector[workloadmeta.NodeLabelGPUClass] = spec.gpuClass
		}
	}
	if spec.workloadPriorityClassName != "" {
		plan.Labels[workloadPriorityLabel] = spec.workloadPriorityClassName
	}
	if spec.mode == "elastic" && plan.Labels[workloadPriorityLabel] == "" {
		plan.Labels[workloadPriorityLabel] = DefaultElasticWorkloadPrio
	}

	plan.PodPriorityClassName = spec.podPriorityClassName
	plan.PodPreemptionPolicy = o.PodPreemptionPolicy
	if spec.mode == "elastic" && plan.PodPriorityClassName == "" {
		plan.PodPriorityClassName = defaultElasticPodPriority
	}

	if !spec.disableKueueTopology {
		switch spec.placement {
		case profile.PlacementSameHost:
			plan.Annotations[requiredTopologyAnnotation] = hostnameTopology
		case profile.PlacementSameAcceleratorDomain:
			plan.Annotations[requiredTopologyAnnotation] = acceleratorDomainTopology
		case profile.PlacementSameNetworkDomain:
			plan.Annotations[requiredTopologyAnnotation] = networkDomainTopology
		case profile.PlacementSameSite:
			plan.Annotations[requiredTopologyAnnotation] = siteTopology
		case profile.PlacementUnconstrained:
			plan.Annotations[unconstrainedTopologyAnnot] = "true"
		}
	}

	return plan, nil
}

type contract struct {
	team                      string
	lane                      string
	mode                      string
	placement                 string
	shape                     string
	gpuClass                  string
	checkpointEvery           string
	queue                     string
	podPriorityClassName      string
	workloadPriorityClassName string
	priorityTier              string
	disableKueueTopology      bool
	disableDefaultPriorities  bool
}

func contractFromProfile(p profile.Profile) contract {
	return contract{
		team:                      p.Topology.Team,
		lane:                      p.Lane,
		mode:                      p.Topology.Mode,
		placement:                 p.Topology.Placement,
		shape:                     p.Topology.Shape,
		gpuClass:                  p.Topology.GPUClass,
		podPriorityClassName:      p.Topology.PodPriorityClassName,
		workloadPriorityClassName: p.Topology.WorkloadPriorityClassName,
		priorityTier:              p.Topology.PriorityTier,
		disableDefaultPriorities:  p.Topology.DisableDefaultPriorities,
	}
}

func (c *contract) apply(o Options) {
	if o.Team != "" {
		c.team = o.Team
	}
	if o.Lane != "" {
		c.lane = o.Lane
	}
	if o.Mode != "" {
		c.mode = o.Mode
	}
	if o.Placement != "" {
		c.placement = o.Placement
	}
	if o.Shape != "" {
		c.shape = o.Shape
	}
	if o.GPUClass != "" {
		c.gpuClass = o.GPUClass
	}
	if o.CheckpointEvery != "" {
		c.checkpointEvery = o.CheckpointEvery
	}
	if o.QueueName != "" {
		c.queue = o.QueueName
	}
	if o.PriorityTier != "" {
		c.priorityTier = o.PriorityTier
		c.workloadPriorityClassName = ""
		c.podPriorityClassName = ""
	}
	if o.WorkloadPriorityClassName != "" {
		c.workloadPriorityClassName = o.WorkloadPriorityClassName
	}
	if o.PodPriorityClassName != "" {
		c.podPriorityClassName = o.PodPriorityClassName
	}
	if o.DisableKueueTopologyAnnotations {
		c.disableKueueTopology = true
	}
	if o.DisableDefaultPriorities {
		c.disableDefaultPriorities = true
	}
}

func (c *contract) normalize() {
	c.team = normalizeLabelValue(c.team)
	c.lane = normalizeLabelValue(c.lane)
	c.mode = normalizeLabelValue(c.mode)
	c.placement = normalizeLabelValue(c.placement)
	c.shape = normalizeLabelValue(c.shape)
	c.gpuClass = NormalizeGPUClass(c.gpuClass)
	c.queue = normalizeLabelValue(c.queue)
	c.podPriorityClassName = normalizeLabelValue(c.podPriorityClassName)
	c.workloadPriorityClassName = normalizeLabelValue(c.workloadPriorityClassName)
	c.priorityTier = normalizeLabelValue(c.priorityTier)
}

func (c *contract) defaultMode() {
	if c.mode == "" {
		if c.lane == "elastic" {
			c.mode = "elastic"
		} else {
			c.mode = "fixed"
		}
	}
	if c.lane == "" && c.mode == "elastic" {
		c.lane = "elastic"
	}
}

func (c *contract) defaultPriorities() {
	switch c.lane {
	case "eval":
		if c.workloadPriorityClassName == "" {
			c.workloadPriorityClassName = defaultEvalWorkloadPrio
		}
		if c.podPriorityClassName == "" {
			c.podPriorityClassName = defaultEvalPodPriority
		}
	case "training", "large-memory":
		if c.workloadPriorityClassName == "" {
			c.workloadPriorityClassName = defaultTrainWorkloadPrio
		}
		if c.podPriorityClassName == "" {
			c.podPriorityClassName = DefaultTrainPodPriority
		}
	case "elastic":
		if c.workloadPriorityClassName == "" {
			c.workloadPriorityClassName = DefaultElasticWorkloadPrio
		}
		if c.podPriorityClassName == "" {
			c.podPriorityClassName = defaultElasticPodPriority
		}
	}
}

func (c *contract) applyPriorityTierDefaults() {
	workloadPriority, podPriority := "", ""
	switch c.priorityTier {
	case "default":
		switch c.lane {
		case "eval":
			workloadPriority, podPriority = defaultEvalWorkloadPrio, defaultEvalPodPriority
		case "elastic":
			workloadPriority, podPriority = DefaultElasticWorkloadPrio, defaultElasticPodPriority
		default:
			workloadPriority, podPriority = defaultTrainWorkloadPrio, DefaultTrainPodPriority
		}
	case "priority":
		switch c.lane {
		case "eval":
			workloadPriority, podPriority = priorityEvalWorkloadPrio, priorityEvalPodPriority
		default:
			workloadPriority, podPriority = priorityTrainWorkloadPrio, priorityTrainPodPriority
		}
	}
	if c.workloadPriorityClassName == "" {
		c.workloadPriorityClassName = workloadPriority
	}
	if c.podPriorityClassName == "" {
		c.podPriorityClassName = podPriority
	}
}

func (c contract) validate(profileName string) error {
	if err := validEnum("mode", c.mode, "fixed", "elastic"); err != nil {
		return fmt.Errorf("profile %q topology: %w", profileName, err)
	}
	if c.team != "" && !validLabelValue(c.team) {
		return fmt.Errorf("profile %q topology: team %q is not a valid k8s label value", profileName, c.team)
	}
	if c.lane != "" {
		if err := validEnum("lane", c.lane, "eval", "training", "large-memory", "elastic"); err != nil {
			return fmt.Errorf("profile %q topology: %w", profileName, err)
		}
	}
	if c.placement != "" {
		if err := validEnum(
			"placement",
			c.placement,
			profile.PlacementUnconstrained,
			profile.PlacementSameHost,
			profile.PlacementSameAcceleratorDomain,
			profile.PlacementSameNetworkDomain,
			profile.PlacementSameSite,
		); err != nil {
			return fmt.Errorf("profile %q topology: %w", profileName, err)
		}
	}
	if c.gpuClass != "" {
		if err := validEnum("gpuClass", c.gpuClass, supportedGPUClasses...); err != nil {
			return fmt.Errorf("profile %q topology: %w", profileName, err)
		}
	}
	if c.workloadPriorityClassName != "" && !validLabelValue(c.workloadPriorityClassName) {
		return fmt.Errorf("profile %q topology: workloadPriorityClassName %q is not a valid k8s label value", profileName, c.workloadPriorityClassName)
	}
	if c.podPriorityClassName != "" && !validLabelValue(c.podPriorityClassName) {
		return fmt.Errorf("profile %q topology: podPriorityClassName %q is not a valid k8s label value", profileName, c.podPriorityClassName)
	}
	if c.priorityTier != "" {
		if err := validEnum("priority", c.priorityTier, "default", "priority"); err != nil {
			return fmt.Errorf("profile %q topology: %w", profileName, err)
		}
	}
	if c.priorityTier == "priority" && c.lane == "elastic" {
		return fmt.Errorf("profile %q topology: priority=priority is not supported for lane=elastic; use explicit priority class names if needed", profileName)
	}
	if c.mode == "elastic" {
		if c.lane != "elastic" {
			return fmt.Errorf("profile %q topology: mode=elastic must route through lane=elastic, got lane=%q", profileName, c.lane)
		}
		if c.checkpointEvery == "" {
			return fmt.Errorf("profile %q topology: mode=elastic requires checkpoint/restart semantics (topology.checkpointEvery)", profileName)
		}
		if c.gpuClass == GPUClassH200141GB {
			return fmt.Errorf("profile %q topology: elastic jobs cannot request scarce %s", profileName, GPUClassH200141GB)
		}
		if c.placement != "" && c.placement != profile.PlacementUnconstrained {
			return fmt.Errorf("profile %q topology: mode=elastic must use unconstrained placement, got %q", profileName, c.placement)
		}
	}
	if c.lane == "elastic" && c.mode != "elastic" {
		return fmt.Errorf("profile %q topology: lane=elastic must use mode=elastic", profileName)
	}
	if c.lane == "eval" && c.gpuClass == GPUClassH200141GB {
		return fmt.Errorf("profile %q topology: eval lane cannot request scarce %s", profileName, GPUClassH200141GB)
	}
	if c.gpuClass == GPUClassH200141GB && c.lane != "" && c.lane != "large-memory" {
		return fmt.Errorf("profile %q topology: %s is reserved for lane=large-memory, got lane=%q", profileName, GPUClassH200141GB, c.lane)
	}
	return nil
}

func (c contract) queueName() string {
	if c.queue != "" {
		return c.queue
	}
	if c.team == "" && c.lane == "" {
		return ""
	}
	return SharedGPUQueueName
}

func (o Options) hasValues() bool {
	return o.Team != "" || o.Lane != "" || o.Mode != "" || o.Placement != "" ||
		o.Shape != "" || o.GPUClass != "" || o.CheckpointEvery != "" || o.QueueName != "" ||
		o.WorkloadPriorityClassName != "" || o.PodPriorityClassName != "" || o.PriorityTier != "" ||
		o.DisableKueueTopologyAnnotations || o.DisableDefaultPriorities
}

func normalizeLabelValue(v string) string {
	v = strings.TrimSpace(strings.ToLower(v))
	v = strings.ReplaceAll(v, "_", "-")
	v = strings.ReplaceAll(v, " ", "-")
	return v
}

func validLabelValue(v string) bool {
	return len(v) <= 63 && labelValueRE.MatchString(v)
}

func validEnum(name, got string, allowed ...string) error {
	if got == "" {
		return nil
	}
	for _, v := range allowed {
		if got == v {
			return nil
		}
	}
	return fmt.Errorf("%s=%q is invalid (allowed: %s)", name, got, strings.Join(allowed, "|"))
}
