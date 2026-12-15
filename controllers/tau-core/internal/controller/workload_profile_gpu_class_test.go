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
