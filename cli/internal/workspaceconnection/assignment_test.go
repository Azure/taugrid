// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package workspaceconnection

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/Azure/taugrid/cli/internal/repository"
)

func TestAssignmentRoundTripAndIsolation(t *testing.T) {
	repositoryRoot := t.TempDir()
	projectRoot := filepath.Join(repositoryRoot, "projects", "vision")
	if err := os.MkdirAll(projectRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	scope := AssignmentScope{
		RepositoryRoot:     repositoryRoot,
		RealRepositoryRoot: repositoryRoot,
		Project:            "vision",
		ProjectRoot:        projectRoot,
		RealProjectRoot:    projectRoot,
	}
	configDir := t.TempDir()
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	descriptor := assignmentTestDescriptor("vision", "aks-west")

	assignment, path, err := SaveAssignment(
		configDir,
		scope,
		descriptor,
		"workspace-uid",
		"cached",
		false,
		now,
	)
	if err != nil {
		t.Fatal(err)
	}
	if assignment.Descriptor.Workspace != "vision" || assignment.AssignedAt != now {
		t.Fatalf("assignment = %#v", assignment)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("assignment mode = %o, want 600", info.Mode().Perm())
	}
	discovery, loaded, loadedPath, err := AssignmentDiscovery(configDir, scope)
	if err != nil {
		t.Fatal(err)
	}
	if loadedPath != path ||
		loaded.WorkspaceUID != "workspace-uid" ||
		discovery.Descriptor.Workspace != "vision" ||
		discovery.Path != path ||
		discovery.RepositoryRoot != repositoryRoot {
		t.Fatalf("discovery=%#v assignment=%#v path=%s", discovery, loaded, loadedPath)
	}

	otherScope := scope
	otherScope.Project = "language"
	if _, _, err := LoadAssignment(configDir, otherScope); !errors.Is(err, ErrAssignmentNotFound) {
		t.Fatalf("other project load error = %v", err)
	}
}

func TestAssignmentReplacementAndClear(t *testing.T) {
	root := t.TempDir()
	scope := AssignmentScope{
		RepositoryRoot:     root,
		RealRepositoryRoot: root,
		ProjectRoot:        root,
		RealProjectRoot:    root,
	}
	configDir := t.TempDir()
	now := time.Now()
	if _, _, err := SaveAssignment(
		configDir, scope, assignmentTestDescriptor("first", "east"), "uid-1", "cached", false, now,
	); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SaveAssignment(
		configDir, scope, assignmentTestDescriptor("second", "west"), "uid-2", "cached", false, now,
	); err == nil {
		t.Fatal("expected replacement guard")
	}
	if _, _, err := SaveAssignment(
		configDir, scope, assignmentTestDescriptor("second", "west"), "uid-2", "cached", true, now,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := ClearAssignment(configDir, scope); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadAssignment(configDir, scope); !errors.Is(err, ErrAssignmentNotFound) {
		t.Fatalf("load after clear error = %v", err)
	}
}

func TestAssignmentRejectsProjectOutsideRepository(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	scope := AssignmentScope{
		RepositoryRoot:     root,
		RealRepositoryRoot: root,
		ProjectRoot:        other,
		RealProjectRoot:    other,
	}
	if _, err := AssignmentPath(t.TempDir(), scope); err == nil {
		t.Fatal("expected containment error")
	}
}

func TestAssignmentDiscoveryForBoundaryNoGitFromTauDirectory(t *testing.T) {
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	tauDir := filepath.Join(root, "tau")
	if err := os.MkdirAll(tauDir, 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(tauDir, "pong.yaml")
	if err := os.WriteFile(configPath, []byte("name: pong\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcDir := filepath.Join(root, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nestedTau := filepath.Join(tauDir, "sub")
	if err := os.MkdirAll(nestedTau, 0o755); err != nil {
		t.Fatal(err)
	}

	configDir := t.TempDir()
	rootScope := AssignmentScope{
		RepositoryRoot:     root,
		RealRepositoryRoot: realRoot,
		ProjectRoot:        root,
		RealProjectRoot:    realRoot,
	}
	if _, _, err := SaveAssignment(
		configDir,
		rootScope,
		assignmentTestDescriptor("research", "aks-flex"),
		"workspace-uid",
		"cached",
		false,
		time.Now(),
	); err != nil {
		t.Fatal(err)
	}

	rootBoundary, err := repository.Resolve(root)
	if err != nil {
		t.Fatal(err)
	}
	rootDiscovery, _, _, _, err := AssignmentDiscoveryForBoundary(configDir, rootBoundary)
	if err != nil {
		t.Fatal(err)
	}

	tauBoundary, err := repository.Resolve(configPath)
	if err != nil {
		t.Fatal(err)
	}
	tauDiscovery, _, tauScope, _, err := AssignmentDiscoveryForBoundary(configDir, tauBoundary)
	if err != nil {
		t.Fatalf("AssignmentDiscoveryForBoundary(%s): %v", configPath, err)
	}
	if tauScope != rootScope ||
		tauDiscovery.RepositoryRoot != root ||
		tauDiscovery.RealRepositoryRoot != realRoot ||
		ConnectionKeyForDiscovery(tauDiscovery) != ConnectionKeyForDiscovery(rootDiscovery) {
		t.Fatalf("tau assignment discovery = %#v scope = %#v, want root %#v", tauDiscovery, tauScope, rootDiscovery)
	}

	for _, otherDir := range []string{srcDir, nestedTau} {
		otherBoundary, err := repository.Resolve(otherDir)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, _, err := AssignmentDiscoveryForBoundary(configDir, otherBoundary); !errors.Is(err, ErrAssignmentNotFound) {
			t.Fatalf("AssignmentDiscoveryForBoundary(%s) error = %v, want ErrAssignmentNotFound", otherDir, err)
		}
	}
}

func TestAssignmentDiscoveryForBoundaryNoGitEscapingConfigSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup requires elevated privileges on Windows")
	}
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	realOutside, err := filepath.EvalSymlinks(outside)
	if err != nil {
		t.Fatal(err)
	}
	outsideConfig := filepath.Join(outside, "pong.yaml")
	if err := os.WriteFile(outsideConfig, []byte("name: pong\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tauDir := filepath.Join(root, "tau")
	if err := os.MkdirAll(tauDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkConfig := filepath.Join(tauDir, "pong.yaml")
	if err := os.Symlink(outsideConfig, linkConfig); err != nil {
		t.Fatal(err)
	}

	configDir := t.TempDir()
	for _, entry := range []struct {
		lexical   string
		real      string
		workspace string
	}{
		{lexical: root, real: realRoot, workspace: "parent-ws"},
		{lexical: outside, real: realOutside, workspace: "outside-ws"},
	} {
		scope := AssignmentScope{
			RepositoryRoot:     entry.lexical,
			RealRepositoryRoot: entry.real,
			ProjectRoot:        entry.lexical,
			RealProjectRoot:    entry.real,
		}
		if _, _, err := SaveAssignment(
			configDir,
			scope,
			assignmentTestDescriptor(entry.workspace, "aks-flex"),
			entry.workspace+"-uid",
			"cached",
			false,
			time.Now(),
		); err != nil {
			t.Fatal(err)
		}
	}

	linkBoundary, err := repository.Resolve(linkConfig)
	if err != nil {
		t.Fatal(err)
	}
	_, _, linkScope, _, err := AssignmentDiscoveryForBoundary(configDir, linkBoundary)
	if !errors.Is(err, ErrAssignmentNotFound) || !errors.Is(err, ErrAssignmentScopeIneligible) {
		t.Fatalf("AssignmentDiscoveryForBoundary(%s) error = %v, want ErrAssignmentNotFound + ErrAssignmentScopeIneligible", linkConfig, err)
	}
	if linkScope != (AssignmentScope{}) {
		t.Fatalf("AssignmentDiscoveryForBoundary(%s) scope = %#v, want zero ineligible scope", linkConfig, linkScope)
	}
}

func TestAssignmentDiscoveryForBoundaryNoGitInternalConfigSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup requires elevated privileges on Windows")
	}
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	otherDir := filepath.Join(root, "other")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	actualConfig := filepath.Join(otherDir, "pong.yaml")
	if err := os.WriteFile(actualConfig, []byte("name: pong\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tauDir := filepath.Join(root, "tau")
	if err := os.MkdirAll(tauDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkConfig := filepath.Join(tauDir, "pong.yaml")
	if err := os.Symlink(actualConfig, linkConfig); err != nil {
		t.Fatal(err)
	}

	linkBoundary, err := repository.Resolve(linkConfig)
	if err != nil {
		t.Fatal(err)
	}
	configDir := t.TempDir()
	_, _, emptyScope, _, err := AssignmentDiscoveryForBoundary(configDir, linkBoundary)
	if !errors.Is(err, ErrAssignmentNotFound) || !errors.Is(err, ErrAssignmentScopeIneligible) {
		t.Fatalf("unassigned internal symlink error = %v, want ErrAssignmentNotFound + ErrAssignmentScopeIneligible", err)
	}
	if emptyScope != (AssignmentScope{}) {
		t.Fatalf("unassigned internal symlink scope = %#v, want zero ineligible scope", emptyScope)
	}

	rootScope := AssignmentScope{
		RepositoryRoot:     root,
		RealRepositoryRoot: realRoot,
		ProjectRoot:        root,
		RealProjectRoot:    realRoot,
	}
	if _, _, err := SaveAssignment(
		configDir,
		rootScope,
		assignmentTestDescriptor("parent-ws", "aks-flex"),
		"parent-uid",
		"cached",
		false,
		time.Now(),
	); err != nil {
		t.Fatal(err)
	}

	gotDiscovery, _, gotScope, _, err := AssignmentDiscoveryForBoundary(configDir, linkBoundary)
	if err != nil {
		t.Fatalf("assigned internal symlink discovery: %v", err)
	}
	if gotScope != rootScope || gotDiscovery.Descriptor.Workspace != "parent-ws" {
		t.Fatalf("assigned internal symlink = (%#v, %#v), want parent-ws at %#v", gotDiscovery, gotScope, rootScope)
	}

	// Search root + separate target file checks containment against the actual file.
	outside := t.TempDir()
	outsideConfig := filepath.Join(outside, "escape.yaml")
	if err := os.WriteFile(outsideConfig, []byte("name: escape\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapingLink := filepath.Join(tauDir, "escape.yaml")
	if err := os.Symlink(outsideConfig, escapingLink); err != nil {
		t.Fatal(err)
	}
	rootBoundary, err := repository.Resolve(root)
	if err != nil {
		t.Fatal(err)
	}
	tauBoundary, err := repository.Resolve(tauDir)
	if err != nil {
		t.Fatal(err)
	}
	if got, _, scope, _, err := AssignmentDiscoveryForBoundaryPath(configDir, tauBoundary, linkConfig); err != nil ||
		scope != rootScope || got.Descriptor.Workspace != "parent-ws" {
		t.Fatalf("AssignmentDiscoveryForBoundaryPath(tau, internal) = (%#v, %#v, %v), want parent-ws", got, scope, err)
	}
	for _, b := range []repository.Boundary{rootBoundary, tauBoundary} {
		if _, _, scope, _, err := AssignmentDiscoveryForBoundaryPath(configDir, b, escapingLink); !errors.Is(err, ErrAssignmentNotFound) ||
			!errors.Is(err, ErrAssignmentScopeIneligible) || scope != (AssignmentScope{}) {
			t.Fatalf("AssignmentDiscoveryForBoundaryPath(%s, escaping) = (%#v, %v), want ErrAssignmentNotFound+ErrAssignmentScopeIneligible", b.LexicalStartDir, scope, err)
		}
	}

	// A symlink inside tau/ whose target stays within tau/ uses tau/'s own scope
	// for both file-based and search-root-plus-target discovery, while a symlink
	// to another directory inside the project keeps falling back to the parent.
	realTauDir, err := filepath.EvalSymlinks(tauDir)
	if err != nil {
		t.Fatal(err)
	}
	tauScope := AssignmentScope{
		RepositoryRoot:     tauDir,
		RealRepositoryRoot: realTauDir,
		ProjectRoot:        tauDir,
		RealProjectRoot:    realTauDir,
	}
	if _, _, err := SaveAssignment(
		configDir,
		tauScope,
		assignmentTestDescriptor("child-ws", "aks-east"),
		"child-uid",
		"cached",
		false,
		time.Now(),
	); err != nil {
		t.Fatal(err)
	}
	presetsDir := filepath.Join(tauDir, "presets")
	if err := os.MkdirAll(presetsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	presetConfig := filepath.Join(presetsDir, "train.yaml")
	if err := os.WriteFile(presetConfig, []byte("name: train\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tauPresetLink := filepath.Join(tauDir, "train.yaml")
	if err := os.Symlink(presetConfig, tauPresetLink); err != nil {
		t.Fatal(err)
	}
	tauPresetBoundary, err := repository.Resolve(tauPresetLink)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		boundary  repository.Boundary
		target    string
		wantScope AssignmentScope
		wantWS    string
	}{
		{name: "file symlink within tau", boundary: tauPresetBoundary, wantScope: tauScope, wantWS: "child-ws"},
		{name: "tau boundary + symlink within tau", boundary: tauBoundary, target: tauPresetLink, wantScope: tauScope, wantWS: "child-ws"},
		{name: "file symlink outside tau within project", boundary: linkBoundary, wantScope: rootScope, wantWS: "parent-ws"},
		{name: "tau boundary + symlink outside tau within project", boundary: tauBoundary, target: linkConfig, wantScope: rootScope, wantWS: "parent-ws"},
	} {
		got, _, scope, _, err := AssignmentDiscoveryForBoundaryPath(configDir, tc.boundary, tc.target)
		if err != nil || scope != tc.wantScope || got.Descriptor.Workspace != tc.wantWS {
			t.Fatalf("%s: got (%q, %#v, %v), want (%q, %#v, nil)", tc.name, got.Descriptor.Workspace, scope, err, tc.wantWS, tc.wantScope)
		}
	}
}

func assignmentTestDescriptor(workspace, contextName string) Descriptor {
	return Descriptor{
		Schema:    DescriptorSchema,
		Workspace: workspace,
		Cluster: ClusterDescriptor{
			ContextName:     contextName,
			SystemNamespace: "tau-system",
		},
		Access: AccessDescriptor{Method: AccessMethodKubeconfig},
		Authorization: AuthorizationDescriptor{
			Mode: AuthorizationModeClusterWide,
		},
		Requirements: RequirementsDescriptor{MinTauVersion: "0.3.0"},
		Network:      NetworkDescriptor{PrivateCluster: false},
	}
}
