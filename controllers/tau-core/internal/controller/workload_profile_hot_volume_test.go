// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"strings"
	"testing"

	tauv1alpha1 "github.com/Azure/taugrid/controllers/tau-core/api/v1alpha1"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

const testHotTopologyKey = "topology.csi.example.com/node"

func TestWorkloadProfileHotVolumeReadiness(t *testing.T) {
	waitForFirstConsumer := storagev1.VolumeBindingWaitForFirstConsumer
	immediate := storagev1.VolumeBindingImmediate
	tests := []struct {
		name    string
		mutate  func([]client.Object) []client.Object
		status  metav1.ConditionStatus
		reason  string
		message string
	}{
		{
			name:   "covered pool node",
			status: metav1.ConditionTrue,
			reason: "HotVolumeReady",
			message: "StorageClass tau-hot reports free capacity on 1 of 1 profile nodes, and in every ResourceFlavor that runs can be admitted to; " +
				"Kueue skips ResourceFlavors without a topologyName for runs that request topology placement: a100 in ClusterQueue research-cq",
		},
		{
			name: "every flavor with a topologyName has capacity",
			mutate: func(objects []client.Object) []client.Object {
				return append(omitHotVolumeObject(objects, "resourceflavor/a100"),
					testHotResourceFlavor("a100", "gpu-topology", "a100"), testHotStorageCapacity("gpu-2", "gpu-2"))
			},
			status:  metav1.ConditionTrue,
			reason:  "HotVolumeReady",
			message: "StorageClass tau-hot reports free capacity on 2 of 2 profile nodes, and in every ResourceFlavor that runs can be admitted to",
		},
		{
			name: "flavor without capacity beside a flavor with capacity",
			mutate: func(objects []client.Object) []client.Object {
				return append(omitHotVolumeObject(objects, "resourceflavor/a100"), testHotResourceFlavor("a100", "gpu-topology", "a100"))
			},
			status: metav1.ConditionFalse,
			reason: profile.ReasonHotVolumeCapacityUnavailable,
			message: "no CSIStorageCapacity for StorageClass tau-hot reports free capacity on any of 1 nodes of " +
				"ResourceFlavor a100 in ClusterQueue research-cq",
		},
		{
			name: "hot flavor without a topologyName beside a flavor without capacity",
			mutate: func(objects []client.Object) []client.Object {
				objects = omitHotVolumeObject(omitHotVolumeObject(objects, "resourceflavor/h200"), "resourceflavor/a100")
				return append(objects, testHotResourceFlavor("h200", "", "h200"), testHotResourceFlavor("a100", "gpu-topology", "a100"))
			},
			status: metav1.ConditionFalse,
			reason: profile.ReasonHotVolumeCapacityUnavailable,
			message: "ResourceFlavor a100 in ClusterQueue research-cq; Kueue skips ResourceFlavors without a topologyName " +
				"for runs that request topology placement: h200 in ClusterQueue research-cq",
		},
		{
			name: "every flavor lacks a topologyName",
			mutate: func(objects []client.Object) []client.Object {
				return append(omitHotVolumeObject(objects, "resourceflavor/h200"), testHotResourceFlavor("h200", "", "h200"))
			},
			status:  metav1.ConditionFalse,
			reason:  "HotVolumeNotReady",
			message: "ClusterQueue research-cq has a resource group whose ResourceFlavors (h200, a100) all lack a topologyName",
		},
		{
			name: "missing StorageClass",
			mutate: func(objects []client.Object) []client.Object {
				return omitHotVolumeObject(objects, "storageclass/tau-hot")
			},
			status:  metav1.ConditionFalse,
			reason:  "HotVolumeNotReady",
			message: "StorageClass tau-hot does not exist",
		},
		{
			name: "immediate binding",
			mutate: func(objects []client.Object) []client.Object {
				return append(omitHotVolumeObject(objects, "storageclass/tau-hot"), testHotStorageClass(&immediate))
			},
			status:  metav1.ConditionFalse,
			reason:  "HotVolumeNotReady",
			message: "must use volumeBindingMode WaitForFirstConsumer",
		},
		{
			name: "default binding",
			mutate: func(objects []client.Object) []client.Object {
				return append(omitHotVolumeObject(objects, "storageclass/tau-hot"), testHotStorageClass(nil))
			},
			status:  metav1.ConditionFalse,
			reason:  "HotVolumeNotReady",
			message: "must use volumeBindingMode WaitForFirstConsumer",
		},
		{
			name: "capacity for another StorageClass",
			mutate: func(objects []client.Object) []client.Object {
				capacity := testHotStorageCapacity("other", "gpu-1")
				capacity.StorageClassName = "local"
				return append(omitHotVolumeObject(objects, "csistoragecapacity/hot-gpu-1"), capacity)
			},
			status:  metav1.ConditionFalse,
			reason:  profile.ReasonHotVolumeCapacityUnavailable,
			message: "no CSIStorageCapacity for StorageClass tau-hot reports free capacity on any of 1 nodes of ResourceFlavor h200",
		},
		{
			name: "capacity without node topology",
			mutate: func(objects []client.Object) []client.Object {
				capacity := testHotStorageCapacity("gpu-1", "gpu-1")
				capacity.NodeTopology = nil
				return append(omitHotVolumeObject(objects, "csistoragecapacity/hot-gpu-1"), capacity)
			},
			status:  metav1.ConditionFalse,
			reason:  profile.ReasonHotVolumeCapacityUnavailable,
			message: "reports free capacity on any of 1 nodes of ResourceFlavor h200",
		},
		{
			name: "zero capacity on a pool node",
			mutate: func(objects []client.Object) []client.Object {
				capacity := testHotStorageCapacity("gpu-3", "gpu-3")
				capacity.Capacity = resource.NewQuantity(0, resource.BinarySI)
				return append(objects, testHotNode("gpu-3", map[string]string{"gpu": "h200"}), capacity)
			},
			status:  metav1.ConditionTrue,
			reason:  "HotVolumeReady",
			message: "reports free capacity on 1 of 2 profile nodes",
		},
		{
			name: "only zero capacity",
			mutate: func(objects []client.Object) []client.Object {
				capacity := testHotStorageCapacity("gpu-1", "gpu-1")
				capacity.Capacity = resource.NewQuantity(0, resource.BinarySI)
				return append(omitHotVolumeObject(objects, "csistoragecapacity/hot-gpu-1"), capacity)
			},
			status:  metav1.ConditionFalse,
			reason:  profile.ReasonHotVolumeCapacityUnavailable,
			message: "reports free capacity on any of 1 nodes of ResourceFlavor h200",
		},
		{
			name: "capacity unset",
			mutate: func(objects []client.Object) []client.Object {
				capacity := testHotStorageCapacity("gpu-1", "gpu-1")
				capacity.Capacity = nil
				return append(omitHotVolumeObject(objects, "csistoragecapacity/hot-gpu-1"), capacity)
			},
			status:  metav1.ConditionFalse,
			reason:  profile.ReasonHotVolumeCapacityUnavailable,
			message: "reports free capacity on any of 1 nodes of ResourceFlavor h200",
		},
		{
			name: "capacity only outside the pool",
			mutate: func(objects []client.Object) []client.Object {
				return append(omitHotVolumeObject(objects, "csistoragecapacity/hot-gpu-1"), testHotStorageCapacity("cpu-1", "cpu-1"))
			},
			status:  metav1.ConditionFalse,
			reason:  profile.ReasonHotVolumeCapacityUnavailable,
			message: "reports free capacity on any of 1 nodes of ResourceFlavor h200",
		},
		{
			name: "no pool nodes",
			mutate: func(objects []client.Object) []client.Object {
				return omitHotVolumeObject(omitHotVolumeObject(objects, "node/gpu-1"), "node/gpu-2")
			},
			status:  metav1.ConditionFalse,
			reason:  "HotVolumeNotReady",
			message: "ResourceFlavor h200 in ClusterQueue research-cq matches no nodes",
		},
		{
			name: "missing ResourceFlavor",
			mutate: func(objects []client.Object) []client.Object {
				return omitHotVolumeObject(objects, "resourceflavor/h200")
			},
			status:  metav1.ConditionFalse,
			reason:  "HotVolumeNotReady",
			message: "hot volume nodes cannot be resolved until ResourceFlavors are ready",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			objects := hotVolumeProfileDependencies(&waitForFirstConsumer)
			if test.mutate != nil {
				objects = test.mutate(objects)
			}
			cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{testHotVolumeProfile()})
			reconciler := &TauClusterReconciler{Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build()}

			state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
			if err != nil {
				t.Fatalf("observeWorkloadProfiles() error = %v", err)
			}
			conditions := state.status.Profiles[0].Conditions
			hot := findCondition(conditions, profile.ConditionHotVolumeReady)
			if hot == nil || hot.Status != test.status || hot.Reason != test.reason || !strings.Contains(hot.Message, test.message) {
				t.Fatalf("HotVolumeReady = %#v, want %s/%s containing %q", hot, test.status, test.reason, test.message)
			}
			assertCondition(t, conditions, profile.ConditionReady, test.status)
		})
	}
}

