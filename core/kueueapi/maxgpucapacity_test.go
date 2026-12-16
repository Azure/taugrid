// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package kueueapi

import (
	"encoding/json"
	"testing"
)

func clusterQueueFrom(t *testing.T, raw string) ClusterQueue {
	t.Helper()
	var cq ClusterQueue
	if err := json.Unmarshal([]byte(raw), &cq); err != nil {
		t.Fatalf("unmarshal ClusterQueue: %v", err)
	}
	return cq
}

func gpuFlavors(t *testing.T, quotas map[string]string) ClusterQueue {
	t.Helper()
	raw := `{"spec":{"resourceGroups":[{"flavors":[`
	first := true
	for name, quota := range quotas {
		if !first {
			raw += ","
		}
		first = false
		raw += `{"name":"` + name + `","resources":[{"name":"nvidia.com/gpu","nominalQuota":"` + quota + `"}]}`
	}
	raw += `]}]}}`
	return clusterQueueFrom(t, raw)
}

func TestMaxGPUCapacityUnpinnedReportsLargestFlavorNotSum(t *testing.T) {
	cq := gpuFlavors(t, map[string]string{"a100": "8", "h100": "24", "h200": "16"})
	got, ok := cq.MaxGPUCapacity("", "nvidia.com/gpu")
	if !ok {
		t.Fatal("MaxGPUCapacity reported no GPU quota for a queue that has three GPU flavors")
	}
	if got != 24 {
		t.Errorf("MaxGPUCapacity(\"\") = %d, want 24 (largest flavor, not the 48 sum)", got)
	}
}

func TestMaxGPUCapacityNoFlavorsOrNoGPUResource(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"no resource groups", `{"spec":{}}`},
		{"empty flavor list", `{"spec":{"resourceGroups":[{"flavors":[]}]}}`},
		{
			"flavors without GPU resources",
			`{"spec":{"resourceGroups":[{"flavors":[{"name":"cpu","resources":[{"name":"cpu","nominalQuota":"100"}]}]}]}}`,
		},
	} {
		cq := clusterQueueFrom(t, tc.raw)
		if got, ok := cq.MaxGPUCapacity("", "nvidia.com/gpu"); ok || got != 0 {
			t.Errorf("%s: MaxGPUCapacity(\"\") = (%d, %v), want (0, false)", tc.name, got, ok)
		}
	}
}

func TestMaxGPUCapacityNamedFlavorIgnoresOtherFlavors(t *testing.T) {
	cq := gpuFlavors(t, map[string]string{"a100": "8", "h100": "24"})
	if got, ok := cq.MaxGPUCapacity("a100", "nvidia.com/gpu"); !ok || got != 8 {
		t.Errorf("MaxGPUCapacity(\"a100\") = (%d, %v), want (8, true)", got, ok)
	}
	if got, ok := cq.MaxGPUCapacity("missing", "nvidia.com/gpu"); ok || got != 0 {
		t.Errorf("MaxGPUCapacity(\"missing\") = (%d, %v), want (0, false)", got, ok)
	}
}

func TestMaxGPUCapacityIncludesBorrowingLimitPerFlavor(t *testing.T) {
	cq := clusterQueueFrom(t, `{"spec":{"resourceGroups":[{"flavors":[
      {"name":"a100","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8","borrowingLimit":"4"}]},
      {"name":"h200","resources":[{"name":"nvidia.com/gpu","nominalQuota":"10"}]}
    ]}]}}`)
	if got, ok := cq.MaxGPUCapacity("", "nvidia.com/gpu"); !ok || got != 12 {
		t.Errorf("MaxGPUCapacity(\"\") = (%d, %v), want (12, true)", got, ok)
	}
}

