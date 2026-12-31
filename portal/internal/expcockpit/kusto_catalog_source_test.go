// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expcockpit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Azure/taugrid/core/exptelemetry"
	"github.com/Azure/taugrid/portal/internal/expstore"
)

func TestKustoDiscoveryLimitAppliesToResolvedRange(t *testing.T) {
	now := time.Date(2026, 9, 18, 18, 0, 0, 0, time.UTC)
	old := now.AddDate(-1, 0, 0)
	for _, test := range []struct {
		name            string
		opts            expstore.ExperimentSearchOptions
		allowedProjects []string
		reject          bool
	}{
		{name: "legacy too wide", opts: expstore.ExperimentSearchOptions{Since: "2h"}, reject: true},
		{name: "preset too wide", opts: expstore.ExperimentSearchOptions{Window: 2 * time.Hour, Start: now.Add(-2 * time.Hour), End: now}, reject: true},
		{name: "absolute too wide", opts: expstore.ExperimentSearchOptions{Start: old, End: old.Add(2 * time.Hour)}, reject: true},
		{name: "old exact limit", opts: expstore.ExperimentSearchOptions{Start: old, End: old.Add(time.Hour)}},
		{name: "project exemption", opts: expstore.ExperimentSearchOptions{Start: old, End: old.Add(2 * time.Hour), Project: "project-a"}},
		{name: "allowed projects exemption", opts: expstore.ExperimentSearchOptions{Start: old, End: old.Add(2 * time.Hour)}, allowedProjects: []string{"project-a"}},
	} {
		for _, canonical := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/canonical=%t", test.name, canonical), func(t *testing.T) {
				calls := 0
				source := KustoSource{
					MaxDiscoverySince: "1h", Now: func() time.Time { return now },
					AllowedProjects: test.allowedProjects,
					NativeQuery:     func(context.Context, string) (string, error) { calls++; return "[]", nil },
				}
				search := source.SearchExperiments
				if canonical {
					search = source.SearchCatalogExperiments
				}
				_, err := search(t.Context(), test.opts)
				if test.reject {
					if !errors.Is(err, expstore.ErrInvalidArgument) || calls != 0 {
						t.Fatalf("expected invalid argument without querying ADX, got %v (%d calls)", err, calls)
					}
				} else if err != nil || calls != 1 {
					t.Fatalf("expected successful discovery, got %v (%d calls)", err, calls)
				}
			})
		}
	}
}

func TestKustoCatalogSearchUsesStableFunctions(t *testing.T) {
	var queries []string
	source := KustoSource{
		WorkspaceID:     "workspace-a",
		AllowedProjects: []string{"project-a"},
		NativeQuery: func(_ context.Context, query string) (string, error) {
			queries = append(queries, query)
			if strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()") {
				return `[{
					"catalog_version":"v1",
					"workspace_id":"workspace-a",
					"project":"project-a",
					"experiment_id":"experiment-a",
					"run_group_id":"group-a",
					"run_id":"run-a",
					"first_activity_at":"2026-09-18T18:00:00Z",
					"latest_activity_at":"2026-09-18T18:10:00Z",
					"state":"succeeded",
					"completion_time":"2026-09-18T18:10:00Z",
					"has_metrics":true,
					"has_lifecycle":true
				},{
					"catalog_version":"v1",
					"workspace_id":"workspace-a",
					"project":"project-a",
					"experiment_id":"lifecycle-only",
					"run_group_id":"queued-group",
					"run_id":"queued-run",
					"first_activity_at":"2026-09-18T18:05:00Z",
					"latest_activity_at":"2026-09-18T18:05:00Z",
					"state":"queued",
					"has_metrics":false,
					"has_lifecycle":true
				}]`, nil
			}
			return `[{
				"catalog_version":"v1",
				"workspace_id":"workspace-a",
				"project":"project-a",
				"experiment_id":"experiment-a",
				"run_group_id":"group-a",
				"run_id":"run-a",
				"metric_name":"train/loss",
				"first_activity_at":"2026-09-18T18:00:00Z",
				"latest_activity_at":"2026-09-18T18:10:00Z",
				"min_step":1,
				"max_step":10,
				"latest_step":10,
				"latest_value":0.25,
				"step":10,
				"wall_time":"2026-09-18T18:10:00Z",
				"value":0.25
			}]`, nil
		},
	}

	experiments, err := source.SearchCatalogExperiments(context.Background(), expstore.ExperimentSearchOptions{
		Workspace: "workspace-a",
		Project:   "project-a",
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(experiments.Experiments) != 2 ||
		experiments.Experiments[0].ExperimentID != "experiment-a" ||
		experiments.Experiments[1].ExperimentID != "lifecycle-only" {
		t.Fatalf("unexpected catalog experiments: %+v", experiments)
	}

	runs, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Workspace: "workspace-a",
		Project:   "project-a",
		Target:    "experiment-a",
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs.Runs) != 1 || runs.Runs[0].RunID != "run-a" ||
		runs.Runs[0].LifecycleState != "succeeded" ||
		len(runs.Runs[0].Metrics) != 1 ||
		runs.Runs[0].Metrics[0].MetricName != "train/loss" {
		t.Fatalf("unexpected catalog runs: %+v", runs)
	}

	joined := strings.Join(queries, "\n")
	if !strings.Contains(joined, exptelemetry.SeriesCatalogRowsFunction+"()") ||
		!strings.Contains(joined, exptelemetry.RunCatalogRowsFunction+"()") {
		t.Fatalf("queries did not use both stable catalog functions:\n%s", joined)
	}
}

func TestKustoCatalogRangeKeepsSameRunIDAcrossExperiments(t *testing.T) {
	start := time.Date(2026, 9, 18, 18, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	var queries []string
	source := KustoSource{
		WorkspaceID: "workspace-a",
		Now:         func() time.Time { return end },
		NativeQuery: func(_ context.Context, query string) (string, error) {
			queries = append(queries, query)
			if strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()") {
				return `[
					{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_id":"shared","first_activity_at":"2026-09-18T18:05:00Z","latest_activity_at":"2026-09-18T18:10:00Z","state":"running","has_lifecycle":true},
					{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-b","run_id":"shared","first_activity_at":"2026-09-18T18:15:00Z","latest_activity_at":"2026-09-18T18:20:00Z","state":"succeeded","completion_time":"2026-09-18T18:20:00Z","has_lifecycle":true}
				]`, nil
			}
			if strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"(") {
				return `[
					{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_id":"shared","metric_name":"loss","first_activity_at":"2026-09-18T18:05:00Z","latest_activity_at":"2026-09-18T18:10:00Z","latest_step":10,"latest_value":0.5,"store_bounds":"[{\"first_activity_at\":\"2026-09-18T18:05:00Z\",\"latest_activity_at\":\"2026-09-18T18:10:00Z\"}]"},
					{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-b","run_id":"shared","metric_name":"accuracy","first_activity_at":"2026-09-18T18:15:00Z","latest_activity_at":"2026-09-18T18:20:00Z","latest_step":10,"latest_value":0.9,"store_bounds":"[{\"first_activity_at\":\"2026-09-18T18:15:00Z\",\"latest_activity_at\":\"2026-09-18T18:20:00Z\"}]"}
				]`, nil
			}
			return `[
				{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_id":"shared","metric_name":"loss","first_activity_at":"2026-09-18T18:05:00Z","latest_activity_at":"2026-09-18T18:10:00Z","latest_step":10,"latest_value":0.5},
				{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-b","run_id":"shared","metric_name":"accuracy","first_activity_at":"2026-09-18T18:15:00Z","latest_activity_at":"2026-09-18T18:20:00Z","latest_step":10,"latest_value":0.9}
			]`, nil
		},
	}

	result, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Workspace: "workspace-a", Start: start, End: end, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Runs) != 2 || result.Runs[0].ExperimentID == result.Runs[1].ExperimentID {
		t.Fatalf("same run ID in separate experiments was collapsed: %+v", result.Runs)
	}
	metricsByExperiment := map[string]string{}
	for _, run := range result.Runs {
		if len(run.MetricNames) != 1 {
			t.Fatalf("unexpected metrics for %+v", run)
		}
		metricsByExperiment[run.ExperimentID] = run.MetricNames[0]
	}
	if metricsByExperiment["experiment-a"] != "loss" || metricsByExperiment["experiment-b"] != "accuracy" {
		t.Fatalf("metrics were not kept with their full run identity: %v", metricsByExperiment)
	}
	for _, query := range queries {
		if strings.Contains(query, "ago(365d)") {
			t.Fatalf("custom range query was narrowed by default lookback:\n%s", query)
		}
	}
	if !strings.Contains(queries[0], "created_time >= todatetime('2026-09-18T18:00:00Z')") ||
		!strings.Contains(queries[1], exptelemetry.WindowMetricEventRowsFunction+"(") ||
		!strings.Contains(queries[1], "todatetime('2026-09-18T18:00:00Z'), todatetime('2026-09-18T19:00:00Z')") {
		t.Fatalf("custom range was not passed to both bounded catalog queries:\n%s", strings.Join(queries, "\n"))
	}
}

func TestKustoCatalogRangeReportsWindowFunctionFailure(t *testing.T) {
	start := time.Date(2026, 9, 18, 18, 0, 0, 0, time.UTC)
	upstreamErr := errors.New("unknown function")
	calls := 0
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			calls++
			if !strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"(") {
				t.Fatalf("unexpected query: %s", query)
			}
			return "", upstreamErr
		},
	}
	_, err := source.readCatalogSeries(context.Background(), nil,
		expstore.RunSearchOptions{Start: start, End: start.Add(time.Hour)},
		[]KustoMetricRow{{Project: "project-a", ExperimentID: "experiment-a", RunID: "run-a"}},
	)
	if !errors.Is(err, upstreamErr) || !strings.Contains(err.Error(), exptelemetry.WindowMetricEventRowsFunction) ||
		!strings.Contains(err.Error(), "deployed and accessible") || calls != 1 {
		t.Fatalf("expected actionable window function error without fallback, got %v after %d queries", err, calls)
	}
}

