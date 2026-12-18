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
		req       int64
		wantAdmit bool
	}{
		{"a100-omitted", ResourceCapacity{0, true}, true, 8, true},
		{"h200-null", ResourceCapacity{0, true}, true, 8, true},
		{"h100-zero-str", ResourceCapacity{0, false}, false, 1, false},
		{"h100-zero-num", ResourceCapacity{0, false}, false, 1, false},
		{"a100-partial-omitted", ResourceCapacity{4, true}, true, 8, true},
		{"a100-partial-zero", ResourceCapacity{4, false}, true, 8, false},
	} {
		got, ok := cq.GPUCapacity(tc.flavor, GPUResourceDevicePlugin)
		if !ok || got != tc.wantCap || got.HasCapacity() != tc.wantHas || got.CanAdmit(tc.req) != tc.wantAdmit {
			t.Errorf("%s: GPUCapacity=(%+v,%v) has=%v admit(%d)=%v", tc.flavor, got, ok, got.HasCapacity(), tc.req, got.CanAdmit(tc.req))
		}
	}
	if f, cap, ok := cq.BestGPUFlavor(map[string]bool{"a100-omitted": true}, GPUResourceDevicePlugin); !ok || f != "a100-omitted" || !cap.Unbounded {
		t.Fatalf("BestGPUFlavor(a100-omitted) = (%q, %+v, %v)", f, cap, ok)
	}
	if f, cap, ok := cq.BestGPUFlavor(map[string]bool{"h100-zero-str": true, "h100-zero-num": true}, GPUResourceDevicePlugin); ok {
		t.Fatalf("BestGPUFlavor(explicit zero) = (%q, %+v, %v), want false", f, cap, ok)
	}
	noCohort := clusterQueueFrom(t, `{"spec":{"resourceGroups":[{"flavors":[{"name":"a100-omitted","resources":[{"name":"nvidia.com/gpu","nominalQuota":"0"}]}]}]}}`)
	if got, ok := noCohort.GPUCapacity("a100-omitted", GPUResourceDevicePlugin); !ok || got.HasCapacity() || got.Unbounded {
		t.Fatalf("non-cohort GPUCapacity = (%+v, %v), want bounded zero", got, ok)
	}
}

