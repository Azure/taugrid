// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/workloadmeta"
)

func TestDefaultSystemNamespaceUsesEnvironment(t *testing.T) {
	t.Setenv(systemNamespaceEnvironment, "custom-system")
	if got := defaultSystemNamespace(); got != "custom-system" {
		t.Fatalf("defaultSystemNamespace() = %q, want custom-system", got)
	}
}

func TestResolveSystemNamespaceAliasUsesDeprecatedFlag(t *testing.T) {
	cmd := &cobra.Command{Use: "test"}
	cmd.Flags().String("system-namespace", "tau-system", systemNamespaceHelp())
	cmd.Flags().String("platform-namespace", "", "deprecated alias")
	if err := cmd.Flags().Set("platform-namespace", "legacy-system"); err != nil {
		t.Fatal(err)
	}
	got, err := resolveSystemNamespaceAlias(cmd, "tau-system", "platform-namespace", "legacy-system")
	if err != nil {
		t.Fatal(err)
	}
	if got != "legacy-system" {
		t.Fatalf("resolved namespace = %q, want legacy-system", got)
	}
}

func TestResolveSystemNamespaceAliasRejectsConflict(t *testing.T) {
	cmd := &cobra.Command{Use: "test"}
	cmd.Flags().String("system-namespace", "tau-system", systemNamespaceHelp())
	cmd.Flags().String("platform-namespace", "", "deprecated alias")
	if err := cmd.Flags().Set("system-namespace", "custom-system"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("platform-namespace", "legacy-system"); err != nil {
		t.Fatal(err)
	}
	_, err := resolveSystemNamespaceAlias(cmd, "custom-system", "platform-namespace", "legacy-system")
	if err == nil || !strings.Contains(err.Error(), "conflicts with deprecated --platform-namespace") {
		t.Fatalf("resolveSystemNamespaceAlias() error = %v, want conflict", err)
	}
}

func TestSystemNamespaceFromCommandPrefersExplicitFlag(t *testing.T) {
	t.Setenv(systemNamespaceEnvironment, "environment-system")
	cmd := &cobra.Command{Use: "test"}
	cmd.Flags().String("system-namespace", defaultSystemNamespace(), systemNamespaceHelp())
	if err := cmd.Flags().Set("system-namespace", "flag-system"); err != nil {
		t.Fatal(err)
	}
	if got := systemNamespaceFromCommand(cmd); got != "flag-system" {
		t.Fatalf("systemNamespaceFromCommand() = %q, want flag-system", got)
	}
}

type systemNamespaceDiscoveryResponse struct {
	output string
	err    error
}

type systemNamespaceDiscoveryRunner struct {
	responses map[string]systemNamespaceDiscoveryResponse
	calls     []string
}

func (r *systemNamespaceDiscoveryRunner) Raw(_ context.Context, args []string, _ []byte) (string, error) {
	key := strings.Join(args, " ")
	r.calls = append(r.calls, key)
	resp, ok := r.responses[key]
	if !ok {
		return "", fmt.Errorf("unexpected kubectl args: %s", key)
	}
	return resp.output, resp.err
}

func TestDiscoverSystemWorkspacesFindsSingleNonDefaultNamespace(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(systemNamespaceEnvironment, "")
	runner := &systemNamespaceDiscoveryRunner{
		responses: map[string]systemNamespaceDiscoveryResponse{
			"get workspaces.tau.azure.com --all-namespaces -o json": {
				output: `{"items":[{"metadata":{"name":"alpha","namespace":"tau-platform"}},{"metadata":{"name":"beta","namespace":"tau-platform"}}]}`,
			},
		},
	}

	cmd := discoverCmd()
	var errOut bytes.Buffer
	cmd.SetErr(&errOut)
	gotNS, gotList, err := discoverSystemWorkspaces(cmd, runner, "aks-flex", "tau-system")
	if err != nil {
		t.Fatalf("discoverSystemWorkspaces() error = %v", err)
	}
	if gotNS != "tau-platform" || len(gotList.Items) != 2 {
		t.Fatalf("got = (%q, %d items), want (tau-platform, 2 items)", gotNS, len(gotList.Items))
	}
	if !strings.Contains(errOut.String(), `note: discovered TauGrid system namespace "tau-platform"`) {
		t.Fatalf("stderr missing discovery note: %q", errOut.String())
	}
}

func TestDiscoverSystemWorkspacesFailsClosedOnMultipleNamespaces(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(systemNamespaceEnvironment, "")
	runner := &systemNamespaceDiscoveryRunner{
		responses: map[string]systemNamespaceDiscoveryResponse{
			"get workspaces.tau.azure.com --all-namespaces -o json": {
				output: `{"items":[{"metadata":{"name":"alpha","namespace":"tau-b"}},{"metadata":{"name":"beta","namespace":"tau-a"}}]}`,
			},
		},
	}

	_, _, err := discoverSystemWorkspaces(discoverCmd(), runner, "aks-flex", "tau-system")
	if err == nil || !strings.Contains(err.Error(), "tau-a, tau-b") || !strings.Contains(err.Error(), "--system-namespace") {
		t.Fatalf("discoverSystemWorkspaces() error = %v, want sorted multi-namespace guidance", err)
	}
}

func TestDiscoverSystemWorkspacesHandlesEmptyClusterAndForbiddenAllNamespaces(t *testing.T) {
	t.Run("empty cluster", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(systemNamespaceEnvironment, "")
		runner := &systemNamespaceDiscoveryRunner{
			responses: map[string]systemNamespaceDiscoveryResponse{
				"get workspaces.tau.azure.com --all-namespaces -o json": {output: `{"items":[]}`},
			},
		}
		gotNS, gotList, err := discoverSystemWorkspaces(discoverCmd(), runner, "aks-flex", "tau-system")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotNS != "" || len(gotList.Items) != 0 {
			t.Fatalf("got = (%q, %+v), want empty fallback", gotNS, gotList)
		}
	})

	t.Run("forbidden all-namespaces list", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(systemNamespaceEnvironment, "")
		runner := &systemNamespaceDiscoveryRunner{
			responses: map[string]systemNamespaceDiscoveryResponse{
				"get workspaces.tau.azure.com --all-namespaces -o json": {
					err: errors.New("Error from server (Forbidden): workspaces.tau.azure.com is forbidden"),
				},
			},
		}
		gotNS, gotList, err := discoverSystemWorkspaces(discoverCmd(), runner, "aks-flex", "tau-system")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotNS != "" || len(gotList.Items) != 0 {
			t.Fatalf("got = (%q, %+v), want empty fallback on Forbidden", gotNS, gotList)
		}
	})
}

