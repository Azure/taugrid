// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/Azure/taugrid/cli/internal/projectcatalog"
	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/cli/internal/workspaceconnection"
)

type fakeRunConnectionEnsurer struct {
	calls       int
	connection  workspaceconnection.ActiveConnection
	err         error
	discoveries []workspaceconnection.Discovery
}

func (f *fakeRunConnectionEnsurer) Ensure(context.Context, string) (workspaceconnection.ActiveConnection, error) {
	f.calls++
	return f.connection, f.err
}

func (f *fakeRunConnectionEnsurer) EnsureDiscovery(_ context.Context, discovery workspaceconnection.Discovery) (workspaceconnection.ActiveConnection, error) {
	f.calls++
	f.discoveries = append(f.discoveries, discovery)
	return f.connection, f.err
}

func TestApplyAutomaticRunConnectionFillsWorkspaceAndContext(t *testing.T) {
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace: "sample", ContextName: "aks-flex", KubeconfigPath: "/tmp/tau-kubeconfig",
	}}
	got, connection, err := applyAutomaticRunConnection(
		context.Background(),
		defaultRunDispatchOptions(),
		runConnectionSource{StartDir: "/repo"},
		true,
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	if got.workspace != "sample" || got.kubeContext != "aks-flex" || connection.KubeconfigPath == "" {
		t.Fatalf("options=%#v connection=%#v", got, connection)
	}
}

func TestClientDryRunDiscoversDescriptorWithoutActivation(t *testing.T) {
	root := t.TempDir()
	descriptorPath := filepath.Join(root, "tau", "workspace.connection.yaml")
	if err := os.MkdirAll(filepath.Dir(descriptorPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(descriptorPath, []byte(runRoutingDescriptor), 0o600); err != nil {
		t.Fatal(err)
	}
	options := defaultRunDispatchOptions()
	options.dryRun = "client"
	ensurer := &fakeRunConnectionEnsurer{err: errors.New("must not activate")}
	got, connection, err := applyAutomaticRunConnection(
		context.Background(),
		options,
		runConnectionSource{StartDir: root},
		true,
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	if ensurer.calls != 0 {
		t.Fatalf("client dry-run activated the connection %d times", ensurer.calls)
	}
	if got.workspace != "sample" || got.kubeContext != "taugrid-flex" || connection.KubeconfigPath != "" {
		t.Fatalf("options=%#v connection=%#v", got, connection)
	}
}

func TestLiveClientDryRunActivatesConnection(t *testing.T) {
	options := defaultRunDispatchOptions()
	options.dryRun = "client"
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace: "sample", ContextName: "aks-flex", KubeconfigPath: "/tmp/tau-kubeconfig",
	}}
	got, connection, err := applyLiveRunConnection(
		context.Background(),
		options,
		runConnectionSource{StartDir: "/repo"},
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	if ensurer.calls != 1 || got.workspace != "sample" || got.kubeContext != "aks-flex" || connection.KubeconfigPath == "" {
		t.Fatalf("calls=%d options=%#v connection=%#v", ensurer.calls, got, connection)
	}
}

func TestLiveRunConnectionTreatsConfiguredWorkspaceAsAssertion(t *testing.T) {
	descriptor, err := workspaceconnection.Parse([]byte(runRoutingDescriptor))
	if err != nil {
		t.Fatal(err)
	}
	discovery := workspaceconnection.Discovery{Descriptor: descriptor}
	options := defaultRunDispatchOptions()
	options.workspace = "sample"
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace: "sample", ContextName: "aks-flex",
	}}
	got, connection, err := applyLiveRunConnection(
		context.Background(),
		options,
		runConnectionSource{Discovery: &discovery},
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	if ensurer.calls != 1 || got.workspace != "sample" || connection.Workspace != "sample" {
		t.Fatalf("calls=%d options=%#v connection=%#v", ensurer.calls, got, connection)
	}

	options.workspace = "other"
	_, _, err = applyLiveRunConnection(
		context.Background(),
		options,
		runConnectionSource{Discovery: &discovery},
		ensurer,
	)
	if err == nil || !strings.Contains(err.Error(), "conflicts with active repository workspace connection") {
		t.Fatalf("workspace conflict error = %v", err)
	}
}

func TestLiveRunConnectionVerifiesExplicitRepositoryTarget(t *testing.T) {
	descriptor, err := workspaceconnection.Parse([]byte(runRoutingDescriptor))
	if err != nil {
		t.Fatal(err)
	}
	discovery := workspaceconnection.Discovery{Descriptor: descriptor}
	options := defaultRunDispatchOptions()
	options.workspace = "sample"
	options.workspaceExplicit = true
	options.kubeContext = "taugrid-flex"
	options.kubeContextExplicit = true
	options.kubeContextFromFlag = true
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace: "sample", ContextName: "taugrid-flex", KubeconfigPath: "/tmp/tau-kubeconfig",
	}}

	got, connection, err := applyLiveRunConnection(
		context.Background(),
		options,
		runConnectionSource{Discovery: &discovery},
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	if ensurer.calls != 1 ||
		got.workspace != connection.Workspace ||
		got.kubeContext != connection.ContextName ||
		connection.KubeconfigPath == "" {
		t.Fatalf("calls=%d options=%#v connection=%#v", ensurer.calls, got, connection)
	}

	options.workspace = "other"
	_, _, err = applyLiveRunConnection(
		context.Background(),
		options,
		runConnectionSource{Discovery: &discovery},
		ensurer,
	)
	if err == nil || !strings.Contains(err.Error(), `run workspace "other" conflicts with active repository workspace connection "sample"`) {
		t.Fatalf("workspace conflict error = %v", err)
	}
	if ensurer.calls != 2 {
		t.Fatalf("workspace assertion bypassed verified connection: calls=%d", ensurer.calls)
	}
}

