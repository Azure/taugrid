// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/fieldnames"
	"github.com/Azure/taugrid/monitoring/gpu-health-checker/internal/store"
)

func TestCLISubprocessEntry(t *testing.T) {
	if os.Getenv("GHC_CLI_SUBPROCESS") != "1" {
		return
	}
	os.Args = append([]string{"gpu-health-checker"}, strings.Split(os.Getenv("GHC_CLI_ARGS"), "\n")...)
	main()
}

func runCLISubprocess(t *testing.T, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCLISubprocessEntry$")
	cmd.Env = append(os.Environ(),
		"GHC_CLI_SUBPROCESS=1",
		"GHC_CLI_ARGS="+strings.Join(args, "\n"),
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), string(out)
	}
	t.Fatalf("run subprocess: %v (%s)", err, string(out))
	return -1, ""
}

func writeTestConfigFile(t *testing.T, path string) {
	t.Helper()
	content := `expectedGPUs: 2
gpuType: GB200
maxFailedGPUs: 0
driverVersions:
  - "580.65.06"
vbiosVersions:
  - "97.00"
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
  info:
    enabled: true
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func insertCLIGPUSampleCycle(t *testing.T, db *store.DB, gpu int, ts int64, gpuTemp float64) {
	t.Helper()
	if err := db.InsertSamples([]store.Sample{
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
		{Timestamp: ts, GPU: gpu, Field: fieldnames.GPUTemp, Value: gpuTemp},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.MemoryTemp, Value: 60},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.PowerUsage, Value: 250},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.PCIeReplay, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.ClockThrottleReasons, Value: 0},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.C2CLinkStatus, Value: 1},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.NVLinkActiveLinks, Value: 18},
		{Timestamp: ts, GPU: gpu, Field: fieldnames.NVLinkTotalLinks, Value: 18},
	}); err != nil {
		t.Fatalf("insert samples: %v", err)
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
		t.Fatalf("upsert gpu info: %v", err)
	}
}

func TestCLIRead_Issue465EndToEndLifecycle(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	dbPath := filepath.Join(dir, "health.db")
	writeTestConfigFile(t, cfgPath)

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	now := time.Now().Unix()
	old := now - 300
	insertCLIGPUSampleCycle(t, db, 0, old, 55)
	insertCLIGPUSampleCycle(t, db, 1, old, 55)
	insertCLIGPUSampleCycle(t, db, 0, now, 55)

	code, out := runCLISubprocess(t, "read", "thermal", "--config", cfgPath, "--db", dbPath)
	if code != 1 || !strings.Contains(out, "GPU 1") {
		t.Fatalf("read thermal stale: code=%d out=%q", code, out)
	}

	code, out = runCLISubprocess(t, "read", "all", "--config", cfgPath, "--db", dbPath)
	if code != 1 || !strings.Contains(out, "GPU 1") {
		t.Fatalf("read all stale: code=%d out=%q", code, out)
	}

	if err := db.Prune(4 * time.Minute); err != nil {
		t.Fatalf("prune: %v", err)
	}
	code, out = runCLISubprocess(t, "read", "all", "--config", cfgPath, "--db", dbPath)
	if code != 1 || !strings.Contains(out, "no samples in database") {
		t.Fatalf("read all post-prune: code=%d out=%q", code, out)
	}

	insertCLIGPUSampleCycle(t, db, 0, now, 98)
	code, out = runCLISubprocess(t, "read", "thermal", "--config", cfgPath, "--db", dbPath)
	if code != 2 || !strings.Contains(out, "temp=98") || !strings.Contains(out, "GPU 1") {
		t.Fatalf("read thermal critical+stale: code=%d out=%q", code, out)
	}

	insertCLIGPUSampleCycle(t, db, 0, now, 55)
	insertCLIGPUSampleCycle(t, db, 1, now, 55)
	code, out = runCLISubprocess(t, "read", "all", "--config", cfgPath, "--db", dbPath)
	if code != 0 || !strings.Contains(out, "all checks passed") {
		t.Fatalf("read all recovered: code=%d out=%q", code, out)
	}
}

func TestCLIRead_LinkStatusAndZeroRowCoverage(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	dbPath := filepath.Join(dir, "health.db")
	writeTestConfigFile(t, cfgPath)

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	now := time.Now().Unix()
	old := now - 300
	insertCLIGPUSampleCycle(t, db, 0, old, 55)
	insertCLIGPUSampleCycle(t, db, 1, old, 55)
	insertCLIGPUSampleCycle(t, db, 0, now, 55)
	if err := db.InsertSamples([]store.Sample{
		{Timestamp: now, GPU: 1, Field: fieldnames.NVLinkActiveLinks, Value: 18},
		{Timestamp: now, GPU: 1, Field: fieldnames.NVLinkTotalLinks, Value: 18},
	}); err != nil {
		t.Fatalf("insert link status: %v", err)
	}

	for _, chk := range []string{"xid", "health", "info", "all"} {
		code, out := runCLISubprocess(t, "read", chk, "--config", cfgPath, "--db", dbPath)
		if code != 1 || !strings.Contains(out, "GPU 1") {
			t.Fatalf("read %s with link-only GPU 1: code=%d out=%q", chk, code, out)
		}
	}

	if err := db.Prune(4 * time.Minute); err != nil {
		t.Fatalf("prune: %v", err)
	}
	code, out := runCLISubprocess(t, "read", "all", "--config", cfgPath, "--db", dbPath)
	if code != 1 || !strings.Contains(out, "GPU 1") {
		t.Fatalf("read all post-prune with link-only GPU 1: code=%d out=%q", code, out)
	}

	oneGPUCfg := filepath.Join(dir, "one-gpu.yaml")
	writeTestConfigFile(t, oneGPUCfg)
	raw, err := os.ReadFile(oneGPUCfg)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if err := os.WriteFile(oneGPUCfg, []byte(strings.Replace(string(raw), "expectedGPUs: 2", "expectedGPUs: 1", 1)), 0644); err != nil {
		t.Fatalf("rewrite config: %v", err)
	}

	db1Path := filepath.Join(dir, "one-gpu.db")
	db1, err := store.Open(db1Path)
	if err != nil {
		t.Fatalf("open db1: %v", err)
	}
	defer func() { _ = db1.Close() }()
	if err := db1.InsertSamples([]store.Sample{
		{Timestamp: now, GPU: 0, Field: fieldnames.PowerUsage, Value: 250},
	}); err != nil {
		t.Fatalf("insert power: %v", err)
	}
	code, out = runCLISubprocess(t, "read", "thermal", "--config", oneGPUCfg, "--db", db1Path)
	if code != 1 || !strings.Contains(out, "missing fresh GPU_TEMP") {
		t.Fatalf("1-GPU missing GPU_TEMP: code=%d out=%q", code, out)
	}
}