func TestDiscoverSystemWorkspacesRespectsPins(t *testing.T) {
	newRunner := func() *systemNamespaceDiscoveryRunner {
		return &systemNamespaceDiscoveryRunner{
			responses: map[string]systemNamespaceDiscoveryResponse{
				"get workspaces.tau.azure.com --all-namespaces -o json": {
					output: `{"items":[{"metadata":{"name":"alpha","namespace":"tau-platform"}}]}`,
				},
			},
		}
	}

	t.Run("unpinned default allows discovery", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(systemNamespaceEnvironment, "")
		cmd := discoverCmd()
		cmd.Flags().String("system-namespace", tauworkspace.SystemNamespace, systemNamespaceHelp())
		runner := newRunner()
		gotNS, _, err := discoverSystemWorkspaces(cmd, runner, "aks-flex", tauworkspace.SystemNamespace)
		if err != nil || gotNS != "tau-platform" || len(runner.calls) != 1 {
			t.Fatalf("got (%q, %v, calls=%v), want discovery of tau-platform", gotNS, err, runner.calls)
		}
	})

	t.Run("explicit system-namespace flag disables discovery", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(systemNamespaceEnvironment, "")
		cmd := discoverCmd()
		cmd.Flags().String("system-namespace", tauworkspace.SystemNamespace, systemNamespaceHelp())
		if err := cmd.Flags().Set("system-namespace", tauworkspace.SystemNamespace); err != nil {
			t.Fatal(err)
		}
		runner := newRunner()
		gotNS, _, err := discoverSystemWorkspaces(cmd, runner, "aks-flex", tauworkspace.SystemNamespace)
		if err != nil || gotNS != "" || len(runner.calls) != 0 {
			t.Fatalf("explicit --system-namespace must disable auto-discovery, got (%q, %v, calls=%v)", gotNS, err, runner.calls)
		}
	})

	t.Run("explicit deprecated namespace alias disables discovery", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(systemNamespaceEnvironment, "")
		cmd := discoverCmd()
		cmd.Flags().String("system-namespace", tauworkspace.SystemNamespace, systemNamespaceHelp())
		cmd.Flags().StringP("namespace", "n", "", "deprecated alias for --system-namespace")
		_ = cmd.Flags().MarkDeprecated("namespace", "use --system-namespace")
		if err := cmd.Flags().Set("namespace", tauworkspace.SystemNamespace); err != nil {
			t.Fatal(err)
		}
		runner := newRunner()
		gotNS, _, err := discoverSystemWorkspaces(cmd, runner, "aks-flex", tauworkspace.SystemNamespace)
		if err != nil || gotNS != "" || len(runner.calls) != 0 {
			t.Fatalf("explicit deprecated --namespace alias must disable auto-discovery, got (%q, %v, calls=%v)", gotNS, err, runner.calls)
		}
	})

	t.Run("environment variable disables discovery", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(systemNamespaceEnvironment, tauworkspace.SystemNamespace)
		cmd := discoverCmd()
		cmd.Flags().String("system-namespace", tauworkspace.SystemNamespace, systemNamespaceHelp())
		runner := newRunner()
		gotNS, _, err := discoverSystemWorkspaces(cmd, runner, "aks-flex", tauworkspace.SystemNamespace)
		if err != nil || gotNS != "" || len(runner.calls) != 0 {
			t.Fatalf("TAU_SYSTEM_NAMESPACE must disable auto-discovery, got (%q, %v, calls=%v)", gotNS, err, runner.calls)
		}
	})

	t.Run("repository descriptor systemNamespace override disables discovery", func(t *testing.T) {
		root := t.TempDir()
		if out, err := exec.Command("git", "-C", root, "init", "--quiet").CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		path := filepath.Join(root, "tau", "workspace.connection.yaml")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		body := "schema: tau.workspace.connection.v1\n" +
			"workspace: research\n" +
			"cluster:\n" +
			"  contextName: aks-flex\n" +
			"  systemNamespace: tau-system\n" +
			"access:\n" +
			"  method: kubeconfig\n" +
			"authorization:\n" +
			"  mode: cluster-wide\n" +
			"requirements:\n" +
			"  minTauVersion: 0.3.0\n" +
			"network:\n" +
			"  privateCluster: false\n"
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Chdir(root)
		t.Setenv(systemNamespaceEnvironment, "")
		cmd := discoverCmd()
		cmd.Flags().String("system-namespace", tauworkspace.SystemNamespace, systemNamespaceHelp())
		runner := newRunner()
		gotNS, _, err := discoverSystemWorkspaces(cmd, runner, "aks-flex", tauworkspace.SystemNamespace)
		if err != nil || gotNS != "" || len(runner.calls) != 0 {
			t.Fatalf("descriptor cluster.systemNamespace must disable auto-discovery, got (%q, %v, calls=%v)", gotNS, err, runner.calls)
		}
	})
}

