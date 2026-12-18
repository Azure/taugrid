// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"slices"
	"testing"

	tauv1alpha1 "github.com/Azure/taugrid/controllers/tau-core/api/v1alpha1"
	"github.com/Azure/taugrid/controllers/tau-core/internal/labelkeys"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func gpuObsProfile(name, queue string, gpus int32, namespaces []string, selector map[string]string) profile.WorkloadProfile {
	p := testWorkloadProfile(name, namespaces)
	if queue != "" {
		p.DefaultLocalQueue = queue
	}
	p.GPUsPerWorker = gpus
	p.Placement = profile.PlacementUnconstrained
	p.NodeSelector = selector
	p.Priorities.DisableDefaultPriorities = true
	p.Priorities.WorkloadPriorityClassName = ""
	p.Priorities.PodPriorityClassName = ""
	return p
}

func cqFlavor(name string, quotas map[string]any) map[string]any {
	res := make([]any, 0, len(quotas))
	for k, v := range quotas {
		if m, ok := v.(map[string]any); ok {
			m["name"] = k
			res = append(res, m)
		} else {
			res = append(res, map[string]any{"name": k, "nominalQuota": v})
		}
	}
	return map[string]any{"name": name, "resources": res}
}

func gpuFlav(name, quota string) map[string]any {
	return cqFlavor(name, map[string]any{"nvidia.com/gpu": quota})
}

func cqGroup(covered []string, flavors ...map[string]any) map[string]any {
	cov, fl := make([]any, len(covered)), make([]any, len(flavors))
	for i, c := range covered {
		cov[i] = c
	}
	for i, f := range flavors {
		fl[i] = f
	}
	return map[string]any{"coveredResources": cov, "flavors": fl}
}

func testGPUClusterQueue(name, cohort string, groups ...map[string]any) *unstructured.Unstructured {
	raw := make([]any, len(groups))
	for i, g := range groups {
		raw[i] = g
	}
	spec := map[string]any{"resourceGroups": raw}
	if cohort != "" {
		spec["cohortName"] = cohort
	}
	obj := testKueueObject(clusterQueueGVK, name)
	obj.Object["spec"] = spec
	obj.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Active", "status": "True"}}}
	return obj
}

func testLabeledRF(name string, nodeLabels map[string]string, topo ...string) *unstructured.Unstructured {
	raw := make(map[string]any, len(nodeLabels))
	for k, v := range nodeLabels {
		raw[k] = v
	}
	spec := map[string]any{"nodeLabels": raw}
	if len(topo) > 0 && topo[0] != "" {
		spec["topologyName"] = topo[0]
	}
	obj := testKueueObject(resourceFlavorGVK, name)
	obj.Object["spec"] = spec
	return obj
}

func testGPUNode(name string, nodeLabels map[string]string, alloc corev1.ResourceList, ready, unsched bool) *corev1.Node {
	st := corev1.ConditionFalse
	if ready {
		st = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: nodeLabels},
		Spec:       corev1.NodeSpec{Unschedulable: unsched},
		Status:     corev1.NodeStatus{Allocatable: alloc, Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st}}},
	}
}

func readyGPUNode(name string, nodeLabels map[string]string, qty string) *corev1.Node {
	var alloc corev1.ResourceList
	if qty != "" {
		alloc = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse(qty)}
	}
	return testGPUNode(name, nodeLabels, alloc, true, false)
}

func gpuRes(qty string) corev1.ResourceList {
	return corev1.ResourceList{"nvidia.com/gpu": resource.MustParse(qty)}
}

func testResourceSlice(name, nodeName, driver string, devices ...string) *unstructured.Unstructured {
	raw := make([]any, len(devices))
	for i, d := range devices {
		raw[i] = map[string]any{"name": d}
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "resource.k8s.io/v1", "kind": "ResourceSlice", "metadata": map[string]any{"name": name},
		"spec": map[string]any{"driver": driver, "nodeName": nodeName, "devices": raw},
	}}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "resource.k8s.io", Version: "v1", Kind: "ResourceSlice"})
	return obj
}

func observeGPUProfiles(t *testing.T, profiles []profile.WorkloadProfile, rules []tauv1alpha1.TauNodeLabelRule, objs ...client.Object) map[string]profile.ResolvedWorkloadProfile {
	t.Helper()
	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, profiles)
	cluster.Spec.Nodes.LabelRules = rules
	state, err := (&TauClusterReconciler{Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).Build()}).observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles() error = %v", err)
	}
	out := make(map[string]profile.ResolvedWorkloadProfile, len(state.status.Profiles))
	for _, r := range state.status.Profiles {
		out[r.Name] = r
	}
	return out
}