func TestCatalogClientDryRunUsesParsedDescriptorWithoutActivation(t *testing.T) {
	descriptor, err := workspaceconnection.Parse([]byte(runRoutingDescriptor))
	if err != nil {
		t.Fatal(err)
	}
	options := defaultRunDispatchOptions()
	options.dryRun = "client"
	ensurer := &fakeRunConnectionEnsurer{err: errors.New("must not activate")}
	got, _, err := applyAutomaticRunConnection(
		context.Background(),
		options,
		runConnectionSource{
			Catalog:   true,
			Project:   "alpha",
			Discovery: &workspaceconnection.Discovery{Descriptor: descriptor},
		},
		true,
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	if ensurer.calls != 0 || got.workspace != "sample" || got.kubeContext != "taugrid-flex" {
		t.Fatalf("calls=%d options=%#v", ensurer.calls, got)
	}
}

func TestApplyAutomaticRunConnectionPreservesExplicitPolicy(t *testing.T) {
	options := defaultRunDispatchOptions()
	options.workspace = "explicit"
	options.workspaceExplicit = true
	ensurer := &fakeRunConnectionEnsurer{}
	got, _, err := applyAutomaticRunConnection(context.Background(), options, runConnectionSource{StartDir: "/repo"}, true, ensurer)
	if err != nil {
		t.Fatal(err)
	}
	if got.workspace != "explicit" || ensurer.calls != 0 {
		t.Fatalf("options=%#v calls=%d", got, ensurer.calls)
	}
}

func TestApplyAutomaticRunConnectionRequiresDescriptor(t *testing.T) {
	ensurer := &fakeRunConnectionEnsurer{err: workspaceconnection.ErrDescriptorNotFound}
	_, _, err := applyAutomaticRunConnection(context.Background(), defaultRunDispatchOptions(), runConnectionSource{StartDir: "/repo"}, true, ensurer)
	if !errors.Is(err, workspaceconnection.ErrDescriptorNotFound) {
		t.Fatalf("expected descriptor error, got %v", err)
	}
}

func TestCatalogConnectionIsNotBypassedByConfigWorkspace(t *testing.T) {
	descriptor, err := workspaceconnection.Parse([]byte(runRoutingDescriptor))
	if err != nil {
		t.Fatal(err)
	}
	discovery := workspaceconnection.Discovery{Descriptor: descriptor}
	source := runConnectionSource{
		Catalog:   true,
		Project:   "alpha",
		Discovery: &discovery,
	}
	options := defaultRunDispatchOptions()
	options.workspace = "sample"
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace: "sample", ContextName: "catalog-context",
	}}
	got, _, err := applyAutomaticRunConnection(context.Background(), options, source, false, ensurer)
	if err != nil {
		t.Fatal(err)
	}
	if ensurer.calls != 1 || got.kubeContext != "catalog-context" {
		t.Fatalf("calls=%d options=%#v", ensurer.calls, got)
	}
}

func TestCatalogConnectionRejectsConflictingConfigWorkspaceBeforeActivation(t *testing.T) {
	descriptor, err := workspaceconnection.Parse([]byte(runRoutingDescriptor))
	if err != nil {
		t.Fatal(err)
	}
	discovery := workspaceconnection.Discovery{Descriptor: descriptor}
	options := defaultRunDispatchOptions()
	options.workspace = "other"
	ensurer := &fakeRunConnectionEnsurer{}
	_, _, err = applyAutomaticRunConnection(
		context.Background(),
		options,
		runConnectionSource{Catalog: true, Project: "alpha", Workspace: "alpha-workspace", Discovery: &discovery},
		false,
		ensurer,
	)
	if err == nil ||
		!strings.Contains(err.Error(), `policy.workspace "other"`) ||
		!strings.Contains(err.Error(), `project "alpha"`) {
		t.Fatalf("expected catalog workspace conflict, got %v", err)
	}

	if ensurer.calls != 0 {
		t.Fatalf("workspace conflict activated connection %d times", ensurer.calls)
	}
}

func TestCatalogWorkspaceUsesExistingConnectionForClusterAccess(t *testing.T) {
	descriptor, err := workspaceconnection.Parse([]byte(runRoutingDescriptor))
	if err != nil {
		t.Fatal(err)
	}
	discovery := workspaceconnection.Discovery{Descriptor: descriptor}
	options := defaultRunDispatchOptions()
	options.workspace = "alpha-workspace"
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace: "sample", WorkspaceUID: "sample-uid", ContextName: "catalog-context",
		Namespace: "sample-ns", Queue: "sample-queue",
	}}
	got, connection, err := applyLiveRunConnection(
		context.Background(),
		options,
		runConnectionSource{
			Catalog: true, Project: "alpha", Workspace: "alpha-workspace", Discovery: &discovery,
		},
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	if ensurer.calls != 1 || got.workspace != "alpha-workspace" || got.kubeContext != "catalog-context" {
		t.Fatalf("calls=%d options=%#v", ensurer.calls, got)
	}
	if connection.Workspace != "alpha-workspace" ||
		connection.WorkspaceUID != "" ||
		connection.Namespace != "" ||
		connection.Queue != "" {
		t.Fatalf("selected workspace identity retained descriptor placement: %#v", connection)
	}
}

