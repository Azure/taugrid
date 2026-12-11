// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type fakeClusterInspectRunner struct {
	responses map[string]fakeInspectResponse
	calls     []string
}

type fakeInspectResponse struct {
	out string
	err error
}

func (f *fakeClusterInspectRunner) Raw(_ context.Context, args []string, _ []byte) (string, error) {
	key := strings.Join(args, " ")
	f.calls = append(f.calls, key)
	if resp, ok := f.responses[key]; ok {
		return resp.out, resp.err
	}
	return "", errors.New("unexpected kubectl call: " + key)
}

func TestCollectClusterInspectReportFullCluster(t *testing.T) {
	runner := &fakeClusterInspectRunner{
		responses: map[string]fakeInspectResponse{
			"get nodes -o json": {out: `{
				"items": [
					{
						"metadata": {
							"name": "aks-h200-0",
							"labels": {
								"node.kubernetes.io/instance-type": "Standard_ND96isr_H200_v5",
								"nvidia.com/gpu.product": "NVIDIA-H200",
								"kubernetes.io/arch": "amd64",
								"nvidia.com/cuda.driver-version.full": "550.90.07",
								"nvidia.com/cuda.runtime-version.full": "12.4",
								"topology.kubernetes.io/zone": "westus2-1"
							}
						},
						"status": {
							"allocatable": {"nvidia.com/gpu": "8"},
							"conditions": [{"type": "Ready", "status": "True"}]
						}
					},
					{
						"metadata": {
							"name": "aks-h100-0",
							"labels": {
								"node.kubernetes.io/instance-type": "Standard_NC40ads_H100_v5",
								"nvidia.com/gpu.product": "NVIDIA-H100-NVL",
								"kubernetes.io/arch": "amd64",
								"nvidia.com/cuda.driver-version.full": "550.90.07",
								"nvidia.com/cuda.runtime-version.full": "12.4"
							}
						},
						"status": {
							"allocatable": {"nvidia.com/gpu": "2"},
							"conditions": [{"type": "Ready", "status": "True"}]
						}
					},
					{
						"metadata": {
							"name": "aks-h100-1",
							"labels": {
								"node.kubernetes.io/instance-type": "Standard_NC40ads_H100_v5",
								"nvidia.com/gpu.product": "NVIDIA-H100-NVL",
								"kubernetes.io/arch": "amd64",
								"nvidia.com/cuda.driver-version.full": "550.90.07",
								"nvidia.com/cuda.runtime-version.full": "12.4"
							}
						},
						"status": {
							"allocatable": {"nvidia.com/gpu": "1"},
							"conditions": [{"type": "Ready", "status": "True"}]
						}
					},
					{
						"metadata": {
							"name": "aks-h100-notready",
							"labels": {
								"node.kubernetes.io/instance-type": "Standard_NC40ads_H100_v5",
								"nvidia.com/gpu.product": "NVIDIA-H100-NVL",
								"kubernetes.io/arch": "amd64",
								"topology.kubernetes.io/zone": "westus2-2"
							}
						},
						"status": {
							"allocatable": {"nvidia.com/gpu": "1"},
							"conditions": [{"type": "Ready", "status": "False"}]
						}
					},
					{
						"metadata": {
							"name": "aks-cpu-0",
							"labels": {
								"node.kubernetes.io/instance-type": "Standard_D8s_v5",
								"kubernetes.io/arch": "amd64",
								"topology.kubernetes.io/zone": "westus2-1"
							}
						},
						"status": {
							"allocatable": {"cpu": "8"},
							"conditions": [{"type": "Ready", "status": "True"}]
						}
					}
				]
			}`},
			"get csinode -o json": {out: `{
				"items": [
					{"metadata": {"name": "aks-h200-0"}, "spec": {"drivers": [{"name": "blob.csi.azure.com"}, {"name": "disk.csi.azure.com"}]}},
					{"metadata": {"name": "aks-h100-0"}, "spec": {"drivers": [{"name": "blob.csi.azure.com"}, {"name": "disk.csi.azure.com"}]}},
					{"metadata": {"name": "aks-h100-1"}, "spec": {"drivers": [{"name": "disk.csi.azure.com"}]}},
					{"metadata": {"name": "aks-cpu-0"}, "spec": {"drivers": [{"name": "disk.csi.azure.com"}]}}
				]
			}`},
			"get clusterqueues.kueue.x-k8s.io -o json": {out: `{
				"items": [
					{
						"metadata": {"name": "jobqueue"},
						"spec": {
							"resourceGroups": [
								{
									"flavors": [
										{
											"name": "default-flavor",
											"resources": [
												{"name": "cpu", "nominalQuota": "100"},
												{"name": "nvidia.com/gpu", "nominalQuota": "0"}
											]
										},
										{
											"name": "h200-pool",
											"resources": [
												{"name": "cpu", "nominalQuota": "96"},
												{"name": "nvidia.com/gpu", "nominalQuota": "8"}
											]
										}
									]
								}
							]
						},
						"status": {"admittedWorkloads": 2, "pendingWorkloads": 1}
					}
				]
			}`},
			"get resourceflavors.kueue.x-k8s.io -o json": {out: `{
				"items": [
					{"metadata": {"name": "default-flavor"}, "spec": {}},
					{
						"metadata": {"name": "h200-pool"},
						"spec": {
							"nodeLabels": {"node.kubernetes.io/instance-type": "Standard_ND96isr_H200_v5"},
							"topologyName": "taugrid-gpu-topology"
						}
					},
					{
						"metadata": {"name": "h100-unused"},
						"spec": {"nodeLabels": {"node.kubernetes.io/instance-type": "Standard_NC40ads_H100_v5"}}
					}
				]
			}`},
			"get clusters.tau.azure.com -o json": {out: `{
				"items": [
					{
						"metadata": {"name": "cluster", "generation": 4},
						"status": {
							"phase": "Ready",
							"observedGeneration": 4,
							"workloadProfiles": {
								"observedGeneration": 4,
								"observed": 3,
								"ready": 2,
								"profiles": [
									{
										"name": "h200-training",
										"workerCount": 1,
										"gpusPerWorker": 8,
										"mode": "fixed",
										"placement": "same-host",
										"defaultLocalQueue": "jobqueue",
										"applicability": {"lanes": ["training"], "teams": ["research"]},
										"hotVolume": {"storageClassName": "managed-csi-premium", "defaultSize": "256Gi", "maxSize": "1Ti"},
										"conditions": [{"type": "Ready", "status": "True", "observedGeneration": 4}]
									},
									{
										"name": "h200-dev",
										"workerCount": 1,
										"gpusPerWorker": 1,
										"mode": "fixed",
										"placement": "unconstrained",
										"defaultLocalQueue": "jobqueue",
										"applicability": {"lanes": ["dev"]},
										"conditions": [{"type": "Ready", "status": "True", "observedGeneration": 4}]
									},
									{
										"name": "broken-profile",
										"workerCount": 2,
										"gpusPerWorker": 8,
										"mode": "fixed",
										"placement": "same-network-domain",
										"defaultLocalQueue": "jobqueue",
										"conditions": [{"type": "Ready", "status": "False", "observedGeneration": 4}]
									}
								]
							}
						}
					}
				]
			}`},
			"get workspaces.tau.azure.com --all-namespaces -o json": {out: `{
				"items": [
					{
						"metadata": {"name": "research", "namespace": "tau-platform", "generation": 2},
						"spec": {
							"teamRef": {"name": "ml-team"},
							"target": {"namespace": "research-ns"},
							"queue": "jobqueue"
						},
						"status": {
							"phase": "Ready",
							"observedGeneration": 2,
							"target": {"resolvedNamespace": "research-ns"},
							"queue": {"localQueue": "jobqueue", "clusterQueue": "jobqueue"}
						}
					}
				]
			}`},
			"get pvc --all-namespaces -o json": {out: `{
				"items": [
					{
						"metadata": {"name": "blob-training", "namespace": "research-ns"},
						"spec": {"storageClassName": "azureblob-fuse-premium", "accessModes": ["ReadWriteMany"]},
						"status": {"phase": "Bound", "accessModes": ["ReadWriteMany"], "capacity": {"storage": "1Ti"}}
					},
					{
						"metadata": {"name": "pending-pvc", "namespace": "research-ns"},
						"spec": {"storageClassName": "managed-csi", "accessModes": ["ReadWriteOnce"]},
						"status": {"phase": "Pending"}
					},
					{
						"metadata": {"name": "other-pvc", "namespace": "kube-system"},
						"spec": {"storageClassName": "managed-csi", "accessModes": ["ReadWriteOnce"]},
						"status": {"phase": "Bound", "capacity": {"storage": "10Gi"}}
					}
				]
			}`},
		},
	}

	report, err := collectClusterInspectReport(context.Background(), runner, "aks-ai-runtime-flex", "")
	if err != nil {
		t.Fatalf("collectClusterInspectReport() unexpected error: %v", err)
	}

	if len(runner.calls) != 7 {
		t.Fatalf("expected 7 minimal kubectl calls (one per resource kind), got %d: %v", len(runner.calls), runner.calls)
	}

	if len(report.Fleet) != 3 {
		t.Fatalf("expected 3 node groups, got %d: %+v", len(report.Fleet), report.Fleet)
	}
	if report.Fleet[0].InstanceType != "Standard_ND96isr_H200_v5" || report.Fleet[0].TotalGPUs != 8 || report.Fleet[0].ReadyGPUs != 8 {
		t.Fatalf("expected H200 group first, got %+v", report.Fleet[0])
	}
	h100 := report.Fleet[1]
	if h100.InstanceType != "Standard_NC40ads_H100_v5" || h100.GPUProduct != "NVIDIA-H100-NVL" || h100.ReadyNodes != 2 || h100.TotalNodes != 3 || h100.ReadyGPUs != 3 || h100.ZoneNodes != 1 {
		t.Fatalf("unexpected H100 group: %+v", h100)
	}
	if h100.CSIDrivers["blob.csi.azure.com"] != 1 || h100.CSIDrivers["disk.csi.azure.com"] != 2 {
		t.Fatalf("unexpected H100 CSI coverage: %+v", h100.CSIDrivers)
	}

	if !report.Kueue.Installed {
		t.Fatal("expected Kueue.Installed=true")
	}
	if len(report.Kueue.UnwiredGPUNodes) != 2 || report.Kueue.UnwiredGPUNodes[0] != "aks-h100-0" || report.Kueue.UnwiredGPUNodes[1] != "aks-h100-1" {
		t.Fatalf("expected 2 unwired Ready H100 nodes, got %+v", report.Kueue.UnwiredGPUNodes)
	}

	if !report.TauCluster.Installed || report.TauCluster.Name != "cluster" || report.TauCluster.Phase != "Ready" || report.TauCluster.ObservedGeneration != 4 {
		t.Fatalf("unexpected TauCluster section: %+v", report.TauCluster)
	}
	if report.TauCluster.ProfileCount != 3 || len(report.TauCluster.ReadyProfiles) != 2 {
		t.Fatalf("expected 2/3 ready profiles, got %d/%d", len(report.TauCluster.ReadyProfiles), report.TauCluster.ProfileCount)
	}

	if !report.Workspaces.Installed || len(report.Workspaces.Items) != 1 {
		t.Fatalf("unexpected Workspaces section: %+v", report.Workspaces)
	}
	ws := report.Workspaces.Items[0]
	if ws.SystemNamespace != "tau-platform" || ws.TargetNamespace != "research-ns" || ws.Team != "ml-team" || ws.Queue != "jobqueue" {
		t.Fatalf("unexpected workspace summary: %+v", ws)
	}
	if len(report.Workspaces.PVCs) != 1 || report.Workspaces.PVCs[0].Name != "blob-training" || report.Workspaces.PVCs[0].Capacity != "1Ti" {
		t.Fatalf("expected only Bound PVC in target namespace, got %+v", report.Workspaces.PVCs)
	}

	joinedWarnings := strings.Join(report.Warnings, "\n")
	for _, want := range []string{
		"unwired GPU nodes: 2 node(s) (3 GPUs) are Ready but not matched by any ClusterQueue ResourceFlavor",
		"missing topology.kubernetes.io/zone on 2/3 node(s)",
		"GPU workload profile(s) without hotVolume: h200-dev",
	} {
		if !strings.Contains(joinedWarnings, want) {
			t.Errorf("warnings missing %q:\n%s", want, joinedWarnings)
		}
	}

	var tableBuf bytes.Buffer
	renderClusterInspectTable(&tableBuf, report)
	table := tableBuf.String()
	for _, want := range []string{
		"Cluster: aks-ai-runtime-flex",
		"4/5 ready, 11/12 GPUs ready",
		"Standard_ND96isr_H200_v5",
		"NVIDIA-H100-NVL",
		"550.90.07",
		"blob.csi.azure.com(1/3)",
		"Unwired Ready GPU Nodes: aks-h100-0, aks-h100-1",
		"h200-training",
		"managed-csi-premium",
		"tau-platform",
		"ml-team",
		"blob-training",
		"azureblob-fuse-premium",
		"Warnings",
	} {
		if !strings.Contains(table, want) {
			t.Errorf("table output missing %q:\n%s", want, table)
		}
	}
}

