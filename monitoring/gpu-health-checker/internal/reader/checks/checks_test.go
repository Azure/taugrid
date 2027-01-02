// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package checks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/config"
	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/fieldnames"
	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/reader"
	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/store"
)

func newChecksTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newChecksTestConfig(t *testing.T, expectedGPUs int) *config.Config {
	t.Helper()
	content := fmt.Sprintf(`expectedGPUs: %d
gpuType: GB200
maxFailedGPUs: 0
nvlink:
  expectedActiveLinksPerGPU: 18
  checkC2C: true
  checkNVSwitch: true
checkInterval: 60s
checks:
  xid:
    enabled: true
  ecc:
    enabled: true
  nvlink:
    enabled: true
  thermal:
    enabled: true
  pcie:
    enabled: true
  clocks:
    enabled: true
  health:
    enabled: true
    level: 2
  info:
    enabled: true
`, expectedGPUs)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return cfg
}

func insertHealthyGPUCycle(t *testing.T, db *store.DB, gpu int, ts int64) {
	t.Helper()
	samples := []store.Sample{
		{Timestamp: ts, GPU: gpu, Field: fieldnames.XIDErrors, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.ECCDBEVol, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.ECCDBEAgg, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.ECCSBEVol, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.RowRemapPending, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.RowRemapFailure, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.NVLinkCRCFlit, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.NVLinkCRCData, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.NVLinkReplay, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.NVLinkRecovery, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.GPUNVLinkErrors, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.ThermalViolation, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.PowerViolation, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.GPUTemp, Value: 55},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.MemoryTemp, Value: 60},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.PowerUsage, Value: 250},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.PCIeReplay, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.ClockThrottleReasons, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.C2CLinkStatus, Value: 1},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.NVLinkActiveLinks, Value: 18},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.NVLinkTotalLinks, Value: 18},
	}
	if err := db.InsertSamples(samples); err != nil {
		t.Fatalf("insert samples (gpu=%d): %v", gpu, err)
	}
	if err := db.UpsertGPUInfo(store.GPUInfoRow{
		GPU:     gpu,
		UUID:    "GPU-0000",
		PCIBus:  "0000:01:00.0",
		Name:    "GB200",
		VBIOS:   "97.00",
		Driver:  "580.65.06",
		Updated: ts,
	}); err != nil {
		t.Fatalf("upsert info (gpu=%d): %v", gpu, err)
	}
}

func TestIssue465_FreshGPU0DoesNotMaskStaleGPU1(t *testing.T) {
	ctx := context.Background()
	cfg := newChecksTestConfig(t, 2)
	db := newChecksTestDB(t)

	now := time.Now().Unix()
	old := now - 300
	insertHealthyGPUCycle(t, db, 0, old)
	insertHealthyGPUCycle(t, db, 1, old)
	insertHealthyGPUCycle(t, db, 0, now)

	for _, r := range All() {
		t.Run("stale/"+r.Name(), func(t *testing.T) {
			res, err := r.Read(ctx, db, cfg)
			if err != nil {
				t.Fatalf("read %s: %v", r.Name(), err)
			}
			if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{1}) {
				t.Errorf("%s: got %+v, want ExitCode=1 FailedGPUs=[1]", r.Name(), res)
			}
			if !strings.Contains(res.Message, "GPU 1") {
				t.Errorf("%s: message %q should identify GPU 1", r.Name(), res.Message)
			}
		})
	}

	if err := db.Prune(4 * time.Minute); err != nil {
		t.Fatalf("prune: %v", err)
	}
	for _, r := range All() {
		t.Run("pruned/"+r.Name(), func(t *testing.T) {
			res, err := r.Read(ctx, db, cfg)
			if err != nil {
				t.Fatalf("read %s: %v", r.Name(), err)
			}
			if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{1}) {
				t.Errorf("%s after prune: got %+v, want ExitCode=1 FailedGPUs=[1]", r.Name(), res)
			}
		})
	}

	insertHealthyGPUCycle(t, db, 1, now)
	for _, r := range All() {
		t.Run("recovered/"+r.Name(), func(t *testing.T) {
			res, err := r.Read(ctx, db, cfg)
			if err != nil {
				t.Fatalf("read %s: %v", r.Name(), err)
			}
			if res.ExitCode != 0 {
				t.Errorf("%s after recovery: got %+v, want ExitCode=0", r.Name(), res)
			}
		})
	}
}