func TestKustoCatalogRangeFiltersWindowValueWithoutChangingRetainedSuccess(t *testing.T) {
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			switch {
			case strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"("):
				return `[
					{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g","run_id":"A","metric_name":"loss","sample_count":2,"finite_count":2,"latest_step":20,"latest_value":0.6,"latest_activity_at":"2026-09-28T10:10:00Z"},
					{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g","run_id":"A","metric_name":"invalid","sample_count":1,"finite_count":0,"latest_activity_at":"2026-09-28T10:10:00Z"}
				]`, nil
			case strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()"):
				return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g","run_id":"A","first_activity_at":"2026-09-28T10:05:00Z","latest_activity_at":"2026-09-28T11:05:00Z","state":"succeeded"}]`, nil
			case strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()"):
				return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g","run_id":"A","metric_name":"loss","latest_step":100,"max_step":100,"latest_value":0.1,"latest_activity_at":"2026-09-28T11:05:00Z"}]`, nil
			default:
				return "", fmt.Errorf("unexpected catalog query: %s", query)
			}
		},
	}
	for _, test := range []struct {
		name, metric string
		limit        float64
		want         int
	}{
		{"out-of-window value does not match", "loss", 0.2, 0},
		{"window value matches and retained step qualifies", "loss", 0.7, 1},
		{"missing finite latest is not zero", "invalid", 0.2, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			minStep := int64(50)
			got, err := source.SearchCatalogRuns(t.Context(), expstore.RunSearchOptions{
				Workspace: "workspace-a", Project: "fixture", Start: start, End: start.Add(time.Hour),
				MetricFilters: []expstore.MetricFilter{{MetricName: test.metric, Field: "latest", Op: "<", Value: test.limit}},
				MinStep:       &minStep,
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Runs) != test.want {
				t.Fatalf("window filter returned %d runs, want %d", len(got.Runs), test.want)
			}
			if test.want == 1 {
				run := got.Runs[0]
				if !run.Successful || len(run.Metrics) != 2 || run.Metrics[1].MetricName != "loss" || run.Metrics[1].LatestValue != 0.6 {
					t.Fatalf("expected in-window loss and independent retained success, got %+v", run)
				}
			}
		})
	}
}

func TestKustoCatalogRetainedSuccessUsesAllSamples(t *testing.T) {
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name       string
		retained   string
		successful bool
	}{
		{"earlier failure", `{"metric_name":"bad_steps","sample_count":2,"finite_count":2,"latest_value":0,"max_value":1,"max_step":2}`, false},
		{"non-finite sample", `{"metric_name":"loss","sample_count":2,"finite_count":1,"latest_value":0.2,"max_value":0.2,"max_step":2}`, false},
		{"healthy", `{"metric_name":"bad_steps","sample_count":2,"finite_count":2,"latest_value":0,"max_value":0,"max_step":2}`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			source := KustoSource{
				WorkspaceID: "workspace-a",
				NativeQuery: func(_ context.Context, query string) (string, error) {
					switch {
					case strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"("):
						return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g","run_id":"A","metric_name":"loss","sample_count":1,"finite_count":1,"latest_value":0.2}]`, nil
					case strings.Contains(query, exptelemetry.MetricEventRowsFunction+"()") &&
						strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()"):
						return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g","run_id":"A",` + strings.TrimPrefix(tt.retained, "{") + `]`, nil
					default:
						return "", fmt.Errorf("unexpected query: %s", query)
					}
				},
			}
			runRows := []KustoMetricRow{{WorkspaceID: "workspace-a", Project: "fixture", ExperimentID: "exp-a", RunGroupID: "g", RunID: "A", State: "succeeded"}}
			metrics, err := source.catalogMetricRowsForRuns(t.Context(), nil, expstore.RunSearchOptions{Start: start, End: start.Add(time.Hour)}, runRows)
			if err != nil {
				t.Fatal(err)
			}
			runs := catalogRunSearchRuns(runRows, metrics, expstore.RunSearchOptions{})
			if len(runs) != 1 || runs[0].Successful != tt.successful || len(runs[0].Metrics) != 1 || runs[0].Metrics[0].MetricName != "loss" {
				t.Fatalf("unexpected run classification or displayed metrics: %+v", runs)
			}
		})
	}
}

func TestKustoCatalogRangeExperimentMatchesOneChildButSummarizesAll(t *testing.T) {
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	const childA = `{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g1","run_id":"A","first_activity_at":"2026-09-28T10:05:00Z","latest_activity_at":"2026-09-28T10:15:00Z","state":"running"}`
	const childB = `{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g2","run_id":"B","first_activity_at":"2026-09-28T10:05:00Z","latest_activity_at":"2026-09-28T10:20:00Z","state":"failed"}`
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			switch {
			case strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()"):
				if strings.Contains(query, "matching_catalog_runs") {
					return "[" + childA + "]", nil
				}
				return "[" + childA + "," + childB + "]", nil
			case strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"("):
				return `[
					{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g1","run_id":"A","metric_name":"loss","sample_count":1,"finite_count":1,"latest_value":0.6},
					{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g1","run_id":"A","metric_name":"accuracy","sample_count":1,"finite_count":1,"latest_value":0.92},
					{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g2","run_id":"B","metric_name":"accuracy","sample_count":1,"finite_count":1,"latest_value":0.95}
				]`, nil
			case strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()"):
				return `[]`, nil
			default:
				return "", fmt.Errorf("unexpected catalog query: %s", query)
			}
		},
	}
	opts := expstore.ExperimentSearchOptions{
		Workspace: "workspace-a", Project: "fixture", Start: start, End: start.Add(time.Hour),
		MetricFilters: []expstore.MetricFilter{
			{MetricName: "loss", Field: "latest", Op: "<", Value: 0.7},
			{MetricName: "accuracy", Field: "latest", Op: ">=", Value: 0.93},
		},
	}
	strict, err := source.SearchCatalogExperiments(t.Context(), opts)
	if err != nil || len(strict.Experiments) != 0 {
		t.Fatalf("split-child conditions returned %+v, err=%v", strict.Experiments, err)
	}
	opts.MetricNames = []string{"loss"}
	opts.MetricFilters[1].Value = 0.90
	relaxed, err := source.SearchCatalogExperiments(t.Context(), opts)
	if err != nil || len(relaxed.Experiments) != 1 {
		t.Fatalf("same-child match returned %+v, err=%v", relaxed.Experiments, err)
	}
	summary := relaxed.Experiments[0]
	if summary.RunCount != 2 || summary.RunGroupCount != 2 || summary.LifecycleCounts["failed"] != 1 {
		t.Fatalf("summary excluded an eligible child: %+v", summary)
	}
}

func TestLocalAndCatalogExperimentWindowContract(t *testing.T) {
	ctx := t.Context()
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	store, _, err := expstore.Init(ctx, filepath.Join(t.TempDir(), "contract"),
		expstore.InitOptions{Name: "fixture", Project: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	children := []struct {
		id, state, team string
		metrics         map[string]float64
	}{
		{"a", "running", "blue", map[string]float64{"loss": 0.6, "accuracy": 0.92}},
		{"b", "failed", "red", map[string]float64{"accuracy": 0.95}},
		{"c", "running", "green", nil},
	}
	var catalogRows, metricRows []KustoMetricRow
	for _, child := range children {
		var rows []expstore.MetricRow
		for metric, value := range child.metrics {
			rows = append(rows, expstore.MetricRow{MetricName: metric, WallTime: new(start.UnixMicro()), Value: value})
			metricRows = append(metricRows, KustoMetricRow{
				WorkspaceID: "workspace-a", Project: "fixture", ExperimentID: "exp-a",
				RunGroupID: child.id, RunID: child.id, MetricName: metric,
				SampleCount: 1, FiniteCount: 1, LatestValue: new(value),
				FirstActivityAt: start.Format(time.RFC3339), LatestActivityAt: start.Format(time.RFC3339),
			})
		}
		file := expstore.MetricFileRecord{
			FileID: child.id, RunID: child.id, Path: child.id + ".parquet", Format: "parquet",
			SchemaVersion: expstore.MetricSchemaVersion, RowCount: int64(len(rows)), CreatedAt: start.Format(time.RFC3339),
		}
		record := expstore.RecordRunDataOptions{
			Run: expstore.RunRecord{
				RunID: child.id, Project: "fixture", ExperimentID: "exp-a", RunGroupID: child.id,
				State: child.state, CreatedAt: start.Format(time.RFC3339),
			},
			Tags: []expstore.TagRecord{{ScopeType: "run", ScopeID: child.id, Key: "team", Value: child.team}},
		}
		if len(rows) > 0 {
			record.MetricFiles = []expstore.MetricFileRecord{file}
			record.MetricSummaries = expstore.SummarizeMetricRows(file, rows)
			record.MetricRowsByFile = map[string][]expstore.MetricRow{child.id: rows}
		}
		_, err := store.RecordRunData(ctx, record)
		if err != nil {
			t.Fatal(err)
		}
		catalogRows = append(catalogRows, KustoMetricRow{
			WorkspaceID: "workspace-a", Project: "fixture", ExperimentID: "exp-a",
			RunGroupID: child.id, RunID: child.id, State: child.state, HasMetrics: len(rows) > 0,
			HasLifecycle: true, Tags: fmt.Sprintf(`{"team":%q}`, child.team),
			CreatedTime: start.Format(time.RFC3339), FirstActivityAt: start.Format(time.RFC3339),
			LatestActivityAt: start.Format(time.RFC3339),
		})
	}
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			rows := []KustoMetricRow{}
			switch {
			case strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()"):
				rows = catalogRows
			case strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"("):
				rows = metricRows
			case strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()"):
			default:
				return "", fmt.Errorf("unexpected catalog query: %s", query)
			}
			data, err := json.Marshal(rows)
			return string(data), err
		},
	}
	for _, test := range []struct {
		name         string
		accuracy     float64
		team         string
		wantMatching bool
	}{
		{"split children", 0.93, "", false},
		{"same child", 0.90, "", true},
		{"tag on another child", 0.90, "red", false},
		{"tag on matching child", 0.90, "blue", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			opts := expstore.ExperimentSearchOptions{
				Workspace: "workspace-a", Project: "fixture", Start: start, End: start.Add(time.Hour),
				MetricFilters: []expstore.MetricFilter{
					{MetricName: "loss", Field: "latest", Op: "<", Value: 0.7},
					{MetricName: "accuracy", Field: "latest", Op: ">=", Value: test.accuracy},
				},
			}
			if test.team != "" {
				opts.Tags = map[string]string{"team": test.team}
			}
			local, err := store.SearchExperiments(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			remote, err := source.SearchCatalogExperiments(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			if len(local.Experiments) != len(remote.Experiments) || (len(local.Experiments) == 1) != test.wantMatching {
				t.Fatalf("local experiments=%+v, catalog experiments=%+v", local.Experiments, remote.Experiments)
			}
			if test.wantMatching {
				left, right := local.Experiments[0], remote.Experiments[0]
				if left.RunCount != 3 || left.RunGroupCount != 3 ||
					!maps.Equal(left.StateCounts, map[string]int{"running": 2, "failed": 1}) ||
					!slices.Equal(left.MetricNames, []string{"accuracy", "loss"}) ||
					left.ExperimentID != right.ExperimentID || left.RunCount != right.RunCount ||
					left.RunGroupCount != right.RunGroupCount || left.LatestRunAt != right.LatestRunAt ||
					!maps.Equal(left.StateCounts, right.StateCounts) || !maps.Equal(left.LifecycleCounts, right.LifecycleCounts) ||
					!slices.Equal(left.MetricNames, right.MetricNames) {
					t.Fatalf("local summary=%+v, catalog summary=%+v", left, right)
				}
			}
		})
	}
}