func TestWorkloadProfileGPUClassObservationScenarios(t *testing.T) {
	type classWant struct {
		cq, res string
		want    []string
	}
	for _, tc := range []struct {
		name    string
		profile profile.WorkloadProfile
		objects []client.Object
		wants   []classWant
	}{
		{
			name:    "per queue, resource, selector, readiness, and exact case",
			profile: gpuObsProfile("research", "research", 1, []string{"ns-east", "ns-west"}, map[string]string{labelkeys.LabelSite: "east"}),
			objects: []client.Object{
				testLocalQueue("ns-east", "research", "east-cq"), testLocalQueue("ns-west", "research", "west-cq"),
				testGPUClusterQueue("east-cq", "", cqGroup(
					[]string{"nvidia.com/gpu", "nvidia.com/mig-1g.18gb", "nvidia.com/mig-3g.71gb", "gpu.nvidia.com"},
					cqFlavor("shared-gpu", map[string]any{"nvidia.com/gpu": "16", "nvidia.com/mig-1g.18gb": "7", "nvidia.com/mig-3g.71gb": "2", "gpu.nvidia.com": "8"}),
				)),
				testGPUClusterQueue("west-cq", "", cqGroup([]string{"nvidia.com/gpu"}, gpuFlav("west-only-h200", "8"))),
				testLabeledRF("shared-gpu", map[string]string{}),
				testLabeledRF("west-only-h200", map[string]string{labelkeys.LabelSite: "west", labelkeys.LabelGPUClass: "h200-141gb"}),
				readyGPUNode("west-h200", map[string]string{labelkeys.LabelSite: "west", labelkeys.LabelGPUClass: "h200-141gb"}, "8"),
				readyGPUNode("east-a100", map[string]string{labelkeys.LabelSite: "east", labelkeys.LabelGPUClass: "a100-80gb"}, "8"),
				readyGPUNode("east-upper-h200", map[string]string{labelkeys.LabelSite: "east", labelkeys.LabelGPUClass: "H200-141GB"}, "8"),
				readyGPUNode("east-dra-h100", map[string]string{labelkeys.LabelSite: "east", labelkeys.LabelGPUClass: "h100-95gb"}, "0"),
				testGPUNode("east-mig-h200", map[string]string{labelkeys.LabelSite: "east", labelkeys.LabelGPUClass: "h200-141gb"}, corev1.ResourceList{"nvidia.com/mig-1g.18gb": resource.MustParse("7"), "nvidia.com/mig-3g.71gb": resource.MustParse("0")}, true, false),
				testGPUNode("east-notready-b200", map[string]string{labelkeys.LabelSite: "east", labelkeys.LabelGPUClass: "b200-180gb"}, gpuRes("8"), false, false),
				testGPUNode("east-cordoned-l40s", map[string]string{labelkeys.LabelSite: "east", labelkeys.LabelGPUClass: "l40s-48gb"}, gpuRes("8"), true, true),
				testResourceSlice("slice-dra-h100", "east-dra-h100", "gpu.nvidia.com", "gpu-0"),
			},
			wants: []classWant{
				{"east-cq", "nvidia.com/gpu", []string{"H200-141GB", "a100-80gb"}},
				{"east-cq", "gpu.nvidia.com", []string{"h100-95gb"}},
				{"east-cq", "nvidia.com/mig-1g.18gb", []string{"h200-141gb"}},
				{"east-cq", "nvidia.com/mig-3g.71gb", nil},
				{"west-cq", "nvidia.com/gpu", nil},
			},
		},
		{
			name:    "scale-to-zero labeled flavor preserved and cordoned flavor excluded",
			profile: gpuObsProfile("unconstrained-gpu", "unconstrained-gpu", 1, []string{"alpha"}, nil),
			objects: []client.Object{
				testLocalQueue("alpha", "unconstrained-gpu", "gpu-cq"),
				testGPUClusterQueue("gpu-cq", "", cqGroup([]string{"nvidia.com/gpu"}, gpuFlav("gpu-h200", "8"), gpuFlav("gpu-a100", "8"))),
				testLabeledRF("gpu-h200", map[string]string{labelkeys.LabelGPUClass: "h200-141gb"}),
				testLabeledRF("gpu-a100", map[string]string{labelkeys.LabelGPUClass: "a100-80gb"}),
				testGPUNode("a100-cordoned", map[string]string{labelkeys.LabelGPUClass: "a100-80gb"}, gpuRes("8"), true, true),
			},
			wants: []classWant{{"gpu-cq", "nvidia.com/gpu", []string{"h200-141gb"}}},
		},
		{
			name:    "ignores unrequested disjoint GPU and CPU-only resource groups",
			profile: gpuObsProfile("mixed-gpu", "mixed-gpu", 1, []string{"alpha"}, nil),
			objects: []client.Object{
				testLocalQueue("alpha", "mixed-gpu", "mixed-cq"),
				testGPUClusterQueue("mixed-cq", "",
					cqGroup([]string{"cpu", "memory"}, cqFlavor("cpu-only", map[string]any{"cpu": "64", "memory": "256Gi"})),
					cqGroup([]string{"nvidia.com/gpu"}, gpuFlav("dp-a100", "8"), gpuFlav("dp-h200-zero", "8")),
					cqGroup([]string{"gpu.nvidia.com"}, cqFlavor("dra-h100", map[string]any{"gpu.nvidia.com": "8"}), cqFlavor("dra-b200-zero", map[string]any{"gpu.nvidia.com": "8"})),
				),
				testLabeledRF("cpu-only", map[string]string{"node-type": "cpu"}),
				testLabeledRF("dp-a100", map[string]string{"node-type": "gpu", "gpu-mode": "dp", labelkeys.LabelGPUClass: "a100-80gb"}),
				testLabeledRF("dp-h200-zero", map[string]string{"node-type": "gpu", "gpu-mode": "dp", labelkeys.LabelGPUClass: "h200-141gb"}),
				testLabeledRF("dra-h100", map[string]string{"node-type": "gpu", "gpu-mode": "dra", labelkeys.LabelGPUClass: "h100-95gb"}),
				testLabeledRF("dra-b200-zero", map[string]string{"node-type": "gpu", "gpu-mode": "dra", labelkeys.LabelGPUClass: "b200-180gb"}),
				testGPUNode("dp-a100-0", map[string]string{"node-type": "gpu", "gpu-mode": "dp", labelkeys.LabelGPUClass: "a100-80gb"}, gpuRes("8"), true, false),
				testGPUNode("dra-h100-0", map[string]string{"node-type": "gpu", "gpu-mode": "dra", labelkeys.LabelGPUClass: "h100-95gb"}, gpuRes("0"), true, false),
				testResourceSlice("slice-dra-h100-0", "dra-h100-0", "gpu.nvidia.com", "gpu-0"),
			},
			wants: []classWant{
				{"mixed-cq", "nvidia.com/gpu", []string{"a100-80gb", "h200-141gb"}},
				{"mixed-cq", "gpu.nvidia.com", []string{"b200-180gb", "h100-95gb"}},
			},
		},
		{
			name:    "cohort omitted vs explicit zero borrowingLimit vs standalone",
			profile: gpuObsProfile("cohort-gpu", "cohort-gpu", 4, []string{"alpha", "beta"}, nil),
			objects: []client.Object{
				testLocalQueue("alpha", "cohort-gpu", "cohort-cq"), testLocalQueue("beta", "cohort-gpu", "standalone-cq"),
				testGPUClusterQueue("cohort-cq", "shared-cohort", cqGroup([]string{"nvidia.com/gpu"},
					gpuFlav("a100-omitted", "0"),
					cqFlavor("h200-null", map[string]any{"nvidia.com/gpu": map[string]any{"nominalQuota": "0", "borrowingLimit": nil}}),
					cqFlavor("h100-zero", map[string]any{"nvidia.com/gpu": map[string]any{"nominalQuota": "0", "borrowingLimit": "0"}}),
					cqFlavor("a10-short", map[string]any{"nvidia.com/gpu": map[string]any{"nominalQuota": "1", "borrowingLimit": "2"}}),
				)),
				testGPUClusterQueue("standalone-cq", "", cqGroup([]string{"nvidia.com/gpu"}, gpuFlav("a100-omitted", "0"))),
				testLabeledRF("a100-omitted", map[string]string{"pool": "a100"}), testLabeledRF("h200-null", map[string]string{"pool": "h200"}),
				testLabeledRF("h100-zero", map[string]string{"pool": "h100"}), testLabeledRF("a10-short", map[string]string{"pool": "a10"}),
				readyGPUNode("a100-0", map[string]string{"pool": "a100", labelkeys.LabelGPUClass: "a100-80gb"}, "8"),
				readyGPUNode("h200-0", map[string]string{"pool": "h200", labelkeys.LabelGPUClass: "h200-141gb"}, "8"),
				readyGPUNode("h100-0", map[string]string{"pool": "h100", labelkeys.LabelGPUClass: "h100-80gb"}, "8"),
				readyGPUNode("a10-0", map[string]string{"pool": "a10", labelkeys.LabelGPUClass: "a10-24gb"}, "4"),
			},
			wants: []classWant{
				{"cohort-cq", "nvidia.com/gpu", []string{"a100-80gb", "h200-141gb"}},
				{"standalone-cq", "nvidia.com/gpu", nil},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved := observeGPUProfiles(t, []profile.WorkloadProfile{tc.profile}, nil, tc.objects...)[tc.profile.Name]
			for _, w := range tc.wants {
				if got, pub := resolved.GPUClassesFor(w.cq, w.res); !pub || !slices.Equal(got, w.want) {
					t.Errorf("GPUClassesFor(%q, %q) = (%v, %v), want (%v, true)", w.cq, w.res, got, pub, w.want)
				}
			}
		})
	}

	t.Run("MultiKueue skips manager GPU class capabilities", func(t *testing.T) {
		mk := testMultiKueueProfile("mk-gpu", "team-a")
		mk.Priorities.DisableDefaultPriorities, mk.Priorities.WorkloadPriorityClassName, mk.Priorities.PodPriorityClassName = true, "", ""
		cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{mk})
		cluster.Status.Conditions = []metav1.Condition{condition(tauv1alpha1.ConditionMultiKueueReady, metav1.ConditionTrue, "MultiKueueReady", "ready", cluster.Generation)}
		cq := testGPUClusterQueue("mk-cq", "", cqGroup([]string{"nvidia.com/gpu"}, gpuFlav("gpu-h200", "8")))
		cq.Object["spec"].(map[string]any)["admissionChecks"] = []any{"mk-check"}
		state, err := (&TauClusterReconciler{Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(
			testLocalQueue("team-a", "mk-gpu", "mk-cq"), cq,
			testAdmissionCheck("mk-check", multiKueueAdmissionCheckController),
			testLabeledRF("gpu-h200", map[string]string{labelkeys.LabelGPUClass: "h200-141gb"}),
		).Build()}).observeWorkloadProfiles(context.Background(), cluster)
		if err != nil {
			t.Fatal(err)
		}
		if _, pub := state.status.Profiles[0].GPUClassesFor("mk-cq", "nvidia.com/gpu"); pub {
			t.Fatalf("multiKueue profile published manager capabilities: %#v", state.status.Profiles[0].GPUClassCapabilities)
		}
	})
}

