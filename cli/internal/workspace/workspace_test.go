// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package workspace

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseAndRenderStatus(t *testing.T) {
	w, err := Parse([]byte(`{
	  "apiVersion": "tau.azure.com/v1alpha1",
	  "kind": "TauWorkspace",
	  "metadata": {"name": "sample", "namespace": "tau-system", "generation": 7},
	  "spec": {
	    "queue": "sample",
	    "defaults": {"outputRoot": "/data/projects/sample/runs"}
	  },
	  "status": {
	    "phase": "Ready",
	    "observedGeneration": 7,
	    "target": {"resolvedNamespace": "sample"},
	    "queue": {"localQueue": "sample", "clusterQueue": "sample-cq"},
	    "quota": [{"resource": "gpu", "flavor": "h200", "nominal": 16, "admitted": 8, "pending": 4}],
	    "conditions": [{"type": "RBACReady", "status": "True", "reason": "Allowed"}]
	  }
	}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	out := RenderStatus(w)
	for _, want := range []string{"Workspace: sample", "phase:      Ready", "serviceAccount: default", "clusterQ:   sample-cq", "RBACReady", "gpu", "h200"} {
		if !strings.Contains(out, want) {
			t.Fatalf("RenderStatus missing %q:\n%s", want, out)
		}
	}
	if !Ready(w) {
		t.Fatalf("Ready() = false, want true")
	}
	w.Status.ObservedGeneration--
	if Ready(w) {
		t.Fatal("Ready() = true for stale observedGeneration")
	}
}

func TestWorkspaceCLIViewResolvesWorkloadValues(t *testing.T) {
	w := Workspace{
		Spec: WorkspaceSpec{
			Target: WorkspaceTarget{Namespace: "declared-ns"},
			Queue:  "declared-queue",
			WorkloadIdentity: &WorkspaceWorkloadIdentity{
				ServiceAccountName: "workspace-sa",
			},
		},
		Status: WorkspaceStatus{
			Target: WorkspaceTargetStatus{ResolvedNamespace: "resolved-ns"},
			Queue:  WorkspaceQueueStatus{LocalQueue: "resolved-queue"},
		},
	}
	view := CLIView(w)
	if view.Resolved.Namespace != "resolved-ns" || view.Resolved.LocalQueue != "resolved-queue" || view.Resolved.ServiceAccount != "workspace-sa" {
		t.Fatalf("resolved view = %#v", view.Resolved)
	}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"resolved":`, `"serviceAccount":"workspace-sa"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("CLI view missing %s: %s", want, raw)
		}
	}
}

func TestEffectiveServiceAccountDefaultsToKubernetesDefault(t *testing.T) {
	if got := EffectiveServiceAccount(Workspace{}); got != "default" {
		t.Fatalf("EffectiveServiceAccount = %q, want default", got)
	}
}

func TestRenderListSortsByName(t *testing.T) {
	out := RenderList(WorkspaceList{Items: []Workspace{
		{Metadata: ObjectMeta{Name: "zeta"}, Status: WorkspaceStatus{Phase: "Ready"}},
		{Metadata: ObjectMeta{Name: "sample"}, Status: WorkspaceStatus{Phase: "Degraded"}},
	}})
	if strings.Index(out, "sample") > strings.Index(out, "zeta") {
		t.Fatalf("RenderList did not sort by name:\n%s", out)
	}
}

func TestNewQuotaRequestDefaultsNamespaceAndMode(t *testing.T) {
	req := NewQuotaRequest("sample-h200-burst", "", QuotaRequestSpec{
		Workspace: "sample",
		Resource:  "h200",
		Requested: 32,
		Reason:    "checkpoint sweep",
	})
	if req.Metadata.Namespace != SystemNamespace {
		t.Fatalf("namespace = %q, want %q", req.Metadata.Namespace, SystemNamespace)
	}
	if req.Spec.MutationMode != "ReportOnly" {
		t.Fatalf("mutation mode = %q, want ReportOnly", req.Spec.MutationMode)
	}
}

func TestParseMetricsOffloadDefaults(t *testing.T) {
	w, err := Parse([]byte(`{
	  "apiVersion": "tau.azure.com/v1alpha1",
	  "kind": "TauWorkspace",
	  "metadata": {"name": "sample", "namespace": "tau-system", "generation": 1},
	  "spec": {
	    "queue": "sample",
	    "defaults": {
	      "metricsOffload": {
	        "enabled": true,
	        "image": "mcr.microsoft.com/taugrid/collector:0.6.0",
	        "adxClusterURI": "https://ws.kusto.windows.net",
	        "adxDatabase": "WsMetrics",
	        "adxTable": "WsEvents",
	        "adxMapping": "WsEventsJson",
	        "adxClientID": "11111111-1111-1111-1111-111111111111",
	        "out": "/var/run/tau/ws-offload"
	      }
	    },
	    "workloadIdentity": {
	      "serviceAccountName": "tau-workload",
	      "clientId": "22222222-2222-2222-2222-222222222222"
	    }
	  },
	  "status": {
	    "conditions": [{"type": "WorkloadIdentityReady", "status": "True", "reason": "Bound"}]
	  }
	}`))
	if err != nil {
		t.Fatalf("Parse workspace: %v", err)
	}
	mo := w.Spec.Defaults.MetricsOffload
	if mo == nil || mo.Enabled == nil || !*mo.Enabled ||
		mo.Image != "mcr.microsoft.com/taugrid/collector:0.6.0" ||
		mo.ADXClusterURI != "https://ws.kusto.windows.net" ||
		mo.ADXDatabase != "WsMetrics" ||
		mo.ADXTable != "WsEvents" ||
		mo.ADXMapping != "WsEventsJson" ||
		mo.ADXClientID != "11111111-1111-1111-1111-111111111111" ||
		mo.Out != "/var/run/tau/ws-offload" {
		t.Fatalf("unexpected workspace metricsOffload: %#v", mo)
	}
	cond, ok := FindCondition(w, ConditionWorkloadIdentityReady)
	if !ok || cond.Status != "True" {
		t.Fatalf("FindCondition(WorkloadIdentityReady) = %+v, %v", cond, ok)
	}

	cluster, err := ParseCluster([]byte(`{
	  "apiVersion": "tau.azure.com/v1alpha1",
	  "kind": "TauCluster",
	  "metadata": {"name": "cluster"},
	  "spec": {
	    "workspaceDefaults": {
	      "metricsOffload": {
	        "enabled": true,
	        "image": "mcr.microsoft.com/taugrid/collector:0.5.0",
	        "adxClusterURI": "https://cluster.kusto.windows.net",
	        "adxDatabase": "ClusterMetrics",
	        "adxTable": "ClusterEvents",
	        "adxMapping": "ClusterEventsJson",
	        "out": "/var/run/tau/cluster-offload"
	      }
	    }
	  }
	}`))
	if err != nil {
		t.Fatalf("ParseCluster: %v", err)
	}
	cmo := cluster.Spec.WorkspaceDefaults.MetricsOffload
	if cmo == nil || !cmo.Enabled ||
		cmo.Image != "mcr.microsoft.com/taugrid/collector:0.5.0" ||
		cmo.ADXClusterURI != "https://cluster.kusto.windows.net" ||
		cmo.ADXDatabase != "ClusterMetrics" ||
		cmo.ADXTable != "ClusterEvents" ||
		cmo.ADXMapping != "ClusterEventsJson" ||
		cmo.Out != "/var/run/tau/cluster-offload" {
		t.Fatalf("unexpected cluster metricsOffload: %#v", cmo)
	}
}