func TestWorkspaceListKeepsDefaultWhenPresent(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(systemNamespaceEnvironment, "")
	t.Setenv("TAU_CONTEXT", "")
	logPath := fakeKubectl(t, `
case "$*" in
  *"-n tau-system get workspaces.tau.azure.com -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"research","namespace":"tau-system","generation":1},"status":{"phase":"Ready","observedGeneration":1,"target":{"resolvedNamespace":"research"},"queue":{"localQueue":"research"}}}]}'
    exit 0;;
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`)

	cmd := NewRoot()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"workspace", "list", "--context", "aks-flex"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("workspace list failed: %v\nstderr:\n%s", err, errOut.String())
	}
	if !strings.Contains(out.String(), "research") || errOut.String() != "" {
		t.Fatalf("unexpected output stdout=%q stderr=%q", out.String(), errOut.String())
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "--all-namespaces") {
		t.Fatalf("must not query --all-namespaces when default namespace has workspaces:\n%s", calls)
	}
}

func TestWorkspaceListAutoDiscoversSystemNamespace(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(systemNamespaceEnvironment, "")
	t.Setenv("TAU_CONTEXT", "")
	logPath := fakeKubectl(t, `
case "$*" in
  *"-n tau-system get workspaces.tau.azure.com -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[]}'
    exit 0;;
  *"get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"research","namespace":"tau-platform","generation":1},"spec":{"target":{"namespace":"research"},"queue":"research"},"status":{"phase":"Ready","observedGeneration":1,"target":{"resolvedNamespace":"research"},"queue":{"localQueue":"research"}}}]}'
    exit 0;;
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`)

	cmd := NewRoot()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"workspace", "list", "--context", "aks-flex"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("workspace list failed: %v\nstderr:\n%s", err, errOut.String())
	}
	if !strings.Contains(out.String(), "research") {
		t.Fatalf("workspace list stdout missing discovered workspace:\n%s", out.String())
	}
	if !strings.Contains(errOut.String(), `note: discovered TauGrid system namespace "tau-platform"`) {
		t.Fatalf("workspace list stderr missing discovery note:\n%s", errOut.String())
	}

	jsonCmd := NewRoot()
	var jsonOut, jsonErr bytes.Buffer
	jsonCmd.SetOut(&jsonOut)
	jsonCmd.SetErr(&jsonErr)
	jsonCmd.SetArgs([]string{"workspace", "list", "--context", "aks-flex", "-o", "json"})
	if err := jsonCmd.Execute(); err != nil {
		t.Fatalf("workspace list -o json failed: %v", err)
	}
	var parsed tauworkspace.WorkspaceList
	if err := json.Unmarshal(jsonOut.Bytes(), &parsed); err != nil {
		t.Fatalf("workspace list -o json produced invalid JSON: %v\n%s", err, jsonOut.String())
	}
	if len(parsed.Items) != 1 || parsed.Items[0].Metadata.Name != "research" {
		t.Fatalf("parsed JSON list = %+v", parsed)
	}
	if !strings.Contains(jsonErr.String(), `note: discovered TauGrid system namespace "tau-platform"`) {
		t.Fatalf("workspace list -o json stderr missing discovery note:\n%s", jsonErr.String())
	}

	if err := os.WriteFile(logPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	pinnedCmd := NewRoot()
	var pinnedOut, pinnedErr bytes.Buffer
	pinnedCmd.SetOut(&pinnedOut)
	pinnedCmd.SetErr(&pinnedErr)
	pinnedCmd.SetArgs([]string{"workspace", "list", "--context", "aks-flex", "--system-namespace", "tau-system"})
	if err := pinnedCmd.Execute(); err != nil {
		t.Fatalf("pinned workspace list failed: %v", err)
	}
	if !strings.Contains(pinnedOut.String(), "no workspaces found") {
		t.Fatalf("pinned workspace list output = %q, want no workspaces found", pinnedOut.String())
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "--all-namespaces") {
		t.Fatalf("explicit --system-namespace must not query --all-namespaces:\n%s", calls)
	}
}

