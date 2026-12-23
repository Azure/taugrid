// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/cli/internal/workspaceconnection"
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

func TestSystemNamespaceFromCommandFallsBackToActiveWorkspaceCache(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(systemNamespaceEnvironment, "")
	t.Setenv(tauContextEnv, "")
	configDir := t.TempDir()
	t.Setenv("TAU_CONFIG_DIR", configDir)
	writeActiveWorkspaceCacheForTest(t, configDir, "aks-ai-runtime-flex", "tau-platform")

	cmd := newSystemNamespaceTestCommand()
	if got := systemNamespaceFromCommand(cmd); got != "tau-platform" {
		t.Fatalf("systemNamespaceFromCommand() = %q, want tau-platform", got)
	}
}

func TestSystemNamespaceFromCommandMatchesActiveWorkspaceCacheContext(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(systemNamespaceEnvironment, "")
	t.Setenv(tauContextEnv, "")
	configDir := t.TempDir()
	t.Setenv("TAU_CONFIG_DIR", configDir)
	writeActiveWorkspaceCacheForTest(t, configDir, "aks-ai-runtime-flex", "tau-platform")

	matching := newSystemNamespaceTestCommand()
	if err := matching.Flags().Set("context", "aks-ai-runtime-flex"); err != nil {
		t.Fatal(err)
	}
	if got := systemNamespaceFromCommand(matching); got != "tau-platform" {
		t.Fatalf("matching --context = %q, want tau-platform", got)
	}

	mismatched := newSystemNamespaceTestCommand()
	if err := mismatched.Flags().Set("context", "other-cluster"); err != nil {
		t.Fatal(err)
	}
	if got := systemNamespaceFromCommand(mismatched); got != tauworkspace.SystemNamespace {
		t.Fatalf("mismatched --context = %q, want %s", got, tauworkspace.SystemNamespace)
	}

	t.Setenv(tauContextEnv, "aks-ai-runtime-flex")
	envMatching := newSystemNamespaceTestCommand()
	if got := systemNamespaceFromCommand(envMatching); got != "tau-platform" {
		t.Fatalf("matching $TAU_CONTEXT = %q, want tau-platform", got)
	}

	t.Setenv(tauContextEnv, "other-cluster")
	envMismatched := newSystemNamespaceTestCommand()
	if got := systemNamespaceFromCommand(envMismatched); got != tauworkspace.SystemNamespace {
		t.Fatalf("mismatched $TAU_CONTEXT = %q, want %s", got, tauworkspace.SystemNamespace)
	}

	writeActiveWorkspaceCacheForTest(t, configDir, "", "tau-platform")
	wildcardCache := newSystemNamespaceTestCommand()
	if err := wildcardCache.Flags().Set("context", "any-cluster"); err != nil {
		t.Fatal(err)
	}
	if got := systemNamespaceFromCommand(wildcardCache); got != "tau-platform" {
		t.Fatalf("empty cache context = %q, want tau-platform", got)
	}
}

