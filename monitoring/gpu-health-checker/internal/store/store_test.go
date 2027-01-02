// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/fieldnames"
)

func tempDB(t *testing.T) *DB {
	t.Helper()
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestOpenAndSchema(t *testing.T) {
	db := tempDB(t)

	err := db.InsertSamples([]Sample{
		{Timestamp: 1000, GPU: 0, Field: "TEST", Value: 42},
	})
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	samples, err := db.QuerySamples(context.Background(), "TEST", -1, time.Time{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(samples) != 1 || samples[0].Value != 42 {
		t.Errorf("got %v, want [{42}]", samples)
	}
}

func TestOpenReadOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_ = db.InsertSamples([]Sample{{Timestamp: 1000, GPU: 0, Field: "X", Value: 1}})
	_ = db.Close()

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("open ro: %v", err)
	}
	defer func() { _ = ro.Close() }()

	samples, err := ro.QuerySamples(context.Background(), "X", -1, time.Time{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(samples) != 1 {
		t.Errorf("expected 1 sample, got %d", len(samples))
	}
}

func TestOpenReadOnly_Missing(t *testing.T) {
	ro, err := OpenReadOnly("/nonexistent/path/test.db")
	if err != nil {
		return
	}
	defer func() { _ = ro.Close() }()

	_, err = ro.QuerySamples(context.Background(), "X", -1, time.Time{})
	if err == nil {
		t.Error("expected error querying a non-existent database")
	}
}

func TestInsertAndQuerySamples(t *testing.T) {
	db := tempDB(t)
	ctx := context.Background()

	samples := []Sample{
		{Timestamp: 100, GPU: 0, Field: "A", Value: 1},
		{Timestamp: 100, GPU: 1, Field: "A", Value: 2},
		{Timestamp: 200, GPU: 0, Field: "A", Value: 3},
		{Timestamp: 200, GPU: 1, Field: "A", Value: 4},
		{Timestamp: 100, GPU: 0, Field: "B", Value: 10},
	}
	if err := db.InsertSamples(samples); err != nil {
		t.Fatalf("insert: %v", err)
	}

	got, _ := db.QuerySamples(ctx, "A", -1, time.Time{})
	if len(got) != 4 {
		t.Errorf("field A all: got %d, want 4", len(got))
	}

	got, _ = db.QuerySamples(ctx, "A", 0, time.Time{})
	if len(got) != 2 {
		t.Errorf("field A gpu 0: got %d, want 2", len(got))
	}

	got, _ = db.QuerySamples(ctx, "A", -1, time.Unix(200, 0))
	if len(got) != 2 {
		t.Errorf("field A since 200: got %d, want 2", len(got))
	}

	got, _ = db.QuerySamples(ctx, "A", 0, time.Unix(200, 0))
	if len(got) != 1 {
		t.Errorf("field A gpu 0 since 200: got %d, want 1", len(got))
	}

	got, _ = db.QuerySamples(ctx, "B", -1, time.Time{})
	if len(got) != 1 {
		t.Errorf("field B: got %d, want 1", len(got))
	}
}

func TestQueryLatestSamples(t *testing.T) {
	db := tempDB(t)
	ctx := context.Background()

	_ = db.InsertSamples([]Sample{
		{Timestamp: 100, GPU: 0, Field: "X", Value: 1},
		{Timestamp: 200, GPU: 0, Field: "X", Value: 2},
		{Timestamp: 100, GPU: 1, Field: "X", Value: 10},
		{Timestamp: 200, GPU: 1, Field: "X", Value: 20},
	})

	got, err := db.QueryLatestSamples(ctx, "X")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 latest, got %d", len(got))
	}

	vals := map[int]float64{}
	for _, s := range got {
		vals[s.GPU] = s.Value
	}
	if vals[0] != 2 || vals[1] != 20 {
		t.Errorf("latest values: got %v, want {0:2, 1:20}", vals)
	}
}

func TestInsertAndQueryHealthChecks(t *testing.T) {
	db := tempDB(t)
	ctx := context.Background()

	checks := []HealthCheck{
		{Timestamp: 100, GPU: 0, System: "Memory", Status: "healthy", Message: "ok"},
		{Timestamp: 200, GPU: 0, System: "Memory", Status: "warning", Message: "SBE detected"},
		{Timestamp: 100, GPU: 1, System: "PCIe", Status: "healthy", Message: "ok"},
	}
	if err := db.InsertHealthChecks(checks); err != nil {
		t.Fatalf("insert: %v", err)
	}

	got, err := db.QueryLatestHealthChecks(ctx)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 latest, got %d", len(got))
	}

	for _, hc := range got {
		if hc.GPU == 0 && hc.System == "Memory" {
			if hc.Status != "warning" {
				t.Errorf("GPU 0 Memory: got %q, want warning", hc.Status)
			}
		}
	}
}

func TestUpsertGPUInfo(t *testing.T) {
	db := tempDB(t)
	ctx := context.Background()

	info := GPUInfoRow{GPU: 0, UUID: "uuid-0", PCIBus: "00:3B:00.0", Name: "H100", VBIOS: "1.0", Driver: "535.54", Updated: 100}
	if err := db.UpsertGPUInfo(info); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	info.VBIOS = "2.0"
	info.Updated = 200
	if err := db.UpsertGPUInfo(info); err != nil {
		t.Fatalf("upsert update: %v", err)
	}

	got, err := db.QueryAllGPUInfo(ctx)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 1 || got[0].VBIOS != "2.0" {
		t.Errorf("got %v, want VBIOS=2.0", got)
	}
}

func TestPrune(t *testing.T) {
	db := tempDB(t)
	ctx := context.Background()

	now := time.Now().Unix()
	old := now - 3600

	_ = db.InsertSamples([]Sample{
		{Timestamp: old, GPU: 0, Field: "X", Value: 1},
		{Timestamp: now, GPU: 0, Field: "X", Value: 2},
	})
	_ = db.InsertHealthChecks([]HealthCheck{
		{Timestamp: old, GPU: 0, System: "Mem", Status: "ok"},
		{Timestamp: now, GPU: 0, System: "Mem", Status: "ok"},
	})

	if err := db.Prune(30 * time.Minute); err != nil {
		t.Fatalf("prune: %v", err)
	}

	samples, _ := db.QuerySamples(ctx, "X", -1, time.Time{})
	if len(samples) != 1 {
		t.Errorf("expected 1 sample after prune, got %d", len(samples))
	}

	checks, _ := db.QueryLatestHealthChecks(ctx)
	if len(checks) != 1 {
		t.Errorf("expected 1 health check after prune, got %d", len(checks))
	}
}

func TestLatestTimestamp(t *testing.T) {
	db := tempDB(t)

	ts, err := db.LatestTimestamp()
	if err != nil || ts != 0 {
		t.Errorf("empty db: ts=%d err=%v, want 0/nil", ts, err)
	}

	_ = db.InsertSamples([]Sample{
		{Timestamp: 100, GPU: 0, Field: "X", Value: 1},
		{Timestamp: 300, GPU: 0, Field: "X", Value: 2},
		{Timestamp: 200, GPU: 0, Field: "X", Value: 3},
	})

	ts, err = db.LatestTimestamp()
	if err != nil || ts != 300 {
		t.Errorf("ts=%d err=%v, want 300/nil", ts, err)
	}
}

func TestInsertOrReplace(t *testing.T) {
	db := tempDB(t)
	ctx := context.Background()

	_ = db.InsertSamples([]Sample{
		{Timestamp: 100, GPU: 0, Field: "X", Value: 1},
	})
	_ = db.InsertSamples([]Sample{
		{Timestamp: 100, GPU: 0, Field: "X", Value: 99},
	})

	got, _ := db.QuerySamples(ctx, "X", 0, time.Time{})
	if len(got) != 1 || got[0].Value != 99 {
		t.Errorf("expected replaced value=99, got %v", got)
	}
}

func TestQuerySamplesContext_Cancelled(t *testing.T) {
	db := tempDB(t)

	_ = db.InsertSamples([]Sample{
		{Timestamp: 100, GPU: 0, Field: "X", Value: 1},
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := db.QuerySamples(ctx, "X", -1, time.Time{})
	if err == nil {
		t.Log("query succeeded with cancelled context (acceptable for fast queries)")
	}
}

func TestIndexesExist(t *testing.T) {
	db := tempDB(t)

	rows, err := db.db.Query("SELECT name FROM sqlite_master WHERE type='index' AND name LIKE 'idx_%'")
	if err != nil {
		t.Fatalf("query indexes: %v", err)
	}
	defer func() { _ = rows.Close() }()

	indexes := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		indexes[name] = true
	}

	expected := []string{
		"idx_samples_field_gpu_ts",
		"idx_health_checks_gpu_system_ts",
	}
	for _, idx := range expected {
		if !indexes[idx] {
			t.Errorf("missing index: %s (found: %v)", idx, indexes)
		}
	}
}

func TestConcurrentReadWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")

	writer, err := Open(path)
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	defer func() { _ = writer.Close() }()

	reader, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	defer func() { _ = reader.Close() }()

	_ = writer.InsertSamples([]Sample{
		{Timestamp: 100, GPU: 0, Field: "X", Value: 1},
	})

	got, err := reader.QuerySamples(context.Background(), "X", -1, time.Time{})
	if err != nil {
		t.Fatalf("concurrent read: %v", err)
	}
	if len(got) != 1 {
		t.Errorf("expected 1, got %d", len(got))
	}

	_ = writer.InsertSamples([]Sample{
		{Timestamp: 200, GPU: 0, Field: "X", Value: 2},
	})

	got, err = reader.QueryLatestSamples(context.Background(), "X")
	if err != nil {
		t.Fatalf("concurrent read latest: %v", err)
	}
	if len(got) != 1 || got[0].Value != 2 {
		t.Errorf("expected latest=2, got %v", got)
	}
}

func TestDBNotExist(t *testing.T) {
	path := filepath.Join(os.TempDir(), "nonexistent_dir_"+t.Name(), "test.db")
	_, err := Open(path)
	if err != nil {
		t.Logf("expected-ish error for missing parent dir: %v", err)
	}
}

func TestQueryLatestSamplesSince(t *testing.T) {
	db := tempDB(t)
	ctx := context.Background()

	if err := db.InsertSamples([]Sample{
		{Timestamp: 100, GPU: 0, Field: "GPU_TEMP", Value: 50},
		{Timestamp: 300, GPU: 0, Field: "GPU_TEMP", Value: 55},
		{Timestamp: 100, GPU: 1, Field: "GPU_TEMP", Value: 52},
		{Timestamp: 200, GPU: 2, Field: "GPU_TEMP", Value: 60},
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	fresh, err := db.QueryLatestSamplesSince(ctx, "GPU_TEMP", time.Unix(200, 0))
	if err != nil {
		t.Fatalf("query since: %v", err)
	}
	if len(fresh) != 2 {
		t.Fatalf("expected 2 fresh samples, got %d (%v)", len(fresh), fresh)
	}
	if fresh[0].GPU != 0 || fresh[0].Value != 55 {
		t.Errorf("first sample: got %+v, want GPU 0 value 55", fresh[0])
	}
	if fresh[1].GPU != 2 || fresh[1].Value != 60 {
		t.Errorf("second sample: got %+v, want GPU 2 value 60", fresh[1])
	}

	all, err := db.QueryLatestSamplesSince(ctx, "GPU_TEMP", time.Time{})
	if err != nil {
		t.Fatalf("query unbounded: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("expected 3 unbounded samples, got %d", len(all))
	}
}

func TestLatestCounterTimestampsByGPU(t *testing.T) {
	db := tempDB(t)
	ctx := context.Background()

	empty, err := db.LatestCounterTimestampsByGPU(ctx, fieldnames.LinkStatusFields())
	if err != nil {
		t.Fatalf("empty query: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected empty map, got %v", empty)
	}

	if err := db.InsertSamples([]Sample{
		{Timestamp: 100, GPU: 0, Field: fieldnames.GPUTemp, Value: 50},
		{Timestamp: 300, GPU: 0, Field: fieldnames.PowerUsage, Value: 200},
		{Timestamp: 150, GPU: 1, Field: fieldnames.GPUTemp, Value: 52},
		{Timestamp: 300, GPU: 1, Field: fieldnames.NVLinkActiveLinks, Value: 18},
		{Timestamp: 300, GPU: 1, Field: fieldnames.NVLinkTotalLinks, Value: 18},
		{Timestamp: 400, GPU: -1, Field: fieldnames.NVSwitchActiveLinks, Value: 18},
		{Timestamp: 500, GPU: -2, Field: fieldnames.NVSwitchTotalLinks, Value: 18},
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	got, err := db.LatestCounterTimestampsByGPU(ctx, fieldnames.LinkStatusFields())
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 GPU timestamps, got %v", got)
	}
	if got[0] != 300 || got[1] != 150 {
		t.Errorf("got %v, want map[0:300 1:150]", got)
	}

	unfiltered, err := db.LatestCounterTimestampsByGPU(ctx, nil)
	if err != nil {
		t.Fatalf("unfiltered query: %v", err)
	}
	if unfiltered[1] != 300 {
		t.Errorf("unfiltered GPU 1: got %d, want 300", unfiltered[1])
	}
}
