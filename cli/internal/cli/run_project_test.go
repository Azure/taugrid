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
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/Azure/taugrid/cli/internal/projectcatalog"
	"github.com/Azure/taugrid/cli/internal/reposcaffold"
	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/cli/internal/workspaceconnection"
)

const runRoutingDescriptor = `schema: tau.workspace.connection.v1
workspace: sample
cluster:
  contextName: taugrid-flex
access:
  method: kubeconfig
authorization:
  mode: workspace-rbac
  requiredRole: tau-researcher-v1
requirements:
  minTauVersion: 0.3.0
network:
  privateCluster: false
`

func TestResolveRunRequestCatalogSelection(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	writeRunRoutingFile(t, filepath.Join(root, "beta", "tau", "eval.yaml"), "name: beta-eval\n")
	explicit := filepath.Join(root, "alpha", "experiments", "ablation", "tau.yaml")
	writeRunRoutingFile(t, explicit, "name: alpha-ablation\n")

	t.Run("unique target from root", func(t *testing.T) {
		resolution, err := resolveRunRequest(root, "", "", "eval")
		if err != nil {
			t.Fatal(err)
		}

		if resolution.Project == nil || resolution.Project.Name != "beta" {
			t.Fatalf("project = %#v", resolution.Project)
		}
		if resolution.Input.ConfigPath != filepath.Join(root, "beta", "tau", "eval.yaml") {
			t.Fatalf("config = %q", resolution.Input.ConfigPath)
		}
	})
	t.Run("explicit config derives unrelated repository", func(t *testing.T) {
		resolution, err := resolveRunRequest(t.TempDir(), "", explicit, "")
		if err != nil {
			t.Fatal(err)
		}
		if resolution.Project == nil || resolution.Project.Name != "alpha" {
			t.Fatalf("project = %#v", resolution.Project)
		}
	})
	t.Run("context cannot resolve duplicate target", func(t *testing.T) {
		_, err := resolveRunRequest(root, "", "", "train")
		if err == nil || !strings.Contains(err.Error(), "alpha, beta") {
			t.Fatalf("expected duplicate target ambiguity, got %v", err)
		}
	})
}

func TestResolveRunRequestCarriesCatalogWorkspace(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	writeRunRoutingCatalog(t, root, map[string]projectcatalog.ProjectSpec{
		"alpha": {Path: "alpha", Connection: "connections/shared.yaml", Workspace: "alpha-workspace"},
		"beta":  {Path: "beta", Connection: "connections/shared.yaml", Workspace: "beta-workspace"},
	})
	resolution, err := resolveRunRequest(root, "beta", "", "train")
	if err != nil {
		t.Fatal(err)
	}
	if resolution.Project == nil || resolution.Project.Workspace != "beta-workspace" {
		t.Fatalf("project = %#v", resolution.Project)
	}
	if resolution.Connection.Workspace != "beta-workspace" {
		t.Fatalf("connection source workspace = %q", resolution.Connection.Workspace)
	}
}

func TestResolveRunRequestConfigSymlinkOwnership(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup requires elevated privileges on Windows")
	}
	root := multiProjectRunRoutingRepo(t)
	actual := filepath.Join(root, "alpha", "experiments", "actual", "tau.yaml")
	writeRunRoutingFile(t, actual, "name: symlink-config\n")

	t.Run("external link to catalog config is rejected", func(t *testing.T) {
		external := filepath.Join(t.TempDir(), "tau.yaml")
		if err := os.Symlink(actual, external); err != nil {
			t.Fatal(err)
		}
		_, err := resolveRunRequest(filepath.Dir(external), "", external, "")
		if err == nil || !strings.Contains(err.Error(), "not owned by any Tau project") {
			t.Fatalf("expected external symlink ownership failure, got %v", err)
		}
	})

	t.Run("internal link preserves lexical config path", func(t *testing.T) {
		link := filepath.Join(root, "alpha", "experiments", "linked", "tau.yaml")
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(actual, link); err != nil {
			t.Fatal(err)
		}
		relative, err := filepath.Rel(root, link)
		if err != nil {
			t.Fatal(err)
		}
		resolution, err := resolveRunRequest(root, "", relative, "")
		if err != nil {
			t.Fatal(err)
		}
		if resolution.Project == nil || resolution.Project.Name != "alpha" {
			t.Fatalf("project = %#v", resolution.Project)
		}
		if resolution.Input.ConfigPath != relative {
			t.Fatalf("config path = %q, want lexical spelling %q", resolution.Input.ConfigPath, relative)
		}
	})

	t.Run("internal link escaping project is rejected", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "tau.yaml")
		writeRunRoutingFile(t, outside, "name: outside\n")
		link := filepath.Join(root, "alpha", "experiments", "escape", "tau.yaml")
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		_, err := resolveRunRequest(root, "", link, "")
		if err == nil || !strings.Contains(err.Error(), "not owned by any Tau project") {
			t.Fatalf("expected escaping symlink ownership failure, got %v", err)
		}
	})

	t.Run("internal directory link escaping project is rejected", func(t *testing.T) {
		outsideDir := t.TempDir()
		writeRunRoutingFile(t, filepath.Join(outsideDir, "tau.yaml"), "name: outside-directory\n")
		linkDir := filepath.Join(root, "alpha", "experiments", "directory-escape")
		if err := os.Symlink(outsideDir, linkDir); err != nil {
			t.Fatal(err)
		}
		_, err := resolveRunRequest(root, "", filepath.Join(linkDir, "tau.yaml"), "")
		if err == nil || !strings.Contains(err.Error(), "not owned by any Tau project") {
			t.Fatalf("expected directory symlink ownership failure, got %v", err)
		}
	})

	t.Run("link into nested Git repository is rejected", func(t *testing.T) {
		nested := filepath.Join(root, "alpha", "nested-repo")
		initRunRoutingRepo(t, nested)
		nestedConfig := filepath.Join(nested, "tau.yaml")
		writeRunRoutingFile(t, nestedConfig, "name: nested\n")
		link := filepath.Join(root, "alpha", "experiments", "nested-link.yaml")
		if err := os.Symlink(nestedConfig, link); err != nil {
			t.Fatal(err)
		}
		_, err := resolveRunRequest(root, "", link, "")
		if err == nil || !strings.Contains(err.Error(), "crosses Git worktrees") {
			t.Fatalf("expected nested Git boundary failure, got %v", err)
		}
	})

	t.Run("directory link into nested Git repository is rejected", func(t *testing.T) {
		nested := t.TempDir()
		initRunRoutingRepo(t, nested)
		writeRunRoutingFile(t, filepath.Join(nested, "tau.yaml"), "name: nested-directory\n")
		linkDir := filepath.Join(root, "alpha", "experiments", "nested-directory")
		if err := os.Symlink(nested, linkDir); err != nil {
			t.Fatal(err)
		}
		_, err := resolveRunRequest(root, "", filepath.Join(linkDir, "tau.yaml"), "")
		if err == nil || !strings.Contains(err.Error(), "crosses Git worktrees") {
			t.Fatalf("expected nested Git directory boundary failure, got %v", err)
		}
	})
}

func TestResolveRunRequestRejectsConfigInUninitializedGitlink(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	source := t.TempDir()
	initRunRoutingRepo(t, source)
	runRunRoutingGit(t, source, "config", "user.email", "tau-test@example.com")
	runRunRoutingGit(t, source, "config", "user.name", "Tau Test")
	writeRunRoutingFile(t, filepath.Join(source, "README.md"), "submodule\n")
	runRunRoutingGit(t, source, "add", "README.md")
	runRunRoutingGit(t, source, "commit", "-m", "submodule")
	runRunRoutingGit(t, root, "-c", "protocol.file.allow=always", "submodule", "add", source, "alpha/vendor/model")
	if err := os.RemoveAll(filepath.Join(root, "alpha", "vendor", "model")); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(root, "alpha", "vendor", "model", "tau.yaml")
	writeRunRoutingFile(t, config, "name: gitlink-config\n")
	_, err := resolveRunRequest(root, "", config, "")
	if err == nil || !strings.Contains(err.Error(), "Git submodule") {
		t.Fatalf("expected explicit config gitlink failure, got %v", err)
	}
}

