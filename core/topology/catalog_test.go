// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package topology

import (
	"reflect"
	"testing"

	"github.com/Azure/taugrid/core/workloadmeta"
)

func TestClassifyNodeLabels(t *testing.T) {
	tests := []struct {
		name      string
		labels    map[string]string
		want      map[string]string
		wantMatch bool
	}{
		{
			name:   "aks h200 vm size",
			labels: map[string]string{LabelInstanceType: "Standard_ND96isr_H200_v5"},
			want: map[string]string{
				ManagedGPUSeriesLabel:          "nd-h200-v5",
				workloadmeta.NodeLabelGPUClass: GPUClassH200141GB,
			},
			wantMatch: true,
		},
		{
			name:   "aks vm size takes precedence over gfd product",
			labels: map[string]string{LabelInstanceType: "Standard_NC40ads_H100_v5", LabelNVIDIAGPUProduct: "NVIDIA-H100-NVL"},
			want: map[string]string{
				ManagedGPUSeriesLabel:          "nc-h100-v5",
				workloadmeta.NodeLabelGPUClass: GPUClassH10095GB,
			},
			wantMatch: true,
		},
		{
			name:      "external b200 gfd product",
			labels:    map[string]string{LabelNVIDIAGPUProduct: "NVIDIA-B200"},
			want:      map[string]string{workloadmeta.NodeLabelGPUClass: GPUClassB200180GB},
			wantMatch: true,
		},
		{
			name:      "external gb10 spark gfd product",
			labels:    map[string]string{LabelNVIDIAGPUProduct: "NVIDIA-GB10"},
			want:      map[string]string{workloadmeta.NodeLabelGPUClass: GPUClassGB10},
			wantMatch: true,
		},
		{
			name:      "external gb200 gfd product",
			labels:    map[string]string{LabelNVIDIAGPUProduct: "NVIDIA-GB200"},
			want:      map[string]string{workloadmeta.NodeLabelGPUClass: GPUClassGB200192GB},
			wantMatch: true,
		},
		{
			name:      "cpu node does not match",
			labels:    map[string]string{LabelInstanceType: "Standard_D8ds_v6"},
			wantMatch: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, matched := ClassifyNodeLabels(tt.labels)
			if matched != tt.wantMatch {
				t.Fatalf("ClassifyNodeLabels() matched = %v, want %v (labels=%v)", matched, tt.wantMatch, got)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ClassifyNodeLabels() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestCatalogIBCapableSKU(t *testing.T) {
	for _, tt := range []struct {
		instanceType string
		wantSKU      string
		wantOK       bool
	}{
		{"Standard_ND96isr_H200_v5", "H200", true},
		{"standard_nd96isr_h100_v5", "H100", true},
		{"Standard_ND96amsr_A100_v4", "A100", true},
		{"Standard_ND96isr_GB200_v6", "GB200", true},
		{"Standard_NC96ads_H100_v5", "", false},
		{"", "", false},
	} {
		got, ok := IBCapableSKU(tt.instanceType)
		if ok != tt.wantOK || got != tt.wantSKU {
			t.Fatalf("IBCapableSKU(%q) = (%q, %v), want (%q, %v)", tt.instanceType, got, ok, tt.wantSKU, tt.wantOK)
		}
	}
}
