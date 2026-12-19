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

	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/cli/internal/workspaceconnection"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/runconfig"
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
	managedManifest := writeFinetuneManifest(t, `
schema_version: 1
name: cap-workflow
compute: { gpus: 1, workers: 1 }
runtime:
  pip: [torch]
`)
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
		{name: "managed workflow requires profile", change: func(o *unresolvedRunOptions, _ *unstructured.Unstructured) { o.file = managedManifest }, want: "no ready workload profile"},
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
		{"node selector", func(o *unresolvedRunOptions) { o.nodeSelectors = []string{"gpu=other"} }, "policy.node_selector"},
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

func TestRunSelectionUsesWorkerCountToDisambiguate(t *testing.T) {
	xl := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 8, 1, 11)
	xl.Name = "azure.research.large-memory.xl"
	xl.Applicability.Namespaces = []string{"research"}
	xl.Applicability.Teams = []string{"research"}
	xl.Applicability.Lanes = []string{"large-memory"}
	xl.Placement = profile.PlacementSameHost
	xl.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace: "research", Name: "jobqueue", ClusterQueue: "gpu-cq",
	}}
	twoNode := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 8, 2, 11)
	twoNode.Name = "azure.research.large-memory.2node"
	twoNode.Applicability.Namespaces = []string{"research"}
	twoNode.Applicability.Teams = []string{"research"}
	twoNode.Applicability.Lanes = []string{"large-memory"}
	twoNode.Placement = profile.PlacementSameNetworkDomain
	twoNode.LocalQueues = []profile.ResolvedLocalQueue{{
		Namespace: "research", Name: "jobqueue", ClusterQueue: "gpu-cq",
	}}
	snapshot, err := profile.NewProfileSetSnapshot(11, []profile.ResolvedWorkloadProfile{twoNode, xl})
	if err != nil {
		t.Fatal(err)
	}
	provider, err := profile.NewSnapshotProvider(snapshot)
	if err != nil {
		t.Fatal(err)
	}

	baseOptions := func() unresolvedRunOptions {
		options := defaultRunDispatchOptions()
		options.namespace = "research"
		options.team = "research"
		options.lane = "large-memory"
		return options
	}

	t.Run("direct job defaults to single-node profile when execution.nodes is omitted", func(t *testing.T) {
		options := baseOptions()
		options.engine = runconfig.EngineJob
		gpus := 8
		options.jobGPUs = &gpus
		options.jobGPUsExplicit = true
		got, err := selectRunWorkloadProfile(context.Background(), options, provider)
		if err != nil {
			t.Fatalf("selectRunWorkloadProfile: %v", err)
		}
		if got.profileName != xl.Name || got.nodes != 1 {
			t.Fatalf("selected = %q (nodes=%d), want %q (nodes=1)", got.profileName, got.nodes, xl.Name)
		}
	})

	t.Run("torchrun direct job omitting execution.nodes still selects sole multi-node profile", func(t *testing.T) {
		onlyTwoNodeSnapshot, err := profile.NewProfileSetSnapshot(11, []profile.ResolvedWorkloadProfile{twoNode})
		if err != nil {
			t.Fatal(err)
		}
		onlyTwoNodeProvider, err := profile.NewSnapshotProvider(onlyTwoNodeSnapshot)
		if err != nil {
			t.Fatal(err)
		}
		options := baseOptions()
		options.engine = runconfig.EngineJob
		options.launcher = "torchrun"
		gpus := 8
		options.jobGPUs = &gpus
		options.jobGPUsExplicit = true
		got, err := selectRunWorkloadProfile(context.Background(), options, onlyTwoNodeProvider)
		if err != nil {
			t.Fatalf("selectRunWorkloadProfile(sole 2-node): %v", err)
		}
		if got.profileName != twoNode.Name || got.nodes != 2 {
			t.Fatalf("selected = %q (nodes=%d), want %q (nodes=2)", got.profileName, got.nodes, twoNode.Name)
		}
	})

	t.Run("direct job without torchrun keeps deferred single-node profile eligible when two-node profile is ready", func(t *testing.T) {
		xlDeferred := hotVolumeCapacityDeferredProfile(xl, 11)
		deferredProvider := clusterProfileProviderWithConditions(t, 11, twoNode, xlDeferred)

		for _, tc := range []struct {
			name   string
			mutate func(*unresolvedRunOptions)
		}{
			{name: "without torchrun", mutate: func(*unresolvedRunOptions) {}},
			{name: "torchrun with metrics offload", mutate: func(o *unresolvedRunOptions) {
				o.launcher = "torchrun"
				o.metricsOffloadEnabled = true
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				options := baseOptions()
				options.engine = runconfig.EngineJob
				gpus := 8
				options.jobGPUs = &gpus
				options.jobGPUsExplicit = true
				options.deferHotVolumeCapacity = true
				tc.mutate(&options)
				got, err := selectRunWorkloadProfile(context.Background(), options, deferredProvider)
				if err != nil {
					t.Fatalf("selectRunWorkloadProfile: %v", err)
				}
				if got.profileName != xl.Name || got.nodes != 1 || !hotVolumeCapacityDeferred(got) {
					t.Fatalf("selected = %q (nodes=%d, deferred=%t), want %q (nodes=1, deferred=true)", got.profileName, got.nodes, hotVolumeCapacityDeferred(got), xl.Name)
				}
			})
		}

		onlyTwoNodeProvider := clusterProfileProviderWithConditions(t, 11, twoNode)
		options := baseOptions()
		options.engine = runconfig.EngineJob
		gpus := 8
		options.jobGPUs = &gpus
		options.jobGPUsExplicit = true
		_, err := selectRunWorkloadProfile(context.Background(), options, onlyTwoNodeProvider)
		if err == nil || !strings.Contains(err.Error(), "workerCount=1") || !strings.Contains(err.Error(), twoNode.Name) {
			t.Fatalf("non-torchrun sole 2-node error = %v", err)
		}
	})

	t.Run("direct job disambiguates by explicit execution.nodes", func(t *testing.T) {
		for _, tc := range []struct {
			nodes int
			want  string
		}{
			{nodes: 1, want: xl.Name},
			{nodes: 2, want: twoNode.Name},
		} {
			options := baseOptions()
			options.engine = runconfig.EngineJob
			gpus := 8
			options.jobGPUs = &gpus
			options.jobGPUsExplicit = true
			options.nodes = tc.nodes
			options.nodesExplicit = true
			got, err := selectRunWorkloadProfile(context.Background(), options, provider)
			if err != nil {
				t.Fatalf("select with nodes=%d: %v", tc.nodes, err)
			}
			if got.profileName != tc.want || got.nodes != tc.nodes {
				t.Fatalf("select with nodes=%d = %q (nodes=%d), want %q", tc.nodes, got.profileName, got.nodes, tc.want)
			}
		}
	})

	t.Run("direct job reports worker count mismatch for unmatched execution.nodes", func(t *testing.T) {
		options := baseOptions()
		options.engine = runconfig.EngineJob
		gpus := 8
		options.jobGPUs = &gpus
		options.jobGPUsExplicit = true
		options.nodes = 4
		options.nodesExplicit = true
		_, err := selectRunWorkloadProfile(context.Background(), options, provider)
		if err == nil ||
			!strings.Contains(err.Error(), "workerCount=4") ||
			!strings.Contains(err.Error(), "azure.research.large-memory.2node (workerCount=2)") ||
			!strings.Contains(err.Error(), "azure.research.large-memory.xl (workerCount=1)") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("explicit named profile preserves cardinality conflict error", func(t *testing.T) {
		options := baseOptions()
		options.engine = runconfig.EngineJob
		options.profileName = twoNode.Name
		options.profileNameExplicit = true
		gpus := 8
		options.jobGPUs = &gpus
		options.jobGPUsExplicit = true
		options.nodes = 1
		options.nodesExplicit = true
		_, err := selectRunWorkloadProfile(context.Background(), options, provider)
		if err == nil || !strings.Contains(err.Error(), "execution.nodes=1 conflicts with authoritative workload profile") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("direct rayjob disambiguates by explicit compute.workers", func(t *testing.T) {
		for _, tc := range []struct {
			workers int
			want    string
		}{
			{workers: 1, want: xl.Name},
			{workers: 2, want: twoNode.Name},
		} {
			options := baseOptions()
			options.engine = runconfig.EngineRayJob
			options.gpusPerWorker = 8
			options.gpusPerWorkerExplicit = true
			options.workers = tc.workers
			options.workersExplicit = true
			got, err := selectRunWorkloadProfile(context.Background(), options, provider)
			if err != nil {
				t.Fatalf("select rayjob with workers=%d: %v", tc.workers, err)
			}
			if got.profileName != tc.want || got.workers != tc.workers {
				t.Fatalf("select rayjob with workers=%d = %q (workers=%d), want %q", tc.workers, got.profileName, got.workers, tc.want)
			}
		}

		ambiguous := baseOptions()
		ambiguous.engine = runconfig.EngineRayJob
		ambiguous.gpusPerWorker = 8
		ambiguous.gpusPerWorkerExplicit = true
		_, err := selectRunWorkloadProfile(context.Background(), ambiguous, provider)
		if err == nil || !strings.Contains(err.Error(), "multiple ready workload profiles") {
			t.Fatalf("rayjob without explicit workers error = %v", err)
		}
	})

	t.Run("managed workflow disambiguates by manifest effective GPU and worker counts", func(t *testing.T) {
		for _, tc := range []struct {
			workers int
			want    string
		}{
			{workers: 1, want: xl.Name},
			{workers: 2, want: twoNode.Name},
		} {
			manifestPath := writeFinetuneManifest(t, fmt.Sprintf(`
schema_version: 1
name: wf-%d
compute: { gpus: 8, workers: %d }
runtime:
  pip: [torch]
`, tc.workers, tc.workers))
			options := baseOptions()
			options.file = manifestPath
			options.workers = tc.workers
			options.workersExplicit = true
			got, err := selectRunWorkloadProfile(context.Background(), options, provider)
			if err != nil {
				t.Fatalf("select managed workflow with workers=%d: %v", tc.workers, err)
			}
			if got.profileName != tc.want || got.workers != tc.workers || got.gpusPerWorker != 8 {
				t.Fatalf("select managed workflow with workers=%d = %q (workers=%d, gpus=%d), want %q", tc.workers, got.profileName, got.workers, got.gpusPerWorker, tc.want)
			}
		}

		// Wrapper specifies compute.workers=1 while only the manifest specifies gpus=8.
		// Must not select a 1-worker/4-GPU profile over a 2-worker/8-GPU profile.
		fourGPU := xl
		fourGPU.Name = "azure.research.large-memory.4gpu"
		fourGPU.GPUsPerWorker = 4
		incompatibleProvider := clusterProfileProviderWithConditions(t, 11, fourGPU, twoNode)
		wrapperManifest := writeFinetuneManifest(t, `
schema_version: 1
name: wf-wrapper-8gpu
compute: { gpus: 8 }
runtime:
  pip: [torch]
`)
		options := baseOptions()
		options.file = wrapperManifest
		options.workers = 1
		options.workersExplicit = true
		_, err := selectRunWorkloadProfile(context.Background(), options, incompatibleProvider)
		if err == nil ||
			!strings.Contains(err.Error(), "gpusPerWorker=8, workerCount=1") ||
			!strings.Contains(err.Error(), fourGPU.Name) ||
			!strings.Contains(err.Error(), twoNode.Name) {
			t.Fatalf("wrapper manifest mismatch error = %v", err)
		}

		// Named profile with incompatible GPU count is rejected before submission/deletion.
		options.profileName = fourGPU.Name
		options.profileNameExplicit = true
		_, err = selectRunWorkloadProfile(context.Background(), options, incompatibleProvider)
		if err == nil || !strings.Contains(err.Error(), `compute.gpus=8 conflicts with authoritative workload profile`) {
			t.Fatalf("named profile manifest mismatch error = %v", err)
		}
	})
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
	changed.LocalQueues[0].ClusterQueue = "next-cq"
	changed.ClusterQueues = []string{"next-cq"}
	refreshed, err := selectRunWorkloadProfile(
		context.Background(),
		first,
		testRunProviderForResolved(t, 12, changed),
	)
	if err != nil {
		t.Fatalf("refresh treated prior profile values as explicit config: %v", err)
	}
	if refreshed.queue != "next-queue" || refreshed.mode != profile.ModeElastic ||
		refreshed.jobGPUs == nil || *refreshed.jobGPUs != 2 ||
		refreshed.selectedWorkloadProfile == nil ||
		refreshed.selectedWorkloadProfile.ClusterQueue != "next-cq" {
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

func TestAwaitHotVolumeCapacityKeepsPreflightProfileSelected(t *testing.T) {
	const generation int64 = 11
	newPair := func() (profile.ResolvedWorkloadProfile, profile.ResolvedWorkloadProfile) {
		return testSingleAndTwoNodeLargeMemoryProfiles(generation, "research", "gpu-cq")
	}

	baseInput := func() unresolvedRunOptions {
		options := defaultRunDispatchOptions()
		options.engine = runconfig.EngineJob
		options.launcher = "torchrun"
		options.script = "train.py"
		options.namespace = "research"
		options.team = "research"
		options.lane = "large-memory"
		gpus := 8
		options.jobGPUs = &gpus
		options.jobGPUsExplicit = true
		options.deferHotVolumeCapacity = true
		return options
	}

	t.Run("preflight single-worker profile stays selected when two-worker profile becomes ready first", func(t *testing.T) {
		xlReady, twoNodeReady := newPair()
		seq := twoNodeBecomesReadyFirstSequence(generation, xlReady, twoNodeReady)

		input := baseInput()
		preflightProvider := clusterProfileProviderWithConditions(t, generation, seq[0]...)
		preflight, err := selectRunWorkloadProfile(context.Background(), input, preflightProvider)
		if err != nil {
			t.Fatalf("preflight selectRunWorkloadProfile: %v", err)
		}
		if preflight.profileName != xlReady.Name || !hotVolumeCapacityDeferred(preflight) {
			t.Fatalf("preflight = %q (deferred=%t), want %q (deferred=true)", preflight.profileName, hotVolumeCapacityDeferred(preflight), xlReady.Name)
		}

		resolve, polls := sequentialProfileResolver(t, generation, seq[1:]...)
		var out bytes.Buffer
		got, err := awaitHotVolumeCapacity(
			context.Background(),
			&out,
			resolve,
			pinDeferredWorkloadProfile(input, preflight),
			time.Minute,
			time.Millisecond,
		)
		if err != nil {
			t.Fatalf("awaitHotVolumeCapacity: %v", err)
		}
		if *polls != 2 {
			t.Fatalf("polls = %d, want 2", *polls)
		}
		if got.profileName != xlReady.Name || got.nodes != 1 || hotVolumeCapacityDeferred(got) {
			t.Fatalf("resolved = %q (nodes=%d, deferred=%t), want %q (nodes=1, deferred=false)", got.profileName, got.nodes, hotVolumeCapacityDeferred(got), xlReady.Name)
		}
		if got.pinnedProfileName != "" {
			t.Fatalf("pinnedProfileName = %q, want empty after capacity wait", got.pinnedProfileName)
		}
	})

	t.Run("unpinned await pins first deferred selection for subsequent polls", func(t *testing.T) {
		xlReady, twoNodeReady := newPair()
		resolve, polls := sequentialProfileResolver(t, generation, twoNodeBecomesReadyFirstSequence(generation, xlReady, twoNodeReady)...)
		got, err := awaitHotVolumeCapacity(
			context.Background(),
			io.Discard,
			resolve,
			baseInput(),
			time.Minute,
			time.Millisecond,
		)
		if err != nil {
			t.Fatalf("awaitHotVolumeCapacity: %v", err)
		}
		if *polls != 3 || got.profileName != xlReady.Name || got.nodes != 1 {
			t.Fatalf("got = %q (nodes=%d, polls=%d), want %q (nodes=1, polls=3)", got.profileName, got.nodes, *polls, xlReady.Name)
		}
	})

	t.Run("pinned preflight profile fails immediately when authorization is revoked", func(t *testing.T) {
		xlReady, twoNodeReady := newPair()
		xlDeferred := hotVolumeCapacityDeferredProfile(xlReady, generation)
		twoNodeDeferred := hotVolumeCapacityDeferredProfile(twoNodeReady, generation)

		input := baseInput()
		preflight, err := selectRunWorkloadProfile(
			context.Background(),
			input,
			clusterProfileProviderWithConditions(t, generation, twoNodeDeferred, xlDeferred),
		)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}

		xlUnauthorized := xlDeferred
		xlUnauthorized.Applicability.Teams = []string{"other-team"}
		polls := 0
		_, err = awaitHotVolumeCapacity(
			context.Background(),
			io.Discard,
			func(ctx context.Context, o unresolvedRunOptions) (unresolvedRunOptions, error) {
				polls++
				return selectRunWorkloadProfile(ctx, o, clusterProfileProviderWithConditions(t, generation, twoNodeReady, xlUnauthorized))
			},
			pinDeferredWorkloadProfile(input, preflight),
			time.Minute,
			time.Millisecond,
		)
		if err == nil || !strings.Contains(err.Error(), "does not authorize team") {
			t.Fatalf("error = %v, want authorization error", err)
		}
		if polls != 1 {
			t.Fatalf("polls = %d, want 1", polls)
		}
	})

	t.Run("pinned preflight profile fails immediately on non-capacity NotReady condition", func(t *testing.T) {
		xlReady, twoNodeReady := newPair()
		xlDeferred := hotVolumeCapacityDeferredProfile(xlReady, generation)
		twoNodeDeferred := hotVolumeCapacityDeferredProfile(twoNodeReady, generation)

		input := baseInput()
		preflight, err := selectRunWorkloadProfile(
			context.Background(),
			input,
			clusterProfileProviderWithConditions(t, generation, twoNodeDeferred, xlDeferred),
		)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}

		xlBroken := xlDeferred
		xlBroken.Conditions = append([]metav1.Condition(nil), xlDeferred.Conditions...)
		xlBroken.Conditions[2].Reason = "HotVolumeMisconfigured"
		polls := 0
		_, err = awaitHotVolumeCapacity(
			context.Background(),
			io.Discard,
			func(ctx context.Context, o unresolvedRunOptions) (unresolvedRunOptions, error) {
				polls++
				return selectRunWorkloadProfile(ctx, o, clusterProfileProviderWithConditions(t, generation, twoNodeReady, xlBroken))
			},
			pinDeferredWorkloadProfile(input, preflight),
			time.Minute,
			time.Millisecond,
		)
		if err == nil || !strings.Contains(err.Error(), "condition Ready is False") {
			t.Fatalf("error = %v, want readiness error", err)
		}
		if polls != 1 {
			t.Fatalf("polls = %d, want 1", polls)
		}
	})

	t.Run("omitting the pin allows ready two-worker profile to win for torchrun", func(t *testing.T) {
		xlReady, twoNodeReady := newPair()
		seq := twoNodeBecomesReadyFirstSequence(generation, xlReady, twoNodeReady)

		got, err := selectRunWorkloadProfile(
			context.Background(),
			baseInput(),
			clusterProfileProviderWithConditions(t, generation, seq[1]...),
		)
		if err != nil {
			t.Fatalf("selectRunWorkloadProfile: %v", err)
		}
		if got.profileName != twoNodeReady.Name || got.nodes != 2 || hotVolumeCapacityDeferred(got) {
			t.Fatalf("unpinned = %q (nodes=%d, deferred=%t), want %q (nodes=2, deferred=false)",
				got.profileName, got.nodes, hotVolumeCapacityDeferred(got), twoNodeReady.Name)
		}
	})

	t.Run("pinned preflight profile fails immediately if removed while waiting", func(t *testing.T) {
		xlReady, twoNodeReady := newPair()
		xlDeferred := hotVolumeCapacityDeferredProfile(xlReady, generation)
		twoNodeDeferred := hotVolumeCapacityDeferredProfile(twoNodeReady, generation)

		input := baseInput()
		preflight, err := selectRunWorkloadProfile(
			context.Background(),
			input,
			clusterProfileProviderWithConditions(t, generation, twoNodeDeferred, xlDeferred),
		)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}

		polls := 0
		_, err = awaitHotVolumeCapacity(
			context.Background(),
			io.Discard,
			func(ctx context.Context, o unresolvedRunOptions) (unresolvedRunOptions, error) {
				polls++
				return selectRunWorkloadProfile(ctx, o, clusterProfileProviderWithConditions(t, generation, twoNodeReady))
			},
			pinDeferredWorkloadProfile(input, preflight),
			time.Minute,
			time.Millisecond,
		)
		if err == nil || !strings.Contains(err.Error(), "is unavailable") {
			t.Fatalf("error = %v, want unavailable error", err)
		}
		if polls != 1 {
			t.Fatalf("polls = %d, want 1", polls)
		}
	})
}

func TestClusterProfileClientFixtureCountsReadyConditions(t *testing.T) {
	const generation int64 = 11
	readyA := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 8, 1, generation)
	readyA.Name = "profile-a"
	readyB := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 8, 2, generation)
	readyB.Name = "profile-b"
	deferredA := hotVolumeCapacityDeferredProfile(readyA, generation)
	deferredB := hotVolumeCapacityDeferredProfile(readyB, generation)

	for _, tc := range []struct {
		name              string
		profiles          []profile.ResolvedWorkloadProfile
		wantReady         int64
		wantDrifted       int64
		wantAggregateCond string
	}{
		{
			name:              "both deferred",
			profiles:          []profile.ResolvedWorkloadProfile{deferredA, deferredB},
			wantReady:         0,
			wantDrifted:       2,
			wantAggregateCond: string(metav1.ConditionFalse),
		},
		{
			name:              "one ready one deferred",
			profiles:          []profile.ResolvedWorkloadProfile{readyA, deferredB},
			wantReady:         1,
			wantDrifted:       1,
			wantAggregateCond: string(metav1.ConditionFalse),
		},
		{
			name:              "both ready",
			profiles:          []profile.ResolvedWorkloadProfile{readyA, readyB},
			wantReady:         2,
			wantDrifted:       0,
			wantAggregateCond: string(metav1.ConditionTrue),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := clusterProfileClientForProfiles(t, generation, false, tc.profiles...)
			cluster, err := client.Resource(profile.TauClusterGVR).Get(context.Background(), profile.TauClusterName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			gotObserved, _, _ := unstructured.NestedInt64(cluster.Object, "status", "workloadProfiles", "observed")
			gotReady, _, _ := unstructured.NestedInt64(cluster.Object, "status", "workloadProfiles", "ready")
			gotDrifted, _, _ := unstructured.NestedInt64(cluster.Object, "status", "workloadProfiles", "drifted")
			if gotObserved != int64(len(tc.profiles)) || gotReady != tc.wantReady || gotDrifted != tc.wantDrifted {
				t.Fatalf("status observed=%d ready=%d drifted=%d, want observed=%d ready=%d drifted=%d",
					gotObserved, gotReady, gotDrifted, len(tc.profiles), tc.wantReady, tc.wantDrifted)
			}
			conds, _, _ := unstructured.NestedSlice(cluster.Object, "status", "conditions")
			if len(conds) != 1 || conds[0].(map[string]any)["status"] != tc.wantAggregateCond {
				t.Fatalf("aggregate conditions = %#v, want status %q", conds, tc.wantAggregateCond)
			}
		})
	}
}

