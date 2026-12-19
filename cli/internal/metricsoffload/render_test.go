// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package metricsoffload

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func testRuntime(dir string) Runtime {
	return Runtime{
		Image:          "example.test/tau:v1",
		RunID:          "ray-run",
		Project:        "pretraining",
		Experiment:     "modernbert-fineweb",
		Group:          "fwe100",
		Tags:           map[string]string{"tau_workspace": "research-workspace"},
		Source:         "stellar-online",
		Store:          filepath.Join(dir, "store"),
		Out:            filepath.Join(dir, "out"),
		History:        []string{filepath.Join(dir, "metrics-*.jsonl")},
		CompletionFile: filepath.Join(dir, "completion.json"),
		ADXClusterURI:  "https://example.kusto.windows.net",
		ADXDatabase:    "TauGrid",
		ADXClientID:    "00000000-0000-0000-0000-000000000001",
		Interval:       time.Second,
		ReadyFile:      filepath.Join(dir, "ready"),
		ReadyTimeout:   time.Second,
		DoneFile:       filepath.Join(dir, "done"),
		DoneTimeout:    50 * time.Millisecond,
	}
}

func TestWrapCommandNormalPathWaitsForDoneAndSucceeds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes a Bash wrapper")
	}
	dir := t.TempDir()
	workloadRan := filepath.Join(dir, "workload-ran")
	rt := testRuntime(dir)
	rt.DoneTimeout = 5 * time.Second
	if err := os.WriteFile(rt.ReadyFile, []byte("ready\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wrapped, err := WrapCommand([]string{"bash", "-c", `printf ran > "$1"`, "workload", workloadRan}, rt)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(wrapped[0], wrapped[1:]...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, rt.CompletionFile, 2*time.Second)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- cmd.Wait()
	}()
	select {
	case err := <-doneCh:
		t.Fatalf("wrapper exited before done sentinel appeared: err=%v stderr=%q", err, stderr.String())
	case <-time.After(150 * time.Millisecond):
	}
	if err := os.WriteFile(rt.DoneFile, []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("wrapped command failed: %v (stderr=%q)", err, stderr.String())
		}
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("wrapped command did not exit after done file appeared (stderr=%q)", stderr.String())
	}
	if _, err := os.Stat(workloadRan); err != nil {
		t.Fatalf("workload did not execute: %v", err)
	}
	raw, err := os.ReadFile(rt.CompletionFile)
	if err != nil {
		t.Fatal(err)
	}
	var completion struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &completion); err != nil {
		t.Fatal(err)
	}
	if completion.State != "succeeded" || completion.Reason != "workload-entrypoint-exit" {
		t.Fatalf("completion = %+v, want succeeded/workload-entrypoint-exit", completion)
	}
}

func TestWrapCommandSkipsTerminalWaitWhenReadyNeverObserved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes a Bash wrapper")
	}
	dir := t.TempDir()
	workloadRan := filepath.Join(dir, "workload-ran")
	rt := testRuntime(dir)
	rt.ReadyTimeout = time.Second
	rt.DoneTimeout = 30 * time.Minute
	wrapped, err := WrapCommand([]string{"bash", "-c", `printf ran > "$1"`, "workload", workloadRan}, rt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wrapped[2], "tau_metrics_ready_seen") {
		t.Fatalf("rendered script missing readiness tracking: %s", wrapped[2])
	}
	cmd := exec.Command(wrapped[0], wrapped[1:]...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	started := time.Now()
	err = cmd.Run()
	elapsed := time.Since(started)
	if elapsed > 5*time.Second {
		t.Fatalf("wrapper took %s when ready file never existed; must not wait for DoneTimeout", elapsed)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 124 {
		t.Fatalf("wrapped command error = %v, want exit 124 (stderr=%q)", err, stderr.String())
	}
	if _, err := os.Stat(workloadRan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workload ran even though ready sentinel never existed: %v", err)
	}
	raw, err := os.ReadFile(rt.CompletionFile)
	if err != nil {
		t.Fatalf("completion file was not written: %v", err)
	}
	var completion struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &completion); err != nil {
		t.Fatal(err)
	}
	if completion.State != "failed" || completion.Reason != "metrics-offloader-not-ready" {
		t.Fatalf("completion = %+v, want failed/metrics-offloader-not-ready", completion)
	}
	errText := stderr.String()
	for _, want := range []string{
		"metrics offloader did not become ready within 1s",
		"metrics offloader never became ready; skipping terminal publication wait",
	} {
		if !strings.Contains(errText, want) {
			t.Fatalf("stderr = %q, want %q", errText, want)
		}
	}
	if strings.Contains(errText, "did not confirm terminal publication") {
		t.Fatalf("stderr unexpectedly waited for terminal publication: %q", errText)
	}
}

