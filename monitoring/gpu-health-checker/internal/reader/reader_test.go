// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package reader

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/config"
	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/store"
)

func TestComputeDeltas_NormalIncrease(t *testing.T) {
	samples := []store.Sample{
		{Timestamp: 100, GPU: 0, Value: 10},
		{Timestamp: 110, GPU: 0, Value: 20},
		{Timestamp: 120, GPU: 0, Value: 30},
	}
	rates := ComputeDeltas(samples)
	if got := rates[0]; got != 20 {
		t.Errorf("GPU 0 rate = %v, want 20", got)
	}
}

func TestComputeDeltas_NoChange(t *testing.T) {
	samples := []store.Sample{
		{Timestamp: 100, GPU: 0, Value: 5},
		{Timestamp: 110, GPU: 0, Value: 5},
	}
	rates := ComputeDeltas(samples)
	if _, ok := rates[0]; ok {
		t.Errorf("GPU 0 should not appear in rates when delta=0")
	}
}

func TestComputeDeltas_CounterWraparound(t *testing.T) {
	samples := []store.Sample{
		{Timestamp: 100, GPU: 0, Value: 1000},
		{Timestamp: 110, GPU: 0, Value: 3},
	}
	rates := ComputeDeltas(samples)
	if got := rates[0]; got != 3 {
		t.Errorf("GPU 0 rate = %v, want 3 (post-reset value)", got)
	}
}

func TestComputeDeltas_WraparoundToZero(t *testing.T) {
	samples := []store.Sample{
		{Timestamp: 100, GPU: 0, Value: 500},
		{Timestamp: 110, GPU: 0, Value: 0},
	}
	rates := ComputeDeltas(samples)
	if _, ok := rates[0]; ok {
		t.Errorf("GPU 0 should not appear when counter resets to 0")
	}
}

func TestComputeDeltas_MultipleGPUs(t *testing.T) {
	samples := []store.Sample{
		{Timestamp: 100, GPU: 0, Value: 0},
		{Timestamp: 100, GPU: 1, Value: 10},
		{Timestamp: 110, GPU: 0, Value: 5},
		{Timestamp: 110, GPU: 1, Value: 10},
	}
	rates := ComputeDeltas(samples)
	if got := rates[0]; got != 5 {
		t.Errorf("GPU 0 rate = %v, want 5", got)
	}
	if _, ok := rates[1]; ok {
		t.Errorf("GPU 1 should not appear (no change)")
	}
}

func TestComputeDeltas_OutOfOrderTimestamps(t *testing.T) {
	samples := []store.Sample{
		{Timestamp: 120, GPU: 0, Value: 30},
		{Timestamp: 100, GPU: 0, Value: 10},
		{Timestamp: 110, GPU: 0, Value: 20},
	}
	rates := ComputeDeltas(samples)
	if got := rates[0]; got != 20 {
		t.Errorf("GPU 0 rate = %v, want 20", got)
	}
}

func TestComputeDeltas_EmptySamples(t *testing.T) {
	rates := ComputeDeltas(nil)
	if len(rates) != 0 {
		t.Errorf("expected empty rates, got %v", rates)
	}
}

func TestComputeDeltas_SingleSample(t *testing.T) {
	samples := []store.Sample{
		{Timestamp: 100, GPU: 0, Value: 42},
	}
	rates := ComputeDeltas(samples)
	if _, ok := rates[0]; ok {
		t.Errorf("single sample should not produce a rate")
	}
}

func TestAppendUnique(t *testing.T) {
	s := []int{1, 2, 3}
	s = AppendUnique(s, 2)
	if len(s) != 3 {
		t.Errorf("AppendUnique duplicate: len=%d, want 3", len(s))
	}
	s = AppendUnique(s, 4)
	if len(s) != 4 {
		t.Errorf("AppendUnique new: len=%d, want 4", len(s))
	}
}

func TestAppendUnique_Empty(t *testing.T) {
	s := AppendUnique(nil, 1)
	if len(s) != 1 || s[0] != 1 {
		t.Errorf("AppendUnique nil: got %v, want [1]", s)
	}
}

