// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expkusto

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Azure/taugrid/core/exptelemetry"
)

func TestWindowSeriesQueryRoundTripsAuthorizedScope(t *testing.T) {
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	const workspace = `workspace'\`
	const project = `project'\`
	legacy := CatalogRunIdentity{
		WorkspaceID: new(""), Project: project, ExperimentID: "exp", RunID: "legacy", RunGroupID: new(""),
	}
	scoped := CatalogRunIdentity{
		WorkspaceID: new(workspace), Project: project, ExperimentID: "exp", RunID: "scoped", RunGroupID: new("group"),
	}
	for _, tt := range []struct {
		name        string
		identities  []CatalogRunIdentity
		workspace   string
		projects    []string
		wantScopes  []string
		errContains string
	}{
		{name: "explicit empty only", identities: []CatalogRunIdentity{legacy}, wantScopes: []string{""}},
		{name: "mixed scopes", identities: []CatalogRunIdentity{scoped, legacy}, wantScopes: []string{"", workspace}},
		{name: "fixed matching scope", identities: []CatalogRunIdentity{scoped}, workspace: workspace, wantScopes: []string{workspace}},
		{name: "workspace outside fixed scope", identities: []CatalogRunIdentity{legacy}, workspace: workspace, errContains: "outside the query scope"},
		{name: "project outside allowlist", identities: []CatalogRunIdentity{scoped}, projects: []string{"other"}, errContains: "outside the query scope"},
		{name: "unspecified workspace", identities: []CatalogRunIdentity{
			{Project: project, ExperimentID: "exp", RunID: "unknown", RunGroupID: new("")},
		}, errContains: "requires a workspace and group"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			query, err := BuildWindowSeriesCatalogQuery(CatalogQueryOptions{
				WorkspaceID: tt.workspace, Projects: tt.projects, Start: start, End: start.Add(time.Hour), RunIdentities: tt.identities,
			})
			if tt.errContains != "" {
				if err == nil || !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("scope error = %v, want %q", err, tt.errContains)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			args, ok := strings.CutPrefix(query, exptelemetry.WindowMetricEventRowsFunction+"(dynamic(")
			if !ok {
				t.Fatalf("window function call not found: %s", query)
			}
			workspaceArg, args, ok := strings.Cut(args, "), dynamic(")
			if !ok {
				t.Fatalf("workspace scope argument not found: %s", query)
			}
			projectArg, args, ok := strings.Cut(args, "), dynamic(")
			if !ok {
				t.Fatalf("project scope argument not found: %s", query)
			}
			var workspaces, projects []string
			if err := json.Unmarshal([]byte(workspaceArg), &workspaces); err != nil || !slices.Equal(workspaces, tt.wantScopes) {
				t.Errorf("workspace argument %q: decoded %q, err=%v, want %q", workspaceArg, workspaces, err, tt.wantScopes)
			}
			if err := json.Unmarshal([]byte(projectArg), &projects); err != nil || !slices.Equal(projects, []string{project}) {
				t.Errorf("project argument %q: decoded %q, err=%v, want [%q]", projectArg, projects, err, project)
			}
			keysArg, _, ok := strings.Cut(args, "), todatetime(")
			var keys [][5]string
			if !ok || json.Unmarshal([]byte(keysArg), &keys) != nil || len(keys) != len(tt.identities) {
				t.Fatalf("invalid selected keys: %s", args)
			}
			for i, key := range keys {
				id := tt.identities[i]
				if want := [5]string{*id.WorkspaceID, id.Project, id.ExperimentID, *id.RunGroupID, id.RunID}; key != want {
					t.Errorf("selected key = %q, want %q", key, want)
				}
			}
		})
	}
}