func TestKustoCatalogRangeDoesNotFilterOnKnownPartialSamples(t *testing.T) {
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			switch {
			case strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()"):
				return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g","run_id":"A","first_activity_at":"2026-09-28T10:05:00Z","first_metric_at":"2026-09-28T10:05:00Z","latest_metric_at":"2026-09-28T10:25:00Z","latest_activity_at":"2026-09-28T10:25:00Z","has_metrics":true}]`, nil
			case strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"("):
				return `[
					{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g","run_id":"A","metric_name":"loss","sample_count":1,"finite_count":1,"latest_value":0.4,"first_activity_at":"2026-09-28T10:05:00Z","latest_activity_at":"2026-09-28T10:05:00Z"},
					{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g","run_id":"A","metric_name":"other","sample_count":2,"finite_count":2,"latest_value":1,"first_activity_at":"2026-09-28T10:05:00Z","latest_activity_at":"2026-09-28T10:25:00Z"}
				]`, nil
			case strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()"):
				return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g","run_id":"A","metric_name":"loss","first_activity_at":"2026-09-28T10:05:00Z","latest_activity_at":"2026-09-28T10:20:00Z","latest_value":0.9}]`, nil
			default:
				return "", fmt.Errorf("unexpected catalog query: %s", query)
			}
		},
	}
	opts := expstore.RunSearchOptions{Start: start, End: start.Add(time.Hour)}
	got, err := source.SearchCatalogRuns(t.Context(), opts)
	if err != nil || len(got.Runs) != 1 || len(got.Runs[0].Metrics) != 0 ||
		!strings.Contains(strings.Join(got.Warnings, " "), "window metric coverage is incomplete") {
		t.Fatalf("known partial coverage must retain membership without metrics: %+v, %v", got, err)
	}
	opts.MetricFilters = []expstore.MetricFilter{{MetricName: "loss", Field: "latest", Op: "<", Value: 0.5}}
	got, err = source.SearchCatalogRuns(t.Context(), opts)
	if err != nil || len(got.Runs) != 0 || len(got.Warnings) == 0 {
		t.Fatalf("known partial coverage satisfied an exact filter: %+v, %v", got, err)
	}
}

func TestKustoCatalogRangeRejectsCrossPageClusterAmbiguity(t *testing.T) {
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			if !strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()") {
				return `[]`, nil
			}
			// The catalog attaches an ambiguity bit even when the other cluster
			// lies beyond the page and neither record has a metric series.
			flag := strings.Index(query, "ambiguous_cluster")
			page := strings.Index(query, "| order by cursor_sort_at")
			if flag >= 0 && flag < page {
				return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_id":"shared","cluster":"a","created_time":"2026-09-28T10:20:00Z","has_lifecycle":true,"ambiguous_cluster":true},
				{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_id":"successor","cluster":"a","created_time":"2026-09-28T10:10:00Z","has_lifecycle":true}]`, nil
			}
			return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_id":"shared","cluster":"a","created_time":"2026-09-28T10:20:00Z","has_lifecycle":true},
			{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_id":"successor","cluster":"a","created_time":"2026-09-28T10:10:00Z","has_lifecycle":true}]`, nil
		},
	}
	got, err := source.SearchCatalogRuns(t.Context(), expstore.RunSearchOptions{Start: start, End: start.Add(time.Hour), Limit: 1})
	if err != nil || len(got.Runs) != 1 || got.Runs[0].RunID != "successor" ||
		!strings.Contains(strings.Join(got.Warnings, " "), "ambiguous run identities") {
		t.Fatalf("want unambiguous successor and a coverage warning, got %+v, %v", got, err)
	}
}

func TestKustoCatalogRangeCannotMaskMissingSamplesAcrossSourceStores(t *testing.T) {
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	var recovered bool
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			switch {
			case strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()"):
				return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_id":"shared","first_metric_at":"2026-09-28T10:05:00Z","latest_metric_at":"2026-09-28T10:25:00Z","has_metrics":true}]`, nil
			case strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"("):
				if recovered {
					return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_id":"shared","metric_name":"loss","sample_count":4,"finite_count":4,"latest_step":20,"max_step":20,"latest_value":0.1,"first_activity_at":"2026-09-28T10:05:00Z","latest_activity_at":"2026-09-28T10:25:00Z","store_bounds":"[{\"source_store_id\":\"healthy\",\"first_activity_at\":\"2026-09-28T10:05:00Z\",\"latest_activity_at\":\"2026-09-28T10:25:00Z\"},{\"source_store_id\":\"missing\",\"first_activity_at\":\"2026-09-28T10:10:00Z\",\"latest_activity_at\":\"2026-09-28T10:20:00Z\"}]"}]`, nil
				}
				return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_id":"shared","metric_name":"loss","sample_count":2,"finite_count":2,"latest_value":0.1,"first_activity_at":"2026-09-28T10:05:00Z","latest_activity_at":"2026-09-28T10:25:00Z","store_bounds":"[{\"source_store_id\":\"healthy\",\"first_activity_at\":\"2026-09-28T10:05:00Z\",\"latest_activity_at\":\"2026-09-28T10:25:00Z\"}]"}]`, nil
			case strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()"):
				return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_id":"shared","metric_name":"loss","source_store_id":"missing","first_activity_at":"2026-09-28T10:10:00Z","latest_activity_at":"2026-09-28T10:20:00Z"}]`, nil
			default:
				return "", fmt.Errorf("unexpected query: %s", query)
			}
		},
	}
	opts := expstore.RunSearchOptions{Start: start, End: start.Add(time.Hour)}
	got, err := source.SearchCatalogRuns(t.Context(), opts)
	if err != nil || len(got.Runs) != 1 || len(got.Runs[0].Metrics) != 0 ||
		!strings.Contains(strings.Join(got.Warnings, " "), "coverage is incomplete") {
		t.Fatalf("want admitted run without unverified cross-store metrics, got %+v, %v", got, err)
	}
	opts.MetricFilters = []expstore.MetricFilter{{MetricName: "loss", Field: "latest", Op: "<", Value: 0.2}}
	got, err = source.SearchCatalogRuns(t.Context(), opts)
	if err != nil || len(got.Runs) != 0 || len(got.Warnings) == 0 {
		t.Fatalf("incomplete stores must not match an exact window filter: %+v, %v", got, err)
	}
	recovered = true
	got, err = source.SearchCatalogRuns(t.Context(), opts)
	if err != nil || len(got.Warnings) != 0 || len(got.Runs) != 1 || len(got.Runs[0].Metrics) != 1 ||
		got.Runs[0].Metrics[0].LatestValue != 0.1 || got.Runs[0].Metrics[0].Count != 4 {
		t.Fatalf("verified stores should expose only their combined statistic: %+v, %v", got, err)
	}
}

