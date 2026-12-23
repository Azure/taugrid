// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	profile "github.com/Azure/taugrid/core/resourceprofile"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/yaml"
)

func TestClusterProfilesExportCommand(t *testing.T) {
	client := readyClusterProfileClient(t, 9, false)
	original := newClusterProfileClient
	newClusterProfileClient = func(kubeContext string) (dynamic.Interface, error) {
		if kubeContext != "aks-dev" {
			t.Fatalf("context = %q, want aks-dev", kubeContext)
		}
		return client, nil
	}
	t.Cleanup(func() { newClusterProfileClient = original })

	out, err := runCluster(t, "profiles", "export", "--context", "aks-dev")
	if err != nil {
		t.Fatalf("profiles export error = %v", err)
	}
	var snapshot profile.ProfileSetSnapshot
	if err := yaml.Unmarshal([]byte(out), &snapshot); err != nil {
		t.Fatalf("decode export:\n%s\nerror: %v", out, err)
	}
	if snapshot.Kind != profile.ProfileSnapshotKind || snapshot.TauClusterGeneration != 9 ||
		len(snapshot.Profiles) != 1 || snapshot.Profiles[0].Name != "research-1gpu" {
		t.Fatalf("exported snapshot = %#v", snapshot)
	}
	decoded, err := profile.DecodeProfileSetSnapshot([]byte(out))
	if err != nil {
		t.Fatalf("export is not a valid shared snapshot: %v", err)
	}
	if decoded.ProfileSetHash != snapshot.ProfileSetHash {
		t.Fatalf("decoded hash = %q, exported %q", decoded.ProfileSetHash, snapshot.ProfileSetHash)
	}
}

func TestClusterProfilesExportIsDeterministic(t *testing.T) {
	client := readyClusterProfileClient(t, 9, false)
	var first, second bytes.Buffer
	if err := exportClusterProfiles(context.Background(), client, &first, ""); err != nil {
		t.Fatal(err)
	}
	if err := exportClusterProfiles(context.Background(), client, &second, ""); err != nil {
		t.Fatal(err)
	}
	if first.String() != second.String() {
		t.Fatalf("exports differ:\nfirst:\n%s\nsecond:\n%s", first.String(), second.String())
	}
}

func TestClusterProfilesExportWritesExplicitOutputPath(t *testing.T) {
	client := readyClusterProfileClient(t, 9, false)
	path := filepath.Join(t.TempDir(), "profiles.yaml")
	var out bytes.Buffer
	if err := exportClusterProfiles(context.Background(), client, &out, path); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("explicit output path also wrote stdout:\n%s", out.String())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := profile.DecodeProfileSetSnapshot(data); err != nil {
		t.Fatalf("output path does not contain a valid snapshot: %v", err)
	}
}