func TestBuildSeriesCatalogQueryUsesStableFunctionAndFilters(t *testing.T) {
	query, err := BuildSeriesCatalogQuery(CatalogQueryOptions{
		WorkspaceID: "workspace-a",
		Projects:    []string{"project-a", "project-b"},
		Target:      "experiment-a",
		TargetType:  "experiment",
		MetricNames: []string{"train/loss"},
		Since:       "30d",
		Limit:       50,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		exptelemetry.SeriesCatalogRowsFunction + "()",
		"latest_activity_at > ago(30d)",
		"workspace_id == 'workspace-a'",
		"['project'] in ('project-a', 'project-b')",
		"experiment_id == 'experiment-a'",
		"metric_name in ('train/loss')",
		"| top 51 by latest_activity_at desc",
		"join kind=inner top_experiments",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("query missing %q:\n%s", want, query)
		}
	}
	if strings.Contains(query, exptelemetry.RemoteWriteTable) {
		t.Fatalf("catalog query must not scan raw %s:\n%s", exptelemetry.RemoteWriteTable, query)
	}
	assertCatalogProjectColumnEscaped(t, query)
}

func TestBuildSeriesCatalogQueryScopesSelectedRunIdentitiesBeforeLimit(t *testing.T) {
	query, err := BuildSeriesCatalogQuery(CatalogQueryOptions{
		RunIdentities: []CatalogRunIdentity{
			{Project: "project-a", ExperimentID: "experiment-old", RunID: "shared"},
			{Project: "project-b", ExperimentID: "experiment-new", RunID: "shared"},
		},
		Limit: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	identityFilter := strings.Index(query, "| where (['project'] == 'project-a' and experiment_id == 'experiment-old' and run_id == 'shared')")
	top := strings.Index(query, "| top 1001 by latest_activity_at desc")
	if identityFilter < 0 || top < 0 || identityFilter > top {
		t.Fatalf("selected run identities must be filtered before the experiment limit:\n%s", query)
	}
	if !strings.Contains(query, "(['project'] == 'project-b' and experiment_id == 'experiment-new' and run_id == 'shared')") {
		t.Fatalf("query omitted selected identity:\n%s", query)
	}
}

func TestRetainedSeriesQueryIncludesExactSuccessEvidence(t *testing.T) {
	opts := CatalogQueryOptions{
		WorkspaceID: "workspace-a",
		Projects:    []string{"project-a"},
		ExactRun:    true,
		RunIdentities: []CatalogRunIdentity{{
			Project: "project-a", ExperimentID: "experiment-a", RunID: "run-a", RunGroupID: new("group-a"),
		}},
	}
	query, err := BuildRetainedSeriesCatalogQuery(opts, opts.RunIdentities)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		exptelemetry.MetricEventRowsFunction + "()",
		exptelemetry.SeriesCatalogRowsFunction + "()",
		"workspace_id == 'workspace-a'",
		`["workspace-a","project-a","experiment-a","group-a","run-a"]`,
		"sample_count=count()",
		"finite_count=countif(isfinite(value))",
		"retained_max_value=maxif(value, isfinite(value))",
		"retained_max_step=max(step)",
		"join kind=leftouter retained_metrics",
		"latest_value=iff(isfinite(latest_value), latest_value, real(null))",
	} {
		if !strings.Contains(query, want) {
			t.Errorf("query missing %q:\n%s", want, query)
		}
	}
	if strings.Contains(query, "ago(") {
		t.Fatalf("retained evidence has an implicit lookback: %s", query)
	}
	success := opts.RunIdentities
	outside := []CatalogRunIdentity{{
		Project: "project-a", ExperimentID: "experiment-a", RunID: "other", RunGroupID: new("group-a"),
	}}
	if _, err := BuildRetainedSeriesCatalogQuery(opts, outside); err == nil {
		t.Fatal("expected an error for success evidence outside the selected runs")
	}
	opts.RunIdentities = nil
	if _, err := BuildRetainedSeriesCatalogQuery(opts, success); err == nil {
		t.Fatal("expected an error for an unscoped retained read")
	}
}

func TestRetainedSeriesQueryScopesEncodedIdentities(t *testing.T) {
	const workspace = `workspace'\`
	const project = `project'\`
	ids := []CatalogRunIdentity{{
		WorkspaceID: new(workspace), Project: project, ExperimentID: `experiment'\`,
		RunGroupID: new(""), RunID: `run'\`,
	}}
	query, err := BuildRetainedSeriesCatalogQuery(CatalogQueryOptions{
		WorkspaceID: workspace, Projects: []string{project}, ExactRun: true, RunIdentities: ids,
	}, ids)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _, ok := strings.Cut(strings.TrimPrefix(query, "let retained_keys=print keys=dynamic("), ") | mv-expand keys")
	var got [][5]string
	if !ok || json.Unmarshal([]byte(encoded), &got) != nil ||
		!slices.Equal(got, [][5]string{{workspace, project, ids[0].ExperimentID, "", ids[0].RunID}}) {
		t.Fatalf("retained identity did not round-trip: %s", query)
	}
	ids[0].WorkspaceID = new("other")
	if _, err := BuildRetainedSeriesCatalogQuery(CatalogQueryOptions{
		WorkspaceID: workspace, Projects: []string{project}, ExactRun: true, RunIdentities: ids,
	}, ids); err == nil {
		t.Fatal("expected an error for an identity outside the authorized workspace")
	}
}

func TestRetainedSeriesQueryPreservesNonSuccessCatalogEvidence(t *testing.T) {
	identities := []CatalogRunIdentity{
		{Project: "project-a", ExperimentID: "experiment-a", RunID: "failed", RunGroupID: new("group-a")},
		{Project: "project-a", ExperimentID: "experiment-a", RunID: "succeeded", RunGroupID: new("group-a")},
	}
	query, err := BuildRetainedSeriesCatalogQuery(CatalogQueryOptions{
		WorkspaceID: "workspace-a", ExactRun: true, RunIdentities: identities,
	}, identities[1:])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`let retained_success_keys=print keys=dynamic([["workspace-a","project-a","experiment-a","group-a","succeeded"]])`,
		"retained_success=tostring(pack_array(workspace_id, ['project'], experiment_id, run_group_id, run_id)) in (retained_success_keys)",
		"max_step=iff(retained_success, retained_max_step, max_step)",
		"sample_count=iff(retained_success, coalesce(sample_count, 0), long(null))",
		"finite_count=iff(retained_success, coalesce(finite_count, 0), long(null))",
	} {
		if !strings.Contains(query, want) {
			t.Errorf("query missing %q:\n%s", want, query)
		}
	}
}