func TestWrapCommandSignalBeforeReadySkipsTerminalWait(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes and signals a Bash wrapper")
	}
	dir := t.TempDir()
	rt := testRuntime(dir)
	rt.ReadyTimeout = 30 * time.Second
	rt.DoneTimeout = 30 * time.Minute
	wrapped, err := WrapCommand([]string{"bash", "-c", "exit 0"}, rt)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(wrapped[0], wrapped[1:]...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	signaled := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	if elapsed := time.Since(signaled); elapsed > 5*time.Second {
		t.Fatalf("wrapper took %s after SIGTERM before readiness; must not wait for DoneTimeout", elapsed)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 143 {
		t.Fatalf("wrapped command error = %v, want exit 143 (stderr=%q)", err, stderr.String())
	}
	raw, err := os.ReadFile(rt.CompletionFile)
	if err != nil {
		t.Fatal(err)
	}
	var completion struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &completion); err != nil {
		t.Fatal(err)
	}
	if completion.State != "cancelled" || completion.Reason != "workload-termination" {
		t.Fatalf("completion = %+v, want cancelled/workload-termination", completion)
	}
	if !strings.Contains(stderr.String(), "metrics offloader never became ready; skipping terminal publication wait") {
		t.Fatalf("stderr = %q, want skipped terminal wait diagnostic", stderr.String())
	}
}

func TestWrapCommandWithoutReadyFileStillWaitsForDone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes a Bash wrapper")
	}
	rt := testRuntime(t.TempDir())
	rt.ReadyFile = ""
	rt.DoneTimeout = 50 * time.Millisecond
	wrapped, err := WrapCommand([]string{"bash", "-c", "exit 0"}, rt)
	if err != nil {
		t.Fatal(err)
	}
	err = exec.Command(wrapped[0], wrapped[1:]...).Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 125 {
		t.Fatalf("wrapped command error = %v, want exit 125 when ReadyFile is unset and DoneFile never appears", err)
	}
}

func TestWrapShellScriptSkipsTerminalWaitUnderPOSIXShWhenReadyMissing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes a POSIX shell wrapper")
	}
	dir := t.TempDir()
	rt := testRuntime(dir)
	rt.ReadyTimeout = time.Second
	rt.DoneTimeout = 30 * time.Minute
	script, err := WrapShellScript("#!/bin/sh\nexit 0\n", rt)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"tau_metrics_ready_seen=1",
		"tau_metrics_ready_seen=0",
		`if [ "$tau_metrics_ready_seen" -eq 0 ]; then`,
		"skipping terminal publication wait",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("WrapShellScript output missing %q:\n%s", want, script)
		}
	}
	cmd := exec.Command("sh", "-c", script)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	started := time.Now()
	err = cmd.Run()
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("POSIX sh wrapper took %s when ready file never existed", elapsed)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 124 {
		t.Fatalf("POSIX sh wrapper error = %v, want exit 124 (stderr=%q)", err, stderr.String())
	}
}

