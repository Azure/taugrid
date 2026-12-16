// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package runs

import (
	"fmt"
	"strings"
)

const StatusFilterActive = "active"

var validStatusFilters = []string{
	StatusFilterActive,
	"pending",
	"running",
	"initializing",
	"suspended",
	"suspending",
	"new",
	"retrying",
	"waiting",
	"complete",
	"succeeded",
	"failed",
	"stopped",
	"cancelled",
	"stale",
}

func ValidStatusFilters() []string {
	out := make([]string, len(validStatusFilters))
	copy(out, validStatusFilters)
	return out
}

func ParseStatusFilter(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	return parseStatusFilters([]string{raw})
}

func parseStatusFilters(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		parts := strings.Split(value, ",")
		for _, part := range parts {
			canonical, ok := canonicalStatusFilter(part)
			if !ok {
				return nil, invalidStatusFilterError(strings.TrimSpace(part))
			}
			if _, dup := seen[canonical]; dup {
				continue
			}
			seen[canonical] = struct{}{}
			out = append(out, canonical)
		}
	}
	return out, nil
}

func canonicalStatusFilter(value string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	switch normalized {
	case StatusFilterActive,
		"pending",
		"running",
		"initializing",
		"suspended",
		"suspending",
		"new",
		"retrying",
		"waiting",
		"complete",
		"succeeded",
		"failed",
		"stopped",
		"cancelled",
		"stale":
		return normalized, true
	case "canceled":
		return "cancelled", true
	default:
		return "", false
	}
}

func invalidStatusFilterError(value string) error {
	return fmt.Errorf("invalid status filter %q: valid values are %s", value, strings.Join(validStatusFilters, ", "))
}

func filterStatuses(rows []Run, filters []string) []Run {
	if len(filters) == 0 {
		return rows
	}
	filtered := make([]Run, 0, len(rows))
	for _, run := range rows {
		if matchesAnyStatus(run.Status, filters) {
			filtered = append(filtered, run)
		}
	}
	return filtered
}

func matchesAnyStatus(status string, filters []string) bool {
	normalized := strings.ToLower(strings.TrimSpace(status))
	if normalized == "" {
		return false
	}
	if normalized == "canceled" {
		normalized = "cancelled"
	}
	for _, filter := range filters {
		if filter == StatusFilterActive {
			if !isTerminalStatus(normalized) {
				return true
			}
			continue
		}
		if normalized == filter {
			return true
		}
	}
	return false
}

func isTerminalStatus(normalized string) bool {
	switch normalized {
	case "complete", "completed", "succeeded", "failed", "stopped", "cancelled", "canceled":
		return true
	default:
		return false
	}
}