func TestBuildCatalogQueryRendersAbsoluteSinceAsDatetime(t *testing.T) {
	query, err := BuildExperimentCatalogQuery(CatalogQueryOptions{
		Since: "2026-09-01T00:00:00.1234-07:00",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(query, "latest_activity_at > todatetime('2026-09-01T07:00:00.1234Z')") ||
		strings.Contains(query, "ago('2026-09-01") {
		t.Fatalf("absolute since was not rendered as a datetime:\n%s", query)
	}
}

func TestBuildCatalogQueryRejectsMalformedSince(t *testing.T) {
	if _, err := BuildRunCatalogQuery(CatalogQueryOptions{Since: "last Tuesday"}); err == nil ||
		!strings.Contains(err.Error(), "--since") {
		t.Fatalf("malformed since error = %v", err)
	}
}

func TestBuildRunCatalogQueryIncludesLifecycleContract(t *testing.T) {
	query, err := BuildRunCatalogQuery(CatalogQueryOptions{
		WorkspaceID: "workspace-a",
		RunGroupID:  "group-a",
		RunIDs:      []string{"run-a"},
		MetricNames: []string{"train/loss"},
		Limit:       5000,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		exptelemetry.RunCatalogRowsFunction + "()",
		exptelemetry.SeriesCatalogRowsFunction + "()",
		"metric_name in ('train/loss')",
		"join kind=inner matching_catalog_runs",
		"run_group_id == 'group-a'",
		"run_id in ('run-a')",
		"has_metrics",
		"has_lifecycle",
		"metric_series_count",
		"| take 1000",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("query missing %q:\n%s", want, query)
		}
	}
	if strings.Contains(query, exptelemetry.RemoteWriteTable) {
		t.Fatalf("catalog query must not scan raw %s:\n%s", exptelemetry.RemoteWriteTable, query)
	}
	assertCatalogProjectColumnEscaped(t, query)
}

func TestBuildRunCatalogQueryAppliesCursorBeforeBoundedTake(t *testing.T) {
	query, err := BuildRunCatalogQuery(CatalogQueryOptions{
		AfterAt:      "2026-09-18T18:10:00Z",
		AfterProject: "project-a",
		AfterRunID:   "run-1000",
		Limit:        1000,
	})
	if err != nil {
		t.Fatal(err)
	}

	cursor := strings.Index(query, "| where cursor_sort_at <")
	take := strings.Index(query, "| take 1000")
	if cursor < 0 || take < 0 || cursor > take {
		t.Fatalf("cursor filter must precede bounded take:\n%s", query)
	}
	for _, want := range []string{
		"cursor_sort_at=coalesce(created_time, submit_time, first_activity_at, latest_activity_at)",
		"strcmp(['project'], 'project-a') > 0",
		"strcmp(run_id, 'run-1000') > 0",
		"order by cursor_sort_at desc, ['project'] asc, run_id asc",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("query missing %q:\n%s", want, query)
		}
	}
}

func TestBuildCatalogQueriesApplyCustomRangeBeforeBoundedResults(t *testing.T) {
	start := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	runQuery, err := BuildRunCatalogQuery(CatalogQueryOptions{
		Start: start, End: end, Limit: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	rangeFilter := strings.Index(runQuery, "created_time >= todatetime('2026-03-01T00:00:00Z')")
	take := strings.Index(runQuery, "| take 1000")
	if rangeFilter < 0 || take < 0 || rangeFilter > take {
		t.Fatalf("run membership must be filtered before bounded paging:\n%s", runQuery)
	}
	for _, field := range []string{"submit_time", "pod_start_time", "completion_time", "terminal_at", "first_activity_at", "latest_activity_at"} {
		if !strings.Contains(runQuery, field+" >= todatetime('2026-03-01T00:00:00Z')") {
			t.Errorf("run range membership omitted %s:\n%s", field, runQuery)
		}
	}
	if strings.Contains(runQuery, "ago(7d)") {
		t.Fatalf("custom range must not be narrowed by the default lookback:\n%s", runQuery)
	}

	seriesQuery, err := BuildSeriesCatalogQuery(CatalogQueryOptions{Start: start, End: end})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seriesQuery, "first_activity_at < todatetime('2026-03-02T00:00:00Z')") ||
		!strings.Contains(seriesQuery, "latest_activity_at >= todatetime('2026-03-01T00:00:00Z')") {
		t.Fatalf("series query must select identities with activity overlapping the range:\n%s", seriesQuery)
	}
}

func TestBuildCatalogQueriesRequireGroupedActivityOverlap(t *testing.T) {
	start := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	overlap := "(first_activity_at < todatetime('2026-03-02T00:00:00Z') and latest_activity_at >= todatetime('2026-03-01T00:00:00Z'))"
	for name, build := range map[string]func(CatalogQueryOptions) (string, error){
		"runs": BuildRunCatalogQuery, "experiments": BuildExperimentCatalogQuery, "series": BuildSeriesCatalogQuery,
	} {
		t.Run(name, func(t *testing.T) {
			query, err := build(CatalogQueryOptions{Start: start, End: end})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(query, overlap) {
				t.Fatalf("activity spanning the interval must satisfy the grouped overlap predicate:\n%s", query)
			}
			for _, boundary := range []string{"| take ", "| top "} {
				if position := strings.Index(query, boundary); position >= 0 && strings.Index(query, overlap) > position {
					t.Fatalf("overlap must precede bounded selection:\n%s", query)
				}
			}
		})
	}
}

func TestBuildExperimentCatalogQueryPagesGroupedExperiments(t *testing.T) {
	query, err := BuildExperimentCatalogQuery(CatalogQueryOptions{
		AfterAt:           "2026-09-18T18:10:00Z",
		AfterProject:      "project-a",
		AfterExperimentID: "experiment-1000",
		Limit:             1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"summarize experiment_cursor_at=max(latest_activity_at) by workspace_id, ['project'], experiment_id",
		"strcmp(['project'], 'project-a') > 0",
		"strcmp(experiment_id, 'experiment-1000') > 0",
		"| take 1000;",
		"join kind=inner page_experiments",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("query missing %q:\n%s", want, query)
		}
	}
}

func TestBuildCatalogQueryRejectsInvalidOptions(t *testing.T) {
	if _, err := BuildSeriesCatalogQuery(CatalogQueryOptions{TargetType: "invalid"}); err == nil {
		t.Fatal("expected invalid target type error")
	}
	if _, err := BuildRunCatalogQuery(CatalogQueryOptions{Limit: -1}); err == nil {
		t.Fatal("expected negative limit error")
	}
	if _, err := BuildRunCatalogQuery(CatalogQueryOptions{
		Start: time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC),
		Since: "1d",
	}); err == nil {
		t.Fatal("expected range/since conflict error")
	}
	if _, err := BuildRunCatalogQuery(CatalogQueryOptions{
		Start: time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC),
	}); err == nil {
		t.Fatal("expected incomplete range error")
	}
	if _, err := BuildRunCatalogQuery(CatalogQueryOptions{
		AfterAt: "not-a-time", AfterProject: "project-a", AfterRunID: "run-a",
	}); err == nil {
		t.Fatal("expected invalid cursor timestamp error")
	}
}