func TestKustoCatalogRangeDoesNotAttachMetricsFromAnotherCluster(t *testing.T) {
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			switch {
			case strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()"):
				return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g","run_id":"a","cluster":"cluster-a","created_time":"2026-09-28T10:05:00Z","latest_activity_at":"2026-09-28T10:05:00Z"}]`, nil
			case strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"("):
				return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"g","run_id":"a","cluster":"cluster-b","metric_name":"loss","sample_count":1,"finite_count":1,"latest_value":0.1}]`, nil
			case strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()"):
				return `[]`, nil
			default:
				return "", fmt.Errorf("unexpected catalog query: %s", query)
			}
		},
	}
	got, err := source.SearchCatalogRuns(t.Context(), expstore.RunSearchOptions{
		Start: start, End: start.Add(time.Hour),
		MetricFilters: []expstore.MetricFilter{{MetricName: "loss", Field: "latest", Op: "<", Value: 0.5}},
	})
	if err != nil || len(got.Runs) != 0 || !strings.Contains(strings.Join(got.Warnings, " "), "cluster") {
		t.Fatalf("another cluster's metrics must not match this run: %+v, %v", got, err)
	}
}

func TestKustoFileRangeExperimentRequiresMetricNameAndValueOnSameChild(t *testing.T) {
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	source := evidenceFileSource(t, []KustoMetricRow{
		{WorkspaceID: "workspace-a", Project: "fixture", ExperimentID: "exp-a", RunGroupID: "g1", RunID: "a", MetricName: "loss", WallTime: start.Format(time.RFC3339), Value: 0.6},
		{WorkspaceID: "workspace-a", Project: "fixture", ExperimentID: "exp-a", RunGroupID: "g2", RunID: "b", MetricName: "accuracy", WallTime: start.Format(time.RFC3339), Value: 0.95},
	})
	source.AllowedProjects = []string{"fixture"}
	got, err := source.SearchCatalogExperiments(t.Context(), expstore.ExperimentSearchOptions{
		Workspace: "workspace-a", Project: "fixture", Start: start, End: start.Add(time.Hour),
		MetricNames:   []string{"loss"},
		MetricFilters: []expstore.MetricFilter{{MetricName: "accuracy", Field: "latest", Op: ">", Value: 0.9}},
	})
	if err != nil || len(got.Experiments) != 0 {
		t.Fatalf("split-child conditions returned %d experiments, want 0 (err=%v)", len(got.Experiments), err)
	}
}

func TestFilterKustoRowsTimeRangeUsesAnyLifecycleTimestampAndHalfOpenEnd(t *testing.T) {
	start := time.Date(2026, 9, 18, 18, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	rows, warnings := filterKustoRowsTimeRange([]KustoMetricRow{
		{WallTime: start.Add(-time.Minute).Format(time.RFC3339), CompletionTime: start.Format(time.RFC3339)},
		{WallTime: end.Add(-time.Second).Format(time.RFC3339)},
		{WallTime: end.Format(time.RFC3339)},
		{WallTime: "not-a-timestamp"},
	}, start, end)
	if len(rows) != 2 {
		t.Fatalf("range selected %d rows, want lifecycle and in-range wall-time membership", len(rows))
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "without a parseable timestamp") {
		t.Fatalf("missing timestamp diagnostic = %v", warnings)
	}
}

func TestFilterKustoRowsTimeRangeKeepsSpanningActivity(t *testing.T) {
	start := time.Date(2026, 9, 18, 18, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	rows := []KustoMetricRow{
		{RunID: "spanning", FirstActivityAt: "2026-09-18T17:00:00Z", LatestActivityAt: "2026-09-18T20:00:00Z", WallTime: "2026-09-18T20:00:00Z"},
		{RunID: "ends-at-start", FirstActivityAt: "2026-09-18T17:00:00Z", LatestActivityAt: "2026-09-18T18:00:00Z"},
		{RunID: "starts-at-end", FirstActivityAt: "2026-09-18T19:00:00Z", LatestActivityAt: "2026-09-18T20:00:00Z"},
		{RunID: "point-at-start", FirstActivityAt: "2026-09-18T18:00:00Z"},
		{RunID: "point-at-end", LatestActivityAt: "2026-09-18T19:00:00Z"},
		{RunID: "metric-point", FirstMetricAt: "2026-09-18T18:15:00Z"},
		{RunID: "observation-point", LatestObservationAt: "2026-09-18T18:30:00Z"},
		{RunID: "before", FirstActivityAt: "2026-09-18T17:00:00Z", LatestActivityAt: "2026-09-18T17:30:00Z"},
		{RunID: "invalid", FirstActivityAt: "invalid", LatestActivityAt: "invalid"},
	}
	filtered, warnings := filterKustoRowsTimeRange(rows, start, end)
	if len(filtered) != 5 || filtered[0].RunID != "spanning" || filtered[1].RunID != "ends-at-start" ||
		filtered[2].RunID != "point-at-start" || filtered[3].RunID != "metric-point" || filtered[4].RunID != "observation-point" {
		t.Fatalf("activity overlap and half-open boundaries returned %+v", filtered)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "1 rows without a parseable timestamp") {
		t.Fatalf("invalid timestamp warning = %v", warnings)
	}
}

func TestKustoCatalogRangeDistinguishesLifecycleSpanFromMetricEnvelope(t *testing.T) {
	start := time.Date(2026, 9, 18, 18, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			if strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()") {
				return `[
					{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_id":"spanning","first_activity_at":"2026-09-18T17:00:00Z","latest_activity_at":"2026-09-18T20:00:00Z","pod_start_time":"2026-09-18T17:00:00Z","latest_observation_at":"2026-09-18T20:00:00Z","state":"running","has_lifecycle":true},
					{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_id":"gap","first_activity_at":"2026-09-18T17:00:00Z","latest_activity_at":"2026-09-18T20:00:00Z","first_metric_at":"2026-09-18T17:00:00Z","latest_metric_at":"2026-09-18T20:00:00Z","has_metrics":true},
					{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_id":"missing-evidence","first_activity_at":"2026-09-18T18:15:00Z","first_metric_at":"2026-09-18T18:15:00Z","latest_metric_at":"2026-09-18T18:15:00Z","has_metrics":true}
				]`, nil
			}
			return `[]`, nil
		},
	}
	result, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Workspace: "workspace-a", Start: start, End: end, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Runs) != 2 || result.Runs[0].RunID != "missing-evidence" || result.Runs[1].RunID != "spanning" {
		t.Fatalf("window must keep the known point and lifecycle span, but not the two-point envelope: %+v", result.Runs)
	}
	if !strings.Contains(strings.Join(result.Warnings, " "), "window metric coverage is incomplete") {
		t.Fatalf("missing original samples must be distinct from an empty window: %+v", result.Warnings)
	}
}

func TestKustoCatalogAndSeriesKeepDuplicateRunIDsProjectScoped(t *testing.T) {
	source := KustoSource{
		WorkspaceID:     "workspace-a",
		AllowedProjects: []string{"project-a", "project-b"},
		NativeQuery: func(_ context.Context, query string) (string, error) {
			if strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()") {
				return `[
					{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_id":"shared-run","first_activity_at":"2026-09-18T18:00:00Z","state":"running","has_lifecycle":true},
					{"workspace_id":"workspace-a","project":"project-b","experiment_id":"experiment-b","run_id":"shared-run","first_activity_at":"2026-09-18T18:01:00Z","state":"queued","has_lifecycle":true}
				]`, nil
			}

			return `[
				{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_id":"shared-run","metric_name":"loss","latest_step":1,"latest_value":2},
				{"workspace_id":"workspace-a","project":"project-b","experiment_id":"experiment-b","run_id":"shared-run","metric_name":"accuracy","latest_step":1,"latest_value":3}
			]`, nil
		},
	}
	runs, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{Workspace: "workspace-a", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs.Runs) != 2 || runs.Runs[0].Project == runs.Runs[1].Project {
		t.Fatalf("duplicate run IDs were collapsed across projects: %+v", runs.Runs)
	}
	for _, run := range runs.Runs {
		if len(run.MetricNames) != 1 {
			t.Fatalf("project metrics were combined for %+v", run)
		}
	}

	query, err := source.buildKustoSeriesQuery(context.Background(), SeriesOptions{
		Workspace: "workspace-a", Project: "project-b", Target: "experiment-b",
		RunID: "shared-run", Metric: "accuracy", MaxPoints: 100,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(query, `'project-b'`) || strings.Contains(query, `'project-a'`) {
		t.Fatalf("series query was not project scoped:\n%s", query)
	}

	detail, err := (KustoSource{
		WorkspaceID: "workspace-a", Project: "project-a",
		AllowedProjects: []string{"project-a", "project-b"},
		NativeQuery: func(_ context.Context, _ string) (string, error) {
			return `[{"workspace_id":"workspace-a","project":"project-b","experiment_id":"experiment-b","run_id":"shared-run","metric_name":"accuracy","step":1,"wall_time":"2026-09-18T18:01:00Z","value":3}]`, nil
		},
	}).BuildTypedSeries(context.Background(), SeriesOptions{
		Workspace: "workspace-a", Project: "project-b", Target: "experiment-b",
		RunID: "shared-run", Metric: "accuracy", MaxPoints: 100,
	})
	if err != nil || !detail.Chart.HasData {
		t.Fatalf("request-scoped project series detail=%+v err=%v", detail, err)
	}
}

func TestKustoCatalogRejectsOutOfScopeResponseRows(t *testing.T) {
	source := KustoSource{
		WorkspaceID: "workspace-a", AllowedProjects: []string{"project-a"},
		NativeQuery: func(_ context.Context, _ string) (string, error) {
			return `[{"workspace_id":"workspace-b","project":"project-a","run_id":"run-a","latest_activity_at":"2026-09-18T12:00:00Z"}]`, nil
		},
	}
	if _, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Workspace: "workspace-a", Limit: 10,
	}); err == nil || !strings.Contains(err.Error(), "outside configured scope") {
		t.Fatalf("out-of-scope catalog row error = %v", err)
	}
}

func TestCatalogExperimentSummariesKeepProjectsDistinct(t *testing.T) {
	runs := []expstore.RunSearchRun{
		{RunRecord: expstore.RunRecord{Project: "project-a", ExperimentID: "shared", RunID: "run-a"}},
		{RunRecord: expstore.RunRecord{Project: "project-b", ExperimentID: "shared", RunID: "run-b"}},
	}
	summaries := catalogExperimentSummaries(nil, runs, "kusto")
	if len(summaries) != 2 {
		t.Fatalf("same experiment ID across projects was merged: %+v", summaries)
	}
	projects := map[string]bool{}
	for _, summary := range summaries {
		projects[summary.Project] = true
	}
	if !projects["project-a"] || !projects["project-b"] {
		t.Fatalf("project-scoped summaries=%+v", summaries)
	}
}

func TestCatalogRunQueryMatchesExperimentID(t *testing.T) {
	run := expstore.RunSearchRun{RunRecord: expstore.RunRecord{
		RunID: "run-a", Project: "project-a", ExperimentID: "experiment-search-target",
	}}
	if !kustoRunSearchMatches(run, expstore.RunSearchOptions{Query: "search-target"}) {
		t.Fatalf("experiment ID query did not match run: %+v", run)
	}
}

func TestCatalogLatestMetricFilterUsesKnownLatestValue(t *testing.T) {
	summary := expstore.MetricSummaryRecord{
		MetricName: "train/loss", LatestValue: 0.25, UpdatedAt: "2026-09-18T18:10:00Z",
	}
	if !kustoMetricFilterMatches([]expstore.MetricSummaryRecord{summary}, expstore.MetricFilter{
		MetricName: "train/loss", Field: "latest", Op: "<", Value: 0.5,
	}) {
		t.Fatalf("known catalog latest value was treated as unavailable: %+v", summary)
	}
}

func TestKustoCatalogOrderingMatchesCursorOrdering(t *testing.T) {
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			if strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()") {
				return `[]`, nil
			}
			return `[
				{"workspace_id":"workspace-a","project":"project-b","experiment_id":"experiment-a","run_id":"run-a","created_time":"2026-09-18T12:00:00Z","latest_activity_at":"2026-09-18T12:00:00Z","state":"succeeded","has_lifecycle":true},
				{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-z","run_id":"run-z","created_time":"2026-09-18T12:00:00Z","latest_activity_at":"2026-09-18T12:00:00Z","state":"succeeded","has_lifecycle":true}
			]`, nil
		},
	}
	runs, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Workspace: "workspace-a", Limit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs.Runs) != 1 || runs.Runs[0].Project != "project-a" {
		t.Fatalf("run truncation order diverged from cursor order: %+v", runs.Runs)
	}
	experiments, err := source.SearchCatalogExperiments(context.Background(), expstore.ExperimentSearchOptions{
		Workspace: "workspace-a", Limit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(experiments.Experiments) != 1 || experiments.Experiments[0].Project != "project-a" {
		t.Fatalf("experiment truncation order diverged from cursor order: %+v", experiments.Experiments)
	}
}

func TestKustoCatalogOrderingUsesChronologicalTimestamps(t *testing.T) {
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			if strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()") {
				return `[]`, nil
			}
			return `[
				{"workspace_id":"workspace-a","project":"project-a","experiment_id":"whole","run_id":"whole","created_time":"2026-09-18T12:00:00Z","latest_activity_at":"2026-09-18T12:00:00Z","state":"succeeded","has_lifecycle":true},
				{"workspace_id":"workspace-a","project":"project-a","experiment_id":"fractional","run_id":"fractional","created_time":"2026-09-18T12:00:00.5Z","latest_activity_at":"2026-09-18T12:00:00.5Z","state":"succeeded","has_lifecycle":true}
			]`, nil
		},
	}
	runs, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Workspace: "workspace-a", Limit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs.Runs) != 1 || runs.Runs[0].RunID != "fractional" {
		t.Fatalf("run truncation was not chronological: %+v", runs.Runs)
	}
	experiments, err := source.SearchCatalogExperiments(context.Background(), expstore.ExperimentSearchOptions{
		Workspace: "workspace-a", Limit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(experiments.Experiments) != 1 || experiments.Experiments[0].ExperimentID != "fractional" {
		t.Fatalf("experiment truncation was not chronological: %+v", experiments.Experiments)
	}
}

func TestKustoCatalogRunListingUsesExactExperimentPredicate(t *testing.T) {
	var runQuery string
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			if strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()") {
				return `[]`, nil
			}
			runQuery = query
			return `[]`, nil
		},
	}
	_, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Workspace: "workspace-a", Target: "experiment-a", ExactExperimentID: "experiment-a", Limit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(runQuery, "| where experiment_id == 'experiment-a'") ||
		strings.Contains(runQuery, "run_group_id == 'experiment-a'") {
		t.Fatalf("run listing did not use an exact experiment predicate:\n%s", runQuery)
	}
}

func TestKustoCatalogRunIdentityIncludesExperiment(t *testing.T) {
	runRows := []KustoMetricRow{
		{Project: "project-a", ExperimentID: "experiment-a", RunID: "shared", State: "succeeded"},
		{Project: "project-a", ExperimentID: "experiment-b", RunID: "shared", State: "succeeded"},
	}
	metricRows := []KustoMetricRow{
		{Project: "project-a", ExperimentID: "experiment-a", RunID: "shared", MetricName: "loss-a", LatestValue: catalogFloat64Pointer(1)},
		{Project: "project-a", ExperimentID: "experiment-b", RunID: "shared", MetricName: "loss-b", LatestValue: catalogFloat64Pointer(2)},
	}
	runs := catalogRunSearchRuns(runRows, catalogMetricRows{listed: metricRows}, expstore.RunSearchOptions{})
	if len(runs) != 2 {
		t.Fatalf("same project/run ID across experiments was collapsed: %+v", runs)
	}
	for _, run := range runs {
		if len(run.MetricNames) != 1 || run.MetricNames[0] != "loss-"+strings.TrimPrefix(run.ExperimentID, "experiment-") {
			t.Fatalf("metrics crossed experiment identity: %+v", run)
		}
	}
}

func TestKustoCatalogMetricEnrichmentScopesExactRunIdentities(t *testing.T) {
	var metricQuery string
	source := KustoSource{
		WorkspaceID: "workspace-a", AllowedProjects: []string{"project-a"},
		NativeQuery: func(_ context.Context, query string) (string, error) {
			if strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()") {
				return `[{"workspace_id":"workspace-a","project":"project-a","experiment_id":"older-experiment","run_id":"shared-run","created_time":"2026-09-01T00:00:00Z","latest_activity_at":"2026-09-01T00:00:00Z","state":"succeeded","has_metrics":true,"has_lifecycle":true}]`, nil
			}
			metricQuery = query
			return `[{"workspace_id":"workspace-a","project":"project-a","experiment_id":"older-experiment","run_id":"shared-run","metric_name":"loss","latest_step":10,"latest_value":0.25}]`, nil
		},
	}
	result, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Workspace: "workspace-a", Project: "project-a", ExactExperimentID: "older-experiment",
		ExactRunID: "shared-run", Limit: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	identityKey := `["workspace-a","project-a","older-experiment","","shared-run"]`
	identityFilter := "in (retained_keys)"
	if !strings.Contains(metricQuery, identityKey) || !strings.Contains(metricQuery, identityFilter) ||
		strings.Index(metricQuery, identityFilter) > strings.Index(metricQuery, "| top 1001 by latest_activity_at desc") {
		t.Fatalf("metric enrichment was not identity-scoped before its cutoff:\n%s", metricQuery)
	}
	if len(result.Runs) != 1 || len(result.Runs[0].Metrics) != 1 {
		t.Fatalf("exact older run lost metric enrichment: %+v", result.Runs)
	}
}

func TestKustoCatalogGroupsKeepTheirOwnMetricsAndCursor(t *testing.T) {
	const at = "2026-09-01T10:00:00Z"
	a := `{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_group_id":"group-a","run_id":"shared","created_time":"` + at + `","state":"succeeded","has_metrics":true}`
	b := strings.ReplaceAll(a, "group-a", "group-b")
	metricA := `{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_group_id":"group-a","run_id":"shared","metric_name":"loss","latest_value":0.5}`
	metricB := strings.NewReplacer("group-a", "group-b", "0.5", "0.7").Replace(metricA)
	var queries []string
	source := KustoSource{
		WorkspaceID: "workspace-a", AllowedProjects: []string{"project-a"},
		NativeQuery: func(_ context.Context, query string) (string, error) {
			queries = append(queries, query)
			if strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()") {
				if strings.Contains(query, "strcmp(run_group_id, 'group-a') > 0") {
					return "[" + b + "]", nil
				}
				return "[" + a + "," + b + "]", nil
			}
			return "[" + metricA + "," + metricB + "]", nil
		},
	}
	opts := expstore.RunSearchOptions{
		Workspace: "workspace-a", Project: "project-a", ExactExperimentID: "experiment-a", Limit: 1,
	}
	first, err := source.SearchCatalogRuns(t.Context(), opts)
	if err != nil || len(first.Runs) != 1 || !first.Truncated ||
		first.Runs[0].RunGroupID != "group-a" || len(first.Runs[0].Metrics) != 1 || first.Runs[0].Metrics[0].LatestValue != 0.5 {
		t.Fatalf("group A page = %+v, %v", first, err)
	}
	group := "group-a"
	opts.CursorAt, opts.CursorID, opts.CursorRunGroupID = at, "project-a\x00shared", &group
	second, err := source.SearchCatalogRuns(t.Context(), opts)
	if err != nil || len(second.Runs) != 1 || second.Truncated ||
		second.Runs[0].RunGroupID != "group-b" || len(second.Runs[0].Metrics) != 1 || second.Runs[0].Metrics[0].LatestValue != 0.7 {
		t.Fatalf("group B page = %+v, %v", second, err)
	}
	group = "group-b"
	opts.CursorAt, opts.CursorID, opts.CursorRunGroupID = "", "", nil
	opts.ExactRunID, opts.ExactRunGroupID, opts.ExactRead = "shared", &group, true
	queries = nil
	exact, err := source.SearchCatalogRuns(t.Context(), opts)
	if err != nil || len(exact.Runs) != 1 || len(exact.Runs[0].Metrics) != 1 || exact.Runs[0].Metrics[0].LatestValue != 0.7 {
		t.Fatalf("exact group B = %+v, %v", exact, err)
	}
	if len(queries) != 2 || !strings.Contains(queries[0], "| where run_group_id == 'group-b'") ||
		!strings.Contains(queries[1], "and run_group_id == 'group-b')") || strings.Contains(strings.Join(queries, "\n"), "ago(") {
		t.Fatalf("exact identity was not scoped before querying metrics: %v", queries)
	}
}

func TestKustoFileCatalogExactExperimentFiltersBeforeLimit(t *testing.T) {
	base := time.Date(2026, 9, 18, 18, 0, 0, 0, time.UTC)
	rows := make([]KustoMetricRow, 0, 1001)
	for i := range 1000 {
		rows = append(rows, KustoMetricRow{
			Project: "project-a", ExperimentID: "other-experiment",
			RunGroupID: "requested-experiment", RunID: fmt.Sprintf("wrong-%04d", i),
			MetricName: "loss", Step: int64(i), WallTime: base.Add(-time.Duration(i) * time.Second).Format(time.RFC3339Nano),
			Value: 1,
		})
	}
	rows = append(rows, KustoMetricRow{
		Project: "project-a", ExperimentID: "requested-experiment", RunID: "actual-run",
		MetricName: "loss", Step: 1, WallTime: base.Add(-time.Hour).Format(time.RFC3339Nano), Value: 0.25,
	})
	result, err := (KustoSource{MetricsFile: "configured.json", Metrics: rows}).SearchCatalogRuns(
		context.Background(),
		expstore.RunSearchOptions{
			Project: "project-a", Target: "requested-experiment",
			ExactExperimentID: "requested-experiment", Limit: 1,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Runs) != 1 || result.Runs[0].RunID != "actual-run" {
		t.Fatalf("exact experiment run was displaced by run-group collisions: %+v", result.Runs)
	}
}

func TestKustoLegacyMetricEvaluatorSupportsAllStatistics(t *testing.T) {
	step1, step9 := int64(1), int64(9)
	summary := expstore.MetricSummaryRecord{
		MetricName: "loss", Count: 10, FiniteCount: 8, NonFiniteCount: 2,
		MinValue: 0.25, MaxValue: 4, LatestValue: 1,
		MinStep: &step1, MaxStep: &step9, LatestStep: &step9,
	}
	tests := []struct {
		field string
		want  float64
	}{
		{"min", 0.25}, {"max", 4}, {"count", 10}, {"finite_count", 8},
		{"non_finite_count", 2}, {"latest", 1}, {"min_step", 1}, {"max_step", 9}, {"latest_step", 9},
	}
	for _, test := range tests {
		got, ok := kustoMetricFilterSummaryValue(summary, test.field)
		if !ok || got != test.want {
			t.Fatalf("%s = %v, %v; want %v, true", test.field, got, ok, test.want)
		}
	}
}

func TestKustoCatalogMinStepAppliesBeforeLifecycleFilter(t *testing.T) {
	maxStep := int64(5)
	runRows := []KustoMetricRow{{
		Project: "project-a", ExperimentID: "experiment-a", RunID: "run-a", State: "succeeded",
	}}
	metricRows := []KustoMetricRow{{
		Project: "project-a", ExperimentID: "experiment-a", RunID: "run-a",
		MetricName: "loss", MaxStep: &maxStep, LatestStep: &maxStep, LatestValue: catalogFloat64Pointer(1),
	}}
	required := int64(10)
	runs := catalogRunSearchRuns(runRows, catalogMetricRows{listed: metricRows}, expstore.RunSearchOptions{
		Lifecycle: "succeeded", MinStep: &required,
	})
	if len(runs) != 0 {
		t.Fatalf("run below MinStep passed succeeded lifecycle filter: %+v", runs)
	}
	allRuns := catalogRunSearchRuns(runRows, catalogMetricRows{listed: metricRows}, expstore.RunSearchOptions{MinStep: &required})
	if len(allRuns) != 1 || allRuns[0].LifecycleState != "incomplete" || allRuns[0].Successful {
		t.Fatalf("MinStep did not reclassify typed run before filtering: %+v", allRuns)
	}
}

func TestKustoCatalogLatestFilterKeepsSucceededRun(t *testing.T) {
	latestStep := int64(10)
	runRows := []KustoMetricRow{{
		Project: "project-a", ExperimentID: "experiment-a", RunID: "run-a", State: "succeeded",
	}}
	metricRows := []KustoMetricRow{{
		Project: "project-a", ExperimentID: "experiment-a", RunID: "run-a",
		MetricName: "loss", LatestStep: &latestStep, LatestValue: catalogFloat64Pointer(0.25),
	}}
	runs := catalogRunSearchRuns(runRows, catalogMetricRows{listed: metricRows}, expstore.RunSearchOptions{
		Lifecycle: "succeeded",
		MetricFilters: []expstore.MetricFilter{{
			MetricName: "loss", Field: "latest", Op: "<", Value: 0.5,
		}},
	})
	if len(runs) != 1 || runs[0].LifecycleState != "succeeded" || !runs[0].Successful {
		t.Fatalf("authoritative catalog latest filter removed succeeded run: %+v", runs)
	}
}

func TestKustoCatalogMetricNameDoesNotHideFilterOrMinStepMetrics(t *testing.T) {
	maxLossStep, maxAccuracyStep := int64(1), int64(20)
	source := KustoSource{
		WorkspaceID: "workspace-a", AllowedProjects: []string{"project-a"},
		NativeQuery: func(_ context.Context, query string) (string, error) {
			if strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()") {
				return `[{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_id":"run-a","created_time":"2026-09-18T18:00:00Z","latest_activity_at":"2026-09-18T18:10:00Z","state":"succeeded","has_metrics":true,"has_lifecycle":true}]`, nil
			}
			rows := []KustoMetricRow{{
				WorkspaceID: "workspace-a", Project: "project-a", ExperimentID: "experiment-a",
				RunID: "run-a", MetricName: "loss", MaxStep: &maxLossStep, LatestStep: &maxLossStep,
				LatestValue: catalogFloat64Pointer(1),
			}}
			if !strings.Contains(query, "metric_name in ('loss')") {
				rows = append(rows, KustoMetricRow{
					WorkspaceID: "workspace-a", Project: "project-a", ExperimentID: "experiment-a",
					RunID: "run-a", MetricName: "accuracy", MaxStep: &maxAccuracyStep, LatestStep: &maxAccuracyStep,
					LatestValue: catalogFloat64Pointer(0.9),
				})
			}
			raw, err := json.Marshal(rows)
			return string(raw), err
		},
	}
	minStep := int64(10)
	result, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Workspace: "workspace-a", Project: "project-a", Limit: 10,
		MetricNames: []string{"loss"}, MinStep: &minStep,
		MetricFilters: []expstore.MetricFilter{{
			MetricName: "accuracy", Field: "latest", Op: ">", Value: 0.8,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Runs) != 1 || len(result.Runs[0].MetricNames) != 2 {
		t.Fatalf("combined metric filters lost enrichment: %+v", result.Runs)
	}
}

func TestKustoFileCatalogPaginationAppliesCursorBeforeLimit(t *testing.T) {
	base := time.Date(2026, 9, 18, 18, 0, 0, 0, time.UTC)
	runRows := make([]KustoMetricRow, 0, 1001)
	experimentRows := make([]KustoMetricRow, 0, 1001)
	for i := range 1001 {
		at := base.Add(-time.Duration(i) * time.Second).Format(time.RFC3339Nano)
		runRows = append(runRows, KustoMetricRow{
			Project: "project-a", ExperimentID: "experiment-a", RunID: fmt.Sprintf("run-%04d", i),
			MetricName: "loss", Step: int64(i), WallTime: at, Value: float64(i),
		})
		experimentRows = append(experimentRows, KustoMetricRow{
			Project: "project-a", ExperimentID: fmt.Sprintf("experiment-%04d", i), RunID: fmt.Sprintf("run-%04d", i),
			MetricName: "loss", Step: int64(i), WallTime: at, Value: float64(i),
		})
	}

	runSource := KustoSource{MetricsFile: "configured.json", Metrics: runRows}
	firstRuns, err := runSource.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Project: "project-a", Target: "experiment-a", ExactExperimentID: "experiment-a", Limit: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(firstRuns.Runs) != 1000 || !firstRuns.Truncated {
		t.Fatalf("first run page count=%d truncated=%v", len(firstRuns.Runs), firstRuns.Truncated)
	}
	lastRun := firstRuns.Runs[len(firstRuns.Runs)-1]
	secondRuns, err := runSource.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Project: "project-a", Target: "experiment-a", ExactExperimentID: "experiment-a", Limit: 1000,
		CursorAt: lastRun.CreatedAt, CursorID: lastRun.Project + "\x00" + lastRun.RunID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(secondRuns.Runs) != 1 || secondRuns.Runs[0].RunID != "run-1000" {
		t.Fatalf("second run page=%+v", secondRuns.Runs)
	}

	experimentSource := KustoSource{MetricsFile: "configured.json", Metrics: experimentRows}
	firstExperiments, err := experimentSource.SearchCatalogExperiments(context.Background(), expstore.ExperimentSearchOptions{
		Project: "project-a", Limit: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(firstExperiments.Experiments) != 1000 || !firstExperiments.Truncated {
		t.Fatalf("first experiment page count=%d truncated=%v", len(firstExperiments.Experiments), firstExperiments.Truncated)
	}
	lastExperiment := firstExperiments.Experiments[len(firstExperiments.Experiments)-1]
	secondExperiments, err := experimentSource.SearchCatalogExperiments(context.Background(), expstore.ExperimentSearchOptions{
		Project: "project-a", Limit: 1000, CursorAt: lastExperiment.LatestRunAt,
		CursorID: lastExperiment.Project + "\x00" + lastExperiment.ExperimentID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(secondExperiments.Experiments) != 1 ||
		secondExperiments.Experiments[0].ExperimentID != "experiment-1000" {
		t.Fatalf("second experiment page=%+v", secondExperiments.Experiments)
	}
}

func catalogFloat64Pointer(value float64) *float64 {
	return &value
}

func TestKustoCatalogExactRunAndUnsupportedStatistics(t *testing.T) {
	var query string
	calls := 0
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, generated string) (string, error) {
			calls++
			query = generated
			return `[]`, nil
		},
	}
	if _, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Workspace: "workspace-a", ExactRunID: "needle", Limit: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(query, "run_id in ('needle')") ||
		strings.Contains(query, "experiment_id == 'needle' or") {
		t.Fatalf("exact run query was not source-filtered:\n%s", query)
	}
	calls = 0
	_, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Workspace: "workspace-a", Limit: 10,
		MetricFilters: []expstore.MetricFilter{{
			MetricName: "train/loss", Field: "count", Op: ">", Value: 0,
		}},
	})
	if !errors.Is(err, expstore.ErrInvalidArgument) || calls != 0 {
		t.Fatalf("unsupported statistic err=%v calls=%d", err, calls)
	}
}

func TestKustoCatalogRejectsMalformedSinceBeforeQuery(t *testing.T) {
	calls := 0
	source := KustoSource{
		AllowedProjects: []string{"project-a"},
		NativeQuery: func(_ context.Context, _ string) (string, error) {
			calls++
			return `[]`, nil
		},
	}
	_, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Project: "project-a", Since: "last Tuesday", Limit: 10,
	})
	if !errors.Is(err, expstore.ErrInvalidArgument) || calls != 0 {
		t.Fatalf("malformed since err=%v calls=%d", err, calls)
	}
}

func TestKustoCatalogRunCursorFiltersAtSource(t *testing.T) {
	var query string
	source := KustoSource{
		WorkspaceID:     "workspace-a",
		AllowedProjects: []string{"project-a"},
		NativeQuery: func(_ context.Context, generated string) (string, error) {
			query = generated
			return `[]`, nil
		},
	}

	_, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Workspace: "workspace-a", Target: "experiment-a", Limit: 1000,
		CursorAt: "2026-09-18T18:10:00Z", CursorID: "project-a\x00run-1000",
	})
	if err != nil {
		t.Fatal(err)
	}
	cursor := strings.Index(query, "| where cursor_sort_at <")
	take := strings.Index(query, "| take 1000")
	if cursor < 0 || take < 0 || cursor > take {
		t.Fatalf("cursor was not applied before the source limit:\n%s", query)
	}
}

func TestKustoCatalogRunSearchScansPastFilteredSourcePage(t *testing.T) {
	firstPage := make([]map[string]any, 0, 1000)
	for i := range 1000 {
		firstPage = append(firstPage, map[string]any{
			"workspace_id": "workspace-a", "project": "project-a", "experiment_id": "experiment-a",
			"run_id": fmt.Sprintf("run-%04d", i), "created_time": fmt.Sprintf("2026-09-18T%02d:%02d:00Z", 23-(i/60)%24, i%60),
			"latest_activity_at": "2026-09-18T23:00:00Z", "state": "queued", "has_lifecycle": true,
		})
	}
	firstRaw, err := json.Marshal(firstPage)
	if err != nil {
		t.Fatal(err)
	}
	runCalls := 0
	source := KustoSource{
		WorkspaceID: "workspace-a", AllowedProjects: []string{"project-a"},
		NativeQuery: func(_ context.Context, query string) (string, error) {
			if strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()") {
				return `[]`, nil
			}
			runCalls++
			if runCalls == 1 {
				return string(firstRaw), nil
			}
			if !strings.Contains(query, "| where cursor_sort_at <") {
				t.Fatalf("second source page omitted cursor:\n%s", query)
			}
			return `[{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_id":"older-match","created_time":"2026-09-17T00:00:00Z","latest_activity_at":"2026-09-17T00:00:00Z","state":"succeeded","has_lifecycle":true}]`, nil
		},
	}
	result, err := source.SearchCatalogRuns(context.Background(), expstore.RunSearchOptions{
		Workspace: "workspace-a", Target: "experiment-a", Lifecycle: "succeeded", Limit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if runCalls != 2 || len(result.Runs) != 1 || result.Runs[0].RunID != "older-match" {
		t.Fatalf("runCalls=%d result=%+v", runCalls, result)
	}
}

func TestKustoCatalogExperimentSearchScansPastFilteredSourcePage(t *testing.T) {
	firstPage := make([]map[string]any, 0, 1000)
	for i := range 1000 {
		firstPage = append(firstPage, map[string]any{
			"workspace_id": "workspace-a", "project": "project-a",
			"experiment_id": fmt.Sprintf("experiment-%04d", i), "run_id": fmt.Sprintf("run-%04d", i),
			"latest_activity_at": "2026-09-18T23:00:00Z", "state": "succeeded", "has_lifecycle": true,
		})
	}
	firstRaw, err := json.Marshal(firstPage)
	if err != nil {
		t.Fatal(err)
	}
	runCalls := 0
	source := KustoSource{
		WorkspaceID: "workspace-a", AllowedProjects: []string{"project-a"},
		NativeQuery: func(_ context.Context, query string) (string, error) {
			if strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()") {
				return `[]`, nil
			}
			runCalls++
			if runCalls == 1 {
				return string(firstRaw), nil
			}
			if !strings.Contains(query, "| where experiment_cursor_at <") {
				t.Fatalf("second experiment page omitted cursor:\n%s", query)
			}
			return `[{"workspace_id":"workspace-a","project":"project-a","experiment_id":"needle-experiment","run_id":"older-match","latest_activity_at":"2026-09-17T00:00:00Z","state":"succeeded","has_lifecycle":true}]`, nil
		},
	}
	result, err := source.SearchCatalogExperiments(context.Background(), expstore.ExperimentSearchOptions{
		Workspace: "workspace-a", Query: "needle", Limit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if runCalls != 2 || len(result.Experiments) != 1 ||
		result.Experiments[0].ExperimentID != "needle-experiment" {
		t.Fatalf("runCalls=%d result=%+v", runCalls, result)
	}
}

func TestKustoCatalogRangeContinuesAfterWindowVerificationEmptiesPage(t *testing.T) {
	firstPage := make([]map[string]any, 1000)
	for i := range firstPage {
		firstPage[i] = map[string]any{
			"workspace_id": "workspace-a", "project": "fixture", "experiment_id": fmt.Sprintf("exp-%04d", i),
			"run_id": fmt.Sprintf("run-%04d", i), "created_time": "2026-09-28T12:00:00Z",
			"latest_activity_at": "2026-09-28T12:00:00Z",
		}
	}
	firstPage[0]["first_activity_at"] = "2026-09-28T10:05:00Z"
	firstPage[0]["ambiguous_cluster"] = true
	firstRaw, err := json.Marshal(firstPage)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	for _, resource := range []string{"runs", "experiments"} {
		t.Run(resource, func(t *testing.T) {
			calls := 0
			source := KustoSource{
				WorkspaceID: "workspace-a",
				NativeQuery: func(_ context.Context, query string) (string, error) {
					if strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"(") ||
						strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()") {
						return `[]`, nil
					}
					calls++
					if calls == 1 {
						return string(firstRaw), nil
					}
					if !strings.Contains(query, "_at < todatetime('2026-09-28T12:00:00Z')") || !strings.Contains(query, "0999'") {
						t.Fatalf("next source page did not advance past the last raw candidate: %s", query)
					}
					return `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"matching","run_id":"matching","created_time":"2026-09-28T10:05:00Z","latest_activity_at":"2026-09-28T10:05:00Z","state":"running"}]`, nil
				},
			}
			var got int
			var incomplete, truncated bool
			var warnings []string
			if resource == "runs" {
				result, err := source.SearchCatalogRuns(t.Context(), expstore.RunSearchOptions{Start: start, End: end, Limit: 1})
				if err != nil {
					t.Fatal(err)
				}
				got = len(result.Runs)
				incomplete, truncated, warnings = result.WindowCoverageIncomplete, result.Truncated, result.Warnings
			} else {
				result, err := source.SearchCatalogExperiments(t.Context(), expstore.ExperimentSearchOptions{Start: start, End: end, Limit: 1})
				if err != nil {
					t.Fatal(err)
				}
				got = len(result.Experiments)
				incomplete, truncated, warnings = result.WindowCoverageIncomplete, result.Truncated, result.Warnings
			}
			if calls != 2 || got != 1 {
				t.Fatalf("verified %d results in %d source pages, want 1 result after two pages", got, calls)
			}
			if !incomplete || truncated || !strings.Contains(strings.Join(warnings, " "), catalogWindowClusterWarning) {
				t.Fatalf("earlier coverage loss was not preserved: incomplete=%t truncated=%t warnings=%v", incomplete, truncated, warnings)
			}
		})
	}
}

func TestKustoCatalogRangeExperimentCursorUsesCatalogActivity(t *testing.T) {
	const verifiedNew = `{"workspace_id":"workspace-a","project":"fixture","experiment_id":"new","run_id":"new","created_time":"2026-09-28T10:40:00Z","latest_activity_at":"2026-09-28T10:40:00Z"}`
	const verifiedOld = `{"workspace_id":"workspace-a","project":"fixture","experiment_id":"old","run_id":"old","created_time":"2026-09-28T10:10:00Z","latest_activity_at":"2026-09-28T10:10:00Z"}`
	const misleading = `{"workspace_id":"workspace-a","project":"fixture","experiment_id":"old","run_id":"misleading","first_activity_at":"2026-09-28T09:00:00Z","latest_activity_at":"2026-09-28T12:00:00Z","has_metrics":true}`
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			if strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"(") {
				return `[]`, nil
			}
			if strings.Contains(query, "experiment_cursor_at <") {
				if !strings.Contains(query, "todatetime('2026-09-28T12:00:00Z')") || !strings.Contains(query, "'old'") {
					t.Fatalf("cursor not pushed to catalog: %s", query)
				}
				return "[" + verifiedNew + "]", nil
			}
			return "[" + misleading + "," + verifiedOld + "," + verifiedNew + "]", nil
		},
	}
	opts := expstore.ExperimentSearchOptions{Start: start, End: start.Add(time.Hour), Limit: 1}
	first, err := source.SearchCatalogExperiments(t.Context(), opts)
	if err != nil || !first.CatalogOrder || len(first.Experiments) != 1 ||
		first.Experiments[0].ExperimentID != "old" || first.Experiments[0].LatestRunAt != "2026-09-28T10:10:00Z" ||
		first.Experiments[0].CatalogCursorAt != "2026-09-28T12:00:00Z" {
		t.Fatalf("unexpected first page: %+v, %v", first, err)
	}
	opts.CursorAt = first.Experiments[0].CatalogCursorAt
	opts.CursorID = "fixture\x00old"
	second, err := source.SearchCatalogExperiments(t.Context(), opts)
	if err != nil || len(second.Experiments) != 1 || second.Experiments[0].ExperimentID != "new" {
		t.Fatalf("unexpected second page: %+v, %v", second, err)
	}
}

