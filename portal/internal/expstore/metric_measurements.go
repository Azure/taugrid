// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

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

func indexMetricMeasurements(ctx context.Context, tx *sql.Tx, file MetricFileRecord, read func(func(int64) error) error) error {
	stmt, err := tx.PrepareContext(ctx, "INSERT OR IGNORE INTO metric_measurements(run_id, wall_time_us, file_id) VALUES (?, ?, ?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	if err := read(func(value int64) error {
		_, err := stmt.ExecContext(ctx, file.RunID, value, file.FileID)
		return err
	}); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO metric_measurement_files(file_id) VALUES (?)", file.FileID)
	return err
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
SELECT f.file_id, f.path, f.format, f.run_id
FROM metric_files f JOIN runs r ON r.run_id = f.run_id
WHERE f.file_id > ? AND NOT EXISTS (SELECT 1 FROM metric_measurement_files ix WHERE ix.file_id = f.file_id)
ORDER BY f.file_id LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []MetricFileRecord
	for rows.Next() {
		var file MetricFileRecord
		if err := rows.Scan(&file.FileID, &file.Path, &file.Format, &file.RunID); err != nil {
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
	stat, err := input.Stat()
	if err != nil {
		return err
	}
	if !stat.Mode().IsRegular() {
		return fmt.Errorf("metric file is not a regular file")
	}
	data, err := parquet.OpenFile(input, stat.Size())
	if err != nil {
		return err
	}
	column := data.Root().Column("wall_time")
	if column == nil || !column.Leaf() || column.Type().String() != parquet.Timestamp(parquet.Microsecond).Type().String() {
		return fmt.Errorf("expected a microsecond wall_time column")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := indexMetricMeasurements(ctx, tx, file, func(add func(int64) error) (err error) {
		pages := column.Pages()
		defer func() { err = errors.Join(err, pages.Close()) }()
		values := make([]parquet.Value, 1024)
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			page, err := pages.ReadPage()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			err = readMeasurementPage(page.Values(), values, add)
			parquet.Release(page)
			if err != nil {
				return err
			}
		}
	}); err != nil {
		return err
	}
	return tx.Commit()
}

func readMeasurementPage(reader parquet.ValueReader, buf []parquet.Value, add func(int64) error) error {
	for {
		n, err := reader.ReadValues(buf)
		for _, value := range buf[:n] {
			if !value.IsNull() {
				if err := add(value.Int64()); err != nil {
					return err
				}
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
  AND NOT EXISTS (SELECT 1 FROM metric_measurement_files ix WHERE ix.file_id = mf.file_id)`
	args := []any{project, project, experiment, experiment}
	if workspace != "" {
		query += " AND " + workspaceRunClause
		args = append(args, exptelemetry.TauWorkspaceTag, workspace, exptelemetry.TauWorkspaceTag)
	}
	var incomplete bool
	err := s.db.QueryRowContext(ctx, query+")", args...).Scan(&incomplete)
	return incomplete, err
}
