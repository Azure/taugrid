// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Azure/taugrid/core/exptelemetry"
	"github.com/parquet-go/parquet-go"
)

const measurementIndexWarning = "Historical measurement coverage is incomplete; run experiment index-measurements for this store."

// MeasurementBackfill reports progress. NextFile resumes after the last
// inspected file; restart without it to retry failed files.
type MeasurementBackfill struct {
	Indexed  int      `json:"indexed"`
	NextFile string   `json:"next_file,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

func indexMetricMeasurements(ctx context.Context, tx *sql.Tx, file MetricFileRecord, read func(func(windowMetricRow) error) error) error {
	stmt, err := tx.PrepareContext(ctx, "INSERT OR IGNORE INTO metric_measurements(run_id, wall_time_us, file_id) VALUES (?, ?, ?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	samples, err := tx.PrepareContext(ctx, `
INSERT OR IGNORE INTO metric_window_samples(file_id, row_ordinal, run_id, wall_time_us, metric_name, step, value)
VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer samples.Close()
	var ordinal int64
	if err := read(func(row windowMetricRow) error {
		rowOrdinal := ordinal
		ordinal++
		if row.WallTime == nil {
			return nil
		}
		if _, err := stmt.ExecContext(ctx, file.RunID, *row.WallTime, file.FileID); err != nil {
			return err
		}
		name := strings.TrimSpace(row.MetricName)
		if name == "" {
			return nil
		}
		var value any
		if !math.IsNaN(row.Value) && !math.IsInf(row.Value, 0) {
			value = row.Value
		}
		_, err := samples.ExecContext(ctx, file.FileID, rowOrdinal, file.RunID, *row.WallTime, name, row.Step, value)
		return err
	}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO metric_measurement_files(file_id) VALUES (?)", file.FileID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO metric_window_files(file_id) VALUES (?)", file.FileID)
	return err
}

type windowMetricRow struct {
	MetricName string  `parquet:"metric_name"`
	Step       *int64  `parquet:"step,optional"`
	WallTime   *int64  `parquet:"wall_time,timestamp(microsecond),optional"`
	Value      float64 `parquet:"value"`
}

// BackfillMeasurements indexes up to limit pending files without holding
// all their rows in memory. It commits or rolls back each file separately.
func (s *Store) BackfillMeasurements(ctx context.Context, after string, limit int) (MeasurementBackfill, error) {
	var result MeasurementBackfill
	if limit < 1 || limit > 100 {
		return result, fmt.Errorf("measurement backfill limit must be between 1 and 100")
	}
	lock, err := acquireStoreWriteLock(ctx, s.Root)
	if err != nil {
		return result, err
	}
	defer lock.release()
	root, err := os.OpenRoot(s.Root)
	if err != nil {
		return result, err
	}
	defer root.Close()

	files, err := s.pendingMeasurementFiles(ctx, after, limit+1)
	if err != nil {
		return result, err
	}
	if len(files) > limit {
		files = files[:limit]
		result.NextFile = files[len(files)-1].FileID
	}
	for _, file := range files {
		err := s.backfillMeasurementFile(ctx, root, file)
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("could not index metric file %s: %v", file.FileID, err))
			continue
		}
		result.Indexed++
	}
	return result, nil
}