func TestWorkloadProfileGPUClassPerFlavorIdentityAndScaleToZeroUnobservedPool(t *testing.T) {
	p := gpuObsProfile("pool-named-gpu", "pool-named-gpu", 1, []string{"alpha"}, map[string]string{labelkeys.LabelSite: "east"})
	base := []client.Object{
		testLocalQueue("alpha", "pool-named-gpu", "pool-cq"),
		testGPUClusterQueue("pool-cq", "", cqGroup([]string{"nvidia.com/gpu"}, gpuFlav("a100-pool", "4"), gpuFlav("h200-pool", "8"), gpuFlav("west-pool", "8"))),
		testLabeledRF("a100-pool", map[string]string{"pool": "a100-pool"}),
		testLabeledRF("h200-pool", map[string]string{"pool": "h200-pool"}),
		testLabeledRF("west-pool", map[string]string{"pool": "west-pool", labelkeys.LabelSite: "west"}),
		testGPUNode("h200-0", map[string]string{"pool": "h200-pool", labelkeys.LabelSite: "east", labelkeys.LabelGPUClass: "h200-141gb"}, gpuRes("8"), true, false),
	}

	liveObjs := append(slices.Clone(base), testGPUNode("a100-0", map[string]string{"pool": "a100-pool", labelkeys.LabelSite: "east", labelkeys.LabelGPUClass: "a100-80gb"}, gpuRes("4"), true, false))
	capLive, pub := observeGPUProfiles(t, []profile.WorkloadProfile{p}, nil, liveObjs...)[p.Name].GPUClassCapabilityFor("pool-cq", "nvidia.com/gpu")
	if !pub || capLive.HasUnobservedFlavor() || !capLive.FlavorAllowsGPUClass("a100-pool", "a100-80gb") || capLive.FlavorAllowsGPUClass("a100-pool", "h200-141gb") ||
		!capLive.FlavorAllowsGPUClass("h200-pool", "h200-141gb") || capLive.FlavorAllowsGPUClass("h200-pool", "a100-80gb") || capLive.FlavorAllowsGPUClass("west-pool", "a100-80gb") {
		t.Fatalf("running per-flavor capability = (%#v, %v)", capLive, pub)
	}

	capZero, pub := observeGPUProfiles(t, []profile.WorkloadProfile{p}, nil, base...)[p.Name].GPUClassCapabilityFor("pool-cq", "nvidia.com/gpu")
	a100Cap, ok := capZero.FlavorCapability("a100-pool")
	if !pub || !capZero.HasUnobservedFlavor() || !capZero.AllowsGPUClass("a100-80gb") || !ok || !a100Cap.Unobserved || len(a100Cap.GPUClasses) != 0 ||
		capZero.FlavorAllowsGPUClass("h200-pool", "a100-80gb") || !capZero.FlavorAllowsGPUClass("h200-pool", "h200-141gb") || capZero.FlavorAllowsGPUClass("west-pool", "a100-80gb") {
		t.Fatalf("scaled-to-zero capability = (%#v, %v)", capZero, pub)
	}
}

