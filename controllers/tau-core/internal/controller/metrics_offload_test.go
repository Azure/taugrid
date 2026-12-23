// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"strings"
	"testing"

	tauv1alpha1 "github.com/Azure/taugrid/controllers/tau-core/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestTauClusterMetricsOffloadReadinessCondition(t *testing.T) {
	tests := []struct {
		name       string
		defaults   *tauv1alpha1.TauMetricsOffloadDefaults
		wantNil    bool
		wantStatus metav1.ConditionStatus
		wantReason string
		wantMsg    string
	}{
		{
			name:    "omitted",
			wantNil: true,
		},
		{
			name:       "disabled",
			defaults:   &tauv1alpha1.TauMetricsOffloadDefaults{Enabled: false},
			wantStatus: metav1.ConditionTrue,
			wantReason: "MetricsOffloadDisabled",
		},
		{
			name: "valid enabled",
			defaults: &tauv1alpha1.TauMetricsOffloadDefaults{
				Enabled:       true,
				Image:         "mcr.microsoft.com/aks/ai-runtime/taugrid-metrics-collector:0.4.11",
				ADXClusterURI: "https://aksairadxv2.westus2.kusto.windows.net",
				ADXDatabase:   "Metrics",
				Out:           "/var/run/tau/metrics-offload",
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: "MetricsOffloadReady",
			wantMsg:    "https://aksairadxv2.westus2.kusto.windows.net/Metrics",
		},
		{
			name: "rejects latest image tag",
			defaults: &tauv1alpha1.TauMetricsOffloadDefaults{
				Enabled:       true,
				Image:         "mcr.microsoft.com/aks/ai-runtime/taugrid-metrics-collector:latest",
				ADXClusterURI: "https://aksairadxv2.westus2.kusto.windows.net",
				ADXDatabase:   "Metrics",
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: "InvalidMetricsOffloadDefaults",
			wantMsg:    ":latest",
		},
		{
			name: "rejects non-https adx uri",
			defaults: &tauv1alpha1.TauMetricsOffloadDefaults{
				Enabled:       true,
				Image:         "mcr.microsoft.com/aks/ai-runtime/taugrid-metrics-collector:0.4.11",
				ADXClusterURI: "http://aksairadxv2.westus2.kusto.windows.net",
				ADXDatabase:   "Metrics",
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: "InvalidMetricsOffloadDefaults",
			wantMsg:    "https://",
		},
		{
			name: "rejects out outside /data or /var/run/tau",
			defaults: &tauv1alpha1.TauMetricsOffloadDefaults{
				Enabled:       true,
				Image:         "mcr.microsoft.com/aks/ai-runtime/taugrid-metrics-collector:0.4.11",
				ADXClusterURI: "https://aksairadxv2.westus2.kusto.windows.net",
				ADXDatabase:   "Metrics",
				Out:           "/tmp/offload",
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: "InvalidMetricsOffloadDefaults",
			wantMsg:    "/data or /var/run/tau",
		},
		{
			name: "requires adxDatabase when enabled",
			defaults: &tauv1alpha1.TauMetricsOffloadDefaults{
				Enabled:       true,
				Image:         "mcr.microsoft.com/aks/ai-runtime/taugrid-metrics-collector:0.4.11",
				ADXClusterURI: "https://aksairadxv2.westus2.kusto.windows.net",
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: "InvalidMetricsOffloadDefaults",
			wantMsg:    "adxDatabase",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &tauv1alpha1.TauCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:       tauv1alpha1.TauClusterSingletonName,
					Generation: 3,
				},
				Spec: tauv1alpha1.TauClusterSpec{
					ManagementMode: tauv1alpha1.ClusterManagementModeReconcile,
					WorkspaceDefaults: tauv1alpha1.TauClusterWorkspaceDefaults{
						MetricsOffload: tc.defaults,
					},
				},
			}
			got := metricsOffloadReadinessCondition(cluster)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("condition = %#v, want nil", got)
				}
				return
			}
			if got == nil || got.Status != tc.wantStatus || got.Reason != tc.wantReason ||
				(tc.wantMsg != "" && !strings.Contains(got.Message, tc.wantMsg)) {
				t.Fatalf("condition = %#v, want status=%s reason=%s msg~=%q", got, tc.wantStatus, tc.wantReason, tc.wantMsg)
			}
		})
	}
}