func TestCollectClusterInspectReportFreshClusterMissingCRDs(t *testing.T) {
	runner := &fakeClusterInspectRunner{
		responses: map[string]fakeInspectResponse{
			"get nodes -o json": {out: `{
				"items": [
					{
						"metadata": {
							"name": "node-0",
							"labels": {
								"node.kubernetes.io/instance-type": "Standard_NC24ads_A100_v4",
								"nvidia.com/gpu.product": "NVIDIA-A100-80GB-PCIe",
								"kubernetes.io/arch": "amd64",
								"topology.kubernetes.io/zone": "eastus2-1"
							}
						},
						"status": {
							"allocatable": {"nvidia.com/gpu": "1"},
							"conditions": [{"type": "Ready", "status": "True"}]
						}
					}
				]
			}`},
			"get csinode -o json": {out: `{"items": []}`},
			"get clusterqueues.kueue.x-k8s.io -o json": {
				err: errors.New(`the server doesn't have a resource type "clusterqueues"`),
			},
			"get clusters.tau.azure.com -o json": {
				err: errors.New(`error: the server doesn't have a resource type "clusters"`),
			},
			"get workspaces.tau.azure.com --all-namespaces -o json": {
				err: errors.New(`no matches for kind "TauWorkspace" in version "tau.azure.com/v1alpha1"`),
			},
		},
	}

	report, err := collectClusterInspectReport(context.Background(), runner, "", "")
	if err != nil {
		t.Fatalf("expected missing CRDs to be tolerated, got error: %v", err)
	}
	if len(runner.calls) != 5 {
		t.Fatalf("expected 5 calls (skipping resourceflavors and pvc), got %d: %v", len(runner.calls), runner.calls)
	}
	if report.Kueue.Installed || report.TauCluster.Installed || report.Workspaces.Installed {
		t.Fatalf("expected all optional CRDs to report not installed: kueue=%v taucluster=%v workspaces=%v",
			report.Kueue.Installed, report.TauCluster.Installed, report.Workspaces.Installed)
	}
	if len(report.Warnings) != 0 {
		t.Fatalf("expected no warnings on healthy fresh cluster, got: %v", report.Warnings)
	}

	var buf bytes.Buffer
	renderClusterInspectTable(&buf, report)
	out := buf.String()
	if strings.Count(out, "not installed") != 3 {
		t.Fatalf("expected 3 'not installed' sections, got:\n%s", out)
	}
}

