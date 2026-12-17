// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package kueueapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	GPUResource             = "gpu.nvidia.com"
	GPUResourceDevicePlugin = "nvidia.com/gpu"
)

var GPUResourceNames = []string{GPUResource, GPUResourceDevicePlugin}

func isGPUResource(name string) bool {
	for _, n := range GPUResourceNames {
		if name == n {
			return true
		}
	}
	return false
}

type Quantity struct {
	raw string
}

func (q *Quantity) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		q.raw = s
		return nil
	}
	var n int64
	if err := json.Unmarshal(data, &n); err == nil {
		q.raw = strconv.FormatInt(n, 10)
		return nil
	}
	var f float64
	if err := json.Unmarshal(data, &f); err != nil {
		return err
	}
	q.raw = strconv.FormatFloat(f, 'f', -1, 64)
	return nil
}

func (q Quantity) Empty() bool {
	return strings.TrimSpace(q.raw) == ""
}

func (q Quantity) Positive() bool {
	v := strings.TrimSpace(q.raw)
	if v == "" {
		return false
	}
	parsed, err := resource.ParseQuantity(v)
	if err != nil {
		return false
	}
	return parsed.Sign() > 0
}

func (q Quantity) Int64() int64 {
	v := strings.TrimSpace(q.raw)
	if v == "" {
		return 0
	}
	parsed, err := resource.ParseQuantity(v)
	if err != nil {
		return 0
	}
	return parsed.Value()
}

type Condition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type LocalQueueList struct {
	Items []LocalQueue `json:"items"`
}

type LocalQueue struct {
	Metadata struct {
		Name      string            `json:"name"`
		Namespace string            `json:"namespace"`
		Labels    map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		ClusterQueue string `json:"clusterQueue"`
	} `json:"spec"`
	Status struct {
		PendingWorkloads   int         `json:"pendingWorkloads"`
		AdmittedWorkloads  int         `json:"admittedWorkloads"`
		ReservingWorkloads int         `json:"reservingWorkloads"`
		Conditions         []Condition `json:"conditions"`
	} `json:"status"`
}

type ClusterQueueList struct {
	Items []ClusterQueue `json:"items"`
}

type ClusterQueueResourceQuota struct {
	Name           string   `json:"name"`
	NominalQuota   Quantity `json:"nominalQuota"`
	BorrowingLimit Quantity `json:"borrowingLimit"`
}

type ClusterQueueFlavorQuota struct {
	Name      string                      `json:"name"`
	Resources []ClusterQueueResourceQuota `json:"resources"`
}

type ClusterQueueResourceGroup struct {
	CoveredResources []string                  `json:"coveredResources"`
	Flavors          []ClusterQueueFlavorQuota `json:"flavors"`
}

type ClusterQueue struct {
	Metadata struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		// Kueue v1beta1 used cohort; v1beta2 uses cohortName.
		Cohort         string                      `json:"cohort"`
		CohortName     string                      `json:"cohortName"`
		ResourceGroups []ClusterQueueResourceGroup `json:"resourceGroups"`
	} `json:"spec"`
	Status struct {
		Conditions         []Condition    `json:"conditions"`
		FlavorsReservation []FlavorStatus `json:"flavorsReservation"`
		FlavorsUsage       []FlavorStatus `json:"flavorsUsage"`
	} `json:"status"`
}

