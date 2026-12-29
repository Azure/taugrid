// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expcockpit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Azure/taugrid/core/expkusto"
	"github.com/Azure/taugrid/core/exptelemetry"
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

func TestKustoCatalogHistoryUsesRetainedSuccessEvidence(t *testing.T) {
	const oldAt, terminalAt, inRangeAt, outsideAt = "2026-09-16T17:55:00Z", "2026-09-16T18:05:00Z", "2026-09-16T18:04:00Z", "2026-09-16T20:05:00Z"
	const tags = `{"tau.status.state":"succeeded","tau.success.min_step":"100"}`
	start := time.Date(2026, 9, 16, 18, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	runAt := func(experiment, group, at string) KustoMetricRow {
		row := evidenceMarker("workspace-a", "project-a", experiment, "shared", at, "succeeded")
		row.RunGroupID, row.Tags = group, tags
		row.CreatedTime, row.FirstActivityAt, row.LatestActivityAt, row.CompletionTime = at, at, at, at
		row.FirstMetricAt, row.LatestMetricAt, row.State, row.HasLifecycle, row.HasMetrics = at, at, "succeeded", true, true
		return row
	}
	good, low, otherGroup, outside := runAt("good", "trainer", terminalAt), runAt("low", "trainer", terminalAt), runAt("low", "nonmember", outsideAt), runAt("late", "trainer", outsideAt)
	good.FirstMetricAt, low.FirstMetricAt = oldAt, oldAt
	sample := func(run KustoMetricRow, name, at string, step int64, value float64) KustoMetricRow {
		row := evidenceSample(run.WorkspaceID, run.Project, run.ExperimentID, run.RunID, at, value)
		row.RunGroupID, row.MetricName, row.Step = run.RunGroupID, name, step
		row.FirstActivityAt, row.LatestActivityAt, row.MaxStep, row.LatestStep = at, at, &step, &step
		row.LatestValue = &value
		return row
	}
	display := []KustoMetricRow{
		sample(good, "loss", inRangeAt, 5, 0.4), sample(low, "loss", inRangeAt, 5, 0.4),
		sample(outside, "loss", outsideAt, 100, 0.2),
	}
	olderSamples := []KustoMetricRow{
		sample(good, "warmup", oldAt, 100, 0.2), sample(low, "warmup", oldAt, 99, 0.2),
		sample(otherGroup, "warmup", oldAt, 100, 0.2),
	}
	foreignWorkspace, foreignProject := low, low
	foreignWorkspace.WorkspaceID, foreignProject.Project = "workspace-b", "project-b"
	olderSamples = append(olderSamples,
		sample(foreignWorkspace, "warmup", oldAt, 100, 0.2), sample(foreignProject, "warmup", oldAt, 100, 0.2))
	for _, transport := range []string{"typed", "file"} {
		t.Run(transport, func(t *testing.T) {
			rowsJSON := func(rows []KustoMetricRow) (string, error) {
				raw, err := json.Marshal(rows)
				return string(raw), err
			}
			var source KustoSource
			var sawRetained bool
			switch transport {
			case "typed":
				source = KustoSource{
					WorkspaceID: "workspace-a", AllowedProjects: []string{"project-a"},
					NativeQuery: func(_ context.Context, query string) (string, error) {
						if strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()") {
							return rowsJSON([]KustoMetricRow{good, low, otherGroup, outside})
						}
						if strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"(") {
							listed := append(slices.Clone(display[:2]),
								sample(good, expkusto.RunStatusMetricName, terminalAt, 0, 1),
								sample(low, expkusto.RunStatusMetricName, terminalAt, 0, 1))
							for i := range listed {
								row := &listed[i]
								bounds, err := json.Marshal([]catalogStoreBounds{{First: row.FirstActivityAt, Last: row.LatestActivityAt}})
								if err != nil {
									return "", err
								}
								row.StoreBounds = string(bounds)
							}
							return rowsJSON(listed)
						}
						if !strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()") {
							return "", fmt.Errorf("unexpected catalog query: %s", query)
						}
						sawRetained = true
						for _, want := range []string{
							"workspace_id == 'workspace-a'",
							"(['project'] == 'project-a' and experiment_id == 'good' and run_id == 'shared' and run_group_id == 'trainer')",
							"(['project'] == 'project-a' and experiment_id == 'low' and run_id == 'shared' and run_group_id == 'trainer')",
						} {
							if !strings.Contains(query, want) {
								t.Errorf("retained query omitted %q: %s", want, query)
							}
						}
						for _, unwanted := range []string{"ago(", "latest_activity_at >", "metric_name in", "'late'", "'nonmember'", "'workspace-b'", "'project-b'"} {
							if strings.Contains(query, unwanted) {
								t.Errorf("retained query contains %q: %s", unwanted, query)
							}
						}
						return rowsJSON(append(slices.Clone(display[:2]), olderSamples[:3]...))
					},
				}
			case "file":
				rows := append([]KustoMetricRow{good, low, otherGroup, outside}, display...)
				rows = append(rows, olderSamples...)
				source = evidenceFileSource(t, rows)
			}

			opts := expstore.RunSearchOptions{
				Workspace: "workspace-a", Project: "project-a", Start: start, End: end, Lifecycle: "succeeded",
			}
			runs, err := source.SearchCatalogRuns(t.Context(), opts)
			if err != nil || len(runs.Runs) != 1 || runs.Runs[0].ExperimentID != "good" {
				t.Errorf("succeeded runs = %+v, %v; want only good/trainer", runs.Runs, err)
			} else if m := runs.Runs[0].Metrics; len(m) != 1 || m[0].MetricName != "loss" || m[0].LatestValue != 0.4 {
				t.Errorf("retained success evidence changed displayed metrics: %+v", m)
			}
			experimentOpts := expstore.ExperimentSearchOptions{
				Workspace: opts.Workspace, Project: opts.Project, Start: start, End: end, Lifecycle: opts.Lifecycle,
			}
			experiments, err := source.SearchCatalogExperiments(t.Context(), experimentOpts)
			if err != nil || len(experiments.Experiments) != 1 || experiments.Experiments[0].ExperimentID != "good" ||
				experiments.Experiments[0].LifecycleCounts["succeeded"] != 1 {
				t.Errorf("succeeded experiments = %+v, %v; want only good", experiments.Experiments, err)
			}
			filter := expstore.MetricFilter{MetricName: "warmup", Field: "latest", Op: "<", Value: 0.5}
			opts.MetricFilters, experimentOpts.MetricFilters = []expstore.MetricFilter{filter}, []expstore.MetricFilter{filter}
			if runs, err := source.SearchCatalogRuns(t.Context(), opts); err != nil || len(runs.Runs) != 0 {
				t.Errorf("out-of-range warmup satisfied explicit run filter: %+v, %v", runs.Runs, err)
			}
			if experiments, err := source.SearchCatalogExperiments(t.Context(), experimentOpts); err != nil || len(experiments.Experiments) != 0 {
				t.Errorf("out-of-range warmup satisfied explicit experiment filter: %+v, %v", experiments.Experiments, err)
			}
			if transport == "typed" && !sawRetained {
				t.Error("typed transport never queried retained summaries")
			}
		})
	}
}

