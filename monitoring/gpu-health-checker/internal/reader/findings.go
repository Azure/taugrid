// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package reader

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/config"
	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/store"
)

type CheckFindings struct {
	Critical     []int
	Warning      []int
	Stale        []int
	Parts        []string
	staleParts   []string
	staleSet     map[int]bool
	nowUnix      int64
	maxAge       time.Duration
	expectedGPUs int
	hasWindow    bool
}

func newCheckFindings(nowUnix int64, maxAge time.Duration, expectedGPUs int) CheckFindings {
	if maxAge < 0 {
		maxAge = 0
	}
	return CheckFindings{
		nowUnix:      nowUnix,
		maxAge:       maxAge,
		expectedGPUs: expectedGPUs,
		hasWindow:    true,
	}
}

func (f *CheckFindings) Cutoff() time.Time {
	if !f.hasWindow {
		return time.Time{}
	}
	return time.Unix(f.nowUnix, 0).Add(-f.maxAge)
}

func (f *CheckFindings) AddCritical(gpu int, msg string) {
	f.Critical = AppendUnique(f.Critical, gpu)
	f.Parts = append(f.Parts, msg)
}

func (f *CheckFindings) AddWarning(gpu int, msg string) {
	f.Warning = AppendUnique(f.Warning, gpu)
	f.Parts = append(f.Parts, msg)
}

func (f *CheckFindings) AddNote(msg string) {
	f.Parts = append(f.Parts, msg)
}

func (f *CheckFindings) AddStale(gpu int, msg string) {
	if f.staleSet == nil {
		f.staleSet = make(map[int]bool)
	}
	if f.staleSet[gpu] {
		return
	}
	f.staleSet[gpu] = true
	f.Stale = append(f.Stale, gpu)
	f.staleParts = append(f.staleParts, msg)
}

type CoverageMode int

const (
	CoverageOptional CoverageMode = iota
	CoverageIfSupported
	CoverageRequired
)

func (f *CheckFindings) QueryLatestFreshSamples(ctx context.Context, db *store.DB, field string, coverage CoverageMode) ([]store.Sample, error) {
	samples, err := db.QueryLatestSamples(ctx, field)
	if err != nil {
		return nil, err
	}
	if !f.hasWindow {
		return samples, nil
	}
	fresh := make([]store.Sample, 0, len(samples))
	seenFreshGPU := make(map[int]bool, len(samples))
	for _, s := range samples {
		if isFutureSample(s.Timestamp, f.nowUnix) {
			f.AddStale(s.GPU, fmt.Sprintf("%s: %s has future-dated sample (clock skew detected)", entityLabel(s.GPU), field))
			continue
		}
		if isSampleStale(s.Timestamp, f.nowUnix, f.maxAge) {
			age := time.Duration(f.nowUnix-s.Timestamp) * time.Second
			f.AddStale(s.GPU, fmt.Sprintf("%s: %s data is stale (age=%s, threshold=%s)", entityLabel(s.GPU), field, age.Round(time.Second), f.maxAge))
			continue
		}
		fresh = append(fresh, s)
		if s.GPU >= 0 {
			seenFreshGPU[s.GPU] = true
		}
	}
	needsCoverage := coverage == CoverageRequired || (coverage == CoverageIfSupported && len(seenFreshGPU) > 0)
	if needsCoverage && f.expectedGPUs > 0 {
		for g := 0; g < f.expectedGPUs; g++ {
			if !seenFreshGPU[g] {
				f.AddStale(g, fmt.Sprintf("GPU %d: missing fresh %s samples", g, field))
			}
		}
	}
	return fresh, nil
}

func (f *CheckFindings) CheckFieldFreshness(ctx context.Context, db *store.DB, field string, coverage CoverageMode) error {
	_, err := f.QueryLatestFreshSamples(ctx, db, field, coverage)
	return err
}

func entityLabel(gpu int) string {
	if gpu < 0 {
		return fmt.Sprintf("NVSwitch %d", -(gpu + 1))
	}
	return fmt.Sprintf("GPU %d", gpu)
}

func (f *CheckFindings) buildResult(gpus []int, cfg *config.Config, fr FindingResult) Result {
	if fr.Label == "" {
		return Result{
			ExitCode:   fr.Base,
			Message:    truncateMsg(strings.Join(f.Parts, "; ")),
			FailedGPUs: gpus,
		}
	}
	code := applyTolerance(gpus, cfg.MaxFailedGPUs, fr.Base)
	msg := fmt.Sprintf("%s — %d/%d %s, tolerance %d",
		strings.Join(f.Parts, "; "), len(gpus), cfg.ExpectedGPUs, fr.Label, cfg.MaxFailedGPUs)
	return Result{ExitCode: code, Message: truncateMsg(msg), FailedGPUs: gpus}
}

func truncateMsg(msg string) string {
	const maxLen = 4096
	if len(msg) > maxLen {
		return msg[:maxLen] + " [TRUNCATED]"
	}
	return msg
}