// ClusterQueueFromUnstructured validates the spec.resourceGroups structure of an
// unstructured ClusterQueue and decodes its cohort and resourceGroups using the
// same JSON quota types and borrowingLimit semantics as the CLI.
func ClusterQueueFromUnstructured(obj *unstructured.Unstructured) (ClusterQueue, error) {
	if obj == nil {
		return ClusterQueue{}, errors.New("ClusterQueue object is nil")
	}
	resourceGroups, found, err := unstructured.NestedSlice(obj.Object, "spec", "resourceGroups")
	if err != nil {
		return ClusterQueue{}, err
	}
	if found {
		for groupIndex, rawGroup := range resourceGroups {
			group, ok := rawGroup.(map[string]any)
			if !ok {
				return ClusterQueue{}, fmt.Errorf("spec.resourceGroups[%d] must be an object", groupIndex)
			}
			if _, _, err := unstructured.NestedStringSlice(group, "coveredResources"); err != nil {
				return ClusterQueue{}, err
			}
			rawFlavors, flavorsFound, err := unstructured.NestedSlice(group, "flavors")
			if err != nil {
				return ClusterQueue{}, err
			}
			if !flavorsFound {
				continue
			}
			for flavorIndex, rawFlavor := range rawFlavors {
				flavor, ok := rawFlavor.(map[string]any)
				if !ok {
					return ClusterQueue{}, fmt.Errorf("spec.resourceGroups[%d].flavors[%d] must be an object", groupIndex, flavorIndex)
				}
				name, nameFound, err := unstructured.NestedString(flavor, "name")
				if err != nil {
					return ClusterQueue{}, err
				}
				if !nameFound || strings.TrimSpace(name) == "" {
					return ClusterQueue{}, fmt.Errorf("spec.resourceGroups[%d].flavors[%d].name is required", groupIndex, flavorIndex)
				}
			}
		}
	}

	rawSpec := map[string]any{}
	if spec, specFound, err := unstructured.NestedMap(obj.Object, "spec"); err != nil {
		return ClusterQueue{}, err
	} else if specFound {
		if v, ok := spec["cohort"]; ok {
			rawSpec["cohort"] = v
		}
		if v, ok := spec["cohortName"]; ok {
			rawSpec["cohortName"] = v
		}
		if found {
			rawSpec["resourceGroups"] = resourceGroups
		}
	}

	data, err := json.Marshal(map[string]any{"spec": rawSpec})
	if err != nil {
		return ClusterQueue{}, fmt.Errorf("marshal ClusterQueue spec: %w", err)
	}
	var cq ClusterQueue
	if err := json.Unmarshal(data, &cq); err != nil {
		return ClusterQueue{}, fmt.Errorf("decode ClusterQueue spec: %w", err)
	}
	cq.Metadata.Name = obj.GetName()
	for gi := range cq.Spec.ResourceGroups {
		for ci := range cq.Spec.ResourceGroups[gi].CoveredResources {
			cq.Spec.ResourceGroups[gi].CoveredResources[ci] = strings.TrimSpace(cq.Spec.ResourceGroups[gi].CoveredResources[ci])
		}
		for fi := range cq.Spec.ResourceGroups[gi].Flavors {
			cq.Spec.ResourceGroups[gi].Flavors[fi].Name = strings.TrimSpace(cq.Spec.ResourceGroups[gi].Flavors[fi].Name)
			for ri := range cq.Spec.ResourceGroups[gi].Flavors[fi].Resources {
				cq.Spec.ResourceGroups[gi].Flavors[fi].Resources[ri].Name = strings.TrimSpace(cq.Spec.ResourceGroups[gi].Flavors[fi].Resources[ri].Name)
			}
		}
	}
	return cq, nil
}

func (rg ClusterQueueResourceGroup) CoversResource(resourceName string) bool {
	for _, covered := range rg.CoveredResources {
		if strings.TrimSpace(covered) == resourceName {
			return true
		}
	}
	for _, f := range rg.Flavors {
		for _, r := range f.Resources {
			if strings.TrimSpace(r.Name) == resourceName {
				return true
			}
		}
	}
	return false
}

// FlavorCanAdmitResource reports whether flavor f in resource group rg can admit
// required units of resourceName. When f declares no per-resource quota entries,
// it falls back to rg.CoveredResources.
func (cq ClusterQueue) FlavorCanAdmitResource(rg ClusterQueueResourceGroup, f ClusterQueueFlavorQuota, resourceName string, required int64) bool {
	if len(f.Resources) == 0 {
		for _, covered := range rg.CoveredResources {
			if strings.TrimSpace(covered) == resourceName {
				return true
			}
		}
		return false
	}
	cap, ok := gpuCapacityForFlavor(f, resourceName, cq.Cohort() != "")
	if !ok {
		return false
	}
	return cap.CanAdmit(required)
}

func (cq ClusterQueue) FlavorCoversResource(rg ClusterQueueResourceGroup, f ClusterQueueFlavorQuota, resourceName string) bool {
	return cq.FlavorCanAdmitResource(rg, f, resourceName, 1)
}

func (cq ClusterQueue) Cohort() string {
	if strings.TrimSpace(cq.Spec.CohortName) != "" {
		return strings.TrimSpace(cq.Spec.CohortName)
	}
	return strings.TrimSpace(cq.Spec.Cohort)
}