func TestCatalogNamedTargetUsesExactSharedConnection(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	configureRunRoutingProfile(t)
	writeRunRoutingFile(t, filepath.Join(root, "beta", "train.sh"), "#!/bin/sh\necho train\n")
	writeRunRoutingFile(t, filepath.Join(root, "beta", "tau", "eval.yaml"), `name: beta-eval
engine: job
entrypoint: ../train.sh
compute:
  gpus: 0
  cpu_request: 100m
runtime:
  image: busybox:1.36
policy:
  profile: test-routing
  queue: jobqueue
  namespace: catalog-namespace
`)
	withRunRoutingCWD(t, root)

	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		ContextName: "catalog-context",
		Namespace:   "catalog-namespace",
	}}
	cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer {
		return ensurer
	})
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetContext(context.Background())
	cmd.SetArgs([]string{"eval", "--dry-run=client"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("catalog target command: %v\nstderr:\n%s\nstdout:\n%s", err, stderr.String(), stdout.String())
	}
	if ensurer.calls != 1 || len(ensurer.discoveries) != 1 {
		t.Fatalf("connection calls=%d discoveries=%d", ensurer.calls, len(ensurer.discoveries))
	}
	for _, want := range []string{"kind: Job", "name: beta-eval", "namespace: catalog-namespace"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("render missing %q:\n%s", want, stdout.String())
		}
	}
}

func TestCatalogRunRejectsConfigWorkspaceConflictBeforeConnection(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	configureRunRoutingProfile(t)
	writeRunRoutingFile(t, filepath.Join(root, "beta", "train.sh"), "#!/bin/sh\necho train\n")
	writeRunRoutingFile(t, filepath.Join(root, "beta", "tau", "eval.yaml"), `name: beta-eval
engine: job
entrypoint: ../train.sh
compute:
  gpus: 0
  cpu_request: 100m
runtime:
  image: busybox:1.36
policy:
  profile: test-routing
  workspace: other
`)
	withRunRoutingCWD(t, root)
	ensurer := &fakeRunConnectionEnsurer{}
	cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer {
		return ensurer
	})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetContext(context.Background())
	cmd.SetArgs([]string{"eval", "--dry-run=client"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), `policy.workspace "other"`) {
		t.Fatalf("expected workspace conflict, got %v", err)
	}
	if ensurer.calls != 0 {
		t.Fatalf("workspace conflict activated connection %d times", ensurer.calls)
	}
}

func TestNoCatalogExplicitWorkspaceOverridesConfigWorkspace(t *testing.T) {
	root := t.TempDir()
	configureRunRoutingProfile(t)
	writeRunRoutingFile(t, filepath.Join(root, "train.sh"), "#!/bin/sh\necho train\n")
	writeRunRoutingFile(t, filepath.Join(root, "tau", "train.yaml"), `name: explicit-workspace
engine: job
entrypoint: ../train.sh
compute:
  gpus: 0
  cpu_request: 100m
runtime:
  image: busybox:1.36
policy:
  profile: test-routing
  workspace: config-workspace
  queue: jobqueue
  namespace: default
`)
	withRunRoutingCWD(t, root)
	originalWorkspaceFetcher := fetchRunWorkspace
	fetchRunWorkspace = func(_ *cobra.Command, kubeContext, systemNamespace, name string) (tauworkspace.Workspace, error) {
		if kubeContext != "explicit-context" || systemNamespace != defaultSystemNamespace() || name != "flag-workspace" {
			t.Fatalf("workspace fetch context=%q systemNamespace=%q name=%q", kubeContext, systemNamespace, name)
		}
		workspace := readyWorkspace()
		workspace.Metadata.Name = name
		workspace.Spec.Target.Namespace = "default"
		workspace.Spec.Queue = "jobqueue"
		workspace.Status.Target.ResolvedNamespace = "default"
		workspace.Status.Queue.LocalQueue = "jobqueue"
		workspace.Status.Queue.ClusterQueue = "jobqueue"
		return workspace, nil
	}
	t.Cleanup(func() { fetchRunWorkspace = originalWorkspaceFetcher })

	cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer {
		return &fakeRunConnectionEnsurer{}
	})
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetContext(context.Background())
	cmd.SetArgs([]string{
		"--config", filepath.Join(root, "tau", "train.yaml"),
		"--workspace", "flag-workspace",
		"--context", "explicit-context",
		"--dry-run=client",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("explicit workspace override: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "kind: Job") {
		t.Fatalf("render missing Job:\n%s", stdout.String())
	}
}

func TestNoCatalogNamedTargetPreservesRenderedWorkloadSpec(t *testing.T) {
	root := t.TempDir()
	configureRunRoutingProfile(t)
	writeRunRoutingFile(t, filepath.Join(root, "train.sh"), "#!/bin/sh\necho train\n")
	writeRunRoutingFile(t, filepath.Join(root, "tau", "train.yaml"), `name: parity-job
engine: job
entrypoint: ../train.sh
runtime:
  image: busybox:1.36
compute:
  gpus: 0
  cpu_request: "1"
  memory_request: 1Gi
policy:
  profile: test-routing
  queue: jobqueue
`)
	withRunRoutingCWD(t, root)

	named := executeRunRoutingRoot(t, []string{"run", "train", "--context", "explicit", "--dry-run=client"})
	explicit := executeRunRoutingRoot(t, []string{"run", "--config", "tau/train.yaml", "--context", "explicit", "--dry-run=client"})
	namedObject := parseRunRoutingYAML(t, named)
	explicitObject := parseRunRoutingYAML(t, explicit)
	for _, field := range []string{"apiVersion", "kind", "spec"} {
		if !reflect.DeepEqual(namedObject[field], explicitObject[field]) {
			t.Fatalf("%s changed between literal target and explicit config\nnamed:\n%s\nexplicit:\n%s", field, named, explicit)
		}
	}
}

func TestNoCatalogTargetRejectsYAMLExtensionCollision(t *testing.T) {
	root := t.TempDir()
	writeRunRoutingFile(t, filepath.Join(root, "tau", "train.yaml"), "name: train\n")
	writeRunRoutingFile(t, filepath.Join(root, "tau", "train.yml"), "name: train\n")
	if _, err := discoverRunInput(root, "", "train"); err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("expected extension collision, got %v", err)
	}
}

func TestNoGitSubmissionConnectionDiscoveryIsCWDBounded(t *testing.T) {
	root := t.TempDir()
	writeRunRoutingFile(t, filepath.Join(root, "tau", "workspace.connection.yaml"), runRoutingDescriptor)
	writeRunRoutingFile(t, filepath.Join(root, "tau", "train.yaml"), "name: train\n")
	resolution, err := resolveRunRequest(root, "", "", "train")
	if err != nil {
		t.Fatal(err)
	}
	if resolution.Connection.Git || resolution.Connection.StartDir != root {
		t.Fatalf("no-Git connection source = %#v", resolution.Connection)
	}
}

type staticRunConnectionCredentials struct {
	raw []byte
}

func (s staticRunConnectionCredentials) UserKubeconfig(context.Context, workspaceconnection.Descriptor) ([]byte, error) {
	return append([]byte(nil), s.raw...), nil
}

type staticRunConnectionVerifier struct {
	result workspaceconnection.Verification
}

func (s staticRunConnectionVerifier) Verify(context.Context, workspaceconnection.Descriptor, string) (workspaceconnection.Verification, error) {
	return s.result, nil
}