func TestGPUCapacityDistinguishesOmittedCohortBorrowingLimitFromExplicitZero(t *testing.T) {
	cq := clusterQueueFrom(t, `{"spec":{"cohortName":"shared-cohort","resourceGroups":[{"flavors":[
      {"name":"a100-omitted","resources":[{"name":"nvidia.com/gpu","nominalQuota":"0"}]},
      {"name":"h200-null","resources":[{"name":"nvidia.com/gpu","nominalQuota":"0","borrowingLimit":null}]},
      {"name":"h100-zero-str","resources":[{"name":"nvidia.com/gpu","nominalQuota":"0","borrowingLimit":"0"}]},
      {"name":"h100-zero-num","resources":[{"name":"nvidia.com/gpu","nominalQuota":"0","borrowingLimit":0}]},
      {"name":"a100-partial-omitted","resources":[{"name":"nvidia.com/gpu","nominalQuota":"4"}]},
      {"name":"a100-partial-zero","resources":[{"name":"nvidia.com/gpu","nominalQuota":"4","borrowingLimit":"0"}]}
    ]}]}}`)

	for _, tc := range []struct {
		flavor    string
		wantCap   ResourceCapacity
		wantHas   bool
		wantAdmit int64
		canAdmit  bool
	}{
		{"a100-omitted", ResourceCapacity{Limit: 0, Unbounded: true}, true, 8, true},
		{"h200-null", ResourceCapacity{Limit: 0, Unbounded: true}, true, 8, true},
		{"h100-zero-str", ResourceCapacity{Limit: 0, Unbounded: false}, false, 1, false},
		{"h100-zero-num", ResourceCapacity{Limit: 0, Unbounded: false}, false, 1, false},
		{"a100-partial-omitted", ResourceCapacity{Limit: 4, Unbounded: true}, true, 8, true},
		{"a100-partial-zero", ResourceCapacity{Limit: 4, Unbounded: false}, true, 8, false},
	} {
		got, ok := cq.GPUCapacity(tc.flavor, "nvidia.com/gpu")
		if !ok {
			t.Fatalf("GPUCapacity(%q) returned ok=false, want true", tc.flavor)
		}
		if got != tc.wantCap {
			t.Errorf("GPUCapacity(%q) = %+v, want %+v", tc.flavor, got, tc.wantCap)
		}
		if got.HasCapacity() != tc.wantHas {
			t.Errorf("GPUCapacity(%q).HasCapacity() = %v, want %v", tc.flavor, got.HasCapacity(), tc.wantHas)
		}
		if got.CanAdmit(tc.wantAdmit) != tc.canAdmit {
			t.Errorf("GPUCapacity(%q).CanAdmit(%d) = %v, want %v", tc.flavor, tc.wantAdmit, got.CanAdmit(tc.wantAdmit), tc.canAdmit)
		}
	}

	flavor, cap, ok := cq.BestGPUFlavor(map[string]bool{"a100-omitted": true}, "nvidia.com/gpu")
	if !ok || flavor != "a100-omitted" || !cap.Unbounded {
		t.Fatalf("BestGPUFlavor(a100-omitted) = (%q, %+v, %v), want unbounded a100-omitted", flavor, cap, ok)
	}
	if flavor, cap, ok := cq.BestGPUFlavor(map[string]bool{"h100-zero-str": true, "h100-zero-num": true}, "nvidia.com/gpu"); ok {
		t.Fatalf("BestGPUFlavor(explicit zero borrowingLimit) = (%q, %+v, %v), want false", flavor, cap, ok)
	}

	noCohort := clusterQueueFrom(t, `{"spec":{"resourceGroups":[{"flavors":[
      {"name":"a100-omitted","resources":[{"name":"nvidia.com/gpu","nominalQuota":"0"}]}
    ]}]}}`)
	got, ok := noCohort.GPUCapacity("a100-omitted", "nvidia.com/gpu")
	if !ok || got.HasCapacity() || got.Unbounded {
		t.Fatalf("non-cohort GPUCapacity(a100-omitted) = (%+v, %v), want bounded zero", got, ok)
	}
}