func TestReaders_StaleCriticalSampleIsNotEvaluatedAsCurrent(t *testing.T) {
	ctx := context.Background()
	cfg := newChecksTestConfig(t, 2)
	db := newChecksTestDB(t)

	now := time.Now().Unix()
	old := now - 300
	insertHealthyGPUCycle(t, db, 0, now)
	insertHealthyGPUCycle(t, db, 1, old)
	if err := db.InsertSamples([]store.Sample{
		{Timestamp: old, GPU: 1, Field: fieldnames.GPUTemp, Value: 99},
		{Timestamp: old, GPU: 1, Field: fieldnames.ECCDBEVol, Value: 5},
		{Timestamp: old, GPU: 1, Field: fieldnames.ClockThrottleReasons, Value: float64(throttleHWSlowdown)},
		{Timestamp: old, GPU: 1, Field: fieldnames.NVLinkActiveLinks, Value: 4},
	}); err != nil {
		t.Fatalf("insert stale critical: %v", err)
	}

	cases := []struct {
		reader    reader.Reader
		forbidden string
	}{
		{&ThermalReader{}, "temp=99"},
		{&ECCReader{}, "DBE volatile=5"},
		{&ClocksReader{}, "HW_SLOWDOWN"},
		{&NVLinkReader{}, "NVLink active=4"},
	}
	for _, tc := range cases {
		t.Run(tc.reader.Name(), func(t *testing.T) {
			res, err := tc.reader.Read(ctx, db, cfg)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{1}) {
				t.Errorf("got %+v, want ExitCode=1 FailedGPUs=[1]", res)
			}
			if strings.Contains(res.Message, tc.forbidden) {
				t.Errorf("message %q evaluated stale value %q", res.Message, tc.forbidden)
			}
		})
	}
}

func TestReaders_ActiveCriticalOnFreshGPUNotMaskedByStaleGPU(t *testing.T) {
	ctx := context.Background()
	cfg := newChecksTestConfig(t, 2)
	db := newChecksTestDB(t)

	now := time.Now().Unix()
	old := now - 300
	insertHealthyGPUCycle(t, db, 0, now)
	insertHealthyGPUCycle(t, db, 1, old)
	if err := db.InsertSamples([]store.Sample{
		{Timestamp: now, GPU: 0, Field: fieldnames.GPUTemp, Value: 98},
		{Timestamp: now, GPU: 0, Field: fieldnames.ECCDBEVol, Value: 3},
		{Timestamp: now, GPU: 0, Field: fieldnames.XIDErrors, Value: 79},
		{Timestamp: now, GPU: 0, Field: fieldnames.NVLinkActiveLinks, Value: 10},
	}); err != nil {
		t.Fatalf("insert critical: %v", err)
	}

	for _, r := range []reader.Reader{&ThermalReader{}, &ECCReader{}, &XIDReader{}, &NVLinkReader{}} {
		t.Run(r.Name(), func(t *testing.T) {
			res, err := r.Read(ctx, db, cfg)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if res.ExitCode != 2 || !reflect.DeepEqual(res.FailedGPUs, []int{0}) {
				t.Errorf("got %+v, want ExitCode=2 FailedGPUs=[0]", res)
			}
			if !strings.Contains(res.Message, "GPU 1") {
				t.Errorf("expected stale GPU 1 note in message %q", res.Message)
			}
		})
	}
}

func TestReaders_SingleFieldStalenessOnOtherwiseFreshGPU(t *testing.T) {
	ctx := context.Background()
	cfg := newChecksTestConfig(t, 2)
	now := time.Now().Unix()
	old := now - 300

	cases := []struct {
		name   string
		field  string
		reader reader.Reader
	}{
		{"thermal", fieldnames.GPUTemp, &ThermalReader{}},
		{"ecc_dbe", fieldnames.ECCDBEVol, &ECCReader{}},
		{"ecc_sbe", fieldnames.ECCSBEVol, &ECCReader{}},
		{"clocks", fieldnames.ClockThrottleReasons, &ClocksReader{}},
		{"pcie", fieldnames.PCIeReplay, &PCIeReader{}},
		{"nvlink", fieldnames.NVLinkActiveLinks, &NVLinkReader{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPartial := newChecksTestDB(t)
			insertHealthyGPUCycle(t, dbPartial, 0, now)
			for _, field := range fieldnames.AllFields() {
				if field == fieldnames.NVSwitchActiveLinks || field == fieldnames.NVSwitchTotalLinks ||
					field == fieldnames.CPUTemp || field == fieldnames.NVSwitchTemp {
					continue
				}
				ts := now
				val := 0.0
				switch field {
				case fieldnames.GPUTemp:
					val = 55
				case fieldnames.MemoryTemp:
					val = 60
				case fieldnames.PowerUsage:
					val = 250
				case fieldnames.C2CLinkStatus:
					val = 1
				case fieldnames.NVLinkActiveLinks, fieldnames.NVLinkTotalLinks:
					val = 18
				}
				if field == tc.field {
					ts = old
				}
				if err := dbPartial.InsertSamples([]store.Sample{
					{Timestamp: ts, GPU: 1, Field: field, Value: val},
				}); err != nil {
					t.Fatalf("insert %s: %v", field, err)
				}
			}

			res, err := tc.reader.Read(ctx, dbPartial, cfg)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{1}) {
				t.Errorf("got %+v, want ExitCode=1 FailedGPUs=[1]", res)
			}
		})
	}
}