func TestApplyTolerance_NoFailures(t *testing.T) {
	code := applyTolerance(nil, 1, 2)
	if code != 0 {
		t.Errorf("no failures: code=%d, want 0", code)
	}
}

func TestApplyTolerance_WithinTolerance(t *testing.T) {
	code := applyTolerance([]int{0}, 1, 2)
	if code != 1 {
		t.Errorf("within tolerance: code=%d, want 1", code)
	}
}

func TestApplyTolerance_ExceedsTolerance(t *testing.T) {
	code := applyTolerance([]int{0, 1}, 1, 2)
	if code != 2 {
		t.Errorf("exceeds tolerance: code=%d, want 2", code)
	}
}

func TestApplyTolerance_ZeroTolerance(t *testing.T) {
	code := applyTolerance([]int{0}, 0, 2)
	if code != 2 {
		t.Errorf("zero tolerance: code=%d, want 2", code)
	}
}

func newReaderTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func testReaderConfig(expectedGPUs int) *config.Config {
	return &config.Config{
		ExpectedGPUs:  expectedGPUs,
		GPUType:       "H100",
		MaxFailedGPUs: 0,
		CheckInterval: 60 * time.Second,
	}
}

func TestRunChecks_GlobalStates(t *testing.T) {
	ctx := context.Background()
	cfg := testReaderConfig(2)
	params := ReadParams{
		Name:    "test",
		Enabled: true,
		Checks:  func(*CheckFindings) []func() error { return nil },
		OkMsg:   "ok",
	}

	t.Run("empty db", func(t *testing.T) {
		db := newReaderTestDB(t)
		res, err := RunChecks(ctx, db, cfg, params)
		if err != nil {
			t.Fatalf("RunChecks: %v", err)
		}
		if res.ExitCode != 1 || !strings.Contains(res.Message, "no data in database") {
			t.Errorf("got %+v, want ExitCode=1 with no data message", res)
		}
	})

	t.Run("future samples", func(t *testing.T) {
		db := newReaderTestDB(t)
		now := time.Now().Unix()
		if err := db.InsertSamples([]store.Sample{
			{Timestamp: now + 120, GPU: 0, Field: "GPU_TEMP", Value: 50},
			{Timestamp: now, GPU: 1, Field: "GPU_TEMP", Value: 50},
		}); err != nil {
			t.Fatalf("insert: %v", err)
		}
		res, err := RunChecks(ctx, db, cfg, params)
		if err != nil {
			t.Fatalf("RunChecks: %v", err)
		}
		if res.ExitCode != 1 || !strings.Contains(res.Message, "clock skew") {
			t.Errorf("got %+v, want ExitCode=1 with clock skew message", res)
		}
	})

	t.Run("all gpus stale", func(t *testing.T) {
		db := newReaderTestDB(t)
		old := time.Now().Unix() - 300
		if err := db.InsertSamples([]store.Sample{
			{Timestamp: old, GPU: 0, Field: "GPU_TEMP", Value: 50},
			{Timestamp: old, GPU: 1, Field: "GPU_TEMP", Value: 50},
		}); err != nil {
			t.Fatalf("insert: %v", err)
		}
		res, err := RunChecks(ctx, db, cfg, params)
		if err != nil {
			t.Fatalf("RunChecks: %v", err)
		}
		if res.ExitCode != 1 || !strings.Contains(res.Message, "collector may be down") {
			t.Errorf("got %+v, want ExitCode=1 with collector down message", res)
		}
	})
}

