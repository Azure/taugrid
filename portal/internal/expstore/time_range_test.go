// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expstore

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Azure/taugrid/core/exptelemetry"
	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"
)

func TestHistoricalRunFiltersAndListsOnlyWindowMetrics(t *testing.T) {
	ctx := t.Context()
	store, _, err := Init(ctx, filepath.Join(t.TempDir(), "window"), InitOptions{Name: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	rows := []MetricRow{
		{MetricName: "loss", Step: new(int64(20)), WallTime: new(start.UnixMicro()), Value: 0.6},
		{MetricName: "loss", Step: new(int64(10)), WallTime: new(start.Add(time.Minute).UnixMicro()), Value: 0.75},
		{MetricName: "loss", Step: new(int64(100)), WallTime: new(end.UnixMicro()), Value: 0.1},
		{MetricName: "outside", Step: new(int64(100)), WallTime: new(end.UnixMicro()), Value: 0.1},
	}
	file := MetricFileRecord{FileID: "batch", RunID: "run", Path: "batch.parquet", Format: "parquet",
		SchemaVersion: MetricSchemaVersion, RowCount: int64(len(rows)), CreatedAt: end.Format(time.RFC3339)}
	if _, err := store.RecordRunData(ctx, RecordRunDataOptions{
		Run:         RunRecord{RunID: "run", CreatedAt: start.Format(time.RFC3339), State: "succeeded"},
		MetricFiles: []MetricFileRecord{file}, MetricSummaries: SummarizeMetricRows(file, rows),
		MetricRowsByFile: map[string][]MetricRow{file.FileID: rows},
	}); err != nil {
		t.Fatal(err)
	}
	minStep := int64(50)
	opts := RunSearchOptions{Start: start, End: end, MinStep: &minStep,
		MetricFilters: []MetricFilter{{MetricName: "loss", Field: "latest", Op: "<", Value: 0.2}}}
	result, err := store.SearchRuns(ctx, opts)
	if err != nil || len(result.Runs) != 0 {
		t.Fatalf("window latest filter returned %d runs, want 0 (err=%v)", len(result.Runs), err)
	}
	opts.MetricFilters[0].Value = 0.7
	result, err = store.SearchRuns(ctx, opts)
	if err != nil || len(result.Runs) != 1 {
		t.Fatalf("matching window returned %d runs, want 1 (err=%v)", len(result.Runs), err)
	}
	run := result.Runs[0]
	if !run.Successful || !slices.Equal(run.MetricNames, []string{"loss"}) ||
		len(run.Metrics) != 1 || run.Metrics[0].LatestValue != 0.6 {
		t.Fatalf("expected one window metric with latest 0.6 and retained success, got %+v", run)
	}
	plan, err := store.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+windowMetricSummariesSQL, `["run"]`, start.UnixMicro(), end.UnixMicro())
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	indexed := false
	for plan.Next() {
		var id, parent, unused int
		var detail string
		if err := plan.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		indexed = indexed || strings.Contains(detail, "SEARCH s USING INDEX idx_metric_window_run_time (run_id=? AND wall_time_us>? AND wall_time_us<?)")
	}
	if err := plan.Err(); err != nil {
		t.Fatal(err)
	}
	if !indexed {
		t.Fatal("window aggregation did not use both time bounds on the run/time index")
	}
}

func TestHistoricalExperimentMatchesOneChildButSummarizesAll(t *testing.T) {
	ctx := t.Context()
	store, _, err := Init(ctx, filepath.Join(t.TempDir(), "window"), InitOptions{Name: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	for _, child := range []struct {
		id, state string
		rows      []MetricRow
	}{
		{"a", "succeeded", []MetricRow{
			{MetricName: "loss", WallTime: new(start.UnixMicro()), Value: 0.6},
			{MetricName: "accuracy", WallTime: new(start.UnixMicro()), Value: 0.92},
		}},
		{"b", "failed", []MetricRow{{MetricName: "accuracy", WallTime: new(start.UnixMicro()), Value: 0.95}}},
		{"c", "succeeded", []MetricRow{{MetricName: "out-of-window", WallTime: new(end.UnixMicro()), Value: 1}}},
	} {
		file := MetricFileRecord{FileID: child.id, RunID: child.id, Path: child.id + ".parquet", Format: "parquet",
			SchemaVersion: MetricSchemaVersion, RowCount: int64(len(child.rows)), CreatedAt: end.Format(time.RFC3339)}
		if _, err := store.RecordRunData(ctx, RecordRunDataOptions{
			Run: RunRecord{RunID: child.id, ExperimentID: "exp-a", RunGroupID: child.id,
				CreatedAt: start.Add(-time.Hour).Format(time.RFC3339), State: child.state},
			MetricFiles: []MetricFileRecord{file}, MetricSummaries: SummarizeMetricRows(file, child.rows),
			MetricRowsByFile: map[string][]MetricRow{file.FileID: child.rows},
		}); err != nil {
			t.Fatal(err)
		}
	}
	opts := ExperimentSearchOptions{
		Query: "exp-a", Start: start, End: end,
		MetricFilters: []MetricFilter{
			{MetricName: "loss", Field: "latest", Op: "<", Value: 0.7},
			{MetricName: "accuracy", Field: "latest", Op: ">=", Value: 0.93},
		},
	}
	strict, err := store.SearchExperiments(ctx, opts)
	if err != nil || len(strict.Experiments) != 0 {
		t.Fatalf("split-child conditions returned %d experiments, want 0 (err=%v)", len(strict.Experiments), err)
	}
	opts.MetricFilters[1].Value = 0.90
	relaxed, err := store.SearchExperiments(ctx, opts)
	if err != nil || len(relaxed.Experiments) != 1 {
		t.Fatalf("same-child match returned %d experiments, want 1 (err=%v)", len(relaxed.Experiments), err)
	}
	summary := relaxed.Experiments[0]
	if summary.RunCount != 2 || summary.RunGroupCount != 2 || summary.LifecycleCounts["failed"] != 1 ||
		!slices.Equal(summary.MetricNames, []string{"accuracy", "loss"}) {
		t.Fatalf("summary did not describe all and only eligible children: %+v", summary)
	}
	opts.MetricNames = []string{"out-of-window"}
	candidates, err := store.experimentCandidates(ctx, opts, 1000)
	if err != nil || len(candidates) != 0 {
		t.Fatalf("out-of-window metrics must not select candidates: %+v, %v", candidates, err)
	}
	opts.MetricNames = []string{"loss"}
	candidates, err = store.experimentCandidates(ctx, opts, 1000)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("in-window metrics must retain matching candidates: %+v, %v", candidates, err)
	}
}

func TestBackfillMeasurementsRequiresRegisteredRowCount(t *testing.T) {
	start := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	wall := start.UnixMicro()
	samples := []MetricRow{
		{RunID: "run", MetricName: "loss", WallTime: &wall, Value: 0.1},
		{RunID: "run", MetricName: "loss", WallTime: &wall, Value: 0.2},
		{RunID: "run", MetricName: "loss", Value: 0.3},
	}
	for _, tt := range []struct {
		name        string
		rows        []MetricRow
		wrongFooter bool
	}{
		{"fewer rows", samples[:1], false},
		{"extra rows", samples, false},
		{"footer reports only registered rows", samples, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			store, _, err := Init(ctx, dir, InitOptions{Name: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			const path = "old.parquet"
			file := filepath.Join(dir, path)
			if err := parquet.WriteFile(file, tt.rows); err != nil {
				t.Fatal(err)
			}
			if tt.wrongFooter {
				rewriteParquetFooterRowCount(t, file, 2)
			}
			if _, err := store.RecordRunData(ctx, RecordRunDataOptions{
				Run: RunRecord{RunID: "run", CreatedAt: start.Format(time.RFC3339)},
				MetricFiles: []MetricFileRecord{{
					FileID: "old", RunID: "run", Path: path, Format: "parquet",
					SchemaVersion: MetricSchemaVersion, RowCount: 2, CreatedAt: start.Format(time.RFC3339),
				}},
			}); err != nil {
				t.Fatal(err)
			}
			read := func() RunSearchResult {
				t.Helper()
				out, err := store.SearchRuns(ctx, RunSearchOptions{Start: start, End: start.Add(time.Hour),
					MetricFilters: []MetricFilter{{MetricName: "loss", Field: "count", Op: ">=", Value: 1}}})
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			backfill, err := store.BackfillMeasurements(ctx, "", 1)
			if err != nil {
				t.Fatal(err)
			}
			out := read()
			if backfill.Indexed != 0 || !out.MeasurementIndexIncomplete || len(out.Runs) != 0 ||
				len(backfill.Warnings) != 1 || !strings.Contains(backfill.Warnings[0], "row count") {
				t.Fatalf("mismatched file: indexed=%d, coverage incomplete=%t, matches=%d, warnings=%v",
					backfill.Indexed, out.MeasurementIndexIncomplete, len(out.Runs), backfill.Warnings)
			}
			retained, err := store.SearchRuns(ctx, RunSearchOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(retained.Runs) != 1 || len(retained.Runs[0].Metrics) != 0 ||
				len(retained.Warnings) != 1 || !strings.Contains(retained.Warnings[0], "row count") {
				t.Fatalf("no-range read trusted mismatched file: %+v", retained)
			}
			if err := parquet.WriteFile(file, samples[1:]); err != nil {
				t.Fatal(err)
			}
			for _, want := range []int{1, 0} {
				got, err := store.BackfillMeasurements(ctx, "", 1)
				if err != nil || got.Indexed != want || len(got.Warnings) != 0 {
					t.Fatalf("retry indexed %d, want %d without warnings: %+v, %v", got.Indexed, want, got, err)
				}
			}
			out = read()
			if out.MeasurementIndexIncomplete || len(out.Runs) != 1 || len(out.Runs[0].Metrics) != 1 ||
				out.Runs[0].Metrics[0].Count != 1 || out.Runs[0].Metrics[0].LatestValue != 0.2 {
				t.Fatalf("intact retry did not index exactly the timed sample: %+v", out)
			}
			retained, err = store.SearchRuns(ctx, RunSearchOptions{})
			if err != nil || len(retained.Runs) != 1 || len(retained.Runs[0].Metrics) != 1 ||
				retained.Runs[0].Metrics[0].Count != 2 || retained.Runs[0].Metrics[0].MinValue != 0.2 {
				t.Fatalf("intact retry did not restore retained summary: %+v, %v", retained, err)
			}
		})
	}
}

func rewriteParquetFooterRowCount(t *testing.T, path string, count int64) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	end := len(raw) - 8
	start := end - int(binary.LittleEndian.Uint32(raw[end:]))
	var metadata format.FileMetaData
	if err := thrift.Unmarshal(&thrift.CompactProtocol{}, raw[start:end], &metadata); err != nil {
		t.Fatal(err)
	}
	metadata.NumRows = count
	footer, err := thrift.Marshal(&thrift.CompactProtocol{}, &metadata)
	if err != nil {
		t.Fatal(err)
	}
	file := append(raw[:start], footer...)
	file = binary.LittleEndian.AppendUint32(file, uint32(len(footer)))
	file = append(file, "PAR1"...)
	if err := os.WriteFile(path, file, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestBackfillMeasurementsRestoresRetainedSuccessEvidence(t *testing.T) {
	ctx := t.Context()
	store, _, err := Init(ctx, filepath.Join(t.TempDir(), "window"), InitOptions{Name: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	start := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	rows := []MetricRow{
		{MetricName: "loss", Step: new(int64(1)), WallTime: new(start.UnixMicro()), Value: 0.6},
		{MetricName: "loss", Step: new(int64(100)), WallTime: new(end.UnixMicro()), Value: 0.1},
	}
	if err := parquet.WriteFile(filepath.Join(store.Root, "older.parquet"), rows); err != nil {
		t.Fatal(err)
	}
	file := MetricFileRecord{FileID: "older", RunID: "run", Path: "older.parquet", Format: "parquet",
		SchemaVersion: MetricSchemaVersion, RowCount: int64(len(rows)), CreatedAt: end.Format(time.RFC3339)}
	if _, err := store.RecordRunData(ctx, RecordRunDataOptions{
		Run: RunRecord{RunID: "run", CreatedAt: start.Format(time.RFC3339), State: "succeeded",
			ExperimentID: "exp-a"},
		MetricFiles: []MetricFileRecord{file},
	}); err != nil {
		t.Fatal(err)
	}
	if backfill, err := store.BackfillMeasurements(ctx, "", 1); err != nil || backfill.Indexed != 1 {
		t.Fatalf("explicit backfill did not index the legacy file: %+v, %v", backfill, err)
	}
	minStep := int64(50)
	got, err := store.SearchRuns(ctx, RunSearchOptions{Start: start, End: end, MinStep: &minStep, Lifecycle: "succeeded"})
	if err != nil || len(got.Runs) != 1 || !got.Runs[0].Successful {
		t.Fatalf("missing success evidence after index-measurements: %+v, %v", got, err)
	}
	if got.MeasurementIndexIncomplete || len(got.Runs[0].Metrics) != 1 || got.Runs[0].Metrics[0].LatestValue != 0.6 {
		t.Fatalf("backfill incorrectly mixed window and retained evidence: %+v", got)
	}
}

func TestHistoricalSearchIncludesEnclosingLocalLifetime(t *testing.T) {
	ctx := t.Context()
	store, _, err := Init(ctx, filepath.Join(t.TempDir(), "overlap"), InitOptions{Name: "initial", Project: "initial", Group: "initial"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, row := range []struct{ id, started, completed string }{
		{"spans", "2026-09-10T17:00:00Z", "2026-09-10T20:00:00Z"},
		{"ends-on-start", "2026-09-10T16:00:00Z", "2026-09-10T18:00:00Z"},
		{"starts-on-end", "2026-09-10T19:00:00Z", "2026-09-10T20:00:00Z"},
		{"unknown-end", "2026-09-10T17:00:00Z", ""},
		{"malformed-start", "invalid", "2026-09-10T20:00:00Z"},
		{"reversed", "2026-09-10T20:00:00Z", "2026-09-10T17:00:00Z"},
	} {
		if _, err := store.db.ExecContext(ctx, `INSERT INTO experiments
			(experiment_id,project,name,source,created_at,updated_at)
			VALUES (?,'overlap',?,'explicit','2026-09-10T15:00:00Z','2026-09-10T15:00:00Z')`, row.id, row.id); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO runs
			(run_id,project,experiment_id,run_group_id,state,created_at,started_at,completed_at,index_version)
			VALUES (?,'overlap',?,'group','running','2026-09-10T15:00:00Z',?,?,?)`, row.id, row.id, row.started, row.completed, SchemaVersion); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Date(2026, 9, 10, 18, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	runs, err := store.SearchRuns(ctx, RunSearchOptions{Project: "overlap", Start: start, End: end})
	if err != nil {
		t.Fatal(err)
	}
	experiments, err := store.SearchExperiments(ctx, ExperimentSearchOptions{Project: "overlap", Start: start, End: end})
	if err != nil {
		t.Fatal(err)
	}
	var runIDs, experimentIDs []string
	for _, run := range runs.Runs {
		runIDs = append(runIDs, run.RunID)
	}
	for _, experiment := range experiments.Experiments {
		experimentIDs = append(experimentIDs, experiment.ExperimentID)
	}
	slices.Sort(runIDs)
	slices.Sort(experimentIDs)
	want := []string{"ends-on-start", "spans"}
	if !slices.Equal(runIDs, want) || !slices.Equal(experimentIDs, want) {
		t.Fatalf("runs %v and experiments %v, want %v", runIDs, experimentIDs, want)
	}
}

func TestBackfillMeasurementTimesFromExistingPacket(t *testing.T) {
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "packet")
	store, _, err := Init(ctx, root, InitOptions{Name: "initial", Project: "research", Group: "initial"})
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(root, ManifestFile)
	before, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	// Two committed files predate the index: one in scope and one that is
	// unreadable and belongs to another workspace.
	for _, test := range []struct{ run, workspace, file string }{
		{"legacy", "workspace-a", "a-measurements"},
		{"unavailable", "workspace-b", "b-missing"},
	} {
		path := test.file + ".parquet"
		if test.run == "legacy" {
			at := int64(-2)
			rows := make([]MetricRow, 4096)
			for i := range rows {
				rows[i] = MetricRow{RunID: test.run, MetricName: "loss", Value: 1}
				switch i % 4 {
				case 0:
					rows[i].WallTime = &at
				case 2:
					old := -10000 - int64(i)
					rows[i].WallTime = &old
				}
			}
			if err := parquet.WriteFile(filepath.Join(root, path), rows); err != nil {
				t.Fatal(err)
			}
		}
		_, err := store.RecordRunData(ctx, RecordRunDataOptions{
			Run:         RunRecord{RunID: test.run, ExperimentID: test.run, Project: "research", RunGroupID: "batch", CreatedAt: "1969-01-01T00:00:00Z", State: "succeeded"},
			Tags:        []TagRecord{{ScopeType: "run", ScopeID: test.run, Key: exptelemetry.TauWorkspaceTag, Value: test.workspace}},
			MetricFiles: []MetricFileRecord{{FileID: test.file, RunID: test.run, Path: path, Format: "parquet", SchemaVersion: MetricSchemaVersion, RowCount: 4096, CreatedAt: "2025-07-17T15:00:00Z"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		// These files already have summaries; searches must not open their Parquet.
		if _, err := store.db.ExecContext(ctx, "INSERT OR IGNORE INTO metric_summary_files(file_id, run_id, summarized_at) VALUES (?, ?, '2025-07-17T15:00:00Z')", test.file, test.run); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.ExecContext(ctx, "DROP TABLE metric_measurement_files; DROP TABLE metric_measurements"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	after, err := os.ReadFile(manifest)
	if err != nil || string(before) != string(after) {
		t.Fatalf("adding an index changed the manifest: %v", err)
	}
	read := func(start, end time.Time) RunSearchResult {
		t.Helper()
		result, err := store.SearchRuns(ctx, RunSearchOptions{Workspace: "workspace-a", Project: "research", Start: start, End: end, Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	measurement := time.UnixMicro(-2)
	start, end := measurement.Add(-500*time.Nanosecond), measurement.Add(500*time.Nanosecond)
	if result := read(start, end); !result.MeasurementIndexIncomplete || len(result.Runs) != 0 {
		t.Fatalf("wanted explicit incomplete coverage before backfill, got %+v", result)
	}
	var pagesBefore int
	if err := store.db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pagesBefore); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	result, err := store.BackfillMeasurements(ctx, "", 1)
	if err != nil || result.Indexed != 1 || result.NextFile != "a-measurements" || len(result.Warnings) != 0 {
		t.Fatalf("first bounded batch: %+v, %v", result, err)
	}
	backfillTime := time.Since(began)
	began = time.Now()
	first := read(start, end)
	searchTime := time.Since(began)
	if first.MeasurementIndexIncomplete || len(first.Runs) != 1 || first.Runs[0].RunID != "legacy" {
		t.Fatalf("index not used or wrong workspace contributed a warning: %+v", first)
	}
	metric := first.Runs[0].Metrics
	if len(metric) != 1 || metric[0].MetricName != "loss" || metric[0].LatestValue != 1 || metric[0].Count != 1024 {
		t.Fatalf("backfill did not retain the independent samples at one observed timestamp: %+v", metric)
	}
	if excluded := read(start, measurement); len(excluded.Runs) != 0 {
		t.Fatalf("upper endpoint must be excluded: %+v", excluded)
	}
	importTime := time.Date(2025, 7, 17, 15, 0, 0, 0, time.UTC)
	if excluded := read(importTime, importTime.Add(time.Second)); len(excluded.Runs) != 0 {
		t.Fatalf("import time is not measurement time: %+v", excluded)
	}
	result, err = store.BackfillMeasurements(ctx, result.NextFile, 1)
	if err != nil || result.Indexed != 0 || result.NextFile != "" || len(result.Warnings) != 1 {
		t.Fatalf("unreadable file should remain pending: %+v, %v", result, err)
	}
	result, err = store.BackfillMeasurements(ctx, "", 1)
	if err != nil || result.Indexed != 0 || len(result.Warnings) != 1 {
		t.Fatalf("successful file should not be reprocessed: %+v, %v", result, err)
	}
	var points int
	if err := store.db.QueryRowContext(ctx, "SELECT count(*) FROM metric_measurements").Scan(&points); err != nil || points != 1025 {
		t.Fatalf("duplicate and NULL rows must not inflate the index: %d, %v", points, err)
	}
	var pagesAfter, pageSize int
	if err := store.db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pagesAfter); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		t.Fatal(err)
	}
	t.Logf("4096 source rows, %d distinct times, %d bytes of SQLite page growth, backfill %v, scoped search %v",
		points, (pagesAfter-pagesBefore)*pageSize, backfillTime, searchTime)
	predicate, args := runTimeRangePredicate(start, end)
	plan, err := store.db.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT r.run_id FROM runs r WHERE "+predicate, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	var indexed bool
	for plan.Next() {
		var id, parent, unused int
		var detail string
		if err := plan.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		indexed = indexed || strings.Contains(detail, "SEARCH mm USING PRIMARY KEY (run_id=? AND wall_time_us>")
	}
	if err := plan.Err(); err != nil {
		t.Fatal(err)
	}
	if !indexed {
		t.Fatal("measurement eligibility must use the run/time index, not scan measurements")
	}
}

func TestHistoricalSearchIncludesRunsWithInRangeLifecycleEvidence(t *testing.T) {
	ctx := context.Background()
	store, _, err := Init(ctx, filepath.Join(t.TempDir(), "history-range"), InitOptions{
		Name: "initial", Project: "initial", Group: "initial",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO experiments(
		experiment_id, project, name, source, created_at, updated_at
	) VALUES ('experiment-range', 'range-project', 'Range', 'explicit', '2026-09-01T00:00:00Z', '2026-09-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	for _, runID := range []string{"run-event-in-range", "run-outside-range"} {
		_, err = tx.ExecContext(ctx, `INSERT INTO runs(
			run_id, project, experiment_id, run_group_id, state, created_at, index_version
		) VALUES (?, 'range-project', 'experiment-range', 'group-range', 'succeeded', '2026-09-01T00:00:00Z', ?)`,
			runID, SchemaVersion)
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO events(
		event_id, run_id, time, type, source, severity, message
	) VALUES ('event-in-range', 'run-event-in-range', '2026-09-10T12:00:00Z', 'completed', 'test', 'info', 'done')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	start := time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	runResult, err := store.SearchRuns(ctx, RunSearchOptions{
		Project: "range-project", Start: start, End: end, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(runResult.Runs) != 1 || runResult.Runs[0].RunID != "run-event-in-range" {
		t.Fatalf("range run results = %+v, want only lifecycle event run", runResult.Runs)
	}

	experimentResult, err := store.SearchExperiments(ctx, ExperimentSearchOptions{
		Project: "range-project", Start: start, End: end, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(experimentResult.Experiments) != 1 || experimentResult.Experiments[0].ExperimentID != "experiment-range" {
		t.Fatalf("range experiment results = %+v, want experiment with in-range lifecycle evidence", experimentResult.Experiments)
	}
}

func TestHistoricalExperimentSearchUsesOnlyEligibleChildren(t *testing.T) {
	ctx := t.Context()
	store, _, err := Init(ctx, filepath.Join(t.TempDir(), "children"), InitOptions{Name: "initial", Project: "initial", Group: "initial"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	const older, measured, inRange, later = "2026-09-10T15:00:00Z", "2026-09-10T17:30:00Z", "2026-09-10T18:10:00Z", "2026-09-10T21:00:00Z"
	for _, id := range []string{"mixed", "indexed-only"} {
		exec(`INSERT INTO experiments (experiment_id,project,name,description,source,created_at,updated_at)
				VALUES (?,'children',?,'experiment metadata','explicit',?,?)`, id, id, older, older)
	}
	for _, row := range []struct{ run, experiment, workspace, group, state, at, metric string }{
		{"old-success", "mixed", "workspace-a", "old", "succeeded", older, "retired_loss"},
		{"in-range-failure", "mixed", "workspace-a", "current", "failed", inRange, "live_loss"},
		{"later-failure", "indexed-only", "workspace-a", "later", "failed", later, "future_loss"},
		{"measured-failure", "indexed-only", "workspace-a", "current", "failed", measured, "live_loss"},
		{"foreign-success", "mixed", "workspace-b", "foreign", "succeeded", inRange, "foreign_loss"},
	} {
		sampleTime, err := time.Parse(time.RFC3339, row.at)
		if err != nil {
			t.Fatal(err)
		}
		if row.run == "measured-failure" {
			sampleTime = sampleTime.Add(time.Hour)
		}
		file := MetricFileRecord{FileID: row.run, Path: row.run + ".parquet", Format: "parquet",
			SchemaVersion: MetricSchemaVersion, RunID: row.run, RowCount: 1, CreatedAt: row.at}
		rows := []MetricRow{{MetricName: row.metric, WallTime: new(sampleTime.UnixMicro()), Value: 0.2}}
		if _, err := store.RecordRunData(ctx, RecordRunDataOptions{
			Run: RunRecord{RunID: row.run, ExperimentID: row.experiment, Project: "children", RunGroupID: row.group,
				State: row.state, CreatedAt: row.at, StartedAt: row.at, CompletedAt: row.at},
			Tags: []TagRecord{
				{ScopeType: "run", ScopeID: row.run, Key: exptelemetry.TauWorkspaceTag, Value: row.workspace},
				{ScopeType: "run", ScopeID: row.run, Key: "model", Value: row.group},
			},
			MetricFiles: []MetricFileRecord{file}, MetricSummaries: SummarizeMetricRows(file, rows),
			MetricRowsByFile: map[string][]MetricRow{file.FileID: rows},
		}); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Date(2026, 9, 10, 18, 0, 0, 0, time.UTC)
	opts := ExperimentSearchOptions{Project: "children", Workspace: "workspace-a", Start: start, End: start.Add(time.Hour)}
	search := func(t *testing.T, opts ExperimentSearchOptions) ExperimentSearchResult {
		t.Helper()
		out, err := store.SearchExperiments(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	all := search(t, opts)
	if len(all.Experiments) != 2 || all.Experiments[0].ExperimentID != "mixed" || all.Experiments[1].ExperimentID != "indexed-only" {
		t.Errorf("eligible experiment order = %+v, want mixed before indexed-only", all.Experiments)
	}
	for _, row := range all.Experiments {
		wantLatest := inRange
		if row.ExperimentID == "indexed-only" {
			wantLatest = measured
		}
		if row.RunCount != 1 || row.RunGroupCount != 1 || row.StateCounts["failed"] != 1 ||
			row.LifecycleCounts["failed"] != 1 || row.LifecycleCounts["succeeded"] != 0 ||
			row.LatestRunAt != wantLatest || !slices.Equal(row.MetricNames, []string{"live_loss"}) {
			t.Errorf("%s summary includes ineligible children: %+v", row.ExperimentID, row)
		}
	}
	for _, test := range []struct {
		name string
		set  func(*ExperimentSearchOptions)
	}{
		{"lifecycle", func(o *ExperimentSearchOptions) { o.Lifecycle = "succeeded" }},
		{"old tag text", func(o *ExperimentSearchOptions) { o.Query = "old" }},
		{"old metric text", func(o *ExperimentSearchOptions) { o.Query = "retired_loss" }},
		{"old tag", func(o *ExperimentSearchOptions) { o.Tags = map[string]string{"model": "old"} }},
		{"foreign tag", func(o *ExperimentSearchOptions) { o.Tags = map[string]string{"model": "foreign"} }},
		{"old metric name", func(o *ExperimentSearchOptions) { o.MetricNames = []string{"retired_loss"} }},
		{"old metric filter", func(o *ExperimentSearchOptions) {
			o.MetricFilters = []MetricFilter{{MetricName: "retired_loss", Field: "latest", Op: "<", Value: 0.5}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			filtered := opts
			test.set(&filtered)
			if got := search(t, filtered); len(got.Experiments) != 0 {
				t.Fatalf("ranged search matched an ineligible child: %+v", got.Experiments)
			}
		})
	}
	metadata := opts
	metadata.Query = "experiment metadata"
	if got := search(t, metadata); len(got.Experiments) != 2 {
		t.Errorf("experiment metadata query lost eligible parents: %+v", got.Experiments)
	}
	pageOpts := opts
	pageOpts.Lifecycle, pageOpts.Limit = "failed", 1
	for i, want := range []string{"mixed", "indexed-only"} {
		page := search(t, pageOpts)
		if len(page.Experiments) != 1 || page.Experiments[0].ExperimentID != want || page.Truncated != (i == 0) {
			t.Errorf("page %d = %+v, want %s and truncated=%v", i+1, page, want, i == 0)
			break
		}
		item := page.Experiments[0]
		pageOpts.CursorAt, pageOpts.CursorID = item.LatestRunAt, item.Project+"\x00"+item.ExperimentID
	}
	for _, since := range []string{"", inRange} {
		legacy := ExperimentSearchOptions{Project: opts.Project, Workspace: opts.Workspace, Since: since, Lifecycle: "succeeded"}
		got := search(t, legacy)
		if len(got.Experiments) != 1 || got.Experiments[0].ExperimentID != "mixed" || got.Experiments[0].RunCount != 2 {
			t.Errorf("legacy since=%q no longer summarizes all workspace children: %+v", since, got.Experiments)
		}
	}
}

func TestHistoricalExperimentLifecycleSearchScansPastNonmatchingBatch(t *testing.T) {
	ctx := t.Context()
	store, _, err := Init(ctx, filepath.Join(t.TempDir(), "pages"), InitOptions{Name: "initial", Project: "initial", Group: "initial"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const startAt, early, later = "2026-09-10T18:00:00Z", "2026-09-10T18:05:00Z", "2026-09-10T18:15:00Z"
	if _, err := store.db.ExecContext(ctx, `
			WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i < 1000)
			INSERT INTO experiments (experiment_id,project,name,source,created_at,updated_at)
			SELECT printf('exp-%04d',i),'pages','batch','explicit',?,? FROM n`, early, early); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
			INSERT INTO runs (run_id,project,experiment_id,run_group_id,state,created_at,index_version)
			SELECT experiment_id,'pages',experiment_id,'group',
				CASE WHEN experiment_id='exp-0000' THEN 'succeeded' ELSE 'failed' END,
				CASE WHEN experiment_id='exp-0000' THEN ? ELSE ? END, ?
			FROM experiments WHERE project='pages'`, early, later, SchemaVersion); err != nil {
		t.Fatal(err)
	}
	start, err := time.Parse(time.RFC3339, startAt)
	if err != nil {
		t.Fatal(err)
	}
	result, err := store.SearchExperiments(ctx, ExperimentSearchOptions{
		Project: "pages", Start: start, End: start.Add(time.Hour), Limit: 1, Lifecycle: "succeeded",
	})
	if err != nil || len(result.Experiments) != 1 || result.Experiments[0].ExperimentID != "exp-0000" || result.Truncated {
		t.Fatalf("lifecycle search missed the only success after the first candidate batch: %+v, %v", result, err)
	}
	result, err = store.SearchExperiments(ctx, ExperimentSearchOptions{
		Project: "pages", Limit: 1, Lifecycle: "succeeded",
	})
	if err != nil || len(result.Experiments) != 1 || result.Experiments[0].ExperimentID != "exp-0000" || result.Truncated {
		t.Fatalf("unranged lifecycle search missed the only success after the first candidate batch: %+v, %v", result, err)
	}
}

func TestLocalScanBudgetContinuesPastEmptyAndPartialPages(t *testing.T) {
	ctx := t.Context()
	store, _, err := Init(ctx, filepath.Join(t.TempDir(), "budget"), InitOptions{Name: "initial", Project: "initial", Group: "initial"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const at = "2026-09-10T18:05:00Z"
	if _, err := store.db.ExecContext(ctx, `
WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i < 8)
INSERT INTO experiments (experiment_id,project,name,source,created_at,updated_at)
SELECT printf('item-%03d',i),'budget','batch','explicit',?,? FROM n`, at, at); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO runs (run_id,project,experiment_id,run_group_id,state,created_at,index_version)
SELECT experiment_id,'budget',experiment_id,'group',
CASE WHEN experiment_id IN ('item-002','item-006','item-007','item-008') THEN 'succeeded' ELSE 'failed' END,
?,? FROM experiments WHERE project='budget'`, at, SchemaVersion); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 9, 10, 18, 0, 0, 0, time.UTC)
	want := []string{"item-002", "item-006", "item-007", "item-008"}
	for _, kind := range []string{"experiments", "runs"} {
		t.Run(kind, func(t *testing.T) {
			at, id := "", ""
			var got []string
			emptyPage, partialPage := false, false
			for page := 0; page < 10; page++ {
				var ids []string
				var limited, truncated bool
				var nextAt, nextID string
				if kind == "experiments" {
					result, err := store.SearchExperiments(ctx, ExperimentSearchOptions{
						Project: "budget", Start: start, End: start.Add(time.Hour), Lifecycle: "succeeded",
						Limit: 2, ScanBudget: 3, CursorAt: at, CursorID: id,
					})
					if err != nil {
						t.Fatal(err)
					}
					for _, experiment := range result.Experiments {
						ids = append(ids, experiment.ExperimentID)
					}
					limited, truncated, nextAt, nextID = result.ScanLimited, result.Truncated, result.ContinuationAt, result.ContinuationID
					if truncated && !limited {
						last := result.Experiments[len(result.Experiments)-1]
						nextAt, nextID = last.LatestRunAt, last.Project+"\x00"+last.ExperimentID
					}
				} else {
					result, err := store.SearchRuns(ctx, RunSearchOptions{
						Project: "budget", Start: start, End: start.Add(time.Hour), Lifecycle: "succeeded",
						Limit: 2, ScanBudget: 3, CursorAt: at, CursorID: id,
					})
					if err != nil {
						t.Fatal(err)
					}
					for _, run := range result.Runs {
						ids = append(ids, run.RunID)
					}
					limited, truncated, nextAt, nextID = result.ScanLimited, result.Truncated, result.ContinuationAt, result.ContinuationID
					if truncated && !limited {
						last := result.Runs[len(result.Runs)-1]
						nextAt, nextID = last.CreatedAt, last.Project+"\x00"+last.RunID
					}
				}
				got = append(got, ids...)
				emptyPage = emptyPage || (limited && len(ids) == 0)
				partialPage = partialPage || (limited && len(ids) > 0)
				if !truncated {
					break
				}
				if nextAt == "" || nextID == "" || (nextAt == at && nextID == id) {
					t.Fatalf("invalid continuation: %q, %q", nextAt, nextID)
				}
				at, id = nextAt, nextID
			}
			if !emptyPage || !partialPage || !slices.Equal(got, want) {
				t.Fatalf("got %v, empty=%v partial=%v; want %v", got, emptyPage, partialPage, want)
			}
		})
	}
}

func TestExperimentSummaryBatchesPreserveAllRunTags(t *testing.T) {
	ctx := t.Context()
	store, _, err := Init(ctx, filepath.Join(t.TempDir(), "summary-batches"), InitOptions{Name: "initial", Project: "initial", Group: "initial"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const at = "2026-09-10T18:05:00Z"
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO experiments (experiment_id,project,name,source,created_at,updated_at)
VALUES ('batch-exp','batch','batch','explicit',?,?)`, at, at); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i < 500)
INSERT INTO runs (run_id,project,experiment_id,run_group_id,state,created_at,index_version)
SELECT printf('run-%04d',i),'batch','batch-exp','group','failed',?,? FROM n`, at, SchemaVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO tags (scope_type,scope_id,key,value) VALUES ('run','run-0500','team','target')`); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 9, 10, 18, 0, 0, 0, time.UTC)
	result, err := store.SearchExperiments(ctx, ExperimentSearchOptions{
		Project: "batch", Start: start, End: start.Add(time.Hour), Tags: map[string]string{"team": "target"},
		Limit: 2, ScanBudget: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Experiments) != 1 || result.Experiments[0].ExperimentID != "batch-exp" || result.Experiments[0].RunCount != 501 {
		t.Fatalf("unexpected experiment summaries: %+v", result.Experiments)
	}
}

func TestLocalExperimentPaginationScale(t *testing.T) {
	if os.Getenv("TAUGRID_LOCAL_SCALE_TEST") != "1" {
		t.Skip("set TAUGRID_LOCAL_SCALE_TEST=1 to run the 20,000-experiment traversal")
	}
	ctx := t.Context()
	store, _, err := Init(ctx, filepath.Join(t.TempDir(), "scale"), InitOptions{Name: "initial", Project: "initial", Group: "initial"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const count = 20000
	const at = "2026-09-10T18:05:00Z"
	if _, err := store.db.ExecContext(ctx, `
WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i < ?)
INSERT INTO experiments (experiment_id,project,name,source,created_at,updated_at)
SELECT printf('item-%05d',i),'scale','batch','explicit',?,? FROM n`, count-1, at, at); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO runs (run_id,project,experiment_id,run_group_id,state,created_at,index_version)
SELECT experiment_id,'scale',experiment_id,'group',
CASE WHEN CAST(substr(experiment_id,6) AS INTEGER) % 1000 = 0 THEN 'succeeded' ELSE 'failed' END,
?,? FROM experiments WHERE project='scale'`, at, SchemaVersion); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 9, 10, 18, 0, 0, 0, time.UTC)
	for _, lifecycle := range []string{"", "succeeded"} {
		name := lifecycle
		if name == "" {
			name = "all"
		}
		t.Run(name, func(t *testing.T) {
			opts := ExperimentSearchOptions{
				Project: "scale", Start: start, End: start.Add(time.Hour), Lifecycle: lifecycle,
				Limit: 50, ScanBudget: 256,
			}
			expected := 0
			emptyPages := 0
			for pages := 0; pages <= count; pages++ {
				result, err := store.SearchExperiments(ctx, opts)
				if err != nil {
					t.Fatal(err)
				}
				for _, experiment := range result.Experiments {
					if lifecycle != "" {
						for expected < count && expected%1000 != 0 {
							expected++
						}
					}
					want := fmt.Sprintf("item-%05d", expected)
					if experiment.ExperimentID != want {
						t.Fatalf("page %d: got %q, want %q", pages, experiment.ExperimentID, want)
					}
					expected++
				}
				if !result.Truncated {
					if lifecycle == "" && expected != count || lifecycle != "" && expected != 19001 {
						t.Fatalf("last expected index %d for %q", expected, lifecycle)
					}
					if lifecycle != "" && emptyPages == 0 {
						t.Fatal("sparse traversal did not exercise an empty continuation page")
					}
					t.Logf("%s: %d pages, %d empty continuation pages", name, pages+1, emptyPages)
					return
				}
				var nextAt, nextID string
				if result.ScanLimited {
					nextAt, nextID = result.ContinuationAt, result.ContinuationID
					if len(result.Experiments) == 0 {
						emptyPages++
					}
				} else {
					last := result.Experiments[len(result.Experiments)-1]
					nextAt, nextID = last.LatestRunAt, last.Project+"\x00"+last.ExperimentID
				}
				if nextAt == "" || nextID == "" || (nextAt == opts.CursorAt && nextID == opts.CursorID) {
					t.Fatalf("page %d did not advance", pages)
				}
				opts.CursorAt, opts.CursorID = nextAt, nextID
			}
			t.Fatal("pagination did not terminate")
		})
	}
}

func BenchmarkLocalExperimentCandidates(b *testing.B) {
	ctx := context.Background()
	store, _, err := Init(ctx, filepath.Join(b.TempDir(), "candidates"), InitOptions{Name: "initial", Project: "initial", Group: "initial"})
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()
	const at = "2026-09-10T18:05:00Z"
	if _, err := store.db.ExecContext(ctx, `
WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i < 19999)
INSERT INTO experiments (experiment_id,project,name,source,created_at,updated_at)
SELECT printf('item-%05d',i),'scale','batch','explicit',?,? FROM n`, at, at); err != nil {
		b.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO runs (run_id,project,experiment_id,run_group_id,state,created_at,index_version)
SELECT experiment_id,'scale',experiment_id,'group','failed',?,?
FROM experiments WHERE project='scale'`, at, SchemaVersion); err != nil {
		b.Fatal(err)
	}
	start := time.Date(2026, 9, 10, 18, 0, 0, 0, time.UTC)
	for _, test := range []struct{ name, cursorID, workspace string }{
		{"first", "", ""},
		{"deep", "item-19000", ""},
		{"workspace-first", "", "workspace-a"},
		{"workspace-deep", "item-19000", "workspace-a"},
	} {
		b.Run(test.name, func(b *testing.B) {
			opts := ExperimentSearchOptions{Workspace: test.workspace, Project: "scale", Start: start, End: start.Add(time.Hour)}
			if test.cursorID != "" {
				opts.CursorAt, opts.CursorID = at, "scale\x00"+test.cursorID
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				candidates, err := store.experimentCandidates(ctx, opts, 51)
				if err != nil {
					b.Fatal(err)
				}
				if len(candidates) != 51 {
					b.Fatalf("got %d candidates, want 51", len(candidates))
				}
			}
		})
	}
}

func TestHistoricalExperimentMembershipUsesChildActivityNotExperimentWrites(t *testing.T) {
	ctx := t.Context()
	store, _, err := Init(ctx, filepath.Join(t.TempDir(), "writes"), InitOptions{Name: "initial", Project: "initial", Group: "initial"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const before, inside, after = "2026-09-10T15:00:00Z", "2026-09-10T18:30:00Z", "2026-09-10T21:00:00Z"
	experiments := []struct{ id, created, updated string }{
		{"empty-created-in", inside, inside},
		{"empty-on-start", "2026-09-10T18:00:00Z", "2026-09-10T18:00:00Z"},
		{"empty-on-end", "2026-09-10T19:00:00Z", "2026-09-10T19:00:00Z"},
		{"empty-updated-in", before, inside},
		{"populated-created-in", inside, inside},
		{"populated-updated-in", before, inside},
		{"child-in", before, before},
		{"foreign-only", inside, inside},
		{"mixed", before, before},
	}
	for _, experiment := range experiments {
		if _, err := store.db.ExecContext(ctx, `INSERT INTO experiments
			(experiment_id,project,name,source,created_at,updated_at)
			VALUES (?,'writes',?,'explicit',?,?)`, experiment.id, experiment.id, experiment.created, experiment.updated); err != nil {
			t.Fatal(err)
		}
	}
	runs := []struct{ id, experiment, workspace, started string }{
		{"old-created", "populated-created-in", "", before},
		{"old-updated", "populated-updated-in", "", before},
		{"active", "child-in", "", inside},
		{"foreign-old", "foreign-only", "workspace-b", before},
		{"mixed-home-old", "mixed", "workspace-a", before},
		{"mixed-foreign-in", "mixed", "workspace-b", inside},
	}
	for _, run := range runs {
		if _, err := store.db.ExecContext(ctx, `INSERT INTO runs
			(run_id,project,experiment_id,run_group_id,state,created_at,started_at,completed_at,index_version)
			VALUES (?,'writes',?,'group','succeeded',?,?,?,?)`, run.id, run.experiment, run.started, run.started, run.started, SchemaVersion); err != nil {
			t.Fatal(err)
		}
		if run.workspace != "" {
			if _, err := store.db.ExecContext(ctx, `INSERT INTO tags(scope_type,scope_id,key,value) VALUES ('run',?,?,?)`,
				run.id, exptelemetry.TauWorkspaceTag, run.workspace); err != nil {
				t.Fatal(err)
			}
		}
	}
	start := time.Date(2026, 9, 10, 18, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	search := func(workspace string, limit int) ExperimentSearchResult {
		t.Helper()
		result, err := store.SearchExperiments(ctx, ExperimentSearchOptions{
			Project: "writes", Workspace: workspace, Start: start, End: end, Limit: limit,
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	ids := func(result ExperimentSearchResult) []string {
		out := []string{}
		for _, experiment := range result.Experiments {
			out = append(out, experiment.ExperimentID)
		}
		slices.Sort(out)
		return out
	}
	for _, test := range []struct {
		workspace string
		want      []string
	}{
		{"", []string{"child-in", "empty-created-in", "empty-on-start", "mixed"}},
		{"workspace-a", []string{"child-in"}},
		{"workspace-b", []string{"child-in", "mixed"}},
	} {
		if got := ids(search(test.workspace, 0)); !slices.Equal(got, test.want) {
			t.Fatalf("workspace %q experiments = %v, want %v", test.workspace, got, test.want)
		}
	}
	first := search("", 1)
	if len(first.Experiments) != 1 || !first.Truncated {
		t.Fatalf("limit=1 page = %+v, want one experiment and truncation", first)
	}
	unbounded, err := store.SearchExperiments(ctx, ExperimentSearchOptions{Project: "writes"})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(unbounded.Experiments); got != len(experiments) {
		t.Fatalf("unranged search returned %d experiments, want all %d", got, len(experiments))
	}
}