type approvedNoGitRunConnectionFixture struct {
	projectDir string
	newManager func(interactive bool, input string) workspaceconnection.Manager
}

func setupApprovedNoGitRunConnectionFixture(t *testing.T) approvedNoGitRunConnectionFixture {
	t.Helper()
	projectDir := filepath.Join(t.TempDir(), "puffer-pong")
	if _, err := reposcaffold.Render(reposcaffold.Options{
		Name:              "puffer-pong",
		OutputDir:         projectDir,
		Image:             "busybox:1.36",
		Workspace:         "research",
		KubeContext:       "aks-ai-runtime-flex",
		SystemNamespace:   "tau-platform",
		AuthorizationMode: workspaceconnection.AuthorizationModeClusterWide,
	}); err != nil {
		t.Fatalf("reposcaffold.Render: %v", err)
	}
	if _, err := os.Stat(filepath.Join(projectDir, ".git")); !os.IsNotExist(err) {
		t.Fatalf("expected no .git directory in freshly scaffolded project: %v", err)
	}

	configDir := t.TempDir()
	t.Setenv("TAU_CONFIG_DIR", configDir)
	t.Setenv("TAU_CONTEXT", "")
	configureRunRoutingProfile(t)

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	fakeKubeconfig := []byte(`apiVersion: v1
kind: Config
clusters:
- name: flex
  cluster:
    server: https://aks-ai-runtime-flex.test.invalid
contexts:
- name: aks-ai-runtime-flex
  context:
    cluster: flex
    user: researcher
current-context: aks-ai-runtime-flex
users:
- name: researcher
  user:
    token: test-token
`)
	newManager := func(interactive bool, input string) workspaceconnection.Manager {
		return workspaceconnection.Manager{
			ConfigDir:   configDir,
			Interactive: interactive,
			Input:       strings.NewReader(input),
			Output:      &bytes.Buffer{},
			Credentials: staticRunConnectionCredentials{raw: fakeKubeconfig},
			Verifier: staticRunConnectionVerifier{
				result: workspaceconnection.Verification{
					ContextName:    "aks-ai-runtime-flex",
					Namespace:      "research-runs",
					Queue:          "jobqueue",
					WorkspaceUID:   "research-uid",
					WorkspacePhase: "Ready",
					QueueExplicit:  true,
					QueueBackings:  map[string]string{"jobqueue": "research-cq"},
				},
			},
			Now:          func() time.Time { return now },
			ReadinessTTL: time.Hour,
			TauVersion:   "dev",
		}
	}

	withRunRoutingCWD(t, projectDir)
	connectCmd := newWorkspaceConnectionCmdWithEnsurer(newManager(true, "y\n"))
	var connectOut, connectErr bytes.Buffer
	connectCmd.SetOut(&connectOut)
	connectCmd.SetErr(&connectErr)
	connectCmd.SetContext(context.Background())
	if err := connectCmd.Execute(); err != nil {
		t.Fatalf("workspace connection: %v\nstderr:\n%s\nstdout:\n%s", err, connectErr.String(), connectOut.String())
	}
	if !strings.Contains(connectOut.String(), "Connected.") {
		t.Fatalf("unexpected workspace connection output:\n%s", connectOut.String())
	}

	return approvedNoGitRunConnectionFixture{
		projectDir: projectDir,
		newManager: newManager,
	}
}

func TestInitRepoNoGitRunConfigInsideTauReusesApprovedConnection(t *testing.T) {
	fixture := setupApprovedNoGitRunConnectionFixture(t)

	writeRunRoutingFile(t, filepath.Join(fixture.projectDir, "pong.sh"), "#!/bin/sh\necho pong\n")
	pongConfig := `name: pong
engine: job
entrypoint: ../pong.sh
compute:
  gpus: 0
  cpu_request: 100m
runtime:
  image: busybox:1.36
policy:
  profile: test-routing
  queue: jobqueue
`
	writeRunRoutingFile(t, filepath.Join(fixture.projectDir, "tau", "pong.yaml"), pongConfig)
	writeRunRoutingFile(t, filepath.Join(fixture.projectDir, "tau", "tau.yaml"), pongConfig)

	originalWorkspaceFetcher := fetchRunWorkspace
	fetchRunWorkspace = func(_ *cobra.Command, kubeContext, systemNamespace, name string) (tauworkspace.Workspace, error) {
		if kubeContext != "aks-ai-runtime-flex" || systemNamespace != "tau-platform" || name != "research" {
			t.Fatalf("workspace fetch context=%q systemNamespace=%q name=%q", kubeContext, systemNamespace, name)
		}
		return readyTestWorkspace("research", "research-uid", "research-runs", "jobqueue"), nil
	}
	t.Cleanup(func() { fetchRunWorkspace = originalWorkspaceFetcher })

	runFromProject := func(cwd string, args ...string) {
		t.Helper()
		withRunRoutingCWD(t, cwd)
		runCmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer {
			return fixture.newManager(false, "")
		})
		var stdout, stderr bytes.Buffer
		runCmd.SetOut(&stdout)
		runCmd.SetErr(&stderr)
		runCmd.SetContext(context.Background())
		runCmd.SetArgs(args)
		if err := runCmd.Execute(); err != nil {
			t.Fatalf("tau run %v from %s: %v\nstderr:\n%s\nstdout:\n%s", args, cwd, err, stderr.String(), stdout.String())
		}
		for _, want := range []string{"kind: Job", "name: pong", "namespace: research-runs"} {
			if !strings.Contains(stdout.String(), want) {
				t.Fatalf("rendered manifest missing %q:\n%s", want, stdout.String())
			}
		}
	}

	runFromProject(fixture.projectDir, "--config", "tau/pong.yaml", "--dry-run=client")
	runFromProject(t.TempDir(), "--config", filepath.Join(fixture.projectDir, "tau", "pong.yaml"), "--dry-run=client")
	runFromProject(fixture.projectDir, "pong", "--dry-run=client")
	runFromProject(filepath.Join(fixture.projectDir, "tau"), "--dry-run=client")
}

