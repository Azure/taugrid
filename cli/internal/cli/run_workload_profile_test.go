// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Azure/taugrid/cli/internal/jobrender"
	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/cli/internal/workspaceconnection"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/runconfig"
	runtopology "github.com/Azure/taugrid/core/topology"
	"github.com/Azure/taugrid/core/workloadmeta"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
)

func TestRunConfigResolvesWorkloadProfileSnapshotRelativeToConfig(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "experiment", "tau.yaml")
	got, err := configToDispatch(runconfig.Config{
		Policy: runconfig.Policy{WorkloadProfileSnapshot: "profiles/snapshot.yaml"},
	}, configPath)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(filepath.Dir(configPath), "profiles", "snapshot.yaml")
	if got.workloadProfileSnapshot != want {
		t.Fatalf("snapshot path = %q, want %q", got.workloadProfileSnapshot, want)
	}
}

func TestRunHelpDocumentsProfileSource(t *testing.T) {
	cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer {
		return &fakeRunConnectionEnsurer{}
	})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "policy.workload_profile_snapshot") {
		t.Fatalf("run help missing profile snapshot contract:\n%s", stdout.String())
	}
}

func TestCapacityWorkspaceRunWithoutProfiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "train.sh"), []byte("#!/bin/sh\necho train\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "tau.yaml")
	configTemplate := `name: direct
engine: job
entrypoint: train.sh
runtime:
  image: mcr.microsoft.com/azurelinux/base/core:3.0
compute:
  gpus: %d
  cpu_request: "1"
  memory_request: 1Gi
`
	originalFetcher, originalClient := fetchRunWorkspace, newClusterProfileClient
	t.Cleanup(func() { fetchRunWorkspace, newClusterProfileClient = originalFetcher, originalClient })
	for _, pool := range []struct {
		name, team string
		shared     bool
	}{
		{name: "research", team: "research"},
		{name: "development", team: "research"},
		{name: "research", team: "research", shared: true},
		{name: "development", team: "development", shared: true},
	} {
		name, team, shared := pool.name, pool.team, pool.shared
		for _, mode := range []string{"client", "server", ""} {
			for _, request := range []struct {
				gpus      int
				placement string
			}{{gpus: 1}, {gpus: 0}, {gpus: 1, placement: "same-host"}} {
				t.Run(fmt.Sprintf("shared=%t/%s/%s/%dGPU/%s", shared, name, firstNonEmpty(mode, "submit"), request.gpus, firstNonEmpty(request.placement, "default")), func(t *testing.T) {
					configData := fmt.Sprintf(configTemplate, request.gpus)
					if request.placement != "" {
						configData += "policy:\n  topology: " + request.placement + "\n"
					}
					if err := os.WriteFile(config, []byte(configData), 0o644); err != nil {
						t.Fatal(err)
					}
					clusterQueue := managedWorkspaceClusterQueueName(name)
					queue := clusterQueue
					if shared {
						queue = "jobqueue"
					}
					submittedPath := filepath.Join(t.TempDir(), "job.yaml")
					logPath := ""
					if mode != "client" {
						logPath = fakeCapacityRunKubectl(t, name, queue, clusterQueue, submittedPath)
					}
					ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
						Workspace: name, ContextName: "test-context", Namespace: name, Queue: queue,
					}}
					fetchRunWorkspace = func(_ *cobra.Command, _, _, _ string) (tauworkspace.Workspace, error) {
						w := readyWorkspace()
						w.Metadata.Name = name
						w.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: team}
						w.Spec.Target.Namespace, w.Status.Target.ResolvedNamespace = name, name
						w.Spec.Queue, w.Status.Queue.LocalQueue, w.Status.Queue.ClusterQueue = queue, queue, clusterQueue
						return w, nil
					}
					newClusterProfileClient = func(string) (dynamic.Interface, error) {
						client, _ := capacityClusterProfileClient(t, shared)
						return client, nil
					}
					cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer { return ensurer })
					var stdout, stderr bytes.Buffer
					cmd.SetOut(&stdout)
					cmd.SetErr(&stderr)
					args := []string{"--config", config}
					if mode != "" {
						args = append(args, "--dry-run="+mode)
					}
					cmd.SetArgs(args)
					if err := cmd.Execute(); err != nil {
						t.Fatalf("direct Tau run: %v\n%s", err, stderr.String())
					}
					manifest := stdout.Bytes()
					if mode != "client" {
						var err error
						manifest, err = os.ReadFile(submittedPath)
						if err != nil {
							t.Fatalf("submission was not reached: %v\n%s", err, stdout.String())
						}
						calls, err := os.ReadFile(logPath)
						if err != nil {
							t.Fatal(err)
						}
						if !strings.Contains(string(calls), "localqueue.kueue.x-k8s.io") || !strings.Contains(string(calls), "clusterqueue.kueue.x-k8s.io") {
							t.Fatalf("live queue validation was skipped:\n%s", calls)
						}
						if mode == "server" && !strings.Contains(string(calls), "--dry-run=server") {
							t.Fatalf("server dry-run was not preserved:\n%s", calls)
						}
						if mode == "" && (!strings.Contains(stdout.String(), "submitted direct (ns="+name+")") || strings.Contains(stdout.String(), "profile=")) {
							t.Fatalf("incorrect direct submission output:\n%s", stdout.String())
						}
					}
					var job batchv1.Job
					if err := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096).Decode(&job); err != nil {
						t.Fatal(err)
					}
					if job.Spec.Suspend == nil || !*job.Spec.Suspend || job.Labels["kueue.x-k8s.io/queue-name"] != queue {
						t.Fatalf("job must be suspended on verified workspace queue:\n%s", manifest)
					}
					if job.Annotations[workloadmeta.AnnotationWorkloadProfileName] != "" ||
						job.Labels[workloadmeta.LabelProfile] != "" {
						t.Fatal("direct job must not claim a workload profile")
					}
					resources := job.Spec.Template.Spec.Containers[0].Resources
					gpuRequest, hasGPURequest := resources.Requests["nvidia.com/gpu"]
					gpuLimit, hasGPULimit := resources.Limits["nvidia.com/gpu"]
					if hasGPURequest != (request.gpus > 0) || hasGPULimit != (request.gpus > 0) ||
						gpuRequest.String() != fmt.Sprint(request.gpus) || gpuLimit.String() != fmt.Sprint(request.gpus) ||
						resources.Requests.Cpu().String() != "1" || resources.Requests.Memory().String() != "1Gi" {
						t.Fatalf("explicit resources not preserved: %+v", resources)
					}
					annotations := job.Spec.Template.Annotations
					if request.placement == "" && annotations["kueue.x-k8s.io/podset-unconstrained-topology"] != "true" ||
						request.placement == "same-host" && annotations["kueue.x-k8s.io/podset-required-topology"] != "kubernetes.io/hostname" {
						t.Fatalf("pool topology contract not preserved: %v", annotations)
					}
					toleratesPool := false
					for _, toleration := range job.Spec.Template.Spec.Tolerations {
						toleratesPool = toleratesPool || toleration.Key == "sku" && toleration.Value == "gpu" &&
							toleration.Operator == corev1.TolerationOpEqual && toleration.Effect == corev1.TaintEffectNoSchedule
					}
					if !toleratesPool {
						t.Fatal("job must tolerate the discovered pool flavor's GPU node taint")
					}
				})
			}
		}
	}
}

func fakeCapacityRunKubectl(t *testing.T, namespace, queue, clusterQueue, submittedPath string) string {
	t.Helper()
	return fakeKubectl(t, fmt.Sprintf(`
case "$*" in
  *localqueue.kueue.x-k8s.io*)
    cat <<'JSON'
{
  "metadata": {"name": %q},
  "spec": {"clusterQueue": %q}
}
JSON
    ;;
  *clusterqueue.kueue.x-k8s.io*)
    cat <<'JSON'
{
  "metadata": {"name": %q},
  "spec": {
    "resourceGroups": [{
      "coveredResources": ["cpu", "memory", "nvidia.com/gpu"],
      "flavors": [{
        "name": "gpu-test",
        "resources": [
          {"name": "cpu", "nominalQuota": "0", "borrowingLimit": "8"},
          {"name": "memory", "nominalQuota": "0", "borrowingLimit": "16Gi"},
          {"name": "nvidia.com/gpu", "nominalQuota": "0", "borrowingLimit": "2"}
        ]
      }]
    }]
  },
  "status": {"conditions": [{"type": "Active", "status": "True"}]}
}
JSON
    ;;
  *resourceflavor.kueue.x-k8s.io*)
    cat <<'JSON'
{
  "metadata": {"name": "gpu-test"},
  "spec": {
    "nodeLabels": {"kubernetes.io/os": "linux", "tau.azure.com/gpu-class": "test"},
    "nodeTaints": [{"key": "sku", "value": "gpu", "effect": "NoSchedule"}],
    "topologyName": "taugrid-gpu-topology"
  }
}
JSON
    ;;
  *"get workloadpriorityclass.kueue.x-k8s.io "*|*"get priorityclass "*)
    printf 'taugrid-default\n'
    ;;
  *"create -n %s -f - "*|*"create -n %s -f -")
    cat > %q
    printf 'job.batch/direct created\n'
    ;;
  *)
    printf 'unexpected kubectl call: %%s\n' "$*" >&2
    exit 1
    ;;
esac
`, queue, clusterQueue, clusterQueue, namespace, namespace, submittedPath))
}

func capacityClusterProfileClient(t *testing.T, shared bool) (dynamic.Interface, *unstructured.Unstructured) {
	t.Helper()
	client := readyClusterProfileClientForProfiles(t, 4, false)
	cluster, err := client.Resource(profile.TauClusterGVR).Get(context.Background(), profile.TauClusterName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	queues := map[string]any{"capacityTeamRef": map[string]any{"name": "research"}}
	if shared {
		queues = map[string]any{"shareTeamQuotas": true}
	}
	cluster.Object["spec"] = map[string]any{
		"managementMode": "Reconcile", "queues": queues, "workloadProfiles": []any{},
	}
	status := cluster.Object["status"].(map[string]any)
	status["phase"], status["observedGeneration"] = "Ready", int64(4)
	if _, err := client.Resource(profile.TauClusterGVR).Update(context.Background(), cluster, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	return client, cluster
}

func TestCapacityJobPolicyGuards(t *testing.T) {
	originalClient := newClusterProfileClient
	t.Cleanup(func() { newClusterProfileClient = originalClient })
	for _, tt := range []struct {
		name   string
		shared bool
		change func(*unresolvedRunOptions, *unstructured.Unstructured)
		want   string
	}{
		{name: "explicit CPU", change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) { *o.jobGPUs = 0 }},
		{name: "missing cardinality", change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) { o.jobGPUs = nil }, want: "explicit non-negative compute.gpus"},
		{name: "negative cardinality", change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) { *o.jobGPUs = -1 }, want: "explicit non-negative compute.gpus"},
		{name: "shape", change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) { o.shape = "1x" }, want: "not policy.shape"},
		{name: "unverified queue", change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) { o.workspaceQueueResolved = false }, want: "verified team-managed"},
		{name: "external queue", change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) { o.workspaceClusterQueue = "external" }, want: "verified team-managed"},
		{name: "external LocalQueue", change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) { o.queue = "external" }, want: "verified team-managed"},
		{name: "shared default LocalQueue", shared: true, change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) {
			o.queue = "jobqueue"
		}},
		{name: "shared missing LocalQueue", shared: true, change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) {
			o.queue = ""
		}, want: "verified team-managed"},
		{name: "shared external ClusterQueue", shared: true, change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) {
			o.queue, o.workspaceClusterQueue = "jobqueue", "external"
		}, want: "verified team-managed"},
		{name: "team conflict", change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) { o.team = "another" }, want: "conflicts with TauWorkspace team"},
		{name: "stale cluster", change: func(_ *unresolvedRunOptions, cluster *unstructured.Unstructured) { cluster.SetGeneration(5) }, want: "current observedGeneration"},
		{name: "degraded cluster", change: func(_ *unresolvedRunOptions, cluster *unstructured.Unstructured) {
			cluster.Object["status"].(map[string]any)["phase"] = "Degraded"
		}, want: "Ready TauCluster"},
		{name: "observe mode", change: func(_ *unresolvedRunOptions, cluster *unstructured.Unstructured) {
			cluster.Object["spec"].(map[string]any)["managementMode"] = "Observe"
		}, want: "Reconcile mode"},
		{name: "deleted cluster", change: func(_ *unresolvedRunOptions, cluster *unstructured.Unstructured) {
			now := metav1.Now()
			cluster.SetDeletionTimestamp(&now)
		}, want: "Ready TauCluster"},
		{name: "malformed catalog", change: func(_ *unresolvedRunOptions, cluster *unstructured.Unstructured) {
			cluster.Object["spec"].(map[string]any)["workloadProfiles"] = "invalid"
		}, want: "expected []interface{}"},
		{name: "nonempty catalog requires profile", change: func(_ *unresolvedRunOptions, cluster *unstructured.Unstructured) {
			cluster.Object["spec"].(map[string]any)["workloadProfiles"] = []any{map[string]any{"name": "pending"}}
		}, want: "no ready workload profile"},
		{name: "different pool team", change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) { o.workspaceTeam = "another" }, want: "no ready workload profile"},
		{name: "teamless workspace", change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) { o.workspaceTeam = "" }, want: "no ready workload profile"},
		{name: "explicit profile", change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) {
			o.profileNameExplicit = true
			o.profileName = "requested"
		}, want: "requested"},
		{name: "Ray requires profile", change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) { o.engine = runconfig.EngineRayJob }, want: "no ready workload profile"},
		{name: "managed workflow requires profile", change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) { o.file = "workflow.yaml" }, want: "no ready workload profile"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, cluster := capacityClusterProfileClient(t, tt.shared)
			o := defaultRunDispatchOptions()
			o.engine = runconfig.EngineJob
			o.workspace, o.workspaceTeam = "sample", "research"
			o.workspaceQueueResolved = true
			o.queue, o.workspaceClusterQueue = "tau-ws-sample", "tau-ws-sample"
			gpus := 1
			o.jobGPUs = &gpus
			tt.change(&o, cluster)
			if _, err := client.Resource(profile.TauClusterGVR).Update(context.Background(), cluster, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			newClusterProfileClient = func(string) (dynamic.Interface, error) { return client, nil }
			got, err := resolveClusterRunWorkloadProfile(context.Background(), o)
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("error = %v, want %q", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.directJobProfile == nil || got.selectedWorkloadProfile != nil || got.directJobProfile.Resources.GPU.Count != *o.jobGPUs {
				t.Fatalf("unexpected direct GPU contract: %#v", got.directJobProfile)
			}
		})
	}
}