func TestKustoCatalogRetainedEvidenceDoesNotFallBack(t *testing.T) {
	transportErr := errors.New("retained series unavailable")
	for _, test := range []struct {
		name        string
		experiment  string
		wantQueries int
		wantError   error
	}{
		{"incomplete identity", "", 1, nil},
		{"retained transport error", "experiment-a", 3, transportErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			queries := 0
			source := KustoSource{
				WorkspaceID: "workspace-a",
				NativeQuery: func(_ context.Context, query string) (string, error) {
					queries++
					if strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()") {
						return fmt.Sprintf(`[{
							"workspace_id":"workspace-a","project":"project-a","experiment_id":%q,"run_id":"run-a",
							"state":"succeeded","latest_activity_at":"2026-09-16T10:05:00Z",
							"tags":"{\"tau.success.min_step\":\"100\"}"
						}]`, test.experiment), nil
					}
					if strings.Contains(query, "2026-09-16T10:00:00Z") {
						return "[]", nil
					}
					return "", transportErr
				},
			}
			_, err := source.SearchCatalogRuns(t.Context(), expstore.RunSearchOptions{
				Project: "project-a", Start: evidenceStart, End: evidenceEnd, Lifecycle: "succeeded",
			})
			if err == nil || queries != test.wantQueries ||
				(test.wantError != nil && !errors.Is(err, test.wantError)) ||
				(test.wantError == nil && !strings.Contains(err.Error(), "complete project, experiment, and run identity")) {
				t.Fatalf("got %d queries and error %v, want %d queries and %v (or incomplete identity)", queries, err, test.wantQueries, test.wantError)
			}
		})
	}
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