func TestWorkloadProfileHotVolumeRespectsResourceGroups(t *testing.T) {
	waitForFirstConsumer := storagev1.VolumeBindingWaitForFirstConsumer
	tests := []struct {
		name          string
		gpusPerWorker int32
		capacityNode  string
		status        metav1.ConditionStatus
		message       string
	}{
		{"GPU profile with capacity only on a CPU node", 1, "cpu-1", metav1.ConditionFalse, "reports free capacity on any of 1 nodes of ResourceFlavor h200"},
		{"GPU profile with capacity on a GPU node", 1, "gpu-1", metav1.ConditionTrue, "reports free capacity on 1 of 1 profile nodes"},
		{"CPU profile skips the GPU group", 0, "cpu-1", metav1.ConditionTrue, "reports free capacity on 1 of 2 profile nodes"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			objects := hotVolumeProfileDependencies(&waitForFirstConsumer)
			for _, omit := range []string{"clusterqueue/research-cq", "csistoragecapacity/hot-gpu-1", "node/gpu-2"} {
				objects = omitHotVolumeObject(objects, omit)
			}
			queue := testObservedClusterQueue("research-cq", nil, true)
			queue.Object["spec"] = map[string]any{"resourceGroups": []any{
				map[string]any{"coveredResources": []any{"cpu", "memory"}, "flavors": []any{map[string]any{"name": "default"}}},
				map[string]any{"coveredResources": []any{nvidiaGPUResourceName}, "flavors": []any{testGPUQueueFlavor("h200", "8", nil)}},
			}}
			objects = append(objects, queue, testResourceFlavor("default", "gpu-topology"), testHotStorageCapacity(test.capacityNode, test.capacityNode))
			workloadProfile := testHotVolumeProfile()
			workloadProfile.GPUsPerWorker = test.gpusPerWorker
			cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{workloadProfile})
			reconciler := &TauClusterReconciler{Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build()}

			state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
			if err != nil {
				t.Fatalf("observeWorkloadProfiles() error = %v", err)
			}
			conditions := state.status.Profiles[0].Conditions
			hot := findCondition(conditions, profile.ConditionHotVolumeReady)
			if hot == nil || hot.Status != test.status || !strings.Contains(hot.Message, test.message) {
				t.Fatalf("HotVolumeReady = %#v, want %s containing %q", hot, test.status, test.message)
			}
			assertCondition(t, conditions, profile.ConditionReady, test.status)
		})
	}
}