func TestCapacityJobRetainsReadyProfileSelection(t *testing.T) {
	originalClient := newClusterProfileClient
	t.Cleanup(func() { newClusterProfileClient = originalClient })
	client := readyClusterProfileClientForProfiles(t, 4, false, testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, 4))
	cluster, err := client.Resource(profile.TauClusterGVR).Get(context.Background(), profile.TauClusterName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cluster.Object["spec"] = map[string]any{
		"queues":           map[string]any{"capacityTeamRef": map[string]any{"name": "research"}},
		"workloadProfiles": []any{map[string]any{"name": "research-profile"}},
	}
	if _, err := client.Resource(profile.TauClusterGVR).Update(context.Background(), cluster, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	newClusterProfileClient = func(string) (dynamic.Interface, error) { return client, nil }
	o := defaultRunDispatchOptions()
	o.engine = runconfig.EngineJob
	o.workspaceTeam, o.team, o.lane, o.namespace = "research", "research", "training", "alpha"
	got, err := resolveClusterRunWorkloadProfile(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if got.selectedWorkloadProfile == nil || got.selectedWorkloadProfile.Selection.Profile.Name != "research-profile" || got.directJobProfile != nil {
		t.Fatalf("ready profile was bypassed: %#v", got.selectedWorkloadProfile)
	}
}

func TestConnectedClientDryRunFetchesTauClusterProfiles(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "train.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "tau.yaml")
	if err := os.WriteFile(config, []byte(`name: connected
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  profile: research-1gpu
  namespace: alpha
  team: research
  lane: training
`), 0o644); err != nil {
		t.Fatal(err)
	}

	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace:    "sample",
		WorkspaceUID: "workspace-uid",
		ContextName:  "connected-context",
		Namespace:    "alpha",
		Queue:        "jobqueue",
	}}
	originalWorkspaceFetcher := fetchRunWorkspace
	fetchRunWorkspace = func(_ *cobra.Command, kubeContext, systemNamespace, name string) (tauworkspace.Workspace, error) {
		if kubeContext != "connected-context" || systemNamespace != tauworkspace.SystemNamespace || name != "sample" {
			t.Fatalf(
				"workspace fetch context=%q systemNamespace=%q name=%q",
				kubeContext,
				systemNamespace,
				name,
			)
		}
		workspace := readyWorkspace()
		workspace.Metadata.UID = "workspace-uid"
		workspace.Spec.Target.Namespace = "alpha"
		workspace.Spec.Queue = "jobqueue"
		workspace.Status.Target.ResolvedNamespace = "alpha"
		workspace.Status.Queue.LocalQueue = "jobqueue"
		return workspace, nil
	}
	t.Cleanup(func() { fetchRunWorkspace = originalWorkspaceFetcher })
	clientCalls := 0
	originalClient := newClusterProfileClient
	newClusterProfileClient = func(kubeContext string) (dynamic.Interface, error) {
		clientCalls++
		if kubeContext != "connected-context" {
			t.Fatalf("profile client context = %q", kubeContext)
		}
		return readyClusterProfileClient(t, 9, false), nil
	}
	t.Cleanup(func() { newClusterProfileClient = originalClient })

	cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer { return ensurer })
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--config", config, "--dry-run=client"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("connected client dry-run: %v\nstderr:\n%s", err, stderr.String())
	}
	if ensurer.calls != 1 || clientCalls != 1 {
		t.Fatalf("connection calls=%d TauCluster client calls=%d", ensurer.calls, clientCalls)
	}
	for _, want := range []string{
		workloadmeta.AnnotationTauClusterGeneration,
		workloadmeta.AnnotationWorkloadProfileSetHash,
		workloadmeta.AnnotationWorkloadProfileName,
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("render missing %q:\n%s", want, stdout.String())
		}
	}

	fetchRunWorkspace = func(_ *cobra.Command, _, _, _ string) (tauworkspace.Workspace, error) {
		workspace := readyWorkspace()
		workspace.Metadata.UID = "replacement-uid"
		workspace.Spec.Target.Namespace = "alpha"
		workspace.Spec.Queue = "jobqueue"
		workspace.Status.Target.ResolvedNamespace = "alpha"
		workspace.Status.Queue.LocalQueue = "jobqueue"
		return workspace, nil
	}
	recreated := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer { return ensurer })
	recreated.SetOut(&bytes.Buffer{})
	recreated.SetErr(&bytes.Buffer{})
	recreated.SetArgs([]string{"--config", config, "--dry-run=client"})
	recreatedErr := recreated.Execute()
	if recreatedErr == nil || !strings.Contains(recreatedErr.Error(), "workspace UID") {
		t.Fatalf("recreated workspace error = %v", recreatedErr)
	}
}

func TestRunConfigPolicyWorkspaceResolvesNamespace(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "train.sh"), []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "tau.yaml")
	if err := os.WriteFile(config, []byte(`name: policy-workspace
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  workspace: development
  team: research
  lane: training
`), 0o644); err != nil {
		t.Fatal(err)
	}
	originalWorkspaceFetcher, originalClient := fetchRunWorkspace, newClusterProfileClient
	t.Cleanup(func() { fetchRunWorkspace, newClusterProfileClient = originalWorkspaceFetcher, originalClient })
	newClusterProfileClient = func(string) (dynamic.Interface, error) {
		return readyClusterProfileClient(t, 9, false), nil
	}
	for _, tt := range []struct {
		name          string
		args          []string
		wantWorkspace string
	}{
		{name: "config client dry-run", args: []string{"--dry-run=client"}, wantWorkspace: "development"},
		{name: "flag overrides config", args: []string{"--dry-run=client", "--workspace", "override"}, wantWorkspace: "override"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var fetched []string
			fetchRunWorkspace = func(_ *cobra.Command, _, _, name string) (tauworkspace.Workspace, error) {
				fetched = append(fetched, name)
				workspace := readyWorkspace()
				workspace.Metadata.Name = name
				workspace.Spec.Target.Namespace, workspace.Status.Target.ResolvedNamespace = "alpha", "alpha"
				workspace.Spec.Queue, workspace.Status.Queue.LocalQueue = "jobqueue", "jobqueue"
				return workspace, nil
			}
			cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} })
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetArgs(append([]string{"--config", config}, tt.args...))
			if err := cmd.Execute(); err != nil {
				t.Fatalf("run: %v\nstderr:\n%s", err, stderr.String())
			}
			if len(fetched) == 0 || fetched[len(fetched)-1] != tt.wantWorkspace {
				t.Fatalf("fetched workspaces = %v, want %q", fetched, tt.wantWorkspace)
			}
			for _, want := range []string{"namespace: alpha", workloadmeta.AnnotationWorkloadProfileName + ": research-1gpu"} {
				if !strings.Contains(stdout.String(), want) {
					t.Fatalf("render missing %q:\n%s", want, stdout.String())
				}
			}
		})
	}
}

func TestOfflineSnapshotClientDryRunSkipsConnectionAndTauCluster(t *testing.T) {
	dir := t.TempDir()
	writeOfflineSnapshotRun(t, dir)
	ensurer := &fakeRunConnectionEnsurer{}
	clientCalls := 0
	originalClient := newClusterProfileClient
	newClusterProfileClient = func(string) (dynamic.Interface, error) {
		clientCalls++
		return nil, nil
	}
	t.Cleanup(func() { newClusterProfileClient = originalClient })

	cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer { return ensurer })
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--config", filepath.Join(dir, "tau.yaml"), "--dry-run=client"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("offline snapshot dry-run: %v\nstderr:\n%s", err, stderr.String())
	}
	if ensurer.calls != 0 || clientCalls != 0 {
		t.Fatalf("offline snapshot made connection calls=%d TauCluster client calls=%d", ensurer.calls, clientCalls)
	}
	if !strings.Contains(stdout.String(), workloadmeta.AnnotationWorkloadProfileSetHash) {
		t.Fatalf("snapshot render missing profile revision:\n%s", stdout.String())
	}
}

func TestSnapshotRejectsServerDryRunAndApplyBeforeConnection(t *testing.T) {
	for _, dryRun := range []string{"", "server"} {
		t.Run("dry-run="+dryRun, func(t *testing.T) {
			dir := t.TempDir()
			writeOfflineSnapshotRun(t, dir)
			ensurer := &fakeRunConnectionEnsurer{}
			cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer { return ensurer })
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			args := []string{"--config", filepath.Join(dir, "tau.yaml")}
			if dryRun != "" {
				args = append(args, "--dry-run="+dryRun)
			}
			cmd.SetArgs(args)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), "requires --dry-run=client") {
				t.Fatalf("error = %v", err)
			}
			if ensurer.calls != 0 {
				t.Fatalf("invalid snapshot mode contacted connection %d times", ensurer.calls)
			}
		})
	}
}