func TestInitRepoNoGitRunEscapingConfigSymlinkDoesNotAdoptParentConnection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup requires elevated privileges on Windows")
	}
	fixture := setupApprovedNoGitRunConnectionFixture(t)

	outsideDir := t.TempDir()
	writeRunRoutingFile(t, filepath.Join(outsideDir, "pong.sh"), "#!/bin/sh\necho pong\n")
	outsideConfig := filepath.Join(outsideDir, "pong.yaml")
	writeRunRoutingFile(t, outsideConfig, `name: pong
engine: job
entrypoint: pong.sh
compute:
  gpus: 0
  cpu_request: 100m
runtime:
  image: busybox:1.36
policy:
  profile: test-routing
  queue: jobqueue
`)
	tauDir := filepath.Join(fixture.projectDir, "tau")
	linkConfig := filepath.Join(tauDir, "pong.yaml")
	if err := os.Symlink(outsideConfig, linkConfig); err != nil {
		t.Fatal(err)
	}
	implicitLinkConfig := filepath.Join(tauDir, "tau.yaml")
	if err := os.Symlink(outsideConfig, implicitLinkConfig); err != nil {
		t.Fatal(err)
	}
	nestedTauDir := filepath.Join(tauDir, "tau")
	if err := os.MkdirAll(nestedTauDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nestedNamedLink := filepath.Join(nestedTauDir, "nested.yaml")
	if err := os.Symlink(outsideConfig, nestedNamedLink); err != nil {
		t.Fatal(err)
	}

	originalWorkspaceFetcher := fetchRunWorkspace
	fetchRunWorkspace = func(_ *cobra.Command, _, _, _ string) (tauworkspace.Workspace, error) {
		t.Fatal("escaping config symlink unexpectedly fetched parent workspace")
		return tauworkspace.Workspace{}, nil
	}
	t.Cleanup(func() { fetchRunWorkspace = originalWorkspaceFetcher })

	explicitResolution, err := resolveRunRequest(fixture.projectDir, "", "tau/pong.yaml", "")
	if err != nil {
		t.Fatalf("resolveRunRequest(explicit): %v", err)
	}
	if explicitResolution.Connection.StartDir != tauDir || explicitResolution.Connection.ConfigPath != linkConfig {
		t.Fatalf(
			"explicit connection = (start=%q, config=%q), want (%q, %q)",
			explicitResolution.Connection.StartDir,
			explicitResolution.Connection.ConfigPath,
			tauDir,
			linkConfig,
		)
	}

	implicitResolution, err := resolveRunRequest(tauDir, "", "", "")
	if err != nil {
		t.Fatalf("resolveRunRequest(implicit): %v", err)
	}
	if implicitResolution.Connection.StartDir != tauDir || implicitResolution.Connection.ConfigPath != implicitLinkConfig {
		t.Fatalf(
			"implicit connection = (start=%q, config=%q), want (%q, %q)",
			implicitResolution.Connection.StartDir,
			implicitResolution.Connection.ConfigPath,
			tauDir,
			implicitLinkConfig,
		)
	}

	namedFromRoot, err := resolveRunRequest(fixture.projectDir, "", "", "pong")
	if err != nil {
		t.Fatalf("resolveRunRequest(named from root): %v", err)
	}
	if namedFromRoot.Connection.StartDir != fixture.projectDir || namedFromRoot.Connection.ConfigPath != linkConfig {
		t.Fatalf(
			"named connection from root = (start=%q, config=%q), want (%q, %q)",
			namedFromRoot.Connection.StartDir,
			namedFromRoot.Connection.ConfigPath,
			fixture.projectDir,
			linkConfig,
		)
	}

	namedFromTau, err := resolveRunRequest(tauDir, "", "", "nested")
	if err != nil {
		t.Fatalf("resolveRunRequest(named from tau): %v", err)
	}
	if namedFromTau.Connection.StartDir != tauDir || namedFromTau.Connection.ConfigPath != nestedNamedLink {
		t.Fatalf(
			"named connection from tau = (start=%q, config=%q), want (%q, %q)",
			namedFromTau.Connection.StartDir,
			namedFromTau.Connection.ConfigPath,
			tauDir,
			nestedNamedLink,
		)
	}

	for _, tc := range []struct {
		name string
		cwd  string
		args []string
	}{
		{name: "explicit relative from project", cwd: fixture.projectDir, args: []string{"--config", "tau/pong.yaml", "--dry-run=client"}},
		{name: "explicit absolute from unrelated cwd", cwd: t.TempDir(), args: []string{"--config", linkConfig, "--dry-run=client"}},
		{name: "implicit config from tau directory", cwd: tauDir, args: []string{"--dry-run=client"}},
		{name: "named target from project root", cwd: fixture.projectDir, args: []string{"pong", "--dry-run=client"}},
		{name: "named target from tau directory", cwd: tauDir, args: []string{"nested", "--dry-run=client"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withRunRoutingCWD(t, tc.cwd)
			runCmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer {
				return fixture.newManager(false, "")
			})
			var stdout, stderr bytes.Buffer
			runCmd.SetOut(&stdout)
			runCmd.SetErr(&stderr)
			runCmd.SetContext(context.Background())
			runCmd.SetArgs(tc.args)
			err := runCmd.Execute()
			if !errors.Is(err, workspaceconnection.ErrDescriptorNotFound) {
				t.Fatalf(
					"escaping config symlink run error = %v, want ErrDescriptorNotFound\nstdout:\n%s\nstderr:\n%s",
					err,
					stdout.String(),
					stderr.String(),
				)
			}
		})
	}
}

func TestInitRepoNoGitRunDirectoryAliasBetweenProjectsDoesNotCrossWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup requires elevated privileges on Windows")
	}
	projectB := setupApprovedNoGitRunConnectionFixture(t)
	writeRunRoutingFile(t, filepath.Join(projectB.projectDir, "pong.sh"), "#!/bin/sh\necho pong\n")
	writeRunRoutingFile(t, filepath.Join(projectB.projectDir, "pong.yaml"), `name: pong
engine: job
entrypoint: pong.sh
compute:
  gpus: 0
  cpu_request: 100m
runtime:
  image: busybox:1.36
policy:
  profile: test-routing
  queue: jobqueue
`)
	writeRunRoutingFile(t, filepath.Join(projectB.projectDir, "tau", "pong.yaml"), `name: pong
engine: job
entrypoint: ../pong.sh
compute:
  gpus: 0
  cpu_request: 100m
runtime:
  image: busybox:1.36
policy:
  profile: test-routing
  queue: jobqueue
`)

	projectA := filepath.Join(t.TempDir(), "project-a")
	if err := os.MkdirAll(filepath.Join(projectA, "tau"), 0o755); err != nil {
		t.Fatal(err)
	}
	aliasToB := filepath.Join(projectA, "alias-b")
	if err := os.Symlink(projectB.projectDir, aliasToB); err != nil {
		t.Fatal(err)
	}
	tauAliasToB := filepath.Join(projectA, "tau", "alias-b")
	if err := os.Symlink(projectB.projectDir, tauAliasToB); err != nil {
		t.Fatal(err)
	}

	originalWorkspaceFetcher := fetchRunWorkspace
	fetchRunWorkspace = func(_ *cobra.Command, _, _, _ string) (tauworkspace.Workspace, error) {
		t.Fatal("directory alias between non-Git projects unexpectedly fetched another project's workspace")
		return tauworkspace.Workspace{}, nil
	}
	t.Cleanup(func() { fetchRunWorkspace = originalWorkspaceFetcher })

	for _, tc := range []struct {
		name      string
		configArg string
		wantStart string
	}{
		{
			name:      "alias to project root config",
			configArg: filepath.Join(aliasToB, "pong.yaml"),
			wantStart: projectA,
		},
		{
			name:      "alias to project tau config",
			configArg: filepath.Join(aliasToB, "tau", "pong.yaml"),
			wantStart: projectA,
		},
		{
			name:      "alias inside tau to other project config",
			configArg: filepath.Join(tauAliasToB, "pong.yaml"),
			wantStart: filepath.Join(projectA, "tau"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolution, err := resolveRunRequest(projectA, "", tc.configArg, "")
			if err != nil {
				t.Fatalf("resolveRunRequest(%s): %v", tc.configArg, err)
			}
			if resolution.Repository.Boundary.LexicalStartDir != tc.wantStart {
				t.Fatalf("repository lexical start = %q, want %q", resolution.Repository.Boundary.LexicalStartDir, tc.wantStart)
			}
			if resolution.Connection.StartDir != tc.wantStart || resolution.Connection.ConfigPath != tc.configArg {
				t.Fatalf(
					"connection = (start=%q, config=%q), want (%q, %q)",
					resolution.Connection.StartDir,
					resolution.Connection.ConfigPath,
					tc.wantStart,
					tc.configArg,
				)
			}

			withRunRoutingCWD(t, projectA)
			runCmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer {
				return projectB.newManager(false, "")
			})
			var stdout, stderr bytes.Buffer
			runCmd.SetOut(&stdout)
			runCmd.SetErr(&stderr)
			runCmd.SetContext(context.Background())
			runCmd.SetArgs([]string{"--config", tc.configArg, "--dry-run=client"})
			err = runCmd.Execute()
			if !errors.Is(err, workspaceconnection.ErrDescriptorNotFound) {
				t.Fatalf(
					"directory alias run error = %v, want ErrDescriptorNotFound\nstdout:\n%s\nstderr:\n%s",
					err,
					stdout.String(),
					stderr.String(),
				)
			}
		})
	}

	// Even if project A also has a checked-in descriptor, containment against
	// the selected file prevents adopting project A's workspace for project B's config.
	writeRunRoutingFile(t, filepath.Join(projectA, workspaceconnection.DescriptorRelativePath), runRoutingDescriptor)
	for _, configArg := range []string{
		filepath.Join(aliasToB, "pong.yaml"),
		filepath.Join(aliasToB, "tau", "pong.yaml"),
		filepath.Join(tauAliasToB, "pong.yaml"),
	} {
		withRunRoutingCWD(t, projectA)
		runCmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer {
			return projectB.newManager(false, "")
		})
		runCmd.SetOut(&bytes.Buffer{})
		runCmd.SetErr(&bytes.Buffer{})
		runCmd.SetContext(context.Background())
		runCmd.SetArgs([]string{"--config", configArg, "--dry-run=client"})
		if err := runCmd.Execute(); !errors.Is(err, workspaceconnection.ErrDescriptorNotFound) {
			t.Fatalf("directory alias %s with projectA descriptor error = %v, want ErrDescriptorNotFound", configArg, err)
		}
	}
}