func TestCatalogSelectedWorkspaceAllowsUnreadyDescriptorVerification(t *testing.T) {
	descriptor, err := workspaceconnection.Parse([]byte(runRoutingDescriptor))
	if err != nil {
		t.Fatal(err)
	}
	discovery := workspaceconnection.Discovery{Descriptor: descriptor}
	manager := workspaceconnection.Manager{Verifier: workspaceconnection.KubectlVerifier{}}

	selected := connectionEnsurerForSource(manager, runConnectionSource{
		Catalog:   true,
		Workspace: "alpha-workspace",
		Discovery: &discovery,
	})
	selectedManager, ok := selected.(workspaceconnection.Manager)
	if !ok {
		t.Fatalf("selected ensurer type = %T", selected)
	}
	selectedVerifier, ok := selectedManager.Verifier.(workspaceconnection.KubectlVerifier)
	if !ok {
		t.Fatalf("selected verifier type = %T", selectedManager.Verifier)
	}
	if !selectedManager.AllowUnreadyWorkspace || !selectedVerifier.AllowUnreadyWorkspace {
		t.Fatalf("selected manager = %#v verifier = %#v", selectedManager, selectedVerifier)
	}

	defaultWorkspace := connectionEnsurerForSource(manager, runConnectionSource{
		Catalog:   true,
		Workspace: descriptor.Workspace,
		Discovery: &discovery,
	}).(workspaceconnection.Manager)
	defaultVerifier := defaultWorkspace.Verifier.(workspaceconnection.KubectlVerifier)
	if defaultWorkspace.AllowUnreadyWorkspace || defaultVerifier.AllowUnreadyWorkspace {
		t.Fatalf("default workspace readiness was relaxed: %#v %#v", defaultWorkspace, defaultVerifier)
	}
}