func TestWorkspaceStatusAndCheckAutoDiscoverSystemNamespace(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(systemNamespaceEnvironment, "")
	t.Setenv("TAU_CONTEXT", "")
	fakeKubectl(t, `
case "$*" in
  *"-n tau-system get workspaces.tau.azure.com research -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "research" not found' >&2
    exit 1;;
  *"get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"research","namespace":"tau-platform","generation":1},"spec":{"target":{"namespace":"research"},"queue":"research"},"status":{"phase":"Ready","observedGeneration":1,"target":{"resolvedNamespace":"research"},"queue":{"localQueue":"research"}}}]}'
    exit 0;;
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`)

	for _, subcommand := range []string{"status", "check"} {
		t.Run(subcommand, func(t *testing.T) {
			cmd := NewRoot()
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetArgs([]string{"workspace", subcommand, "research", "--context", "aks-flex"})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("workspace %s failed: %v\nstderr:\n%s", subcommand, err, errOut.String())
			}
			if !strings.Contains(out.String(), "research") || !strings.Contains(out.String(), "Ready") {
				t.Fatalf("workspace %s stdout missing status:\n%s", subcommand, out.String())
			}
			if !strings.Contains(errOut.String(), `note: discovered TauGrid system namespace "tau-platform"`) {
				t.Fatalf("workspace %s stderr missing discovery note:\n%s", subcommand, errOut.String())
			}
		})
	}
}

func TestWorkspaceStatusFailsClosedOnMultipleSystemNamespaces(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(systemNamespaceEnvironment, "")
	t.Setenv("TAU_CONTEXT", "")
	fakeKubectl(t, `
case "$*" in
  *"-n tau-system get workspaces.tau.azure.com research -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "research" not found' >&2
    exit 1;;
  *"get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"research","namespace":"tau-b"}},{"metadata":{"name":"other","namespace":"tau-a"}}]}'
    exit 0;;
  *)
    exit 1;;
esac
`)

	cmd := NewRoot()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"workspace", "status", "research", "--context", "aks-flex"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "tau-a, tau-b") || !strings.Contains(err.Error(), "--system-namespace") {
		t.Fatalf("workspace status error = %v, want multi-namespace error", err)
	}
}