func assertCatalogProjectColumnEscaped(t *testing.T, query string) {
	t.Helper()
	for _, invalid := range []string{
		"['project']=project",
		" by workspace_id, project,",
		" on workspace_id, project,",
		" on workspace_id, cluster, project,",
		" project in (",
		", project asc",
		", project,",
	} {
		if strings.Contains(query, invalid) {
			t.Fatalf("catalog query contains unescaped reserved project identifier %q:\n%s", invalid, query)
		}
	}
}

func TestExactRunCatalogReadsOmitOnlyTheImplicitLookback(t *testing.T) {
	identity := []CatalogRunIdentity{{Project: "project-a", ExperimentID: "experiment-a", RunID: "needle"}}
	runQuery, err := BuildRunCatalogQuery(CatalogQueryOptions{
		WorkspaceID: "workspace-a", Projects: []string{"project-a"}, RunIDs: []string{"needle"}, ExactRun: true, Limit: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	seriesQuery, err := BuildSeriesCatalogQuery(CatalogQueryOptions{
		WorkspaceID: "workspace-a", Projects: []string{"project-a"}, RunIDs: []string{"needle"},
		RunIdentities: identity, ExactRun: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, query := range map[string]string{"run": runQuery, "series": seriesQuery} {
		if strings.Contains(query, "ago(") || strings.Contains(query, "latest_activity_at >") ||
			strings.Contains(query, "todatetime(") && strings.Contains(query, "latest_activity_at >=") {
			t.Fatalf("%s exact read kept a time predicate:\n%s", name, query)
		}
		for _, want := range []string{"workspace_id == 'workspace-a'", "run_id in ('needle')"} {
			if !strings.Contains(query, want) {
				t.Fatalf("%s exact read missing %q:\n%s", name, want, query)
			}
		}
	}
	if !strings.Contains(seriesQuery, "experiment_id == 'experiment-a'") {
		t.Fatalf("series exact read lost its resolved identity:\n%s", seriesQuery)
	}

	broad, err := BuildRunCatalogQuery(CatalogQueryOptions{WorkspaceID: "workspace-a", RunIDs: []string{"needle"}})
	if err != nil || !strings.Contains(broad, "latest_activity_at > ago(7d)") {
		t.Fatalf("non-exact read lost its default lookback (err=%v):\n%s", err, broad)
	}

	start := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	for name, opts := range map[string]CatalogQueryOptions{
		"missing run": {ExactRun: true},
		"blank run":   {ExactRun: true, RunIDs: []string{" "}},
		"since":       {ExactRun: true, RunIDs: []string{"needle"}, Since: "30d"},
		"absolute":    {ExactRun: true, RunIDs: []string{"needle"}, Start: start, End: start.Add(time.Hour)},
	} {
		if _, err := BuildRunCatalogQuery(opts); err == nil {
			t.Fatalf("%s: exact run catalog query was accepted", name)
		}
		if _, err := BuildSeriesCatalogQuery(opts); err == nil {
			t.Fatalf("%s: exact series catalog query was accepted", name)
		}
	}
}