func TestClusterInspectCommandFlagsAndJSONOutput(t *testing.T) {
	runner := &fakeClusterInspectRunner{
		responses: map[string]fakeInspectResponse{
			"get nodes -o json":                          {out: `{"items": []}`},
			"get csinode -o json":                        {out: `{"items": []}`},
			"get clusterqueues.kueue.x-k8s.io -o json":   {out: `{"items": []}`},
			"get resourceflavors.kueue.x-k8s.io -o json": {out: `{"items": []}`},
			"get clusters.tau.azure.com -o json":         {out: `{"items": []}`},
			"get workspaces.tau.azure.com -n tau-platform -o json": {
				out: `{"items": []}`,
			},
		},
	}

	orig := newClusterInspectRunner
	var capturedContext string
	newClusterInspectRunner = func(kubeContext string) validateNodesRunner {
		capturedContext = kubeContext
		return runner
	}
	t.Cleanup(func() { newClusterInspectRunner = orig })

	root := NewRoot()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs([]string{"cluster", "inspect", "--context", "aks-flex", "--system-namespace", "tau-platform", "-o", "json"})

	if err := root.Execute(); err != nil {
		t.Fatalf("tau cluster inspect failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if capturedContext != "aks-flex" {
		t.Fatalf("expected context aks-flex, got %q", capturedContext)
	}

	var decoded ClusterInspectReport
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, stdout.String())
	}
	if decoded.Context != "aks-flex" || decoded.SystemNamespace != "tau-platform" {
		t.Fatalf("unexpected decoded metadata: %+v", decoded)
	}
	if !decoded.Kueue.Installed || !decoded.TauCluster.Installed || decoded.TauCluster.Name != "" || !decoded.Workspaces.Installed {
		t.Fatalf("unexpected installed flags: %+v", decoded)
	}
}