func TestWorkloadProfileHotVolumeSkipsFlavorsWithoutGPUQuota(t *testing.T) {
	waitForFirstConsumer := storagev1.VolumeBindingWaitForFirstConsumer
	zero, four := "0", "4"
	tests := []struct {
		name           string
		gpusPerWorker  int32
		workerCount    int32
		h200Quota      string
		a100Quota      string
		cohort         string
		borrowingLimit *string
		status         metav1.ConditionStatus
		reason         string
		message        string
	}{
		{"flavor without GPU quota outside a cohort", 1, 1, "8", "0", "", nil, metav1.ConditionTrue, "HotVolumeReady", "reports free capacity on 1 of 1 profile nodes"},
		{"flavor without GPU quota that can borrow", 1, 1, "8", "0", "pool", nil, metav1.ConditionFalse, profile.ReasonHotVolumeCapacityUnavailable, "any of 1 nodes of ResourceFlavor a100"},
		{"flavor without GPU quota or borrowing limit", 1, 1, "8", "0", "pool", &zero, metav1.ConditionTrue, "HotVolumeReady", "reports free capacity on 1 of 1 profile nodes"},
		{"flavor quota below one worker", 8, 1, "8", "1", "", nil, metav1.ConditionTrue, "HotVolumeReady", "reports free capacity on 1 of 1 profile nodes"},
		{"flavor quota below every worker", 4, 2, "8", "4", "", nil, metav1.ConditionTrue, "HotVolumeReady", "reports free capacity on 1 of 1 profile nodes"},
		{"flavor quota that fits the request", 4, 2, "8", "8", "", nil, metav1.ConditionFalse, profile.ReasonHotVolumeCapacityUnavailable, "any of 1 nodes of ResourceFlavor a100"},
		{"flavor quota and borrowing limit that fit the request", 8, 1, "8", "4", "pool", &four, metav1.ConditionFalse, profile.ReasonHotVolumeCapacityUnavailable, "any of 1 nodes of ResourceFlavor a100"},
		{"flavor quota and borrowing limit below the request", 8, 1, "8", "2", "pool", &four, metav1.ConditionTrue, "HotVolumeReady", "reports free capacity on 1 of 1 profile nodes"},
		{"no flavor fits the request", 8, 1, "4", "0", "", nil, metav1.ConditionFalse, "HotVolumeNotReady",
			"no ResourceFlavor that can admit the profile's runs: h200 (nvidia.com/gpu quota 4 is below the profile's 8), a100 (nvidia.com/gpu quota 0 is below the profile's 8)"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			objects := hotVolumeProfileDependencies(&waitForFirstConsumer)
			for _, omit := range []string{"clusterqueue/research-cq", "resourceflavor/a100"} {
				objects = omitHotVolumeObject(objects, omit)
			}
			queue := testObservedClusterQueue("research-cq", nil, true)
			spec := map[string]any{"resourceGroups": []any{map[string]any{
				"coveredResources": []any{nvidiaGPUResourceName},
				"flavors": []any{
					testGPUQueueFlavor("h200", test.h200Quota, nil),
					testGPUQueueFlavor("a100", test.a100Quota, test.borrowingLimit),
				},
			}}}
			if test.cohort != "" {
				spec["cohortName"] = test.cohort
			}
			queue.Object["spec"] = spec
			objects = append(objects, queue, testHotResourceFlavor("a100", "gpu-topology", "a100"))
			workloadProfile := testHotVolumeProfile()
			workloadProfile.GPUsPerWorker = test.gpusPerWorker
			workloadProfile.WorkerCount = test.workerCount
			assertHotVolumeCondition(t, objects, workloadProfile, test.status, test.reason, test.message)
		})
	}
}