func TestSelectedProfileRejectsAuthoritativeConflicts(t *testing.T) {
	provider := testRunProfileProvider(t, profile.ExecutionTargetSingleCluster, 2, 3)
	base := defaultRunDispatchOptions()
	base.engine = runconfig.EngineRayJob
	base.profileName = "research-profile"
	base.namespace = "alpha"
	base.team = "research"
	base.lane = "training"

	tests := []struct {
		name   string
		mutate func(*unresolvedRunOptions)
		want   string
	}{
		{"queue", func(o *unresolvedRunOptions) { o.queue = "other" }, "policy.queue"},
		{"mode", func(o *unresolvedRunOptions) { o.mode = "elastic" }, "policy.mode"},
		{"placement", func(o *unresolvedRunOptions) { o.topology = profile.PlacementUnconstrained }, "policy.topology"},
		{"workers", func(o *unresolvedRunOptions) { o.workers, o.workersExplicit = 4, true }, "compute.workers"},
		{"gpus", func(o *unresolvedRunOptions) { o.gpusPerWorker, o.gpusPerWorkerExplicit = 1, true }, "compute.gpus_per_worker"},
		{"priority", func(o *unresolvedRunOptions) { o.podPriorityClass = "other" }, "policy.pod_priority_class"},
		{"disabled priorities", func(o *unresolvedRunOptions) {
			o.disableDefaultPriorities, o.disablePrioritiesExplicit = true, true
		}, "policy.disable_default_priorities"},
		{"shape", func(o *unresolvedRunOptions) { o.shape = "8xh200-141gb" }, "policy.shape"},
		{"node selector", func(o *unresolvedRunOptions) { o.nodeSelectors = []string{"gpu=other"} }, "policy.node_selector"},
		{"clear node selector", func(o *unresolvedRunOptions) { o.clearNodeSelector = true }, "policy.clear_node_selector"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			options := base
			test.mutate(&options)
			_, err := selectRunWorkloadProfile(context.Background(), options, provider)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestSelectedProfileAllowsBuiltInPriorityTier(t *testing.T) {
	provider := testRunProfileProvider(t, profile.ExecutionTargetSingleCluster, 2, 3)
	options := defaultRunDispatchOptions()
	options.engine = runconfig.EngineRayJob
	options.profileName = "research-profile"
	options.namespace = "alpha"
	options.team = "research"
	options.lane = "training"
	options.priorityTier = "priority"
	options.explicitPolicyFields = map[string]bool{"priority_tier": true}

	selected, err := selectRunWorkloadProfile(context.Background(), options, provider)
	if err != nil {
		t.Fatalf("selectRunWorkloadProfile: %v", err)
	}
	if selected.priorityTier != "priority" {
		t.Fatalf("priority tier = %q, want priority", selected.priorityTier)
	}
	if selected.workloadPriorityClass != "" || selected.podPriorityClass != "" {
		t.Fatalf(
			"explicit tier should defer class selection to topology: workload=%q pod=%q",
			selected.workloadPriorityClass,
			selected.podPriorityClass,
		)
	}
}

func TestSelectedProfilePriorityTierOverridesDisabledProfilePriorities(t *testing.T) {
	resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 2, 3, 11)
	resolved.Priorities = profile.ProfilePriorities{DisableDefaultPriorities: true}
	resolved.WorkloadPriorityClasses = nil
	resolved.PodPriorityClasses = nil
	provider := testRunProviderForResolved(t, 11, resolved)

	options := defaultRunDispatchOptions()
	options.engine = runconfig.EngineRayJob
	options.profileName = "research-profile"
	options.namespace = "alpha"
	options.team = "research"
	options.lane = "training"
	options.priorityTier = "priority"
	options.explicitPolicyFields = map[string]bool{"priority_tier": true}

	selected, err := selectRunWorkloadProfile(context.Background(), options, provider)
	if err != nil {
		t.Fatalf("selectRunWorkloadProfile: %v", err)
	}
	if selected.disableDefaultPriorities {
		t.Fatal("explicit tier should enable TauGrid-managed priority classes")
	}
}

func TestSelectedProfileRejectsAmbiguousPriorityTier(t *testing.T) {
	provider := testRunProfileProvider(t, profile.ExecutionTargetSingleCluster, 2, 3)
	for _, test := range []struct {
		name   string
		mutate func(*unresolvedRunOptions)
	}{
		{"exact class", func(o *unresolvedRunOptions) { o.podPriorityClass = "tau-default" }},
		{"disabled priorities", func(o *unresolvedRunOptions) {
			o.disableDefaultPriorities, o.disablePrioritiesExplicit = true, true
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := defaultRunDispatchOptions()
			options.engine = runconfig.EngineRayJob
			options.profileName = "research-profile"
			options.namespace = "alpha"
			options.team = "research"
			options.lane = "training"
			options.priorityTier = "priority"
			options.explicitPolicyFields = map[string]bool{"priority_tier": true}
			test.mutate(&options)

			_, err := selectRunWorkloadProfile(context.Background(), options, provider)
			if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
				t.Fatalf("error = %v, want ambiguous priority rejection", err)
			}
		})
	}
}

func TestSelectedProfilePreservesExplicitRuntimeAndStorageSettings(t *testing.T) {
	options := defaultRunDispatchOptions()
	options.engine = runconfig.EngineRayJob
	options.profileName = "research-profile"
	options.namespace = "alpha"
	options.team = "research"
	options.lane = "training"
	options.image = "registry.example/research:v1"
	options.cpuRequest = "4"
	options.memoryRequest = "32Gi"
	options.dataPVC = "research-data"
	options.output = "/data/results/run"

	got, err := selectRunWorkloadProfile(
		context.Background(),
		options,
		testRunProfileProvider(t, profile.ExecutionTargetSingleCluster, 1, 1),
	)
	if err != nil {
		t.Fatal(err)
	}
	if got.image != options.image ||
		got.cpuRequest != options.cpuRequest ||
		got.memoryRequest != options.memoryRequest ||
		got.dataPVC != options.dataPVC ||
		got.output != options.output {
		t.Fatalf("runtime/storage settings changed:\nbefore=%#v\nafter=%#v", options, got)
	}
}

func TestRunSelectionAllowsUniqueImplicitProfiles(t *testing.T) {
	options := defaultRunDispatchOptions()
	options.engine = runconfig.EngineJob
	options.namespace = "alpha"
	options.team = "research"
	options.lane = "training"
	got, err := selectRunWorkloadProfile(
		context.Background(),
		options,
		testRunProfileProvider(t, profile.ExecutionTargetSingleCluster, 1, 1),
	)
	if err != nil {
		t.Fatal(err)
	}
	if got.profileName != "research-profile" || got.selectedWorkloadProfile == nil {
		t.Fatalf("implicit normal selection = %#v", got.selectedWorkloadProfile)
	}

	got, err = selectRunWorkloadProfile(
		context.Background(),
		options,
		testRunProfileProvider(t, profile.ExecutionTargetMultiKueue, 1, 1),
	)
	if err != nil {
		t.Fatalf("implicit multiKueue selection: %v", err)
	}
	if got.selectedWorkloadProfile == nil ||
		got.selectedWorkloadProfile.Selection.Profile.ExecutionTarget != profile.ExecutionTargetMultiKueue {
		t.Fatalf("implicit multiKueue selection = %#v", got.selectedWorkloadProfile)
	}
}

func TestRunSelectionUsesExplicitGPUCountToDisambiguate(t *testing.T) {
	cpu := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 0, 1, 11)
	cpu.Name = "cpu-profile"
	gpu := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, 11)
	snapshot, err := profile.NewProfileSetSnapshot(11, []profile.ResolvedWorkloadProfile{cpu, gpu})
	if err != nil {
		t.Fatal(err)
	}
	provider, err := profile.NewSnapshotProvider(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		gpus int
		want string
	}{{gpus: 0, want: "cpu-profile"}, {gpus: 1, want: "research-profile"}} {
		options := defaultRunDispatchOptions()
		options.engine = runconfig.EngineJob
		options.namespace = "alpha"
		options.team = "research"
		options.lane = "training"
		gpus := tc.gpus
		options.jobGPUs = &gpus
		options.jobGPUsExplicit = true
		got, err := selectRunWorkloadProfile(context.Background(), options, provider)
		if err != nil {
			t.Fatalf("select with gpus=%d: %v", tc.gpus, err)
		}
		if got.profileName != tc.want {
			t.Fatalf("select with gpus=%d = %q, want %q", tc.gpus, got.profileName, tc.want)
		}
	}
}

func TestRunSelectionAuthorizesReadyProfileForCustomWorkspaceNamespace(t *testing.T) {
	resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, 11)
	resolved.Name = "azure.research.training.l"
	resolved.Applicability.Namespaces = []string{"team-alpha"}
	resolved.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace: "team-alpha", Name: "jobqueue", ClusterQueue: "gpu-cq",
	}}
	options := defaultRunDispatchOptions()
	options.engine = runconfig.EngineRayJob
	options.profileName = "azure.research.training.l"
	options.profileNameExplicit = true
	options.namespace = "team-alpha"
	options.team = "research"
	options.lane = "training"
	options.queue = "auto"
	options.explicitPolicyFields = map[string]bool{"queue": true, "profile": true}
	workspace := readyWorkspace()
	workspace.Spec.Target.Namespace = "team-alpha"
	workspace.Status.Target.ResolvedNamespace = "team-alpha"
	workspace.Status.Queue.LocalQueue = "workspace-default"
	workspace.Status.Queue.ClusterQueue = "gpu-cq"
	options, err := applyWorkspaceDefaults(options, workspace, "nightly")
	if err != nil {
		t.Fatal(err)
	}

	selected, err := selectRunWorkloadProfile(
		context.Background(),
		options,
		testRunProviderForResolved(t, 11, resolved),
	)
	if err != nil {
		t.Fatalf("select profile for custom workspace namespace: %v", err)
	}
	if selected.selectedWorkloadProfile == nil ||
		selected.selectedWorkloadProfile.ClusterQueue != "gpu-cq" ||
		selected.queue != "jobqueue" {
		t.Fatalf("custom workspace selection = %#v", selected.selectedWorkloadProfile)
	}
}

func TestRunSelectionRejectsWorkspaceQueueThatChangesSingleClusterClusterQueue(t *testing.T) {
	resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 2, 4, 11)
	resolved.Name = "azure.research.training.l"
	resolved.Applicability.Namespaces = []string{"team-alpha"}
	resolved.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace: "team-alpha", Name: "jobqueue", ClusterQueue: "legacy-cq",
	}}
	workspace := readyWorkspace()
	workspace.Metadata.Name = "training"
	workspace.Spec.Target.Namespace = "team-alpha"
	workspace.Status.Target.ResolvedNamespace = "team-alpha"
	workspace.Status.Queue.LocalQueue = "tau-ws-training"
	workspace.Status.Queue.ClusterQueue = "tau-ws-training"

	options := defaultRunDispatchOptions()
	options.engine = runconfig.EngineRayJob
	options.profileName = resolved.Name
	options.profileNameExplicit = true
	options.team = "research"
	options.lane = "training"
	options, err := applyWorkspaceDefaults(options, workspace, "train")
	if err != nil {
		t.Fatalf("apply workspace defaults: %v", err)
	}
	selected, err := selectRunWorkloadProfile(
		context.Background(),
		options,
		testRunProviderForResolved(t, 11, resolved),
	)
	if err == nil ||
		!strings.Contains(err.Error(), `cannot replace singleCluster workload profile`) ||
		!strings.Contains(err.Error(), `"legacy-cq"`) {
		t.Fatalf("selection = %#v, error = %v, want singleCluster ClusterQueue transition rejection", selected, err)
	}
}

func TestRunSelectionRejectsWorkspaceQueueThatChangesMultiKueueClusterQueue(t *testing.T) {
	resolved := testRunResolvedProfile(profile.ExecutionTargetMultiKueue, 2, 4, 11)
	resolved.Name = "azure.research.training.l"
	resolved.Applicability.Namespaces = []string{"team-alpha"}
	resolved.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace: "team-alpha", Name: "jobqueue", ClusterQueue: "multikueue-cq",
	}}
	workspace := readyWorkspace()
	workspace.Metadata.Name = "training"
	workspace.Spec.Target.Namespace = "team-alpha"
	workspace.Status.Target.ResolvedNamespace = "team-alpha"
	workspace.Status.Queue.LocalQueue = "tau-ws-training"
	workspace.Status.Queue.ClusterQueue = "tau-ws-training"

	options := defaultRunDispatchOptions()
	options.engine = runconfig.EngineRayJob
	options.profileName = resolved.Name
	options.profileNameExplicit = true
	options.team = "research"
	options.lane = "training"
	options, err := applyWorkspaceDefaults(options, workspace, "train")
	if err != nil {
		t.Fatalf("apply workspace defaults: %v", err)
	}
	_, err = selectRunWorkloadProfile(
		context.Background(),
		options,
		testRunProviderForResolved(t, 11, resolved),
	)
	if err == nil ||
		!strings.Contains(err.Error(), `cannot replace multiKueue workload profile`) ||
		!strings.Contains(err.Error(), `"multikueue-cq"`) {
		t.Fatalf("error = %v, want MultiKueue ClusterQueue transition rejection", err)
	}
}