type noGitLocalAssignmentTestFixture struct {
	t         *testing.T
	configDir string
}

func setupNoGitLocalAssignmentTestFixture(t *testing.T) noGitLocalAssignmentTestFixture {
	t.Helper()
	configDir := t.TempDir()
	t.Setenv("TAU_CONFIG_DIR", configDir)
	originalList := listWorkspaceAssignmentCandidates
	listWorkspaceAssignmentCandidates = func(string) ([]workspaceconnection.AssignableConnection, error) {
		return []workspaceconnection.AssignableConnection{
			{
				ActiveConnection: workspaceconnection.ActiveConnection{
					Workspace: "sample", WorkspaceUID: "uid-sample", ContextName: "aks-flex",
				},
				Descriptor: assignmentCommandDescriptor("sample", "aks-flex"),
			},
			{
				ActiveConnection: workspaceconnection.ActiveConnection{
					Workspace: "other", WorkspaceUID: "uid-other", ContextName: "aks-west",
				},
				Descriptor: assignmentCommandDescriptor("other", "aks-west"),
			},
		}, nil
	}
	t.Cleanup(func() { listWorkspaceAssignmentCandidates = originalList })
	return noGitLocalAssignmentTestFixture{t: t, configDir: configDir}
}

func (f noGitLocalAssignmentTestFixture) run(args ...string) (string, error) {
	f.t.Helper()
	cmd := newWorkspaceConnectionCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), err
}

func (f noGitLocalAssignmentTestFixture) inspect(path string) workspaceConnectionInspection {
	f.t.Helper()
	out, err := f.run("inspect", "--path", path, "--output", "json")
	if err != nil {
		f.t.Fatalf("inspect --path %s: %v", path, err)
	}
	var inspection workspaceConnectionInspection
	if err := json.Unmarshal([]byte(out), &inspection); err != nil {
		f.t.Fatalf("unmarshal inspect output %q: %v", out, err)
	}
	return inspection
}

func (f noGitLocalAssignmentTestFixture) connect(path string) []workspaceconnection.Discovery {
	f.t.Helper()
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace:         "sample",
		WorkspaceUID:      "uid-sample",
		AuthorizationMode: workspaceconnection.AuthorizationModeClusterWide,
		ContextName:       "aks-flex",
		SystemNamespace:   "tau-system",
		Namespace:         "sample-ns",
		Queue:             "jobqueue",
	}}
	connectCmd := newWorkspaceConnectionCmdWithEnsurer(ensurer)
	connectCmd.SetOut(&bytes.Buffer{})
	connectCmd.SetErr(&bytes.Buffer{})
	connectCmd.SetContext(context.Background())
	connectCmd.SetArgs([]string{path})
	if err := connectCmd.Execute(); err != nil {
		f.t.Fatalf("connect(%s): %v", path, err)
	}
	return ensurer.discoveries
}

func TestNoGitLocalAssignmentEffectiveConnectionFromTauDirectory(t *testing.T) {
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	tauDir := filepath.Join(root, "tau")
	writeRunRoutingFile(t, filepath.Join(tauDir, "pong.yaml"), "name: pong\n")
	realTauDir, err := filepath.EvalSymlinks(tauDir)
	if err != nil {
		t.Fatal(err)
	}
	rootScope := workspaceconnection.AssignmentScope{
		RepositoryRoot:     root,
		RealRepositoryRoot: realRoot,
		ProjectRoot:        root,
		RealProjectRoot:    realRoot,
	}
	tauScope := workspaceconnection.AssignmentScope{
		RepositoryRoot:     tauDir,
		RealRepositoryRoot: realTauDir,
		ProjectRoot:        tauDir,
		RealProjectRoot:    realTauDir,
	}

	fixture := setupNoGitLocalAssignmentTestFixture(t)

	if _, err := fixture.run("assign", "sample", "--path", root); err != nil {
		t.Fatal(err)
	}

	rootTarget, rootDiscovery, rootSource, err := effectiveWorkspaceConnection(root, "")
	if err != nil {
		t.Fatalf("effectiveWorkspaceConnection(root): %v", err)
	}
	tauTarget, tauDiscovery, tauSource, err := effectiveWorkspaceConnection(tauDir, "")
	if err != nil {
		t.Fatalf("effectiveWorkspaceConnection(root/tau): %v", err)
	}
	if rootSource != "local assignment" ||
		tauSource != "local assignment" ||
		tauTarget.Scope != rootTarget.Scope ||
		tauDiscovery.RepositoryRoot != rootDiscovery.RepositoryRoot ||
		workspaceconnection.ConnectionKeyForDiscovery(tauDiscovery) != workspaceconnection.ConnectionKeyForDiscovery(rootDiscovery) {
		t.Fatalf("tau local assignment = (%#v, %#v, %q), want (%#v, %#v, %q)", tauTarget, tauDiscovery, tauSource, rootTarget, rootDiscovery, rootSource)
	}

	inspected := fixture.inspect(tauDir)
	if inspected.Source != "local assignment" || inspected.Workspace != "sample" || inspected.WorkspaceUID != "uid-sample" {
		t.Fatalf("inspect(root/tau) = %#v, want sample local assignment", inspected)
	}

	discoveries := fixture.connect(tauDir)
	if len(discoveries) != 1 ||
		workspaceconnection.ConnectionKeyForDiscovery(discoveries[0]) != workspaceconnection.ConnectionKeyForDiscovery(rootDiscovery) {
		t.Fatalf("connect(root/tau) discoveries = %#v, want root discovery %#v", discoveries, rootDiscovery)
	}

	if _, err := fixture.run("assign", "other", "--path", tauDir); err == nil || !strings.Contains(err.Error(), "--replace") {
		t.Fatalf("assign without --replace from tau error = %v, want --replace guard", err)
	}
	if _, err := fixture.run("assign", "other", "--replace", "--path", tauDir); err != nil {
		t.Fatalf("assign --replace from tau: %v", err)
	}
	if _, _, err := workspaceconnection.LoadAssignment(fixture.configDir, tauScope); !errors.Is(err, workspaceconnection.ErrAssignmentNotFound) {
		t.Fatalf("child assignment after parent replace = %v, want ErrAssignmentNotFound", err)
	}
	for _, inspectPath := range []string{root, tauDir} {
		got := fixture.inspect(inspectPath)
		if got.Source != "local assignment" || got.Workspace != "other" || got.WorkspaceUID != "uid-other" {
			t.Fatalf("inspect(%s) after replace = %#v, want other", inspectPath, got)
		}
	}

	if _, err := fixture.run("clear", "--yes", "--path", tauDir); err != nil {
		t.Fatalf("clear --yes --path root/tau: %v", err)
	}
	if _, _, err := workspaceconnection.LoadAssignment(fixture.configDir, rootScope); !errors.Is(err, workspaceconnection.ErrAssignmentNotFound) {
		t.Fatalf("parent assignment after clear from tau = %v, want ErrAssignmentNotFound", err)
	}
	for _, inspectPath := range []string{root, tauDir} {
		if _, err := fixture.run("inspect", "--path", inspectPath); err == nil || !strings.Contains(err.Error(), "connection assign") {
			t.Fatalf("inspect(%s) after clear error = %v, want missing assignment", inspectPath, err)
		}
	}

	if _, err := fixture.run("assign", "sample", "--path", tauDir); err != nil {
		t.Fatalf("assign child scope when parent absent: %v", err)
	}
	if _, _, err := workspaceconnection.LoadAssignment(fixture.configDir, rootScope); !errors.Is(err, workspaceconnection.ErrAssignmentNotFound) {
		t.Fatalf("parent assignment after child assign = %v, want ErrAssignmentNotFound", err)
	}
	childAssignment, _, err := workspaceconnection.LoadAssignment(fixture.configDir, tauScope)
	if err != nil {
		t.Fatalf("LoadAssignment(child scope): %v", err)
	}
	if childAssignment.Descriptor.Workspace != "sample" {
		t.Fatalf("child assignment workspace = %q, want sample", childAssignment.Descriptor.Workspace)
	}
	if got := fixture.inspect(tauDir); got.Workspace != "sample" {
		t.Fatalf("inspect(root/tau) child assignment = %#v, want sample", got)
	}
	if _, err := fixture.run("inspect", "--path", root); err == nil || !strings.Contains(err.Error(), "connection assign") {
		t.Fatalf("inspect(root) with only child assignment error = %v, want missing assignment", err)
	}
}