func TestWorkloadProfileHotVolumeRespectsNodeSelector(t *testing.T) {
	waitForFirstConsumer := storagev1.VolumeBindingWaitForFirstConsumer
	tests := []struct {
		name         string
		nodeSelector map[string]string
		status       metav1.ConditionStatus
		reason       string
		message      string
	}{
		{"no nodeSelector", nil, metav1.ConditionFalse, profile.ReasonHotVolumeCapacityUnavailable, "any of 1 nodes of ResourceFlavor a100"},
		{"nodeSelector rejects a flavor", map[string]string{"gpu": "h200"}, metav1.ConditionTrue, "HotVolumeReady", "reports free capacity on 1 of 2 profile nodes"},
		{"nodeSelector narrows a flavor's nodes", map[string]string{"gpu": "h200", testHotTopologyKey: "gpu-1"}, metav1.ConditionTrue, "HotVolumeReady", "reports free capacity on 1 of 1 profile nodes"},
		{"nodeSelector rejects every flavor", map[string]string{"gpu": "b200"}, metav1.ConditionFalse, "HotVolumeNotReady",
			"no ResourceFlavor that can admit the profile's runs: h200 (nodeLabels gpu=h200 conflict with the profile's nodeSelector), a100 (nodeLabels gpu=a100 conflict with the profile's nodeSelector)"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			objects := hotVolumeProfileDependencies(&waitForFirstConsumer)
			for _, omit := range []string{"clusterqueue/research-cq", "resourceflavor/a100"} {
				objects = omitHotVolumeObject(objects, omit)
			}
			queue := testObservedClusterQueue("research-cq", nil, true)
			queue.Object["spec"] = map[string]any{"resourceGroups": []any{map[string]any{
				"coveredResources": []any{nvidiaGPUResourceName},
				"flavors":          []any{testGPUQueueFlavor("h200", "8", nil), testGPUQueueFlavor("a100", "8", nil)},
			}}}
			objects = append(objects, queue, testHotResourceFlavor("a100", "gpu-topology", "a100"),
				testHotNode("gpu-3", map[string]string{"gpu": "h200"}))
			workloadProfile := testHotVolumeProfile()
			workloadProfile.GPUsPerWorker = 1
			workloadProfile.NodeSelector = test.nodeSelector
			assertHotVolumeCondition(t, objects, workloadProfile, test.status, test.reason, test.message)
		})
	}
}

