// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expstore

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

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
