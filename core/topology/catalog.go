// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package topology

import (
	"slices"
	"strings"

	"github.com/Azure/taugrid/core/workloadmeta"
)

const (
	LabelInstanceType       = "node.kubernetes.io/instance-type"
	LabelInstanceTypeLegacy = "beta.kubernetes.io/instance-type"
	LabelNVIDIAGPUProduct   = "nvidia.com/gpu.product"
)

type GPUCatalogEntry struct {
	GPUClass      string
	GPUSeries     string
	VMSizes       []string
	GPUProducts   []string
	IBDisplayName string
}

var gpuCatalog = []GPUCatalogEntry{
	{
		GPUClass:  GPUClassA104GB,
		GPUSeries: "nvads-a10-v5",
		VMSizes:   []string{"Standard_NV6ads_A10_v5"},
	},
	{
		GPUClass:  GPUClassA108GB,
		GPUSeries: "nvads-a10-v5",
		VMSizes:   []string{"Standard_NV12ads_A10_v5"},
	},
	{
		GPUClass:  GPUClassA1012GB,
		GPUSeries: "nvads-a10-v5",
		VMSizes:   []string{"Standard_NV18ads_A10_v5"},
	},
	{
		GPUClass:  GPUClassA1024GB,
		GPUSeries: "nvads-a10-v5",
		VMSizes:   []string{"Standard_NV36ads_A10_v5", "Standard_NV36adms_A10_v5", "Standard_NV72ads_A10_v5"},
	},
	{
		GPUClass:    GPUClassA10040GB,
		GPUSeries:   "nd-a100-v4",
		VMSizes:     []string{"Standard_ND96asr_v4"},
		GPUProducts: []string{"NVIDIA-A100-SXM4-40GB"},
	},
	{
		GPUClass:  GPUClassA10080GB,
		GPUSeries: "nc24ads-a100-v4",
		VMSizes:   []string{"Standard_NC24ads_A100_v4"},
	},
	{
		GPUClass:  GPUClassA10080GB,
		GPUSeries: "nc-a100-v4",
		VMSizes:   []string{"Standard_NC48ads_A100_v4", "Standard_NC96ads_A100_v4"},
	},
	{
		GPUClass:      GPUClassA10080GB,
		GPUSeries:     "ndm-a100-v4",
		VMSizes:       []string{"Standard_ND96amsr_A100_v4"},
		GPUProducts:   []string{"NVIDIA-A100-SXM4-80GB"},
		IBDisplayName: "A100",
	},
	{
		GPUClass:      GPUClassH10080GB,
		GPUSeries:     "nd-h100-v5",
		VMSizes:       []string{"Standard_ND96isr_H100_v5"},
		GPUProducts:   []string{"NVIDIA-H100-80GB-HBM3"},
		IBDisplayName: "H100",
	},
	{
		GPUClass:    GPUClassH10095GB,
		GPUSeries:   "nc-h100-v5",
		VMSizes:     []string{"Standard_NC40ads_H100_v5", "Standard_NC80adis_H100_v5"},
		GPUProducts: []string{"NVIDIA-H100-NVL"},
	},
	{
		GPUClass:  GPUClassH10095GB,
		GPUSeries: "ncc-h100-v5",
		VMSizes:   []string{"Standard_NCC40ads_H100_v5"},
	},
	{
		GPUClass:      GPUClassH200141GB,
		GPUSeries:     "nd-h200-v5",
		VMSizes:       []string{"Standard_ND96isr_H200_v5"},
		GPUProducts:   []string{"NVIDIA-H200"},
		IBDisplayName: "H200",
	},
	{
		GPUClass:    GPUClassB200180GB,
		GPUProducts: []string{"NVIDIA-B200"},
	},
	{
		GPUClass:    GPUClassGB10,
		GPUProducts: []string{"NVIDIA-GB10"},
	},
	{
		GPUClass:      GPUClassGB200192GB,
		GPUSeries:     "nd-gb200-v6",
		VMSizes:       []string{"Standard_ND96isr_GB200_v6", "Standard_ND128isr_NDR_GB200_v6"},
		GPUProducts:   []string{"NVIDIA-GB200"},
		IBDisplayName: "GB200",
	},
	{
		GPUClass:    GPUClassGB300288GB,
		GPUSeries:   "nd-gb300-v6",
		VMSizes:     []string{"Standard_ND128isr_GB300_v6", "Standard_ND128isrG5_GB300_v6"},
		GPUProducts: []string{"NVIDIA-GB300"},
	},
}

func GPUCatalog() []GPUCatalogEntry {
	out := make([]GPUCatalogEntry, len(gpuCatalog))
	for i, entry := range gpuCatalog {
		out[i] = GPUCatalogEntry{
			GPUClass:      entry.GPUClass,
			GPUSeries:     entry.GPUSeries,
			VMSizes:       append([]string(nil), entry.VMSizes...),
			GPUProducts:   append([]string(nil), entry.GPUProducts...),
			IBDisplayName: entry.IBDisplayName,
		}
	}
	return out
}

func catalogSupportedGPUClasses() []string {
	classes := []string{GPUClassAny}
	for _, entry := range gpuCatalog {
		if entry.GPUClass == "" || slices.Contains(classes, entry.GPUClass) {
			continue
		}
		classes = append(classes, entry.GPUClass)
	}
	return classes
}

func ClassifyNodeLabels(nodeLabels map[string]string) (map[string]string, bool) {
	if len(nodeLabels) == 0 {
		return nil, false
	}
	vmSize := strings.TrimSpace(nodeLabels[LabelInstanceType])
	if vmSize == "" {
		vmSize = strings.TrimSpace(nodeLabels[LabelInstanceTypeLegacy])
	}
	if vmSize != "" {
		for _, entry := range gpuCatalog {
			if slices.Contains(entry.VMSizes, vmSize) {
				labels := map[string]string{
					workloadmeta.NodeLabelGPUClass: entry.GPUClass,
				}
				if entry.GPUSeries != "" {
					labels[ManagedGPUSeriesLabel] = entry.GPUSeries
				}
				return labels, true
			}
		}
	}
	product := strings.TrimSpace(nodeLabels[LabelNVIDIAGPUProduct])
	if product != "" {
		for _, entry := range gpuCatalog {
			if slices.Contains(entry.GPUProducts, product) {
				return map[string]string{
					workloadmeta.NodeLabelGPUClass: entry.GPUClass,
				}, true
			}
		}
	}
	return nil, false
}

func IBCapableSKU(instanceType string) (string, bool) {
	needle := strings.ToLower(strings.TrimSpace(instanceType))
	if needle == "" {
		return "", false
	}
	for _, entry := range gpuCatalog {
		if entry.IBDisplayName == "" {
			continue
		}
		for _, vmSize := range entry.VMSizes {
			if strings.ToLower(vmSize) == needle {
				return entry.IBDisplayName, true
			}
		}
	}
	return "", false
}