func TestRunChecks_PerGPUStalenessAndMissingCoverage(t *testing.T) {
	ctx := context.Background()
	cfg := testReaderConfig(2)
	params := ReadParams{
		Name:    "test",
		Enabled: true,
		Checks:  func(*CheckFindings) []func() error { return nil },
		OkMsg:   "ok",
	}

	t.Run("fresh gpu 0 masks stale gpu 1 no longer", func(t *testing.T) {
		db := newReaderTestDB(t)
		now := time.Now().Unix()
		if err := db.InsertSamples([]store.Sample{
			{Timestamp: now, GPU: 0, Field: "GPU_TEMP", Value: 50},
			{Timestamp: now - 300, GPU: 1, Field: "GPU_TEMP", Value: 50},
		}); err != nil {
			t.Fatalf("insert: %v", err)
		}
		res, err := RunChecks(ctx, db, cfg, params)
		if err != nil {
			t.Fatalf("RunChecks: %v", err)
		}
		if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{1}) {
			t.Errorf("got %+v, want ExitCode=1 FailedGPUs=[1]", res)
		}
		if !strings.Contains(res.Message, "GPU 1") || !strings.Contains(res.Message, "stale") {
			t.Errorf("unexpected message: %q", res.Message)
		}
	})

	t.Run("missing expected gpu", func(t *testing.T) {
		db := newReaderTestDB(t)
		now := time.Now().Unix()
		if err := db.InsertSamples([]store.Sample{
			{Timestamp: now, GPU: 0, Field: "GPU_TEMP", Value: 50},
		}); err != nil {
			t.Fatalf("insert: %v", err)
		}
		res, err := RunChecks(ctx, db, cfg, params)
		if err != nil {
			t.Fatalf("RunChecks: %v", err)
		}
		if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{1}) {
			t.Errorf("got %+v, want ExitCode=1 FailedGPUs=[1]", res)
		}
		if !strings.Contains(res.Message, "GPU 1") || !strings.Contains(res.Message, "no samples") {
			t.Errorf("unexpected message: %q", res.Message)
		}
	})

	t.Run("exact staleness boundary", func(t *testing.T) {
		db := newReaderTestDB(t)
		now := time.Now().Unix()
		if err := db.InsertSamples([]store.Sample{
			{Timestamp: now, GPU: 0, Field: "GPU_TEMP", Value: 50},
			{Timestamp: now - 118, GPU: 1, Field: "GPU_TEMP", Value: 50},
		}); err != nil {
			t.Fatalf("insert: %v", err)
		}
		res, err := RunChecks(ctx, db, cfg, params)
		if err != nil {
			t.Fatalf("RunChecks: %v", err)
		}
		if res.ExitCode != 0 {
			t.Errorf("within maxAge: got %+v, want ExitCode=0", res)
		}

		dbExpired := newReaderTestDB(t)
		now = time.Now().Unix()
		if err := dbExpired.InsertSamples([]store.Sample{
			{Timestamp: now, GPU: 0, Field: "GPU_TEMP", Value: 50},
			{Timestamp: now - 121, GPU: 1, Field: "GPU_TEMP", Value: 50},
		}); err != nil {
			t.Fatalf("insert expired: %v", err)
		}
		res, err = RunChecks(ctx, dbExpired, cfg, params)
		if err != nil {
			t.Fatalf("RunChecks expired: %v", err)
		}
		if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{1}) {
			t.Errorf("past maxAge: got %+v, want ExitCode=1 FailedGPUs=[1]", res)
		}
	})
}