func TestWorkspaceReconcileReportsMetricsOffloadWorkloadIdentityDiagnostic(t *testing.T) {
	ctx := context.Background()
	cluster := &tauv1alpha1.TauCluster{
		ObjectMeta: metav1.ObjectMeta{Name: tauv1alpha1.TauClusterSingletonName, Generation: 1},
		Spec: tauv1alpha1.TauClusterSpec{
			ManagementMode: tauv1alpha1.ClusterManagementModeReconcile,
			WorkspaceDefaults: tauv1alpha1.TauClusterWorkspaceDefaults{
				MetricsOffload: &tauv1alpha1.TauMetricsOffloadDefaults{
					Enabled:       true,
					Image:         "mcr.microsoft.com/aks/ai-runtime/taugrid-metrics-collector:0.4.11",
					ADXClusterURI: "https://aksairadxv2.westus2.kusto.windows.net",
					ADXDatabase:   "Metrics",
				},
			},
		},
	}

	makeWorkspace := func(name string, optOut bool, wi *tauv1alpha1.WorkspaceWorkloadIdentity) *tauv1alpha1.TauWorkspace {
		ws := &tauv1alpha1.TauWorkspace{
			ObjectMeta: metav1.ObjectMeta{
				Name:       name,
				Namespace:  tauv1alpha1.SystemNamespace,
				UID:        types.UID("uid-" + name),
				Generation: 1,
				Finalizers: []string{workspaceFinalizer},
			},
			Spec: tauv1alpha1.TauWorkspaceSpec{
				Authorization:    &tauv1alpha1.WorkspaceAuthorization{Mode: tauv1alpha1.AuthorizationModeClusterWide},
				Target:           tauv1alpha1.WorkspaceTarget{Namespace: name, CreateNamespace: true},
				Queue:            "jobqueue",
				WorkloadIdentity: wi,
			},
		}
		if optOut {
			disabled := false
			ws.Spec.Defaults.MetricsOffload = &tauv1alpha1.WorkspaceMetricsOffloadOverride{Enabled: &disabled}
		}
		return ws
	}

	wsMissing := makeWorkspace("research", false, nil)
	wsOptOut := makeWorkspace("sandbox", true, nil)
	wsWithWI := makeWorkspace("prod", false, &tauv1alpha1.WorkspaceWorkloadIdentity{
		ServiceAccountName: "tau-metrics-ingestor",
		ClientID:           "f930639c-6794-4bef-8ee5-c365acff1365",
	})

	clusterQueue := newQueueObject(clusterQueueGVK)
	clusterQueue.SetName("jobqueue")

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(cluster, clusterQueue, wsMissing, wsOptOut, wsWithWI).
		WithStatusSubresource(&tauv1alpha1.TauWorkspace{}).
		Build()

	reconciler := &TauWorkspaceReconciler{
		Client:          fakeClient,
		SystemNamespace: tauv1alpha1.SystemNamespace,
	}

	reconcileAndGet := func(name string) *tauv1alpha1.TauWorkspace {
		t.Helper()
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: tauv1alpha1.SystemNamespace, Name: name}}
		for range 3 {
			res, err := reconciler.Reconcile(ctx, req)
			if err != nil {
				t.Fatalf("Reconcile(%s) error = %v", name, err)
			}
			if !res.Requeue {
				break
			}
		}
		var out tauv1alpha1.TauWorkspace
		if err := fakeClient.Get(ctx, client.ObjectKey{Namespace: tauv1alpha1.SystemNamespace, Name: name}, &out); err != nil {
			t.Fatalf("Get(%s): %v", name, err)
		}
		return &out
	}

	gotMissing := reconcileAndGet("research")
	if gotMissing.Status.Phase != tauv1alpha1.WorkspacePhaseReady {
		t.Fatalf("research phase = %q, want Ready", gotMissing.Status.Phase)
	}
	condMissing := findCondition(gotMissing.Status.Conditions, tauv1alpha1.ConditionWorkloadIdentityReady)
	if condMissing == nil || condMissing.Status != metav1.ConditionUnknown || condMissing.Reason != "MetricsOffloadRequiresWorkloadIdentity" {
		t.Fatalf("research WorkloadIdentityReady = %#v, want Unknown/MetricsOffloadRequiresWorkloadIdentity", condMissing)
	}

	gotOptOut := reconcileAndGet("sandbox")
	condOptOut := findCondition(gotOptOut.Status.Conditions, tauv1alpha1.ConditionWorkloadIdentityReady)
	if condOptOut == nil || condOptOut.Status != metav1.ConditionUnknown || condOptOut.Reason != "NotConfigured" {
		t.Fatalf("sandbox WorkloadIdentityReady = %#v, want Unknown/NotConfigured", condOptOut)
	}

	gotWithWI := reconcileAndGet("prod")
	condWithWI := findCondition(gotWithWI.Status.Conditions, tauv1alpha1.ConditionWorkloadIdentityReady)
	if condWithWI == nil || condWithWI.Status != metav1.ConditionTrue || condWithWI.Reason != "ServiceAccountReady" {
		t.Fatalf("prod WorkloadIdentityReady = %#v, want True/ServiceAccountReady", condWithWI)
	}
}

func TestMetricsOffloadChangePredicate(t *testing.T) {
	pred := metricsOffloadChangePredicate()
	base := &tauv1alpha1.TauCluster{ObjectMeta: metav1.ObjectMeta{Name: tauv1alpha1.TauClusterSingletonName}}
	enabled := base.DeepCopy()
	enabled.Spec.WorkspaceDefaults.MetricsOffload = &tauv1alpha1.TauMetricsOffloadDefaults{
		Enabled:       true,
		Image:         "mcr.microsoft.com/aks/ai-runtime/taugrid-metrics-collector:0.4.11",
		ADXClusterURI: "https://aksairadxv2.westus2.kusto.windows.net",
		ADXDatabase:   "Metrics",
	}
	if pred.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: base.DeepCopy()}) {
		t.Fatal("predicate fired when metricsOffload did not change")
	}
	if !pred.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: enabled}) {
		t.Fatal("predicate did not fire when metricsOffload changed")
	}
	other := enabled.DeepCopy()
	other.Name = "not-singleton"
	if pred.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: other}) {
		t.Fatal("predicate fired for non-singleton TauCluster")
	}
}
