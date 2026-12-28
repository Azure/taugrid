// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package historyrange

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestParseAtRelativeAndCustomRanges(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.FixedZone("local", 8*60*60))
	tests := []struct {
		name      string
		query     url.Values
		wantStart time.Time
		wantEnd   time.Time
		wantError string
	}{
		{
			name:      "relative",
			query:     url.Values{"window": {"24h"}},
			wantStart: now.UTC().Add(-24 * time.Hour),
			wantEnd:   now.UTC(),
		},
		{
			name:      "custom",
			query:     url.Values{"start": {"2026-12-01T10:00:00+08:00"}, "end": {"2026-12-02T10:00:00+08:00"}},
			wantStart: time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2026, 12, 2, 2, 0, 0, 0, time.UTC),
		},
		{
			name:      "repeated start",
			query:     url.Values{"start": {"2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z"}, "end": {"2026-12-03T00:00:00Z"}},
			wantError: "exactly once",
		},
		{
			name:      "partial custom range",
			query:     url.Values{"start": {"2026-12-01T00:00:00Z"}},
			wantError: "requires both",
		},
		{
			name:      "reversed custom range",
			query:     url.Values{"start": {"2026-12-02T00:00:00Z"}, "end": {"2026-12-01T00:00:00Z"}},
			wantError: "after start",
		},
		{
			name:      "range over limit",
			query:     url.Values{"start": {"2026-11-27T00:00:00Z"}, "end": {"2026-12-28T00:00:00Z"}},
			wantError: "must not exceed",
		},
		{
			name:      "unknown endpoint parameter",
			query:     url.Values{"window": {"1h"}, "since": {"7d"}},
			wantError: "cannot be combined",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ParseAt(test.query, true, now)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("ParseAt() error = %v, want containing %q", err, test.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !got.Start.Equal(test.wantStart) || !got.End.Equal(test.wantEnd) {
				t.Fatalf("range = %s to %s, want %s to %s", got.Start, got.End, test.wantStart, test.wantEnd)
			}
		})
	}
}

func TestParseAtLegacySinceAndEmptyQuery(t *testing.T) {
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	got, err := ParseAt(url.Values{"since": {"7d"}}, true, now)
	if err != nil || got.Since != "7d" {
		t.Fatalf("legacy since = %+v, %v", got, err)
	}
	if _, err := ParseAt(url.Values{"since": {"7d"}}, false, now); err == nil {
		t.Fatal("ParseAt() accepted since when disabled")
	}
	empty, err := ParseAt(url.Values{}, false, now)
	if err != nil || !empty.Start.IsZero() || !empty.End.IsZero() {
		t.Fatalf("empty range = %+v, %v", empty, err)
	}
}

func TestParseAtRejectsInvalidWindowAndCustomTimestamp(t *testing.T) {
	now := time.Now().UTC()
	for _, query := range []url.Values{
		{"window": {"0s"}},
		{"window": {"721h"}},
		{"window": {"tomorrow"}},
		{"start": {"bad"}, "end": {"2026-12-28T00:00:00Z"}},
	} {
		if _, err := ParseAt(query, false, now); err == nil {
			t.Fatalf("ParseAt(%v) succeeded, want error", query)
		}
	}
}