func TestClusterInspectInvalidOutputFlag(t *testing.T) {
	root := NewRoot()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs([]string{"cluster", "inspect", "-o", "yaml"})

	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "-o/--output must be one of: table, json") {
		t.Fatalf("expected invalid output format error, got: %v", err)
	}
}

func TestClusterInspectPVCFallbackOnAllNamespacesForbidden(t *testing.T) {
	runner := &fakeClusterInspectRunner{
		responses: map[string]fakeInspectResponse{
			"get nodes -o json":                          {out: `{"items": []}`},
			"get csinode -o json":                        {err: errors.New(`Error from server (Forbidden): csinodes.storage.k8s.io is forbidden`)},
			"get clusterqueues.kueue.x-k8s.io -o json":   {out: `{"items": [{"metadata": {"name": "cq1"}, "spec": {"resourceGroups": [{"flavors": [{"name": "missing-rf", "resources": [{"name": "nvidia.com/gpu", "nominalQuota": "4"}]}]}]}}]}`},
			"get resourceflavors.kueue.x-k8s.io -o json": {out: `{"items": []}`},
			"get clusters.tau.azure.com -o json": {out: `{
				"items": [{
					"metadata": {"name": "cluster", "generation": 5},
					"status": {"phase": "Degraded", "observedGeneration": 3}
				}]
			}`},
			"get workspaces.tau.azure.com --all-namespaces -o json": {out: `{
				"items": [{
					"metadata": {"name": "ws-a", "namespace": "tau-system"},
					"spec": {"target": {"namespace": "team-a"}, "queue": "lq-a"},
					"status": {"phase": "Degraded", "target": {"resolvedNamespace": "team-a"}}
				}]
			}`},
			"get pvc --all-namespaces -o json": {err: errors.New(`Error from server (Forbidden): persistentvolumeclaims is forbidden at cluster scope`)},
			"get pvc -n team-a -o json": {out: `{
				"items": [{
					"metadata": {"name": "data-a", "namespace": "team-a"},
					"spec": {"storageClassName": "azurefile-csi", "accessModes": ["ReadWriteMany"], "resources": {"requests": {"storage": "500Gi"}}},
					"status": {"phase": "Bound"}
				}]
			}`},
		},
	}

	report, err := collectClusterInspectReport(context.Background(), runner, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(report.Workspaces.PVCs) != 1 || report.Workspaces.PVCs[0].Name != "data-a" || report.Workspaces.PVCs[0].Capacity != "500Gi" {
		t.Fatalf("expected fallback PVC discovery to succeed, got %+v", report.Workspaces.PVCs)
	}
	joined := strings.Join(report.Warnings, "\n")
	for _, want := range []string{
		"CSINode drivers unavailable",
		"ClusterQueue cq1 references missing ResourceFlavor missing-rf",
		"TauCluster cluster phase is Degraded",
		"TauCluster cluster status is stale (observedGeneration 3 != generation 5)",
		"workspace tau-system/ws-a phase is Degraded",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected warning containing %q, got:\n%s", want, joined)
		}
	}
}

func TestClusterInspectNodesErrorReturnsError(t *testing.T) {
	runner := &fakeClusterInspectRunner{
		responses: map[string]fakeInspectResponse{
			"get nodes -o json": {err: errors.New("connection refused")},
		},
	}
	_, err := collectClusterInspectReport(context.Background(), runner, "", "")
	if err == nil || !strings.Contains(err.Error(), "list nodes") {
		t.Fatalf("expected list nodes error, got: %v", err)
	}
}