func TestCatalogExperimentCursorsOrderTiesAndAggregateRuns(t *testing.T) {
	rows := []KustoMetricRow{
		{Project: "b", ExperimentID: "a", LatestActivityAt: "2026-09-28T12:00:00Z"},
		{Project: "a", ExperimentID: "z", LatestActivityAt: "2026-09-28T12:00:00Z"},
		{Project: "a", ExperimentID: "a", LatestActivityAt: "2026-09-28T10:00:00Z"},
		{Project: "a", ExperimentID: "a", LatestActivityAt: "2026-09-28T12:00:00Z"},
	}
	got := catalogExperimentCursors(rows)
	want := []catalogPageCursor{
		{Project: "a", ID: "a", At: "2026-09-28T12:00:00Z"},
		{Project: "a", ID: "z", At: "2026-09-28T12:00:00Z"},
		{Project: "b", ID: "a", At: "2026-09-28T12:00:00Z"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("catalog cursors = %+v, want %+v", got, want)
	}
}

func TestKustoCatalogRangeRejectsInvalidOrderingKey(t *testing.T) {
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	for _, row := range []string{
		`{"workspace_id":"workspace-a","project":"fixture","experiment_id":"a","run_id":"a","latest_activity_at":"invalid"}`,
		`{"workspace_id":"workspace-a","project":"fixture","experiment_id":"","run_id":"a","latest_activity_at":"2026-09-28T12:00:00Z"}`,
	} {
		source := KustoSource{
			WorkspaceID: "workspace-a",
			NativeQuery: func(context.Context, string) (string, error) { return "[" + row + "]", nil },
		}
		_, err := source.SearchCatalogExperiments(t.Context(), expstore.ExperimentSearchOptions{Start: start, End: start.Add(time.Hour), Limit: 1})
		if err == nil || !strings.Contains(err.Error(), "valid ordering key") {
			t.Fatalf("invalid catalog key was accepted: %s: %v", row, err)
		}
	}
}

func TestKustoCatalogRangeExperimentBudgetResumesAfterScannedCandidates(t *testing.T) {
	const rows = `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"a","run_id":"a","created_time":"2026-09-28T10:40:00Z","latest_activity_at":"2026-09-28T12:00:00Z"},{"workspace_id":"workspace-a","project":"fixture","experiment_id":"b","run_id":"b","created_time":"2026-09-28T10:10:00Z","latest_activity_at":"2026-09-28T12:00:00Z"}]`
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	catalogCalls := 0
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			if strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"(") ||
				strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()") {
				return `[]`, nil
			}
			catalogCalls++
			return rows, nil
		},
	}
	result, err := source.SearchCatalogExperiments(t.Context(), expstore.ExperimentSearchOptions{
		Start: start, End: start.Add(time.Hour), Limit: 3, ScanBudget: 2, Query: "a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.ScanLimited || !result.Truncated || len(result.Experiments) != 1 ||
		result.Experiments[0].ExperimentID != "a" || result.ContinuationAt != "2026-09-28T12:00:00Z" ||
		result.ContinuationID != "fixture\x00b" || catalogCalls != 1 || len(result.Warnings) == 0 {
		t.Fatalf("budget must return matches and a safe scan cursor: result=%+v catalog calls=%d", result, catalogCalls)
	}
}

func TestKustoCatalogRangeSparseBudgetContinuesToMatch(t *testing.T) {
	const batch = `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"%s","run_id":"%s","created_time":"2026-09-28T10:00:00Z","latest_activity_at":"2026-09-28T12:00:00Z"}]`
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	calls := 0
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			if strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"(") ||
				strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()") {
				return `[]`, nil
			}
			calls++
			switch calls {
			case 1:
				if strings.Contains(query, "experiment_cursor_at <") {
					t.Fatal("first page unexpectedly has a cursor")
				}
				return fmt.Sprintf(batch, "a", "a"), nil
			case 2:
				if !strings.Contains(query, "todatetime('2026-09-28T12:00:00Z')") || !strings.Contains(query, "'a'") {
					t.Fatalf("scan cursor not pushed down: %s", query)
				}
				return fmt.Sprintf(batch, "needle", "needle"), nil
			default:
				t.Fatal("unexpected catalog query")
				return "", nil
			}
		},
	}
	opts := expstore.ExperimentSearchOptions{Start: start, End: start.Add(time.Hour), Limit: 2, ScanBudget: 1, Query: "needle"}
	first, err := source.SearchCatalogExperiments(t.Context(), opts)
	if err != nil || len(first.Experiments) != 0 || !first.ScanLimited ||
		first.ContinuationAt != "2026-09-28T12:00:00Z" || first.ContinuationID != "fixture\x00a" {
		t.Fatalf("empty budget page: %+v, %v", first, err)
	}
	opts.CursorAt, opts.CursorID = first.ContinuationAt, first.ContinuationID
	next, err := source.SearchCatalogExperiments(t.Context(), opts)
	if err != nil || len(next.Experiments) != 1 || next.Experiments[0].ExperimentID != "needle" {
		t.Fatalf("match after empty budget page: %+v, %v", next, err)
	}
}