type FlavorStatus struct {
	Name      string `json:"name"`
	Resources []struct {
		Name     string   `json:"name"`
		Total    Quantity `json:"total"`
		Borrowed Quantity `json:"borrowed"`
	} `json:"resources"`
}

func (cq ClusterQueue) HasResourceFlavor(flavor string) bool {
	if flavor == "" {
		return false
	}
	for _, rg := range cq.Spec.ResourceGroups {
		for _, f := range rg.Flavors {
			if f.Name == flavor {
				return true
			}
		}
	}
	return false
}

func (cq ClusterQueue) NominalGPU(flavor string) (int64, bool) {
	if flavor == "" {
		var total int64
		var found bool
		for _, rg := range cq.Spec.ResourceGroups {
			for _, f := range rg.Flavors {
				for _, r := range f.Resources {
					if isGPUResource(r.Name) {
						total += r.NominalQuota.Int64()
						found = true
					}
				}
			}
		}
		return total, found
	}
	for _, rg := range cq.Spec.ResourceGroups {
		for _, f := range rg.Flavors {
			if f.Name != flavor {
				continue
			}
			var total int64
			var found bool
			for _, r := range f.Resources {
				if isGPUResource(r.Name) {
					total += r.NominalQuota.Int64()
					found = true
				}
			}
			if found {
				return total, true
			}
		}
	}
	return 0, false
}

type ResourceCapacity struct {
	Limit     int64
	Unbounded bool
}

func (c ResourceCapacity) HasCapacity() bool {
	return c.Unbounded || c.Limit > 0
}

func (c ResourceCapacity) CanAdmit(requested int64) bool {
	if requested <= 0 {
		return true
	}
	return c.Unbounded || c.Limit >= requested
}

// EvaluateQuotaCapacity computes the effective capacity of a Kueue resource quota entry.
// When borrowingLimit is omitted (nil) and hasCohort is true, borrowing is unbounded within the cohort.
// An explicit borrowingLimit of 0 disables borrowing even in a cohort.
func EvaluateQuotaCapacity(nominal int64, borrowingLimit *int64, hasCohort bool) ResourceCapacity {
	if borrowingLimit == nil {
		if hasCohort {
			return ResourceCapacity{Limit: nominal, Unbounded: true}
		}
		return ResourceCapacity{Limit: nominal}
	}
	return ResourceCapacity{Limit: nominal + *borrowingLimit}
}

func capacityGreater(a, b ResourceCapacity) bool {
	if a.Unbounded != b.Unbounded {
		return a.Unbounded
	}
	return a.Limit > b.Limit
}

func (cq ClusterQueue) GPUCapacity(flavor, resourceName string) (ResourceCapacity, bool) {
	return cq.gpuCapacity(flavor, resourceName, cq.Cohort() != "")
}

// MaxGPUCapacity returns the largest bounded integer GPU capacity (nominalQuota
// plus any explicit borrowingLimit) for callers that interpret the returned
// int64 as a hard upper bound. Use GPUCapacity to distinguish unbounded cohort
// borrowing.
func (cq ClusterQueue) MaxGPUCapacity(flavor, resourceName string) (int64, bool) {
	cap, ok := cq.gpuCapacity(flavor, resourceName, false)
	if !ok {
		return 0, false
	}
	return cap.Limit, true
}

func (cq ClusterQueue) gpuCapacity(flavor, resourceName string, hasCohort bool) (ResourceCapacity, bool) {
	if flavor == "" {
		var best ResourceCapacity
		var found bool
		for _, rg := range cq.Spec.ResourceGroups {
			for _, f := range rg.Flavors {
				cap, ok := gpuCapacityForFlavor(f, resourceName, hasCohort)
				if !ok {
					continue
				}
				if !found || capacityGreater(cap, best) {
					best = cap
				}
				found = true
			}
		}
		return best, found
	}
	for _, rg := range cq.Spec.ResourceGroups {
		for _, f := range rg.Flavors {
			if f.Name != flavor {
				continue
			}
			if cap, ok := gpuCapacityForFlavor(f, resourceName, hasCohort); ok {
				return cap, true
			}
		}
	}
	return ResourceCapacity{}, false
}

func (cq ClusterQueue) BestGPUFlavor(allowedFlavors map[string]bool, resourceName string) (string, ResourceCapacity, bool) {
	return cq.bestGPUFlavor(allowedFlavors, resourceName, cq.Cohort() != "")
}

