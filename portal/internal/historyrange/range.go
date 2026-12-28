// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Package historyrange validates historical time-range query parameters.
package historyrange

import (
	"fmt"
	"net/url"
	"strings"
	"time"
)

const MaxWindow = 30 * 24 * time.Hour

type Range struct {
	Window time.Duration
	Start  time.Time
	End    time.Time
	Since  string
	Custom bool
}

func Parse(q url.Values, allowSince bool) (Range, error) {
	return ParseAt(q, allowSince, time.Now())
}

func ParseAt(q url.Values, allowSince bool, now time.Time) (Range, error) {
	window, hasWindow, err := singleValue(q, "window")
	if err != nil {
		return Range{}, err
	}
	start, hasStart, err := singleValue(q, "start")
	if err != nil {
		return Range{}, err
	}
	end, hasEnd, err := singleValue(q, "end")
	if err != nil {
		return Range{}, err
	}
	since, hasSince, err := singleValue(q, "since")
	if err != nil {
		return Range{}, err
	}
	if hasSince && !allowSince {
		return Range{}, fmt.Errorf("since is not supported for this endpoint")
	}
	if hasSince && (hasWindow || hasStart || hasEnd) {
		return Range{}, fmt.Errorf("since cannot be combined with window/start/end")
	}
	if hasWindow && (hasStart || hasEnd) {
		return Range{}, fmt.Errorf("use either window or start/end, not both")
	}
	if hasSince {
		if since == "" {
			return Range{}, fmt.Errorf("since must not be empty")
		}
		return Range{Since: since}, nil
	}
	if hasWindow {
		duration, parseErr := time.ParseDuration(window)
		if parseErr != nil || duration <= 0 || duration > MaxWindow {
			return Range{}, fmt.Errorf("window must be a positive duration no greater than %s", MaxWindow)
		}
		now = now.UTC()
		return Range{Window: duration, Start: now.Add(-duration), End: now}, nil
	}
	if !hasStart && !hasEnd {
		return Range{}, nil
	}
	if !hasStart || !hasEnd || start == "" || end == "" {
		return Range{}, fmt.Errorf("custom history range requires both start and end RFC3339 timestamps")
	}
	startTime, parseErr := time.Parse(time.RFC3339Nano, start)
	if parseErr != nil {
		return Range{}, fmt.Errorf("start must be an RFC3339 timestamp")
	}
	endTime, parseErr := time.Parse(time.RFC3339Nano, end)
	if parseErr != nil {
		return Range{}, fmt.Errorf("end must be an RFC3339 timestamp")
	}
	if !endTime.After(startTime) {
		return Range{}, fmt.Errorf("end must be after start")
	}
	duration := endTime.Sub(startTime)
	if duration > MaxWindow {
		return Range{}, fmt.Errorf("custom history range must not exceed %s", MaxWindow)
	}
	return Range{Window: duration, Start: startTime.UTC(), End: endTime.UTC(), Custom: true}, nil
}

func (r Range) IsEmpty() bool {
	return r.Start.IsZero() && r.End.IsZero() && r.Since == ""
}

func (r Range) RelativeWindow() time.Duration {
	if r.Custom {
		return 0
	}
	return r.Window
}

func (r Range) IsHourAligned() bool {
	return !r.Custom || (r.Start.UTC().Truncate(time.Hour).Equal(r.Start.UTC()) &&
		r.End.UTC().Truncate(time.Hour).Equal(r.End.UTC()))
}

func singleValue(q url.Values, name string) (string, bool, error) {
	values, ok := q[name]
	if !ok {
		return "", false, nil
	}
	if len(values) != 1 {
		return "", true, fmt.Errorf("%s must be specified exactly once", name)
	}
	return strings.TrimSpace(values[0]), true, nil
}