func (s *Store) pendingMeasurementFiles(ctx context.Context, after string, limit int) ([]MetricFileRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT f.file_id, f.path, f.format, f.run_id, r.project, r.run_group_id, f.created_at, f.row_count
FROM metric_files f JOIN runs r ON r.run_id = f.run_id
WHERE f.file_id > ? AND (NOT EXISTS (SELECT 1 FROM metric_measurement_files ix WHERE ix.file_id = f.file_id)
  OR NOT EXISTS (SELECT 1 FROM metric_window_files w WHERE w.file_id = f.file_id)
  OR NOT EXISTS (SELECT 1 FROM metric_summary_files summary WHERE summary.file_id = f.file_id))
ORDER BY f.file_id LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []MetricFileRecord
	for rows.Next() {
		var file MetricFileRecord
		if err := rows.Scan(&file.FileID, &file.Path, &file.Format, &file.RunID, &file.Project, &file.RunGroupID, &file.CreatedAt, &file.RowCount); err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, rows.Err()
}

func (s *Store) backfillMeasurementFile(ctx context.Context, root *os.Root, file MetricFileRecord) error {
	if !strings.EqualFold(file.Format, "parquet") {
		return fmt.Errorf("unsupported metric file format %q", file.Format)
	}
	input, err := root.Open(filepath.FromSlash(file.Path))
	if err != nil {
		return err
	}
	defer input.Close()
	data, err := openRegisteredMetricParquet(input, file.RowCount)
	if err != nil {
		return err
	}
	column := data.Root().Column("wall_time")
	if column == nil || !column.Leaf() || column.Type().String() != parquet.Timestamp(parquet.Microsecond).Type().String() {
		return fmt.Errorf("expected a microsecond wall_time column")
	}
	for _, field := range []string{"metric_name", "value"} {
		if column := data.Root().Column(field); column == nil || !column.Leaf() {
			return fmt.Errorf("expected a scalar %s column", field)
		}
	}
	conv, err := parquet.Convert(parquet.SchemaOf(new(windowMetricRow)), data.Schema())
	if err != nil {
		return fmt.Errorf("project metric columns: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	summarized, err := metricSummaryFileProcessed(ctx, tx, file.FileID)
	if err != nil {
		return err
	}
	builders := metricSummaryBuilders{}
	if err := indexMetricMeasurements(ctx, tx, file, func(add func(windowMetricRow) error) error {
		return readRegisteredMetricRows(ctx, data, conv, file.RowCount, func(row windowMetricRow, ordinal int64) error {
			if !summarized {
				builders.add(file, MetricRow{MetricName: row.MetricName, Step: row.Step, WallTime: row.WallTime, Value: row.Value}, ordinal)
			}
			return add(row)
		})
	}); err != nil {
		return err
	}
	if !summarized {
		if _, err := ensureMetricSummaryRecordsTx(ctx, tx, builders.summaries(), []MetricFileRecord{file}); err != nil {
			return fmt.Errorf("backfill retained metric summaries: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO metric_summary_files(file_id, run_id, summarized_at) VALUES (?, ?, ?)`,
			file.FileID, file.RunID, time.Now().UTC().Format(time.RFC3339)); err != nil {
			return fmt.Errorf("record retained metric summary backfill: %w", err)
		}
	}
	return tx.Commit()
}

func openRegisteredMetricParquet(input *os.File, rowCount int64) (*parquet.File, error) {
	stat, err := input.Stat()
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() {
		return nil, fmt.Errorf("metric file is not a regular file")
	}
	data, err := parquet.OpenFile(input, stat.Size())
	if err != nil {
		return nil, err
	}
	if data.NumRows() != rowCount {
		return nil, fmt.Errorf("Parquet row count %d does not match registered row count %d", data.NumRows(), rowCount)
	}
	return data, nil
}

func readRegisteredMetricRows[T any](ctx context.Context, data *parquet.File, conv parquet.Conversion, rowCount int64, add func(T, int64) error) error {
	buf := make([]T, 1024)
	var ordinal int64
	for _, group := range data.RowGroups() {
		if err := readMetricGroup(ctx, parquet.ConvertRowGroup(group, conv), buf, func(row T) error {
			if ordinal >= rowCount {
				return fmt.Errorf("decoded row count exceeds registered row count %d", rowCount)
			}
			if err := add(row, ordinal); err != nil {
				return err
			}
			ordinal++
			return nil
		}); err != nil {
			return err
		}
	}
	if ordinal != rowCount {
		return fmt.Errorf("decoded row count %d does not match registered row count %d", ordinal, rowCount)
	}
	return ctx.Err()
}

func readMetricGroup[T any](ctx context.Context, group parquet.RowGroup, buf []T, add func(T) error) (err error) {
	reader := parquet.NewGenericRowGroupReader[T](group)
	defer func() { err = errors.Join(err, reader.Close()) }()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := reader.Read(buf)
		for _, row := range buf[:n] {
			if err := add(row); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
}

func (s *Store) measurementIndexIncomplete(ctx context.Context, workspace, project, experiment string) (bool, error) {
	query := `SELECT EXISTS (
SELECT 1 FROM metric_files mf JOIN runs r ON r.run_id = mf.run_id
WHERE (? = '' OR r.project = ?) AND (? = '' OR r.experiment_id = ?)
  AND (NOT EXISTS (SELECT 1 FROM metric_measurement_files ix WHERE ix.file_id = mf.file_id)
    OR NOT EXISTS (SELECT 1 FROM metric_window_files w WHERE w.file_id = mf.file_id)
    OR NOT EXISTS (SELECT 1 FROM metric_summary_files summary WHERE summary.file_id = mf.file_id))`
	args := []any{project, project, experiment, experiment}
	if workspace != "" {
		query += " AND " + workspaceRunClause
		args = append(args, exptelemetry.TauWorkspaceTag, workspace, exptelemetry.TauWorkspaceTag)
	}
	var incomplete bool
	err := s.db.QueryRowContext(ctx, query+")", args...).Scan(&incomplete)
	return incomplete, err
}

const windowMetricSummariesSQL = `
WITH window_rows AS (
  SELECT s.*, f.created_at, row_number() OVER (
    PARTITION BY s.run_id, s.metric_name
    ORDER BY s.value IS NULL, s.step DESC NULLS LAST, s.wall_time_us DESC,
             f.created_at DESC, s.file_id DESC, s.row_ordinal DESC
  ) AS rank
  FROM json_each(?) selected
  CROSS JOIN metric_window_samples s ON s.run_id = selected.value AND s.wall_time_us >= ? AND s.wall_time_us < ?
  JOIN metric_files f ON f.file_id = s.file_id
  WHERE NOT EXISTS (
    SELECT 1 FROM metric_files pending
    WHERE pending.run_id = s.run_id AND NOT EXISTS (
      SELECT 1 FROM metric_window_files covered WHERE covered.file_id = pending.file_id
    )
  )
)
SELECT s.run_id, r.project, r.run_group_id, s.metric_name,
       count(*), count(s.value), count(*) - count(s.value), min(s.step), max(s.step),
       max(CASE WHEN rank = 1 AND s.value IS NOT NULL THEN s.step END),
       max(CASE WHEN rank = 1 AND s.value IS NOT NULL THEN s.wall_time_us END),
       max(CASE WHEN rank = 1 THEN s.value END), min(s.value), max(s.value), max(s.created_at),
       coalesce(max(CASE WHEN rank = 1 AND s.value IS NOT NULL THEN s.file_id END), '')
FROM window_rows s JOIN runs r ON r.run_id = s.run_id
GROUP BY s.run_id, s.metric_name, r.project, r.run_group_id
ORDER BY s.run_id, s.metric_name`

func (s *Store) windowMetricSummariesByRun(ctx context.Context, runIDs []string, start, end time.Time) (map[string][]MetricSummaryRecord, error) {
	out := make(map[string][]MetricSummaryRecord)
	if len(runIDs) == 0 {
		return out, nil
	}
	ids, err := json.Marshal(runIDs)
	if err != nil {
		return nil, fmt.Errorf("encode window run IDs: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, windowMetricSummariesSQL, string(ids), ceilUnixMicro(start), ceilUnixMicro(end))
	if err != nil {
		return nil, fmt.Errorf("read window metric summaries: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		summary, err := scanMetricSummaryRecord(rows)
		if err != nil {
			return nil, err
		}
		out[summary.RunID] = append(out[summary.RunID], summary)
	}
	return out, rows.Err()
}