type countingListClient struct {
	client.Client
	nodeLists, resourceSliceLists, csiCapacityLists int
}

func (c *countingListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	switch typed := list.(type) {
	case *corev1.NodeList:
		c.nodeLists++
	case *storagev1.CSIStorageCapacityList:
		c.csiCapacityLists++
	case *unstructured.UnstructuredList:
		if typed.GroupVersionKind().Kind == "ResourceSliceList" {
			c.resourceSliceLists++
		}
	}
	return c.Client.List(ctx, list, opts...)
}

func TestWorkloadProfileObservationSharesLazyInventoryAcrossProfilesAndHotVolume(t *testing.T) {
	p1 := gpuObsProfile("dra-a", "dra-queue", 1, []string{"alpha"}, nil)
	p1.HotVolume = &profile.HotVolume{StorageClassName: "local-nvme", DefaultSize: "100Gi", MaxSize: "500Gi"}
	p2 := gpuObsProfile("dra-b", "dra-queue", 1, []string{"alpha"}, nil)
	waitMode, freeCap := storagev1.VolumeBindingWaitForFirstConsumer, resource.MustParse("1Ti")
	objects := []client.Object{
		testLocalQueue("alpha", "dra-queue", "dra-cq"),
		testGPUClusterQueue("dra-cq", "", cqGroup([]string{"gpu.nvidia.com"}, cqFlavor("dra-pool", map[string]any{"gpu.nvidia.com": "8"}))),
		testLabeledRF("dra-pool", map[string]string{"pool": "dra-pool"}, "gpu-topology"),
		testKueueObject(topologyGVK, "gpu-topology"),
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "local-nvme"}, Provisioner: "local.csi.azure.com", VolumeBindingMode: &waitMode},
		&storagev1.CSIStorageCapacity{ObjectMeta: metav1.ObjectMeta{Name: "cap-0", Namespace: "kube-system"}, StorageClassName: "local-nvme", Capacity: &freeCap, NodeTopology: &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "dra-pool"}}},
		testGPUNode("dra-0", map[string]string{"pool": "dra-pool", labelkeys.LabelGPUClass: "h100-95gb"}, gpuRes("0"), true, false),
		testResourceSlice("slice-dra-0", "dra-0", "gpu.nvidia.com", "gpu-0"),
	}

	counting := &countingListClient{Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build()}
	state, err := (&TauClusterReconciler{Client: counting}).observeWorkloadProfiles(context.Background(), testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{p1, p2}))
	if err != nil || counting.nodeLists != 1 || counting.resourceSliceLists != 1 || counting.csiCapacityLists != 1 {
		t.Fatalf("shared inventory err=%v calls=(%d,%d,%d), want (1,1,1)", err, counting.nodeLists, counting.resourceSliceLists, counting.csiCapacityLists)
	}
	for _, r := range state.status.Profiles {
		if got, pub := r.GPUClassesFor("dra-cq", "gpu.nvidia.com"); !pub || !slices.Equal(got, []string{"h100-95gb"}) {
			t.Fatalf("%s GPUClassesFor = (%v, %v)", r.Name, got, pub)
		}
	}
	if hot := findCondition(state.status.Profiles[0].Conditions, profile.ConditionHotVolumeReady); hot == nil || hot.Status != metav1.ConditionTrue {
		t.Fatalf("HotVolumeReady = %#v, want True", hot)
	}

	lazy := &countingListClient{Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build()}
	if _, err := (&TauClusterReconciler{Client: lazy}).observeWorkloadProfiles(context.Background(), testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{gpuObsProfile("cpu-only", "dra-queue", 0, []string{"alpha"}, nil)})); err != nil ||
		lazy.nodeLists != 0 || lazy.resourceSliceLists != 0 || lazy.csiCapacityLists != 0 {
		t.Fatalf("cpu-only inventory err=%v calls=(%d,%d,%d), want (0,0,0)", err, lazy.nodeLists, lazy.resourceSliceLists, lazy.csiCapacityLists)
	}
}