func TestLegacyIntegerCapacityMethodsPreserveCohortAdmissionSemantics(t *testing.T) {
	cq := clusterQueueFrom(t, `{"spec":{"cohortName":"shared-cohort","resourceGroups":[{"flavors":[
      {"name":"unbounded-zero","resources":[{"name":"nvidia.com/gpu","nominalQuota":"0"}]},
      {"name":"unbounded-small","resources":[{"name":"nvidia.com/gpu","nominalQuota":"1"}]},
      {"name":"bounded-large","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8","borrowingLimit":"0"}]},
      {"name":"b-unbounded-eight","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8"}]},
      {"name":"a-bounded-eight","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8","borrowingLimit":"0"}]},
      {"name":"bounded-borrow","resources":[{"name":"nvidia.com/gpu","nominalQuota":"4","borrowingLimit":"6"}]}
    ]}]}}`)

	for _, tc := range []struct {
		name           string
		allowed        map[string]bool
		wantLegacyName string
		wantLegacyCap  int64
		wantLegacyOK   bool
		wantCapName    string
		wantCap        ResourceCapacity
		wantCapOK      bool
	}{
		{
			name:           "bounded larger limit beats smaller unbounded for legacy callers",
			allowed:        map[string]bool{"unbounded-small": true, "bounded-large": true},
			wantLegacyName: "bounded-large",
			wantLegacyCap:  8,
			wantLegacyOK:   true,
			wantCapName:    "unbounded-small",
			wantCap:        ResourceCapacity{Limit: 1, Unbounded: true},
			wantCapOK:      true,
		},
		{
			name:           "zero-nominal omitted borrowing skipped by legacy caller",
			allowed:        map[string]bool{"unbounded-zero": true},
			wantLegacyName: "",
			wantLegacyCap:  0,
			wantLegacyOK:   false,
			wantCapName:    "unbounded-zero",
			wantCap:        ResourceCapacity{Limit: 0, Unbounded: true},
			wantCapOK:      true,
		},
		{
			name:           "equal limit tie-breaks alphabetically for legacy and prefers unbounded for ResourceCapacity",
			allowed:        map[string]bool{"b-unbounded-eight": true, "a-bounded-eight": true},
			wantLegacyName: "a-bounded-eight",
			wantLegacyCap:  8,
			wantLegacyOK:   true,
			wantCapName:    "b-unbounded-eight",
			wantCap:        ResourceCapacity{Limit: 8, Unbounded: true},
			wantCapOK:      true,
		},
		{
			name:           "explicit borrowingLimit included in legacy ranking",
			allowed:        nil,
			wantLegacyName: "bounded-borrow",
			wantLegacyCap:  10,
			wantLegacyOK:   true,
			wantCapName:    "b-unbounded-eight",
			wantCap:        ResourceCapacity{Limit: 8, Unbounded: true},
			wantCapOK:      true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotName, gotCap, gotOK := cq.BestGPUFlavorFor(tc.allowed, GPUResourceDevicePlugin)
			if gotName != tc.wantLegacyName || gotCap != tc.wantLegacyCap || gotOK != tc.wantLegacyOK {
				t.Errorf("BestGPUFlavorFor = (%q, %d, %v), want (%q, %d, %v)",
					gotName, gotCap, gotOK, tc.wantLegacyName, tc.wantLegacyCap, tc.wantLegacyOK)
			}
			capName, capVal, capOK := cq.BestGPUFlavor(tc.allowed, GPUResourceDevicePlugin)
			if capName != tc.wantCapName || capVal != tc.wantCap || capOK != tc.wantCapOK {
				t.Errorf("BestGPUFlavor = (%q, %+v, %v), want (%q, %+v, %v)",
					capName, capVal, capOK, tc.wantCapName, tc.wantCap, tc.wantCapOK)
			}
		})
	}

	for _, tc := range []struct {
		name      string
		raw       string
		wantMax   int64
		wantMaxOK bool
		wantCap   ResourceCapacity
		wantCapOK bool
	}{
		{
			name: "unpinned MaxGPUCapacity returns largest integer limit despite smaller unbounded flavor",
			raw: `{"spec":{"cohortName":"shared-cohort","resourceGroups":[{"flavors":[
              {"name":"unbounded-small","resources":[{"name":"nvidia.com/gpu","nominalQuota":"1"}]},
              {"name":"bounded-large","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8","borrowingLimit":"0"}]}
            ]}]}}`,
			wantMax:   8,
			wantMaxOK: true,
			wantCap:   ResourceCapacity{Limit: 1, Unbounded: true},
			wantCapOK: true,
		},
		{
			name: "unpinned MaxGPUCapacity reports zero when only zero-nominal unbounded flavor exists",
			raw: `{"spec":{"cohortName":"shared-cohort","resourceGroups":[{"flavors":[
              {"name":"unbounded-zero","resources":[{"name":"nvidia.com/gpu","nominalQuota":"0"}]}
            ]}]}}`,
			wantMax:   0,
			wantMaxOK: true,
			wantCap:   ResourceCapacity{Limit: 0, Unbounded: true},
			wantCapOK: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := clusterQueueFrom(t, tc.raw)
			if got, ok := q.MaxGPUCapacity("", GPUResourceDevicePlugin); got != tc.wantMax || ok != tc.wantMaxOK {
				t.Errorf("MaxGPUCapacity(\"\") = (%d, %v), want (%d, %v)", got, ok, tc.wantMax, tc.wantMaxOK)
			}
			if got, ok := q.GPUCapacity("", GPUResourceDevicePlugin); got != tc.wantCap || ok != tc.wantCapOK {
				t.Errorf("GPUCapacity(\"\") = (%+v, %v), want (%+v, %v)", got, ok, tc.wantCap, tc.wantCapOK)
			}
		})
	}
}

