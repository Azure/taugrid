// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package reader

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/fieldnames"
	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/store"
)

const maxClockSkewSeconds int64 = 60

func applyTolerance(failedGPUs []int, maxFailed int, criticalBase int) int {
	if len(failedGPUs) == 0 {
		return 0
	}
	if len(failedGPUs) <= maxFailed {
		return 1
	}
	return criticalBase
}

func isFutureSample(ts, nowUnix int64) bool {
	return ts > nowUnix+maxClockSkewSeconds
}

func isSampleStale(ts, nowUnix int64, maxAge time.Duration) bool {
	if maxAge < 0 {
		maxAge = 0
	}
	return time.Duration(nowUnix-ts)*time.Second > maxAge
}

func checkGlobalStaleness(db *store.DB, nowUnix int64, maxAge time.Duration) *Result {
	ts, err := db.LatestTimestamp()
	if err != nil || ts == 0 {
		return &Result{
			ExitCode: 1,
			Message:  "no data in database — collector may not be running",
		}
	}
	if isFutureSample(ts, nowUnix) {
		return &Result{
			ExitCode: 1,
			Message:  "database has future-dated samples (clock skew detected)",
		}
	}
	if isSampleStale(ts, nowUnix, maxAge) {
		age := time.Duration(nowUnix-ts) * time.Second
		return &Result{
			ExitCode: 1,
			Message:  fmt.Sprintf("data is stale (age=%s, threshold=%s) — collector may be down", age.Round(time.Second), maxAge),
		}
	}
	return nil
}

func checkPerGPUStaleness(ctx context.Context, db *store.DB, expectedGPUs int, nowUnix int64, maxAge time.Duration, f *CheckFindings) error {
	timestamps, err := db.LatestCounterTimestampsByGPU(ctx, fieldnames.LinkStatusFields())
	if err != nil {
		return fmt.Errorf("check per-gpu staleness: %w", err)
	}
	for _, gpu := range collectCheckedGPUIDs(expectedGPUs, timestamps) {
		ts, ok := timestamps[gpu]
		if !ok {
			f.AddStale(gpu, fmt.Sprintf("GPU %d: no samples in database", gpu))
			continue
		}
		if isFutureSample(ts, nowUnix) {
			f.AddStale(gpu, fmt.Sprintf("GPU %d: future-dated sample (clock skew detected)", gpu))
			continue
		}
		if isSampleStale(ts, nowUnix, maxAge) {
			age := time.Duration(nowUnix-ts) * time.Second
			f.AddStale(gpu, fmt.Sprintf("GPU %d: data is stale (age=%s, threshold=%s)", gpu, age.Round(time.Second), maxAge))
		}
	}
	return nil
}

func collectCheckedGPUIDs(expectedGPUs int, timestamps map[int]int64) []int {
	seen := make(map[int]bool, max(expectedGPUs, 0)+len(timestamps))
	var gpus []int
	for g := 0; g < expectedGPUs; g++ {
		seen[g] = true
		gpus = append(gpus, g)
	}
	var extra []int
	for g := range timestamps {
		if !seen[g] {
			extra = append(extra, g)
		}
	}
	sort.Ints(extra)
	return append(gpus, extra...)
}

func AppendUnique(s []int, v int) []int {
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}

func ComputeDeltas(samples []store.Sample) map[int]float64 {
	type minMax struct {
		first, last float64
		firstTs     int64
		lastTs      int64
	}
	perGPU := make(map[int]*minMax)
	for _, s := range samples {
		mm, ok := perGPU[s.GPU]
		if !ok {
			perGPU[s.GPU] = &minMax{first: s.Value, last: s.Value, firstTs: s.Timestamp, lastTs: s.Timestamp}
			continue
		}
		if s.Timestamp < mm.firstTs {
			mm.first = s.Value
			mm.firstTs = s.Timestamp
		}
		if s.Timestamp > mm.lastTs {
			mm.last = s.Value
			mm.lastTs = s.Timestamp
		}
	}
	rates := make(map[int]float64)
	for gpu, mm := range perGPU {
		delta := mm.last - mm.first
		if delta > 0 {
			rates[gpu] = delta
		} else if delta < 0 {
			if mm.last > 0 {
				rates[gpu] = mm.last
			}
		}
	}
	return rates
}