func TestRunSelectionAllowsRetainedWorkspaceQueueWithOriginalClusterQueue(t *testing.T) {
	for _, executionTarget := range []profile.ExecutionTarget{
		profile.ExecutionTargetSingleCluster,
		profile.ExecutionTargetMultiKueue,
	} {
		t.Run(string(executionTarget), func(t *testing.T) {
			resolved := testRunResolvedProfile(executionTarget, 2, 4, 11)
			resolved.Name = "azure.research.training.l"
			resolved.Applicability.Namespaces = []string{"team-alpha"}
			resolved.LocalQueues = []profile.ResolvedLocalQueue{{
				Namespace: "team-alpha", Name: "jobqueue", ClusterQueue: "legacy-cq",
			}}
			workspace := readyWorkspace()
			workspace.Metadata.Name = "training"
			workspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "research"}
			workspace.Spec.Queue = "jobqueue"
			workspace.Spec.Target.Namespace = "team-alpha"
			workspace.Status.Target.ResolvedNamespace = "team-alpha"
			workspace.Status.Queue.LocalQueue = "tau-ws-training"
			workspace.Status.Queue.ClusterQueue = "tau-ws-training"
			connection := workspaceconnection.ActiveConnection{
				Workspace:     "training",
				Namespace:     "team-alpha",
				Queue:         "jobqueue",
				ClusterQueue:  "legacy-cq",
				QueueVerified: true,
			}

			options := defaultRunDispatchOptions()
			options.engine = runconfig.EngineRayJob
			options.profileName = resolved.Name
			options.profileNameExplicit = true
			options.team = "research"
			options.lane = "training"
			options, err := applyWorkspaceDefaultsWithConnection(options, workspace, "train", connection)
			if err != nil {
				t.Fatalf("apply workspace defaults: %v", err)
			}
			selected, err := selectRunWorkloadProfile(
				context.Background(),
				options,
				testRunProviderForResolved(t, 11, resolved),
			)
			if err != nil {
				t.Fatalf("select profile with retained LocalQueue: %v", err)
			}
			if selected.queue != "jobqueue" ||
				selected.selectedWorkloadProfile == nil ||
				selected.selectedWorkloadProfile.ClusterQueue != "legacy-cq" {
				t.Fatalf("retained workspace selection = %#v", selected)
			}
		})
	}
}

func TestRunSelectionAllowsWorkspaceQueueThatPreservesMultiKueueClusterQueue(t *testing.T) {
	resolved := testRunResolvedProfile(profile.ExecutionTargetMultiKueue, 2, 4, 11)
	resolved.Name = "azure.research.training.l"
	resolved.Applicability.Namespaces = []string{"team-alpha"}
	resolved.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace: "team-alpha", Name: "jobqueue", ClusterQueue: "multikueue-cq",
	}}
	workspace := readyWorkspace()
	workspace.Metadata.Name = "training"
	workspace.Spec.Target.Namespace = "team-alpha"
	workspace.Status.Target.ResolvedNamespace = "team-alpha"
	workspace.Status.Queue.LocalQueue = "workspace-jobqueue"
	workspace.Status.Queue.ClusterQueue = "multikueue-cq"

	options := defaultRunDispatchOptions()
	options.engine = runconfig.EngineRayJob
	options.profileName = resolved.Name
	options.profileNameExplicit = true
	options.team = "research"
	options.lane = "training"
	options, err := applyWorkspaceDefaults(options, workspace, "train")
	if err != nil {
		t.Fatalf("apply workspace defaults: %v", err)
	}
	selected, err := selectRunWorkloadProfile(
		context.Background(),
		options,
		testRunProviderForResolved(t, 11, resolved),
	)
	if err != nil {
		t.Fatalf("select MultiKueue profile with preserved ClusterQueue: %v", err)
	}
	if selected.queue != "workspace-jobqueue" ||
		selected.selectedWorkloadProfile == nil ||
		selected.selectedWorkloadProfile.ClusterQueue != "multikueue-cq" {
		t.Fatalf("MultiKueue workspace selection = %#v", selected)
	}
}

func TestRunSelectionAllowsWorkspaceQueueThatPreservesSingleClusterClusterQueue(t *testing.T) {
	resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 2, 4, 11)
	resolved.Name = "azure.research.training.l"
	resolved.Applicability.Namespaces = []string{"team-alpha"}
	resolved.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace: "team-alpha", Name: "jobqueue", ClusterQueue: "local-cq",
	}}
	workspace := readyWorkspace()
	workspace.Metadata.Name = "training"
	workspace.Spec.Target.Namespace = "team-alpha"
	workspace.Status.Target.ResolvedNamespace = "team-alpha"
	workspace.Status.Queue.LocalQueue = "workspace-jobqueue"
	workspace.Status.Queue.ClusterQueue = "local-cq"

	options := defaultRunDispatchOptions()
	options.engine = runconfig.EngineRayJob
	options.profileName = resolved.Name
	options.profileNameExplicit = true
	options.team = "research"
	options.lane = "training"
	options, err := applyWorkspaceDefaults(options, workspace, "train")
	if err != nil {
		t.Fatalf("apply workspace defaults: %v", err)
	}
	selected, err := selectRunWorkloadProfile(
		context.Background(),
		options,
		testRunProviderForResolved(t, 11, resolved),
	)
	if err != nil {
		t.Fatalf("select singleCluster profile with preserved ClusterQueue: %v", err)
	}
	if selected.queue != "workspace-jobqueue" ||
		selected.selectedWorkloadProfile == nil ||
		selected.selectedWorkloadProfile.ClusterQueue != "local-cq" {
		t.Fatalf("singleCluster workspace selection = %#v", selected)
	}
}

func TestProfileRefreshDistinguishesConfigAssertionsFromPriorRevisionValues(t *testing.T) {
	options := defaultRunDispatchOptions()
	options.engine = runconfig.EngineJob
	options.profileName = "research-profile"
	options.profileNameExplicit = true
	options.namespace = "alpha"
	options.team = "research"
	options.lane = "training"
	options.explicitPolicyFields = map[string]bool{}

	first, err := selectRunWorkloadProfile(
		context.Background(),
		options,
		testRunProfileProvider(t, profile.ExecutionTargetSingleCluster, 1, 1),
	)
	if err != nil {
		t.Fatal(err)
	}
	changed := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 2, 1, 12)
	changed.Mode = profile.ModeElastic
	changed.DefaultLocalQueue = "next-queue"
	changed.LocalQueues[0].Name = "next-queue"
	refreshed, err := selectRunWorkloadProfile(
		context.Background(),
		first,
		testRunProviderForResolved(t, 12, changed),
	)
	if err != nil {
		t.Fatalf("refresh treated prior profile values as explicit config: %v", err)
	}
	if refreshed.queue != "next-queue" || refreshed.mode != profile.ModeElastic ||
		refreshed.jobGPUs == nil || *refreshed.jobGPUs != 2 {
		t.Fatalf("refreshed profile values = %#v", refreshed.runPlacement)
	}

	first.explicitPolicyFields["queue"] = true
	_, err = selectRunWorkloadProfile(
		context.Background(),
		first,
		testRunProviderForResolved(t, 12, changed),
	)
	if err == nil || !strings.Contains(err.Error(), "policy.queue") {
		t.Fatalf("explicit queue assertion did not conflict with refreshed revision: %v", err)
	}
}

func TestMultiKueueProfileRunsInEverySubmissionMode(t *testing.T) {
	resolved := testRunResolvedProfile(profile.ExecutionTargetMultiKueue, 1, 1, 11)
	provider := profile.NewClusterProvider(readyClusterProfileClientForProfiles(t, 11, false, resolved))
	for _, dryRun := range []string{"client", "server", ""} {
		t.Run("dry-run="+dryRun, func(t *testing.T) {
			options := defaultRunDispatchOptions()
			options.engine = runconfig.EngineJob
			options.profileName = "research-profile"
			options.namespace = "alpha"
			options.team = "research"
			options.lane = "training"
			options.dryRun = dryRun

			selected, err := selectRunWorkloadProfile(context.Background(), options, provider)
			if err != nil {
				t.Fatalf("multiKueue selection: %v", err)
			}
			if err := validateSelectedWorkloadProfileMode(selected.selectedWorkloadProfile, dryRun); err != nil {
				t.Fatalf("multiKueue mode validation: %v", err)
			}
			labels, annotations, err := stampSelectedWorkloadProfile(nil, nil, selected.selectedWorkloadProfile)
			if err != nil {
				t.Fatal(err)
			}
			if labels[workloadmeta.LabelProfile] != "research-profile" {
				t.Fatalf("profile labels=%#v", labels)
			}
			if len(annotations) != 3 ||
				annotations[workloadmeta.AnnotationTauClusterGeneration] != "11" ||
				annotations[workloadmeta.AnnotationWorkloadProfileName] != "research-profile" ||
				annotations[workloadmeta.AnnotationWorkloadProfileSetHash] == "" {
				t.Fatalf("profile annotations=%#v", annotations)
			}
		})
	}
}