func assertHotVolumeCondition(
	t *testing.T,
	objects []client.Object,
	workloadProfile profile.WorkloadProfile,
	status metav1.ConditionStatus,
	reason, message string,
) {
	t.Helper()
	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{workloadProfile})
	reconciler := &TauClusterReconciler{Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build()}
	state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles() error = %v", err)
	}
	hot := findCondition(state.status.Profiles[0].Conditions, profile.ConditionHotVolumeReady)
	if hot == nil || hot.Status != status || hot.Reason != reason || !strings.Contains(hot.Message, message) {
		t.Fatalf("HotVolumeReady = %#v, want %s/%s containing %q", hot, status, reason, message)
	}
}

func testGPUQueueFlavor(name, nominalQuota string, borrowingLimit *string) map[string]any {
	quota := map[string]any{"name": nvidiaGPUResourceName, "nominalQuota": nominalQuota}
	if borrowingLimit != nil {
		quota["borrowingLimit"] = *borrowingLimit
	}
	return map[string]any{"name": name, "resources": []any{quota}}
}

func TestMultiKueueHotVolumeProfileIsInvalid(t *testing.T) {
	waitForFirstConsumer := storagev1.VolumeBindingWaitForFirstConsumer
	workloadProfile := testHotVolumeProfile()
	workloadProfile.ExecutionTarget = profile.ExecutionTargetMultiKueue
	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{workloadProfile})
	reconciler := &TauClusterReconciler{Client: fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(hotVolumeProfileDependencies(&waitForFirstConsumer)...).
		Build()}

	state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles() error = %v", err)
	}
	conditions := state.status.Profiles[0].Conditions
	hot := findCondition(conditions, profile.ConditionHotVolumeReady)
	if hot == nil || hot.Status != metav1.ConditionUnknown || !strings.Contains(hot.Message, "not supported with executionTarget") {
		t.Fatalf("HotVolumeReady = %#v, want Unknown multiKueue rejection", hot)
	}
	assertCondition(t, conditions, profile.ConditionReady, metav1.ConditionFalse)
}

func TestWorkloadProfileWithoutHotVolumeOmitsCondition(t *testing.T) {
	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{testWorkloadProfile("research", []string{"team-a"})})
	reconciler := &TauClusterReconciler{Client: fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(validProfileDependencies("research", "team-a")...).
		Build()}

	cluster.Status.WorkloadProfiles.Profiles = []profile.ResolvedWorkloadProfile{{
		WorkloadProfile: profile.WorkloadProfile{Name: "research"},
		Conditions: []metav1.Condition{{
			Type: profile.ConditionHotVolumeReady, Status: metav1.ConditionFalse, Reason: "HotVolumeNotReady",
		}},
	}}
	state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles() error = %v", err)
	}
	conditions := state.status.Profiles[0].Conditions
	assertConditionAbsent(t, conditions, profile.ConditionHotVolumeReady)
	assertCondition(t, conditions, profile.ConditionReady, metav1.ConditionTrue)
}

func TestInvalidHotVolumeProfileSkipsHotVolumeObservation(t *testing.T) {
	workloadProfile := testHotVolumeProfile()
	workloadProfile.HotVolume.DefaultSize = "4Ti"
	cluster := testProfileCluster(tauv1alpha1.ClusterManagementModeObserve, []profile.WorkloadProfile{workloadProfile})
	reconciler := &TauClusterReconciler{Client: fake.NewClientBuilder().WithScheme(testScheme(t)).Build()}

	state, err := reconciler.observeWorkloadProfiles(context.Background(), cluster)
	if err != nil {
		t.Fatalf("observeWorkloadProfiles() error = %v", err)
	}
	conditions := state.status.Profiles[0].Conditions
	assertCondition(t, conditions, profile.ConditionHotVolumeReady, metav1.ConditionUnknown)
	assertCondition(t, conditions, profile.ConditionReady, metav1.ConditionFalse)
}

