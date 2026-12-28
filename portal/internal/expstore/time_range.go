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