func TestProfileRevisionAnnotationsReachRayJobAndManagedWorkflowRenders(t *testing.T) {
	t.Run("rayjob", func(t *testing.T) {
		dir := t.TempDir()
		script := filepath.Join(dir, "train.py")
		if err := os.WriteFile(script, []byte("print('train')\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		options := defaultRunDispatchOptions()
		options.engine = runconfig.EngineRayJob
		options.script = script
		options.image = "rayproject/ray:2.9.0"
		options.namespace = "alpha"
		options.team = "research"
		options.lane = "training"
		options.profileName = "research-profile"
		options.dryRun = "client"
		var err error
		options, err = selectRunWorkloadProfile(
			context.Background(),
			options,
			testRunProfileProvider(t, profile.ExecutionTargetSingleCluster, 1, 1),
		)
		if err != nil {
			t.Fatal(err)
		}
		request, err := newRunRayJobRequest(options, "revision-ray")
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if err := executeRunRayJob(context.Background(), &stdout, &stderr, &request, "tau run"); err != nil {
			t.Fatalf("RayJob render: %v\nstderr:\n%s", err, stderr.String())
		}
		assertProfileRevisionMetadata(t, stdout.String(), options.selectedWorkloadProfile)
	})

	t.Run("managed workflow", func(t *testing.T) {
		manifestPath := writeFinetuneManifest(t, `
schema_version: 1
name: revision-workflow
compute: { gpus: 1, workers: 1 }
runtime:
  pip: [torch]
`)
		options := defaultRunDispatchOptions()
		options.file = manifestPath
		options.mainScript = writeMainScript(t)
		options.namespace = "alpha"
		options.team = "research"
		options.lane = "training"
		options.profileName = "research-profile"
		options.dryRun = "client"
		var err error
		options, err = selectRunWorkloadProfile(
			context.Background(),
			options,
			testRunProfileProvider(t, profile.ExecutionTargetSingleCluster, 1, 1),
		)
		if err != nil {
			t.Fatal(err)
		}
		request, err := newRunManagedWorkflowRequest(options)
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if err := executeRunManagedWorkflow(context.Background(), &stdout, &stderr, &request, "tau run"); err != nil {
			t.Fatalf("managed workflow render: %v\nstderr:\n%s", err, stderr.String())
		}
		assertProfileRevisionMetadata(t, stdout.String(), options.selectedWorkloadProfile)
	})
}

func TestMultiKueueProfileRevisionAnnotationsReachRenderedJob(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "train.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	options := defaultRunDispatchOptions()
	options.engine = runconfig.EngineJob
	options.script = script
	options.image = "busybox:1.36"
	options.namespace = "alpha"
	options.team = "research"
	options.lane = "training"
	options.profileName = "research-profile"
	options.dryRun = "client"
	var err error
	options, err = selectRunWorkloadProfile(
		context.Background(),
		options,
		testRunProfileProvider(t, profile.ExecutionTargetMultiKueue, 1, 1),
	)
	if err != nil {
		t.Fatal(err)
	}
	request, err := newRunJobRequest(options, "multikueue-job")
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := executeRunJob(context.Background(), &stdout, &stderr, &request, "tau run"); err != nil {
		t.Fatalf("multiKueue Job render: %v\nstderr:\n%s", err, stderr.String())
	}
	assertProfileRevisionMetadata(t, stdout.String(), options.selectedWorkloadProfile)
}

func assertProfileRevisionMetadata(t *testing.T, rendered string, selected *selectedWorkloadProfile) {
	t.Helper()
	for _, want := range []string{
		workloadmeta.AnnotationTauClusterGeneration,
		workloadmeta.AnnotationWorkloadProfileSetHash,
		selected.Selection.ProfileSetHash,
		workloadmeta.AnnotationWorkloadProfileName,
		selected.Selection.Profile.Name,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("render missing full profile revision value %q:\n%s", want, rendered)
		}
	}
}

func writeOfflineSnapshotRun(t *testing.T, dir string) {
	t.Helper()
	script := filepath.Join(dir, "train.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	provider := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, 11)
	snapshot, err := profile.NewProfileSetSnapshot(11, []profile.ResolvedWorkloadProfile{provider})
	if err != nil {
		t.Fatal(err)
	}
	data, err := yaml.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "profiles.yaml"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	config := `name: offline
engine: job
entrypoint: train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 1
policy:
  profile: research-profile
  namespace: alpha
  team: research
  lane: training
  workload_profile_snapshot: profiles.yaml
`
	if err := os.WriteFile(filepath.Join(dir, "tau.yaml"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
}

func testRunProfileProvider(
	t *testing.T,
	target profile.ExecutionTarget,
	gpus, workers int32,
) *profile.Provider {
	t.Helper()
	resolved := testRunResolvedProfile(target, gpus, workers, 11)
	return testRunProviderForResolved(t, 11, resolved)
}

func testRunProviderForResolved(
	t *testing.T,
	generation int64,
	resolved profile.ResolvedWorkloadProfile,
) *profile.Provider {
	t.Helper()
	snapshot, err := profile.NewProfileSetSnapshot(generation, []profile.ResolvedWorkloadProfile{resolved})
	if err != nil {
		t.Fatal(err)
	}
	provider, err := profile.NewSnapshotProvider(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

func testRunResolvedProfile(
	target profile.ExecutionTarget,
	gpus, workers int32,
	generation int64,
) profile.ResolvedWorkloadProfile {
	placement := profile.PlacementUnconstrained
	if workers > 1 {
		placement = profile.PlacementSameNetworkDomain
	}
	return profile.ResolvedWorkloadProfile{
		WorkloadProfile: profile.WorkloadProfile{
			Name: "research-profile",
			Applicability: profile.ProfileApplicability{
				Namespaces: []string{"alpha"},
				Teams:      []string{"research"},
				Lanes:      []string{"training"},
			},
			GPUsPerWorker:     gpus,
			WorkerCount:       workers,
			Mode:              profile.ModeFixed,
			Placement:         placement,
			DefaultLocalQueue: "jobqueue",
			ExecutionTarget:   target,
			Priorities: profile.ProfilePriorities{
				WorkloadPriorityClassName: "tau-default",
				PodPriorityClassName:      "tau-default",
			},
		},
		LocalQueues: []profile.ResolvedLocalQueue{{
			Namespace: "alpha", Name: "jobqueue", ClusterQueue: "gpu-cq",
		}},
		ClusterQueues:           []string{"gpu-cq"},
		ResourceFlavors:         []string{"gpu"},
		WorkloadPriorityClasses: []string{"tau-default"},
		PodPriorityClasses:      []string{"tau-default"},
		Conditions: []metav1.Condition{{
			Type:               profile.ConditionReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: generation,
			Reason:             "Ready",
		}},
	}
}

func TestAwaitHotVolumeCapacity(t *testing.T) {
	withDeferral := func(deferred bool) unresolvedRunOptions {
		var o unresolvedRunOptions
		o.selectedWorkloadProfile = &selectedWorkloadProfile{Selection: profile.Selection{
			Profile:                   profile.ResolvedWorkloadProfile{WorkloadProfile: profile.WorkloadProfile{Name: "hot"}},
			HotVolumeCapacityDeferred: deferred,
		}}
		return o
	}

	var out bytes.Buffer
	calls := 0
	got, err := awaitHotVolumeCapacity(context.Background(), &out,
		func(_ context.Context, o unresolvedRunOptions) (unresolvedRunOptions, error) {
			calls++
			if !o.deferHotVolumeCapacity {
				t.Fatal("awaitHotVolumeCapacity() resolved without deferring capacity")
			}
			return withDeferral(calls < 3), nil
		}, unresolvedRunOptions{}, time.Minute, time.Millisecond)
	if err != nil || hotVolumeCapacityDeferred(got) || calls != 3 {
		t.Fatalf("awaitHotVolumeCapacity() = deferred %t, calls %d, error %v", hotVolumeCapacityDeferred(got), calls, err)
	}
	if strings.Count(out.String(), "waiting up to 1m0s for hot-volume capacity") != 1 {
		t.Fatalf("output = %q", out.String())
	}

	_, err = awaitHotVolumeCapacity(context.Background(), io.Discard,
		func(context.Context, unresolvedRunOptions) (unresolvedRunOptions, error) {
			return withDeferral(true), nil
		}, unresolvedRunOptions{}, 0, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), `workload profile "hot" still has no free hot-volume capacity`) {
		t.Fatalf("timeout error = %v", err)
	}

	_, err = awaitHotVolumeCapacity(context.Background(), io.Discard,
		func(context.Context, unresolvedRunOptions) (unresolvedRunOptions, error) {
			return unresolvedRunOptions{}, errors.New("does not authorize team")
		}, unresolvedRunOptions{}, time.Minute, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "does not authorize team") {
		t.Fatalf("resolution error = %v", err)
	}
}

func TestSelectedProfileAllowsGPUClassNarrowingForJobAndRayJob(t *testing.T) {
	resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 8, 1, 11)
	resolved.Name = "azure.research.large-memory.xl"
	resolved.Applicability.Lanes = []string{"large-memory"}
	resolved.Placement = profile.PlacementSameHost
	resolved.ResourceFlavors = []string{"nd-h200-v5-tas", "ndm-a100-v4-tas"}
	provider := testRunProviderForResolved(t, 11, resolved)

	t.Run("job propagates gpu-class nodeSelector", func(t *testing.T) {
		dir := t.TempDir()
		script := filepath.Join(dir, "train.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		options := defaultRunDispatchOptions()
		options.engine = runconfig.EngineJob
		options.script = script
		options.image = "busybox:1.36"
		options.namespace = "alpha"
		options.team = "research"
		options.lane = "large-memory"
		options.profileName = resolved.Name
		options.profileNameExplicit = true
		options.gpuClass = "  H200-141GB  "
		options.explicitPolicyFields = map[string]bool{"gpu_class": true}
		options.dryRun = "client"

		selected, err := selectRunWorkloadProfile(context.Background(), options, provider)
		if err != nil {
			t.Fatalf("selectRunWorkloadProfile: %v", err)
		}
		if selected.gpuClass != runtopology.GPUClassH200141GB {
			t.Fatalf("gpuClass = %q, want %q", selected.gpuClass, runtopology.GPUClassH200141GB)
		}
		request, err := newRunJobRequest(selected, "h200-job")
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if err := executeRunJob(context.Background(), &stdout, &stderr, &request, "tau run"); err != nil {
			t.Fatalf("Job render: %v\nstderr:\n%s", err, stderr.String())
		}
		var job batchv1.Job
		if err := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(stdout.Bytes()), 4096).Decode(&job); err != nil {
			t.Fatal(err)
		}
		if got := job.Spec.Template.Spec.NodeSelector[workloadmeta.NodeLabelGPUClass]; got != runtopology.GPUClassH200141GB {
			t.Fatalf("Job pod nodeSelector[%s] = %q, want %q", workloadmeta.NodeLabelGPUClass, got, runtopology.GPUClassH200141GB)
		}
		if got := job.Labels[workloadmeta.LabelGPUClass]; got != runtopology.GPUClassH200141GB {
			t.Fatalf("Job label[%s] = %q, want %q", workloadmeta.LabelGPUClass, got, runtopology.GPUClassH200141GB)
		}
	})

	t.Run("rayjob propagates gpu-class nodeSelector to workers only", func(t *testing.T) {
		dir := t.TempDir()
		script := filepath.Join(dir, "train.py")
		if err := os.WriteFile(script, []byte("print('train')\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		options := defaultRunDispatchOptions()
		options.engine = runconfig.EngineRayJob
		options.script = script
		options.image = "rayproject/ray:2.56.0"
		options.namespace = "alpha"
		options.team = "research"
		options.lane = "large-memory"
		options.profileName = resolved.Name
		options.profileNameExplicit = true
		options.gpuClass = "h200-141gb"
		options.explicitPolicyFields = map[string]bool{"gpu_class": true}
		options.dryRun = "client"

		selected, err := selectRunWorkloadProfile(context.Background(), options, provider)
		if err != nil {
			t.Fatalf("selectRunWorkloadProfile: %v", err)
		}
		request, err := newRunRayJobRequest(selected, "h200-ray")
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if err := executeRunRayJob(context.Background(), &stdout, &stderr, &request, "tau run"); err != nil {
			t.Fatalf("RayJob render: %v\nstderr:\n%s", err, stderr.String())
		}
		var doc map[string]any
		if err := yaml.Unmarshal(stdout.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		spec := doc["spec"].(map[string]any)
		cluster := spec["rayClusterSpec"].(map[string]any)
		headSpec := cluster["headGroupSpec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
		if headSelector, ok := headSpec["nodeSelector"].(map[string]any); ok {
			if _, exists := headSelector[workloadmeta.NodeLabelGPUClass]; exists {
				t.Fatalf("Ray head pod must not receive %s nodeSelector: %v", workloadmeta.NodeLabelGPUClass, headSelector)
			}
		}
		workers := cluster["workerGroupSpecs"].([]any)
		workerSpec := workers[0].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
		workerSelector, _ := workerSpec["nodeSelector"].(map[string]any)
		if got, _ := workerSelector[workloadmeta.NodeLabelGPUClass].(string); got != runtopology.GPUClassH200141GB {
			t.Fatalf("Ray worker nodeSelector[%s] = %q, want %q", workloadmeta.NodeLabelGPUClass, got, runtopology.GPUClassH200141GB)
		}
	})

	t.Run("any gpu_class is unconstrained", func(t *testing.T) {
		dir := t.TempDir()
		script := filepath.Join(dir, "train.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		options := defaultRunDispatchOptions()
		options.engine = runconfig.EngineJob
		options.script = script
		options.image = "busybox:1.36"
		options.namespace = "alpha"
		options.team = "research"
		options.lane = "large-memory"
		options.profileName = resolved.Name
		options.profileNameExplicit = true
		options.gpuClass = " ANY "
		options.explicitPolicyFields = map[string]bool{"gpu_class": true}
		options.dryRun = "client"

		selected, err := selectRunWorkloadProfile(context.Background(), options, provider)
		if err != nil {
			t.Fatalf("selectRunWorkloadProfile: %v", err)
		}
		if selected.gpuClass != "" {
			t.Fatalf("gpuClass = %q, want empty for any", selected.gpuClass)
		}
		request, err := newRunJobRequest(selected, "any-job")
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if err := executeRunJob(context.Background(), &stdout, &stderr, &request, "tau run"); err != nil {
			t.Fatalf("Job render: %v\nstderr:\n%s", err, stderr.String())
		}
		var job batchv1.Job
		if err := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(stdout.Bytes()), 4096).Decode(&job); err != nil {
			t.Fatal(err)
		}
		if got := job.Spec.Template.Spec.NodeSelector[workloadmeta.NodeLabelGPUClass]; got != "" {
			t.Fatalf("gpu_class=any added nodeSelector[%s] = %q", workloadmeta.NodeLabelGPUClass, got)
		}
	})
}

func TestSelectedProfileRejectsGPUClassOnCPUOnlyAndConflictingProfiles(t *testing.T) {
	cpuProfile := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 0, 1, 11)
	cpuProfile.Name = "cpu-profile"
	cpuProvider := testRunProviderForResolved(t, 11, cpuProfile)

	baseCPU := defaultRunDispatchOptions()
	baseCPU.engine = runconfig.EngineJob
	baseCPU.namespace = "alpha"
	baseCPU.team = "research"
	baseCPU.lane = "training"
	baseCPU.profileName = cpuProfile.Name
	baseCPU.profileNameExplicit = true

	rejected := baseCPU
	rejected.gpuClass = "h200-141gb"
	rejected.explicitPolicyFields = map[string]bool{"gpu_class": true}
	_, err := selectRunWorkloadProfile(context.Background(), rejected, cpuProvider)
	wantCPU := `policy.gpu_class "h200-141gb" cannot be used with CPU-only workload profile "cpu-profile"`
	if err == nil || !strings.Contains(err.Error(), wantCPU) {
		t.Fatalf("CPU profile error = %v, want containing %q", err, wantCPU)
	}

	unconstrained := baseCPU
	unconstrained.gpuClass = "any"
	unconstrained.explicitPolicyFields = map[string]bool{"gpu_class": true}
	selected, err := selectRunWorkloadProfile(context.Background(), unconstrained, cpuProvider)
	if err != nil {
		t.Fatalf("CPU profile with gpu_class=any: %v", err)
	}
	if selected.gpuClass != "" {
		t.Fatalf("gpuClass = %q, want empty", selected.gpuClass)
	}

	gpuProfile := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 8, 1, 11)
	gpuProfile.Name = "pinned-a100"
	gpuProfile.Applicability.Lanes = []string{"large-memory"}
	gpuProfile.NodeSelector = map[string]string{workloadmeta.NodeLabelGPUClass: runtopology.GPUClassA10080GB}
	gpuProvider := testRunProviderForResolved(t, 11, gpuProfile)

	conflict := defaultRunDispatchOptions()
	conflict.engine = runconfig.EngineJob
	conflict.namespace = "alpha"
	conflict.team = "research"
	conflict.lane = "large-memory"
	conflict.profileName = gpuProfile.Name
	conflict.profileNameExplicit = true
	conflict.gpuClass = runtopology.GPUClassH200141GB
	conflict.explicitPolicyFields = map[string]bool{"gpu_class": true}
	_, err = selectRunWorkloadProfile(context.Background(), conflict, gpuProvider)
	if err == nil || !strings.Contains(err.Error(), "conflicts with authoritative workload profile") {
		t.Fatalf("conflicting profile nodeSelector error = %v", err)
	}

	unsupported := conflict
	unsupported.gpuClass = "bogus-gpu"
	_, err = selectRunWorkloadProfile(context.Background(), unsupported, gpuProvider)
	if err == nil || !strings.Contains(err.Error(), "unsupported policy.gpu_class") {
		t.Fatalf("unsupported gpu_class error = %v", err)
	}

	emptySelectorProfile := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 8, 1, 11)
	emptySelectorProfile.Name = "pinned-empty"
	emptySelectorProfile.Applicability.Lanes = []string{"large-memory"}
	emptySelectorProfile.NodeSelector = map[string]string{workloadmeta.NodeLabelGPUClass: ""}
	emptySelectorProvider := testRunProviderForResolved(t, 11, emptySelectorProfile)

	emptyConflict := conflict
	emptyConflict.profileName = emptySelectorProfile.Name
	emptyConflict.gpuClass = runtopology.GPUClassH200141GB
	_, err = selectRunWorkloadProfile(context.Background(), emptyConflict, emptySelectorProvider)
	if err == nil || !strings.Contains(err.Error(), "conflicts with authoritative workload profile") {
		t.Fatalf("empty profile gpu-class nodeSelector accepted concrete gpu_class: %v", err)
	}

	emptyAnyConflict := emptyConflict
	emptyAnyConflict.gpuClass = runtopology.GPUClassAny
	_, err = selectRunWorkloadProfile(context.Background(), emptyAnyConflict, emptySelectorProvider)
	if err == nil || !strings.Contains(err.Error(), "conflicts with authoritative workload profile") {
		t.Fatalf("empty profile gpu-class nodeSelector accepted gpu_class=any: %v", err)
	}
}

func TestScopedProfileGPUClassCapabilityValidation(t *testing.T) {
	resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 8, 1, 11)
	resolved.Name = "azure.research.large-memory.xl"
	resolved.Applicability.Lanes = []string{"large-memory"}
	resolved.Applicability.Namespaces = []string{"ns-east", "ns-west"}
	resolved.Placement = profile.PlacementUnconstrained
	resolved.LocalQueues = []profile.ResolvedLocalQueue{
		{Namespace: "ns-east", Name: "research", ClusterQueue: "east-cq"},
		{Namespace: "ns-west", Name: "research", ClusterQueue: "west-cq"},
	}
	resolved.ClusterQueues = []string{"east-cq", "west-cq"}
	resolved.ResourceFlavors = []string{"nd-h200-v5", "ndm-a100-v4"}
	resolved.GPUClassCapabilities = []profile.ResolvedGPUClassCapability{
		{
			ClusterQueue: "east-cq",
			Resource:     "nvidia.com/gpu",
			GPUClasses:   []string{"H200-141GB", runtopology.GPUClassA10080GB},
			Flavors: []profile.ResolvedGPUClassFlavorCapability{
				{ResourceFlavor: "a100-pool", GPUClasses: []string{runtopology.GPUClassA10080GB}},
				{ResourceFlavor: "h200-upper-pool", GPUClasses: []string{"H200-141GB"}},
			},
		},
		{
			ClusterQueue: "east-cq",
			Resource:     "gpu.nvidia.com",
			GPUClasses:   []string{runtopology.GPUClassH10095GB},
			Flavors: []profile.ResolvedGPUClassFlavorCapability{
				{ResourceFlavor: "dra-h100-pool", GPUClasses: []string{runtopology.GPUClassH10095GB}},
			},
		},
		{
			ClusterQueue: "east-cq",
			Resource:     "nvidia.com/mig-1g.18gb",
			GPUClasses:   []string{runtopology.GPUClassH200141GB},
			Flavors: []profile.ResolvedGPUClassFlavorCapability{
				{ResourceFlavor: "mig-h200-pool", GPUClasses: []string{runtopology.GPUClassH200141GB}},
			},
		},
		{
			ClusterQueue: "east-cq",
			Resource:     "nvidia.com/mig-3g.71gb",
		},
		{
			ClusterQueue: "west-cq",
			Resource:     "nvidia.com/gpu",
			GPUClasses:   []string{runtopology.GPUClassH200141GB},
			Flavors: []profile.ResolvedGPUClassFlavorCapability{
				{ResourceFlavor: "west-h200-pool", GPUClasses: []string{runtopology.GPUClassH200141GB}},
			},
		},
	}

	baseOptions := func(namespace, gpuClass string) unresolvedRunOptions {
		o := defaultRunDispatchOptions()
		o.engine = runconfig.EngineJob
		o.namespace = namespace
		o.team = "research"
		o.lane = "large-memory"
		o.profileName = resolved.Name
		o.profileNameExplicit = true
		o.gpuClass = gpuClass
		o.explicitPolicyFields = map[string]bool{"gpu_class": strings.TrimSpace(gpuClass) != ""}
		return o
	}

	originalClient := newClusterProfileClient
	t.Cleanup(func() {
		newClusterProfileClient = originalClient
	})
	newClusterProfileClient = func(string) (dynamic.Interface, error) {
		return readyClusterProfileClientForProfiles(t, 11, false, resolved), nil
	}

	t.Run("researcher client validates using TauCluster capabilities without cluster-wide reads", func(t *testing.T) {
		opts := baseOptions("ns-east", runtopology.GPUClassA10080GB)
		opts.dryRun = "client"
		got, err := resolveClusterRunWorkloadProfile(context.Background(), opts)
		if err != nil {
			t.Fatalf("resolveClusterRunWorkloadProfile: %v", err)
		}
		if got.gpuClass != runtopology.GPUClassA10080GB {
			t.Fatalf("gpuClass = %q, want %q", got.gpuClass, runtopology.GPUClassA10080GB)
		}
	})

	t.Run("scopes capability check to the selected ClusterQueue and exact label value", func(t *testing.T) {
		got, err := resolveClusterRunWorkloadProfile(context.Background(), baseOptions("ns-west", runtopology.GPUClassH200141GB))
		if err != nil {
			t.Fatalf("ns-west h200-141gb: %v", err)
		}
		if got.gpuClass != runtopology.GPUClassH200141GB {
			t.Fatalf("gpuClass = %q, want %q", got.gpuClass, runtopology.GPUClassH200141GB)
		}

		_, err = resolveClusterRunWorkloadProfile(context.Background(), baseOptions("ns-east", runtopology.GPUClassH200141GB))
		if err == nil {
			t.Fatal("expected ns-east to reject h200-141gb when only H200-141GB and a100-80gb exist on east-cq")
		}
		for _, want := range []string{
			`policy.gpu_class "h200-141gb"`,
			`resource "nvidia.com/gpu"`,
			`ClusterQueue "east-cq"`,
			`H200-141GB, a100-80gb`,
		} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want containing %q", err.Error(), want)
			}
		}
	})

	t.Run("checks requested resource for DRA and MIG separately from nvidia.com/gpu", func(t *testing.T) {
		_, err := resolveClusterRunWorkloadProfile(context.Background(), baseOptions("ns-east", runtopology.GPUClassH10095GB))
		if err == nil || !strings.Contains(err.Error(), `resource "nvidia.com/gpu"`) {
			t.Fatalf("direct Job error = %v, want rejection for nvidia.com/gpu", err)
		}

		draRay := baseOptions("ns-east", runtopology.GPUClassH10095GB)
		draRay.engine = runconfig.EngineRayJob
		draRay.gpuResourceMode = "dra"
		if _, err := resolveClusterRunWorkloadProfile(context.Background(), draRay); err != nil {
			t.Fatalf("DRA RayJob with h100-95gb: %v", err)
		}

		migOK := baseOptions("ns-east", runtopology.GPUClassH200141GB)
		migOK.engine = runconfig.EngineRayJob
		migOK.gpuResourceMode = "mig"
		migOK.migProfile = "1g.18gb"
		if _, err := resolveClusterRunWorkloadProfile(context.Background(), migOK); err != nil {
			t.Fatalf("MIG 1g.18gb RayJob with h200-141gb: %v", err)
		}

		migMiss := baseOptions("ns-east", runtopology.GPUClassH200141GB)
		migMiss.engine = runconfig.EngineRayJob
		migMiss.gpuResourceMode = "mig"
		migMiss.migProfile = "3g.71gb"
		_, err = resolveClusterRunWorkloadProfile(context.Background(), migMiss)
		if err == nil || !strings.Contains(err.Error(), `resource "nvidia.com/mig-3g.71gb"`) ||
			!strings.Contains(err.Error(), "available "+workloadmeta.NodeLabelGPUClass+" values: none") {
			t.Fatalf("MIG 3g.71gb error = %v, want none available for nvidia.com/mig-3g.71gb", err)
		}
	})

	t.Run("resolves TAU_GPU_RESOURCE_MODE env default once for file workflows", func(t *testing.T) {
		t.Setenv("TAU_GPU_RESOURCE_MODE", "dra")

		draWorkflow := baseOptions("ns-east", runtopology.GPUClassH10095GB)
		draWorkflow.file = "workflow.yaml"
		draWorkflow.gpuResourceMode = ""
		got, err := resolveClusterRunWorkloadProfile(context.Background(), draWorkflow)
		if err != nil {
			t.Fatalf("file workflow with TAU_GPU_RESOURCE_MODE=dra and h100-95gb: %v", err)
		}
		if got.gpuResourceMode != "dra" {
			t.Fatalf("resolved gpuResourceMode = %q, want dra", got.gpuResourceMode)
		}

		dpOnlyWorkflow := baseOptions("ns-east", runtopology.GPUClassA10080GB)
		dpOnlyWorkflow.file = "workflow.yaml"
		dpOnlyWorkflow.gpuResourceMode = ""
		_, err = resolveClusterRunWorkloadProfile(context.Background(), dpOnlyWorkflow)
		if err == nil || !strings.Contains(err.Error(), `resource "gpu.nvidia.com"`) {
			t.Fatalf("file workflow with TAU_GPU_RESOURCE_MODE=dra and device-plugin-only a100-80gb error = %v", err)
		}
	})

	t.Run("preserves single-cluster submission when controller retains scale-to-zero flavor capability", func(t *testing.T) {
		scaleToZero := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 8, 1, 11)
		scaleToZero.Name = "unconstrained-scale-zero"
		scaleToZero.Placement = profile.PlacementUnconstrained
		scaleToZero.GPUClassCapabilities = []profile.ResolvedGPUClassCapability{{
			ClusterQueue: "gpu-cq",
			Resource:     "nvidia.com/gpu",
			GPUClasses:   []string{runtopology.GPUClassH200141GB},
		}}
		newClusterProfileClient = func(string) (dynamic.Interface, error) {
			return readyClusterProfileClientForProfiles(t, 11, false, scaleToZero), nil
		}
		t.Cleanup(func() {
			newClusterProfileClient = func(string) (dynamic.Interface, error) {
				return readyClusterProfileClientForProfiles(t, 11, false, resolved), nil
			}
		})

		opts := defaultRunDispatchOptions()
		opts.engine = runconfig.EngineJob
		opts.namespace = "alpha"
		opts.team = "research"
		opts.lane = "training"
		opts.profileName = scaleToZero.Name
		opts.profileNameExplicit = true
		opts.gpuClass = runtopology.GPUClassH200141GB
		opts.explicitPolicyFields = map[string]bool{"gpu_class": true}

		got, err := resolveClusterRunWorkloadProfile(context.Background(), opts)
		if err != nil {
			t.Fatalf("scale-to-zero resolveClusterRunWorkloadProfile: %v", err)
		}
		if got.gpuClass != runtopology.GPUClassH200141GB {
			t.Fatalf("gpuClass = %q, want %q", got.gpuClass, runtopology.GPUClassH200141GB)
		}
	})

	t.Run("retains gpu_class selector for MultiKueue profiles without manager GPU nodes", func(t *testing.T) {
		mk := testRunResolvedProfile(profile.ExecutionTargetMultiKueue, 8, 1, 11)
		mk.Name = "mk-large-memory"
		mk.Applicability.Lanes = []string{"large-memory"}
		newClusterProfileClient = func(string) (dynamic.Interface, error) {
			return readyClusterProfileClientForProfiles(t, 11, false, mk), nil
		}
		t.Cleanup(func() {
			newClusterProfileClient = func(string) (dynamic.Interface, error) {
				return readyClusterProfileClientForProfiles(t, 11, false, resolved), nil
			}
		})

		opts := defaultRunDispatchOptions()
		opts.engine = runconfig.EngineJob
		opts.namespace = "alpha"
		opts.team = "research"
		opts.lane = "large-memory"
		opts.profileName = mk.Name
		opts.profileNameExplicit = true
		opts.gpuClass = runtopology.GPUClassH200141GB
		opts.explicitPolicyFields = map[string]bool{"gpu_class": true}

		got, err := resolveClusterRunWorkloadProfile(context.Background(), opts)
		if err != nil {
			t.Fatalf("MultiKueue resolveClusterRunWorkloadProfile: %v", err)
		}
		if got.gpuClass != runtopology.GPUClassH200141GB {
			t.Fatalf("MultiKueue gpuClass = %q, want %q", got.gpuClass, runtopology.GPUClassH200141GB)
		}
	})

	t.Run("enforces capabilities in offline snapshot dry-run when published", func(t *testing.T) {
		dir := t.TempDir()
		snapshot, err := profile.NewProfileSetSnapshot(11, []profile.ResolvedWorkloadProfile{resolved})
		if err != nil {
			t.Fatal(err)
		}
		data, err := yaml.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		snapshotPath := filepath.Join(dir, "profiles.yaml")
		if err := os.WriteFile(snapshotPath, data, 0o644); err != nil {
			t.Fatal(err)
		}

		snapOK := baseOptions("ns-west", runtopology.GPUClassH200141GB)
		snapOK.dryRun = "client"
		snapOK.workloadProfileSnapshot = snapshotPath
		got, err := resolveSnapshotRunWorkloadProfile(context.Background(), snapOK)
		if err != nil {
			t.Fatalf("resolveSnapshotRunWorkloadProfile valid: %v", err)
		}
		if got.gpuClass != runtopology.GPUClassH200141GB {
			t.Fatalf("snapshot gpuClass = %q, want %q", got.gpuClass, runtopology.GPUClassH200141GB)
		}

		snapBad := baseOptions("ns-east", runtopology.GPUClassH200141GB)
		snapBad.dryRun = "client"
		snapBad.workloadProfileSnapshot = snapshotPath
		if _, err := resolveSnapshotRunWorkloadProfile(context.Background(), snapBad); err == nil {
			t.Fatal("expected offline snapshot dry-run to reject unavailable gpu_class")
		}
	})

	t.Run("passes verified capability into final queue validation for pool-named flavor while keeping pod selector and rejecting conflicts", func(t *testing.T) {
		dir := t.TempDir()
		script := filepath.Join(dir, "train.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		opts := baseOptions("ns-east", runtopology.GPUClassA10080GB)
		opts.script = script
		opts.image = "busybox:1.36"
		opts.dryRun = "client"

		selected, err := resolveClusterRunWorkloadProfile(context.Background(), opts)
		if err != nil {
			t.Fatalf("resolveClusterRunWorkloadProfile: %v", err)
		}
		request, err := newRunJobRequest(selected, "a100-pool-job")
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if err := executeRunJob(context.Background(), &stdout, &stderr, &request, "tau run"); err != nil {
			t.Fatalf("executeRunJob: %v\nstderr:\n%s", err, stderr.String())
		}
		var job batchv1.Job
		if err := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(stdout.Bytes()), 4096).Decode(&job); err != nil {
			t.Fatal(err)
		}
		if got := job.Spec.Template.Spec.NodeSelector[workloadmeta.NodeLabelGPUClass]; got != runtopology.GPUClassA10080GB {
			t.Fatalf("Job pod nodeSelector[%s] = %q, want %q", workloadmeta.NodeLabelGPUClass, got, runtopology.GPUClassA10080GB)
		}

		policy := selectedWorkloadProfileQueueValidationPolicy(selected.selectedWorkloadProfile, "")
		poolNamedRunner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "ns-east", "get", "localqueue.kueue.x-k8s.io", "research", "-o", "json"): `{"metadata":{"name":"research"},"spec":{"clusterQueue":"east-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "east-cq", "-o", "json"): `{
					"metadata":{"name":"east-cq"},
					"spec":{"resourceGroups":[{"flavors":[
						{"name":"a100-pool","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8"}]}
					]}]},
					"status":{"conditions":[{"type":"Active","status":"True"}]}
				}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "a100-pool", "-o", "json"): `{"metadata":{"name":"a100-pool"},"spec":{"nodeLabels":{"pool":"a100-pool"},"topologyName":"default-node-topology"}}`,
			},
			errors: map[string]error{},
		}
		if err := validateRenderedQueue(context.Background(), poolNamedRunner, "ns-east", stdout.Bytes(), jobrender.Options{}, policy); err != nil {
			t.Fatalf("final queue validation rejected pool-named flavor despite verified capability: %v", err)
		}

		conflictingRunner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "ns-east", "get", "localqueue.kueue.x-k8s.io", "research", "-o", "json"): `{"metadata":{"name":"research"},"spec":{"clusterQueue":"east-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "east-cq", "-o", "json"): `{
					"metadata":{"name":"east-cq"},
					"spec":{"resourceGroups":[{"flavors":[
						{"name":"h200-pool","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8"}]}
					]}]},
					"status":{"conditions":[{"type":"Active","status":"True"}]}
				}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "h200-pool", "-o", "json"): fmt.Sprintf(
					`{"metadata":{"name":"h200-pool"},"spec":{"nodeLabels":{"pool":"h200-pool",%q:%q},"topologyName":"default-node-topology"}}`,
					workloadmeta.NodeLabelGPUClass,
					runtopology.GPUClassH200141GB,
				),
				fakeRawKey("-n", "ns-east", "get", "localqueues.kueue.x-k8s.io", "-o", "json"): `{"items":[]}`,
			},
			errors: map[string]error{},
		}
		if err := validateRenderedQueue(context.Background(), conflictingRunner, "ns-east", stdout.Bytes(), jobrender.Options{}, policy); err == nil {
			t.Fatal("expected final queue validation to reject conflicting flavor gpu-class label")
		}
	})

	t.Run("does not treat unobserved verified workspace backing ClusterQueue as known empty on global profile", func(t *testing.T) {
		globalProfile := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 8, 1, 11)
		globalProfile.Name = "global-gpu"
		globalProfile.Applicability.Namespaces = nil
		globalProfile.DefaultLocalQueue = "jobqueue"
		globalProfile.LocalQueues = []profile.ResolvedLocalQueue{
			{Namespace: "shared", Name: "jobqueue", ClusterQueue: "shared-cq"},
		}
		globalProfile.ClusterQueues = []string{"shared-cq"}
		globalProfile.GPUClassCapabilities = []profile.ResolvedGPUClassCapability{
			{
				ClusterQueue: "shared-cq",
				Resource:     "nvidia.com/gpu",
				GPUClasses:   []string{runtopology.GPUClassH200141GB},
			},
		}
		provider := testRunProviderForResolved(t, 11, globalProfile)

		workspace := readyWorkspace()
		workspace.Spec.TeamRef = &tauworkspace.ClusterObjectReference{Name: "research"}
		workspace.Spec.Queue = "jobqueue"
		workspace.Status.Target.ResolvedNamespace = "alpha"
		workspace.Status.Queue = tauworkspace.WorkspaceQueueStatus{
			LocalQueue:   "jobqueue",
			ClusterQueue: "tau-ws-sample",
		}
		opts, err := applyWorkspaceDefaults(defaultRunDispatchOptions(), workspace, "train")
		if err != nil {
			t.Fatal(err)
		}
		opts.engine = runconfig.EngineJob
		opts.team = "research"
		opts.lane = "training"
		opts.profileName = globalProfile.Name
		opts.profileNameExplicit = true
		opts.gpuClass = runtopology.GPUClassA10080GB
		opts.explicitPolicyFields = map[string]bool{"gpu_class": true}

		got, err := selectRunWorkloadProfile(context.Background(), opts, provider)
		if err != nil {
			t.Fatalf("selectRunWorkloadProfile rejected supported gpu_class on unobserved workspace ClusterQueue: %v", err)
		}
		if got.selectedWorkloadProfile == nil || got.selectedWorkloadProfile.ClusterQueue != "tau-ws-sample" {
			t.Fatalf("selectedWorkloadProfile = %#v, want ClusterQueue tau-ws-sample", got.selectedWorkloadProfile)
		}
		if got.gpuClass != runtopology.GPUClassA10080GB {
			t.Fatalf("gpuClass = %q, want %q", got.gpuClass, runtopology.GPUClassA10080GB)
		}
	})

	t.Run("carries MultiKueue execution target into final queue validation for unlabeled manager quota flavor", func(t *testing.T) {
		dir := t.TempDir()
		script := filepath.Join(dir, "train.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		mk := testRunResolvedProfile(profile.ExecutionTargetMultiKueue, 8, 1, 11)
		mk.Name = "mk-large-memory"
		mk.Applicability.Lanes = []string{"large-memory"}
		mk.Placement = profile.PlacementUnconstrained
		provider := testRunProviderForResolved(t, 11, mk)

		opts := defaultRunDispatchOptions()
		opts.engine = runconfig.EngineJob
		opts.namespace = "alpha"
		opts.team = "research"
		opts.lane = "large-memory"
		opts.profileName = mk.Name
		opts.profileNameExplicit = true
		opts.gpuClass = runtopology.GPUClassH200141GB
		opts.explicitPolicyFields = map[string]bool{"gpu_class": true}
		opts.script = script
		opts.image = "busybox:1.36"
		opts.dryRun = "client"

		selected, err := selectRunWorkloadProfile(context.Background(), opts, provider)
		if err != nil {
			t.Fatalf("selectRunWorkloadProfile: %v", err)
		}
		request, err := newRunJobRequest(selected, "mk-h200-job")
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if err := executeRunJob(context.Background(), &stdout, &stderr, &request, "tau run"); err != nil {
			t.Fatalf("executeRunJob: %v\nstderr:\n%s", err, stderr.String())
		}
		var job batchv1.Job
		if err := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(stdout.Bytes()), 4096).Decode(&job); err != nil {
			t.Fatal(err)
		}
		if got := job.Spec.Template.Spec.NodeSelector[workloadmeta.NodeLabelGPUClass]; got != runtopology.GPUClassH200141GB {
			t.Fatalf("MultiKueue Job nodeSelector[%s] = %q, want %q", workloadmeta.NodeLabelGPUClass, got, runtopology.GPUClassH200141GB)
		}

		policy := selectedWorkloadProfileQueueValidationPolicy(selected.selectedWorkloadProfile, "")
		if policy.ExecutionTarget != profile.ExecutionTargetMultiKueue {
			t.Fatalf("policy.ExecutionTarget = %q, want %q", policy.ExecutionTarget, profile.ExecutionTargetMultiKueue)
		}

		managerRunner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "alpha", "get", "localqueue.kueue.x-k8s.io", "jobqueue", "-o", "json"): `{"metadata":{"name":"jobqueue"},"spec":{"clusterQueue":"gpu-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "gpu-cq", "-o", "json"): `{
					"metadata":{"name":"gpu-cq"},
					"spec":{"resourceGroups":[{"coveredResources":["nvidia.com/gpu"],"flavors":[
						{"name":"manager-default","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8"}]}
					]}]},
					"status":{"conditions":[{"type":"Active","status":"True"}]}
				}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "manager-default", "-o", "json"): `{"metadata":{"name":"manager-default"},"spec":{"nodeLabels":{},"topologyName":"default-node-topology"}}`,
			},
			errors: map[string]error{},
		}
		if err := validateRenderedQueue(context.Background(), managerRunner, "alpha", stdout.Bytes(), jobrender.Options{}, policy); err != nil {
			t.Fatalf("MultiKueue final validation rejected unlabeled manager quota flavor: %v", err)
		}

		conflictingManagerRunner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "alpha", "get", "localqueue.kueue.x-k8s.io", "jobqueue", "-o", "json"): `{"metadata":{"name":"jobqueue"},"spec":{"clusterQueue":"gpu-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "gpu-cq", "-o", "json"): `{
					"metadata":{"name":"gpu-cq"},
					"spec":{"resourceGroups":[{"coveredResources":["nvidia.com/gpu"],"flavors":[
						{"name":"manager-a100","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8"}]}
					]}]},
					"status":{"conditions":[{"type":"Active","status":"True"}]}
				}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "manager-a100", "-o", "json"): fmt.Sprintf(
					`{"metadata":{"name":"manager-a100"},"spec":{"nodeLabels":{%q:%q},"topologyName":"default-node-topology"}}`,
					workloadmeta.NodeLabelGPUClass,
					runtopology.GPUClassA10080GB,
				),
				fakeRawKey("-n", "alpha", "get", "localqueues.kueue.x-k8s.io", "-o", "json"): `{"items":[]}`,
			},
			errors: map[string]error{},
		}
		if err := validateRenderedQueue(context.Background(), conflictingManagerRunner, "alpha", stdout.Bytes(), jobrender.Options{}, policy); err == nil {
			t.Fatal("expected MultiKueue final validation to reject explicit conflicting manager flavor label")
		}
	})

	t.Run("allows scaled-to-zero unobserved pool-named flavor through profile selection and final validation", func(t *testing.T) {
		dir := t.TempDir()
		script := filepath.Join(dir, "train.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		zeroPool := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 8, 1, 11)
		zeroPool.Name = "pool-scale-zero"
		zeroPool.Placement = profile.PlacementUnconstrained
		zeroPool.GPUClassCapabilities = []profile.ResolvedGPUClassCapability{{
			ClusterQueue: "gpu-cq",
			Resource:     "nvidia.com/gpu",
			Flavors: []profile.ResolvedGPUClassFlavorCapability{
				{ResourceFlavor: "a100-pool", Unobserved: true},
			},
		}}
		provider := testRunProviderForResolved(t, 11, zeroPool)

		opts := defaultRunDispatchOptions()
		opts.engine = runconfig.EngineJob
		opts.namespace = "alpha"
		opts.team = "research"
		opts.lane = "training"
		opts.profileName = zeroPool.Name
		opts.profileNameExplicit = true
		opts.gpuClass = runtopology.GPUClassA10080GB
		opts.explicitPolicyFields = map[string]bool{"gpu_class": true}
		opts.script = script
		opts.image = "busybox:1.36"
		opts.dryRun = "client"

		selected, err := selectRunWorkloadProfile(context.Background(), opts, provider)
		if err != nil {
			t.Fatalf("selectRunWorkloadProfile(unobserved scale-to-zero pool): %v", err)
		}
		request, err := newRunJobRequest(selected, "a100-scaleup-job")
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if err := executeRunJob(context.Background(), &stdout, &stderr, &request, "tau run"); err != nil {
			t.Fatalf("executeRunJob: %v\nstderr:\n%s", err, stderr.String())
		}
		policy := selectedWorkloadProfileQueueValidationPolicy(selected.selectedWorkloadProfile, "")
		runner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "alpha", "get", "localqueue.kueue.x-k8s.io", "jobqueue", "-o", "json"): `{"metadata":{"name":"jobqueue"},"spec":{"clusterQueue":"gpu-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "gpu-cq", "-o", "json"): `{
					"metadata":{"name":"gpu-cq"},
					"spec":{"resourceGroups":[{"coveredResources":["nvidia.com/gpu"],"flavors":[
						{"name":"a100-pool","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8"}]}
					]}]},
					"status":{"conditions":[{"type":"Active","status":"True"}]}
				}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "a100-pool", "-o", "json"): `{"metadata":{"name":"a100-pool"},"spec":{"nodeLabels":{"pool":"a100-pool"},"topologyName":"default-node-topology"}}`,
			},
			errors: map[string]error{},
		}
		if err := validateRenderedQueue(context.Background(), runner, "alpha", stdout.Bytes(), jobrender.Options{}, policy); err != nil {
			t.Fatalf("final queue validation rejected scaled-to-zero unobserved pool flavor: %v", err)
		}
	})

	t.Run("checks requested CPU group for Jobs with cpu+memory while direct GPU-only Jobs ignore unrequested CPU group", func(t *testing.T) {
		dir := t.TempDir()
		script := filepath.Join(dir, "train.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\necho train\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		splitProfile := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, 11)
		splitProfile.Name = "split-groups"
		splitProfile.Applicability.Lanes = []string{"large-memory"}
		splitProfile.Placement = profile.PlacementUnconstrained
		splitProfile.GPUClassCapabilities = []profile.ResolvedGPUClassCapability{{
			ClusterQueue: "gpu-cq",
			Resource:     "nvidia.com/gpu",
			GPUClasses:   []string{runtopology.GPUClassA10080GB, runtopology.GPUClassH200141GB},
			Flavors: []profile.ResolvedGPUClassFlavorCapability{
				{ResourceFlavor: "shared-gpu", GPUClasses: []string{runtopology.GPUClassA10080GB, runtopology.GPUClassH200141GB}},
			},
		}}
		provider := testRunProviderForResolved(t, 11, splitProfile)

		splitQueueRunner := &fakeRawRunner{
			outputs: map[string]string{
				fakeRawKey("-n", "alpha", "get", "localqueue.kueue.x-k8s.io", "jobqueue", "-o", "json"): `{"metadata":{"name":"jobqueue"},"spec":{"clusterQueue":"gpu-cq"}}`,
				fakeRawKey("get", "clusterqueue.kueue.x-k8s.io", "gpu-cq", "-o", "json"): `{
					"metadata":{"name":"gpu-cq"},
					"spec":{"resourceGroups":[
						{"coveredResources":["cpu","memory"],"flavors":[
							{"name":"cpu-a100-only","resources":[
								{"name":"cpu","nominalQuota":"64"},
								{"name":"memory","nominalQuota":"256Gi"}
							]}
						]},
						{"coveredResources":["nvidia.com/gpu"],"flavors":[
							{"name":"shared-gpu","resources":[
								{"name":"nvidia.com/gpu","nominalQuota":"16"}
							]}
						]}
					]},
					"status":{"conditions":[{"type":"Active","status":"True"}]}
				}`,
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "cpu-a100-only", "-o", "json"): fmt.Sprintf(
					`{"metadata":{"name":"cpu-a100-only"},"spec":{"nodeLabels":{%q:%q}}}`,
					workloadmeta.NodeLabelGPUClass,
					runtopology.GPUClassA10080GB,
				),
				fakeRawKey("get", "resourceflavor.kueue.x-k8s.io", "shared-gpu", "-o", "json"): `{"metadata":{"name":"shared-gpu"},"spec":{"nodeLabels":{},"topologyName":"default-node-topology"}}`,
				fakeRawKey("-n", "alpha", "get", "localqueues.kueue.x-k8s.io", "-o", "json"):   `{"items":[]}`,
			},
			errors: map[string]error{},
		}

		// Direct GPU-only H200 Job (no cpu/memory requested) ignores the separate CPU group.
		directOpts := defaultRunDispatchOptions()
		directOpts.engine = runconfig.EngineJob
		directOpts.namespace = "alpha"
		directOpts.team = "research"
		directOpts.lane = "large-memory"
		directOpts.profileName = splitProfile.Name
		directOpts.profileNameExplicit = true
		directOpts.gpuClass = runtopology.GPUClassH200141GB
		directOpts.explicitPolicyFields = map[string]bool{"gpu_class": true}
		directOpts.script = script
		directOpts.image = "busybox:1.36"
		directOpts.dryRun = "client"

		selectedDirect, err := selectRunWorkloadProfile(context.Background(), directOpts, provider)
		if err != nil {
			t.Fatalf("selectRunWorkloadProfile(direct): %v", err)
		}
		directReq, err := newRunJobRequest(selectedDirect, "direct-h200-only")
		if err != nil {
			t.Fatal(err)
		}
		var directOut, directErr bytes.Buffer
		if err := executeRunJob(context.Background(), &directOut, &directErr, &directReq, "tau run"); err != nil {
			t.Fatalf("executeRunJob(direct): %v", err)
		}
		policy := selectedWorkloadProfileQueueValidationPolicy(selectedDirect.selectedWorkloadProfile, "")
		if err := validateRenderedQueue(context.Background(), splitQueueRunner, "alpha", directOut.Bytes(), jobrender.Options{}, policy); err != nil {
			t.Fatalf("direct GPU-only H200 Job should ignore unrequested CPU group: %v", err)
		}

		// Job that requests cpu and memory (as managed Jobs do) must be rejected when CPU group only allows A100.
		withCPUOpts := directOpts
		withCPUOpts.cpuRequest = "4"
		withCPUOpts.memoryRequest = "16Gi"
		selectedWithCPU, err := selectRunWorkloadProfile(context.Background(), withCPUOpts, provider)
		if err != nil {
			t.Fatalf("selectRunWorkloadProfile(with cpu+mem): %v", err)
		}
		cpuReq, err := newRunJobRequest(selectedWithCPU, "managed-h200-cpu-mem")
		if err != nil {
			t.Fatal(err)
		}
		var cpuOut, cpuErr bytes.Buffer
		if err := executeRunJob(context.Background(), &cpuOut, &cpuErr, &cpuReq, "tau run"); err != nil {
			t.Fatalf("executeRunJob(with cpu+mem): %v", err)
		}
		if err := validateRenderedQueue(context.Background(), splitQueueRunner, "alpha", cpuOut.Bytes(), jobrender.Options{}, policy); err == nil {
			t.Fatal("expected H200 Job requesting cpu+memory to be rejected when the only CPU flavor requires A100")
		}
	})
}