func TestReaders_UnsupportedOptionalAndEventFields(t *testing.T) {
	ctx := context.Background()
	cfg := newChecksTestConfig(t, 2)
	now := time.Now().Unix()

	t.Run("xid blank on gpu 1 does not false fail", func(t *testing.T) {
		db := newChecksTestDB(t)
		if err := db.InsertSamples([]store.Sample{
			{Timestamp: now, GPU: 0, Field: fieldnames.GPUTemp, Value: 55},
			{Timestamp: now, GPU: 1, Field: fieldnames.GPUTemp, Value: 55},
			{Timestamp: now, GPU: 0, Field: fieldnames.XIDErrors, Value: 79},
		}); err != nil {
			t.Fatalf("insert: %v", err)
		}
		res, err := (&XIDReader{}).Read(ctx, db, cfg)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if res.ExitCode != 2 || !reflect.DeepEqual(res.FailedGPUs, []int{0}) {
			t.Errorf("got %+v, want ExitCode=2 FailedGPUs=[0]", res)
		}
	})

	t.Run("optional cpu and nvswitch temps absent on all gpus", func(t *testing.T) {
		db := newChecksTestDB(t)
		insertHealthyGPUCycle(t, db, 0, now)
		insertHealthyGPUCycle(t, db, 1, now)
		res, err := (&ThermalReader{}).Read(ctx, db, cfg)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if res.ExitCode != 0 {
			t.Errorf("got %+v, want ExitCode=0", res)
		}
	})

	t.Run("optional cpu temp stale on gpu 1 is caught", func(t *testing.T) {
		db := newChecksTestDB(t)
		insertHealthyGPUCycle(t, db, 0, now)
		insertHealthyGPUCycle(t, db, 1, now)
		if err := db.InsertSamples([]store.Sample{
			{Timestamp: now, GPU: 0, Field: fieldnames.CPUTemp, Value: 45},
			{Timestamp: now - 300, GPU: 1, Field: fieldnames.CPUTemp, Value: 45},
		}); err != nil {
			t.Fatalf("insert: %v", err)
		}
		res, err := (&ThermalReader{}).Read(ctx, db, cfg)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{1}) {
			t.Errorf("got %+v, want ExitCode=1 FailedGPUs=[1]", res)
		}
	})
}

func TestNVLinkReader_StaleNVSwitchLinks(t *testing.T) {
	ctx := context.Background()
	cfg := newChecksTestConfig(t, 2)
	db := newChecksTestDB(t)
	now := time.Now().Unix()
	old := now - 300

	insertHealthyGPUCycle(t, db, 0, now)
	insertHealthyGPUCycle(t, db, 1, now)
	if err := db.InsertSamples([]store.Sample{
		{Timestamp: old, GPU: -1, Field: fieldnames.NVSwitchActiveLinks, Value: 18},
		{Timestamp: old, GPU: -1, Field: fieldnames.NVSwitchTotalLinks, Value: 18},
	}); err != nil {
		t.Fatalf("insert nvswitch: %v", err)
	}

	res, err := (&NVLinkReader{}).Read(ctx, db, cfg)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{-1}) {
		t.Errorf("got %+v, want ExitCode=1 FailedGPUs=[-1]", res)
	}
	if !strings.Contains(res.Message, "NVSwitch 0") {
		t.Errorf("expected NVSwitch 0 in message %q", res.Message)
	}
}

