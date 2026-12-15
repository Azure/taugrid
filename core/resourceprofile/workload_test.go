// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package profile

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestNormalizeAndValidateWorkloadProfile(t *testing.T) {
	got, err := NormalizeAndValidateWorkloadProfile(WorkloadProfile{
		Name:        " Research_GPU.1 ",
		Description: "  Single GPU  ",
		Applicability: ProfileApplicability{
			Teams:      []string{" Vision Team ", "research"},
			Lanes:      []string{" Training "},
			Namespaces: []string{" Team_A "},
		},
		GPUsPerWorker:     1,
		WorkerCount:       1,
		Mode:              " FIXED ",
		Placement:         " SAME_HOST ",
		DefaultLocalQueue: " JobQueue ",
		Priorities: ProfilePriorities{
			WorkloadPriorityClassName: " Tau_Default ",
			PodPriorityClassName:      " Tau_Default ",
		},
	})
	if err != nil {
		t.Fatalf("NormalizeAndValidateWorkloadProfile() error = %v", err)
	}
	if got.Name != "research-gpu.1" || got.Description != "Single GPU" {
		t.Fatalf("normalized identity = %#v", got)
	}
	if strings.Join(got.Applicability.Teams, ",") != "research,vision-team" {
		t.Fatalf("teams = %#v, want sorted normalized values", got.Applicability.Teams)
	}
	if strings.Join(got.Applicability.Namespaces, ",") != "team-a" {
		t.Fatalf("namespaces = %#v, want one normalized value", got.Applicability.Namespaces)
	}
	if got.Mode != ModeFixed || got.Placement != PlacementSameHost || got.DefaultLocalQueue != "jobqueue" {
		t.Fatalf("normalized routing = %#v", got)
	}
	if got.ExecutionTarget != ExecutionTargetSingleCluster {
		t.Fatalf("executionTarget = %q, want default %q", got.ExecutionTarget, ExecutionTargetSingleCluster)
	}
}

