// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package checks

import (
	"context"
	"fmt"
	"strings"

	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/config"
	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/fieldnames"
	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/reader"
	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/store"
)

type ClocksReader struct{}

func (r *ClocksReader) Name() string { return "clocks" }

const (
	throttleHWSlowdown   uint64 = 0x0000000000000008
	throttleHWThermal    uint64 = 0x0000000000000040
	throttleHWPowerBrake uint64 = 0x0000000000000080
	throttleSWThermal    uint64 = 0x0000000000000020
)

var throttleReasonNames = map[uint64]string{
	throttleHWSlowdown:   "HW_SLOWDOWN",
	throttleHWThermal:    "HW_THERMAL_SLOWDOWN",
	throttleHWPowerBrake: "HW_POWER_BRAKE_SLOWDOWN",
	throttleSWThermal:    "SW_THERMAL_SLOWDOWN",
}

func (r *ClocksReader) Read(ctx context.Context, db *store.DB, cfg *config.Config) (reader.Result, error) {
	return reader.RunChecks(ctx, db, cfg, reader.ReadParams{
		Name:    "clocks",
		Enabled: cfg.Checks.Clocks.Enabled,
		Checks: func(f *reader.CheckFindings) []func() error {
			return []func() error{
				func() error { return r.checkThrottleReasons(ctx, db, f) },
			}
		},
		Warning: &reader.FindingResult{Label: "GPUs throttled", Base: 1},
		OkMsg:   "no problematic clock throttling",
	})
}

func (r *ClocksReader) checkThrottleReasons(ctx context.Context, db *store.DB, f *reader.CheckFindings) error {
	samples, err := f.QueryLatestFreshSamples(ctx, db, fieldnames.ClockThrottleReasons, reader.CoverageRequired)
	if err != nil {
		return fmt.Errorf("query CLOCK_THROTTLE_REASONS: %w", err)
	}
	for _, s := range samples {
		bitmask := uint64(s.Value)
		var reasons []string
		for bit, name := range throttleReasonNames {
			if bitmask&bit != 0 {
				reasons = append(reasons, name)
			}
		}
		if len(reasons) > 0 {
			f.AddWarning(s.GPU, fmt.Sprintf("GPU %d: throttle reasons=[%s]", s.GPU, strings.Join(reasons, ",")))
		}
	}
	return nil
}
