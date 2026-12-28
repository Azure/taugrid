// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expcockpit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Azure/taugrid/core/expkusto"
	"github.com/Azure/taugrid/portal/internal/expstore"
)

var (
	evidenceStart = time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	evidenceEnd   = evidenceStart.Add(time.Hour)
	evidenceNow   = time.Date(2026, 9, 16, 11, 35, 0, 0, time.UTC)
)

func evidenceSample(workspace, project, experiment, run, at string, value float64) KustoMetricRow {
	return KustoMetricRow{
		WorkspaceID: workspace, Project: project, ExperimentID: experiment, RunGroupID: "group", RunID: run,
		MetricName: "loss", Step: int64(len(at)), WallTime: at, Value: value,
	}
}

// evidenceMarker encodes the marker value as the exporter does: 1 succeeded,
// -1 failed, 0 nonterminal.
func evidenceMarker(workspace, project, experiment, run, at, state string) KustoMetricRow {
	value := map[string]float64{"succeeded": 1, "failed": -1}[state]
	return KustoMetricRow{
		WorkspaceID: workspace, Project: project, ExperimentID: experiment, RunGroupID: "group", RunID: run,
		MetricName: expkusto.RunStatusMetricName, WallTime: at, Value: value,
		Tags: `{"tau.status.state":"` + state + `"}`,
	}
}

// evidenceRows covers a [10:00,11:00) range evaluated at 11:35.
func evidenceRows() []KustoMetricRow {
	return []KustoMetricRow{
		// In range at 10:30, succeeded at 11:05, and a later sample whose value must not leak.
		evidenceSample("workspace-a", "project-a", "experiment-a", "finished", "2026-09-16T10:30:00Z", 0.5),
		evidenceMarker("workspace-a", "project-a", "experiment-a", "finished", "2026-09-16T11:05:00Z", "succeeded"),
		evidenceSample("workspace-a", "project-a", "experiment-a", "finished", "2026-09-16T11:04:00Z", 0.1),
		// Equal run ID in another experiment, workspace, and project: their markers must not leak.
		evidenceSample("workspace-a", "project-a", "experiment-b", "finished", "2026-09-16T10:40:00Z", 0.7),
		evidenceMarker("workspace-a", "project-a", "experiment-b", "finished", "2026-09-16T11:06:00Z", "failed"),
		evidenceMarker("workspace-b", "project-a", "experiment-a", "finished", "2026-09-16T11:07:00Z", "failed"),
		evidenceMarker("workspace-a", "project-b", "experiment-a", "finished", "2026-09-16T11:08:00Z", "failed"),
		// Terminal in range, then a later nonterminal marker: the latest marker wins and
		// freshness then applies (11:10 is more than 15 minutes before 11:35).
		evidenceSample("workspace-a", "project-a", "experiment-c", "restarted", "2026-09-16T10:20:00Z", 0.4),
		evidenceMarker("workspace-a", "project-a", "experiment-c", "restarted", "2026-09-16T10:40:00Z", "succeeded"),
		evidenceMarker("workspace-a", "project-a", "experiment-c", "restarted", "2026-09-16T11:10:00Z", "running"),
		// Still reporting after the range: fresh, not stale.
		evidenceSample("workspace-a", "project-a", "experiment-d", "live", "2026-09-16T10:50:00Z", 0.3),
		evidenceSample("workspace-a", "project-a", "experiment-d", "live", "2026-09-16T11:30:00Z", 0.2),
		// Only post-range evidence: never a member.
		evidenceSample("workspace-a", "project-a", "experiment-e", "late", "2026-09-16T11:20:00Z", 0.9),
		evidenceMarker("workspace-a", "project-a", "experiment-e", "late", "2026-09-16T11:25:00Z", "succeeded"),
	}
}

func evidenceFileSource(t *testing.T, rows []KustoMetricRow) KustoSource {
	t.Helper()
	path := filepath.Join(t.TempDir(), "metrics.json")
	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return KustoSource{
		MetricsFile: path, WorkspaceID: "workspace-a", AllowedProjects: []string{"project-a"},
		Now: func() time.Time { return evidenceNow },
	}
}

func evidenceRunKey(run expstore.RunSearchRun) string {
	return run.ExperimentID + "/" + run.RunID
}