func TestNoGitShadowedChildTauAssignmentPreservesParentOnClear(t *testing.T) {
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	tauDir := filepath.Join(root, "tau")
	writeRunRoutingFile(t, filepath.Join(tauDir, "pong.yaml"), "name: pong\n")
	realTauDir, err := filepath.EvalSymlinks(tauDir)
	if err != nil {
		t.Fatal(err)
	}
	rootScope := workspaceconnection.AssignmentScope{
		RepositoryRoot:     root,
		RealRepositoryRoot: realRoot,
		ProjectRoot:        root,
		RealProjectRoot:    realRoot,
	}
	tauScope := workspaceconnection.AssignmentScope{
		RepositoryRoot:     tauDir,
		RealRepositoryRoot: realTauDir,
		ProjectRoot:        tauDir,
		RealProjectRoot:    realTauDir,
	}

	fixture := setupNoGitLocalAssignmentTestFixture(t)

	// Assign the child tau/ directory first, then assign the parent project root.
	if _, err := fixture.run("assign", "sample", "--path", tauDir); err != nil {
		t.Fatalf("assign child tau: %v", err)
	}
	if _, err := fixture.run("assign", "other", "--path", root); err != nil {
		t.Fatalf("assign parent root: %v", err)
	}
	_, childPath, err := workspaceconnection.LoadAssignment(fixture.configDir, tauScope)
	if err != nil {
		t.Fatalf("LoadAssignment(child): %v", err)
	}
	_, parentPath, err := workspaceconnection.LoadAssignment(fixture.configDir, rootScope)
	if err != nil {
		t.Fatalf("LoadAssignment(parent): %v", err)
	}

	// Parent later gains a checked-in descriptor.
	descriptorPath := filepath.Join(root, workspaceconnection.DescriptorRelativePath)
	writeRunRoutingFile(t, descriptorPath, runRoutingDescriptor)

	// Connection trust from tau/ must still pin the parent descriptor root.
	rootDiscoveries := fixture.connect(root)
	tauDiscoveries := fixture.connect(tauDir)
	if len(rootDiscoveries) != 1 || len(tauDiscoveries) != 1 ||
		tauDiscoveries[0].RepositoryRoot != root ||
		workspaceconnection.ConnectionKeyForDiscovery(tauDiscoveries[0]) != workspaceconnection.ConnectionKeyForDiscovery(rootDiscoveries[0]) {
		t.Fatalf("checked-in connect trust root mismatch: tau=%#v root=%#v", tauDiscoveries, rootDiscoveries)
	}

	// Inspecting tau/ reports its own shadowed child assignment; inspecting root reports the parent assignment.
	tauInspect := fixture.inspect(tauDir)
	if tauInspect.Source != "checked-in" ||
		!tauInspect.LocalShadowed ||
		tauInspect.ShadowedLocation != childPath ||
		tauInspect.WorkspaceUID != "uid-sample" {
		t.Fatalf("inspect(root/tau) = %#v, want shadowed child %q (uid-sample)", tauInspect, childPath)
	}
	rootInspect := fixture.inspect(root)
	if rootInspect.Source != "checked-in" ||
		!rootInspect.LocalShadowed ||
		rootInspect.ShadowedLocation != parentPath ||
		rootInspect.WorkspaceUID != "uid-other" {
		t.Fatalf("inspect(root) = %#v, want shadowed parent %q (uid-other)", rootInspect, parentPath)
	}

	// Clearing from tau/ must delete only the child assignment and keep the parent intact.
	if _, err := fixture.run("clear", "--yes", "--path", tauDir); err != nil {
		t.Fatalf("clear --yes --path root/tau: %v", err)
	}
	if _, _, err := workspaceconnection.LoadAssignment(fixture.configDir, tauScope); !errors.Is(err, workspaceconnection.ErrAssignmentNotFound) {
		t.Fatalf("child assignment after clear = %v, want ErrAssignmentNotFound", err)
	}
	parentAfterClear, _, err := workspaceconnection.LoadAssignment(fixture.configDir, rootScope)
	if err != nil {
		t.Fatalf("parent assignment unexpectedly removed on child clear: %v", err)
	}
	if parentAfterClear.Descriptor.Workspace != "other" {
		t.Fatalf("parent assignment workspace = %q, want other", parentAfterClear.Descriptor.Workspace)
	}

	// Removing the checked-in descriptor leaves the parent assignment active, not the cleared child.
	if err := os.Remove(descriptorPath); err != nil {
		t.Fatal(err)
	}
	for _, inspectPath := range []string{root, tauDir} {
		got := fixture.inspect(inspectPath)
		if got.Source != "local assignment" || got.Workspace != "other" || got.WorkspaceUID != "uid-other" {
			t.Fatalf("inspect(%s) after descriptor removal = %#v, want parent assignment other", inspectPath, got)
		}
	}
}