func TestKustoRangedSearchCoalescesWorkspaceRepresentations(t *testing.T) {
	const workspace, project, experiment = "workspace-a", "project-a", "experiment-a"
	const legacyTag = `{"tau_workspace":"workspace-a"}`
	for _, statusWorkspace := range []struct{ name, field, tags string }{
		{"explicit status", workspace, `{"tau.status.state":"succeeded"}`},
		{"tag-only status", "", `{"tau_workspace":"workspace-a","tau.status.state":"succeeded"}`},
	} {
		t.Run(statusWorkspace.name, func(t *testing.T) {
			first := evidenceSample(workspace, project, experiment, "shared", "2026-09-16T10:30:00Z", 0.5)
			second := evidenceSample("", project, experiment, "shared", "2026-09-16T10:35:00Z", 0.7)
			second.Step, second.Tags = first.Step+1, legacyTag
			older := evidenceSample(workspace, project, experiment, "older", "2026-09-16T10:05:00Z", 0.3)
			status := evidenceMarker(statusWorkspace.field, project, experiment, "shared", "2026-09-16T11:05:00Z", "succeeded")
			status.Tags = statusWorkspace.tags
			foreign := evidenceSample("workspace-b", project, experiment, "shared", "2026-09-16T10:45:00Z", 9)
			foreign.Step, foreign.Tags = second.Step+1, legacyTag
			foreignStatus := evidenceMarker("workspace-b", project, experiment, "shared", "2026-09-16T11:10:00Z", "failed")
			foreignStatus.Tags = `{"tau_workspace":"workspace-a","tau.status.state":"failed"}`
			source := evidenceFileSource(t, []KustoMetricRow{first, second, older, status, foreign, foreignStatus})
			opts := expstore.RunSearchOptions{
				Workspace: workspace, Project: project, ExactExperimentID: experiment,
				Start: evidenceStart, End: evidenceEnd, Limit: 1,
			}

			page, err := source.SearchCatalogRuns(t.Context(), opts)
			if err != nil || len(page.Runs) != 1 {
				t.Fatalf("first page: %+v, %v", page, err)
			}
			run := page.Runs[0]
			if page.Total != 2 || !page.Truncated || run.RunID != "shared" || run.LifecycleState != "succeeded" ||
				run.CompletedAt != status.WallTime || len(run.Metrics) != 1 ||
				run.Metrics[0].Count != 2 || run.Metrics[0].LatestValue != 0.7 {
				t.Errorf("workspace representations split the run or lost scoped evidence: %+v", page)
			}
			opts.CursorAt, opts.CursorID, opts.CursorRunGroupID = run.CreatedAt, run.Project+"\x00"+run.RunID, &run.RunGroupID
			next, err := source.SearchCatalogRuns(t.Context(), opts)
			if err != nil || len(next.Runs) != 1 || next.Runs[0].RunID != "older" || next.Truncated {
				t.Errorf("cursor did not advance to the distinct older run: %+v, %v", next, err)
			}
			experiments, err := source.SearchCatalogExperiments(t.Context(), expstore.ExperimentSearchOptions{
				Workspace: workspace, Project: project, Start: evidenceStart, End: evidenceEnd,
			})
			if err != nil || len(experiments.Experiments) != 1 {
				t.Fatalf("experiment search: %+v, %v", experiments, err)
			}
			got := experiments.Experiments[0]
			if got.RunCount != 2 || got.LifecycleCounts["succeeded"] != 1 || got.LifecycleCounts["failed"] != 0 {
				t.Errorf("workspace representations split experiment children or included foreign status: %+v", got)
			}
		})
	}
}