func TestClusterProfilesExportWritesNoPartialOutputOnError(t *testing.T) {
	client := readyClusterProfileClient(t, 9, true)
	var out bytes.Buffer
	err := exportClusterProfiles(context.Background(), client, &out, "")
	if err == nil || !strings.Contains(err.Error(), "workload profiles are stale") {
		t.Fatalf("export error = %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("partial output on error:\n%s", out.String())
	}
}

func TestClusterProfilesHelpDocumentsExport(t *testing.T) {
	out, err := runCluster(t, "profiles", "export", "--help")
	if err != nil {
		t.Fatalf("profiles export help error = %v", err)
	}
	for _, want := range []string{"TauWorkloadProfileSnapshot", "--output", "--context", "ready TauCluster status"} {
		if !strings.Contains(out, want) {
			t.Fatalf("help missing %q:\n%s", want, out)
		}
	}
}

func TestClusterProfilesHelpDocumentsList(t *testing.T) {
	groupOut, err := runCluster(t, "profiles", "--help")
	if err != nil {
		t.Fatalf("profiles help error = %v", err)
	}
	for _, want := range []string{"tau cluster profiles list", "tau cluster profiles export", "list"} {
		if !strings.Contains(groupOut, want) {
			t.Fatalf("profiles help missing %q:\n%s", want, groupOut)
		}
	}

	listOut, err := runCluster(t, "profiles", "list", "--help")
	if err != nil {
		t.Fatalf("profiles list help error = %v", err)
	}
	for _, want := range []string{"--output", "--context", "--team", "--lane"} {
		if !strings.Contains(listOut, want) {
			t.Fatalf("profiles list help missing %q:\n%s", want, listOut)
		}
	}
}

func TestClusterProfilesListTableOutput(t *testing.T) {
	profiles := sampleClusterProfilesForListTest(9)
	client := readyClusterProfileClientForProfiles(t, 9, false, profiles...)
	original := newClusterProfileClient
	newClusterProfileClient = func(kubeContext string) (dynamic.Interface, error) {
		if kubeContext != "aks-dev" {
			t.Fatalf("context = %q, want aks-dev", kubeContext)
		}
		return client, nil
	}
	t.Cleanup(func() { newClusterProfileClient = original })

	out, err := runCluster(t, "profiles", "list", "--context", "aks-dev")
	if err != nil {
		t.Fatalf("profiles list error = %v", err)
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 4 {
		t.Fatalf("line count = %d, want 4:\n%s", len(lines), out)
	}
	headerFields := strings.Fields(lines[0])
	wantHeader := []string{"NAME", "GPUS", "LANES", "TEAMS", "FLAVORS", "DESCRIPTION"}
	if strings.Join(headerFields, ",") != strings.Join(wantHeader, ",") {
		t.Fatalf("header = %v, want %v", headerFields, wantHeader)
	}
	wantRows := []struct {
		name        string
		gpus        string
		lanes       string
		teams       string
		flavors     string
		description string
	}{
		{
			name:        "alpha-cpu",
			gpus:        "0",
			lanes:       "eval",
			teams:       "*",
			flavors:     "-",
			description: "-",
		},
		{
			name:        "research-1gpu",
			gpus:        "1",
			lanes:       "eval,training",
			teams:       "research",
			flavors:     "a100",
			description: "Single A100 training",
		},
		{
			name:        "zeta-2node",
			gpus:        "16 (2x8)",
			lanes:       "*",
			teams:       "platform,research",
			flavors:     "h100,h200",
			description: "Two-node H100 cluster",
		},
	}
	for i, want := range wantRows {
		row := lines[i+1]
		if !strings.HasPrefix(row, want.name+" ") {
			t.Fatalf("row %d = %q, want prefix %q", i+1, row, want.name)
		}
		for _, cell := range []string{want.gpus, want.lanes, want.teams, want.flavors, want.description} {
			if !strings.Contains(row, cell) {
				t.Fatalf("row %d = %q, missing %q", i+1, row, cell)
			}
		}
	}
}

func TestClusterProfilesListJSONOutput(t *testing.T) {
	profiles := sampleClusterProfilesForListTest(9)
	client := readyClusterProfileClientForProfiles(t, 9, false, profiles...)
	original := newClusterProfileClient
	newClusterProfileClient = func(string) (dynamic.Interface, error) {
		return client, nil
	}
	t.Cleanup(func() { newClusterProfileClient = original })

	out, err := runCluster(t, "profiles", "list", "-o", "json")
	if err != nil {
		t.Fatalf("profiles list -o json error = %v", err)
	}
	var got []profile.ResolvedWorkloadProfile
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode json output:\n%s\nerror: %v", out, err)
	}
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	wantNames := []string{"alpha-cpu", "research-1gpu", "zeta-2node"}
	for i, want := range wantNames {
		if got[i].Name != want {
			t.Fatalf("profile[%d].Name = %q, want %q", i, got[i].Name, want)
		}
	}
	if got[2].GPUsPerWorker != 8 || got[2].WorkerCount != 2 {
		t.Fatalf("zeta-2node shape = %dx%d, want 2x8", got[2].WorkerCount, got[2].GPUsPerWorker)
	}
	if strings.Join(got[2].ResourceFlavors, ",") != "h100,h200" {
		t.Fatalf("zeta-2node flavors = %v", got[2].ResourceFlavors)
	}
}

func TestClusterProfilesListFiltersByTeamAndLane(t *testing.T) {
	profiles := sampleClusterProfilesForListTest(9)
	client := readyClusterProfileClientForProfiles(t, 9, false, profiles...)

	t.Run("team filter matches explicit and global teams case-insensitively", func(t *testing.T) {
		var out bytes.Buffer
		err := listClusterProfiles(context.Background(), client, &out, clusterProfilesListOptions{
			output: "json",
			team:   "Platform",
		})
		if err != nil {
			t.Fatal(err)
		}
		var got []profile.ResolvedWorkloadProfile
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Name != "alpha-cpu" || got[1].Name != "zeta-2node" {
			t.Fatalf("filtered profiles = %#v", got)
		}
	})

	t.Run("lane filter matches explicit and global lanes", func(t *testing.T) {
		var out bytes.Buffer
		err := listClusterProfiles(context.Background(), client, &out, clusterProfilesListOptions{
			output: "json",
			lane:   "TRAINING",
		})
		if err != nil {
			t.Fatal(err)
		}
		var got []profile.ResolvedWorkloadProfile
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Name != "research-1gpu" || got[1].Name != "zeta-2node" {
			t.Fatalf("filtered profiles = %#v", got)
		}
	})

	t.Run("combined team and lane filters", func(t *testing.T) {
		var out bytes.Buffer
		err := listClusterProfiles(context.Background(), client, &out, clusterProfilesListOptions{
			output: "json",
			team:   "platform",
			lane:   "training",
		})
		if err != nil {
			t.Fatal(err)
		}
		var got []profile.ResolvedWorkloadProfile
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Name != "zeta-2node" {
			t.Fatalf("filtered profiles = %#v", got)
		}
	})
}

func TestClusterProfilesListSkipsUnreadyProfiles(t *testing.T) {
	ready := testListWorkloadProfile("ready-1gpu", 1, 1, []string{"research"}, []string{"training"}, []string{"a100"}, "Ready profile", 9, metav1.ConditionTrue)
	unready := testListWorkloadProfile("broken-8gpu", 8, 1, []string{"research"}, []string{"training"}, []string{"h100"}, "Unready profile", 9, metav1.ConditionFalse)
	client := clusterProfileClientWithConditions(t, 9, ready, unready)

	var tableOut bytes.Buffer
	if err := listClusterProfiles(context.Background(), client, &tableOut, clusterProfilesListOptions{output: "table"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tableOut.String(), "ready-1gpu") || strings.Contains(tableOut.String(), "broken-8gpu") {
		t.Fatalf("unexpected table output:\n%s", tableOut.String())
	}

	var jsonOut bytes.Buffer
	if err := listClusterProfiles(context.Background(), client, &jsonOut, clusterProfilesListOptions{output: "json"}); err != nil {
		t.Fatal(err)
	}
	var got []profile.ResolvedWorkloadProfile
	if err := json.Unmarshal(jsonOut.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "ready-1gpu" {
		t.Fatalf("json profiles = %#v", got)
	}
}

func TestClusterProfilesListEmptyResults(t *testing.T) {
	t.Run("no profiles published", func(t *testing.T) {
		client := clusterProfileClientWithConditions(t, 9)

		var tableOut bytes.Buffer
		if err := listClusterProfiles(context.Background(), client, &tableOut, clusterProfilesListOptions{output: "table"}); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(tableOut.String()); got != "No ready workload profiles found." {
			t.Fatalf("empty table output = %q", got)
		}

		var jsonOut bytes.Buffer
		if err := listClusterProfiles(context.Background(), client, &jsonOut, clusterProfilesListOptions{output: "json"}); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(jsonOut.String()); got != "[]" {
			t.Fatalf("empty json output = %q, want []", got)
		}
	})

	t.Run("no profiles match filters", func(t *testing.T) {
		onlyResearch := testListWorkloadProfile("research-1gpu", 1, 1, []string{"research"}, []string{"training"}, []string{"a100"}, "", 9, metav1.ConditionTrue)
		client := clusterProfileClientWithConditions(t, 9, onlyResearch)

		var tableOut bytes.Buffer
		err := listClusterProfiles(context.Background(), client, &tableOut, clusterProfilesListOptions{
			output: "table",
			team:   "other",
			lane:   "eval",
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(tableOut.String()); got != `No ready workload profiles match team="other", lane="eval".` {
			t.Fatalf("filtered empty table output = %q", got)
		}

		var jsonOut bytes.Buffer
		err = listClusterProfiles(context.Background(), client, &jsonOut, clusterProfilesListOptions{
			output: "json",
			team:   "other",
			lane:   "eval",
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(jsonOut.String()); got != "[]" {
			t.Fatalf("filtered empty json output = %q, want []", got)
		}
	})
}

func TestClusterProfilesListRejectsInvalidOutput(t *testing.T) {
	called := false
	original := newClusterProfileClient
	newClusterProfileClient = func(string) (dynamic.Interface, error) {
		called = true
		return nil, nil
	}
	t.Cleanup(func() { newClusterProfileClient = original })

	_, err := runCluster(t, "profiles", "list", "-o", "yaml")
	if err == nil || !strings.Contains(err.Error(), "--output must be one of: table, json") {
		t.Fatalf("error = %v, want invalid output error", err)
	}
	if called {
		t.Fatal("client constructor was called despite invalid --output")
	}
}

func TestClusterProfilesListWritesNoPartialOutputOnError(t *testing.T) {
	client := readyClusterProfileClient(t, 9, true)
	var out bytes.Buffer
	err := listClusterProfiles(context.Background(), client, &out, clusterProfilesListOptions{output: "table"})
	if err == nil || !strings.Contains(err.Error(), "workload profiles are stale") {
		t.Fatalf("list error = %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("partial output on error:\n%s", out.String())
	}
}

func sampleClusterProfilesForListTest(generation int64) []profile.ResolvedWorkloadProfile {
	return []profile.ResolvedWorkloadProfile{
		testListWorkloadProfile(
			"zeta-2node",
			8,
			2,
			[]string{"research", "platform"},
			nil,
			[]string{"h200", "h100"},
			"Two-node\n  H100\tcluster",
			generation,
			metav1.ConditionTrue,
		),
		testListWorkloadProfile(
			"research-1gpu",
			1,
			1,
			[]string{"research"},
			[]string{"training", "eval"},
			[]string{"a100"},
			"Single A100 training",
			generation,
			metav1.ConditionTrue,
		),
		testListWorkloadProfile(
			"alpha-cpu",
			0,
			1,
			nil,
			[]string{"eval"},
			nil,
			"",
			generation,
			metav1.ConditionTrue,
		),
	}
}

func testListWorkloadProfile(
	name string,
	gpusPerWorker, workerCount int32,
	teams, lanes, flavors []string,
	description string,
	generation int64,
	readyStatus metav1.ConditionStatus,
) profile.ResolvedWorkloadProfile {
	placement := profile.PlacementUnconstrained
	if workerCount > 1 {
		placement = profile.PlacementSameNetworkDomain
	}
	return profile.ResolvedWorkloadProfile{
		WorkloadProfile: profile.WorkloadProfile{
			Name:        name,
			Description: description,
			Applicability: profile.ProfileApplicability{
				Teams:      teams,
				Lanes:      lanes,
				Namespaces: []string{"alpha"},
			},
			GPUsPerWorker:     gpusPerWorker,
			WorkerCount:       workerCount,
			Mode:              profile.ModeFixed,
			Placement:         placement,
			DefaultLocalQueue: "jobqueue",
			ExecutionTarget:   profile.ExecutionTargetSingleCluster,
			Priorities: profile.ProfilePriorities{
				WorkloadPriorityClassName: "tau-default",
				PodPriorityClassName:      "tau-default",
			},
		},
		LocalQueues: []profile.ResolvedLocalQueue{{
			Namespace: "alpha", Name: "jobqueue", ClusterQueue: "gpu-cq",
		}},
		ClusterQueues:           []string{"gpu-cq"},
		ResourceFlavors:         flavors,
		Topologies:              []string{"default"},
		WorkloadPriorityClasses: []string{"tau-default"},
		PodPriorityClasses:      []string{"tau-default"},
		Conditions: []metav1.Condition{{
			Type:               profile.ConditionReady,
			Status:             readyStatus,
			ObservedGeneration: generation,
			Reason:             "Ready",
			Message:            "status",
		}},
	}
}

func clusterProfileClientWithConditions(
	t *testing.T,
	generation int64,
	profiles ...profile.ResolvedWorkloadProfile,
) dynamic.Interface {
	t.Helper()
	hash, err := profile.ProfileSetHash(profiles)
	if err != nil {
		t.Fatal(err)
	}
	readyCount := int32(0)
	for _, p := range profiles {
		if profile.ValidateReady(p, generation) == nil {
			readyCount++
		}
	}
	status, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&profile.ProfileSetStatus{
		ObservedGeneration: generation,
		Observed:           int32(len(profiles)),
		Ready:              readyCount,
		ProfileSetHash:     hash,
		Profiles:           profiles,
	})
	if err != nil {
		t.Fatal(err)
	}
	aggregateStatus := metav1.ConditionTrue
	if readyCount != int32(len(profiles)) {
		aggregateStatus = metav1.ConditionFalse
	}
	conditions, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&struct {
		Conditions []metav1.Condition `json:"conditions"`
	}{Conditions: []metav1.Condition{{
		Type:               profile.ConditionWorkloadProfilesReady,
		Status:             aggregateStatus,
		ObservedGeneration: generation,
		Reason:             "WorkloadProfilesReady",
		Message:            "status",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	cluster := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "tau.azure.com/v1alpha1",
		"kind":       "TauCluster",
		"metadata": map[string]any{
			"name":       profile.TauClusterName,
			"generation": generation,
		},
		"status": map[string]any{
			"workloadProfiles": status,
			"conditions":       conditions["conditions"],
		},
	}}
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	if _, err := client.Resource(profile.TauClusterGVR).Create(
		context.Background(),
		cluster,
		metav1.CreateOptions{},
	); err != nil {
		t.Fatal(err)
	}
	return client
}

func readyClusterProfileClient(t *testing.T, generation int64, stale bool) dynamic.Interface {
	t.Helper()
	resolved := profile.ResolvedWorkloadProfile{
		WorkloadProfile: profile.WorkloadProfile{
			Name: "research-1gpu",
			Applicability: profile.ProfileApplicability{
				Teams: []string{"research"}, Lanes: []string{"training"}, Namespaces: []string{"alpha"},
			},
			GPUsPerWorker:     1,
			WorkerCount:       1,
			Mode:              profile.ModeFixed,
			Placement:         profile.PlacementUnconstrained,
			DefaultLocalQueue: "jobqueue",
			ExecutionTarget:   profile.ExecutionTargetSingleCluster,
			Priorities: profile.ProfilePriorities{
				WorkloadPriorityClassName: "tau-default",
				PodPriorityClassName:      "tau-default",
			},
		},
		LocalQueues: []profile.ResolvedLocalQueue{{
			Namespace: "alpha", Name: "jobqueue", ClusterQueue: "gpu-cq",
		}},
		ClusterQueues:           []string{"gpu-cq"},
		ResourceFlavors:         []string{"a100"},
		Topologies:              []string{"default"},
		WorkloadPriorityClasses: []string{"tau-default"},
		PodPriorityClasses:      []string{"tau-default"},
		Conditions: []metav1.Condition{{
			Type:               profile.ConditionReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: generation,
			Reason:             "Ready",
			Message:            "ready",
		}},
	}
	return readyClusterProfileClientForProfiles(t, generation, stale, resolved)
}