func TestClusterQueueFromUnstructuredSharesQuotaAndValidationContract(t *testing.T) {
	flavor := func(name string, quota map[string]any) map[string]any {
		if quota == nil {
			return map[string]any{"name": name}
		}
		quota["name"] = GPUResourceDevicePlugin
		return map[string]any{"name": name, "resources": []any{quota}}
	}
	rawObj := map[string]any{
		"apiVersion": "kueue.x-k8s.io/v1beta2",
		"kind":       "ClusterQueue",
		"metadata":   map[string]any{"name": "shared-cq"},
		"spec": map[string]any{
			"cohort": "legacy-cohort",
			"resourceGroups": []any{map[string]any{
				"coveredResources": []any{GPUResourceDevicePlugin},
				"flavors": []any{
					flavor("a100-omitted", map[string]any{"nominalQuota": "0"}),
					flavor("h200-null", map[string]any{"nominalQuota": "0", "borrowingLimit": nil}),
					flavor("h100-zero-str", map[string]any{"nominalQuota": "0", "borrowingLimit": "0"}),
					flavor("h100-zero-num", map[string]any{"nominalQuota": int64(0), "borrowingLimit": int64(0)}),
					flavor("a100-capped", map[string]any{"nominalQuota": "2", "borrowingLimit": "6"}),
					flavor("covered-fallback", nil),
				},
			}},
		},
		"status": map[string]any{"conditions": "not-a-slice"}, // malformed status must not break spec decode
	}
	fromU, err := ClusterQueueFromUnstructured(&unstructured.Unstructured{Object: rawObj})
	if err != nil || fromU.Cohort() != "legacy-cohort" {
		t.Fatalf("ClusterQueueFromUnstructured = (cohort=%q, err=%v)", fromU.Cohort(), err)
	}
	specJSON, err := json.Marshal(map[string]any{"metadata": rawObj["metadata"], "spec": rawObj["spec"]})
	if err != nil {
		t.Fatal(err)
	}
	fromJ := clusterQueueFrom(t, string(specJSON))
	rg := fromU.Spec.ResourceGroups[0]
	for i, tc := range []struct {
		flavor             string
		admit8, admit9, eq bool
	}{
		{"a100-omitted", true, true, true},
		{"h200-null", true, true, true},
		{"h100-zero-str", false, false, true},
		{"h100-zero-num", false, false, true},
		{"a100-capped", true, false, true},
		{"covered-fallback", true, true, false},
	} {
		if fromU.FlavorCanAdmitResource(rg, rg.Flavors[i], GPUResourceDevicePlugin, 8) != tc.admit8 ||
			fromU.FlavorCanAdmitResource(rg, rg.Flavors[i], GPUResourceDevicePlugin, 9) != tc.admit9 {
			t.Errorf("%s: FlavorCanAdmitResource mismatch", tc.flavor)
		}
		if tc.eq {
			uCap, uOK := fromU.GPUCapacity(tc.flavor, GPUResourceDevicePlugin)
			jCap, jOK := fromJ.GPUCapacity(tc.flavor, GPUResourceDevicePlugin)
			if uOK != jOK || uCap != jCap {
				t.Errorf("%s: unstructured (%+v,%v) != JSON (%+v,%v)", tc.flavor, uCap, uOK, jCap, jOK)
			}
		}
	}
	if fromU.FlavorCanAdmitResource(rg, rg.Flavors[5], GPUResource, 1) {
		t.Fatal("covered-fallback unexpectedly admitted absent resource")
	}

	for _, tc := range []struct {
		obj     *unstructured.Unstructured
		wantErr string
	}{
		{nil, "nil"},
		{&unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"resourceGroups": []any{"bad"}}}}, "spec.resourceGroups[0] must be an object"},
		{&unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"resourceGroups": []any{map[string]any{"flavors": []any{"bad"}}}}}}, "spec.resourceGroups[0].flavors[0] must be an object"},
		{&unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"resourceGroups": []any{map[string]any{"flavors": []any{map[string]any{"name": "  "}}}}}}}, "spec.resourceGroups[0].flavors[0].name is required"},
	} {
		if _, err := ClusterQueueFromUnstructured(tc.obj); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("ClusterQueueFromUnstructured err = %v, want %q", err, tc.wantErr)
		}
	}
}