func TestValidateWorkloadProfileCrossFields(t *testing.T) {
	valid := testWorkloadProfile()
	tests := []struct {
		name    string
		mutate  func(*WorkloadProfile)
		wantErr string
	}{
		{"negative GPUs", func(p *WorkloadProfile) { p.GPUsPerWorker = -1 }, "gpusPerWorker"},
		{"non-positive workers", func(p *WorkloadProfile) { p.WorkerCount = 0 }, "workerCount"},
		{"unknown mode", func(p *WorkloadProfile) { p.Mode = "spot" }, "mode"},
		{"unknown placement", func(p *WorkloadProfile) { p.Placement = "same-rack" }, "placement"},
		{"unknown execution target", func(p *WorkloadProfile) { p.ExecutionTarget = "multiCluster" }, "executionTarget"},
		{"duplicate applicability", func(p *WorkloadProfile) { p.Applicability.Teams = []string{"research", "research"} }, "duplicate"},
		{"missing priority", func(p *WorkloadProfile) { p.Priorities.PodPriorityClassName = "" }, "required unless"},
		{"disabled with priority", func(p *WorkloadProfile) { p.Priorities.DisableDefaultPriorities = true }, "cannot be combined"},
		{"invalid selector key", func(p *WorkloadProfile) { p.NodeSelector = map[string]string{"bad key": "h200"} }, "nodeSelector"},
		{"invalid selector value", func(p *WorkloadProfile) { p.NodeSelector = map[string]string{"tau.azure.com/site": "bad value"} }, "nodeSelector"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := valid
			tt.mutate(&p)
			if err := ValidateWorkloadProfile(p); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("ValidateWorkloadProfile() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}

	cpu := valid
	cpu.GPUsPerWorker = 0
	if err := ValidateWorkloadProfile(cpu); err != nil {
		t.Fatalf("CPU workload profile with zero GPUs: %v", err)
	}

	disabled := valid
	disabled.Priorities = ProfilePriorities{DisableDefaultPriorities: true}
	if err := ValidateWorkloadProfile(disabled); err != nil {
		t.Fatalf("explicitly disabled priorities should validate: %v", err)
	}

	multiKueue := valid
	multiKueue.ExecutionTarget = ExecutionTargetMultiKueue
	multiKueue.Applicability = ProfileApplicability{}
	if err := ValidateWorkloadProfile(multiKueue); err != nil {
		t.Fatalf("MultiKueue profile with global applicability should validate: %v", err)
	}

	for _, placement := range []string{
		PlacementUnconstrained,
		PlacementSameHost,
		PlacementSameAcceleratorDomain,
		PlacementSameNetworkDomain,
		PlacementSameSite,
	} {
		p := valid
		p.Placement = placement
		if err := ValidateWorkloadProfile(p); err != nil {
			t.Errorf("placement %q should validate: %v", placement, err)
		}
	}
}

func TestProfileSetHashIsCanonicalAndOperationallyStable(t *testing.T) {
	first := testResolvedProfile("research-1gpu")
	second := testResolvedProfile("research-2gpu")
	second.GPUsPerWorker = 2

	hashA, err := ProfileSetHash([]ResolvedWorkloadProfile{second, first})
	if err != nil {
		t.Fatalf("ProfileSetHash() error = %v", err)
	}

	first.LocalQueues = []ResolvedLocalQueue{
		{Namespace: "zeta", Name: "jobqueue", ClusterQueue: "gpu-cq"},
		{Namespace: "alpha", Name: "jobqueue", ClusterQueue: "gpu-cq"},
	}
	first.ClusterQueues = []string{"gpu-cq", "batch-cq"}
	first.Conditions = []metav1.Condition{{
		Type:               ConditionReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: 99,
		Reason:             "Ready",
		Message:            "a new operational message",
		LastTransitionTime: metav1.NewTime(time.Unix(1234, 0)),
	}}
	second.Conditions = []metav1.Condition{{Type: ConditionReady, Message: "ignored"}}
	hashB, err := ProfileSetHash([]ResolvedWorkloadProfile{first, second})
	if err != nil {
		t.Fatalf("ProfileSetHash() reordered error = %v", err)
	}
	if hashA != hashB {
		t.Fatalf("canonical hash changed with ordering/conditions: %q != %q", hashA, hashB)
	}

	first.ResourceFlavors = append(first.ResourceFlavors, "h200")
	hashC, err := ProfileSetHash([]ResolvedWorkloadProfile{first, second})
	if err != nil {
		t.Fatalf("ProfileSetHash() identity change error = %v", err)
	}
	if hashC == hashA {
		t.Fatal("hash did not change when a resolved identity changed")
	}

	single := testResolvedProfile("execution-target")
	multiKueue := testResolvedProfile("execution-target")
	multiKueue.ExecutionTarget = ExecutionTargetMultiKueue
	singleHash, err := ProfileSetHash([]ResolvedWorkloadProfile{single})
	if err != nil {
		t.Fatalf("single-cluster ProfileSetHash() error = %v", err)
	}
	multiKueueHash, err := ProfileSetHash([]ResolvedWorkloadProfile{multiKueue})
	if err != nil {
		t.Fatalf("MultiKueue ProfileSetHash() error = %v", err)
	}
	if singleHash == multiKueueHash {
		t.Fatal("hash did not change with executionTarget")
	}
}

func TestProfileSetSnapshotRoundTripAndVersionRejection(t *testing.T) {
	resolved := testResolvedProfile("research-1gpu")
	resolved.ExecutionTarget = ExecutionTargetMultiKueue
	resolved.Conditions = []metav1.Condition{{
		Type:               ConditionReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: 7,
		Reason:             "Ready",
		Message:            "all referenced resources are ready",
	}}
	snapshot, err := NewProfileSetSnapshot(7, []ResolvedWorkloadProfile{resolved})
	if err != nil {
		t.Fatalf("NewProfileSetSnapshot() error = %v", err)
	}
	data, err := yaml.Marshal(snapshot)
	if err != nil {
		t.Fatalf("yaml.Marshal() error = %v", err)
	}
	got, err := DecodeProfileSetSnapshot(data)
	if err != nil {
		t.Fatalf("DecodeProfileSetSnapshot() error = %v", err)
	}
	if got.APIVersion != ProfileSnapshotAPIVersion || got.Kind != ProfileSnapshotKind || got.ProfileSetHash != snapshot.ProfileSetHash {
		t.Fatalf("snapshot round trip = %#v", got)
	}
	if got.Profiles[0].ExecutionTarget != ExecutionTargetMultiKueue {
		t.Fatalf("snapshot executionTarget = %q", got.Profiles[0].ExecutionTarget)
	}

	jsonData, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if _, err := DecodeProfileSetSnapshot(jsonData); err != nil {
		t.Fatalf("JSON snapshot should decode: %v", err)
	}

	snapshot.APIVersion = "example.invalid/v2"
	data, err = yaml.Marshal(snapshot)
	if err != nil {
		t.Fatalf("yaml.Marshal(version) error = %v", err)
	}
	if _, err := DecodeProfileSetSnapshot(data); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("version rejection error = %v", err)
	}
}

func TestResolvedWorkloadProfileRenderProfile(t *testing.T) {
	resolved := testResolvedProfile("research-1gpu")
	resolved.NodeSelector = map[string]string{"tau.azure.com/site": "nightly-site"}
	render, err := resolved.RenderProfile("alpha", "research", "training")
	if err != nil {
		t.Fatalf("RenderProfile() error = %v", err)
	}
	if render.Name != resolved.Name || render.Queue != "jobqueue" || render.Topology.Mode != ModeFixed ||
		render.Topology.Placement != PlacementUnconstrained || render.Resources.GPU.Count != 1 ||
		render.ExecutionTarget != ExecutionTargetSingleCluster {
		t.Fatalf("render profile = %#v", render)
	}
	if render.Topology.WorkloadPriorityClassName != "tau-default" || render.Topology.PodPriorityClassName != "tau-default" {
		t.Fatalf("render priorities = %#v", render.Topology)
	}
	if render.NodeSelector["tau.azure.com/site"] != "nightly-site" {
		t.Fatalf("render node selector = %v", render.NodeSelector)
	}
	render.NodeSelector["tau.azure.com/site"] = "changed"
	var copied WorkloadProfile
	resolved.WorkloadProfile.DeepCopyInto(&copied)
	copied.NodeSelector["tau.azure.com/site"] = "copied"
	normalized := NormalizeWorkloadProfile(resolved.WorkloadProfile)
	normalized.NodeSelector["tau.azure.com/site"] = "normalized"
	if resolved.NodeSelector["tau.azure.com/site"] != "nightly-site" {
		t.Fatal("rendering, normalization or deepcopy shared the profile node selector")
	}
	clusterQueue, err := resolved.ClusterQueueFor("alpha", render.Queue)
	if err != nil || clusterQueue != "gpu-cq" {
		t.Fatalf("ClusterQueueFor() = %q, %v", clusterQueue, err)
	}
	resolved.ClusterQueues = append(resolved.ClusterQueues, "other-cq")
	if _, err := resolved.ClusterQueueFor("other", render.Queue); err == nil {
		t.Fatal("ClusterQueueFor() accepted an unobserved namespace binding")
	}
}

func TestRenderProfileCarriesHotVolume(t *testing.T) {
	resolved := testResolvedProfile("research-1gpu")
	render, err := resolved.RenderProfile("alpha", "research", "training")
	if err != nil || render.HotVolume != nil {
		t.Fatalf("RenderProfile() hotVolume = %#v, %v; want nil", render.HotVolume, err)
	}
	resolved.HotVolume = &HotVolume{StorageClassName: "tau-hot", DefaultSize: "1Ti", MaxSize: "2Ti"}
	render, err = resolved.RenderProfile("alpha", "research", "training")
	if err != nil {
		t.Fatalf("RenderProfile() error = %v", err)
	}
	if render.HotVolume == nil || *render.HotVolume != *resolved.HotVolume {
		t.Fatalf("RenderProfile() hotVolume = %#v, want %#v", render.HotVolume, resolved.HotVolume)
	}
	render.HotVolume.MaxSize = "4Ti"
	if resolved.HotVolume.MaxSize != "2Ti" {
		t.Fatal("RenderProfile() shared the hotVolume pointer")
	}
}

func TestHotVolumeClaimSize(t *testing.T) {
	hot := HotVolume{StorageClassName: "tau-hot", DefaultSize: "1Ti", MaxSize: "2Ti"}
	tests := []struct {
		requested string
		want      string
		wantErr   string
	}{
		{requested: "", want: "1Ti"},
		{requested: "500Gi", want: "500Gi"},
		{requested: "2048Gi", want: "2048Gi"},
		{requested: "3Ti", wantErr: "exceeds the profile's hotVolume.maxSize 2Ti"},
		{requested: "lots", wantErr: "not a valid Kubernetes resource quantity"},
		{requested: "0", wantErr: "must be > 0"},
	}
	for _, tt := range tests {
		got, err := hot.ClaimSize(tt.requested)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("ClaimSize(%q) error = %v, want containing %q", tt.requested, err, tt.wantErr)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Fatalf("ClaimSize(%q) = %q, %v; want %q", tt.requested, got, err, tt.want)
		}
	}
}

func testWorkloadProfile() WorkloadProfile {
	return WorkloadProfile{
		Name: "research-1gpu",
		Applicability: ProfileApplicability{
			Teams: []string{"research"}, Lanes: []string{"training"}, Namespaces: []string{"alpha"},
		},
		GPUsPerWorker:     1,
		WorkerCount:       1,
		Mode:              ModeFixed,
		Placement:         PlacementUnconstrained,
		DefaultLocalQueue: "jobqueue",
		ExecutionTarget:   ExecutionTargetSingleCluster,
		Priorities: ProfilePriorities{
			WorkloadPriorityClassName: "tau-default",
			PodPriorityClassName:      "tau-default",
		},
	}
}

func testResolvedProfile(name string) ResolvedWorkloadProfile {
	intent := testWorkloadProfile()
	intent.Name = name
	return ResolvedWorkloadProfile{
		WorkloadProfile: intent,
		LocalQueues: []ResolvedLocalQueue{
			{Namespace: "alpha", Name: "jobqueue", ClusterQueue: "gpu-cq"},
			{Namespace: "zeta", Name: "jobqueue", ClusterQueue: "gpu-cq"},
		},
		ClusterQueues:           []string{"batch-cq", "gpu-cq"},
		ResourceFlavors:         []string{"a100"},
		Topologies:              []string{"default"},
		WorkloadPriorityClasses: []string{"tau-default"},
		PodPriorityClasses:      []string{"tau-default"},
	}
}

func TestWorkloadProfileHotVolume(t *testing.T) {
	p := testWorkloadProfile()
	p.HotVolume = &HotVolume{StorageClassName: " Tau-Hot ", DefaultSize: " 1024Gi ", MaxSize: "2Ti"}
	got, err := NormalizeAndValidateWorkloadProfile(p)
	if err != nil {
		t.Fatalf("NormalizeAndValidateWorkloadProfile() error = %v", err)
	}
	want := HotVolume{StorageClassName: "tau-hot", DefaultSize: "1Ti", MaxSize: "2Ti"}
	if got.HotVolume == nil || *got.HotVolume != want {
		t.Fatalf("hotVolume = %#v, want %#v", got.HotVolume, want)
	}
	if p.HotVolume.StorageClassName != " Tau-Hot " {
		t.Fatalf("normalization mutated input: %#v", p.HotVolume)
	}

	var copied WorkloadProfile
	got.DeepCopyInto(&copied)
	copied.HotVolume.MaxSize = "4Ti"
	if got.HotVolume.MaxSize != "2Ti" {
		t.Fatal("DeepCopyInto shared the hotVolume pointer")
	}

	valid := got
	tests := []struct {
		name    string
		mutate  func(*HotVolume)
		wantErr string
	}{
		{"missing storage class", func(h *HotVolume) { h.StorageClassName = "" }, "storageClassName"},
		{"invalid storage class", func(h *HotVolume) { h.StorageClassName = "tau..hot" }, "storageClassName"},
		{"missing default", func(h *HotVolume) { h.DefaultSize = "" }, "defaultSize is required"},
		{"invalid default", func(h *HotVolume) { h.DefaultSize = "lots" }, "defaultSize"},
		{"zero max", func(h *HotVolume) { h.MaxSize = "0" }, "maxSize must be > 0"},
		{"negative default", func(h *HotVolume) { h.DefaultSize = "-1Gi" }, "defaultSize must be > 0"},
		{"default above max", func(h *HotVolume) { h.DefaultSize = "3Ti" }, "must not exceed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := valid
			hot := *valid.HotVolume
			tt.mutate(&hot)
			p.HotVolume = &hot
			if err := ValidateWorkloadProfile(p); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("ValidateWorkloadProfile() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}

	remote := valid
	remote.ExecutionTarget = ExecutionTargetMultiKueue
	if err := ValidateWorkloadProfile(remote); err == nil || !strings.Contains(err.Error(), "not supported with executionTarget") {
		t.Fatalf("ValidateWorkloadProfile() error = %v, want multiKueue rejection", err)
	}

	unnormalized := valid
	unnormalized.HotVolume = &HotVolume{StorageClassName: "tau-hot", DefaultSize: "1024Gi", MaxSize: "2Ti"}
	if err := ValidateWorkloadProfile(unnormalized); err == nil {
		t.Fatal("ValidateWorkloadProfile() accepted a non-canonical size")
	}
}

func TestProfileSetHashOmitsUnsetHotVolume(t *testing.T) {
	profile := testResolvedProfile("research-1gpu")
	encoded, err := json.Marshal(profile.WorkloadProfile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "hotVolume") {
		t.Fatalf("unset hotVolume serialized: %s", encoded)
	}
	before, err := ProfileSetHash([]ResolvedWorkloadProfile{profile})
	if err != nil {
		t.Fatal(err)
	}
	profile.HotVolume = &HotVolume{StorageClassName: "tau-hot", DefaultSize: "1Ti", MaxSize: "2Ti"}
	after, err := ProfileSetHash([]ResolvedWorkloadProfile{profile})
	if err != nil {
		t.Fatal(err)
	}
	if before == after {
		t.Fatal("hash did not change when hotVolume was set")
	}
}

func TestResolvedGPUClassCapabilitiesNormalizeHashAndLookup(t *testing.T) {
	p := testResolvedProfile("research-1gpu")
	if classes, published := p.GPUClassesFor("gpu-cq", "nvidia.com/gpu"); published || classes != nil {
		t.Fatalf("unset capabilities = (%v, %v), want (nil, false)", classes, published)
	}
	baseHash, err := ProfileSetHash([]ResolvedWorkloadProfile{p})
	if err != nil {
		t.Fatal(err)
	}

	p.GPUClassCapabilities = []ResolvedGPUClassCapability{
		{
			ClusterQueue: "gpu-cq",
			Resource:     "nvidia.com/mig-1g.18gb",
			Flavors: []ResolvedGPUClassFlavorCapability{
				{ResourceFlavor: "mig-h200", GPUClasses: []string{"h200-141gb"}},
			},
		},
		{
			ClusterQueue: "gpu-cq",
			Resource:     "nvidia.com/gpu",
			Flavors: []ResolvedGPUClassFlavorCapability{
				{ResourceFlavor: "pool-h200", GPUClasses: []string{"h200-141gb", "H200-141GB", "h200-141gb"}},
				{ResourceFlavor: "pool-a100", GPUClasses: []string{"a100-80gb"}},
				{ResourceFlavor: "pool-scaled-zero", Unobserved: true},
			},
		},
	}
	normalized, err := NormalizeResolvedWorkloadProfile(p)
	if err != nil {
		t.Fatalf("NormalizeResolvedWorkloadProfile: %v", err)
	}
	if len(normalized.GPUClassCapabilities) != 2 || normalized.GPUClassCapabilities[0].Resource != "nvidia.com/gpu" {
		t.Fatalf("normalized capabilities = %#v", normalized.GPUClassCapabilities)
	}
	wantExact := []string{"H200-141GB", "a100-80gb", "h200-141gb"}
	if !slices.Equal(normalized.GPUClassCapabilities[0].GPUClasses, wantExact) {
		t.Fatalf("exact gpuClasses = %#v, want %#v", normalized.GPUClassCapabilities[0].GPUClasses, wantExact)
	}
	if len(normalized.GPUClassCapabilities[0].Flavors) != 3 ||
		normalized.GPUClassCapabilities[0].Flavors[0].ResourceFlavor != "pool-a100" ||
		normalized.GPUClassCapabilities[0].Flavors[1].ResourceFlavor != "pool-h200" ||
		normalized.GPUClassCapabilities[0].Flavors[2].ResourceFlavor != "pool-scaled-zero" {
		t.Fatalf("normalized flavors = %#v", normalized.GPUClassCapabilities[0].Flavors)
	}
	classes, published := normalized.GPUClassesFor("gpu-cq", "nvidia.com/gpu")
	if !published || !slices.Equal(classes, wantExact) {
		t.Fatalf("GPUClassesFor(nvidia.com/gpu) = (%v, %v)", classes, published)
	}
	cap, published := normalized.GPUClassCapabilityFor("gpu-cq", "nvidia.com/gpu")
	if !published || !cap.HasUnobservedFlavor() || !cap.AllowsGPUClass("h100-95gb") {
		t.Fatalf("GPUClassCapabilityFor(nvidia.com/gpu) = (%#v, %v), want unobserved fallback", cap, published)
	}
	if !cap.FlavorAllowsGPUClass("pool-a100", "a100-80gb") || cap.FlavorAllowsGPUClass("pool-a100", "h200-141gb") {
		t.Fatalf("pool-a100 flavor capability mismatch: %#v", cap.Flavors)
	}
	if !cap.FlavorAllowsGPUClass("pool-scaled-zero", "h100-95gb") {
		t.Fatalf("pool-scaled-zero unobserved flavor should allow scale-up candidate: %#v", cap.Flavors)
	}
	migCap, published := normalized.GPUClassCapabilityFor("gpu-cq", "nvidia.com/mig-1g.18gb")
	if !published || migCap.HasUnobservedFlavor() || migCap.AllowsGPUClass("a100-80gb") {
		t.Fatalf("mig capability unexpectedly allowed a100-80gb: (%#v, %v)", migCap, published)
	}
	missing, published := normalized.GPUClassesFor("gpu-cq", "gpu.nvidia.com")
	if !published || len(missing) != 0 {
		t.Fatalf("GPUClassesFor(gpu.nvidia.com) = (%v, %v), want (nil, true)", missing, published)
	}
	unobserved, published := normalized.GPUClassesFor("tau-ws-sample", "nvidia.com/gpu")
	if published || unobserved != nil {
		t.Fatalf("GPUClassesFor(unobserved queue) = (%v, %v), want (nil, false)", unobserved, published)
	}

	withCapHash, err := ProfileSetHash([]ResolvedWorkloadProfile{p})
	if err != nil {
		t.Fatal(err)
	}
	if withCapHash != baseHash {
		t.Fatalf("ProfileSetHash changed when observational gpuClassCapabilities was set: got %q, want %q", withCapHash, baseHash)
	}

	var copied ResolvedWorkloadProfile
	normalized.DeepCopyInto(&copied)
	copied.GPUClassCapabilities[0].GPUClasses[0] = "mutated"
	copied.GPUClassCapabilities[0].Flavors[0].GPUClasses[0] = "mutated-flavor"
	if normalized.GPUClassCapabilities[0].GPUClasses[0] != "H200-141GB" ||
		normalized.GPUClassCapabilities[0].Flavors[0].GPUClasses[0] != "a100-80gb" {
		t.Fatal("DeepCopyInto shallow-copied gpuClassCapabilities")
	}
}