func TestRunChecks_CriticalAndWarningPrecedenceWithStale(t *testing.T) {
	ctx := context.Background()
	cfg := testReaderConfig(2)
	db := newReaderTestDB(t)
	now := time.Now().Unix()
	if err := db.InsertSamples([]store.Sample{
		{Timestamp: now, GPU: 0, Field: "GPU_TEMP", Value: 99},
		{Timestamp: now - 300, GPU: 1, Field: "GPU_TEMP", Value: 50},
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	critRes, err := RunChecks(ctx, db, cfg, ReadParams{
		Name:    "test",
		Enabled: true,
		Checks: func(f *CheckFindings) []func() error {
			return []func() error{
				func() error {
					f.AddCritical(0, "GPU 0: critical fault")
					return nil
				},
			}
		},
		Critical: &FindingResult{Label: "critical", Base: 2},
		Warning:  &FindingResult{Label: "warning", Base: 1},
		OkMsg:    "ok",
	})
	if err != nil {
		t.Fatalf("RunChecks critical: %v", err)
	}
	if critRes.ExitCode != 2 || !reflect.DeepEqual(critRes.FailedGPUs, []int{0}) {
		t.Errorf("got %+v, want ExitCode=2 FailedGPUs=[0]", critRes)
	}
	if !strings.Contains(critRes.Message, "critical fault") || !strings.Contains(critRes.Message, "GPU 1") {
		t.Errorf("message missing critical or stale note: %q", critRes.Message)
	}

	warnRes, err := RunChecks(ctx, db, cfg, ReadParams{
		Name:    "test",
		Enabled: true,
		Checks: func(f *CheckFindings) []func() error {
			return []func() error{
				func() error {
					f.AddWarning(0, "GPU 0: warning fault")
					return nil
				},
			}
		},
		Critical: &FindingResult{Label: "critical", Base: 2},
		Warning:  &FindingResult{Label: "warning", Base: 1},
		OkMsg:    "ok",
	})
	if err != nil {
		t.Fatalf("RunChecks warning: %v", err)
	}
	if warnRes.ExitCode != 1 || !reflect.DeepEqual(warnRes.FailedGPUs, []int{0}) {
		t.Errorf("got %+v, want ExitCode=1 FailedGPUs=[0]", warnRes)
	}
	if !strings.Contains(warnRes.Message, "warning fault") || !strings.Contains(warnRes.Message, "GPU 1") {
		t.Errorf("message missing warning or stale note: %q", warnRes.Message)
	}
}

func TestQueryLatestFreshSamples_PerFieldStalenessAndCoverage(t *testing.T) {
	ctx := context.Background()
	db := newReaderTestDB(t)
	now := time.Now().Unix()
	if err := db.InsertSamples([]store.Sample{
		{Timestamp: now, GPU: 0, Field: "GPU_TEMP", Value: 55},
		{Timestamp: now - 300, GPU: 1, Field: "GPU_TEMP", Value: 50},
		{Timestamp: now, GPU: 1, Field: "POWER_USAGE", Value: 220},
		{Timestamp: now, GPU: 0, Field: "ECC_DBE_VOL", Value: 0},
		{Timestamp: now, GPU: 0, Field: "CPU_TEMP", Value: 45},
		{Timestamp: now - 300, GPU: -1, Field: "NVSWITCH_ACTIVE_LINKS", Value: 18},
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	f := newCheckFindings(now, 120*time.Second, 2)
	temps, err := f.QueryLatestFreshSamples(ctx, db, "GPU_TEMP", CoverageRequired)
	if err != nil {
		t.Fatalf("query GPU_TEMP: %v", err)
	}
	if len(temps) != 1 || temps[0].GPU != 0 {
		t.Errorf("got fresh GPU_TEMP=%+v, want only GPU 0", temps)
	}
	if !reflect.DeepEqual(f.Stale, []int{1}) {
		t.Errorf("got stale=%v, want [1]", f.Stale)
	}

	_ = f.CheckFieldFreshness(ctx, db, "GPU_TEMP", CoverageRequired)
	if len(f.Stale) != 1 {
		t.Errorf("expected deduplicated stale list, got %v", f.Stale)
	}

	fMissing := newCheckFindings(now, 120*time.Second, 2)
	dbe, err := fMissing.QueryLatestFreshSamples(ctx, db, "ECC_DBE_VOL", CoverageRequired)
	if err != nil {
		t.Fatalf("query ECC_DBE_VOL: %v", err)
	}
	if len(dbe) != 1 || !reflect.DeepEqual(fMissing.Stale, []int{1}) {
		t.Errorf("expected GPU 1 flagged missing for ECC_DBE_VOL, got dbe=%+v stale=%v", dbe, fMissing.Stale)
	}

	fZeroRows := newCheckFindings(now, 120*time.Second, 1)
	missingZero, err := fZeroRows.QueryLatestFreshSamples(ctx, db, "MISSING_REQUIRED_FIELD", CoverageRequired)
	if err != nil {
		t.Fatalf("query zero-row required: %v", err)
	}
	if len(missingZero) != 0 || !reflect.DeepEqual(fZeroRows.Stale, []int{0}) {
		t.Errorf("expected GPU 0 flagged missing on zero rows, got samples=%+v stale=%v", missingZero, fZeroRows.Stale)
	}

	fIfSupported := newCheckFindings(now, 120*time.Second, 1)
	unsupportedZero, err := fIfSupported.QueryLatestFreshSamples(ctx, db, "MISSING_OPTIONAL_FIELD", CoverageIfSupported)
	if err != nil {
		t.Fatalf("query zero-row if-supported: %v", err)
	}
	if len(unsupportedZero) != 0 || len(fIfSupported.Stale) != 0 {
		t.Errorf("zero-row if-supported field should not fail, got samples=%+v stale=%v", unsupportedZero, fIfSupported.Stale)
	}

	fOptional := newCheckFindings(now, 120*time.Second, 2)
	cpu, err := fOptional.QueryLatestFreshSamples(ctx, db, "CPU_TEMP", CoverageOptional)
	if err != nil {
		t.Fatalf("query CPU_TEMP: %v", err)
	}
	if len(cpu) != 1 || len(fOptional.Stale) != 0 {
		t.Errorf("optional field missing row should not fail, got cpu=%+v stale=%v", cpu, fOptional.Stale)
	}

	sw, err := fOptional.QueryLatestFreshSamples(ctx, db, "NVSWITCH_ACTIVE_LINKS", CoverageOptional)
	if err != nil {
		t.Fatalf("query NVSWITCH_ACTIVE_LINKS: %v", err)
	}
	if len(sw) != 0 || !reflect.DeepEqual(fOptional.Stale, []int{-1}) {
		t.Errorf("stale NVSwitch should be flagged, got sw=%+v stale=%v", sw, fOptional.Stale)
	}
	if !strings.Contains(fOptional.staleParts[0], "NVSwitch 0") {
		t.Errorf("expected NVSwitch 0 label, got %q", fOptional.staleParts[0])
	}
}

func TestRunChecks_LinkStatusDoesNotMaskCounterFailure(t *testing.T) {
	ctx := context.Background()
	cfg := testReaderConfig(2)
	db := newReaderTestDB(t)
	now := time.Now().Unix()
	old := now - 300
	if err := db.InsertSamples([]store.Sample{
		{Timestamp: now, GPU: 0, Field: "GPU_TEMP", Value: 55},
		{Timestamp: now, GPU: 0, Field: "NVLINK_ACTIVE_LINKS", Value: 18},
		{Timestamp: now, GPU: 0, Field: "NVLINK_TOTAL_LINKS", Value: 18},
		{Timestamp: old, GPU: 1, Field: "GPU_TEMP", Value: 55},
		{Timestamp: now, GPU: 1, Field: "NVLINK_ACTIVE_LINKS", Value: 18},
		{Timestamp: now, GPU: 1, Field: "NVLINK_TOTAL_LINKS", Value: 18},
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	params := ReadParams{
		Name:    "test",
		Enabled: true,
		Checks:  func(*CheckFindings) []func() error { return nil },
		OkMsg:   "ok",
	}
	res, err := RunChecks(ctx, db, cfg, params)
	if err != nil {
		t.Fatalf("RunChecks stale counter: %v", err)
	}
	if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{1}) {
		t.Errorf("stale counter with fresh link status: got %+v, want ExitCode=1 FailedGPUs=[1]", res)
	}

	if err := db.Prune(4 * time.Minute); err != nil {
		t.Fatalf("prune: %v", err)
	}
	res, err = RunChecks(ctx, db, cfg, params)
	if err != nil {
		t.Fatalf("RunChecks pruned counter: %v", err)
	}
	if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{1}) {
		t.Errorf("pruned counter with fresh link status: got %+v, want ExitCode=1 FailedGPUs=[1]", res)
	}
}