func TestNoGitLinkedConfigInsideTauMatchesRunAndMutations(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup requires elevated privileges on Windows")
	}
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	tauDir := filepath.Join(root, "tau")
	presetTarget := filepath.Join(tauDir, "presets", "train.yaml")
	writeRunRoutingFile(t, presetTarget, "name: train\n")
	tauLink := filepath.Join(tauDir, "train.yaml")
	if err := os.Symlink(presetTarget, tauLink); err != nil {
		t.Fatal(err)
	}
	implicitLink := filepath.Join(tauDir, "tau.yaml")
	if err := os.Symlink(presetTarget, implicitLink); err != nil {
		t.Fatal(err)
	}
	otherTarget := filepath.Join(root, "other", "train.yaml")
	writeRunRoutingFile(t, otherTarget, "name: other\n")
	projectLink := filepath.Join(tauDir, "internal.yaml")
	if err := os.Symlink(otherTarget, projectLink); err != nil {
		t.Fatal(err)
	}
	realTauDir, err := filepath.EvalSymlinks(tauDir)
	if err != nil {
		t.Fatal(err)
	}
	rootScope := workspaceconnection.AssignmentScope{
		RepositoryRoot:     root,
		RealRepositoryRoot: realRoot,
		ProjectRoot:        root,
		RealProjectRoot:    realRoot,
	}
	tauScope := workspaceconnection.AssignmentScope{
		RepositoryRoot:     tauDir,
		RealRepositoryRoot: realTauDir,
		ProjectRoot:        tauDir,
		RealProjectRoot:    realTauDir,
	}

	fixture := setupNoGitLocalAssignmentTestFixture(t)
	if _, err := fixture.run("assign", "sample", "--path", tauDir); err != nil {
		t.Fatalf("assign tau/: %v", err)
	}
	if _, err := fixture.run("assign", "other", "--path", root); err != nil {
		t.Fatalf("assign root: %v", err)
	}
	_, childPath, err := workspaceconnection.LoadAssignment(fixture.configDir, tauScope)
	if err != nil {
		t.Fatal(err)
	}
	_, parentPath, err := workspaceconnection.LoadAssignment(fixture.configDir, rootScope)
	if err != nil {
		t.Fatal(err)
	}

	// Explicit run, implicit run, and file-based inspect agree on tau/'s scope
	// for tau/train.yaml -> tau/presets/train.yaml, and fall back to root for
	// tau/internal.yaml -> other/train.yaml.
	for _, tc := range []struct {
		name      string
		cwd       string
		explicit  string
		wantScope workspaceconnection.AssignmentScope
		wantWS    string
	}{
		{name: "explicit tau preset symlink", cwd: root, explicit: "tau/train.yaml", wantScope: tauScope, wantWS: "sample"},
		{name: "implicit tau preset symlink", cwd: tauDir, wantScope: tauScope, wantWS: "sample"},
		{name: "explicit project-internal symlink", cwd: root, explicit: "tau/internal.yaml", wantScope: rootScope, wantWS: "other"},
	} {
		res, err := resolveRunRequest(tc.cwd, "", tc.explicit, "")
		if err != nil {
			t.Fatalf("%s: resolveRunRequest: %v", tc.name, err)
		}
		target, discovery, _, err := effectiveWorkspaceConnectionForPath(res.Connection.StartDir, res.Connection.ConfigPath, "")
		if err != nil || target.Scope != tc.wantScope || discovery.Descriptor.Workspace != tc.wantWS {
			t.Fatalf("%s: got (%q, %#v, %v), want (%q, %#v, nil)", tc.name, discovery.Descriptor.Workspace, target.Scope, err, tc.wantWS, tc.wantScope)
		}
	}
	if got := fixture.inspect(tauLink); got.Workspace != "sample" || got.WorkspaceUID != "uid-sample" {
		t.Fatalf("inspect(tau/train.yaml) = %#v, want sample", got)
	}
	if got := fixture.inspect(projectLink); got.Workspace != "other" || got.WorkspaceUID != "uid-other" {
		t.Fatalf("inspect(tau/internal.yaml) = %#v, want other", got)
	}

	// Replace via tau/train.yaml mutates tau/ (A) without disturbing root (B).
	if _, err := fixture.run("assign", "other", "--replace", "--path", tauLink); err != nil {
		t.Fatalf("replace tau/train.yaml -> other: %v", err)
	}
	if got, _, err := workspaceconnection.LoadAssignment(fixture.configDir, tauScope); err != nil || got.Descriptor.Workspace != "other" {
		t.Fatalf("tau/ assignment after first replace = (%#v, %v), want other", got, err)
	}
	if _, err := fixture.run("assign", "sample", "--replace", "--path", tauLink); err != nil {
		t.Fatalf("replace tau/train.yaml -> sample: %v", err)
	}
	if got, _, err := workspaceconnection.LoadAssignment(fixture.configDir, tauScope); err != nil || got.Descriptor.Workspace != "sample" {
		t.Fatalf("tau/ assignment after second replace = (%#v, %v), want sample", got, err)
	}
	if got, _, err := workspaceconnection.LoadAssignment(fixture.configDir, rootScope); err != nil || got.Descriptor.Workspace != "other" {
		t.Fatalf("root assignment after replace = (%#v, %v), want other", got, err)
	}

	// Shadow both with a checked-in descriptor: inspect and clear via tau/train.yaml
	// target shadowed A, while tau/internal.yaml sees shadowed B.
	descriptorPath := filepath.Join(root, workspaceconnection.DescriptorRelativePath)
	writeRunRoutingFile(t, descriptorPath, runRoutingDescriptor)

	if got := fixture.inspect(tauLink); got.Source != "checked-in" || !got.LocalShadowed || got.ShadowedLocation != childPath || got.WorkspaceUID != "uid-sample" {
		t.Fatalf("shadowed inspect(tau/train.yaml) = %#v, want shadowed child %q", got, childPath)
	}
	if got := fixture.inspect(projectLink); got.Source != "checked-in" || !got.LocalShadowed || got.ShadowedLocation != parentPath || got.WorkspaceUID != "uid-other" {
		t.Fatalf("shadowed inspect(tau/internal.yaml) = %#v, want shadowed parent %q", got, parentPath)
	}
	if _, err := fixture.run("clear", "--yes", "--path", tauLink); err != nil {
		t.Fatalf("shadowed clear tau/train.yaml: %v", err)
	}
	if _, _, err := workspaceconnection.LoadAssignment(fixture.configDir, tauScope); !errors.Is(err, workspaceconnection.ErrAssignmentNotFound) {
		t.Fatalf("shadowed tau/ assignment after clear = %v, want ErrAssignmentNotFound", err)
	}
	if got, _, err := workspaceconnection.LoadAssignment(fixture.configDir, rootScope); err != nil || got.Descriptor.Workspace != "other" {
		t.Fatalf("shadowed root assignment after clear = (%#v, %v), want other", got, err)
	}

	// Without a descriptor, clearing via tau/train.yaml also clears tau/ (A) and preserves root (B).
	if err := os.Remove(descriptorPath); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.run("clear", "--yes", "--path", root); err != nil {
		t.Fatalf("clear root: %v", err)
	}
	if _, err := fixture.run("assign", "sample", "--path", tauDir); err != nil {
		t.Fatalf("re-assign tau/: %v", err)
	}
	if _, err := fixture.run("assign", "other", "--path", root); err != nil {
		t.Fatalf("re-assign root: %v", err)
	}
	if _, err := fixture.run("clear", "--yes", "--path", tauLink); err != nil {
		t.Fatalf("clear tau/train.yaml: %v", err)
	}
	if _, _, err := workspaceconnection.LoadAssignment(fixture.configDir, tauScope); !errors.Is(err, workspaceconnection.ErrAssignmentNotFound) {
		t.Fatalf("tau/ assignment after clear = %v, want ErrAssignmentNotFound", err)
	}
	if got, _, err := workspaceconnection.LoadAssignment(fixture.configDir, rootScope); err != nil || got.Descriptor.Workspace != "other" {
		t.Fatalf("root assignment after clear = (%#v, %v), want other", got, err)
	}
}