func TestRunSelectionAutoQueueWorkspaceBinding(t *testing.T) {
	const generation int64 = 11
	managedCQ := managedWorkspaceClusterQueueName("sample")
	for _, tc := range []struct {
		name               string
		workspaceNamespace string
		workspaceQueue     string
		selectedNamespace  string
		profileQueue       string
		wantClusterQueue   string
	}{
		{
			name:               "matching namespace and LocalQueue keeps managed workspace ClusterQueue",
			workspaceNamespace: "alpha",
			workspaceQueue:     "jobqueue",
			selectedNamespace:  "alpha",
			profileQueue:       "jobqueue",
			wantClusterQueue:   managedCQ,
		},
		{
			name:               "different LocalQueue uses profile ClusterQueue",
			workspaceNamespace: "alpha",
			workspaceQueue:     "workspace-default",
			selectedNamespace:  "alpha",
			profileQueue:       "jobqueue",
			wantClusterQueue:   "gpu-cq",
		},
		{
			name:               "different namespace uses profile ClusterQueue",
			workspaceNamespace: "alpha",
			workspaceQueue:     "jobqueue",
			selectedNamespace:  "beta",
			profileQueue:       "jobqueue",
			wantClusterQueue:   "gpu-cq",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, 1, generation)
			resolved.Name = "azure.research.training.l"
			resolved.Applicability.Namespaces = []string{tc.selectedNamespace}
			resolved.DefaultLocalQueue = tc.profileQueue
			resolved.LocalQueues = []profile.ResolvedLocalQueue{{
				Namespace: tc.selectedNamespace, Name: tc.profileQueue, ClusterQueue: "gpu-cq",
			}}
			resolved.ClusterQueues = []string{"gpu-cq"}

			workspace := readyWorkspace()
			workspace.Metadata.Name = "sample"
			workspace.Spec.Target.Namespace = tc.workspaceNamespace
			workspace.Status.Target.ResolvedNamespace = tc.workspaceNamespace
			workspace.Status.Queue.LocalQueue = tc.workspaceQueue
			workspace.Status.Queue.ClusterQueue = managedCQ

			options := defaultRunDispatchOptions()
			options.engine = runconfig.EngineJob
			options.profileName = resolved.Name
			options.profileNameExplicit = true
			options.team = "research"
			options.lane = "training"
			options.queue = "auto"
			options.explicitPolicyFields = map[string]bool{"queue": true, "profile": true}
			options, err := applyWorkspaceDefaults(options, workspace, "train")
			if err != nil {
				t.Fatalf("applyWorkspaceDefaults: %v", err)
			}
			options.namespace = tc.selectedNamespace

			selected, err := selectRunWorkloadProfile(
				context.Background(),
				options,
				testRunProviderForResolved(t, generation, resolved),
			)
			if err != nil {
				t.Fatalf("selectRunWorkloadProfile: %v", err)
			}
			if selected.queue != tc.profileQueue ||
				selected.selectedWorkloadProfile == nil ||
				selected.selectedWorkloadProfile.ClusterQueue != tc.wantClusterQueue {
				t.Fatalf("selected queue=%q cq=%q, want %q/%q",
					selected.queue,
					selected.selectedWorkloadProfile.ClusterQueue,
					tc.profileQueue,
					tc.wantClusterQueue,
				)
			}
		})
	}
}