// BestGPUFlavorFor preserves bounded integer selection (nominalQuota plus any
// explicit borrowingLimit) for callers that treat the returned int64 as a hard
// maximum. Use BestGPUFlavor for ResourceCapacity-aware selection.
func (cq ClusterQueue) BestGPUFlavorFor(allowedFlavors map[string]bool, resourceName string) (string, int64, bool) {
	name, cap, ok := cq.bestGPUFlavor(allowedFlavors, resourceName, false)
	if !ok {
		return "", 0, false
	}
	return name, cap.Limit, true
}

func (cq ClusterQueue) bestGPUFlavor(allowedFlavors map[string]bool, resourceName string, hasCohort bool) (string, ResourceCapacity, bool) {
	type candidate struct {
		name string
		cap  ResourceCapacity
	}
	var candidates []candidate
	for _, rg := range cq.Spec.ResourceGroups {
		for _, f := range rg.Flavors {
			if allowedFlavors != nil && !allowedFlavors[f.Name] {
				continue
			}
			cap, ok := gpuCapacityForFlavor(f, resourceName, hasCohort)
			if !ok || !cap.HasCapacity() {
				continue
			}
			candidates = append(candidates, candidate{name: f.Name, cap: cap})
		}
	}
	if len(candidates) == 0 {
		return "", ResourceCapacity{}, false
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].cap != candidates[j].cap {
			return capacityGreater(candidates[i].cap, candidates[j].cap)
		}
		return candidates[i].name < candidates[j].name
	})
	return candidates[0].name, candidates[0].cap, true
}

func gpuCapacityForFlavor(f ClusterQueueFlavorQuota, resourceName string, hasCohort bool) (ResourceCapacity, bool) {
	var total ResourceCapacity
	var found bool
	for _, r := range f.Resources {
		name := strings.TrimSpace(r.Name)
		if (resourceName == "" && isGPUResource(name)) || name == resourceName {
			var borrowing *int64
			if !r.BorrowingLimit.Empty() {
				b := r.BorrowingLimit.Int64()
				borrowing = &b
			}
			cap := EvaluateQuotaCapacity(r.NominalQuota.Int64(), borrowing, hasCohort)
			total.Limit += cap.Limit
			total.Unbounded = total.Unbounded || cap.Unbounded
			found = true
		}
	}
	return total, found
}

func (cq ClusterQueue) StatusGPU(statuses []FlavorStatus, flavor string) (total, borrowed int64, ok bool) {
	if flavor == "" {
		for _, f := range statuses {
			for _, r := range f.Resources {
				if isGPUResource(r.Name) {
					total += r.Total.Int64()
					borrowed += r.Borrowed.Int64()
					ok = true
				}
			}
		}
		return total, borrowed, ok
	}
	for _, f := range statuses {
		if f.Name != flavor {
			continue
		}
		for _, r := range f.Resources {
			if isGPUResource(r.Name) {
				total += r.Total.Int64()
				borrowed += r.Borrowed.Int64()
				ok = true
			}
		}
		if ok {
			return total, borrowed, true
		}
	}
	return 0, 0, false
}

func SelectorValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, value := range m {
		if strings.TrimSpace(value) != "" {
			out = append(out, strings.TrimSpace(value))
		}
	}
	return out
}

type ResourceFlavor struct {
	Metadata struct {
		Name        string            `json:"name"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		NodeLabels   map[string]string `json:"nodeLabels"`
		NodeTaints   []Taint           `json:"nodeTaints"`
		Tolerations  []Toleration      `json:"tolerations"`
		TopologyName string            `json:"topologyName"`
	} `json:"spec"`
}

type Taint struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Effect string `json:"effect"`
}

type Toleration struct {
	Key      string `json:"key"`
	Operator string `json:"operator"`
	Value    string `json:"value"`
	Effect   string `json:"effect"`
}

func PendingCause(conditions []Condition) (reason, message string) {
	var quota, admitted, other Condition
	for _, c := range conditions {
		if c.Status == "True" {
			continue
		}
		switch c.Type {
		case "QuotaReserved":
			quota = c
		case "Admitted":
			admitted = c
		default:
			if other.Reason == "" && other.Message == "" {
				other = c
			}
		}
	}
	for _, c := range []Condition{quota, admitted, other} {
		if c.Reason != "" || c.Message != "" {
			return c.Reason, c.Message
		}
	}
	return "", ""
}