func TestLifecycleCatalogProjectResolvesSelectedWorkspaceNamespace(t *testing.T) {
	command := &cobra.Command{}
	command.SetContext(context.Background())
	connection := workspaceconnection.ActiveConnection{
		Workspace:       "shared-descriptor",
		WorkspaceUID:    "shared-uid",
		ContextName:     "catalog-context",
		SystemNamespace: "tau-platform",
		KubeconfigPath:  filepath.Join(t.TempDir(), "kubeconfig"),
		Namespace:       "shared-namespace",
		Queue:           "shared-queue",
	}
	ensurer := &fakeRunConnectionEnsurer{connection: connection}
	runLifecycleWorkspaceFetcherOverride = func(
		_ *cobra.Command,
		kubeContext, namespace, name string,
	) (tauworkspace.Workspace, error) {
		if kubeContext != "catalog-context" || namespace != "tau-platform" || name != "alpha-workspace" {
			t.Fatalf("fetch workspace context=%q namespace=%q name=%q", kubeContext, namespace, name)
		}
		return tauworkspace.Workspace{
			Metadata: tauworkspace.ObjectMeta{Name: "alpha-workspace", UID: "alpha-uid", Generation: 1},
			Spec: tauworkspace.WorkspaceSpec{
				Queue:  "alpha-queue",
				Target: tauworkspace.WorkspaceTarget{Namespace: "alpha-namespace"},
			},
			Status: tauworkspace.WorkspaceStatus{
				Phase:              "Ready",
				ObservedGeneration: 1,
				Target:             tauworkspace.WorkspaceTargetStatus{ResolvedNamespace: "alpha-namespace"},
				Queue: tauworkspace.WorkspaceQueueStatus{
					LocalQueue: "alpha-queue", ClusterQueue: "alpha-cq",
				},
			},
		}, nil
	}
	t.Cleanup(func() { runLifecycleWorkspaceFetcherOverride = nil })

	route, restore, err := resolveRunLifecycleConnectionFromSource(
		command,
		"",
		"",
		false,
		false,
		false,
		runConnectionSource{
			Git: true, Catalog: true, Project: "alpha", Workspace: "alpha-workspace",
		},
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if route.KubeContext != "catalog-context" || route.Namespace != "alpha-namespace" || route.SystemNamespace != "tau-platform" {
		t.Fatalf("route=%#v", route)
	}
}

func TestLifecycleCatalogProjectRoutesDegradedWorkspace(t *testing.T) {
	command := &cobra.Command{}
	command.SetContext(context.Background())
	connection := workspaceconnection.ActiveConnection{
		Workspace:       "shared-descriptor",
		WorkspaceUID:    "shared-uid",
		ContextName:     "catalog-context",
		SystemNamespace: "tau-platform",
		KubeconfigPath:  filepath.Join(t.TempDir(), "kubeconfig"),
		Namespace:       "shared-namespace",
		Queue:           "shared-queue",
	}
	ensurer := &fakeRunConnectionEnsurer{connection: connection}
	runLifecycleWorkspaceFetcherOverride = func(
		_ *cobra.Command,
		_, _, _ string,
	) (tauworkspace.Workspace, error) {
		workspace := readyTestWorkspace("alpha-workspace", "alpha-uid", "alpha-namespace", "alpha-queue")
		workspace.Status.Phase = "Degraded"
		return workspace, nil
	}
	t.Cleanup(func() { runLifecycleWorkspaceFetcherOverride = nil })

	route, restore, err := resolveRunLifecycleConnectionFromSource(
		command,
		"",
		"",
		false,
		false,
		false,
		runConnectionSource{
			Git: true, Catalog: true, Project: "alpha", Workspace: "alpha-workspace",
		},
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if route.KubeContext != "catalog-context" || route.Namespace != "alpha-namespace" || route.SystemNamespace != "tau-platform" {
		t.Fatalf("route=%#v", route)
	}
}

func TestValidateWorkspaceSelectionRejectsConflicts(t *testing.T) {
	source := runConnectionSource{Catalog: true, Project: "alpha", Workspace: "alpha-workspace"}
	for _, tc := range []struct {
		name, policy, flag, want string
	}{
		{"policy and flag", "policy-workspace", "flag-workspace", "--workspace"},
		{"catalog policy", "other", "", "catalog workspace"},
		{"catalog flag", "", "other", "catalog workspace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateWorkspaceSelection(source, tc.policy, tc.flag)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
	if err := validateWorkspaceSelection(source, "alpha-workspace", "alpha-workspace"); err != nil {
		t.Fatalf("matching workspace rejected: %v", err)
	}
}

func TestExplicitWorkspaceStillBypassesCatalogConnection(t *testing.T) {
	options := defaultRunDispatchOptions()
	options.workspace = "operator-override"
	options.workspaceExplicit = true
	ensurer := &fakeRunConnectionEnsurer{}
	got, _, err := applyAutomaticRunConnection(
		context.Background(),
		options,
		runConnectionSource{Catalog: true},
		false,
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	if got.workspace != "operator-override" || ensurer.calls != 0 {
		t.Fatalf("options=%#v calls=%d", got, ensurer.calls)
	}
}

func TestUseKubeconfigRestoresEnvironment(t *testing.T) {
	t.Setenv("KUBECONFIG", "/tmp/original")
	restore, err := useKubeconfig("/tmp/tau")
	if err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("KUBECONFIG"); got != "/tmp/tau" {
		t.Fatalf("KUBECONFIG = %q", got)
	}
	restore()
	if got := os.Getenv("KUBECONFIG"); got != "/tmp/original" {
		t.Fatalf("restored KUBECONFIG = %q", got)
	}
}

func TestRunLifecycleExplicitWorkspaceResolvesItsTargetNamespace(t *testing.T) {
	command := &cobra.Command{}
	command.SetContext(context.Background())
	workspace := readyWorkspace()
	workspace.Metadata.Name = "research"
	workspace.Status.Target.ResolvedNamespace = "research-runs"

	var gotRoutingNamespace string
	var gotRoutingNamespaceExplicit bool
	restored := false
	resolve := func(
		_ *cobra.Command,
		_ string,
		namespace string,
		_ bool,
		namespaceExplicit bool,
		_ bool,
	) (runLifecycleRoute, func(), error) {
		gotRoutingNamespace = namespace
		gotRoutingNamespaceExplicit = namespaceExplicit
		return runLifecycleRoute{
			KubeContext:     "workspace-context",
			Namespace:       "connected-namespace",
			SystemNamespace: tauworkspace.SystemNamespace,
		}, func() { restored = true }, nil
	}
	fetch := func(
		_ *cobra.Command,
		kubeContext, namespace, name string,
	) (tauworkspace.Workspace, error) {
		if kubeContext != "workspace-context" || namespace != tauworkspace.SystemNamespace || name != "research" {
			t.Fatalf("workspace lookup = context %q namespace %q name %q", kubeContext, namespace, name)
		}
		return workspace, nil
	}

	route, restore, err := resolveRunLifecycleConnectionWithWorkspaceUsing(
		command,
		"ambient-context",
		"",
		"research",
		false,
		false,
		true,
		resolve,
		fetch,
	)
	if err != nil {
		t.Fatal(err)
	}
	if gotRoutingNamespace != "research" || gotRoutingNamespaceExplicit {
		t.Fatalf("routing namespace = %q explicit=%v", gotRoutingNamespace, gotRoutingNamespaceExplicit)
	}
	if route.KubeContext != "workspace-context" || route.Namespace != "research-runs" || route.SystemNamespace != tauworkspace.SystemNamespace {
		t.Fatalf("resolved route=%#v", route)
	}
	if restored {
		t.Fatal("successful workspace resolution restored kubeconfig too early")
	}
	restore()
	if !restored {
		t.Fatal("workspace connection restore was not preserved")
	}
}

func TestRunLifecycleExplicitNamespaceMustMatchWorkspace(t *testing.T) {
	command := &cobra.Command{}
	command.SetContext(context.Background())
	workspace := readyWorkspace()
	workspace.Metadata.Name = "research"
	workspace.Status.Target.ResolvedNamespace = "research-runs"

	restored := false
	_, _, err := resolveRunLifecycleConnectionWithWorkspaceUsing(
		command,
		"ambient-context",
		"other",
		"research",
		false,
		true,
		true,
		func(
			_ *cobra.Command,
			_ string,
			namespace string,
			_ bool,
			namespaceExplicit bool,
			_ bool,
		) (runLifecycleRoute, func(), error) {
			if namespace != "other" || !namespaceExplicit {
				t.Fatalf("routing namespace = %q explicit=%v", namespace, namespaceExplicit)
			}
			return runLifecycleRoute{KubeContext: "workspace-context", Namespace: namespace}, func() { restored = true }, nil
		},
		func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
			return workspace, nil
		},
	)
	if err == nil || !strings.Contains(err.Error(), `namespace "other" conflicts with TauWorkspace "research" target namespace "research-runs"`) {
		t.Fatalf("workspace namespace conflict = %v", err)
	}
	if !restored {
		t.Fatal("workspace namespace conflict did not restore the connection")
	}
}

func TestRunLifecycleWorkspacePlaceholderIsNotExplicitNamespace(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	writeRunRoutingCatalog(t, root, map[string]projectcatalog.ProjectSpec{
		"alpha": {Path: "alpha", Connection: "connections/shared.yaml", Workspace: "research"},
		"beta":  {Path: "beta", Connection: "connections/shared.yaml", Workspace: "other"},
	})
	withRunRoutingCWD(t, root)
	workspace := readyTestWorkspace("research", "research-uid", "research-runs", "research-queue")
	fetch := func(
		_ *cobra.Command,
		_, _, name string,
	) (tauworkspace.Workspace, error) {
		if name != "research" {
			t.Fatalf("workspace name = %q, want research", name)
		}
		return workspace, nil
	}
	runLifecycleWorkspaceFetcherOverride = fetch
	t.Cleanup(func() { runLifecycleWorkspaceFetcherOverride = nil })

	for _, test := range []struct {
		command         string
		explicitContext bool
	}{
		{command: "cancel"},
		{command: "status"},
		{command: "logs", explicitContext: true},
	} {
		t.Run(test.command, func(t *testing.T) {
			command := &cobra.Command{Use: test.command}
			command.SetContext(context.Background())
			command.Flags().String("project", "", "")
			command.Flags().String("context", "", "")
			if err := command.Flags().Set("project", "alpha"); err != nil {
				t.Fatal(err)
			}
			kubeContext := "ambient-context"
			if test.explicitContext {
				kubeContext = "explicit-context"
				if err := command.Flags().Set("context", kubeContext); err != nil {
					t.Fatal(err)
				}
			}
			ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
				Workspace:      "research",
				ContextName:    "catalog-context",
				KubeconfigPath: filepath.Join(t.TempDir(), "kubeconfig"),
			}}

			route, restore, err := resolveRunLifecycleConnectionWithWorkspaceUsing(
				command,
				kubeContext,
				"",
				"research",
				test.explicitContext,
				false,
				true,
				func(
					cmd *cobra.Command,
					kubeContext, namespace string,
					contextExplicit, namespaceExplicit, workspaceRouting bool,
				) (runLifecycleRoute, func(), error) {
					return resolveRunLifecycleConnectionUsing(
						cmd,
						kubeContext,
						namespace,
						contextExplicit,
						namespaceExplicit,
						workspaceRouting,
						ensurer,
					)
				},
				fetch,
			)
			if err != nil {
				t.Fatal(err)
			}
			defer restore()
			wantContext := "catalog-context"
			wantCalls := 1
			if test.explicitContext {
				wantContext = "explicit-context"
				wantCalls = 0
			}
			if route.KubeContext != wantContext || route.Namespace != "research-runs" || ensurer.calls != wantCalls {
				t.Fatalf(
					"route=%#v calls=%d, want context=%q namespace=research-runs calls=%d",
					route,
					ensurer.calls,
					wantContext,
					wantCalls,
				)
			}
		})
	}
}

func TestRunLifecycleRejectsCatalogWorkspaceOverrideBeforeActivation(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	writeRunRoutingCatalog(t, root, map[string]projectcatalog.ProjectSpec{
		"alpha": {Path: "alpha", Connection: "connections/shared.yaml", Workspace: "workspace-a"},
	})
	withRunRoutingCWD(t, filepath.Join(root, "alpha"))
	command := &cobra.Command{Use: "cancel"}
	command.SetContext(context.Background())
	activated := false

	_, _, err := resolveRunLifecycleConnectionWithWorkspaceUsing(
		command,
		"ambient-context",
		"",
		"workspace-b",
		false,
		false,
		true,
		func(*cobra.Command, string, string, bool, bool, bool) (runLifecycleRoute, func(), error) {
			activated = true
			return runLifecycleRoute{}, func() {}, nil
		},
		func(*cobra.Command, string, string, string) (tauworkspace.Workspace, error) {
			t.Fatal("workspace conflict fetched an override")
			return tauworkspace.Workspace{}, nil
		},
	)
	if err == nil ||
		!strings.Contains(err.Error(), `--workspace "workspace-b"`) ||
		!strings.Contains(err.Error(), `catalog workspace "workspace-a"`) {
		t.Fatalf("workspace conflict = %v", err)
	}
	if activated {
		t.Fatal("workspace conflict activated the catalog connection")
	}
}

func TestRunLifecycleExplicitRoutingBypassesCatalogRootAmbiguity(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	withRunRoutingCWD(t, root)
	workspace := readyTestWorkspace("research", "research-uid", "research-runs", "research-queue")

	for _, commandName := range []string{"cancel", "status", "logs"} {
		t.Run(commandName, func(t *testing.T) {
			command := &cobra.Command{Use: commandName}
			command.SetContext(context.Background())
			command.Flags().String("context", "", "")
			if err := command.Flags().Set("context", "explicit-context"); err != nil {
				t.Fatal(err)
			}
			ensurer := &fakeRunConnectionEnsurer{}

			route, restore, err := resolveRunLifecycleConnectionWithWorkspaceUsing(
				command,
				"explicit-context",
				"",
				"research",
				true,
				false,
				true,
				func(
					cmd *cobra.Command,
					kubeContext, namespace string,
					contextExplicit, namespaceExplicit, workspaceRouting bool,
				) (runLifecycleRoute, func(), error) {
					return resolveRunLifecycleConnectionUsing(
						cmd,
						kubeContext,
						namespace,
						contextExplicit,
						namespaceExplicit,
						workspaceRouting,
						ensurer,
					)
				},
				func(_ *cobra.Command, kubeContext, _, name string) (tauworkspace.Workspace, error) {
					if kubeContext != "explicit-context" || name != "research" {
						t.Fatalf("fetch context=%q workspace=%q", kubeContext, name)
					}
					return workspace, nil
				},
			)
			if err != nil {
				t.Fatal(err)
			}
			defer restore()
			if route.KubeContext != "explicit-context" || route.Namespace != "research-runs" || ensurer.calls != 0 {
				t.Fatalf("route=%#v calls=%d", route, ensurer.calls)
			}
		})
	}
}

func TestRunLifecycleExplicitWorkspaceRoutesOutsideGit(t *testing.T) {
	withRunRoutingCWD(t, t.TempDir())
	workspace := readyTestWorkspace("research", "research-uid", "research-runs", "research-queue")
	fetch := func(
		_ *cobra.Command,
		_, _, name string,
	) (tauworkspace.Workspace, error) {
		if name != "research" {
			t.Fatalf("workspace name = %q, want research", name)
		}
		return workspace, nil
	}

	for _, commandName := range []string{"cancel", "status", "logs"} {
		t.Run(commandName, func(t *testing.T) {
			command := &cobra.Command{Use: commandName}
			command.SetContext(context.Background())
			ensurer := &fakeRunConnectionEnsurer{}

			route, restore, err := resolveRunLifecycleConnectionWithWorkspaceUsing(
				command,
				"ambient-context",
				"",
				"research",
				false,
				false,
				true,
				func(
					cmd *cobra.Command,
					kubeContext, namespace string,
					contextExplicit, namespaceExplicit, workspaceRouting bool,
				) (runLifecycleRoute, func(), error) {
					return resolveRunLifecycleConnectionUsing(
						cmd,
						kubeContext,
						namespace,
						contextExplicit,
						namespaceExplicit,
						workspaceRouting,
						ensurer,
					)
				},
				fetch,
			)
			if err != nil {
				t.Fatal(err)
			}
			defer restore()
			if route.KubeContext != "ambient-context" || route.Namespace != "research-runs" || ensurer.calls != 0 {
				t.Fatalf(
					"route=%#v calls=%d, want context=ambient-context namespace=research-runs calls=0",
					route,
					ensurer.calls,
				)
			}
		})
	}
}

func TestAmbientContextDoesNotBypassEnabledRepository(t *testing.T) {
	t.Setenv("TAU_CONTEXT", "ambient-admin-context")
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		Workspace: "sample", ContextName: "descriptor-context", Namespace: "sample",
	}}
	command := &cobra.Command{}
	command.SetContext(context.Background())
	route, restore, err := resolveRunLifecycleConnectionWithEnsurer(
		command,
		defaultKubeContext(),
		"",
		false,
		false,
		false,
		"",
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if ensurer.calls != 1 || route.KubeContext != "descriptor-context" || route.Namespace != "sample" {
		t.Fatalf("calls=%d route=%#v", ensurer.calls, route)
	}
}

func TestExplicitContextBypassesDescriptor(t *testing.T) {
	ensurer := &fakeRunConnectionEnsurer{}
	command := &cobra.Command{}
	command.SetContext(context.Background())
	route, restore, err := resolveRunLifecycleConnectionWithEnsurer(
		command,
		"explicit-context",
		"custom",
		true,
		true,
		false,
		"",
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if ensurer.calls != 0 || route.KubeContext != "explicit-context" || route.Namespace != "custom" {
		t.Fatalf("calls=%d route=%#v", ensurer.calls, route)
	}
}

func TestAmbientContextIsAnExplicitRunTarget(t *testing.T) {
	t.Setenv("TAU_CONTEXT", "ambient-admin-context")
	command := &cobra.Command{}
	command.Flags().String("context", defaultKubeContext(), "")
	if err := command.ParseFlags(nil); err != nil {
		t.Fatal(err)
	}
	if !runContextExplicit(command) {
		t.Fatal("an ambient TAU_CONTEXT names a cluster, so run must treat it as explicit")
	}
	if err := command.Flags().Set("context", "explicit-context"); err != nil {
		t.Fatal(err)
	}
	if !runContextExplicit(command) {
		t.Fatal("a typed --context must stay explicit")
	}
}

func TestLifecycleCatalogRoutingRequiresProjectAtRoot(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	withRunRoutingCWD(t, root)
	command := &cobra.Command{}
	command.SetContext(context.Background())
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		ContextName: "catalog-context",
		Namespace:   "catalog-namespace",
	}}

	_, _, err := resolveRunLifecycleConnectionWithEnsurer(
		command,
		"ambient-context",
		"",
		false,
		false,
		false,
		"",
		ensurer,
	)
	if err == nil || !strings.Contains(err.Error(), "--project") {
		t.Fatalf("expected root lifecycle ambiguity, got %v", err)
	}
	if ensurer.calls != 0 {
		t.Fatalf("ambiguous lifecycle contacted connection manager %d times", ensurer.calls)
	}

	route, restore, err := resolveRunLifecycleConnectionWithEnsurer(
		command,
		"ambient-context",
		"",
		false,
		false,
		false,
		"alpha",
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if route.KubeContext != "catalog-context" || route.Namespace != "catalog-namespace" {
		t.Fatalf("route=%#v", route)
	}
	wantDiscovery, err := filepath.EvalSymlinks(filepath.Join(root, "connections", "shared.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ensurer.discoveries) != 1 {
		t.Fatalf("exact catalog discoveries = %#v", ensurer.discoveries)
	}
	info, err := os.Stat(ensurer.discoveries[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	wantInfo, err := os.Stat(wantDiscovery)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(info, wantInfo) {
		t.Fatalf("discovery path = %q, want %q", ensurer.discoveries[0].Path, wantDiscovery)
	}
}

func TestLifecycleExplicitContextBypassesCatalogAmbiguity(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	withRunRoutingCWD(t, root)
	command := &cobra.Command{}
	command.SetContext(context.Background())
	ensurer := &fakeRunConnectionEnsurer{}
	route, restore, err := resolveRunLifecycleConnectionWithEnsurer(
		command,
		"explicit-context",
		"explicit-namespace",
		true,
		true,
		false,
		"",
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if route.KubeContext != "explicit-context" || route.Namespace != "explicit-namespace" || ensurer.calls != 0 {
		t.Fatalf("route=%#v calls=%d", route, ensurer.calls)
	}
}

func TestLifecycleExplicitContextBypassesMissingUnboundProjectAssignment(t *testing.T) {
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	writeRunRoutingFile(t, filepath.Join(root, projectcatalog.Filename), `schema: tau.projects.v1
projects:
  alpha:
    path: alpha
`)
	writeRunRoutingFile(t, filepath.Join(root, "alpha", "tau", "train.yaml"), "name: alpha-train\n")
	withRunRoutingCWD(t, filepath.Join(root, "alpha"))
	t.Setenv("TAU_CONFIG_DIR", t.TempDir())
	command := &cobra.Command{}
	command.SetContext(context.Background())
	ensurer := &fakeRunConnectionEnsurer{}

	route, restore, err := resolveRunLifecycleConnectionWithEnsurer(
		command,
		"explicit-context",
		"explicit-namespace",
		true,
		true,
		false,
		"",
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if route.KubeContext != "explicit-context" || route.Namespace != "explicit-namespace" || ensurer.calls != 0 {
		t.Fatalf("route=%#v calls=%d", route, ensurer.calls)
	}
}

func TestLifecycleExplicitContextStillResolvesProjectWorkspace(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	writeRunRoutingCatalog(t, root, map[string]projectcatalog.ProjectSpec{
		"alpha": {Path: "alpha", Connection: "connections/shared.yaml", Workspace: "alpha-workspace"},
		"beta":  {Path: "beta", Connection: "connections/shared.yaml", Workspace: "beta-workspace"},
	})
	withRunRoutingCWD(t, root)
	command := &cobra.Command{}
	command.SetContext(context.Background())
	command.Flags().String("context", "", "")
	if err := command.Flags().Set("context", "explicit-context"); err != nil {
		t.Fatal(err)
	}
	runLifecycleWorkspaceFetcherOverride = func(
		_ *cobra.Command,
		kubeContext, namespace, name string,
	) (tauworkspace.Workspace, error) {
		if kubeContext != "explicit-context" || namespace != defaultSystemNamespace() || name != "alpha-workspace" {
			t.Fatalf("fetch workspace context=%q namespace=%q name=%q", kubeContext, namespace, name)
		}
		return readyTestWorkspace("alpha-workspace", "alpha-uid", "alpha-namespace", "alpha-queue"), nil
	}
	t.Cleanup(func() { runLifecycleWorkspaceFetcherOverride = nil })

	route, restore, err := resolveRunLifecycleConnectionWithEnsurer(
		command,
		"explicit-context",
		"",
		true,
		false,
		false,
		"alpha",
		&fakeRunConnectionEnsurer{},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if route.KubeContext != "explicit-context" || route.Namespace != "alpha-namespace" {
		t.Fatalf("route=%#v", route)
	}
}

func TestLifecycleExplicitContextResolvesImplicitCatalogWorkspace(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	writeRunRoutingCatalog(t, root, map[string]projectcatalog.ProjectSpec{
		"alpha": {Path: "alpha", Connection: "connections/shared.yaml", Workspace: "alpha-workspace"},
		"beta":  {Path: "beta", Connection: "connections/shared.yaml", Workspace: "beta-workspace"},
	})
	withRunRoutingCWD(t, filepath.Join(root, "alpha"))
	command := &cobra.Command{}
	command.SetContext(context.Background())
	command.Flags().String("context", "", "")
	if err := command.Flags().Set("context", "explicit-context"); err != nil {
		t.Fatal(err)
	}
	runLifecycleWorkspaceFetcherOverride = func(
		_ *cobra.Command,
		kubeContext, namespace, name string,
	) (tauworkspace.Workspace, error) {
		if kubeContext != "explicit-context" || namespace != defaultSystemNamespace() || name != "alpha-workspace" {
			t.Fatalf("fetch workspace context=%q namespace=%q name=%q", kubeContext, namespace, name)
		}
		return readyTestWorkspace("alpha-workspace", "alpha-uid", "alpha-namespace", "alpha-queue"), nil
	}
	t.Cleanup(func() { runLifecycleWorkspaceFetcherOverride = nil })

	route, restore, err := resolveRunLifecycleConnectionWithEnsurer(
		command,
		"explicit-context",
		"",
		true,
		false,
		false,
		"",
		&fakeRunConnectionEnsurer{},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if route.KubeContext != "explicit-context" || route.Namespace != "alpha-namespace" {
		t.Fatalf("route=%#v", route)
	}
}

func TestWorkspaceControlPlaneResolutionDoesNotFetchWorkloadPlacement(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	writeRunRoutingCatalog(t, root, map[string]projectcatalog.ProjectSpec{
		"alpha": {Path: "alpha", Connection: "connections/shared.yaml", Workspace: "alpha-workspace"},
	})
	withRunRoutingCWD(t, filepath.Join(root, "alpha"))
	command := &cobra.Command{}
	command.SetContext(context.Background())
	runLifecycleWorkspaceFetcherOverride = func(
		*cobra.Command, string, string, string,
	) (tauworkspace.Workspace, error) {
		t.Fatal("control-plane resolution fetched TauWorkspace workload placement")
		return tauworkspace.Workspace{}, nil
	}
	t.Cleanup(func() { runLifecycleWorkspaceFetcherOverride = nil })
	ensurer := &fakeRunConnectionEnsurer{connection: workspaceconnection.ActiveConnection{
		ContextName: "catalog-context", KubeconfigPath: filepath.Join(t.TempDir(), "kubeconfig"),
	}}

	gotContext, restore, err := resolveWorkspaceControlPlaneConnectionWithEnsurer(
		command,
		"",
		defaultSystemNamespace(),
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if gotContext != "catalog-context" || ensurer.calls != 1 {
		t.Fatalf("context=%q calls=%d", gotContext, ensurer.calls)
	}
}

func TestWorkspaceControlPlaneExplicitContextBypassesCatalogAmbiguity(t *testing.T) {
	root := multiProjectRunRoutingRepo(t)
	withRunRoutingCWD(t, root)
	command := &cobra.Command{}
	command.SetContext(context.Background())
	command.Flags().String("context", "", "")
	if err := command.Flags().Set("context", "explicit-context"); err != nil {
		t.Fatal(err)
	}
	ensurer := &fakeRunConnectionEnsurer{}

	gotContext, restore, err := resolveWorkspaceControlPlaneConnectionWithEnsurer(
		command,
		"explicit-context",
		defaultSystemNamespace(),
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if gotContext != "explicit-context" || ensurer.calls != 0 {
		t.Fatalf("context=%q calls=%d", gotContext, ensurer.calls)
	}
}

func TestWorkspaceControlPlaneExplicitContextBypassesMissingUnboundProjectAssignment(t *testing.T) {
	root := t.TempDir()
	initRunRoutingRepo(t, root)
	writeRunRoutingFile(t, filepath.Join(root, projectcatalog.Filename), `schema: tau.projects.v1
projects:
  alpha:
    path: alpha
`)
	writeRunRoutingFile(t, filepath.Join(root, "alpha", "tau", "train.yaml"), "name: alpha-train\n")
	withRunRoutingCWD(t, filepath.Join(root, "alpha"))
	t.Setenv("TAU_CONFIG_DIR", t.TempDir())
	command := &cobra.Command{}
	command.SetContext(context.Background())
	command.Flags().String("context", "", "")
	if err := command.Flags().Set("context", "explicit-context"); err != nil {
		t.Fatal(err)
	}
	ensurer := &fakeRunConnectionEnsurer{}

	gotContext, restore, err := resolveWorkspaceControlPlaneConnectionWithEnsurer(
		command,
		"explicit-context",
		defaultSystemNamespace(),
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if gotContext != "explicit-context" || ensurer.calls != 0 {
		t.Fatalf("context=%q calls=%d", gotContext, ensurer.calls)
	}
}

func readyTestWorkspace(name, uid, namespace, queue string) tauworkspace.Workspace {
	return tauworkspace.Workspace{
		Metadata: tauworkspace.ObjectMeta{Name: name, UID: uid, Generation: 1},
		Spec: tauworkspace.WorkspaceSpec{
			Queue:  queue,
			Target: tauworkspace.WorkspaceTarget{Namespace: namespace},
		},
		Status: tauworkspace.WorkspaceStatus{
			Phase:              "Ready",
			ObservedGeneration: 1,
			Target:             tauworkspace.WorkspaceTargetStatus{ResolvedNamespace: namespace},
			Queue: tauworkspace.WorkspaceQueueStatus{
				LocalQueue: queue, ClusterQueue: queue + "-cq",
			},
		},
	}
}

func TestLifecycleOutsideRepositoryRequiresOperatorRouting(t *testing.T) {
	root := t.TempDir()
	withRunRoutingCWD(t, root)
	command := &cobra.Command{}
	command.SetContext(context.Background())
	ensurer := &fakeRunConnectionEnsurer{}
	if _, _, err := resolveRunLifecycleConnectionWithEnsurer(
		command,
		"ambient-context",
		"",
		false,
		false,
		false,
		"",
		ensurer,
	); err == nil || !strings.Contains(err.Error(), "outside a Git repository") {
		t.Fatalf("expected outside-repository error, got %v", err)
	}
	route, restore, err := resolveRunLifecycleConnectionWithEnsurer(
		command,
		"ambient-context",
		"explicit-namespace",
		false,
		true,
		false,
		"",
		ensurer,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if route.KubeContext != "ambient-context" || route.Namespace != "explicit-namespace" || route.SystemNamespace != defaultSystemNamespace() || ensurer.calls != 0 {
		t.Fatalf("route=%#v calls=%d", route, ensurer.calls)
	}
}

func TestResolveRunLifecycleConnectionReturnsCompleteRouteWithSystemNamespace(t *testing.T) {
	t.Setenv(systemNamespaceEnvironment, "")

	t.Run("ambiguous catalog with explicit context returns discovered system namespace", func(t *testing.T) {
		root := multiProjectRunRoutingRepo(t)
		withRunRoutingCWD(t, root)
		withWorkloadNamespaceDiscoverer(t, func(_ *cobra.Command, kubeContext string) (tauworkspace.Workspace, error) {
			if kubeContext != "explicit-context" {
				t.Fatalf("discoverer context = %q, want explicit-context", kubeContext)
			}
			ws := readyTestWorkspace("research", "uid-1", "research-ns", "research-q")
			ws.Metadata.Namespace = "tau-platform"
			return ws, nil
		})
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		cmd.Flags().String("context", "", "")
		if err := cmd.Flags().Set("context", "explicit-context"); err != nil {
			t.Fatal(err)
		}
		route, restore, err := resolveRunLifecycleConnectionWithEnsurer(
			cmd,
			"explicit-context",
			"",
			true,
			false,
			false,
			"",
			&fakeRunConnectionEnsurer{},
		)
		if err != nil {
			t.Fatal(err)
		}
		defer restore()
		want := runLifecycleRoute{
			KubeContext:     "explicit-context",
			Namespace:       "research-ns",
			SystemNamespace: "tau-platform",
		}
		if route != want {
			t.Fatalf("route = %#v, want %#v", route, want)
		}
	})

	t.Run("explicit system-namespace flag overrides discovered system namespace in route", func(t *testing.T) {
		withRunRoutingCWD(t, t.TempDir())
		withWorkloadNamespaceDiscoverer(t, func(*cobra.Command, string) (tauworkspace.Workspace, error) {
			ws := readyTestWorkspace("research", "uid-1", "research-ns", "research-q")
			ws.Metadata.Namespace = "tau-platform"
			return ws, nil
		})
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		cmd.Flags().String("system-namespace", "", "")
		if err := cmd.Flags().Set("system-namespace", "tau-override"); err != nil {
			t.Fatal(err)
		}
		route, restore, err := resolveRunLifecycleConnectionFromSource(
			cmd,
			"explicit-context",
			"",
			true,
			false,
			false,
			runConnectionSource{},
			&fakeRunConnectionEnsurer{},
		)
		if err != nil {
			t.Fatal(err)
		}
		defer restore()
		want := runLifecycleRoute{
			KubeContext:     "explicit-context",
			Namespace:       "research-ns",
			SystemNamespace: "tau-override",
		}
		if route != want {
			t.Fatalf("route = %#v, want %#v", route, want)
		}
	})

	t.Run("descriptor-not-found git repo returns discovered system namespace", func(t *testing.T) {
		root := t.TempDir()
		initRunRoutingRepo(t, root)
		withRunRoutingCWD(t, root)
		withWorkloadNamespaceDiscoverer(t, func(*cobra.Command, string) (tauworkspace.Workspace, error) {
			ws := readyTestWorkspace("research", "uid-1", "research-ns", "research-q")
			ws.Metadata.Namespace = "tau-discovered"
			return ws, nil
		})
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		route, restore, err := resolveRunLifecycleConnectionFromSource(
			cmd,
			"ambient-context",
			"",
			false,
			false,
			false,
			runConnectionSource{Git: true, StartDir: root},
			&fakeRunConnectionEnsurer{err: workspaceconnection.ErrDescriptorNotFound},
		)
		if err != nil {
			t.Fatal(err)
		}
		defer restore()
		want := runLifecycleRoute{
			KubeContext:     "ambient-context",
			Namespace:       "research-ns",
			SystemNamespace: "tau-discovered",
		}
		if route != want {
			t.Fatalf("route = %#v, want %#v", route, want)
		}
	})
}
