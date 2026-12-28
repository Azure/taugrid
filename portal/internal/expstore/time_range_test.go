// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expstore

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Azure/taugrid/core/exptelemetry"
	"github.com/parquet-go/parquet-go"
)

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
