// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package reader

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/config"
	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/store"
)

type ReadParams struct {
	Name     string
	Enabled  bool
	Checks   func(f *CheckFindings) []func() error
	Critical *FindingResult
	Warning  *FindingResult
	OkMsg    string
}

type FindingResult struct {
	Label string
	Base  int
}

func RunChecks(ctx context.Context, db *store.DB, cfg *config.Config, p ReadParams) (Result, error) {
	if !p.Enabled {
		return Result{ExitCode: 0, Message: p.Name + " check disabled"}, nil
	}
	nowUnix := time.Now().Unix()
	maxAge := 2 * cfg.CheckInterval
	if stale := checkGlobalStaleness(db, nowUnix, maxAge); stale != nil {
		return *stale, nil
	}
	f := newCheckFindings(nowUnix, maxAge, cfg.ExpectedGPUs)
	if err := checkPerGPUStaleness(ctx, db, cfg.ExpectedGPUs, nowUnix, maxAge, &f); err != nil {
		return Result{}, err
	}
	for _, check := range p.Checks(&f) {
		if err := check(); err != nil {
			return Result{}, err
		}
	}
	if len(f.staleParts) > 0 && (len(f.Critical) > 0 || len(f.Warning) > 0) {
		f.Parts = append(f.Parts, f.staleParts...)
	}
	if p.Critical != nil && len(f.Critical) > 0 {
		return f.buildResult(f.Critical, cfg, *p.Critical), nil
	}
	if p.Warning != nil && len(f.Warning) > 0 {
		return f.buildResult(f.Warning, cfg, *p.Warning), nil
	}
	if len(f.Stale) > 0 {
		sort.Ints(f.Stale)
		return Result{
			ExitCode:   1,
			Message:    truncateMsg(strings.Join(f.staleParts, "; ")),
			FailedGPUs: f.Stale,
		}, nil
	}
	return Result{ExitCode: 0, Message: p.OkMsg}, nil
}