func TestSystemNamespaceFromCommandPrecedenceOverActiveWorkspaceCache(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("TAU_CONFIG_DIR", configDir)
	t.Setenv(tauContextEnv, "")
	writeActiveWorkspaceCacheForTest(t, configDir, "aks-ai-runtime-flex", "tau-platform")

	outsideDir := t.TempDir()
	t.Chdir(outsideDir)
	t.Setenv(systemNamespaceEnvironment, "env-system")
	envCmd := newSystemNamespaceTestCommand()
	if got := systemNamespaceFromCommand(envCmd); got != "env-system" {
		t.Fatalf("env precedence = %q, want env-system", got)
	}

	flagCmd := newSystemNamespaceTestCommand()
	if err := flagCmd.Flags().Set("system-namespace", "flag-system"); err != nil {
		t.Fatal(err)
	}
	if got := systemNamespaceFromCommand(flagCmd); got != "flag-system" {
		t.Fatalf("flag precedence = %q, want flag-system", got)
	}

	repoRoot := initWorkspaceConnectionRepo(t)
	descriptor := strings.Replace(
		testWorkspaceConnectionDescriptor,
		"contextName: aks-flex",
		"contextName: aks-flex\n  systemNamespace: repo-system",
		1,
	)
	descriptorPath := filepath.Join(repoRoot, "tau", "workspace.connection.yaml")
	if err := os.MkdirAll(filepath.Dir(descriptorPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(descriptorPath, []byte(descriptor), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repoRoot)
	repoCmd := newSystemNamespaceTestCommand()
	if got := systemNamespaceFromCommand(repoCmd); got != "repo-system" {
		t.Fatalf("repo precedence = %q, want repo-system", got)
	}

	repoFlagCmd := newSystemNamespaceTestCommand()
	if err := repoFlagCmd.Flags().Set("system-namespace", "flag-over-repo"); err != nil {
		t.Fatal(err)
	}
	if got := systemNamespaceFromCommand(repoFlagCmd); got != "flag-over-repo" {
		t.Fatalf("flag over repo precedence = %q, want flag-over-repo", got)
	}
}

func TestSystemNamespaceFromCommandIgnoresInvalidOrEmptyCache(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(systemNamespaceEnvironment, "")
	t.Setenv(tauContextEnv, "")
	configDir := t.TempDir()
	t.Setenv("TAU_CONFIG_DIR", configDir)

	writeActiveWorkspaceCacheForTest(t, configDir, "aks-ai-runtime-flex", "")
	if got := systemNamespaceFromCommand(newSystemNamespaceTestCommand()); got != tauworkspace.SystemNamespace {
		t.Fatalf("empty cached systemNamespace = %q, want %s", got, tauworkspace.SystemNamespace)
	}

	cachePath := filepath.Join(configDir, activeWorkspaceCacheFilename)
	if err := os.WriteFile(cachePath, []byte(`{"schema":"tau.active-workspace.v999","systemNamespace":"tau-platform"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := systemNamespaceFromCommand(newSystemNamespaceTestCommand()); got != tauworkspace.SystemNamespace {
		t.Fatalf("unsupported schema = %q, want %s", got, tauworkspace.SystemNamespace)
	}
}

func TestSystemNamespaceForConnectionRespectsConnectionContextAgainstCache(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(systemNamespaceEnvironment, "")
	t.Setenv(tauContextEnv, "")
	configDir := t.TempDir()
	t.Setenv("TAU_CONFIG_DIR", configDir)
	writeActiveWorkspaceCacheForTest(t, configDir, "aks-ai-runtime-flex", "tau-platform")

	cmd := newSystemNamespaceTestCommand()
	if got := systemNamespaceForConnection(cmd, workspaceconnection.ActiveConnection{
		ContextName: "aks-ai-runtime-flex",
	}); got != "tau-platform" {
		t.Fatalf("matching connection context = %q, want tau-platform", got)
	}
	if got := systemNamespaceForConnection(cmd, workspaceconnection.ActiveConnection{
		ContextName: "other-cluster",
	}); got != tauworkspace.SystemNamespace {
		t.Fatalf("mismatched connection context = %q, want %s", got, tauworkspace.SystemNamespace)
	}
}

func TestWorkspaceListUsesCachedSystemNamespaceOutsideRepo(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(systemNamespaceEnvironment, "")
	t.Setenv(tauContextEnv, "")
	configDir := t.TempDir()
	t.Setenv("TAU_CONFIG_DIR", configDir)
	writeActiveWorkspaceCacheForTest(t, configDir, "aks-ai-runtime-flex", "tau-platform")

	logPath := fakeKubectl(t, `printf '%s\n' '{"items":[{"metadata":{"name":"research"},"spec":{"target":{"namespace":"research"},"queue":"jobqueue"},"status":{"phase":"Ready","target":{"resolvedNamespace":"research"},"queue":{"localQueue":"jobqueue"}}}]}'`)
	cmd := NewRoot()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"workspace", "list", "--context", "aks-ai-runtime-flex"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("workspace list failed: %v\nstderr:\n%s", err, stderr.String())
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	wantCall := "--context aks-ai-runtime-flex -n tau-platform get workspaces.tau.azure.com -o json"
	if !strings.Contains(string(calls), wantCall) {
		t.Fatalf("kubectl calls = %q, want %q", string(calls), wantCall)
	}
	if !strings.Contains(stdout.String(), "research") {
		t.Fatalf("workspace list output missing research:\n%s", stdout.String())
	}
}

func newSystemNamespaceTestCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "test"}
	cmd.Flags().String("system-namespace", defaultSystemNamespace(), systemNamespaceHelp())
	cmd.Flags().String("context", defaultKubeContext(), kubeContextHelp())
	return cmd
}

func writeActiveWorkspaceCacheForTest(t *testing.T, configDir, contextName, systemNamespace string) {
	t.Helper()
	err := persistActiveWorkspaceCache(
		configDir,
		nil,
		workspaceconnection.ActiveConnection{
			ContextName:     contextName,
			SystemNamespace: systemNamespace,
		},
		workspacePlacement{
			Workspace:    "research",
			WorkspaceUID: "workspace-uid",
			Namespace:    "research",
			LocalQueue:   "jobqueue",
			ClusterQueue: "tau-ws-research",
		},
		time.Date(2026, time.December, 16, 0, 0, 0, 0, time.UTC),
	)
	if err != nil {
		t.Fatal(err)
	}
}