func TestThermalReader_ThermalViolationIgnoresStaleTemp(t *testing.T) {
	ctx := context.Background()
	cfg := newChecksTestConfig(t, 2)
	db := newChecksTestDB(t)
	now := time.Now().Unix()
	old := now - 300

	insertHealthyGPUCycle(t, db, 0, now-30)
	insertHealthyGPUCycle(t, db, 0, now)
	if err := db.InsertSamples([]store.Sample{
		{Timestamp: now - 30, GPU: 1, Field: fieldnames.PowerUsage, Value: 250},
		{Timestamp: now, GPU: 1, Field: fieldnames.PowerUsage, Value: 250},
		{Timestamp: now - 30, GPU: 1, Field: fieldnames.ThermalViolation, Value: 100},
		{Timestamp: now, GPU: 1, Field: fieldnames.ThermalViolation, Value: 250},
		{Timestamp: old, GPU: 1, Field: fieldnames.GPUTemp, Value: 99},
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	res, err := (&ThermalReader{}).Read(ctx, db, cfg)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if res.ExitCode != 1 {
		t.Errorf("got %+v, want ExitCode=1", res)
	}
	if strings.Contains(res.Message, "temp=99") {
		t.Errorf("message %q included stale temperature", res.Message)
	}
}

func TestIssue465_LinkStatusDoesNotMaskCounterOutageAcrossAllReaders(t *testing.T) {
	ctx := context.Background()
	cfg := newChecksTestConfig(t, 2)
	db := newChecksTestDB(t)

	now := time.Now().Unix()
	old := now - 300
	insertHealthyGPUCycle(t, db, 0, old)
	insertHealthyGPUCycle(t, db, 1, old)
	insertHealthyGPUCycle(t, db, 0, now)
	if err := db.InsertSamples([]store.Sample{
		{Timestamp: now, GPU: 1, Field: fieldnames.NVLinkActiveLinks, Value: 18},
		{Timestamp: now, GPU: 1, Field: fieldnames.NVLinkTotalLinks, Value: 18},
	}); err != nil {
		t.Fatalf("insert link status: %v", err)
	}

	for _, r := range All() {
		t.Run("stale_counter_fresh_link/"+r.Name(), func(t *testing.T) {
			res, err := r.Read(ctx, db, cfg)
			if err != nil {
				t.Fatalf("read %s: %v", r.Name(), err)
			}
			if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{1}) {
				t.Errorf("%s: got %+v, want ExitCode=1 FailedGPUs=[1]", r.Name(), res)
			}
		})
	}

	if err := db.Prune(4 * time.Minute); err != nil {
		t.Fatalf("prune: %v", err)
	}
	for _, r := range All() {
		t.Run("pruned_counter_fresh_link/"+r.Name(), func(t *testing.T) {
			res, err := r.Read(ctx, db, cfg)
			if err != nil {
				t.Fatalf("read %s: %v", r.Name(), err)
			}
			if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{1}) {
				t.Errorf("%s after prune: got %+v, want ExitCode=1 FailedGPUs=[1]", r.Name(), res)
			}
		})
	}

	insertHealthyGPUCycle(t, db, 1, now)
	for _, r := range All() {
		t.Run("recovered/"+r.Name(), func(t *testing.T) {
			res, err := r.Read(ctx, db, cfg)
			if err != nil {
				t.Fatalf("read %s: %v", r.Name(), err)
			}
			if res.ExitCode != 0 {
				t.Errorf("%s after recovery: got %+v, want ExitCode=0", r.Name(), res)
			}
		})
	}
}

