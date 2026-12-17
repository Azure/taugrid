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

func TestWorkloadProfileObservesGPUClassCapabilitiesPerQueueResourceAndSelector(t *testing.T) {
	p := testWorkloadProfile("research", []string{"ns-east", "ns-west"})
	p.Priorities.DisableDefaultPriorities = true
	p.Priorities.WorkloadPriorityClassName = ""
	p.Priorities.PodPriorityClassName = ""
	p.NodeSelector = map[string]string{labelkeys.LabelSite: "east"}

	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{p})

	cqEast := testGPUClusterQueue("east-cq", []map[string]any{
		{
			"coveredResources": []any{"nvidia.com/gpu", "nvidia.com/mig-1g.18gb", "nvidia.com/mig-3g.71gb", "gpu.nvidia.com"},
			"flavors": []any{
				map[string]any{
					"name": "shared-gpu",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "16"},
						map[string]any{"name": "nvidia.com/mig-1g.18gb", "nominalQuota": "7"},
						map[string]any{"name": "nvidia.com/mig-3g.71gb", "nominalQuota": "2"},
						map[string]any{"name": "gpu.nvidia.com", "nominalQuota": "8"},
					},
				},
			},
		},
	})
	cqWest := testGPUClusterQueue("west-cq", []map[string]any{
		{
			"coveredResources": []any{"nvidia.com/gpu"},
			"flavors": []any{
				map[string]any{
					"name": "west-only-h200",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
			},
		},
	})

	objects := []client.Object{
		testLocalQueue("ns-east", "research", "east-cq"),
		testLocalQueue("ns-west", "research", "west-cq"),
		cqEast,
		cqWest,
		testLabeledResourceFlavor("shared-gpu", map[string]string{}),
		testLabeledResourceFlavor("west-only-h200", map[string]string{
			labelkeys.LabelSite:     "west",
			labelkeys.LabelGPUClass: "h200-141gb",
		}),
		testGPUNode("west-h200", map[string]string{
			labelkeys.LabelSite:     "west",
			labelkeys.LabelGPUClass: "h200-141gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, true, false),
		testGPUNode("east-a100", map[string]string{
			labelkeys.LabelSite:     "east",
			labelkeys.LabelGPUClass: "a100-80gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, true, false),
		testGPUNode("east-upper-h200", map[string]string{
			labelkeys.LabelSite:     "east",
			labelkeys.LabelGPUClass: "H200-141GB",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, true, false),
		testGPUNode("east-dra-h100", map[string]string{
			labelkeys.LabelSite:     "east",
			labelkeys.LabelGPUClass: "h100-95gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("0")}, true, false),
		testGPUNode("east-mig-h200", map[string]string{
			labelkeys.LabelSite:     "east",
			labelkeys.LabelGPUClass: "h200-141gb",
		}, corev1.ResourceList{
			"nvidia.com/mig-1g.18gb": resource.MustParse("7"),
			"nvidia.com/mig-3g.71gb": resource.MustParse("0"),
		}, true, false),
		testGPUNode("east-notready-b200", map[string]string{
			labelkeys.LabelSite:     "east",
			labelkeys.LabelGPUClass: "b200-180gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, false, false),
		testGPUNode("east-cordoned-l40s", map[string]string{
			labelkeys.LabelSite:     "east",
			labelkeys.LabelGPUClass: "l40s-48gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, true, true),
		testResourceSlice("slice-dra-h100", "east-dra-h100", "gpu.nvidia.com", []string{"gpu-0"}),
	}

	reconciler := &TauClusterReconciler{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build(),
	}
	state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles() error = %v", err)
	}
	resolved := state.status.Profiles[0]

	assertClasses := func(cq, res string, want []string) {
		t.Helper()
		got, published := resolved.GPUClassesFor(cq, res)
		if !published {
			t.Fatalf("GPUClassesFor(%q, %q) published=false, want true", cq, res)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("GPUClassesFor(%q, %q) = %v, want %v", cq, res, got, want)
		}
	}

	assertClasses("east-cq", "nvidia.com/gpu", []string{"H200-141GB", "a100-80gb"})
	assertClasses("east-cq", "gpu.nvidia.com", []string{"h100-95gb"})
	assertClasses("east-cq", "nvidia.com/mig-1g.18gb", []string{"h200-141gb"})
	assertClasses("east-cq", "nvidia.com/mig-3g.71gb", nil)
	assertClasses("west-cq", "nvidia.com/gpu", nil)
}

func TestWorkloadProfileGPUClassCapabilitiesPreserveScaleToZeroFlavor(t *testing.T) {
	p := testWorkloadProfile("unconstrained-gpu", []string{"alpha"})
	p.Placement = profile.PlacementUnconstrained
	p.Priorities.DisableDefaultPriorities = true
	p.Priorities.WorkloadPriorityClassName = ""
	p.Priorities.PodPriorityClassName = ""

	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{p})
	cq := testGPUClusterQueue("gpu-cq", []map[string]any{
		{
			"coveredResources": []any{"nvidia.com/gpu"},
			"flavors": []any{
				map[string]any{
					"name": "gpu-h200-141gb",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
				map[string]any{
					"name": "gpu-a100-80gb",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
			},
		},
	})

	objects := []client.Object{
		testLocalQueue("alpha", "unconstrained-gpu", "gpu-cq"),
		cq,
		testLabeledResourceFlavor("gpu-h200-141gb", map[string]string{labelkeys.LabelGPUClass: "h200-141gb"}),
		testLabeledResourceFlavor("gpu-a100-80gb", map[string]string{labelkeys.LabelGPUClass: "a100-80gb"}),
		testGPUNode("a100-cordoned", map[string]string{labelkeys.LabelGPUClass: "a100-80gb"},
			corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, true, true),
	}

	reconciler := &TauClusterReconciler{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build(),
	}
	state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles() error = %v", err)
	}
	got, published := state.status.Profiles[0].GPUClassesFor("gpu-cq", "nvidia.com/gpu")
	if !published || !slices.Equal(got, []string{"h200-141gb"}) {
		t.Fatalf("GPUClassesFor scale-to-zero = (%v, %v), want ([h200-141gb], true)", got, published)
	}
}

func TestWorkloadProfileGPUClassCapabilitiesIgnoreUnrequestedDisjointResourceGroups(t *testing.T) {
	p := testWorkloadProfile("mixed-gpu", []string{"alpha"})
	p.Placement = profile.PlacementUnconstrained
	p.Priorities.DisableDefaultPriorities = true
	p.Priorities.WorkloadPriorityClassName = ""
	p.Priorities.PodPriorityClassName = ""

	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{p})
	cq := testGPUClusterQueue("mixed-cq", []map[string]any{
		{
			"coveredResources": []any{"cpu", "memory"},
			"flavors": []any{
				map[string]any{
					"name": "common-compute",
					"resources": []any{
						map[string]any{"name": "cpu", "nominalQuota": "64"},
						map[string]any{"name": "memory", "nominalQuota": "256Gi"},
					},
				},
			},
		},
		{
			"coveredResources": []any{"nvidia.com/gpu"},
			"flavors": []any{
				map[string]any{
					"name": "dp-a100",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
				map[string]any{
					"name": "dp-h200-zero",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
			},
		},
		{
			"coveredResources": []any{"gpu.nvidia.com"},
			"flavors": []any{
				map[string]any{
					"name": "dra-h100",
					"resources": []any{
						map[string]any{"name": "gpu.nvidia.com", "nominalQuota": "8"},
					},
				},
				map[string]any{
					"name": "dra-b200-zero",
					"resources": []any{
						map[string]any{"name": "gpu.nvidia.com", "nominalQuota": "8"},
					},
				},
			},
		},
	})

	objects := []client.Object{
		testLocalQueue("alpha", "mixed-gpu", "mixed-cq"),
		cq,
		testLabeledResourceFlavor("common-compute", map[string]string{"pool-tier": "gpu"}),
		testLabeledResourceFlavor("dp-a100", map[string]string{
			"pool-tier":             "gpu",
			"gpu-mode":              "device-plugin",
			labelkeys.LabelGPUClass: "a100-80gb",
		}),
		testLabeledResourceFlavor("dp-h200-zero", map[string]string{
			"pool-tier":             "gpu",
			"gpu-mode":              "device-plugin",
			labelkeys.LabelGPUClass: "h200-141gb",
		}),
		testLabeledResourceFlavor("dra-h100", map[string]string{
			"pool-tier":             "gpu",
			"gpu-mode":              "dra",
			labelkeys.LabelGPUClass: "h100-95gb",
		}),
		testLabeledResourceFlavor("dra-b200-zero", map[string]string{
			"pool-tier":             "gpu",
			"gpu-mode":              "dra",
			labelkeys.LabelGPUClass: "b200-180gb",
		}),
		testGPUNode("dp-a100-0", map[string]string{
			"pool-tier":             "gpu",
			"gpu-mode":              "device-plugin",
			labelkeys.LabelGPUClass: "a100-80gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, true, false),
		testGPUNode("dra-h100-0", map[string]string{
			"pool-tier":             "gpu",
			"gpu-mode":              "dra",
			labelkeys.LabelGPUClass: "h100-95gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("0")}, true, false),
		testResourceSlice("slice-dra-h100-0", "dra-h100-0", "gpu.nvidia.com", []string{"gpu-0"}),
	}

	reconciler := &TauClusterReconciler{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build(),
	}
	state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles() error = %v", err)
	}
	resolved := state.status.Profiles[0]

	dpClasses, published := resolved.GPUClassesFor("mixed-cq", "nvidia.com/gpu")
	if !published || !slices.Equal(dpClasses, []string{"a100-80gb", "h200-141gb"}) {
		t.Fatalf("device-plugin GPUClassesFor = (%v, %v), want ([a100-80gb h200-141gb], true)", dpClasses, published)
	}
	draClasses, published := resolved.GPUClassesFor("mixed-cq", "gpu.nvidia.com")
	if !published || !slices.Equal(draClasses, []string{"b200-180gb", "h100-95gb"}) {
		t.Fatalf("DRA GPUClassesFor = (%v, %v), want ([b200-180gb h100-95gb], true)", draClasses, published)
	}
}

func TestWorkloadProfileGPUClassCapabilitiesIgnoreSeparateCPUOnlyResourceGroup(t *testing.T) {
	p := testWorkloadProfile("gpu-only-job", []string{"alpha"})
	p.Placement = profile.PlacementUnconstrained
	p.Priorities.DisableDefaultPriorities = true
	p.Priorities.WorkloadPriorityClassName = ""
	p.Priorities.PodPriorityClassName = ""

	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{p})
	cq := testGPUClusterQueue("split-cq", []map[string]any{
		{
			"coveredResources": []any{"cpu", "memory"},
			"flavors": []any{
				map[string]any{
					"name": "cpu-only",
					"resources": []any{
						map[string]any{"name": "cpu", "nominalQuota": "64"},
						map[string]any{"name": "memory", "nominalQuota": "256Gi"},
					},
				},
			},
		},
		{
			"coveredResources": []any{"nvidia.com/gpu"},
			"flavors": []any{
				map[string]any{
					"name": "gpu-a100-pool",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
				map[string]any{
					"name": "gpu-h200-zero",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
			},
		},
	})

	objects := []client.Object{
		testLocalQueue("alpha", "gpu-only-job", "split-cq"),
		cq,
		testLabeledResourceFlavor("cpu-only", map[string]string{"node-type": "cpu"}),
		testLabeledResourceFlavor("gpu-a100-pool", map[string]string{"node-type": "gpu", "pool": "a100-pool"}),
		testLabeledResourceFlavor("gpu-h200-zero", map[string]string{
			"node-type":             "gpu",
			labelkeys.LabelGPUClass: "h200-141gb",
		}),
		testGPUNode("gpu-a100-0", map[string]string{
			"node-type":             "gpu",
			"pool":                  "a100-pool",
			labelkeys.LabelGPUClass: "a100-80gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, true, false),
	}

	reconciler := &TauClusterReconciler{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build(),
	}
	state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles() error = %v", err)
	}
	got, published := state.status.Profiles[0].GPUClassesFor("split-cq", "nvidia.com/gpu")
	if !published || !slices.Equal(got, []string{"a100-80gb", "h200-141gb"}) {
		t.Fatalf("GPUClassesFor with separate CPU-only group = (%v, %v), want ([a100-80gb h200-141gb], true)", got, published)
	}
}

func TestWorkloadProfileSkipsManagerGPUClassCapabilitiesForMultiKueue(t *testing.T) {
	p := testMultiKueueProfile("mk-gpu", "team-a")
	p.Priorities.DisableDefaultPriorities = true
	p.Priorities.WorkloadPriorityClassName = ""
	p.Priorities.PodPriorityClassName = ""

	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{p})
	cluster.Status.Conditions = []metav1.Condition{
		condition(tauv1alpha1.ConditionMultiKueueReady, metav1.ConditionTrue, "MultiKueueReady", "ready", cluster.Generation),
	}
	cq := testGPUClusterQueue("mk-cq", []map[string]any{
		{
			"coveredResources": []any{"nvidia.com/gpu"},
			"flavors": []any{
				map[string]any{
					"name": "gpu-h200-141gb",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
			},
		},
	})
	cq.Object["spec"].(map[string]any)["admissionChecks"] = []any{"mk-check"}

	objects := []client.Object{
		testLocalQueue("team-a", "mk-gpu", "mk-cq"),
		cq,
		testAdmissionCheck("mk-check", multiKueueAdmissionCheckController),
		testLabeledResourceFlavor("gpu-h200-141gb", map[string]string{labelkeys.LabelGPUClass: "h200-141gb"}),
	}

	reconciler := &TauClusterReconciler{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build(),
	}
	state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles() error = %v", err)
	}
	if _, published := state.status.Profiles[0].GPUClassesFor("mk-cq", "nvidia.com/gpu"); published {
		t.Fatalf("multiKueue profile unexpectedly published manager GPU capabilities: %#v", state.status.Profiles[0].GPUClassCapabilities)
	}
}

func TestWorkloadProfileGPUClassCapabilitiesPreservePerFlavorIdentityAndScaleToZeroUnobservedPool(t *testing.T) {
	p := testWorkloadProfile("pool-named-gpu", []string{"alpha"})
	p.Placement = profile.PlacementUnconstrained
	p.NodeSelector = map[string]string{labelkeys.LabelSite: "east"}
	p.Priorities.DisableDefaultPriorities = true
	p.Priorities.WorkloadPriorityClassName = ""
	p.Priorities.PodPriorityClassName = ""

	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{p})
	cq := testGPUClusterQueue("pool-cq", []map[string]any{
		{
			"coveredResources": []any{"nvidia.com/gpu"},
			"flavors": []any{
				map[string]any{
					"name": "a100-pool",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "4"},
					},
				},
				map[string]any{
					"name": "h200-pool",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
				map[string]any{
					"name": "west-pool",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
			},
		},
	})

	baseObjects := []client.Object{
		testLocalQueue("alpha", "pool-named-gpu", "pool-cq"),
		cq,
		testLabeledResourceFlavor("a100-pool", map[string]string{"pool": "a100-pool"}),
		testLabeledResourceFlavor("h200-pool", map[string]string{"pool": "h200-pool"}),
		testLabeledResourceFlavor("west-pool", map[string]string{"pool": "west-pool", labelkeys.LabelSite: "west"}),
		testGPUNode("h200-0", map[string]string{
			"pool":                  "h200-pool",
			labelkeys.LabelSite:     "east",
			labelkeys.LabelGPUClass: "h200-141gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, true, false),
	}

	// While a100-pool has a Ready node, each pool flavor carries its own observed GPU class.
	withA100 := append(slices.Clone(baseObjects), testGPUNode("a100-0", map[string]string{
		"pool":                  "a100-pool",
		labelkeys.LabelSite:     "east",
		labelkeys.LabelGPUClass: "a100-80gb",
	}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("4")}, true, false))

	reconciler := &TauClusterReconciler{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(withA100...).Build(),
	}
	state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles(running) error = %v", err)
	}
	cap, published := state.status.Profiles[0].GPUClassCapabilityFor("pool-cq", "nvidia.com/gpu")
	if !published {
		t.Fatal("expected published capability for pool-cq")
	}
	if !cap.FlavorAllowsGPUClass("a100-pool", "a100-80gb") || cap.FlavorAllowsGPUClass("a100-pool", "h200-141gb") {
		t.Fatalf("a100-pool capability = %#v, want a100-80gb only", cap.Flavors)
	}
	if !cap.FlavorAllowsGPUClass("h200-pool", "h200-141gb") || cap.FlavorAllowsGPUClass("h200-pool", "a100-80gb") {
		t.Fatalf("h200-pool capability = %#v, want h200-141gb only", cap.Flavors)
	}
	if cap.FlavorAllowsGPUClass("west-pool", "a100-80gb") {
		t.Fatalf("incompatible west-pool should not be included in capabilities: %#v", cap.Flavors)
	}
	if cap.HasUnobservedFlavor() {
		t.Fatalf("expected no unobserved flavors while all compatible pools have nodes: %#v", cap.Flavors)
	}

	// Once a100-pool scales to zero, it is marked unobserved rather than a known mismatch,
	// while h200-pool stays observed-only for h200-141gb and west-pool stays excluded.
	reconcilerZero := &TauClusterReconciler{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(baseObjects...).Build(),
	}
	stateZero, err := reconcilerZero.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles(scaled-to-zero) error = %v", err)
	}
	capZero, published := stateZero.status.Profiles[0].GPUClassCapabilityFor("pool-cq", "nvidia.com/gpu")
	if !published {
		t.Fatal("expected published capability after scale-to-zero")
	}
	if !capZero.HasUnobservedFlavor() || !capZero.AllowsGPUClass("a100-80gb") {
		t.Fatalf("scaled-to-zero pool-named flavor should remain eligible for scale-up: %#v", capZero)
	}
	a100Cap, ok := capZero.FlavorCapability("a100-pool")
	if !ok || !a100Cap.Unobserved || len(a100Cap.GPUClasses) != 0 {
		t.Fatalf("a100-pool scaled-to-zero capability = (%#v, %v), want Unobserved=true", a100Cap, ok)
	}
	if capZero.FlavorAllowsGPUClass("h200-pool", "a100-80gb") || !capZero.FlavorAllowsGPUClass("h200-pool", "h200-141gb") {
		t.Fatalf("h200-pool capability changed unexpectedly: %#v", capZero.Flavors)
	}
	if capZero.FlavorAllowsGPUClass("west-pool", "a100-80gb") {
		t.Fatalf("incompatible west-pool should remain excluded after scale-to-zero: %#v", capZero.Flavors)
	}
}

type countingListClient struct {
	client.Client
	nodeLists          int
	resourceSliceLists int
	csiCapacityLists   int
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
	p1 := testWorkloadProfile("dra-a", []string{"alpha"})
	p1.DefaultLocalQueue = "dra-queue"
	p1.Placement = profile.PlacementUnconstrained
	p1.Priorities.DisableDefaultPriorities = true
	p1.Priorities.WorkloadPriorityClassName = ""
	p1.Priorities.PodPriorityClassName = ""
	p1.HotVolume = &profile.HotVolume{
		StorageClassName: "local-nvme",
		DefaultSize:      "100Gi",
		MaxSize:          "500Gi",
	}

	p2 := testWorkloadProfile("dra-b", []string{"alpha"})
	p2.DefaultLocalQueue = "dra-queue"
	p2.Placement = profile.PlacementUnconstrained
	p2.Priorities.DisableDefaultPriorities = true
	p2.Priorities.WorkloadPriorityClassName = ""
	p2.Priorities.PodPriorityClassName = ""

	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{p1, p2})
	cq := testGPUClusterQueue("dra-cq", []map[string]any{
		{
			"coveredResources": []any{"gpu.nvidia.com"},
			"flavors": []any{
				map[string]any{
					"name": "dra-pool",
					"resources": []any{
						map[string]any{"name": "gpu.nvidia.com", "nominalQuota": "8"},
					},
				},
			},
		},
	})
	waitMode := storagev1.VolumeBindingWaitForFirstConsumer
	freeCap := resource.MustParse("1Ti")
	objects := []client.Object{
		testLocalQueue("alpha", "dra-queue", "dra-cq"),
		cq,
		testLabeledResourceFlavor("dra-pool", map[string]string{"pool": "dra-pool"}),
		&storagev1.StorageClass{
			ObjectMeta:        metav1.ObjectMeta{Name: "local-nvme"},
			Provisioner:       "local.csi.azure.com",
			VolumeBindingMode: &waitMode,
		},
		&storagev1.CSIStorageCapacity{
			ObjectMeta:       metav1.ObjectMeta{Name: "cap-0", Namespace: "kube-system"},
			StorageClassName: "local-nvme",
			Capacity:         &freeCap,
			NodeTopology:     &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "dra-pool"}},
		},
		testGPUNode("dra-0", map[string]string{
			"pool":                  "dra-pool",
			labelkeys.LabelGPUClass: "h100-95gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("0")}, true, false),
		testResourceSlice("slice-dra-0", "dra-0", "gpu.nvidia.com", []string{"gpu-0"}),
	}

	counting := &countingListClient{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build(),
	}
	reconciler := &TauClusterReconciler{Client: counting}
	state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles() error = %v", err)
	}
	if counting.nodeLists != 1 {
		t.Fatalf("Node List calls = %d, want 1 shared call across two profiles and hot-volume check", counting.nodeLists)
	}
	if counting.resourceSliceLists != 1 {
		t.Fatalf("ResourceSlice List calls = %d, want 1 shared call across two DRA profiles", counting.resourceSliceLists)
	}
	if counting.csiCapacityLists != 1 {
		t.Fatalf("CSIStorageCapacity List calls = %d, want 1", counting.csiCapacityLists)
	}
	if len(state.status.Profiles) != 2 {
		t.Fatalf("observed profiles = %d, want 2", len(state.status.Profiles))
	}
	for _, resolved := range state.status.Profiles {
		got, published := resolved.GPUClassesFor("dra-cq", "gpu.nvidia.com")
		if !published || !slices.Equal(got, []string{"h100-95gb"}) {
			t.Fatalf("profile %q GPUClassesFor = (%v, %v), want ([h100-95gb], true)", resolved.Name, got, published)
		}
	}
	hotCond := findCondition(state.status.Profiles[0].Conditions, profile.ConditionHotVolumeReady)
	if hotCond == nil || hotCond.Status != metav1.ConditionTrue {
		t.Fatalf("dra-a HotVolumeReady = %#v, want True", hotCond)
	}

	// Verify inventory remains lazy when no profile needs Nodes or ResourceSlices.
	cpuOnly := testWorkloadProfile("cpu-only", []string{"alpha"})
	cpuOnly.DefaultLocalQueue = "dra-queue"
	cpuOnly.GPUsPerWorker = 0
	cpuOnly.Priorities.DisableDefaultPriorities = true
	cpuOnly.Priorities.WorkloadPriorityClassName = ""
	cpuOnly.Priorities.PodPriorityClassName = ""
	lazyCounting := &countingListClient{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build(),
	}
	lazyReconciler := &TauClusterReconciler{Client: lazyCounting}
	if _, err := lazyReconciler.observeWorkloadProfiles(context.Background(), testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{cpuOnly})); err != nil {
		t.Fatalf("observeWorkloadProfiles(cpu-only) error = %v", err)
	}
	if lazyCounting.nodeLists != 0 || lazyCounting.resourceSliceLists != 0 || lazyCounting.csiCapacityLists != 0 {
		t.Fatalf("cpu-only profile eagerly listed inventory: nodes=%d slices=%d csi=%d",
			lazyCounting.nodeLists, lazyCounting.resourceSliceLists, lazyCounting.csiCapacityLists)
	}
}

func testGPUClusterQueue(name string, resourceGroups []map[string]any) *unstructured.Unstructured {
	rawGroups := make([]any, 0, len(resourceGroups))
	for _, g := range resourceGroups {
		rawGroups = append(rawGroups, g)
	}
	object := testKueueObject(clusterQueueGVK, name)
	object.Object["spec"] = map[string]any{"resourceGroups": rawGroups}
	object.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Active", "status": "True"}}}
	return object
}

func testLabeledResourceFlavor(name string, nodeLabels map[string]string) *unstructured.Unstructured {
	object := testKueueObject(resourceFlavorGVK, name)
	rawLabels := make(map[string]any, len(nodeLabels))
	for k, v := range nodeLabels {
		rawLabels[k] = v
	}
	object.Object["spec"] = map[string]any{"nodeLabels": rawLabels}
	return object
}

func testGPUNode(name string, nodeLabels map[string]string, allocatable corev1.ResourceList, ready, unschedulable bool) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: nodeLabels},
		Spec:       corev1.NodeSpec{Unschedulable: unschedulable},
		Status: corev1.NodeStatus{
			Allocatable: allocatable,
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
		},
	}
}

func TestWorkloadProfileGPUClassCapabilitiesRequireSingleNodeOrNodeShapeCapacity(t *testing.T) {
	p8 := testWorkloadProfile("train-8g", []string{"alpha"})
	p8.GPUsPerWorker = 8
	p8.Placement = profile.PlacementUnconstrained
	p8.Priorities.DisableDefaultPriorities = true
	p8.Priorities.WorkloadPriorityClassName = ""
	p8.Priorities.PodPriorityClassName = ""

	p4 := testWorkloadProfile("train-4g", []string{"alpha"})
	p4.DefaultLocalQueue = "train-8g"
	p4.GPUsPerWorker = 4
	p4.Placement = profile.PlacementUnconstrained
	p4.Priorities.DisableDefaultPriorities = true
	p4.Priorities.WorkloadPriorityClassName = ""
	p4.Priorities.PodPriorityClassName = ""

	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{p8, p4})
	cluster.Spec.Nodes.LabelRules = []tauv1alpha1.TauNodeLabelRule{
		{
			Match: tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_NC48ads_A100_v4", "Standard_NC96ads_A100_v4"}},
			Labels: map[string]string{
				"kueue.azure.com/gpu-series": "nc-a100-v4",
				labelkeys.LabelGPUClass:      "a100-80gb",
			},
		},
		{
			Match: tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_ND96isr_H200_v5"}},
			Labels: map[string]string{
				"kueue.azure.com/gpu-series": "nd-h200-v5",
				labelkeys.LabelGPUClass:      "h200-141gb",
			},
		},
	}

	cq := testGPUClusterQueue("gpu-cq", []map[string]any{
		{
			"coveredResources": []any{"nvidia.com/gpu"},
			"flavors": []any{
				map[string]any{
					"name": "a100-4g-live",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
				map[string]any{
					"name": "h200-8g-live",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
				map[string]any{
					"name": "a100-4g-sku-zero",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
				map[string]any{
					"name": "a100-4g-series-zero",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
				map[string]any{
					"name": "gb200-unknown-shape-zero",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
				map[string]any{
					"name": "unlabeled-pool-zero",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
			},
		},
		{
			"coveredResources": []any{"gpu.nvidia.com"},
			"flavors": []any{
				map[string]any{
					"name": "dra-a100-4g-live",
					"resources": []any{
						map[string]any{"name": "gpu.nvidia.com", "nominalQuota": "8"},
					},
				},
				map[string]any{
					"name": "dra-h100-8g-live",
					"resources": []any{
						map[string]any{"name": "gpu.nvidia.com", "nominalQuota": "8"},
					},
				},
			},
		},
	})

	objects := []client.Object{
		testLocalQueue("alpha", "train-8g", "gpu-cq"),
		cq,
		testLabeledResourceFlavor("a100-4g-live", map[string]string{"pool": "a100-4g-live"}),
		testLabeledResourceFlavor("h200-8g-live", map[string]string{"pool": "h200-8g-live"}),
		testLabeledResourceFlavor("a100-4g-sku-zero", map[string]string{
			azureVMSizeLabel:        "Standard_NC96ads_A100_v4",
			labelkeys.LabelGPUClass: "a100-80gb",
		}),
		testLabeledResourceFlavor("a100-4g-series-zero", map[string]string{
			"kueue.azure.com/gpu-series": "nc-a100-v4",
			labelkeys.LabelGPUClass:      "a100-80gb",
		}),
		testLabeledResourceFlavor("gb200-unknown-shape-zero", map[string]string{
			labelkeys.LabelGPUClass: "gb200-192gb",
		}),
		testLabeledResourceFlavor("unlabeled-pool-zero", map[string]string{
			"pool": "unlabeled-pool-zero",
		}),
		testLabeledResourceFlavor("dra-a100-4g-live", map[string]string{"pool": "dra-a100-4g-live"}),
		testLabeledResourceFlavor("dra-h100-8g-live", map[string]string{"pool": "dra-h100-8g-live"}),
		// Two 4-GPU A100 nodes satisfy 8 GPUs of aggregate quota, but neither node can run an 8-GPU worker.
		testGPUNode("a100-4g-0", map[string]string{
			"pool":                  "a100-4g-live",
			labelkeys.LabelGPUClass: "a100-80gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("4")}, true, false),
		testGPUNode("a100-4g-1", map[string]string{
			"pool":                  "a100-4g-live",
			labelkeys.LabelGPUClass: "a100-80gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("4")}, true, false),
		// One 8-GPU H200 node satisfies an 8-GPU worker.
		testGPUNode("h200-8g-0", map[string]string{
			"pool":                  "h200-8g-live",
			labelkeys.LabelGPUClass: "h200-141gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, true, false),
		// Two 4-GPU DRA A100 nodes cannot satisfy an 8-GPU DRA worker.
		testGPUNode("dra-a100-0", map[string]string{
			"pool":                  "dra-a100-4g-live",
			labelkeys.LabelGPUClass: "a100-80gb",
		}, corev1.ResourceList{}, true, false),
		testGPUNode("dra-a100-1", map[string]string{
			"pool":                  "dra-a100-4g-live",
			labelkeys.LabelGPUClass: "a100-80gb",
		}, corev1.ResourceList{}, true, false),
		testResourceSlice("slice-dra-a100-0", "dra-a100-0", "gpu.nvidia.com", []string{"gpu-0", "gpu-1", "gpu-2", "gpu-3"}),
		testResourceSlice("slice-dra-a100-1", "dra-a100-1", "gpu.nvidia.com", []string{"gpu-0", "gpu-1", "gpu-2", "gpu-3"}),
		// One 8-GPU DRA H100 node split across two 4-device ResourceSlices satisfies an 8-GPU DRA worker.
		testGPUNode("dra-h100-0", map[string]string{
			"pool":                  "dra-h100-8g-live",
			labelkeys.LabelGPUClass: "h100-80gb",
		}, corev1.ResourceList{}, true, false),
		testResourceSlice("slice-dra-h100-0a", "dra-h100-0", "gpu.nvidia.com", []string{"gpu-0", "gpu-1", "gpu-2", "gpu-3"}),
		testResourceSlice("slice-dra-h100-0b", "dra-h100-0", "gpu.nvidia.com", []string{"gpu-4", "gpu-5", "gpu-6", "gpu-7"}),
	}

	reconciler := &TauClusterReconciler{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build(),
	}
	state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles() error = %v", err)
	}
	byName := make(map[string]profile.ResolvedWorkloadProfile, len(state.status.Profiles))
	for _, resolved := range state.status.Profiles {
		byName[resolved.Name] = resolved
	}

	// 8-GPU profile: rejects live 4-GPU A100 nodes and scaled-down 4-GPU A100 shapes,
	// accepts live 8-GPU H200 and preserves scaled-down pools without a smaller configured node shape.
	cap8, published := byName["train-8g"].GPUClassCapabilityFor("gpu-cq", "nvidia.com/gpu")
	if !published {
		t.Fatal("train-8g nvidia.com/gpu capability not published")
	}
	if !slices.Equal(cap8.GPUClasses, []string{"gb200-192gb", "h200-141gb"}) {
		t.Fatalf("train-8g nvidia.com/gpu GPUClasses = %v, want [gb200-192gb h200-141gb]", cap8.GPUClasses)
	}
	for _, rejected := range []string{"a100-4g-live", "a100-4g-sku-zero", "a100-4g-series-zero"} {
		if cap8.FlavorAllowsGPUClass(rejected, "a100-80gb") {
			t.Fatalf("train-8g unexpectedly allowed 4-GPU flavor %q for a100-80gb: %#v", rejected, cap8.Flavors)
		}
	}
	if !cap8.FlavorAllowsGPUClass("h200-8g-live", "h200-141gb") {
		t.Fatalf("train-8g should allow 8-GPU live h200-8g-live: %#v", cap8.Flavors)
	}
	if !cap8.FlavorAllowsGPUClass("gb200-unknown-shape-zero", "gb200-192gb") {
		t.Fatalf("train-8g should preserve scaled-down gb200-unknown-shape-zero: %#v", cap8.Flavors)
	}
	unlabeledCap, ok := cap8.FlavorCapability("unlabeled-pool-zero")
	if !ok || !unlabeledCap.Unobserved {
		t.Fatalf("train-8g should keep scaled-down unlabeled-pool-zero unobserved, got (%#v, %v)", unlabeledCap, ok)
	}

	draCap8, published := byName["train-8g"].GPUClassCapabilityFor("gpu-cq", "gpu.nvidia.com")
	if !published || !slices.Equal(draCap8.GPUClasses, []string{"h100-80gb"}) {
		t.Fatalf("train-8g DRA GPUClasses = (%v, %v), want ([h100-80gb], true)", draCap8.GPUClasses, published)
	}
	if draCap8.FlavorAllowsGPUClass("dra-a100-4g-live", "a100-80gb") {
		t.Fatalf("train-8g DRA unexpectedly allowed 4-GPU dra-a100-4g-live: %#v", draCap8.Flavors)
	}

	// 4-GPU profile: accepts live 4-GPU A100 nodes and scaled-down 4-GPU A100 shapes too.
	cap4, published := byName["train-4g"].GPUClassCapabilityFor("gpu-cq", "nvidia.com/gpu")
	if !published {
		t.Fatal("train-4g nvidia.com/gpu capability not published")
	}
	if !slices.Equal(cap4.GPUClasses, []string{"a100-80gb", "gb200-192gb", "h200-141gb"}) {
		t.Fatalf("train-4g nvidia.com/gpu GPUClasses = %v, want [a100-80gb gb200-192gb h200-141gb]", cap4.GPUClasses)
	}
	for _, allowed := range []string{"a100-4g-live", "a100-4g-sku-zero", "a100-4g-series-zero"} {
		if !cap4.FlavorAllowsGPUClass(allowed, "a100-80gb") {
			t.Fatalf("train-4g should allow 4-GPU flavor %q for a100-80gb: %#v", allowed, cap4.Flavors)
		}
	}
	draCap4, published := byName["train-4g"].GPUClassCapabilityFor("gpu-cq", "gpu.nvidia.com")
	if !published || !slices.Equal(draCap4.GPUClasses, []string{"a100-80gb", "h100-80gb"}) {
		t.Fatalf("train-4g DRA GPUClasses = (%v, %v), want ([a100-80gb h100-80gb], true)", draCap4.GPUClasses, published)
	}
}

func TestWorkloadProfileGPUClassCapabilitiesCohortOmittedVsExplicitZeroBorrowingLimit(t *testing.T) {
	p := testWorkloadProfile("cohort-gpu", []string{"alpha", "beta"})
	p.GPUsPerWorker = 4
	p.Placement = profile.PlacementUnconstrained
	p.Priorities.DisableDefaultPriorities = true
	p.Priorities.WorkloadPriorityClassName = ""
	p.Priorities.PodPriorityClassName = ""

	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{p})
	cohortCQ := testGPUClusterQueue("cohort-cq", []map[string]any{
		{
			"coveredResources": []any{"nvidia.com/gpu"},
			"flavors": []any{
				map[string]any{
					"name": "a100-omitted-borrow",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "0"},
					},
				},
				map[string]any{
					"name": "h200-null-borrow",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "0", "borrowingLimit": nil},
					},
				},
				map[string]any{
					"name": "h100-zero-borrow",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "0", "borrowingLimit": "0"},
					},
				},
				map[string]any{
					"name": "a10-insufficient-borrow",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "1", "borrowingLimit": "2"},
					},
				},
			},
		},
	})
	cohortCQ.Object["spec"].(map[string]any)["cohortName"] = "shared-cohort"

	standaloneCQ := testGPUClusterQueue("standalone-cq", []map[string]any{
		{
			"coveredResources": []any{"nvidia.com/gpu"},
			"flavors": []any{
				map[string]any{
					"name": "a100-omitted-borrow",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "0"},
					},
				},
			},
		},
	})

	objects := []client.Object{
		testLocalQueue("alpha", "cohort-gpu", "cohort-cq"),
		testLocalQueue("beta", "cohort-gpu", "standalone-cq"),
		cohortCQ,
		standaloneCQ,
		testLabeledResourceFlavor("a100-omitted-borrow", map[string]string{"pool": "a100"}),
		testLabeledResourceFlavor("h200-null-borrow", map[string]string{"pool": "h200"}),
		testLabeledResourceFlavor("h100-zero-borrow", map[string]string{"pool": "h100"}),
		testLabeledResourceFlavor("a10-insufficient-borrow", map[string]string{"pool": "a10"}),
		testGPUNode("a100-0", map[string]string{"pool": "a100", labelkeys.LabelGPUClass: "a100-80gb"},
			corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, true, false),
		testGPUNode("h200-0", map[string]string{"pool": "h200", labelkeys.LabelGPUClass: "h200-141gb"},
			corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, true, false),
		testGPUNode("h100-0", map[string]string{"pool": "h100", labelkeys.LabelGPUClass: "h100-80gb"},
			corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, true, false),
		testGPUNode("a10-0", map[string]string{"pool": "a10", labelkeys.LabelGPUClass: "a10-24gb"},
			corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("4")}, true, false),
	}

	reconciler := &TauClusterReconciler{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build(),
	}
	state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles() error = %v", err)
	}
	resolved := state.status.Profiles[0]

	cohortClasses, published := resolved.GPUClassesFor("cohort-cq", "nvidia.com/gpu")
	if !published || !slices.Equal(cohortClasses, []string{"a100-80gb", "h200-141gb"}) {
		t.Fatalf("cohort-cq GPUClassesFor = (%v, %v), want ([a100-80gb h200-141gb], true)", cohortClasses, published)
	}
	standaloneClasses, published := resolved.GPUClassesFor("standalone-cq", "nvidia.com/gpu")
	if !published || len(standaloneClasses) != 0 {
		t.Fatalf("standalone-cq GPUClassesFor = (%v, %v), want (nil, true)", standaloneClasses, published)
	}
}

func TestWorkloadProfileGPUClassCapabilitiesDetectAbsentLargerPoolAndIgnoreCPUNodes(t *testing.T) {
	p8 := testWorkloadProfile("train-8g", []string{"alpha"})
	p8.GPUsPerWorker = 8
	p8.Placement = profile.PlacementUnconstrained
	p8.Priorities.DisableDefaultPriorities = true
	p8.Priorities.WorkloadPriorityClassName = ""
	p8.Priorities.PodPriorityClassName = ""

	pSite := testWorkloadProfile("site-8g", []string{"alpha"})
	pSite.DefaultLocalQueue = "train-8g"
	pSite.GPUsPerWorker = 8
	pSite.Placement = profile.PlacementUnconstrained
	pSite.NodeSelector = map[string]string{labelkeys.LabelSite: "east"}
	pSite.Priorities.DisableDefaultPriorities = true
	pSite.Priorities.WorkloadPriorityClassName = ""
	pSite.Priorities.PodPriorityClassName = ""

	makeCluster := func(rules []tauv1alpha1.TauNodeLabelRule) *tauv1alpha1.TauCluster {
		cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{p8, pSite})
		cluster.Spec.Nodes.LabelRules = rules
		return cluster
	}

	cq := testGPUClusterQueue("gpu-cq", []map[string]any{
		{
			"coveredResources": []any{"nvidia.com/gpu"},
			"flavors": []any{
				map[string]any{
					"name": "a100-shared",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "16"},
					},
				},
				map[string]any{
					"name": "east-site-gpu",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "16"},
					},
				},
			},
		},
	})

	baseObjects := func(nodes ...client.Object) []client.Object {
		objs := []client.Object{
			testLocalQueue("alpha", "train-8g", "gpu-cq"),
			cq,
			testLabeledResourceFlavor("a100-shared", map[string]string{labelkeys.LabelGPUClass: "a100-80gb"}),
			testLabeledResourceFlavor("east-site-gpu", map[string]string{labelkeys.LabelSite: "east"}),
		}
		return append(objs, nodes...)
	}

	bothPoolRules := []tauv1alpha1.TauNodeLabelRule{
		{
			Match:  tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_NC96ads_A100_v4"}},
			Labels: map[string]string{labelkeys.LabelGPUClass: "a100-80gb"},
		},
		{
			Match:  tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_ND96amsr_A100_v4"}},
			Labels: map[string]string{labelkeys.LabelGPUClass: "a100-80gb"},
		},
	}

	// 1. Live 4-GPU A100 node must not mask a scaled-to-zero 8-GPU A100 pool on the same flavor,
	// and a CPU-only node matching site=east must not mask the scaled-to-zero east GPU pool.
	live4GAndCPU := baseObjects(
		testGPUNode("a100-4g-0", map[string]string{
			azureVMSizeLabel:        "Standard_NC96ads_A100_v4",
			labelkeys.LabelGPUClass: "a100-80gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("4")}, true, false),
		testGPUNode("east-cpu-0", map[string]string{
			azureVMSizeLabel:    "Standard_D16ds_v6",
			labelkeys.LabelSite: "east",
		}, corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("16")}, true, false),
	)
	reconciler := &TauClusterReconciler{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(live4GAndCPU...).Build(),
	}
	state, err := reconciler.observeWorkloadProfiles(context.Background(), makeCluster(bothPoolRules))
	if err != nil {
		t.Fatalf("observeWorkloadProfiles(live4G+CPU) error = %v", err)
	}
	byName := make(map[string]profile.ResolvedWorkloadProfile, len(state.status.Profiles))
	for _, resolved := range state.status.Profiles {
		byName[resolved.Name] = resolved
	}
	cap8, published := byName["train-8g"].GPUClassCapabilityFor("gpu-cq", "nvidia.com/gpu")
	if !published || !cap8.FlavorAllowsGPUClass("a100-shared", "a100-80gb") {
		t.Fatalf("train-8g should preserve absent 8-GPU A100 pool alongside live 4-GPU node: (%#v, %v)", cap8, published)
	}
	siteCap, published := byName["site-8g"].GPUClassCapabilityFor("gpu-cq", "nvidia.com/gpu")
	if !published {
		t.Fatal("site-8g nvidia.com/gpu capability not published")
	}
	eastFlavor, ok := siteCap.FlavorCapability("east-site-gpu")
	if !ok || !eastFlavor.Unobserved {
		t.Fatalf("CPU-only node masked scaled-to-zero east-site-gpu pool: (%#v, %v)", eastFlavor, ok)
	}

	// 2. When the 8-GPU A100 pool is present but cordoned, it must NOT be treated as absent.
	cordoned8G := baseObjects(
		testGPUNode("a100-4g-0", map[string]string{
			azureVMSizeLabel:        "Standard_NC96ads_A100_v4",
			labelkeys.LabelGPUClass: "a100-80gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("4")}, true, false),
		testGPUNode("a100-8g-cordoned", map[string]string{
			azureVMSizeLabel:        "Standard_ND96amsr_A100_v4",
			labelkeys.LabelGPUClass: "a100-80gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, true, true),
	)
	reconcilerCordoned := &TauClusterReconciler{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(cordoned8G...).Build(),
	}
	stateCordoned, err := reconcilerCordoned.observeWorkloadProfiles(context.Background(), makeCluster(bothPoolRules))
	if err != nil {
		t.Fatalf("observeWorkloadProfiles(cordoned8G) error = %v", err)
	}
	for _, resolved := range stateCordoned.status.Profiles {
		if resolved.Name == "train-8g" {
			cap, _ := resolved.GPUClassCapabilityFor("gpu-cq", "nvidia.com/gpu")
			if cap.FlavorAllowsGPUClass("a100-shared", "a100-80gb") {
				t.Fatalf("cordoned 8-GPU A100 pool must not be treated as absent: %#v", cap)
			}
		}
	}

	// 3. Two live 4-GPU A100 nodes without any configured 8-GPU pool must NOT sum to 8 GPUs.
	smallOnlyRules := []tauv1alpha1.TauNodeLabelRule{
		{
			Match:  tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_NC96ads_A100_v4"}},
			Labels: map[string]string{labelkeys.LabelGPUClass: "a100-80gb"},
		},
	}
	twoSmallNodes := baseObjects(
		testGPUNode("a100-4g-0", map[string]string{
			azureVMSizeLabel:        "Standard_NC96ads_A100_v4",
			labelkeys.LabelGPUClass: "a100-80gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("4")}, true, false),
		testGPUNode("a100-4g-1", map[string]string{
			azureVMSizeLabel:        "Standard_NC96ads_A100_v4",
			labelkeys.LabelGPUClass: "a100-80gb",
		}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("4")}, true, false),
	)
	reconcilerSmall := &TauClusterReconciler{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(twoSmallNodes...).Build(),
	}
	stateSmall, err := reconcilerSmall.observeWorkloadProfiles(context.Background(), makeCluster(smallOnlyRules))
	if err != nil {
		t.Fatalf("observeWorkloadProfiles(twoSmallNodes) error = %v", err)
	}
	for _, resolved := range stateSmall.status.Profiles {
		if resolved.Name == "train-8g" {
			cap, _ := resolved.GPUClassCapabilityFor("gpu-cq", "nvidia.com/gpu")
			if cap.FlavorAllowsGPUClass("a100-shared", "a100-80gb") {
				t.Fatalf("two 4-GPU nodes without an 8-GPU pool must not satisfy an 8-GPU worker: %#v", cap)
			}
		}
	}
}

func TestWorkloadProfileGPUClassCapabilitiesCombineCompatibleLabelRulesPerVMSize(t *testing.T) {
	// One rule supplies both pool and gpu-class for a 4-GPU SKU, while two separate rules
	// supply one key each for an 8-GPU SKU. At zero nodes the inferred maximum must be 8.
	splitRules := []tauv1alpha1.TauNodeLabelRule{
		{
			Match: tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_NC96ads_A100_v4"}},
			Labels: map[string]string{
				"pool":                  "shared",
				labelkeys.LabelGPUClass: "a100-80gb",
			},
		},
		{
			Match:  tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_ND96amsr_A100_v4"}},
			Labels: map[string]string{"pool": "shared"},
		},
		{
			Match:  tauv1alpha1.TauNodeMatch{VMSizes: []string{"Standard_ND96amsr_A100_v4"}},
			Labels: map[string]string{labelkeys.LabelGPUClass: "a100-80gb"},
		},
	}

	combined := map[string]string{
		"pool":                  "shared",
		labelkeys.LabelGPUClass: "a100-80gb",
	}
	got, known := configuredNodeGPUCapacity(combined, splitRules, nvidiaGPUResourceName)
	if !known || got != 8 {
		t.Fatalf("configuredNodeGPUCapacity(splitRules) = (%d, %v), want (8, true)", got, known)
	}

	// Conflicting conditional match labels on the 8-GPU SKU cannot fire together on one node,
	// so only the 4-GPU SKU satisfies both keys.
	conflictingRules := []tauv1alpha1.TauNodeLabelRule{
		splitRules[0],
		{
			Match: tauv1alpha1.TauNodeMatch{
				VMSizes: []string{"Standard_ND96amsr_A100_v4"},
				Labels:  map[string]string{"zone": "east"},
			},
			Labels: map[string]string{"pool": "shared"},
		},
		{
			Match: tauv1alpha1.TauNodeMatch{
				VMSizes: []string{"Standard_ND96amsr_A100_v4"},
				Labels:  map[string]string{"zone": "west"},
			},
			Labels: map[string]string{labelkeys.LabelGPUClass: "a100-80gb"},
		},
	}
	gotConflict, knownConflict := configuredNodeGPUCapacity(combined, conflictingRules, nvidiaGPUResourceName)
	if !knownConflict || gotConflict != 4 {
		t.Fatalf("configuredNodeGPUCapacity(conflictingRules) = (%d, %v), want (4, true)", gotConflict, knownConflict)
	}

	// VM-size-agnostic rules covering the selector keys make capacity inconclusive (unknown),
	// so scaled-down pools are not falsely capped at 4.
	inconclusiveRules := []tauv1alpha1.TauNodeLabelRule{
		splitRules[0],
		{
			Match:  tauv1alpha1.TauNodeMatch{Labels: map[string]string{"agentpool": "custom-8g"}},
			Labels: map[string]string{"pool": "shared"},
		},
		{
			Match:  tauv1alpha1.TauNodeMatch{Labels: map[string]string{"agentpool": "custom-8g"}},
			Labels: map[string]string{labelkeys.LabelGPUClass: "a100-80gb"},
		},
	}
	if gotInconclusive, knownInconclusive := configuredNodeGPUCapacity(combined, inconclusiveRules, nvidiaGPUResourceName); knownInconclusive {
		t.Fatalf("configuredNodeGPUCapacity(inconclusiveRules) = (%d, %v), want unknown (0, false)", gotInconclusive, knownInconclusive)
	}

	// End-to-end profile observation at zero nodes with splitRules must allow an 8-GPU worker.
	p8 := testWorkloadProfile("train-8g", []string{"alpha"})
	p8.GPUsPerWorker = 8
	p8.Placement = profile.PlacementUnconstrained
	p8.Priorities.DisableDefaultPriorities = true
	p8.Priorities.WorkloadPriorityClassName = ""
	p8.Priorities.PodPriorityClassName = ""

	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{p8})
	cluster.Spec.Nodes.LabelRules = splitRules
	cq := testGPUClusterQueue("gpu-cq", []map[string]any{
		{
			"coveredResources": []any{"nvidia.com/gpu"},
			"flavors": []any{
				map[string]any{
					"name": "shared-a100",
					"resources": []any{
						map[string]any{"name": "nvidia.com/gpu", "nominalQuota": "8"},
					},
				},
			},
		},
	})
	objects := []client.Object{
		testLocalQueue("alpha", "train-8g", "gpu-cq"),
		cq,
		testLabeledResourceFlavor("shared-a100", combined),
	}
	reconciler := &TauClusterReconciler{
		Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build(),
	}
	state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles(splitRules) error = %v", err)
	}
	cap8, published := state.status.Profiles[0].GPUClassCapabilityFor("gpu-cq", "nvidia.com/gpu")
	if !published || !cap8.FlavorAllowsGPUClass("shared-a100", "a100-80gb") {
		t.Fatalf("train-8g at zero nodes with split rules should allow a100-80gb: (%#v, %v)", cap8, published)
	}
}

func testResourceSlice(name, nodeName, driver string, devices []string) *unstructured.Unstructured {
	rawDevices := make([]any, 0, len(devices))
	for _, d := range devices {
		rawDevices = append(rawDevices, map[string]any{"name": d})
	}
	object := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "resource.k8s.io/v1",
			"kind":       "ResourceSlice",
			"metadata":   map[string]any{"name": name},
			"spec": map[string]any{
				"driver":   driver,
				"nodeName": nodeName,
				"devices":  rawDevices,
			},
		},
	}
	object.SetGroupVersionKind(schema.GroupVersionKind{Group: "resource.k8s.io", Version: "v1", Kind: "ResourceSlice"})
	return object
}