func TestKustoRangedSearchIsolatesSameRunIDAcrossGroups(t *testing.T) {
	first := evidenceSample("workspace-a", "project-a", "experiment-a", "shared", "2026-09-16T10:30:00Z", 0.5)
	second := evidenceSample("workspace-a", "project-a", "experiment-a", "shared", "2026-09-16T10:40:00Z", 0.7)
	second.RunGroupID = "group-b"
	marker := evidenceMarker("workspace-a", "project-a", "experiment-a", "shared", "2026-09-16T11:05:00Z", "succeeded")
	marker.RunGroupID = second.RunGroupID
	for _, withMarker := range []bool{false, true} {
		t.Run(fmt.Sprintf("retained=%v", withMarker), func(t *testing.T) {
			rows := []KustoMetricRow{first, second}
			if withMarker {
				rows = append(rows, marker)
			}
			source := evidenceFileSource(t, rows)
			opts := expstore.RunSearchOptions{Workspace: "workspace-a", Start: evidenceStart, End: evidenceEnd, RunGroupID: first.RunGroupID}
			runs, err := source.SearchRuns(t.Context(), opts)
			if err != nil || len(runs.Runs) != 1 {
				t.Fatalf("group A search = %+v, %v", runs, err)
			}
			if run := runs.Runs[0]; run.Successful || len(run.Metrics) != 1 || run.Metrics[0].LatestValue != 0.5 {
				t.Errorf("group A inherited group B's evidence or metric: %+v", run)
			}
			experiments, err := source.SearchExperiments(t.Context(), expstore.ExperimentSearchOptions{
				Workspace: "workspace-a", Start: evidenceStart, End: evidenceEnd,
				MetricFilters: []expstore.MetricFilter{{MetricName: "loss", Field: "latest", Op: "<", Value: 0.6}},
			})
			if err != nil || len(experiments.Experiments) != 1 {
				t.Fatalf("group A's metric should match experiment search: %+v, %v", experiments, err)
			}
			wantSucceeded := 0
			if withMarker {
				wantSucceeded = 1
			}
			if got := experiments.Experiments[0]; got.RunCount != 2 || got.LifecycleCounts["succeeded"] != wantSucceeded {
				t.Errorf("experiment merged separate runs: %+v", got)
			}
		})
	}
}

func TestKustoRangedSearchKeepsPreStartTerminalEvidence(t *testing.T) {
	marker := evidenceMarker("workspace-a", "project-a", "experiment-a", "run-a", "2026-09-16T09:59:00Z", "succeeded")
	marker.Tags = `{"tau.status.state":"succeeded","tau.status.artifact_uri":"az://results/run-a"}`
	earlier := evidenceMarker("workspace-a", "project-a", "experiment-a", "run-a", "2026-09-16T10:58:00+01:00", "failed")
	sample := evidenceSample("workspace-a", "project-a", "experiment-a", "run-a", "2026-09-16T10:01:00Z", 0.5)
	source := evidenceFileSource(t, []KustoMetricRow{marker, earlier, sample})
	runs, err := source.SearchRuns(t.Context(), expstore.RunSearchOptions{
		Workspace: "workspace-a", Start: evidenceStart, End: evidenceEnd, Lifecycle: "succeeded",
	})
	if err != nil || len(runs.Runs) != 1 {
		t.Fatalf("in-range sample lost pre-start terminal state: %+v, %v", runs, err)
	}
	if run := runs.Runs[0]; run.ResultURI != "az://results/run-a" || run.CompletedAt != marker.WallTime ||
		run.CreatedAt != sample.WallTime || len(run.Metrics) != 1 || run.Metrics[0].LatestValue != 0.5 {
		t.Errorf("retained terminal state lost result metadata or changed in-range data: %+v", run)
	}
	experiments, err := source.SearchExperiments(t.Context(), expstore.ExperimentSearchOptions{
		Workspace: "workspace-a", Start: evidenceStart, End: evidenceEnd, Lifecycle: "succeeded",
	})
	if err != nil || len(experiments.Experiments) != 1 || experiments.Experiments[0].LifecycleCounts["succeeded"] != 1 {
		t.Errorf("experiment lost pre-start terminal state: %+v, %v", experiments, err)
	}
}

func TestKustoRangedSearchUsesResultFromSelectedStatus(t *testing.T) {
	old := evidenceMarker("workspace-a", "project-a", "experiment-a", "finished", "2026-09-16T10:20:00Z", "failed")
	old.Tags = `{"tau.status.state":"failed","tau.status.artifact_uri":"az://fixture/old"}`
	for _, tc := range []struct {
		name, tags, uri, state string
	}{
		{"artifact", `{"tau.status.state":"succeeded","tau.status.artifact_uri":"az://fixture/new"}`, "az://fixture/new", "succeeded"},
		{"checkpoint", `{"tau.status.state":"succeeded","tau.status.checkpoint_uri":"az://fixture/checkpoint"}`, "az://fixture/checkpoint", "succeeded"},
		{"no URI", `{"tau.status.state":"succeeded"}`, "", "succeeded"},
		{"restart", `{"tau.status.state":"running"}`, "", "stale"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := "succeeded"
			if tc.name == "restart" {
				status = "running"
			}
			latest := evidenceMarker("workspace-a", "project-a", "experiment-a", "finished", "2026-09-16T11:05:00Z", status)
			latest.Tags = tc.tags
			source := evidenceFileSource(t, []KustoMetricRow{old, evidenceSample("workspace-a", "project-a", "experiment-a", "finished", "2026-09-16T10:30:00Z", 0.5), latest})
			for _, opts := range []expstore.RunSearchOptions{
				{Workspace: "workspace-a"},
				{Workspace: "workspace-a", Start: evidenceStart, End: evidenceEnd},
			} {
				result, err := source.SearchRuns(t.Context(), opts)
				if err != nil || len(result.Runs) != 1 {
					t.Fatalf("expected one run: %+v, %v", result, err)
				}
				got := result.Runs[0]
				if got.LifecycleState != tc.state || got.ResultURI != tc.uri ||
					got.Tags[expkusto.RunStatusArtifactURITag] == "az://fixture/old" ||
					(tc.state == "succeeded" && got.CompletedAt != latest.WallTime) {
					t.Errorf("ranged=%v: state=%s result=%s completed=%s tags=%v",
						!opts.Start.IsZero(), got.LifecycleState, got.ResultURI, got.CompletedAt, got.Tags)
				}
			}
		})
	}
}