func TestStorageCapacityCoveragePredicateIgnoresCapacityOnlyUpdates(t *testing.T) {
	predicate := storageCapacityCoveragePredicate()
	old := testHotStorageCapacity("gpu-1", "gpu-1")
	if !predicate.Create(event.CreateEvent{Object: old}) || !predicate.Delete(event.DeleteEvent{Object: old}) {
		t.Fatal("create and delete events must enqueue")
	}
	capacityOnly := old.DeepCopy()
	capacityOnly.Capacity = resource.NewQuantity(1, resource.BinarySI)
	if predicate.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: capacityOnly}) {
		t.Fatal("capacity-only update enqueued")
	}
	exhausted := old.DeepCopy()
	exhausted.Capacity = resource.NewQuantity(0, resource.BinarySI)
	if !predicate.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: exhausted}) {
		t.Fatal("capacity exhaustion did not enqueue")
	}
	if !predicate.Update(event.UpdateEvent{ObjectOld: exhausted, ObjectNew: old}) {
		t.Fatal("capacity recovery did not enqueue")
	}
	unset := old.DeepCopy()
	unset.Capacity = nil
	if predicate.Update(event.UpdateEvent{ObjectOld: exhausted, ObjectNew: unset}) {
		t.Fatal("zero to unset capacity enqueued")
	}
	moved := testHotStorageCapacity("gpu-1", "gpu-2")
	if !predicate.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: moved}) {
		t.Fatal("node topology update did not enqueue")
	}
	reclassed := old.DeepCopy()
	reclassed.StorageClassName = "local"
	if !predicate.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: reclassed}) {
		t.Fatal("storage class update did not enqueue")
	}
}

func testHotVolumeProfile() profile.WorkloadProfile {
	workloadProfile := testWorkloadProfile("research", []string{"team-a"})
	workloadProfile.HotVolume = &profile.HotVolume{StorageClassName: "tau-hot", DefaultSize: "1Ti", MaxSize: "2Ti"}
	return workloadProfile
}

func hotVolumeProfileDependencies(bindingMode *storagev1.VolumeBindingMode) []client.Object {
	objects := validProfileDependencies("research", "team-a")
	objects = omitProfileDependency(objects, "resourceflavor/h200")
	objects = omitProfileDependency(objects, "resourceflavor/a100")
	return append(objects, testHotResourceFlavor("h200", "gpu-topology", "h200"), testHotResourceFlavor("a100", "", "a100"),
		testHotNode("gpu-1", map[string]string{"gpu": "h200"}),
		testHotNode("gpu-2", map[string]string{"gpu": "a100"}),
		testHotNode("cpu-1", nil),
		testHotStorageClass(bindingMode),
		testHotStorageCapacity("gpu-1", "gpu-1"),
	)
}

func testHotResourceFlavor(name, topology, gpu string) *unstructured.Unstructured {
	flavor := testResourceFlavor(name, topology)
	spec, _ := flavor.Object["spec"].(map[string]any)
	if spec == nil {
		spec = map[string]any{}
		flavor.Object["spec"] = spec
	}
	spec["nodeLabels"] = map[string]any{"gpu": gpu}
	return flavor
}

func testHotNode(name string, extra map[string]string) *corev1.Node {
	nodeLabels := map[string]string{testHotTopologyKey: name}
	for key, value := range extra {
		nodeLabels[key] = value
	}
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: nodeLabels}}
}

func testHotStorageClass(bindingMode *storagev1.VolumeBindingMode) *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:        metav1.ObjectMeta{Name: "tau-hot"},
		Provisioner:       "hot.csi.example.com",
		VolumeBindingMode: bindingMode,
	}
}

func testHotStorageCapacity(name, node string) *storagev1.CSIStorageCapacity {
	return &storagev1.CSIStorageCapacity{
		ObjectMeta:       metav1.ObjectMeta{Name: "hot-" + name, Namespace: "tau-system"},
		StorageClassName: "tau-hot",
		NodeTopology:     &metav1.LabelSelector{MatchLabels: map[string]string{testHotTopologyKey: node}},
		Capacity:         resource.NewQuantity(3<<40, resource.BinarySI),
	}
}

func omitHotVolumeObject(objects []client.Object, omit string) []client.Object {
	out := make([]client.Object, 0, len(objects))
	for _, object := range objects {
		key := objectKey(object)
		switch typed := object.(type) {
		case *corev1.Node:
			key = "node/" + typed.Name
		case *storagev1.StorageClass:
			key = "storageclass/" + typed.Name
		case *storagev1.CSIStorageCapacity:
			key = "csistoragecapacity/" + typed.Name
		}
		if key != omit {
			out = append(out, object)
		}
	}
	return out
}
