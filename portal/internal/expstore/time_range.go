// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expstore

import (
	"fmt"
	"strings"
	"time"
)

func validateSearchRange(since string, start, end time.Time) error {
	if start.IsZero() && end.IsZero() {
		return nil
	}
	if strings.TrimSpace(since) != "" {
		return fmt.Errorf("since cannot be combined with start/end")
	}
	if start.IsZero() || end.IsZero() || !end.After(start) {
		return fmt.Errorf("start and end must both be set and end must be after start")
	}
	return nil
}

func timeRangePredicate(column string) string {
	return fmt.Sprintf("(%s COLLATE tau_rfc3339_nano >= ? COLLATE tau_rfc3339_nano AND %s COLLATE tau_rfc3339_nano < ? COLLATE tau_rfc3339_nano)", column, column)
}

func timeRangeArgs(start, end time.Time) []any {
	return []any{start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano)}
}

func runTimeRangePredicate(start, end time.Time) (string, []any) {
	const created = "CASE WHEN r.created_at_is_registration = 0 THEN r.created_at END"
	const first = "coalesce(nullif(trim(r.started_at), ''), " + created + ") COLLATE tau_rfc3339_nano"
	predicate := "(" + timeRangePredicate(created) + " OR " +
		timeRangePredicate("r.started_at") + " OR " + timeRangePredicate("r.completed_at") +
		" OR EXISTS (SELECT 1 FROM events ev WHERE ev.run_id = r.run_id AND " + timeRangePredicate("ev.time") + ")" +
		" OR (tau_valid_timestamp(" + first + ") AND " + first + ` < ? COLLATE tau_rfc3339_nano AND (
			(r.completed_at COLLATE tau_rfc3339_nano >= ? COLLATE tau_rfc3339_nano AND r.completed_at COLLATE tau_rfc3339_nano >= ` + first + `)
			OR EXISTS (SELECT 1 FROM events ev WHERE ev.run_id = r.run_id
				AND ev.time COLLATE tau_rfc3339_nano >= ? COLLATE tau_rfc3339_nano AND ev.time COLLATE tau_rfc3339_nano >= ` + first + `)
		)) OR EXISTS (SELECT 1 FROM metric_measurements mm WHERE mm.run_id = r.run_id
		  AND mm.wall_time_us >= ? AND mm.wall_time_us < ?))`
	bounds := timeRangeArgs(start, end)
	args := make([]any, 0, 13)
	for range 4 {
		args = append(args, bounds...)
	}
	args = append(args, bounds[1], bounds[0], bounds[0])
	return predicate, append(args, ceilUnixMicro(start), ceilUnixMicro(end))
}

func ceilUnixMicro(value time.Time) int64 {
	micros := value.UnixMicro()
	if value.Nanosecond()%1000 != 0 {
		micros++
	}
	return micros
}