func TestIssue465_OneGPURequiredFieldPrunedReturnsNonOK(t *testing.T) {
	ctx := context.Background()
	cfg := newChecksTestConfig(t, 1)
	now := time.Now().Unix()
	old := now - 300

	cases := []struct {
		name   string
		field  string
		reader reader.Reader
		value  float64
	}{
		{"thermal_gpu_temp", fieldnames.GPUTemp, &ThermalReader{}, 55},
		{"ecc_dbe_vol", fieldnames.ECCDBEVol, &ECCReader{}, 0},
		{"ecc_dbe_agg", fieldnames.ECCDBEAgg, &ECCReader{}, 0},
		{"ecc_sbe_vol", fieldnames.ECCSBEVol, &ECCReader{}, 0},
		{"clocks", fieldnames.ClockThrottleReasons, &ClocksReader{}, 0},
		{"pcie", fieldnames.PCIeReplay, &PCIeReader{}, 0},
		{"nvlink_active", fieldnames.NVLinkActiveLinks, &NVLinkReader{}, 18},
		{"nvlink_c2c", fieldnames.C2CLinkStatus, &NVLinkReader{}, 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newChecksTestDB(t)
			insertHealthyGPUCycle(t, db, 0, old)
			for _, field := range fieldnames.AllFields() {
				if field == tc.field || field == fieldnames.NVSwitchActiveLinks ||
					field == fieldnames.NVSwitchTotalLinks || field == fieldnames.CPUTemp ||
					field == fieldnames.NVSwitchTemp {
					continue
				}
				val := 0.0
				switch field {
				case fieldnames.GPUTemp:
					val = 55
				case fieldnames.MemoryTemp:
					val = 60
				case fieldnames.PowerUsage:
					val = 250
				case fieldnames.C2CLinkStatus:
					val = 1
				case fieldnames.NVLinkActiveLinks, fieldnames.NVLinkTotalLinks:
					val = 18
				}
				if err := db.InsertSamples([]store.Sample{
					{Timestamp: now, GPU: 0, Field: field, Value: val},
				}); err != nil {
					t.Fatalf("insert %s: %v", field, err)
				}
			}

			res, err := tc.reader.Read(ctx, db, cfg)
			if err != nil {
				t.Fatalf("read stale: %v", err)
			}
			if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{0}) {
				t.Fatalf("before prune: got %+v, want ExitCode=1 FailedGPUs=[0]", res)
			}

			if err := db.Prune(4 * time.Minute); err != nil {
				t.Fatalf("prune: %v", err)
			}
			remaining, err := db.QuerySamples(ctx, tc.field, 0, time.Time{})
			if err != nil {
				t.Fatalf("query remaining: %v", err)
			}
			if len(remaining) != 0 {
				t.Fatalf("expected 0 remaining rows for %s, got %d", tc.field, len(remaining))
			}

			res, err = tc.reader.Read(ctx, db, cfg)
			if err != nil {
				t.Fatalf("read pruned: %v", err)
			}
			if res.ExitCode != 1 || !reflect.DeepEqual(res.FailedGPUs, []int{0}) {
				t.Fatalf("after prune: got %+v, want ExitCode=1 FailedGPUs=[0]", res)
			}

			if err := db.InsertSamples([]store.Sample{
				{Timestamp: now, GPU: 0, Field: tc.field, Value: tc.value},
			}); err != nil {
				t.Fatalf("insert recovery: %v", err)
			}
			res, err = tc.reader.Read(ctx, db, cfg)
			if err != nil {
				t.Fatalf("read recovered: %v", err)
			}
			if res.ExitCode != 0 {
				t.Fatalf("after recovery: got %+v, want ExitCode=0", res)
			}
		})
	}
}

func TestReaders_PreserveUnsupportedArchitectureFields(t *testing.T) {
	ctx := context.Background()
	now := time.Now().Unix()

	t.Run("ecc without row remapping on older gpu", func(t *testing.T) {
		cfg := newChecksTestConfig(t, 1)
		db := newChecksTestDB(t)
		if err := db.InsertSamples([]store.Sample{
			{Timestamp: now, GPU: 0, Field: fieldnames.ECCDBEVol, Value: 0},
			{Timestamp: now, GPU: 0, Field: fieldnames.ECCDBEAgg, Value: 0},
			{Timestamp: now, GPU: 0, Field: fieldnames.ECCSBEVol, Value: 0},
			{Timestamp: now, GPU: 0, Field: fieldnames.RetiredDBE, Value: 0},
			{Timestamp: now, GPU: 0, Field: fieldnames.RetiredSBE, Value: 0},
		}); err != nil {
			t.Fatalf("insert: %v", err)
		}
		res, err := (&ECCReader{}).Read(ctx, db, cfg)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if res.ExitCode != 0 {
			t.Errorf("got %+v, want ExitCode=0", res)
		}
	})

	t.Run("nvlink disabled subfeatures on pcie node", func(t *testing.T) {
		cfg := newChecksTestConfig(t, 1)
		cfg.NVLink.ExpectedActiveLinksPerGPU = 0
		cfg.NVLink.CheckC2C = false
		cfg.NVLink.CheckNVSwitch = false
		db := newChecksTestDB(t)
		if err := db.InsertSamples([]store.Sample{
			{Timestamp: now, GPU: 0, Field: fieldnames.GPUTemp, Value: 55},
		}); err != nil {
			t.Fatalf("insert: %v", err)
		}
		res, err := (&NVLinkReader{}).Read(ctx, db, cfg)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if res.ExitCode != 0 {
			t.Errorf("got %+v, want ExitCode=0", res)
		}
	})
}