func TestWrapCommandSurfacesMissingTerminalPublication(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes a Bash wrapper")
	}
	runtime := testRuntime(t.TempDir())
	if err := os.WriteFile(runtime.ReadyFile, []byte("ready\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wrapped, err := WrapCommand([]string{"bash", "-c", "exit 0"}, runtime)
	if err != nil {
		t.Fatal(err)
	}
	err = exec.Command(wrapped[0], wrapped[1:]...).Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 125 {
		t.Fatalf("wrapped command error = %v, want exit 125 when sidecar does not acknowledge publication", err)
	}
	if _, err := os.Stat(runtime.CompletionFile); err != nil {
		t.Fatalf("workload completion was not published before the sidecar timeout: %v", err)
	}
}

func TestWrapCommandWaitsForTerminatedChildBeforeCompletion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executes and signals a Bash wrapper")
	}
	dir := t.TempDir()
	childStarted := filepath.Join(dir, "child-started")
	childFinished := filepath.Join(dir, "child-finished")
	runtime := testRuntime(dir)
	runtime.DoneFile = ""
	if err := os.WriteFile(runtime.ReadyFile, []byte("ready\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	childScript := `trap 'sleep 0.25; printf finished > "$2"; exit 42' TERM
printf started > "$1"
while :; do sleep 1; done`
	wrapped, err := WrapCommand([]string{"bash", "-c", childScript, "child", childStarted, childFinished}, runtime)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(wrapped[0], wrapped[1:]...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, childStarted, time.Second)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(runtime.CompletionFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completion file appeared before child termination: %v", err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("terminated workload wrapper unexpectedly succeeded")
	}
	if _, err := os.Stat(childFinished); err != nil {
		t.Fatalf("child termination handler did not finish: %v", err)
	}
	raw, err := os.ReadFile(runtime.CompletionFile)
	if err != nil {
		t.Fatal(err)
	}
	var completion struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &completion); err != nil {
		t.Fatal(err)
	}
	if completion.State != "cancelled" || completion.Reason != "workload-termination" {
		t.Fatalf("completion = %+v, want workload cancellation", completion)
	}
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBuildContainerCarriesHardenedRuntimeContract(t *testing.T) {
	runtime := testRuntime("/data/run")
	runtime.BaselineExistingHistory = true
	container := BuildContainer(runtime, []Mount{{Name: "data", Path: "/data"}})
	rendered := strings.ReplaceAll(strings.TrimSpace(toText(container)), "\n", " ")
	for _, want := range []string{
		"baseline-existing-history",
		"--experiment modernbert-fineweb",
		"ready-file",
		"done-file",
		"tau_workspace=research-workspace",
		"/var/run/tau",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("container missing %q: %s", want, rendered)
		}
	}
}

func TestBuildContainerRuntimeCommands(t *testing.T) {
	runtime := testRuntime("/data/run")
	collector := BuildContainer(runtime, nil)
	if got := collector["command"]; !reflect.DeepEqual(got, []any{CollectorSidecarCommand}) {
		t.Fatalf("collector command = %#v", got)
	}
	args := collector["args"].([]any)
	if len(args) < 2 || args[0] != "collect" || args[1] != "--watch" {
		t.Fatalf("collector args = %#v", args)
	}
}

func TestBuildContainerCarriesTypedADXContract(t *testing.T) {
	runtime := testRuntime("/data/run")
	runtime.Runtime = RuntimeCollectorV1
	runtime.DeliveryMode = DeliveryADXRequired
	runtime.ADXClusterURI = "https://example.kusto.windows.net"
	runtime.ADXDatabase = "TauGrid"
	runtime.ADXClientID = "00000000-0000-0000-0000-000000000001"
	runtime.ADXMaxAttempts = 4
	runtime.ADXRetryBackoff = 2 * time.Second
	runtime.ADXFinalStatusTimeout = 5 * time.Minute

	rendered := toText(BuildContainer(runtime, nil))
	for _, want := range []string{
		"--delivery-mode adx-required",
		"--adx-cluster-uri https://example.kusto.windows.net",
		"--adx-database TauGrid",
		"--adx-table TauExpMetricEventsV1",
		"--adx-mapping TauExpMetricEventsV1Json",
		"--adx-client-id 00000000-0000-0000-0000-000000000001",
		"--adx-max-attempts 4",
		"--adx-retry-backoff 2s",
		"--adx-final-status-timeout 5m0s",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("collector container missing %q: %s", want, rendered)
		}
	}
}

func toText(value any) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(strings.Join(flatten(value), " ")), "[", ""), "]", "")
}

func flatten(value any) []string {
	switch typed := value.(type) {
	case string:
		return []string{typed}
	case []any:
		var out []string
		for _, item := range typed {
			out = append(out, flatten(item)...)
		}
		return out
	case map[string]any:
		var out []string
		for key, item := range typed {
			out = append(out, key)
			out = append(out, flatten(item)...)
		}
		return out
	default:
		return nil
	}
}