func TestWorkloadProfileGPUClassSingleNodeDRAAndNodeShapeCapacity(t *testing.T) {
	rules := []tauv1alpha1.TauNodeLabelRule{
		{Match: tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_NC48ads_A100_v4", "Standard_NC96ads_A100_v4"}}, Labels: map[string]string{"kueue.azure.com/gpu-series": "nc-a100-v4", labelkeys.LabelGPUClass: "a100-80gb"}},
		{Match: tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_ND96isr_H200_v5"}}, Labels: map[string]string{"kueue.azure.com/gpu-series": "nd-h200-v5", labelkeys.LabelGPUClass: "h200-141gb"}},
	}
	poolRF := func(name string) *unstructured.Unstructured {
		return testLabeledRF(name, map[string]string{"pool": name})
	}
	poolNode := func(name, pool, class, gpus string) *corev1.Node {
		return readyGPUNode(name, map[string]string{"pool": pool, labelkeys.LabelGPUClass: class}, gpus)
	}
	byName := observeGPUProfiles(t,
		[]profile.WorkloadProfile{gpuObsProfile("train-8g", "train-8g", 8, []string{"alpha"}, nil), gpuObsProfile("train-4g", "train-8g", 4, []string{"alpha"}, nil)},
		rules,
		testLocalQueue("alpha", "train-8g", "gpu-cq"),
		testGPUClusterQueue("gpu-cq", "",
			cqGroup([]string{"nvidia.com/gpu"}, gpuFlav("a100-4g-live", "8"), gpuFlav("h200-8g-live", "8"), gpuFlav("a100-4g-sku-zero", "8"), gpuFlav("a100-4g-series-zero", "8"), gpuFlav("gb200-unknown-shape-zero", "8"), gpuFlav("unlabeled-pool-zero", "8")),
			cqGroup([]string{"gpu.nvidia.com"}, cqFlavor("dra-a100-4g-live", map[string]any{"gpu.nvidia.com": "8"}), cqFlavor("dra-h100-8g-live", map[string]any{"gpu.nvidia.com": "8"})),
		),
		poolRF("a100-4g-live"), poolRF("h200-8g-live"), poolRF("unlabeled-pool-zero"), poolRF("dra-a100-4g-live"), poolRF("dra-h100-8g-live"),
		testLabeledRF("a100-4g-sku-zero", map[string]string{azureVMSizeLabel: "Standard_NC96ads_A100_v4", labelkeys.LabelGPUClass: "a100-80gb"}),
		testLabeledRF("a100-4g-series-zero", map[string]string{"kueue.azure.com/gpu-series": "nc-a100-v4", labelkeys.LabelGPUClass: "a100-80gb"}),
		testLabeledRF("gb200-unknown-shape-zero", map[string]string{labelkeys.LabelGPUClass: "gb200-192gb"}),
		poolNode("a100-4g-0", "a100-4g-live", "a100-80gb", "4"), poolNode("a100-4g-1", "a100-4g-live", "a100-80gb", "4"),
		poolNode("h200-8g-0", "h200-8g-live", "h200-141gb", "8"),
		poolNode("dra-a100-0", "dra-a100-4g-live", "a100-80gb", ""), poolNode("dra-a100-1", "dra-a100-4g-live", "a100-80gb", ""),
		testResourceSlice("slice-dra-a100-0", "dra-a100-0", "gpu.nvidia.com", "gpu-0", "gpu-1", "gpu-2", "gpu-3"),
		testResourceSlice("slice-dra-a100-1", "dra-a100-1", "gpu.nvidia.com", "gpu-0", "gpu-1", "gpu-2", "gpu-3"),
		poolNode("dra-h100-0", "dra-h100-8g-live", "h100-80gb", ""),
		testResourceSlice("slice-dra-h100-0a", "dra-h100-0", "gpu.nvidia.com", "gpu-0", "gpu-1", "gpu-2", "gpu-3"),
		testResourceSlice("slice-dra-h100-0b", "dra-h100-0", "gpu.nvidia.com", "gpu-4", "gpu-5", "gpu-6", "gpu-7"),
	)

	for _, tc := range []struct {
		prof, res          string
		want               []string
		allow, reject      []string
		unobs, checkH200OK bool
	}{
		{"train-8g", "nvidia.com/gpu", []string{"gb200-192gb", "h200-141gb"}, nil, []string{"a100-4g-live", "a100-4g-sku-zero", "a100-4g-series-zero"}, true, true},
		{"train-8g", "gpu.nvidia.com", []string{"h100-80gb"}, nil, []string{"dra-a100-4g-live"}, false, false},
		{"train-4g", "nvidia.com/gpu", []string{"a100-80gb", "gb200-192gb", "h200-141gb"}, []string{"a100-4g-live", "a100-4g-sku-zero", "a100-4g-series-zero"}, nil, false, true},
		{"train-4g", "gpu.nvidia.com", []string{"a100-80gb", "h100-80gb"}, []string{"dra-a100-4g-live"}, nil, false, false},
	} {
		cap, pub := byName[tc.prof].GPUClassCapabilityFor("gpu-cq", tc.res)
		if !pub || !slices.Equal(cap.GPUClasses, tc.want) {
			t.Fatalf("%s/%s GPUClasses = (%v, %v), want (%v, true)", tc.prof, tc.res, cap.GPUClasses, pub, tc.want)
		}
		for _, f := range tc.allow {
			if !cap.FlavorAllowsGPUClass(f, "a100-80gb") {
				t.Errorf("%s/%s should allow %q", tc.prof, tc.res, f)
			}
		}
		for _, f := range tc.reject {
			if cap.FlavorAllowsGPUClass(f, "a100-80gb") {
				t.Errorf("%s/%s unexpectedly allowed %q", tc.prof, tc.res, f)
			}
		}
		if tc.checkH200OK && !cap.FlavorAllowsGPUClass("h200-8g-live", "h200-141gb") {
			t.Errorf("%s should allow h200-8g-live", tc.prof)
		}
		if tc.unobs {
			if u, ok := cap.FlavorCapability("unlabeled-pool-zero"); !cap.FlavorAllowsGPUClass("gb200-unknown-shape-zero", "gb200-192gb") || !ok || !u.Unobserved {
				t.Errorf("%s zero-shape pools mismatch: cap=%#v", tc.prof, cap.Flavors)
			}
		}
	}
}

func TestWorkloadProfileGPUClassAbsentLargerPoolCPUNonMaskingAndCombinedLabelRules(t *testing.T) {
	bothRules := []tauv1alpha1.TauNodeLabelRule{
		{Match: tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_NC96ads_A100_v4"}}, Labels: map[string]string{labelkeys.LabelGPUClass: "a100-80gb"}},
		{Match: tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_ND96amsr_A100_v4"}}, Labels: map[string]string{labelkeys.LabelGPUClass: "a100-80gb"}},
	}
	profiles := []profile.WorkloadProfile{
		gpuObsProfile("train-8g", "train-8g", 8, []string{"alpha"}, nil),
		gpuObsProfile("site-8g", "train-8g", 8, []string{"alpha"}, map[string]string{labelkeys.LabelSite: "east"}),
	}
	a100Node := func(name, vm, gpus string, unsched bool) *corev1.Node {
		return testGPUNode(name, map[string]string{azureVMSizeLabel: vm, labelkeys.LabelGPUClass: "a100-80gb"}, gpuRes(gpus), true, unsched)
	}
	for _, tc := range []struct {
		name           string
		rules          []tauv1alpha1.TauNodeLabelRule
		nodes          []client.Object
		wantA100Allow  bool
		checkEastUnobs bool
	}{
		{
			name: "live 4g does not mask absent 8g pool and CPU node does not mask east GPU pool", rules: bothRules,
			nodes: []client.Object{
				a100Node("a100-4g-0", "Standard_NC96ads_A100_v4", "4", false),
				testGPUNode("east-cpu-0", map[string]string{azureVMSizeLabel: "Standard_D16ds_v6", labelkeys.LabelSite: "east"}, corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("16")}, true, false),
			},
			wantA100Allow: true, checkEastUnobs: true,
		},
		{
			name: "cordoned 8g pool is present so not treated as absent", rules: bothRules,
			nodes: []client.Object{a100Node("a100-4g-0", "Standard_NC96ads_A100_v4", "4", false), a100Node("a100-8g-cordoned", "Standard_ND96amsr_A100_v4", "8", true)},
		},
		{
			name: "two live 4g nodes without configured 8g pool do not sum to 8", rules: bothRules[:1],
			nodes: []client.Object{a100Node("a100-4g-0", "Standard_NC96ads_A100_v4", "4", false), a100Node("a100-4g-1", "Standard_NC96ads_A100_v4", "4", false)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := append([]client.Object{
				testLocalQueue("alpha", "train-8g", "gpu-cq"),
				testGPUClusterQueue("gpu-cq", "", cqGroup([]string{"nvidia.com/gpu"}, gpuFlav("a100-shared", "16"), gpuFlav("east-site-gpu", "16"))),
				testLabeledRF("a100-shared", map[string]string{labelkeys.LabelGPUClass: "a100-80gb"}),
				testLabeledRF("east-site-gpu", map[string]string{labelkeys.LabelSite: "east"}),
			}, tc.nodes...)
			byName := observeGPUProfiles(t, profiles, tc.rules, objs...)
			cap8, pub := byName["train-8g"].GPUClassCapabilityFor("gpu-cq", "nvidia.com/gpu")
			if !pub || cap8.FlavorAllowsGPUClass("a100-shared", "a100-80gb") != tc.wantA100Allow {
				t.Fatalf("train-8g a100-shared allow = %v, want %v (cap=%#v)", cap8.FlavorAllowsGPUClass("a100-shared", "a100-80gb"), tc.wantA100Allow, cap8)
			}
			if tc.checkEastUnobs {
				siteCap, pub := byName["site-8g"].GPUClassCapabilityFor("gpu-cq", "nvidia.com/gpu")
				if east, ok := siteCap.FlavorCapability("east-site-gpu"); !pub || !ok || !east.Unobserved {
					t.Fatalf("CPU node masked east-site-gpu: (%#v, %v)", east, ok)
				}
			}
		})
	}

	combined := map[string]string{"pool": "shared", labelkeys.LabelGPUClass: "a100-80gb"}
	base4g := tauv1alpha1.TauNodeLabelRule{Match: tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_NC96ads_A100_v4"}}, Labels: combined}
	splitRules := []tauv1alpha1.TauNodeLabelRule{
		base4g,
		{Match: tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_ND96amsr_A100_v4"}}, Labels: map[string]string{"pool": "shared"}},
		{Match: tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_ND96amsr_A100_v4"}}, Labels: map[string]string{labelkeys.LabelGPUClass: "a100-80gb"}},
	}
	for _, tc := range []struct {
		name      string
		rules     []tauv1alpha1.TauNodeLabelRule
		wantCap   int64
		wantKnown bool
	}{
		{"split compatible rules combine to 8", splitRules, 8, true},
		{"conflicting conditional match labels fall back to 4", []tauv1alpha1.TauNodeLabelRule{
			base4g,
			{Match: tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_ND96amsr_A100_v4"}, Labels: map[string]string{"zone": "east"}}, Labels: map[string]string{"pool": "shared"}},
			{Match: tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_ND96amsr_A100_v4"}, Labels: map[string]string{"zone": "west"}}, Labels: map[string]string{labelkeys.LabelGPUClass: "a100-80gb"}},
		}, 4, true},
		{"vm-agnostic rules make capacity inconclusive", []tauv1alpha1.TauNodeLabelRule{
			base4g,
			{Match: tauv1alpha1.TauNodeMatch{Labels: map[string]string{"agentpool": "custom-8g"}}, Labels: map[string]string{"pool": "shared"}},
			{Match: tauv1alpha1.TauNodeMatch{Labels: map[string]string{"agentpool": "custom-8g"}}, Labels: map[string]string{labelkeys.LabelGPUClass: "a100-80gb"}},
		}, 0, false},
	} {
		if got, known := configuredNodeGPUCapacity(combined, tc.rules, nvidiaGPUResourceName); known != tc.wantKnown || got != tc.wantCap {
			t.Errorf("%s: configuredNodeGPUCapacity = (%d, %v), want (%d, %v)", tc.name, got, known, tc.wantCap, tc.wantKnown)
		}
	}

	capZero, pub := observeGPUProfiles(t, []profile.WorkloadProfile{gpuObsProfile("train-8g", "train-8g", 8, []string{"alpha"}, nil)}, splitRules,
		testLocalQueue("alpha", "train-8g", "gpu-cq"),
		testGPUClusterQueue("gpu-cq", "", cqGroup([]string{"nvidia.com/gpu"}, gpuFlav("shared-a100", "8"))),
		testLabeledRF("shared-a100", combined),
	)["train-8g"].GPUClassCapabilityFor("gpu-cq", "nvidia.com/gpu")
	if !pub || !capZero.FlavorAllowsGPUClass("shared-a100", "a100-80gb") {
		t.Fatalf("zero-node split rules should allow a100-80gb: (%#v, %v)", capZero, pub)
	}
}
