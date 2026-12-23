// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/Azure/taugrid/cli/internal/clusteraccess"
	"github.com/Azure/taugrid/cli/internal/projectcatalog"
	"github.com/Azure/taugrid/cli/internal/reposcaffold"
	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/cli/internal/workspaceconnection"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/status"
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

func systemNamespaceTestDescriptor(workspaceName, contextName, systemNamespace string) workspaceconnection.Descriptor {
	descriptor := assignmentCommandDescriptor(workspaceName, contextName)
	descriptor.Cluster.SystemNamespace = systemNamespace
	return descriptor
}

func writeRepositoryConnectionDescriptor(t *testing.T, root string, descriptor workspaceconnection.Descriptor) {
	t.Helper()
	path := filepath.Join(root, workspaceconnection.DescriptorRelativePath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := yaml.Marshal(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func newWorkspaceDiscoveryScriptedRunner(output string, err error) *scriptedRawRunner {
	return &scriptedRawRunner{
		steps: map[string][]scriptedRawResponse{
			fakeRawKey("get", "workspaces.tau.azure.com", "--all-namespaces", "-o", "json"): {
				{out: output, err: err},
			},
		},
	}
}

func TestDiscoverSystemWorkspacesFindsSingleNonDefaultNamespace(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(systemNamespaceEnvironment, "")
	runner := newWorkspaceDiscoveryScriptedRunner(
		`{"items":[{"metadata":{"name":"alpha","namespace":"tau-platform"}},{"metadata":{"name":"beta","namespace":"tau-platform"}}]}`,
		nil,
	)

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
	runner := newWorkspaceDiscoveryScriptedRunner(
		`{"items":[{"metadata":{"name":"alpha","namespace":"tau-b"}},{"metadata":{"name":"beta","namespace":"tau-a"}}]}`,
		nil,
	)

	_, _, err := discoverSystemWorkspaces(discoverCmd(), runner, "aks-flex", "tau-system")
	if err == nil || !strings.Contains(err.Error(), "tau-a, tau-b") || !strings.Contains(err.Error(), "--system-namespace") {
		t.Fatalf("discoverSystemWorkspaces() error = %v, want sorted multi-namespace guidance", err)
	}
}

func TestDiscoverSystemWorkspacesHandlesEmptyClusterAndForbiddenAllNamespaces(t *testing.T) {
	t.Run("empty cluster", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(systemNamespaceEnvironment, "")
		runner := newWorkspaceDiscoveryScriptedRunner(`{"items":[]}`, nil)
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
		runner := newWorkspaceDiscoveryScriptedRunner(
			"",
			errors.New("Error from server (Forbidden): workspaces.tau.azure.com is forbidden"),
		)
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
	newRunner := func() *scriptedRawRunner {
		return newWorkspaceDiscoveryScriptedRunner(
			`{"items":[{"metadata":{"name":"alpha","namespace":"tau-platform"}}]}`,
			nil,
		)
	}

	t.Run("unpinned default allows discovery", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(systemNamespaceEnvironment, "")
		cmd := discoverCmd()
		cmd.Flags().String("system-namespace", tauworkspace.SystemNamespace, systemNamespaceHelp())
		runner := newRunner()
		gotNS, _, err := discoverSystemWorkspaces(cmd, runner, "aks-flex", tauworkspace.SystemNamespace)
		if err != nil || gotNS != "tau-platform" || len(runner.calls) != 1 {
			t.Fatalf("got (%q, %v, calls=%v), want discovery of tau-platform", gotNS, err, runner.joinedCalls())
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
			t.Fatalf("explicit --system-namespace must disable auto-discovery, got (%q, %v, calls=%v)", gotNS, err, runner.joinedCalls())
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
			t.Fatalf("explicit deprecated --namespace alias must disable auto-discovery, got (%q, %v, calls=%v)", gotNS, err, runner.joinedCalls())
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
			t.Fatalf("TAU_SYSTEM_NAMESPACE must disable auto-discovery, got (%q, %v, calls=%v)", gotNS, err, runner.joinedCalls())
		}
	})

	t.Run("repository descriptor disables discovery", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			systemNamespace string
		}{
			{name: "explicit systemNamespace", systemNamespace: tauworkspace.SystemNamespace},
			{name: "defaulted systemNamespace", systemNamespace: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := initWorkspaceConnectionRepo(t)
				writeRepositoryConnectionDescriptor(
					t,
					root,
					systemNamespaceTestDescriptor("research", "aks-flex", tc.systemNamespace),
				)
				t.Chdir(root)
				t.Setenv(systemNamespaceEnvironment, "")
				cmd := discoverCmd()
				cmd.Flags().String("system-namespace", tauworkspace.SystemNamespace, systemNamespaceHelp())
				runner := newRunner()
				gotNS, _, err := discoverSystemWorkspaces(cmd, runner, "aks-flex", tauworkspace.SystemNamespace)
				if err != nil || gotNS != "" || len(runner.calls) != 0 {
					t.Fatalf("repository descriptor (%s) must disable auto-discovery, got (%q, %v, calls=%v)", tc.name, gotNS, err, runner.joinedCalls())
				}
			})
		}
	})

	t.Run("local workspace assignment disables discovery", func(t *testing.T) {
		for _, assignedSystemNS := range []string{"", tauworkspace.SystemNamespace} {
			name := assignedSystemNS
			if name == "" {
				name = "defaulted"
			}
			t.Run(name, func(t *testing.T) {
				root := initWorkspaceConnectionRepo(t)
				configDir := filepath.Join(t.TempDir(), "tau-config")
				t.Setenv("TAU_CONFIG_DIR", configDir)
				t.Setenv(systemNamespaceEnvironment, "")
				target, err := resolveWorkspaceConnectionTarget(root, "")
				if err != nil {
					t.Fatal(err)
				}
				descriptor := systemNamespaceTestDescriptor("research", "aks-flex", assignedSystemNS)
				if _, _, err := workspaceconnection.SaveAssignment(
					configDir,
					target.Scope,
					descriptor,
					"uid-assigned",
					"context:aks-flex",
					false,
					time.Now().UTC(),
				); err != nil {
					t.Fatal(err)
				}
				t.Chdir(root)
				cmd := discoverCmd()
				cmd.Flags().String("system-namespace", tauworkspace.SystemNamespace, systemNamespaceHelp())
				runner := newRunner()
				gotNS, _, err := discoverSystemWorkspaces(cmd, runner, "aks-flex", tauworkspace.SystemNamespace)
				if err != nil || gotNS != "" || len(runner.calls) != 0 {
					t.Fatalf("local workspace assignment must disable auto-discovery, got (%q, %v, calls=%v)", gotNS, err, runner.joinedCalls())
				}
			})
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

type staticConnectionVerifier struct {
	verification workspaceconnection.Verification
}

func (v staticConnectionVerifier) Verify(
	_ context.Context,
	_ workspaceconnection.Descriptor,
	_ string,
) (workspaceconnection.Verification, error) {
	return v.verification, nil
}

func seedLocalAssignmentWithFreshCache(
	t *testing.T,
	workspaceName, contextName, systemNamespace, workspaceUID, targetNamespace string,
) string {
	t.Helper()
	root := initWorkspaceConnectionRepo(t)
	configDir := filepath.Join(t.TempDir(), "tau-config")
	kubeconfigPath := filepath.Join(t.TempDir(), "source-kubeconfig.yaml")
	kubeconfig := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: flex
  cluster:
    server: https://aks-flex.test.invalid
contexts:
- name: %s
  context:
    cluster: flex
    user: researcher
current-context: %s
users:
- name: researcher
  user:
    token: test-token
`, contextName, contextName)
	if err := os.WriteFile(kubeconfigPath, []byte(kubeconfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TAU_CONFIG_DIR", configDir)
	t.Setenv("KUBECONFIG", kubeconfigPath)
	t.Setenv("TAU_CONTEXT", "")
	t.Setenv(systemNamespaceEnvironment, "")

	target, err := resolveWorkspaceConnectionTarget(root, "")
	if err != nil {
		t.Fatal(err)
	}
	descriptor := systemNamespaceTestDescriptor(workspaceName, contextName, systemNamespace)
	now := time.Now().UTC()
	if _, _, err := workspaceconnection.SaveAssignment(
		configDir,
		target.Scope,
		descriptor,
		workspaceUID,
		"context:"+contextName,
		false,
		now,
	); err != nil {
		t.Fatal(err)
	}
	manager := workspaceconnection.Manager{
		ConfigDir:   configDir,
		Interactive: true,
		Input:       strings.NewReader("y\n"),
		Output:      &bytes.Buffer{},
		Credentials: clusteraccess.NewDefaultProvider(clusteraccess.AKSUserCredentialProvider{}),
		Verifier: staticConnectionVerifier{
			verification: workspaceconnection.Verification{
				ContextName:    contextName,
				Namespace:      targetNamespace,
				Queue:          targetNamespace,
				WorkspaceUID:   workspaceUID,
				WorkspacePhase: "Ready",
			},
		},
		Now:        func() time.Time { return now },
		TauVersion: "0.4.10",
	}
	if _, err := manager.Ensure(context.Background(), root); err != nil {
		t.Fatalf("seed cached local assignment connection: %v", err)
	}
	t.Chdir(root)
	return root
}

func TestRunCancelWithLocalAssignmentRejectsCrossNamespaceDiscovery(t *testing.T) {
	seedLocalAssignmentWithFreshCache(
		t,
		"research",
		"aks-flex",
		"",
		"uid-assigned",
		"research-assigned",
	)
	logPath := fakeKubectl(t, `
case "$*" in
  *"-n tau-system get workspaces.tau.azure.com research -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "research" not found' >&2
    exit 1;;
  *"get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"research","namespace":"tau-other","uid":"uid-other","generation":1},"spec":{"target":{"namespace":"research-other"},"queue":"research-other"},"status":{"phase":"Ready","observedGeneration":1,"target":{"resolvedNamespace":"research-other"},"queue":{"localQueue":"research-other"}}}]}'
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
	cmd.SetArgs([]string{"run", "cancel", "train", "--workspace", "research"})
	err := cmd.Execute()
	if err == nil {
		t.Fatalf("expected cancel to fail when assigned workspace disappears, stdout=%q stderr=%q", out.String(), errOut.String())
	}
	if !strings.Contains(strings.ToLower(err.Error()), "not found") {
		t.Fatalf("cancel error = %v, want NotFound for pinned system namespace", err)
	}
	calls, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Contains(string(calls), "--all-namespaces") {
		t.Fatalf("local assignment must not fall back to --all-namespaces discovery:\n%s", calls)
	}
	if strings.Contains(string(calls), " delete ") {
		t.Fatalf("cancel must not delete workloads when assigned workspace disappears:\n%s", calls)
	}
}

func TestRunCancelWithLocalAssignmentRejectsMismatchedWorkspaceUID(t *testing.T) {
	seedLocalAssignmentWithFreshCache(
		t,
		"research",
		"aks-flex",
		tauworkspace.SystemNamespace,
		"uid-assigned",
		"research-assigned",
	)
	logPath := fakeKubectl(t, `
case "$*" in
  *"-n tau-system get workspaces.tau.azure.com research -o json"*)
    printf '%s\n' '{"metadata":{"name":"research","namespace":"tau-system","uid":"uid-recreated","generation":1},"spec":{"target":{"namespace":"research-other"},"queue":"research-other"},"status":{"phase":"Ready","observedGeneration":1,"target":{"resolvedNamespace":"research-other"},"queue":{"localQueue":"research-other"}}}'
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
	cmd.SetArgs([]string{"run", "cancel", "train", "--workspace", "research"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), `active connection workspace UID "uid-assigned" conflicts with TauWorkspace "research" UID "uid-recreated"`) {
		t.Fatalf("cancel error = %v, want UID conflict error", err)
	}
	calls, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Contains(string(calls), " delete ") {
		t.Fatalf("cancel must not delete workloads on UID mismatch:\n%s", calls)
	}
}

func TestWorkspaceInitRepoAndTauGenPersistDiscoveredSystemNamespace(t *testing.T) {
	discoveryScript := `
case "$*" in
  *"-n tau-system get workspaces.tau.azure.com research -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "research" not found' >&2
    exit 1;;
  *"get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"research","namespace":"tau-platform","generation":1},"spec":{"authorization":{"mode":"workspace-rbac"},"role":"tau-researcher-v1"}}]}'
    exit 0;;
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`

	t.Run("tau workspace init-repo kubeconfig", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(systemNamespaceEnvironment, "")
		t.Setenv("TAU_CONTEXT", "")
		fakeKubectl(t, discoveryScript)

		dir := filepath.Join(t.TempDir(), "repo")
		cmd := NewRoot()
		var errOut bytes.Buffer
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{
			"workspace", "init-repo", "discovered-demo",
			"--image", "example.invalid/discovered-demo:latest",
			"--workspace", "research",
			"--kube-context", "aks-flex",
			"--output", dir,
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("workspace init-repo failed: %v\nstderr:\n%s", err, errOut.String())
		}
		connection := readWorkspaceTestFile(t, filepath.Join(dir, "tau", "workspace.connection.yaml"))
		descriptor, err := workspaceconnection.Parse([]byte(connection))
		if err != nil {
			t.Fatalf("parse generated connection: %v\n%s", err, connection)
		}
		if descriptor.Cluster.SystemNamespace != "tau-platform" {
			t.Fatalf("cluster.systemNamespace = %q, want tau-platform\n%s", descriptor.Cluster.SystemNamespace, connection)
		}
		if descriptor.Access.Method != workspaceconnection.AccessMethodKubeconfig {
			t.Fatalf("access.method = %q, want kubeconfig", descriptor.Access.Method)
		}
		if !strings.Contains(errOut.String(), `note: discovered TauGrid system namespace "tau-platform"`) {
			t.Fatalf("stderr missing discovery note:\n%s", errOut.String())
		}
	})

	t.Run("tau-gen init kubeconfig", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(systemNamespaceEnvironment, "")
		t.Setenv("TAU_CONTEXT", "")
		fakeKubectl(t, discoveryScript)

		dir := filepath.Join(t.TempDir(), "repo")
		cmd := NewRepoGenRoot()
		var errOut bytes.Buffer
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{
			"init", "discovered-demo",
			"--image", "example.invalid/discovered-demo:latest",
			"--workspace", "research",
			"--kube-context", "aks-flex",
			"--output", dir,
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("tau-gen init failed: %v\nstderr:\n%s", err, errOut.String())
		}
		connection := readWorkspaceTestFile(t, filepath.Join(dir, "tau", "workspace.connection.yaml"))
		descriptor, err := workspaceconnection.Parse([]byte(connection))
		if err != nil {
			t.Fatalf("parse generated connection: %v\n%s", err, connection)
		}
		if descriptor.Cluster.SystemNamespace != "tau-platform" {
			t.Fatalf("cluster.systemNamespace = %q, want tau-platform\n%s", descriptor.Cluster.SystemNamespace, connection)
		}
	})

	t.Run("AKS access", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(systemNamespaceEnvironment, "")
		t.Setenv("TAU_CONTEXT", "")
		fakeKubectl(t, discoveryScript)

		credentials := scaffoldCredentialProviderFunc(func(
			_ context.Context,
			_ workspaceconnection.Descriptor,
		) ([]byte, error) {
			return []byte("apiVersion: v1\nkind: Config\n"), nil
		})
		dir := filepath.Join(t.TempDir(), "repo")
		cmd := newRepoScaffoldCmdWithCredentials(
			"init-repo NAME",
			"Generate a Python + uv Tau repo scaffold",
			"tau workspace init-repo",
			func(*cobra.Command) workspaceconnection.CredentialProvider {
				return credentials
			},
		)
		var errOut bytes.Buffer
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{
			"discovered-aks-demo",
			"--image", "example.invalid/discovered-aks-demo:latest",
			"--workspace", "research",
			"--azure-subscription-id", "00000000-0000-0000-0000-000000000000",
			"--azure-tenant-id", "11111111-1111-1111-1111-111111111111",
			"--aks-resource-group", "rg-ai",
			"--aks-cluster", "aks-flex",
			"--output", dir,
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("AKS init-repo failed: %v\nstderr:\n%s", err, errOut.String())
		}
		connection := readWorkspaceTestFile(t, filepath.Join(dir, "tau", "workspace.connection.yaml"))
		descriptor, err := workspaceconnection.Parse([]byte(connection))
		if err != nil {
			t.Fatalf("parse generated connection: %v\n%s", err, connection)
		}
		if descriptor.Cluster.SystemNamespace != "tau-platform" {
			t.Fatalf("cluster.systemNamespace = %q, want tau-platform\n%s", descriptor.Cluster.SystemNamespace, connection)
		}
		if descriptor.Access.Method != workspaceconnection.AccessMethodAKS {
			t.Fatalf("access.method = %q, want aks", descriptor.Access.Method)
		}
	})

	t.Run("resolveRepoScaffoldAuthorization copies discovered namespace into opts", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(systemNamespaceEnvironment, "")
		t.Setenv("TAU_CONTEXT", "")
		fakeKubectl(t, discoveryScript)

		kubeOpts := reposcaffold.Options{
			Workspace:       "research",
			KubeContext:     "aks-flex",
			SystemNamespace: tauworkspace.SystemNamespace,
		}
		if err := resolveRepoScaffoldAuthorization(discoverCmd(), &kubeOpts, nil); err != nil {
			t.Fatalf("kubeconfig resolveRepoScaffoldAuthorization() error = %v", err)
		}
		if kubeOpts.SystemNamespace != "tau-platform" {
			t.Fatalf("kubeconfig opts.SystemNamespace = %q, want tau-platform", kubeOpts.SystemNamespace)
		}

		aksOpts := reposcaffold.Options{
			Workspace:           "research",
			AzureSubscriptionID: "00000000-0000-0000-0000-000000000000",
			AzureTenantID:       "11111111-1111-1111-1111-111111111111",
			AKSResourceGroup:    "rg-ai",
			AKSCluster:          "aks-flex",
			SystemNamespace:     tauworkspace.SystemNamespace,
		}
		credentials := scaffoldCredentialProviderFunc(func(context.Context, workspaceconnection.Descriptor) ([]byte, error) {
			return []byte("apiVersion: v1\nkind: Config\n"), nil
		})
		if err := resolveRepoScaffoldAuthorization(discoverCmd(), &aksOpts, credentials); err != nil {
			t.Fatalf("AKS resolveRepoScaffoldAuthorization() error = %v", err)
		}
		if aksOpts.SystemNamespace != "tau-platform" {
			t.Fatalf("AKS opts.SystemNamespace = %q, want tau-platform", aksOpts.SystemNamespace)
		}
	})
}

func TestSystemNamespaceFromCommandIgnoresAssignmentForOtherContext(t *testing.T) {
	seedLocalAssignmentWithFreshCache(
		t,
		"research",
		"aks-flex",
		"tau-custom-a",
		"uid-assigned",
		"research-assigned",
	)

	newCmd := func(args ...string) *cobra.Command {
		cmd := &cobra.Command{Use: "test"}
		cmd.Flags().String("context", "", kubeContextHelp())
		cmd.Flags().String("system-namespace", defaultSystemNamespace(), systemNamespaceHelp())
		if err := cmd.ParseFlags(args); err != nil {
			t.Fatal(err)
		}
		return cmd
	}

	if got := systemNamespaceFromCommand(newCmd()); got != "tau-custom-a" {
		t.Fatalf("default context namespace = %q, want tau-custom-a", got)
	}
	if got := systemNamespaceFromCommand(newCmd("--context", "aks-flex")); got != "tau-custom-a" {
		t.Fatalf("matching context namespace = %q, want tau-custom-a", got)
	}
	if got := systemNamespaceFromCommand(newCmd("--context", "aks-other")); got != tauworkspace.SystemNamespace {
		t.Fatalf("other context namespace = %q, want %s", got, tauworkspace.SystemNamespace)
	}
	if got := systemNamespaceFromCommand(newCmd("--context", "aks-other", "--system-namespace", "tau-explicit")); got != "tau-explicit" {
		t.Fatalf("explicit flag with other context = %q, want tau-explicit", got)
	}
	if got := systemNamespaceFromCommand(newCmd("--context", "aks-flex", "--system-namespace", "tau-explicit")); got != "tau-explicit" {
		t.Fatalf("explicit flag with matching context = %q, want tau-explicit", got)
	}
}

func TestWorkspaceListAutoDiscoversSystemNamespaceAfterContextSwitch(t *testing.T) {
	seedLocalAssignmentWithFreshCache(
		t,
		"research",
		"aks-flex",
		"tau-custom-a",
		"uid-assigned",
		"research-assigned",
	)
	logPath := fakeKubectl(t, `
case "$*" in
  *"--context aks-other -n tau-system get workspaces.tau.azure.com -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[]}'
    exit 0;;
  *"--context aks-other get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"other-ws","namespace":"tau-platform-b","generation":1},"spec":{"target":{"namespace":"other-ns"},"queue":"other-q"},"status":{"phase":"Ready","observedGeneration":1,"target":{"resolvedNamespace":"other-ns"},"queue":{"localQueue":"other-q"}}}]}'
    exit 0;;
  *"--context aks-other -n tau-explicit get workspaces.tau.azure.com -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[]}'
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
	cmd.SetArgs([]string{"workspace", "list", "--context", "aks-other"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("workspace list after context switch failed: %v\nstderr:\n%s", err, errOut.String())
	}
	if !strings.Contains(out.String(), "other-ws") {
		t.Fatalf("workspace list stdout missing discovered workspace:\n%s", out.String())
	}
	if !strings.Contains(errOut.String(), `note: discovered TauGrid system namespace "tau-platform-b"`) {
		t.Fatalf("workspace list stderr missing discovery note:\n%s", errOut.String())
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "tau-custom-a") {
		t.Fatalf("workspace list on aks-other must not query aks-flex system namespace:\n%s", calls)
	}

	if err := os.WriteFile(logPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	explicitCmd := NewRoot()
	var explicitOut, explicitErr bytes.Buffer
	explicitCmd.SetOut(&explicitOut)
	explicitCmd.SetErr(&explicitErr)
	explicitCmd.SetArgs([]string{"workspace", "list", "--context", "aks-other", "--system-namespace", "tau-explicit"})
	if err := explicitCmd.Execute(); err != nil {
		t.Fatalf("explicit workspace list failed: %v\nstderr:\n%s", err, explicitErr.String())
	}
	if !strings.Contains(explicitOut.String(), "no workspaces found") {
		t.Fatalf("explicit workspace list output = %q, want no workspaces found", explicitOut.String())
	}
	calls, err = os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "--all-namespaces") {
		t.Fatalf("explicit --system-namespace must remain authoritative:\n%s", calls)
	}
}

func TestRunLogsWithWorkspaceUsesDiscoveredSystemNamespaceForOffloadedLogs(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("TAU_CONTEXT", "")
	t.Setenv("KUBECONFIG", "")
	t.Setenv(systemNamespaceEnvironment, "")

	logPath := fakeTerminalRayJobLogKubectl(t, "--context worker", "tau-platform", `
  "--context worker -n tau-system get workspaces.tau.azure.com research -o json")
    echo 'Error from server (NotFound): workspaces.tau.azure.com "research" not found' >&2
    exit 1 ;;
  "--context worker get workspaces.tau.azure.com --all-namespaces -o json")
    printf '%s' '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"research","namespace":"tau-platform","uid":"research-uid","generation":1},"spec":{"target":{"namespace":"research-ns"}},"status":{"phase":"Ready","observedGeneration":1,"target":{"resolvedNamespace":"research-ns"}}}]}' ;;`)

	cmd := NewRoot()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"run", "logs", "train", "--workspace", "research", "--context", "worker"})
	err := cmd.ExecuteContext(context.Background())
	assertTerminalRayJobLogConfigMapRead(
		t,
		err,
		logPath,
		"--context worker",
		"tau-platform",
		"-n tau-system get configmap tau-log-connection",
	)
}

func TestDiscoverSystemWorkspacesPropagatesPinResolutionErrors(t *testing.T) {
	t.Run("unreadable local workspace assignment blocks discovery and init-repo", func(t *testing.T) {
		root := initWorkspaceConnectionRepo(t)
		configDir := filepath.Join(t.TempDir(), "tau-config")
		t.Setenv("TAU_CONFIG_DIR", configDir)
		t.Setenv(systemNamespaceEnvironment, "")
		t.Setenv("TAU_CONTEXT", "")
		target, err := resolveWorkspaceConnectionTarget(root, "")
		if err != nil {
			t.Fatal(err)
		}
		_, assignmentPath, err := workspaceconnection.SaveAssignment(
			configDir,
			target.Scope,
			systemNamespaceTestDescriptor("research", "aks-flex", tauworkspace.SystemNamespace),
			"uid-assigned",
			"context:aks-flex",
			false,
			time.Now().UTC(),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(assignmentPath, []byte("{corrupt assignment json"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Chdir(root)

		runner := newWorkspaceDiscoveryScriptedRunner(
			`{"items":[{"metadata":{"name":"research","namespace":"tau-other"}}]}`,
			nil,
		)
		cmd := discoverCmd()
		cmd.Flags().String("system-namespace", tauworkspace.SystemNamespace, systemNamespaceHelp())
		gotNS, _, err := discoverSystemWorkspaces(cmd, runner, "aks-flex", tauworkspace.SystemNamespace)
		if err == nil {
			t.Fatalf("expected corrupt local assignment error, got (%q, nil)", gotNS)
		}
		if len(runner.calls) != 0 {
			t.Fatalf("corrupt local assignment must not query --all-namespaces: %v", runner.joinedCalls())
		}

		logPath := fakeKubectl(t, `
case "$*" in
  *"-n tau-system get workspaces.tau.azure.com research -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "research" not found' >&2
    exit 1;;
  *"get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"research","namespace":"tau-other","generation":1},"spec":{"authorization":{"mode":"workspace-rbac"},"role":"tau-researcher-v1"}}]}'
    exit 0;;
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`)
		outDir := filepath.Join(t.TempDir(), "scaffold")
		initCmd := NewRoot()
		initCmd.SetOut(&bytes.Buffer{})
		initCmd.SetErr(&bytes.Buffer{})
		initCmd.SetArgs([]string{
			"workspace", "init-repo", "corrupt-pin-demo",
			"--image", "example.invalid/demo:latest",
			"--workspace", "research",
			"--kube-context", "aks-flex",
			"--output", outDir,
		})
		if initErr := initCmd.Execute(); initErr == nil {
			t.Fatal("expected init-repo to fail when local assignment cannot be read")
		}
		if _, statErr := os.Stat(filepath.Join(outDir, workspaceconnection.DescriptorRelativePath)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("init-repo must not write descriptor on corrupt local assignment, stat err = %v", statErr)
		}
		calls, readErr := os.ReadFile(logPath)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			t.Fatal(readErr)
		}
		if strings.Contains(string(calls), "--all-namespaces") {
			t.Fatalf("init-repo must not fall back to --all-namespaces when local assignment is unreadable:\n%s", calls)
		}
	})

	t.Run("corrupt checked-in descriptor blocks discovery", func(t *testing.T) {
		root := initWorkspaceConnectionRepo(t)
		descriptorPath := filepath.Join(root, workspaceconnection.DescriptorRelativePath)
		if err := os.MkdirAll(filepath.Dir(descriptorPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(descriptorPath, []byte(":\n  invalid: [yaml"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Chdir(root)
		t.Setenv(systemNamespaceEnvironment, "")

		runner := newWorkspaceDiscoveryScriptedRunner(
			`{"items":[{"metadata":{"name":"research","namespace":"tau-other"}}]}`,
			nil,
		)
		cmd := discoverCmd()
		cmd.Flags().String("system-namespace", tauworkspace.SystemNamespace, systemNamespaceHelp())
		gotNS, _, err := discoverSystemWorkspaces(cmd, runner, "aks-flex", tauworkspace.SystemNamespace)
		if err == nil {
			t.Fatalf("expected corrupt descriptor error, got (%q, nil)", gotNS)
		}
		if len(runner.calls) != 0 {
			t.Fatalf("corrupt descriptor must not query --all-namespaces: %v", runner.joinedCalls())
		}
	})
}

func TestRunLogsImplicitContextUsesDiscoveredSystemNamespaceForOffloadedLogs(t *testing.T) {
	discoveryCases := `
  "--context worker -n tau-system get workspaces.tau.azure.com taugrid-default -o json")
    echo 'Error from server (NotFound): workspaces.tau.azure.com "taugrid-default" not found' >&2
    exit 1 ;;
  "--context worker -n tau-system get workspaces.tau.azure.com -o json")
    printf '%s' '{"apiVersion":"v1","kind":"List","items":[]}' ;;
  "--context worker get workspaces.tau.azure.com --all-namespaces -o json")
    printf '%s' '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"research-primary","namespace":"tau-platform","uid":"research-uid","creationTimestamp":"2026-01-01T00:00:00Z","annotations":{"` + workloadmeta.AnnotationV0PrimaryWorkspace + `":"true"},"generation":1},"spec":{"target":{"namespace":"research-ns"}},"status":{"phase":"Ready","observedGeneration":1,"target":{"resolvedNamespace":"research-ns"}}}]}' ;;`

	for _, tc := range []struct {
		name string
		args []string
	}{
		{
			name: "tau run logs --context without --workspace",
			args: []string{"run", "logs", "train", "--context", "worker"},
		},
		{
			name: "tau logs --context without --workspace",
			args: []string{"logs", "train", "--context", "worker"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("TAU_CONTEXT", "")
			t.Setenv("KUBECONFIG", "")
			t.Setenv(systemNamespaceEnvironment, "")

			logPath := fakeTerminalRayJobLogKubectl(t, "--context worker", "tau-platform", discoveryCases)

			cmd := NewRoot()
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs(tc.args)
			err := cmd.ExecuteContext(context.Background())
			assertTerminalRayJobLogConfigMapRead(
				t,
				err,
				logPath,
				"--context worker",
				"tau-platform",
				"-n tau-system get configmap tau-log-connection",
			)
		})
	}
}

func TestRepoScaffoldRespectsPinnedCustomSystemNamespace(t *testing.T) {
	pinnedWorkspaceJSON := `{"metadata":{"name":"research","namespace":"tau-custom","generation":1},"spec":{"authorization":{"mode":"workspace-rbac"},"role":"tau-researcher-v1"}}`
	pinnedScript := `
case "$*" in
  *"-n tau-custom get workspaces.tau.azure.com research -o json"*)
    printf '%s\n' '` + pinnedWorkspaceJSON + `'
    exit 0;;
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`

	setupPinnedRepo := func(t *testing.T) {
		t.Helper()
		root := initWorkspaceConnectionRepo(t)
		writeRepositoryConnectionDescriptor(
			t,
			root,
			systemNamespaceTestDescriptor("research", "aks-flex", "tau-custom"),
		)
		t.Chdir(root)
		t.Setenv(systemNamespaceEnvironment, "")
		t.Setenv("TAU_CONTEXT", "")
	}

	assertGeneratedPinnedNamespace := func(t *testing.T, dir, wantNS, logPath string) {
		t.Helper()
		connection := readWorkspaceTestFile(t, filepath.Join(dir, "tau", "workspace.connection.yaml"))
		descriptor, err := workspaceconnection.Parse([]byte(connection))
		if err != nil {
			t.Fatalf("parse generated connection: %v\n%s", err, connection)
		}
		if descriptor.Cluster.SystemNamespace != wantNS {
			t.Fatalf("cluster.systemNamespace = %q, want %q\n%s", descriptor.Cluster.SystemNamespace, wantNS, connection)
		}
		calls, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		got := string(calls)
		if !strings.Contains(got, "-n "+wantNS+" get workspaces.tau.azure.com research -o json") {
			t.Fatalf("expected lookup in pinned namespace %q, got calls:\n%s", wantNS, got)
		}
		if strings.Contains(got, "-n tau-system ") || strings.Contains(got, "--all-namespaces") {
			t.Fatalf("must not query tau-system or --all-namespaces when pinned to %q:\n%s", wantNS, got)
		}
	}

	t.Run("tau workspace init-repo queries pinned custom namespace first", func(t *testing.T) {
		setupPinnedRepo(t)
		logPath := fakeKubectl(t, pinnedScript)
		dir := filepath.Join(t.TempDir(), "repo")
		cmd := NewRoot()
		var errOut bytes.Buffer
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{
			"workspace", "init-repo", "pinned-demo",
			"--image", "example.invalid/pinned-demo:latest",
			"--workspace", "research",
			"--kube-context", "aks-flex",
			"--output", dir,
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("workspace init-repo failed: %v\nstderr:\n%s", err, errOut.String())
		}
		assertGeneratedPinnedNamespace(t, dir, "tau-custom", logPath)
	})

	t.Run("tau-gen init queries pinned custom namespace first", func(t *testing.T) {
		setupPinnedRepo(t)
		logPath := fakeKubectl(t, pinnedScript)
		dir := filepath.Join(t.TempDir(), "repo")
		cmd := NewRepoGenRoot()
		var errOut bytes.Buffer
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{
			"init", "pinned-demo",
			"--image", "example.invalid/pinned-demo:latest",
			"--workspace", "research",
			"--kube-context", "aks-flex",
			"--output", dir,
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("tau-gen init failed: %v\nstderr:\n%s", err, errOut.String())
		}
		assertGeneratedPinnedNamespace(t, dir, "tau-custom", logPath)
	})

	t.Run("AKS access queries pinned custom namespace first", func(t *testing.T) {
		setupPinnedRepo(t)
		logPath := fakeKubectl(t, pinnedScript)
		var receivedSystemNamespace string
		credentials := scaffoldCredentialProviderFunc(func(
			_ context.Context,
			descriptor workspaceconnection.Descriptor,
		) ([]byte, error) {
			receivedSystemNamespace = descriptor.Cluster.SystemNamespace
			return []byte("apiVersion: v1\nkind: Config\n"), nil
		})
		dir := filepath.Join(t.TempDir(), "repo")
		cmd := newRepoScaffoldCmdWithCredentials(
			"init-repo NAME",
			"Generate a Python + uv Tau repo scaffold",
			"tau workspace init-repo",
			func(*cobra.Command) workspaceconnection.CredentialProvider {
				return credentials
			},
		)
		var errOut bytes.Buffer
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{
			"pinned-aks-demo",
			"--image", "example.invalid/pinned-aks-demo:latest",
			"--workspace", "research",
			"--azure-subscription-id", "00000000-0000-0000-0000-000000000000",
			"--azure-tenant-id", "11111111-1111-1111-1111-111111111111",
			"--aks-resource-group", "rg-ai",
			"--aks-cluster", "aks-flex",
			"--output", dir,
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("AKS init-repo failed: %v\nstderr:\n%s", err, errOut.String())
		}
		if receivedSystemNamespace != "tau-custom" {
			t.Fatalf("AKS credential descriptor systemNamespace = %q, want tau-custom", receivedSystemNamespace)
		}
		assertGeneratedPinnedNamespace(t, dir, "tau-custom", logPath)
	})

	t.Run("miss in pinned custom namespace does not fall back to discovery", func(t *testing.T) {
		setupPinnedRepo(t)
		logPath := fakeKubectl(t, `
case "$*" in
  *"-n tau-custom get workspaces.tau.azure.com research -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "research" not found' >&2
    exit 1;;
  *"get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"research","namespace":"tau-other","generation":1},"spec":{"authorization":{"mode":"workspace-rbac"},"role":"tau-researcher-v1"}}]}'
    exit 0;;
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`)
		dir := filepath.Join(t.TempDir(), "repo")
		cmd := NewRoot()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{
			"workspace", "init-repo", "missing-pinned-demo",
			"--image", "example.invalid/missing-pinned-demo:latest",
			"--workspace", "research",
			"--kube-context", "aks-flex",
			"--output", dir,
		})
		if err := cmd.Execute(); err == nil {
			t.Fatal("expected init-repo to fail when workspace is missing in pinned namespace")
		}
		if _, statErr := os.Stat(filepath.Join(dir, workspaceconnection.DescriptorRelativePath)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("init-repo must not write descriptor on pinned namespace miss, stat err = %v", statErr)
		}
		calls, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		got := string(calls)
		if !strings.Contains(got, "-n tau-custom get workspaces.tau.azure.com research -o json") {
			t.Fatalf("expected pinned namespace lookup, got:\n%s", got)
		}
		if strings.Contains(got, "-n tau-system ") || strings.Contains(got, "--all-namespaces") {
			t.Fatalf("must not query tau-system or --all-namespaces on pinned miss:\n%s", got)
		}
	})

	t.Run("explicit system-namespace flag overrides repository pin", func(t *testing.T) {
		setupPinnedRepo(t)
		logPath := fakeKubectl(t, `
case "$*" in
  *"-n tau-override get workspaces.tau.azure.com research -o json"*)
    printf '%s\n' '{"metadata":{"name":"research","namespace":"tau-override","generation":1},"spec":{"authorization":{"mode":"workspace-rbac"},"role":"tau-researcher-v1"}}'
    exit 0;;
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`)
		dir := filepath.Join(t.TempDir(), "repo")
		cmd := NewRepoGenRoot()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{
			"init", "override-demo",
			"--image", "example.invalid/override-demo:latest",
			"--workspace", "research",
			"--kube-context", "aks-flex",
			"--system-namespace", "tau-override",
			"--output", dir,
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("tau-gen init with explicit --system-namespace failed: %v", err)
		}
		assertGeneratedPinnedNamespace(t, dir, "tau-override", logPath)
	})
}

func TestResumeConfigMultiProjectCatalogRespectsSelectedProjectPin(t *testing.T) {
	setupCatalogRepo := func(t *testing.T, alphaSystemNamespace string) (string, string) {
		t.Helper()
		root := multiProjectRunRoutingRepo(t)
		alphaDescriptor := systemNamespaceTestDescriptor("alpha-workspace", "taugrid-flex", alphaSystemNamespace)
		alphaRaw, err := yaml.Marshal(alphaDescriptor)
		if err != nil {
			t.Fatal(err)
		}
		writeRunRoutingFile(t, filepath.Join(root, "connections", "alpha.yaml"), string(alphaRaw))
		writeRunRoutingFile(t, filepath.Join(root, "alpha", "tau", "train.yaml"), `schema_version: 1
name: alpha-train
image: example.invalid/alpha:latest
run:
  entrypoint: python train.py
compute:
  gpus: 0
`)
		writeRunRoutingCatalog(t, root, map[string]projectcatalog.ProjectSpec{
			"alpha": {Path: "alpha", Connection: "connections/alpha.yaml", Workspace: "alpha-workspace"},
			"beta":  {Path: "beta", Connection: "connections/shared.yaml", Workspace: "beta-workspace"},
		})
		t.Chdir(root)
		t.Setenv(systemNamespaceEnvironment, "")
		t.Setenv("TAU_CONTEXT", "")
		return root, filepath.Join("alpha", "tau", "train.yaml")
	}

	newResumeCmd := func(hooks resumeCommandHooks) *cobra.Command {
		ensurer := &fakeRunConnectionEnsurer{}
		cmd := newResumeTestCommand(func(*cobra.Command) runConnectionEnsurer { return ensurer }, hooks)
		cmd.PersistentFlags().String("system-namespace", defaultSystemNamespace(), systemNamespaceHelp())
		return cmd
	}

	readyAlphaWorkspace := func(systemNamespace, targetNamespace string) string {
		return fmt.Sprintf(
			`{"metadata":{"name":"alpha-workspace","namespace":%q,"uid":"uid-%s","generation":1},"spec":{"target":{"namespace":%q},"queue":"alpha-q","serviceAccount":"alpha-sa","authorization":{"mode":"workspace-rbac"},"role":"tau-researcher-v1"},"status":{"phase":"Ready","observedGeneration":1,"target":{"resolvedNamespace":%q},"queue":{"localQueue":"alpha-q","clusterQueue":"tau-cq"},"serviceAccount":{"name":"alpha-sa"}}}`,
			systemNamespace,
			systemNamespace,
			targetNamespace,
			targetNamespace,
		)
	}

	t.Run("placement miss under selected project pin stops resume without discovery", func(t *testing.T) {
		_, configRel := setupCatalogRepo(t, "")
		logPath := fakeKubectl(t, `
case "$*" in
  *"--context taugrid-flex -n tau-system get workspaces.tau.azure.com alpha-workspace -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "alpha-workspace" not found' >&2
    exit 1;;
  *"get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[`+readyAlphaWorkspace("tau-other", "wrong-ns")+`]}'
    exit 0;;
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`)
		var statusCalls, deleteCalls, executeCalls int
		cmd := newResumeCmd(resumeCommandHooks{
			fetchStatus: func(context.Context, string, string, string) (status.Snapshot, error) {
				statusCalls++
				snap := failedJobSnapshot("alpha-train")
				snap.Namespace = "wrong-ns"
				snap.Events = []status.Event{{Reason: "Evicted"}}
				return snap, nil
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				deleteCalls++
				return nil
			},
			executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				executeCalls++
				return nil
			},
		})
		cmd.SetArgs([]string{"resume", "alpha-train", "--config", configRel, "--context", "taugrid-flex"})
		if err := cmd.Execute(); err == nil {
			t.Fatal("expected resume to fail when selected project workspace is missing in pinned namespace")
		}
		if statusCalls != 0 || deleteCalls != 0 || executeCalls != 0 {
			t.Fatalf("resume must stop on pinned placement miss: status=%d delete=%d execute=%d", statusCalls, deleteCalls, executeCalls)
		}
		calls, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(calls), "--all-namespaces") {
			t.Fatalf("resume placement lookup must not fall back to --all-namespaces under selected project pin:\n%s", calls)
		}
	})

	t.Run("refresh miss before replacement under selected project pin stops resume before deletion", func(t *testing.T) {
		_, configRel := setupCatalogRepo(t, "")
		counterFile := filepath.Join(t.TempDir(), "get-count")
		logPath := fakeKubectl(t, `
case "$*" in
  *"--context taugrid-flex -n tau-system get workspaces.tau.azure.com alpha-workspace -o json"*)
    if [ ! -f "`+counterFile+`" ]; then
      touch "`+counterFile+`"
      printf '%s\n' '`+readyAlphaWorkspace("tau-system", "alpha-ns")+`'
      exit 0
    fi
    echo 'Error from server (NotFound): workspaces.tau.azure.com "alpha-workspace" not found' >&2
    exit 1;;
  *"get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[`+readyAlphaWorkspace("tau-other", "alpha-ns")+`]}'
    exit 0;;
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`)
		var deleteCalls, executeCalls int
		cmd := newResumeCmd(resumeCommandHooks{
			fetchStatus: func(_ context.Context, kubeContext, ns, name string) (status.Snapshot, error) {
				if kubeContext != "taugrid-flex" || ns != "alpha-ns" || name != "alpha-train" {
					t.Fatalf("fetchStatus(%q, %q, %q), want (taugrid-flex, alpha-ns, alpha-train)", kubeContext, ns, name)
				}
				snap := failedJobSnapshot(name)
				snap.Namespace = ns
				snap.Events = []status.Event{{Reason: "Evicted"}}
				return snap, nil
			},
			validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				return nil
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				deleteCalls++
				return nil
			},
			executeTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				executeCalls++
				return nil
			},
		})
		cmd.SetArgs([]string{"resume", "alpha-train", "--config", configRel, "--context", "taugrid-flex"})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), `refreshing TauWorkspace "alpha-workspace" before resume`) {
			t.Fatalf("expected refresh failure under selected project pin, got: %v", err)
		}
		if deleteCalls != 0 || executeCalls != 0 {
			t.Fatalf("resume must not delete or resubmit on pinned refresh miss: delete=%d execute=%d", deleteCalls, executeCalls)
		}
		calls, readErr := os.ReadFile(logPath)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if strings.Contains(string(calls), "--all-namespaces") {
			t.Fatalf("resume refresh lookup must not fall back to --all-namespaces under selected project pin:\n%s", calls)
		}
	})

	t.Run("selected project custom systemNamespace is used for placement and refresh", func(t *testing.T) {
		_, configRel := setupCatalogRepo(t, "tau-alpha")
		logPath := fakeKubectl(t, `
case "$*" in
  *"--context taugrid-flex -n tau-alpha get workspaces.tau.azure.com alpha-workspace -o json"*)
    printf '%s\n' '`+readyAlphaWorkspace("tau-alpha", "alpha-ns")+`'
    exit 0;;
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`)
		var deleteCalls, executeCalls int
		var executedTarget resolvedRunTarget
		cmd := newResumeCmd(resumeCommandHooks{
			fetchStatus: func(_ context.Context, kubeContext, ns, name string) (status.Snapshot, error) {
				if kubeContext != "taugrid-flex" || ns != "alpha-ns" || name != "alpha-train" {
					t.Fatalf("fetchStatus(%q, %q, %q), want (taugrid-flex, alpha-ns, alpha-train)", kubeContext, ns, name)
				}
				snap := failedJobSnapshot(name)
				snap.Namespace = ns
				snap.Events = []status.Event{{Reason: "Evicted"}}
				return snap, nil
			},
			validateTarget: func(*cobra.Command, resolvedRunTarget, string, runExperimentMetadata) error {
				return nil
			},
			deleteOld: func(context.Context, string, string, string, io.Writer) error {
				deleteCalls++
				return nil
			},
			executeTarget: func(_ *cobra.Command, target resolvedRunTarget, _ string, _ runExperimentMetadata) error {
				executeCalls++
				executedTarget = target
				return nil
			},
		})
		cmd.SetArgs([]string{"resume", "alpha-train", "--config", configRel, "--context", "taugrid-flex"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("resume with custom pinned project namespace failed: %v", err)
		}
		if deleteCalls != 1 || executeCalls != 1 || executedTarget.namespace() != "alpha-ns" {
			t.Fatalf("unexpected resume execution: delete=%d execute=%d namespace=%q", deleteCalls, executeCalls, executedTarget.namespace())
		}
		calls, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		got := string(calls)
		if count := strings.Count(got, "-n tau-alpha get workspaces.tau.azure.com alpha-workspace -o json"); count != 2 {
			t.Fatalf("expected 2 lookups in tau-alpha (placement + refresh), got %d:\n%s", count, got)
		}
		if strings.Contains(got, "-n tau-system ") || strings.Contains(got, "--all-namespaces") {
			t.Fatalf("must not query tau-system or --all-namespaces when project pins tau-alpha:\n%s", got)
		}
	})
}

func writeSystemNamespaceRunFixture(t *testing.T, dir, policyWorkspace string) string {
	t.Helper()
	writeRunRoutingFile(t, filepath.Join(dir, "train.py"), "print('ok')\n")
	cfg := "name: demo-cpu\n" +
		"engine: job\n" +
		"image: example.invalid/demo:latest\n" +
		"entrypoint: train.py\n" +
		"compute:\n" +
		"  gpus: 0\n" +
		"  cpu_request: \"1\"\n" +
		"  memory_request: 1Gi\n"
	if policyWorkspace != "" {
		cfg += "policy:\n  workspace: " + policyWorkspace + "\n"
	}
	configPath := filepath.Join(dir, "tau.yaml")
	writeRunRoutingFile(t, configPath, cfg)
	return configPath
}

func installSystemNamespaceRunProfile(t *testing.T, namespaces ...string) {
	t.Helper()
	localQueues := make([]profile.ResolvedLocalQueue, 0, len(namespaces))
	for _, ns := range namespaces {
		localQueues = append(localQueues, profile.ResolvedLocalQueue{
			Namespace:    ns,
			Name:         "research-lq",
			ClusterQueue: "tau-ws-research",
		})
	}
	installClusterProfileClientForTest(t, profile.ResolvedWorkloadProfile{
		WorkloadProfile: profile.WorkloadProfile{
			Name:              "research.cpu",
			Applicability:     profile.ProfileApplicability{Namespaces: namespaces},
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
		LocalQueues: localQueues,
	})
}

func readyRunWorkspaceJSON(name, systemNS, targetNS string, primary bool) string {
	annotations := ""
	if primary {
		annotations = fmt.Sprintf(`,"annotations":{%q:"true"}`, workloadmeta.AnnotationV0PrimaryWorkspace)
	}
	return fmt.Sprintf(
		`{"metadata":{"name":%q,"namespace":%q,"uid":"uid-%s","creationTimestamp":"2026-01-01T00:00:00Z","generation":1%s},"spec":{"target":{"namespace":%q},"queue":"research-lq","serviceAccount":"research-sa"},"status":{"phase":"Ready","observedGeneration":1,"target":{"resolvedNamespace":%q},"queue":{"localQueue":"research-lq","clusterQueue":"tau-ws-research"},"serviceAccount":{"name":"research-sa"}}}`,
		name,
		systemNS,
		systemNS,
		annotations,
		targetNS,
		targetNS,
	)
}

const runSubmissionKubectlCases = `
  *localqueue.kueue.x-k8s.io*)
    printf '%s\n' '{"metadata":{"name":"research-lq"},"spec":{"clusterQueue":"tau-ws-research"}}'
    exit 0;;
  *clusterqueue.kueue.x-k8s.io*)
    printf '%s\n' '{"metadata":{"name":"tau-ws-research"},"spec":{"resourceGroups":[{"coveredResources":["cpu","memory"],"flavors":[{"name":"cpu-default","resources":[{"name":"cpu","nominalQuota":"8"},{"name":"memory","nominalQuota":"16Gi"}]}]}]},"status":{"conditions":[{"type":"Active","status":"True"}]}}'
    exit 0;;
  *"create -n "*)
    cat >/dev/null
    echo "job.batch/demo-cpu created (server dry run)"
    exit 0;;
`

func TestRunPrimaryRefreshStaysScopedToSelectedNamespace(t *testing.T) {
	for _, tc := range []struct {
		name              string
		policyWorkspace   string
		extraArgs         []string
		kubectlScript     func(t *testing.T) string
		wantErr           bool
		wantAllNamespaces int
		wantCreateNS      string
	}{
		{
			name:      "refresh miss after primary selection in tau-system stops without rediscovery",
			extraArgs: []string{"--context", "worker", "--dry-run=server"},
			kubectlScript: func(t *testing.T) string {
				return `
case "$*" in
  *"--context worker -n tau-system get workspaces.tau.azure.com taugrid-default -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "taugrid-default" not found' >&2
    exit 1;;
  *"--context worker -n tau-system get workspaces.tau.azure.com -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[` + readyRunWorkspaceJSON("research", "tau-system", "research-system", true) + `]}'
    exit 0;;
  *"--context worker -n tau-system get workspaces.tau.azure.com research -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "research" not found' >&2
    exit 1;;
  *"get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[` + readyRunWorkspaceJSON("research", "tau-other", "wrong-ns", false) + `]}'
    exit 0;;` + runSubmissionKubectlCases + `
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`
			},
			wantErr:           true,
			wantAllNamespaces: 0,
		},
		{
			name:            "unpinned first named lookup from config preserves discovery",
			policyWorkspace: "research",
			extraArgs:       []string{"--dry-run=server"},
			kubectlScript: func(t *testing.T) string {
				return `
case "$*" in
  *"-n tau-system get workspaces.tau.azure.com research -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "research" not found' >&2
    exit 1;;
  *"get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[` + readyRunWorkspaceJSON("research", "tau-platform", "research-platform", false) + `]}'
    exit 0;;` + runSubmissionKubectlCases + `
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`
			},
			wantErr:           false,
			wantAllNamespaces: 1,
			wantCreateNS:      "research-platform",
		},
		{
			name:      "unpinned implicit primary discovery preserves custom namespace and refreshes in it",
			extraArgs: []string{"--context", "worker", "--dry-run=server"},
			kubectlScript: func(t *testing.T) string {
				return `
case "$*" in
  *"--context worker -n tau-system get workspaces.tau.azure.com taugrid-default -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "taugrid-default" not found' >&2
    exit 1;;
  *"--context worker -n tau-system get workspaces.tau.azure.com -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[]}'
    exit 0;;
  *"--context worker get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[` + readyRunWorkspaceJSON("research", "tau-platform", "research-platform", true) + `]}'
    exit 0;;
  *"--context worker -n tau-platform get workspaces.tau.azure.com research -o json"*)
    printf '%s\n' '` + readyRunWorkspaceJSON("research", "tau-platform", "research-platform", true) + `'
    exit 0;;` + runSubmissionKubectlCases + `
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`
			},
			wantErr:           false,
			wantAllNamespaces: 1,
			wantCreateNS:      "research-platform",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			t.Setenv(systemNamespaceEnvironment, "")
			t.Setenv("TAU_CONTEXT", "")
			installSystemNamespaceRunProfile(t, "research-system", "research-platform", "wrong-ns")
			configPath := writeSystemNamespaceRunFixture(t, root, tc.policyWorkspace)
			logPath := fakeKubectl(t, tc.kubectlScript(t))

			cmd := NewRoot()
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetArgs(append([]string{"run", "--config", configPath}, tc.extraArgs...))
			err := cmd.Execute()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil\nstdout:\n%s\nstderr:\n%s", out.String(), errOut.String())
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errOut.String())
			}

			rawCalls, readErr := os.ReadFile(logPath)
			if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
				t.Fatal(readErr)
			}
			calls := string(rawCalls)
			if got := strings.Count(calls, "--all-namespaces"); got != tc.wantAllNamespaces {
				t.Fatalf("--all-namespaces count = %d, want %d\ncalls:\n%s", got, tc.wantAllNamespaces, calls)
			}
			if tc.wantCreateNS == "" {
				if strings.Contains(calls, "create -n ") {
					t.Fatalf("must not submit workload on miss:\ncalls:\n%s", calls)
				}
			} else if !strings.Contains(calls, "create -n "+tc.wantCreateNS+" ") {
				t.Fatalf("expected workload create in %q:\ncalls:\n%s", tc.wantCreateNS, calls)
			}
		})
	}
}

func TestRunConfigSourceGovernsSystemNamespaceDiscovery(t *testing.T) {
	corruptLocalAssignment := func(t *testing.T, repoRoot, configDir string) {
		t.Helper()
		target, err := resolveWorkspaceConnectionTarget(repoRoot, "")
		if err != nil {
			t.Fatal(err)
		}
		_, assignmentPath, err := workspaceconnection.SaveAssignment(
			configDir,
			target.Scope,
			systemNamespaceTestDescriptor("research", "ctx", tauworkspace.SystemNamespace),
			"uid-assigned",
			"context:ctx",
			false,
			time.Now().UTC(),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(assignmentPath, []byte("{corrupt assignment json"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	discoveryScript := `
case "$*" in
  *"--context ctx -n tau-system get workspaces.tau.azure.com research -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "research" not found' >&2
    exit 1;;
  *"--context ctx -n tau-system get workspaces.tau.azure.com taugrid-default -o json"*)
    echo 'Error from server (NotFound): workspaces.tau.azure.com "taugrid-default" not found' >&2
    exit 1;;
  *"--context ctx -n tau-system get workspaces.tau.azure.com -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[]}'
    exit 0;;
  *"--context ctx get workspaces.tau.azure.com --all-namespaces -o json"*)
    printf '%s\n' '{"apiVersion":"v1","kind":"List","items":[` + readyRunWorkspaceJSON("research", "tau-platform", "research-platform", true) + `]}'
    exit 0;;
  *"--context ctx -n tau-platform get workspaces.tau.azure.com research -o json"*)
    printf '%s\n' '` + readyRunWorkspaceJSON("research", "tau-platform", "research-platform", true) + `'
    exit 0;;` + runSubmissionKubectlCases + `
  *)
    echo "unexpected kubectl args: $*" >&2
    exit 1;;
esac
`

	for _, tc := range []struct {
		name              string
		corruptConfigRepo bool
		corruptCWDRepo    bool
		args              []string
		wantErr           bool
		wantAllNamespaces int
		wantCreateNS      string
	}{
		{
			name:              "named run from outside repo stops on unreadable local assignment in config repo",
			corruptConfigRepo: true,
			args:              []string{"--workspace", "research", "--context", "ctx", "--dry-run=server"},
			wantErr:           true,
			wantAllNamespaces: 0,
		},
		{
			name:              "implicit run from outside repo stops on unreadable local assignment in config repo",
			corruptConfigRepo: true,
			args:              []string{"--context", "ctx", "--dry-run=server"},
			wantErr:           true,
			wantAllNamespaces: 0,
		},
		{
			name:              "genuinely unpinned named run preserves discovery even when CWD has unreadable assignment",
			corruptConfigRepo: false,
			corruptCWDRepo:    true,
			args:              []string{"--workspace", "research", "--context", "ctx", "--dry-run=server"},
			wantErr:           false,
			wantAllNamespaces: 1,
			wantCreateNS:      "research-platform",
		},
		{
			name:              "genuinely unpinned implicit run preserves discovery even when CWD has unreadable assignment",
			corruptConfigRepo: false,
			corruptCWDRepo:    true,
			args:              []string{"--context", "ctx", "--dry-run=server"},
			wantErr:           false,
			wantAllNamespaces: 1,
			wantCreateNS:      "research-platform",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configDir := filepath.Join(t.TempDir(), "tau-config")
			t.Setenv("TAU_CONFIG_DIR", configDir)
			t.Setenv(systemNamespaceEnvironment, "")
			t.Setenv("TAU_CONTEXT", "")
			installSystemNamespaceRunProfile(t, "research-platform")

			outside := t.TempDir()
			var trainingRepo string
			if tc.corruptCWDRepo {
				outside = initWorkspaceConnectionRepo(t)
				corruptLocalAssignment(t, outside, configDir)
				trainingRepo = t.TempDir()
			} else {
				trainingRepo = filepath.Join(outside, "training")
				if err := os.MkdirAll(trainingRepo, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.corruptConfigRepo {
				if output, gitErr := exec.Command("git", "-C", trainingRepo, "init", "--quiet").CombinedOutput(); gitErr != nil {
					t.Fatalf("git init: %v\n%s", gitErr, output)
				}
				corruptLocalAssignment(t, trainingRepo, configDir)
			}
			configPath := writeSystemNamespaceRunFixture(t, trainingRepo, "")
			configArg := configPath
			if rel, relErr := filepath.Rel(outside, configPath); relErr == nil && !strings.HasPrefix(rel, "..") {
				configArg = rel
			}
			t.Chdir(outside)

			logPath := fakeKubectl(t, discoveryScript)

			cmd := NewRoot()
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetArgs(append([]string{"run", "--config", configArg}, tc.args...))
			err := cmd.Execute()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil\nstdout:\n%s\nstderr:\n%s", out.String(), errOut.String())
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errOut.String())
			}

			rawCalls, readErr := os.ReadFile(logPath)
			if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
				t.Fatal(readErr)
			}
			calls := string(rawCalls)
			if got := strings.Count(calls, "--all-namespaces"); got != tc.wantAllNamespaces {
				t.Fatalf("--all-namespaces count = %d, want %d\ncalls:\n%s", got, tc.wantAllNamespaces, calls)
			}
			if tc.wantCreateNS == "" {
				if strings.Contains(calls, "create -n ") {
					t.Fatalf("must not submit workload on pin error:\ncalls:\n%s", calls)
				}
			} else if !strings.Contains(calls, "create -n "+tc.wantCreateNS+" ") {
				t.Fatalf("expected workload create in %q:\ncalls:\n%s", tc.wantCreateNS, calls)
			}
		})
	}
}