func TestKustoRangedSearchClassifiesWithRetainedLifecycleEvidence(t *testing.T) {
	ctx := context.Background()
	source := evidenceFileSource(t, evidenceRows())
	ranged := expstore.RunSearchOptions{Workspace: "workspace-a", Start: evidenceStart, End: evidenceEnd, Limit: 50}
	runs, err := source.SearchRuns(ctx, ranged)
	if err != nil {
		t.Fatal(err)
	}
	unbounded, err := source.SearchRuns(ctx, expstore.RunSearchOptions{Workspace: "workspace-a", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	lifecycle := map[string]string{}
	for _, run := range unbounded.Runs {
		lifecycle[evidenceRunKey(run)] = run.LifecycleState
	}
	got := map[string]expstore.RunSearchRun{}
	for _, run := range runs.Runs {
		got[evidenceRunKey(run)] = run
		if run.LifecycleState != lifecycle[evidenceRunKey(run)] {
			t.Fatalf("%s ranged lifecycle %q differs from unbounded %q", evidenceRunKey(run), run.LifecycleState, lifecycle[evidenceRunKey(run)])
		}
	}
	members := make([]string, 0, len(got))
	for key := range got {
		members = append(members, key)
	}
	slices.Sort(members)
	if want := []string{"experiment-a/finished", "experiment-b/finished", "experiment-c/restarted", "experiment-d/live"}; !slices.Equal(members, want) {
		t.Fatalf("ranged members = %v, want %v", members, want)
	}
	for key, want := range map[string]string{
		"experiment-a/finished":  "succeeded",
		"experiment-b/finished":  "failed",
		"experiment-c/restarted": "stale",
		"experiment-d/live":      "running",
	} {
		if got[key].LifecycleState != want {
			t.Fatalf("%s lifecycle = %q, want %q", key, got[key].LifecycleState, want)
		}
	}
	finished := got["experiment-a/finished"]
	if len(finished.Metrics) != 1 || finished.Metrics[0].LatestValue != 0.5 {
		t.Fatalf("post-range sample changed in-range metric values: %+v", finished.Metrics)
	}

	succeeded := ranged
	succeeded.Lifecycle = "succeeded"
	filtered, err := source.SearchRuns(ctx, succeeded)
	if err != nil || len(filtered.Runs) != 1 || evidenceRunKey(filtered.Runs[0]) != "experiment-a/finished" {
		t.Fatalf("lifecycle=succeeded runs = %+v, %v", filtered.Runs, err)
	}
	experiments, err := source.SearchExperiments(ctx, expstore.ExperimentSearchOptions{
		Workspace: "workspace-a", Start: evidenceStart, End: evidenceEnd, Lifecycle: "succeeded", Limit: 50,
	})
	if err != nil || len(experiments.Experiments) != 1 || experiments.Experiments[0].ExperimentID != "experiment-a" ||
		experiments.Experiments[0].LifecycleCounts["succeeded"] != 1 {
		t.Fatalf("lifecycle=succeeded experiments = %+v, %v", experiments.Experiments, err)
	}
}

func TestKustoRangedSearchEvidenceDoesNotChangeMembershipOrPages(t *testing.T) {
	ctx := context.Background()
	inRangeOnly := []KustoMetricRow{}
	for _, row := range evidenceRows() {
		if at, _ := time.Parse(time.RFC3339, row.WallTime); !at.Before(evidenceStart) && at.Before(evidenceEnd) {
			inRangeOnly = append(inRangeOnly, row)
		}
	}
	withEvidence := evidenceFileSource(t, evidenceRows())
	control := evidenceFileSource(t, inRangeOnly)
	for _, limit := range []int{1, 2, 50} {
		opts := expstore.RunSearchOptions{Workspace: "workspace-a", Start: evidenceStart, End: evidenceEnd, Limit: limit}
		got, err := withEvidence.SearchRuns(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		want, err := control.SearchRuns(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		if got.Total != want.Total || got.Truncated != want.Truncated || len(got.Runs) != len(want.Runs) {
			t.Fatalf("limit=%d page shape changed: got total=%d truncated=%v len=%d, want %d %v %d",
				limit, got.Total, got.Truncated, len(got.Runs), want.Total, want.Truncated, len(want.Runs))
		}
		for i := range got.Runs {
			if evidenceRunKey(got.Runs[i]) != evidenceRunKey(want.Runs[i]) {
				t.Fatalf("limit=%d order changed at %d: %s vs %s", limit, i, evidenceRunKey(got.Runs[i]), evidenceRunKey(want.Runs[i]))
			}
		}
		experimentOpts := expstore.ExperimentSearchOptions{Workspace: "workspace-a", Start: evidenceStart, End: evidenceEnd, Limit: limit}
		gotExperiments, err := withEvidence.SearchExperiments(ctx, experimentOpts)
		if err != nil {
			t.Fatal(err)
		}
		wantExperiments, err := control.SearchExperiments(ctx, experimentOpts)
		if err != nil {
			t.Fatal(err)
		}
		if gotExperiments.Truncated != wantExperiments.Truncated || len(gotExperiments.Experiments) != len(wantExperiments.Experiments) {
			t.Fatalf("limit=%d experiment page shape changed", limit)
		}
		for i := range gotExperiments.Experiments {
			g, w := gotExperiments.Experiments[i], wantExperiments.Experiments[i]
			if g.ExperimentID != w.ExperimentID || g.LatestRunAt != w.LatestRunAt || !slices.Equal(g.MetricNames, w.MetricNames) {
				t.Fatalf("limit=%d experiment %d changed: %+v vs %+v", limit, i, g, w)
			}
		}
	}
}

func TestKustoLegacyRemoteRangedSearchFetchesRetainedEvidenceInOneQuery(t *testing.T) {
	ctx := context.Background()
	// The transport returns what ADX returns for the generated query: in-range
	// page rows plus flagged retained evidence for those identities only.
	response := []map[string]any{
		{"workspace_id": "workspace-a", "project": "project-a", "experiment_id": "experiment-a", "run_group_id": "group", "run_id": "finished", "metric_name": "loss", "step": 1, "wall_time": "2026-09-16T10:30:00Z", "value": 0.5},
		{"workspace_id": "workspace-a", "project": "project-a", "experiment_id": "experiment-a", "run_group_id": "group", "run_id": "finished", "metric_name": expkusto.RunStatusMetricName, "wall_time": "2026-09-16T11:05:00Z", "value": 1, "tags": `{"tau.status.state":"succeeded"}`, "lifecycle_evidence": true},
		{"workspace_id": "workspace-a", "project": "project-a", "experiment_id": "experiment-a", "run_group_id": "group", "run_id": "finished", "metric_name": "loss", "wall_time": "2026-09-16T11:04:00Z", "lifecycle_evidence": true},
	}
	raw, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	for _, ingestion := range []string{"projection", "remote-write"} {
		var queries []string
		source := KustoSource{
			WorkspaceID: "workspace-a", AllowedProjects: []string{"project-a"}, Ingestion: ingestion,
			Now: func() time.Time { return evidenceNow },
			NativeQuery: func(_ context.Context, query string) (string, error) {
				queries = append(queries, query)
				return string(raw), nil
			},
		}
		runs, err := source.SearchRuns(ctx, expstore.RunSearchOptions{
			Workspace: "workspace-a", Start: evidenceStart, End: evidenceEnd, Lifecycle: "succeeded", Limit: 1,
		})
		if err != nil {
			t.Fatalf("%s: %v", ingestion, err)
		}
		if len(runs.Runs) != 1 || runs.Runs[0].LifecycleState != "succeeded" || runs.Runs[0].Metrics[0].LatestValue != 0.5 {
			t.Fatalf("%s runs = %+v", ingestion, runs.Runs)
		}
		experiments, err := source.SearchExperiments(ctx, expstore.ExperimentSearchOptions{
			Workspace: "workspace-a", Start: evidenceStart, End: evidenceEnd, Lifecycle: "succeeded", Limit: 1,
		})
		if err != nil || len(experiments.Experiments) != 1 {
			t.Fatalf("%s experiments = %+v, %v", ingestion, experiments.Experiments, err)
		}
		if len(queries) != 2 {
			t.Fatalf("%s issued %d queries, want one per search", ingestion, len(queries))
		}
		for _, query := range queries {
			for _, want := range []string{
				"let page_run_ids = page_runs | distinct run_id;",
				"in (page_run_ids)",
				"join kind=leftsemi (page_runs) on workspace_id, project_id, experiment_id, run_group_id, run_id",
				"metric_name == 'tau/run_status' or (wall_time >= todatetime('2026-09-16T11:00:00Z')",
				"summarize arg_max(wall_time, *) by workspace_id, project_id, experiment_id, run_group_id, run_id",
				"summarize arg_max(wall_time, metric_name) by workspace_id, project_id, experiment_id, run_group_id, run_id",
				"extend lifecycle_evidence=true",
				"workspace_id == 'workspace-a'",
			} {
				if !strings.Contains(query, want) {
					t.Fatalf("%s query missing %q:\n%s", ingestion, want, query)
				}
			}
		}

		failing := source
		failing.NativeQuery = func(context.Context, string) (string, error) {
			return "", errors.New("retained status unavailable")
		}
		if _, err := failing.SearchRuns(ctx, expstore.RunSearchOptions{
			Workspace: "workspace-a", Start: evidenceStart, End: evidenceEnd, Lifecycle: "succeeded", Limit: 1,
		}); err == nil || !strings.Contains(err.Error(), "retained status unavailable") {
			t.Fatalf("%s retained evidence failure was not surfaced: %v", ingestion, err)
		}
	}
}

func TestKustoLegacyUnrangedSearchQueryIsUnchanged(t *testing.T) {
	for _, ingestion := range []string{"projection", "remote-write"} {
		query, err := expkusto.BuildExperimentSearchQuery(expkusto.MetricsQueryOptions{
			WorkspaceID: "workspace-a", Projects: []string{"project-a"}, Ingestion: ingestion, Since: "7d",
		})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(query, "lifecycle_evidence") || strings.Contains(query, "page_runs") {
			t.Fatalf("%s since search gained ranged evidence:\n%s", ingestion, query)
		}
	}
}

func TestKustoRangedSearchEvidenceWindowAndResultURI(t *testing.T) {
	ctx := context.Background()
	marker := evidenceMarker("workspace-a", "project-a", "experiment-a", "finished", "2026-09-16T11:05:00Z", "succeeded")
	marker.Tags = `{"tau.status.state":"succeeded","tau.status.artifact_uri":"az://results/finished"}`
	source := evidenceFileSource(t, []KustoMetricRow{
		evidenceSample("workspace-a", "project-a", "experiment-a", "finished", "2026-09-16T10:30:00Z", 0.5),
		marker,
		// Evidence before the range start is outside the window both paths read;
		// the later retained marker decides the outcome and supplies the URI.
		evidenceMarker("workspace-a", "project-a", "experiment-a", "finished", "2026-09-16T09:00:00Z", "failed"),
	})
	runs, err := source.SearchRuns(ctx, expstore.RunSearchOptions{Workspace: "workspace-a", Start: evidenceStart, End: evidenceEnd, Limit: 10})
	if err != nil || len(runs.Runs) != 1 {
		t.Fatalf("runs = %+v, %v", runs.Runs, err)
	}
	if run := runs.Runs[0]; run.LifecycleState != "succeeded" || run.ResultURI != "az://results/finished" {
		t.Fatalf("ranged run lost retained outcome or result URI: %+v", run.RunRecord)
	}
}

func TestKustoLegacyRangedEvidenceIsBoundedAndHonorsMetricNames(t *testing.T) {
	for _, ingestion := range []string{"projection", "remote-write"} {
		query, err := expkusto.BuildExperimentSearchQuery(expkusto.MetricsQueryOptions{
			WorkspaceID: "workspace-a", Projects: []string{"project-a"}, Ingestion: ingestion,
			Start: evidenceStart, End: evidenceEnd, MetricNames: []string{"loss", expkusto.RunStatusMetricName},
		})
		if err != nil {
			t.Fatal(err)
		}
		pruned := "| where exported_at >= todatetime('2026-09-16T10:00:00Z')\n| where run_id in (page_run_ids)"
		if ingestion == "remote-write" {
			pruned = "| where Timestamp >= todatetime('2026-09-16T10:00:00Z')\n| where tostring(Labels.run_id) in (page_run_ids)"
		}
		for _, want := range []string{
			pruned,
			"| where isnotnull(wall_time) and wall_time >= todatetime('2026-09-16T10:00:00Z')",
			"metric_name in ('loss', 'tau/run_status'))",
		} {
			if !strings.Contains(query, want) {
				t.Fatalf("%s retained evidence missing %q:\n%s", ingestion, want, query)
			}
		}
	}
}