func TestDiscoverPrimaryWorkspaceAutoDiscoversSystemNamespace(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(systemNamespaceEnvironment, "")
	fakeKubectl(t, `
case "$*" in
  *"-n tau-system get workspaces.tau.azure.com taugrid-default -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "taugrid-default" not found' >&2
    exit 1;;
  *"-n tau-system get workspaces.tau.azure.com -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[]}'
    exit 0;;
  *"get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"research-primary","namespace":"tau-platform","creationTimestamp":"2026-01-01T00:00:00Z","annotations":{"`+workloadmeta.AnnotationV0PrimaryWorkspace+`":"true"}},"status":{"phase":"Ready","target":{"resolvedNamespace":"research"},"queue":{"localQueue":"research"}}}]}'
    exit 0;;
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`)

	cmd := discoverCmd()
	var errOut bytes.Buffer
	cmd.SetErr(&errOut)
	got, err := discoverPrimaryWorkspace(cmd, "aks-flex")
	if err != nil {
		t.Fatalf("discoverPrimaryWorkspace() error = %v", err)
	}
	if got.Metadata.Name != "research-primary" || got.Metadata.Namespace != "tau-platform" {
		t.Fatalf("got workspace = %s/%s, want tau-platform/research-primary", got.Metadata.Namespace, got.Metadata.Name)
	}
	if !strings.Contains(errOut.String(), `note: discovered TauGrid system namespace "tau-platform"`) {
		t.Fatalf("stderr missing discovery note:\n%s", errOut.String())
	}
}

func TestRunWithWorkspaceAutoDiscoversSystemNamespace(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv(systemNamespaceEnvironment, "")
	t.Setenv("TAU_CONTEXT", "")
	installClusterProfileClientForTest(t, profile.ResolvedWorkloadProfile{
		WorkloadProfile: profile.WorkloadProfile{
			Name:              "research.cpu",
			Applicability:     profile.ProfileApplicability{Namespaces: []string{"research-ns"}},
			GPUsPerWorker:     0,
			WorkerCount:       1,
			Mode:              profile.ModeFixed,
			Placement:         profile.PlacementUnconstrained,
			DefaultLocalQueue: "research-lq",
			ExecutionTarget:   profile.ExecutionTargetSingleCluster,
			Priorities: profile.ProfilePriorities{
				WorkloadPriorityClassName: "taugrid-default",
				PodPriorityClassName:      "taugrid-default",
			},
		},
		LocalQueues: []profile.ResolvedLocalQueue{{
			Namespace:    "research-ns",
			Name:         "research-lq",
			ClusterQueue: "tau-ws-research",
		}},
	})
	fakeKubectl(t, `
case "$*" in
  *"-n tau-system get workspaces.tau.azure.com research -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "research" not found' >&2
    exit 1;;
  *"get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"research","namespace":"tau-platform","generation":1},"spec":{"target":{"namespace":"research-ns"},"queue":"research-lq"},"status":{"phase":"Ready","observedGeneration":1,"target":{"resolvedNamespace":"research-ns"},"queue":{"localQueue":"research-lq","clusterQueue":"tau-ws-research"}}}]}'
    exit 0;;
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`)

	if err := os.WriteFile(filepath.Join(root, "train.py"), []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "tau.yaml")
	configYAML := "name: demo-cpu\n" +
		"engine: job\n" +
		"image: example.invalid/demo:latest\n" +
		"entrypoint: train.py\n" +
		"compute:\n" +
		"  gpus: 0\n" +
		"  cpu_request: \"1\"\n" +
		"  memory_request: 1Gi\n"
	if err := os.WriteFile(configPath, []byte(configYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := NewRoot()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{
		"run",
		"--config", configPath,
		"--workspace", "research",
		"--context", "aks-flex",
		"--dry-run=client",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("tau run --workspace failed: %v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "namespace: research-ns") || !strings.Contains(out.String(), "kueue.x-k8s.io/queue-name: research-lq") {
		t.Fatalf("rendered manifest did not apply discovered workspace defaults:\n%s", out.String())
	}
	if !strings.Contains(errOut.String(), `note: discovered TauGrid system namespace "tau-platform"`) {
		t.Fatalf("stderr missing discovery note:\n%s", errOut.String())
	}
}