func TestKustoCatalogExperimentSmallFirstBatchContinuesWithoutSkipping(t *testing.T) {
	first := `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"a","run_id":"a","latest_activity_at":"2026-09-28T12:00:00Z"},{"workspace_id":"workspace-a","project":"fixture","experiment_id":"b","run_id":"b","latest_activity_at":"2026-09-28T11:00:00Z"}]`
	second := `[{"workspace_id":"workspace-a","project":"fixture","experiment_id":"c","run_id":"c","latest_activity_at":"2026-09-28T10:00:00Z"}]`
	calls := 0
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(_ context.Context, query string) (string, error) {
			if strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()") {
				return `[]`, nil
			}
			calls++
			if calls == 1 && strings.Contains(query, "| take 2;") {
				return first, nil
			}
			if calls == 2 && strings.Contains(query, "| take 8;") &&
				strings.Contains(query, "experiment_cursor_at <") {
				return second, nil
			}
			t.Fatalf("unexpected catalog query %d: %s", calls, query)
			return "", nil
		},
	}
	result, err := source.SearchCatalogExperiments(t.Context(), expstore.ExperimentSearchOptions{
		Limit: 2, ScanBudget: 10, ScanBatchSize: 2,
	})
	if err != nil || len(result.Experiments) != 2 || result.Experiments[0].ExperimentID != "a" ||
		result.Experiments[1].ExperimentID != "b" || !result.Truncated || result.ScanLimited || calls != 2 {
		t.Fatalf("unexpected adaptive batch result: %+v calls=%d err=%v", result, calls, err)
	}
}