func BenchmarkKustoRangedEvidenceSearch(b *testing.B) {
	for _, tc := range []struct {
		name                string
		runs, unrelatedRows int
	}{
		{"small", 20, 0},
		{"fanout", 500, 0},
		{"unrelated", 20, 20000},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var rows []KustoMetricRow
			for i := range tc.runs {
				id := fmt.Sprint(i)
				rows = append(rows, evidenceSample("workspace-a", "project-a", "experiment-a", id, "2026-09-16T10:30:00Z", 0.5))
				for j := range 12 {
					at := evidenceEnd.Add(time.Duration(j) * time.Minute).Format(time.RFC3339)
					rows = append(rows, evidenceMarker("workspace-a", "project-a", "experiment-a", id, at, "succeeded"))
				}
			}
			for i := range tc.unrelatedRows {
				rows = append(rows, evidenceSample("workspace-a", "project-a", "experiment-a", fmt.Sprint(i+tc.runs), "2026-09-16T09:30:00Z", 0.5))
			}
			source := KustoSource{Metrics: rows, WorkspaceID: "workspace-a", Now: func() time.Time { return evidenceNow }}
			opts := expstore.RunSearchOptions{Workspace: "workspace-a", Start: evidenceStart, End: evidenceEnd, Limit: 20}
			b.ReportAllocs()
			for b.Loop() {
				result, err := source.SearchRuns(b.Context(), opts)
				if err != nil || result.Total != tc.runs {
					b.Fatalf("search total=%d: %v", result.Total, err)
				}
			}
		})
	}
}

func TestKustoLegacyRemoteRangedSearchFetchesRetainedEvidenceInOneQuery(t *testing.T) {
	ctx := context.Background()
	// The transport returns what ADX returns for the generated query: in-range
	// page rows plus flagged retained evidence for those identities only.
	response := []map[string]any{
		{"workspace_id": "workspace-a", "project": "project-a", "experiment_id": "experiment-a", "run_group_id": "group", "run_id": "finished", "metric_name": "loss", "step": 1, "wall_time": "2026-09-16T10:30:00Z", "value": 0.5},
		{"workspace_id": "workspace-a", "project": "project-a", "experiment_id": "experiment-a", "run_group_id": "group", "run_id": "finished", "metric_name": expkusto.RunStatusMetricName, "wall_time": "2026-09-16T09:59:00Z", "value": 1, "tags": `{"tau.status.state":"succeeded"}`, "lifecycle_evidence": true},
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
				"let retained_status =",
				"let retained_activity =",
				"summarize arg_max(wall_time, metric_name, value, tags) by workspace_id, project_id, experiment_id, run_group_id, run_id",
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
		// Evidence before the range is also read, but the latest marker wins.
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
		pruned := "| where todatetime(wall_time) >= todatetime('2026-09-16T11:00:00Z')"
		if ingestion == "remote-write" {
			pruned = "| where Timestamp >= todatetime('2026-09-16T11:00:00Z')"
		}
		_, evidence, _ := strings.Cut(query, "let retained_status =")
		status, activity, _ := strings.Cut(evidence, "let retained_activity =")
		if !strings.Contains(status, "== 'tau/run_status'") || strings.Contains(status, ">= todatetime(") {
			t.Fatalf("%s status is not selected independently of the range: %s", ingestion, status)
		}
		for _, want := range []string{
			pruned,
			"metric_name in ('loss', 'tau/run_status')",
		} {
			if !strings.Contains(activity, want) {
				t.Fatalf("%s freshness evidence missing %q:\n%s", ingestion, want, activity)
			}
		}
	}
}
