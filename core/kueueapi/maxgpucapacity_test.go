// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package kueueapi

import (
	"encoding/json"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

func TestClusterQueueFromUnstructuredSharesQuotaAndValidationContract(t *testing.T) {
	rawObj := map[string]any{
		"apiVersion": "kueue.x-k8s.io/v1beta2",
		"kind":       "ClusterQueue",
		"metadata":   map[string]any{"name": "shared-cq"},
		"spec": map[string]any{
			"cohort": "legacy-cohort",
			"resourceGroups": []any{
				map[string]any{
					"coveredResources": []any{"nvidia.com/gpu"},
					"flavors": []any{
						map[string]any{
							"name": "a100-omitted",
							"resources": []any{
								map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "0"},
							},
						},
						map[string]any{
							"name": "h200-null",
							"resources": []any{
								map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "0", "borrowingLimit": nil},
							},
						},
						map[string]any{
							"name": "h100-zero-str",
							"resources": []any{
								map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "0", "borrowingLimit": "0"},
							},
						},
						map[string]any{
							"name": "h100-zero-num",
							"resources": []any{
								map[string]any{"name": "nvidia.com/gpu", "nominalQuota": int64(0), "borrowingLimit": int64(0)},
							},
						},
						map[string]any{
							"name": "a100-capped",
							"resources": []any{
								map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "2", "borrowingLimit": "6"},
							},
						},
						map[string]any{
							"name": "covered-fallback",
						},
					},
				},
			},
		},
		// Malformed status must not interfere with spec decoding.
		"status": map[string]any{"conditions": "not-a-slice"},
	}

	fromUnstructured, err := ClusterQueueFromUnstructured(&unstructured.Unstructured{Object: rawObj})
	if err != nil {
		t.Fatalf("ClusterQueueFromUnstructured() error = %v", err)
	}
	if fromUnstructured.Cohort() != "legacy-cohort" {
		t.Fatalf("Cohort() = %q, want legacy-cohort", fromUnstructured.Cohort())
	}

	// Verify exact parity with JSON unmarshaling (CLI path) on every flavor with resources.
	specJSON, err := json.Marshal(map[string]any{"metadata": rawObj["metadata"], "spec": rawObj["spec"]})
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}
	fromJSON := clusterQueueFrom(t, string(specJSON))

	rg := fromUnstructured.Spec.ResourceGroups[0]
	for i, tc := range []struct {
		flavor     string
		admit8     bool
		admit9     bool
		checkCapEq bool
	}{
		{"a100-omitted", true, true, true},
		{"h200-null", true, true, true},
		{"h100-zero-str", false, false, true},
		{"h100-zero-num", false, false, true},
		{"a100-capped", true, false, true},
		{"covered-fallback", true, true, false},
	} {
		if got := fromUnstructured.FlavorCanAdmitResource(rg, rg.Flavors[i], GPUResourceDevicePlugin, 8); got != tc.admit8 {
			t.Errorf("%s: FlavorCanAdmitResource(8) = %v, want %v", tc.flavor, got, tc.admit8)
		}
		if got := fromUnstructured.FlavorCanAdmitResource(rg, rg.Flavors[i], GPUResourceDevicePlugin, 9); got != tc.admit9 {
			t.Errorf("%s: FlavorCanAdmitResource(9) = %v, want %v", tc.flavor, got, tc.admit9)
		}
		if tc.checkCapEq {
			uCap, uOK := fromUnstructured.GPUCapacity(tc.flavor, GPUResourceDevicePlugin)
			jCap, jOK := fromJSON.GPUCapacity(tc.flavor, GPUResourceDevicePlugin)
			if uOK != jOK || uCap != jCap {
				t.Errorf("%s: unstructured GPUCapacity = (%+v, %v), JSON GPUCapacity = (%+v, %v)", tc.flavor, uCap, uOK, jCap, jOK)
			}
		}
	}
	if fromUnstructured.FlavorCanAdmitResource(rg, rg.Flavors[5], GPUResource, 1) {
		t.Fatal("covered-fallback unexpectedly admitted resource absent from coveredResources")
	}

	// Verify observer field validation errors are preserved.
	for _, tc := range []struct {
		name    string
		obj     *unstructured.Unstructured
		wantErr string
	}{
		{
			name:    "nil object",
			obj:     nil,
			wantErr: "nil",
		},
		{
			name: "non-object resource group",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"spec": map[string]any{"resourceGroups": []any{"bad"}},
			}},
			wantErr: "spec.resourceGroups[0] must be an object",
		},
		{
			name: "non-object flavor",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"spec": map[string]any{"resourceGroups": []any{map[string]any{"flavors": []any{"bad"}}}},
			}},
			wantErr: "spec.resourceGroups[0].flavors[0] must be an object",
		},
		{
			name: "empty flavor name",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"spec": map[string]any{"resourceGroups": []any{map[string]any{"flavors": []any{map[string]any{"name": "  "}}}}},
			}},
			wantErr: "spec.resourceGroups[0].flavors[0].name is required",
		},
	} {
		if _, err := ClusterQueueFromUnstructured(tc.obj); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: ClusterQueueFromUnstructured() err = %v, want substring %q", tc.name, err, tc.wantErr)
		}
	}
}