func TestKustoExactReadsRejectRangesCursorsAndMissingIdentity(t *testing.T) {
	calls := 0
	source := KustoSource{
		WorkspaceID: "workspace-a",
		NativeQuery: func(context.Context, string) (string, error) {
			calls++
			return `[]`, nil
		},
	}
	start := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	for name, opts := range map[string]expstore.RunSearchOptions{
		"missing run": {ExactRead: true},
		"since":       {ExactRead: true, ExactRunID: "needle", Since: "30d"},
		"absolute":    {ExactRead: true, ExactRunID: "needle", Start: start, End: start.Add(time.Hour)},
		"window":      {ExactRead: true, ExactRunID: "needle", Window: time.Hour},
		"cursor":      {ExactRead: true, ExactRunID: "needle", CursorAt: "2026-09-16T10:00:00Z", CursorID: "p\x00r"},
	} {
		opts.Workspace, opts.Limit = "workspace-a", 2
		if _, err := source.SearchCatalogRuns(context.Background(), opts); !errors.Is(err, expstore.ErrInvalidArgument) {
			t.Fatalf("%s: err=%v, want invalid argument", name, err)
		}
	}
	for name, opts := range map[string]SeriesOptions{
		"missing run": {ExactRun: true, Project: "project-a", ExperimentID: "experiment-a"},
	} {
		opts.Workspace, opts.Target, opts.Metric = "workspace-a", "experiment-a", "loss"
		if _, err := source.BuildTypedSeries(context.Background(), opts); !errors.Is(err, expstore.ErrInvalidArgument) {
			t.Fatalf("%s: err=%v, want invalid argument", name, err)
		}
	}
	if calls != 0 {
		t.Fatalf("invalid exact reads reached the transport %d times", calls)
	}
}

