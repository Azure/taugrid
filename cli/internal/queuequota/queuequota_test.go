// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package queuequota

import (
	"reflect"
	"strings"
	"testing"
)

func TestBuildReportsWorkspaceAndTeamQuotaLevels(t *testing.T) {
	report, err := Build(Input{
		Workspace:    "vision",
		Namespace:    "vision-runs",
		LocalQueue:   "jobqueue",
		ClusterQueue: "tau-ws-vision",
		ClusterQueueRaw: []byte(`{
			"metadata":{"name":"tau-ws-vision","labels":{"tau.azure.com/team":"research"}},
			"spec":{
				"cohortName":"tau-team-research",
				"resourceGroups":[{"coveredResources":["nvidia.com/gpu"],"flavors":[{
					"name":"h200","resources":[{
						"name":"nvidia.com/gpu","nominalQuota":"8","borrowingLimit":"4","lendingLimit":"2"
					}]
				}]}]
			},
			"status":{
				"flavorsReservation":[{"name":"h200","resources":[{"name":"nvidia.com/gpu","total":"6"}]}],
				"flavorsUsage":[{"name":"h200","resources":[{"name":"nvidia.com/gpu","total":"5"}]}]
			}
		}`),
		CohortRaw: []byte(`{
			"metadata":{"name":"tau-team-research","labels":{"tau.azure.com/team":"research"}},
			"spec":{"resourceGroups":[{"coveredResources":["nvidia.com/gpu"],"flavors":[{
				"name":"h200","resources":[{"name":"nvidia.com/gpu","nominalQuota":"20"}]
			}]}]}
		}`),
		FlavorsRaw: map[string][]byte{
			"h200": []byte(`{"spec":{"nodeLabels":{"tau.azure.com/gpu-class":"h200-141gb"}}}`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Schema != SchemaVersion || report.Team != "research" || report.Cohort != "tau-team-research" {
		t.Fatalf("hierarchy = %#v", report)
	}
	if len(report.Flavors) != 1 || report.Flavors[0].Resources[0].Nominal != "8" ||
		report.Flavors[0].Resources[0].Reserved != "6" {
		t.Fatalf("workspace quota = %#v", report.Flavors)
	}
	if report.TeamShared == nil || report.TeamShared.Name != "tau-team-research" ||
		report.TeamShared.Flavors[0].Resources[0].Nominal != "20" {
		t.Fatalf("team shared quota = %#v", report.TeamShared)
	}

	table := RenderTable(report)
	for _, want := range []string{
		"Workspace allocation by flavor",
		"Team shared allocation tau-team-research",
		"administrative quota, not physical capacity",
	} {
		if !strings.Contains(table, want) {
			t.Fatalf("table missing %q:\n%s", want, table)
		}
	}
}

func TestBuildLegacyClusterQueueOmitsTeamLevel(t *testing.T) {
	report, err := Build(Input{
		ClusterQueue: "jobqueue",
		ClusterQueueRaw: []byte(`{
			"metadata":{"name":"jobqueue"},
			"spec":{"resourceGroups":[]}
		}`),
		FlavorsRaw: map[string][]byte{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Team != "" || report.Cohort != "" || report.TeamShared != nil {
		t.Fatalf("legacy report gained team hierarchy: %#v", report)
	}
}

func TestRenderTableDeduplicatesOverlappingWorkspaceAndCohortFlavors(t *testing.T) {
	report, err := Build(Input{
		Workspace:    "research",
		Namespace:    "research-runs",
		LocalQueue:   "jobqueue",
		ClusterQueue: "tau-ws-research",
		ClusterQueueRaw: []byte(`{
			"metadata":{"name":"tau-ws-research","labels":{"tau.azure.com/team":"research"}},
			"spec":{
				"cohortName":"tau-team-research",
				"resourceGroups":[
					{"coveredResources":["nvidia.com/gpu"],"flavors":[
						{"name":"nd-h200-v5-tas","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8"}]},
						{"name":"ndm-a100-v4-tas","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8"}]}
					]},
					{"coveredResources":["cpu","memory"],"flavors":[
						{"name":"nd-h200-v5-tas","resources":[{"name":"cpu","nominalQuota":"64"}]},
						{"name":"tau-system","resources":[{"name":"cpu","nominalQuota":"32"}]}
					]}
				]
			}
		}`),
		CohortRaw: []byte(`{
			"metadata":{"name":"tau-team-research","labels":{"tau.azure.com/team":"research"}},
			"spec":{
				"resourceGroups":[
					{"coveredResources":["nvidia.com/gpu"],"flavors":[
						{"name":"nd-h200-v5-tas","resources":[{"name":"nvidia.com/gpu","nominalQuota":"32"}]},
						{"name":"ndm-a100-v4-tas","resources":[{"name":"nvidia.com/gpu","nominalQuota":"16"}]},
						{"name":"nd-b200-v6-tas","resources":[{"name":"nvidia.com/gpu","nominalQuota":"8"}]}
					]},
					{"coveredResources":["cpu"],"flavors":[
						{"name":"tau-system","resources":[{"name":"cpu","nominalQuota":"128"}]}
					]}
				]
			}
		}`),
		FlavorsRaw: map[string][]byte{
			"nd-h200-v5-tas":  []byte(`{"spec":{"nodeLabels":{"tau.azure.com/gpu-class":"h200"}}}`),
			"ndm-a100-v4-tas": []byte(`{"spec":{"nodeLabels":{"tau.azure.com/gpu-class":"a100"}}}`),
			"nd-b200-v6-tas":  []byte(`{"spec":{"nodeLabels":{"tau.azure.com/gpu-class":"b200"}}}`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	gotWorkspaceFlavors := flavorNames(report.Flavors)
	wantWorkspaceFlavors := []string{"nd-h200-v5-tas", "ndm-a100-v4-tas", "tau-system"}
	if !reflect.DeepEqual(gotWorkspaceFlavors, wantWorkspaceFlavors) {
		t.Fatalf("workspace flavors = %v, want %v", gotWorkspaceFlavors, wantWorkspaceFlavors)
	}

	if report.TeamShared == nil {
		t.Fatal("expected TeamShared quota pool")
	}
	gotCohortFlavors := flavorNames(report.TeamShared.Flavors)
	wantCohortFlavors := []string{"nd-b200-v6-tas", "nd-h200-v5-tas", "ndm-a100-v4-tas", "tau-system"}
	if !reflect.DeepEqual(gotCohortFlavors, wantCohortFlavors) {
		t.Fatalf("team shared flavors = %v, want %v", gotCohortFlavors, wantCohortFlavors)
	}

	missingFlavorWarning := `ResourceFlavor "tau-system" was not readable; its node labels and tolerations are unavailable`
	warningCount := 0
	for _, w := range report.Warnings {
		if w == missingFlavorWarning {
			warningCount++
		}
	}
	if warningCount != 1 {
		t.Fatalf("missing flavor warning count = %d, want 1; warnings = %#v", warningCount, report.Warnings)
	}

	table := RenderTable(report)
	placementSection := extractFlavorPlacementSection(t, table)
	gotRendered := renderedPlacementFlavorNames(placementSection)
	wantRendered := []string{"nd-h200-v5-tas", "ndm-a100-v4-tas", "tau-system", "nd-b200-v6-tas"}
	if !reflect.DeepEqual(gotRendered, wantRendered) {
		t.Fatalf("rendered flavor placement = %v, want %v\nsection:\n%s", gotRendered, wantRendered, placementSection)
	}
}

func TestRenderTableDeduplicatesDirectReportFlavorsPreservingOrder(t *testing.T) {
	report := Report{
		Schema:       SchemaVersion,
		ClusterQueue: "tau-ws-research",
		Flavors: []Flavor{
			{Name: "tau-system", FlavorFound: true},
			{Name: "nd-h200-v5-tas", FlavorFound: true},
			{Name: "tau-system", FlavorFound: true},
		},
		TeamShared: &QuotaPool{
			Name: "tau-team-research",
			Flavors: []Flavor{
				{Name: "nd-h200-v5-tas", FlavorFound: true},
				{Name: "ndm-a100-v4-tas", FlavorFound: true},
				{Name: "ndm-a100-v4-tas", FlavorFound: true},
			},
		},
	}

	placementSection := extractFlavorPlacementSection(t, RenderTable(report))
	gotRendered := renderedPlacementFlavorNames(placementSection)
	wantRendered := []string{"tau-system", "nd-h200-v5-tas", "ndm-a100-v4-tas"}
	if !reflect.DeepEqual(gotRendered, wantRendered) {
		t.Fatalf("rendered flavor placement = %v, want %v\nsection:\n%s", gotRendered, wantRendered, placementSection)
	}
}

func flavorNames(flavors []Flavor) []string {
	names := make([]string, 0, len(flavors))
	for _, f := range flavors {
		names = append(names, f.Name)
	}
	return names
}

func extractFlavorPlacementSection(t *testing.T, table string) string {
	t.Helper()
	const header = "\nFlavor placement:\n"
	idx := strings.Index(table, header)
	if idx < 0 {
		t.Fatalf("table missing Flavor placement section:\n%s", table)
	}
	rest := table[idx+len(header):]
	if warnIdx := strings.Index(rest, "\nWarnings:\n"); warnIdx >= 0 {
		return rest[:warnIdx]
	}
	return rest
}

func renderedPlacementFlavorNames(section string) []string {
	var names []string
	for _, line := range strings.Split(section, "\n") {
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    ") {
			names = append(names, strings.TrimPrefix(line, "  "))
		}
	}
	return names
}