func TestNoGitLocalAssignmentRejectsIneligibleLinkedConfigScope(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup requires elevated privileges on Windows")
	}
	root := t.TempDir()
	tauDir := filepath.Join(root, "tau")
	if err := os.MkdirAll(tauDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	outsideConfig := filepath.Join(outsideDir, "pong.yaml")
	writeRunRoutingFile(t, outsideConfig, "name: pong\n")
	escapingLink := filepath.Join(tauDir, "escaping.yaml")
	if err := os.Symlink(outsideConfig, escapingLink); err != nil {
		t.Fatal(err)
	}
	rootEscapingLink := filepath.Join(root, "escaping.yaml")
	if err := os.Symlink(outsideConfig, rootEscapingLink); err != nil {
		t.Fatal(err)
	}
	internalTarget := filepath.Join(root, "other", "pong.yaml")
	writeRunRoutingFile(t, internalTarget, "name: pong\n")
	internalLink := filepath.Join(tauDir, "internal.yaml")
	if err := os.Symlink(internalTarget, internalLink); err != nil {
		t.Fatal(err)
	}

	fixture := setupNoGitLocalAssignmentTestFixture(t)

	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "escaping symlink inside tau", path: escapingLink},
		{name: "escaping symlink at project root", path: rootEscapingLink},
		{name: "unassigned internal symlink inside tau", path: internalLink},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := fixture.run("assign", "sample", "--path", tc.path); !errors.Is(err, workspaceconnection.ErrAssignmentScopeIneligible) {
				t.Fatalf("assign --path %s error = %v, want ErrAssignmentScopeIneligible", tc.path, err)
			}
			if entries, err := os.ReadDir(filepath.Join(fixture.configDir, "assignments")); err == nil && len(entries) > 0 {
				t.Fatalf("ineligible assign unexpectedly created assignment files: %v", entries)
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if _, err := fixture.run("inspect", "--path", tc.path); err == nil || !strings.Contains(err.Error(), "connection assign") {
				t.Fatalf("inspect --path %s error = %v, want missing assignment", tc.path, err)
			}
			if _, err := fixture.run("clear", "--yes", "--path", tc.path); !errors.Is(err, workspaceconnection.ErrAssignmentNotFound) {
				t.Fatalf("clear --path %s error = %v, want ErrAssignmentNotFound", tc.path, err)
			}
		})
	}

	// Once the project root has an assignment, an internal symlink inside tau/
	// resolves to that parent scope across inspect, connect, replace, and clear.
	if _, err := fixture.run("assign", "sample", "--path", root); err != nil {
		t.Fatalf("assign root: %v", err)
	}
	inspected := fixture.inspect(internalLink)
	if inspected.Source != "local assignment" || inspected.Workspace != "sample" || inspected.WorkspaceUID != "uid-sample" {
		t.Fatalf("inspect(internal symlink) = %#v, want sample local assignment", inspected)
	}
	discoveries := fixture.connect(internalLink)
	if len(discoveries) != 1 || discoveries[0].RepositoryRoot != root {
		t.Fatalf("connect(internal symlink) discoveries = %#v, want root %q", discoveries, root)
	}
	if _, err := fixture.run("assign", "other", "--replace", "--path", internalLink); err != nil {
		t.Fatalf("replace via internal symlink: %v", err)
	}
	if _, err := fixture.run("clear", "--yes", "--path", internalLink); err != nil {
		t.Fatalf("clear via internal symlink: %v", err)
	}
	if _, err := fixture.run("inspect", "--path", root); err == nil || !strings.Contains(err.Error(), "connection assign") {
		t.Fatalf("inspect(root) after clear via internal symlink = %v, want missing assignment", err)
	}
}

func TestNoCatalogSymlinkUsesLexicalConnectionStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup requires elevated privileges on Windows")
	}
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	actual := filepath.Join(root, "physical", "tau.yaml")
	writeRunRoutingFile(t, actual, "name: physical\n")
	link := filepath.Join(root, "logical", "tau.yaml")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(actual, link); err != nil {
		t.Fatal(err)
	}
	resolution, err := resolveRunRequest(root, "", link, "")
	if err != nil {
		t.Fatal(err)
	}
	if resolution.Repository.Catalog != nil {
		t.Fatal("unexpected catalog in no-catalog fixture")
	}
	if resolution.Connection.StartDir != link {
		t.Fatalf("connection start = %q, want lexical config %q", resolution.Connection.StartDir, link)
	}
}

func TestExternalSymlinkToNoCatalogRepoUsesLexicalBoundary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup requires elevated privileges on Windows")
	}
	repo := t.TempDir()
	initRunRoutingRepo(t, repo)
	actual := filepath.Join(repo, "tau.yaml")
	writeRunRoutingFile(t, actual, "name: physical\n")
	externalDir := t.TempDir()
	link := filepath.Join(externalDir, "tau.yaml")
	if err := os.Symlink(actual, link); err != nil {
		t.Fatal(err)
	}
	resolution, err := resolveRunRequest(externalDir, "", link, "")
	if err != nil {
		t.Fatal(err)
	}
	if resolution.Connection.Git ||
		resolution.Connection.StartDir != externalDir ||
		resolution.Connection.ConfigPath != link {
		t.Fatalf(
			"external no-catalog symlink route = %#v, want non-Git start %q and config %q",
			resolution.Connection,
			externalDir,
			link,
		)
	}
}

func TestNoCatalogInternalDirectorySymlinkToNoGitUsesPhysicalBoundary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup requires elevated privileges on Windows")
	}
	repo := t.TempDir()
	initRunRoutingRepo(t, repo)
	outside := t.TempDir()
	writeRunRoutingFile(t, filepath.Join(outside, "tau.yaml"), "name: outside\n")
	linkDir := filepath.Join(repo, "linked")
	if err := os.Symlink(outside, linkDir); err != nil {
		t.Fatal(err)
	}
	resolution, err := resolveRunRequest(repo, "", filepath.Join(linkDir, "tau.yaml"), "")
	if err != nil {
		t.Fatal(err)
	}
	if resolution.Connection.Git {
		t.Fatalf("mixed Git/non-Git symlink retained Git routing: %#v", resolution.Connection)
	}
}

func executeRunRoutingRoot(t *testing.T, args []string) string {
	t.Helper()
	cmd := NewRoot()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("command %v: %v\nstderr:\n%s\nstdout:\n%s", args, err, stderr.String(), stdout.String())
	}
	return stdout.String()
}

func parseRunRoutingYAML(t *testing.T, rendered string) map[string]any {
	t.Helper()
	var object map[string]any
	if err := yaml.Unmarshal([]byte(rendered), &object); err != nil {
		t.Fatalf("parse rendered YAML: %v\n%s", err, rendered)
	}
	return object
}

func configureRunRoutingProfile(t *testing.T) {
	t.Helper()
	installClusterProfileClientForTest(
		t,
		resolvedWorkloadProfileForTest("test-routing", "jobqueue", 0, 1),
	)
}

func multiProjectRunRoutingRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	writeRunRoutingFile(t, filepath.Join(root, "connections", "shared.yaml"), runRoutingDescriptor)
	writeRunRoutingFile(t, filepath.Join(root, "alpha", "tau", "train.yaml"), "name: alpha-train\n")
	writeRunRoutingFile(t, filepath.Join(root, "beta", "tau", "train.yaml"), "name: beta-train\n")
	writeRunRoutingCatalog(t, root, map[string]projectcatalog.ProjectSpec{
		"alpha": {Path: "alpha", Connection: "connections/shared.yaml"},
		"beta":  {Path: "beta", Connection: "connections/shared.yaml"},
	})
	return root
}

func initRunRoutingRepo(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command("git", "-C", root, "init", "--quiet").CombinedOutput()
	if err != nil {
		t.Fatalf("git init: %v\n%s", err, output)
	}
}

func runRunRoutingGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", root}, args...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return strings.TrimSpace(string(output))
}

func writeRunRoutingCatalog(t *testing.T, root string, projects map[string]projectcatalog.ProjectSpec) {
	t.Helper()
	var builder strings.Builder
	builder.WriteString("schema: tau.projects.v1\nprojects:\n")
	names := make([]string, 0, len(projects))
	for name := range projects {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		project := projects[name]
		fmt.Fprintf(&builder, "  %s:\n    path: %s\n    connection: %s\n", name, project.Path, project.Connection)
		if project.Workspace != "" {
			fmt.Fprintf(&builder, "    workspace: %s\n", project.Workspace)
		}
	}
	writeRunRoutingFile(t, filepath.Join(root, projectcatalog.Filename), builder.String())
}

func writeRunRoutingFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func withRunRoutingCWD(t *testing.T, cwd string) {
	t.Helper()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(previous); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})
}