func TestKustoExactSeriesReadsLegacyRunReportedUnderItsGroup(t *testing.T) {
	var query string
	source := KustoSource{
		WorkspaceID: "workspace-a", AllowedProjects: []string{"project-a"},
		NativeQuery: func(_ context.Context, generated string) (string, error) {
			query = generated
			return `[
				{"workspace_id":"workspace-a","project":"project-a","experiment_id":"","run_group_id":"group-g","run_id":"needle","metric_name":"loss","step":1,"wall_time":"2024-03-01T10:00:00Z","value":0.5},
				{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-x","run_group_id":"group-g","run_id":"needle","metric_name":"loss","step":2,"wall_time":"2024-03-01T10:01:00Z","value":9}
			]`, nil
		},
	}
	detail, err := source.BuildTypedSeries(context.Background(), SeriesOptions{
		Workspace: "workspace-a", Project: "project-a", ExperimentID: "group-g", Target: "group-g",
		RunID: "needle", Metric: "loss", MaxPoints: 100, ExactRun: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(query, "ago(") || !strings.Contains(query, "run_id in ('needle')") {
		t.Fatalf("legacy exact read query:\n%s", query)
	}
	points := 0
	for _, series := range detail.Chart.Series {
		for _, point := range series.Values {
			points++
			if point.Value != 0.5 {
				t.Fatalf("exact read included another experiment's point: %+v", point)
			}
		}
	}
	if points != 1 {
		t.Fatalf("exact legacy series points = %d, want 1: %+v", points, detail.Chart.Series)
	}
}
