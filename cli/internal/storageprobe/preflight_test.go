// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package storageprobe

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestScriptAvoidsAwkDependency(t *testing.T) {
	script := Script()
	if strings.Contains(script, "awk ") {
		t.Fatalf("storage preflight should not require awk:\n%s", script)
	}
}

func TestScriptWarnsWhenDfUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test depends on POSIX shell PATH semantics")
	}
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	binDir := t.TempDir()
	for _, name := range []string{"mkdir", "rm"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("%s not available", name)
		}
		if err := os.Symlink(path, filepath.Join(binDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	hotDir := filepath.Join(t.TempDir(), "hot")
	if err := os.Mkdir(hotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bashPath, "-c", Script())
	cmd.Env = []string{
		"PATH=" + binDir,
		"TAU_HOT_DIR=" + hotDir,
		"TAU_DATA_DIR=" + filepath.Join(t.TempDir(), "data"),
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("storage preflight should continue without df; err=%v output=%s", err, out)
	}
	if !strings.Contains(string(out), "tau storage warning: df not found; skipping free-space check for "+hotDir) {
		t.Fatalf("missing df warning:\n%s", out)
	}
}

func runPreflight(t *testing.T, env []string) (string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("test depends on POSIX shell semantics")
	}
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	cmd := exec.Command(bashPath, "-c", Script()+"\necho \"status=$TAU_STORAGE_HOT_STATUS hot_dir=$TAU_HOT_DIR reason=$TAU_STORAGE_HOT_REASON\"")
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "TAU_HOT_PROBE_MIB=1", "TAU_HOT_MIN_WRITE_MBPS=0", "TAU_HOT_REQUIRED_KIB=0"}, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func hotFixture(t *testing.T, mounts func(hot string) string) []string {
	t.Helper()
	hot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mountinfo := filepath.Join(t.TempDir(), "mountinfo")
	table := "25 1 0:30 / / rw,relatime - overlay overlay rw,lowerdir=/l,upperdir=/u,workdir=/w\n" +
		"30 25 8:1 /var/lib/kubelet/pods/p/etc-hosts /etc/hosts rw,relatime - ext4 /dev/sda1 rw\n" +
		mounts(hot)
	if err := os.WriteFile(mountinfo, []byte(table), 0o644); err != nil {
		t.Fatal(err)
	}
	return []string{
		"TAU_HOT_DIR=" + hot,
		"TAU_DATA_DIR=" + filepath.Join(t.TempDir(), "data"),
		"TAU_HOT_MOUNTINFO=" + mountinfo,
	}
}

func TestScriptReportsHotBacking(t *testing.T) {
	cases := []struct {
		name    string
		mounts  func(hot string) string
		require bool
		wantErr bool
		want    []string
	}{
		{
			name: "logical volume",
			mounts: func(hot string) string {
				return "31 25 253:3 / " + hot + " rw,relatime shared:5 - xfs /dev/topolvm/vol-1 rw,prjquota\n"
			},
			require: true,
			want:    []string{"source=/dev/topolvm/vol-1 fstype=xfs", "backing=dedicated", "status=hot"},
		},
		{
			name: "emptyDir on the kubelet disk",
			mounts: func(hot string) string {
				return "32 25 8:1 /var/lib/kubelet/pods/p/volumes/kubernetes.io~empty-dir/tau-hot " + hot + " rw,relatime - ext4 /dev/sda1 rw\n"
			},
			require: true,
			wantErr: true,
			want:    []string{"source=/dev/sda1 fstype=ext4", "backing=kubelet-disk", "tau storage error: ", "is on the node's kubelet disk; TAU_HOT_REQUIRE_LOCAL=1 forbids falling back"},
		},
		{
			name:    "directory on the container root",
			mounts:  func(string) string { return "" },
			require: true,
			wantErr: true,
			want:    []string{"source=overlay fstype=overlay", "backing=container-root", "is on the container root filesystem;"},
		},
		{
			name: "kubelet disk without require",
			mounts: func(hot string) string {
				return "32 25 8:1 /var/lib/kubelet/pods/p/volumes/kubernetes.io~empty-dir/tau-hot " + hot + " rw,relatime - ext4 /dev/sda1 rw\n"
			},
			want: []string{"backing=kubelet-disk", "status=hot"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := hotFixture(t, tc.mounts)
			if tc.require {
				env = append(env, "TAU_HOT_REQUIRE_LOCAL=1")
			}
			out, err := runPreflight(t, env)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v, wantErr=%v\n%s", err, tc.wantErr, out)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("output missing %q:\n%s", want, out)
				}
			}
			if tc.wantErr && strings.Contains(out, "status=") {
				t.Errorf("preflight should stop before the workload:\n%s", out)
			}
		})
	}
}

func TestScriptFreeSpaceCheck(t *testing.T) {
	if _, err := exec.LookPath("df"); err != nil {
		t.Skip("df not available")
	}
	dedicated := func(hot string) string {
		return "31 25 253:3 / " + hot + " rw,relatime - xfs /dev/topolvm/vol-1 rw\n"
	}
	env := append(hotFixture(t, dedicated), "TAU_HOT_REQUIRED_KIB=999999999999")
	out, err := runPreflight(t, env)
	if err != nil {
		t.Fatalf("fallback should not fail: %v\n%s", err, out)
	}
	if !strings.Contains(out, "status=durable-fallback") || !strings.Contains(out, "reason=insufficient free space") {
		t.Fatalf("expected free-space fallback:\n%s", out)
	}
	if !strings.Contains(out, ".tau-hot-fallback/") {
		t.Fatalf("expected per-pod hot fallback directory:\n%s", out)
	}
	if strings.Contains(out, "avail_kib=unknown") {
		t.Fatalf("df free space was not parsed:\n%s", out)
	}

	env = append(hotFixture(t, dedicated), "TAU_HOT_REQUIRED_KIB=999999999999", "TAU_HOT_REQUIRE_LOCAL=1")
	out, err = runPreflight(t, env)
	if err == nil || !strings.Contains(out, "tau storage error: ") || !strings.Contains(out, "insufficient free space") {
		t.Fatalf("require-local should fail on low free space: err=%v\n%s", err, out)
	}
}

func TestScriptRequireLocalFailsWhenHotDirMissing(t *testing.T) {
	out, err := runPreflight(t, []string{
		"TAU_HOT_DIR=" + filepath.Join(t.TempDir(), "absent"),
		"TAU_DATA_DIR=" + filepath.Join(t.TempDir(), "data"),
		"TAU_HOT_REQUIRE_LOCAL=1",
	})
	if err == nil || !strings.Contains(out, "is missing; TAU_HOT_REQUIRE_LOCAL=1 forbids falling back") {
		t.Fatalf("require-local should fail on a missing hot dir: err=%v\n%s", err, out)
	}
}

func TestScriptRequireLocalFailsWhenHotDirNotWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	hot := filepath.Join(t.TempDir(), "hot")
	if err := os.Mkdir(hot, 0o555); err != nil {
		t.Fatal(err)
	}
	out, err := runPreflight(t, []string{
		"TAU_HOT_DIR=" + hot,
		"TAU_DATA_DIR=" + filepath.Join(t.TempDir(), "data"),
		"TAU_HOT_REQUIRE_LOCAL=1",
	})
	if err == nil || !strings.Contains(out, "is not writable; TAU_HOT_REQUIRE_LOCAL=1 forbids falling back") {
		t.Fatalf("require-local should fail on a read-only hot dir: err=%v\n%s", err, out)
	}
}

func runPreflightStrict(t *testing.T, env []string) (map[string]string, string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("test depends on POSIX shell semantics")
	}
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	trailer := "\nprintf 'OUT:%s=%s\\n' " +
		"TAU_STORAGE_HOT_STATUS \"$TAU_STORAGE_HOT_STATUS\" " +
		"TAU_HOT_DIR \"$TAU_HOT_DIR\" " +
		"TAU_DATASETS_DIR \"$TAU_DATASETS_DIR\" " +
		"TAU_CHECKPOINTS_DIR \"$TAU_CHECKPOINTS_DIR\" " +
		"TAU_STORAGE_HOT_REASON \"$TAU_STORAGE_HOT_REASON\" " +
		"TAU_STORAGE_HOT_WRITE_MBPS \"$TAU_STORAGE_HOT_WRITE_MBPS\"\n"
	cmd := exec.Command(bashPath, "-c", "set -euo pipefail\n"+Script()+trailer)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "TAU_HOT_PROBE_MIB=1", "TAU_HOT_MIN_WRITE_MBPS=0", "TAU_HOT_REQUIRED_KIB=0"}, env...)
	outBytes, err := cmd.CombinedOutput()
	out := string(outBytes)
	got := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "OUT:") {
			continue
		}
		kv := strings.TrimPrefix(line, "OUT:")
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			got[k] = v
		}
	}
	return got, out, err
}

func writeFakeProbeTiming(t *testing.T) string {
	t.Helper()
	pyDir := t.TempDir()
	code := "import os, time\n" +
		"_deltas = [float(x) for x in os.environ['TEST_PROBE_DELTAS'].split(',') if x]\n" +
		"_now = 100.0\n" +
		"_calls = 0\n" +
		"def _monotonic():\n" +
		"    global _now, _calls\n" +
		"    _calls += 1\n" +
		"    if _calls % 2 == 0:\n" +
		"        idx = (_calls // 2) - 1\n" +
		"        _now += _deltas[idx] if idx < len(_deltas) else _deltas[-1]\n" +
		"    return _now\n" +
		"def _sleep(sec):\n" +
		"    log = os.environ.get('TEST_SLEEP_LOG')\n" +
		"    if log:\n" +
		"        with open(log, 'a') as f:\n" +
		"            f.write('%.6f\\n' % sec)\n" +
		"time.monotonic = _monotonic\n" +
		"time.sleep = _sleep\n"
	if err := os.WriteFile(filepath.Join(pyDir, "sitecustomize.py"), []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}
	return pyDir
}

func TestScriptWriteProbeRetriesTransientSlowness(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	hot := t.TempDir()
	data := filepath.Join(t.TempDir(), "data")
	sleepLog := filepath.Join(t.TempDir(), "sleeps.txt")
	pyDir := writeFakeProbeTiming(t)
	got, out, err := runPreflightStrict(t, []string{
		"TAU_HOT_DIR=" + hot,
		"TAU_DATA_DIR=" + data,
		"TAU_HOT_PROBE_MIB=1",
		"TAU_HOT_MIN_WRITE_MBPS=50",
		"TAU_HOT_PROBE_ATTEMPTS=3",
		"TAU_HOT_PROBE_RETRY_MAX_SECONDS=0.01",
		"PYTHONPATH=" + pyDir,
		"TEST_PROBE_DELTAS=0.05,0.005",
		"TEST_SLEEP_LOG=" + sleepLog,
	})
	if err != nil {
		t.Fatalf("transient slow probe should succeed on retry: %v\n%s", err, out)
	}
	if got["TAU_STORAGE_HOT_STATUS"] != "hot" {
		t.Fatalf("status = %q, want hot\n%s", got["TAU_STORAGE_HOT_STATUS"], out)
	}
	if got["TAU_HOT_DIR"] != hot {
		t.Fatalf("hot_dir = %q, want %q\n%s", got["TAU_HOT_DIR"], hot, out)
	}
	if got["TAU_DATASETS_DIR"] != filepath.Join(hot, "datasets") {
		t.Fatalf("datasets_dir = %q, want %q\n%s", got["TAU_DATASETS_DIR"], filepath.Join(hot, "datasets"), out)
	}
	if got["TAU_CHECKPOINTS_DIR"] != filepath.Join(hot, "checkpoints") {
		t.Fatalf("checkpoints_dir = %q, want %q\n%s", got["TAU_CHECKPOINTS_DIR"], filepath.Join(hot, "checkpoints"), out)
	}
	if got["TAU_STORAGE_HOT_WRITE_MBPS"] != "200.000" {
		t.Fatalf("write_mbps = %q, want 200.000\n%s", got["TAU_STORAGE_HOT_WRITE_MBPS"], out)
	}
	rawSleeps, err := os.ReadFile(sleepLog)
	if err != nil {
		t.Fatalf("expected retry sleep log: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(rawSleeps)), "\n")
	if len(lines) != 1 {
		t.Fatalf("retry sleep count = %d, want 1 (%q)", len(lines), string(rawSleeps))
	}
}

func TestScriptSlowWriteProbeKeepsPodLocalHotDir(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	hot := t.TempDir()
	data := filepath.Join(t.TempDir(), "data")
	pyDir := writeFakeProbeTiming(t)
	got, out, err := runPreflightStrict(t, []string{
		"TAU_HOT_DIR=" + hot,
		"TAU_DATA_DIR=" + data,
		"TAU_HOT_PROBE_MIB=1",
		"TAU_HOT_MIN_WRITE_MBPS=50",
		"TAU_HOT_PROBE_ATTEMPTS=3",
		"TAU_HOT_PROBE_RETRY_MAX_SECONDS=0",
		"PYTHONPATH=" + pyDir,
		"TEST_PROBE_DELTAS=0.1,0.025,0.05",
	})
	if err != nil {
		t.Fatalf("slow probe fallback should not fail: %v\n%s", err, out)
	}
	if got["TAU_STORAGE_HOT_STATUS"] != "durable-fallback" {
		t.Fatalf("status = %q, want durable-fallback\n%s", got["TAU_STORAGE_HOT_STATUS"], out)
	}
	if got["TAU_STORAGE_HOT_WRITE_MBPS"] != "40.000" {
		t.Fatalf("write_mbps = %q, want best attempt 40.000\n%s", got["TAU_STORAGE_HOT_WRITE_MBPS"], out)
	}
	if got["TAU_STORAGE_HOT_REASON"] != "write probe slow (40.000 MB/s < 50 MB/s)" {
		t.Fatalf("reason = %q\n%s", got["TAU_STORAGE_HOT_REASON"], out)
	}
	if got["TAU_HOT_DIR"] != hot {
		t.Fatalf("hot_dir = %q, want pod-local %q\n%s", got["TAU_HOT_DIR"], hot, out)
	}
	if got["TAU_DATASETS_DIR"] != filepath.Join(data, "datasets") {
		t.Fatalf("datasets_dir = %q, want %q\n%s", got["TAU_DATASETS_DIR"], filepath.Join(data, "datasets"), out)
	}
	if got["TAU_CHECKPOINTS_DIR"] != filepath.Join(data, "checkpoints") {
		t.Fatalf("checkpoints_dir = %q, want %q\n%s", got["TAU_CHECKPOINTS_DIR"], filepath.Join(data, "checkpoints"), out)
	}

	dedicated := func(h string) string {
		return "31 25 253:3 / " + h + " rw,relatime - xfs /dev/topolvm/vol-1 rw\n"
	}
	reqEnv := append(hotFixture(t, dedicated),
		"TAU_HOT_PROBE_MIB=1",
		"TAU_HOT_MIN_WRITE_MBPS=50",
		"TAU_HOT_PROBE_ATTEMPTS=2",
		"TAU_HOT_PROBE_RETRY_MAX_SECONDS=0",
		"TAU_HOT_REQUIRE_LOCAL=1",
		"PYTHONPATH="+pyDir,
		"TEST_PROBE_DELTAS=0.1,0.025",
	)
	_, reqOut, reqErr := runPreflightStrict(t, reqEnv)
	if reqErr == nil || !strings.Contains(reqOut, "write probe slow (40.000 MB/s < 50 MB/s); TAU_HOT_REQUIRE_LOCAL=1 forbids falling back") {
		t.Fatalf("require-local should fail on sustained slow write probe: err=%v\n%s", reqErr, reqOut)
	}
}

func TestScriptUnusableHotDirUsesPerPodFallbackDir(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	missing := filepath.Join(t.TempDir(), "absent")

	gotA, outA, errA := runPreflightStrict(t, []string{
		"TAU_HOT_DIR=" + missing,
		"TAU_DATA_DIR=" + data,
		"HOSTNAME=nethack-pod-a",
	})
	if errA != nil {
		t.Fatalf("pod-a fallback failed: %v\n%s", errA, outA)
	}
	gotB, outB, errB := runPreflightStrict(t, []string{
		"TAU_HOT_DIR=" + missing,
		"TAU_DATA_DIR=" + data,
		"HOSTNAME=nethack-pod-b",
	})
	if errB != nil {
		t.Fatalf("pod-b fallback failed: %v\n%s", errB, outB)
	}
	gotBad, outBad, errBad := runPreflightStrict(t, []string{
		"TAU_HOT_DIR=" + missing,
		"TAU_DATA_DIR=" + data,
		"HOSTNAME=../escape",
	})
	if errBad != nil {
		t.Fatalf("sanitized host fallback failed: %v\n%s", errBad, outBad)
	}

	wantPrefixA := filepath.Join(data, ".tau-hot-fallback", "nethack-pod-a-")
	wantPrefixB := filepath.Join(data, ".tau-hot-fallback", "nethack-pod-b-")
	wantPrefixBad := filepath.Join(data, ".tau-hot-fallback", "pod-")

	for _, tc := range []struct {
		name   string
		got    map[string]string
		out    string
		prefix string
	}{
		{"pod-a", gotA, outA, wantPrefixA},
		{"pod-b", gotB, outB, wantPrefixB},
		{"unsafe-host", gotBad, outBad, wantPrefixBad},
	} {
		if tc.got["TAU_STORAGE_HOT_STATUS"] != "durable-fallback" {
			t.Fatalf("%s status = %q, want durable-fallback\n%s", tc.name, tc.got["TAU_STORAGE_HOT_STATUS"], tc.out)
		}
		if tc.got["TAU_HOT_DIR"] == data {
			t.Fatalf("%s hot_dir collided with shared TAU_DATA_DIR %q\n%s", tc.name, data, tc.out)
		}
		if !strings.HasPrefix(tc.got["TAU_HOT_DIR"], tc.prefix) {
			t.Fatalf("%s hot_dir = %q, want prefix %q\n%s", tc.name, tc.got["TAU_HOT_DIR"], tc.prefix, tc.out)
		}
		info, err := os.Stat(tc.got["TAU_HOT_DIR"])
		if err != nil || !info.IsDir() {
			t.Fatalf("%s fallback dir %q not created: err=%v", tc.name, tc.got["TAU_HOT_DIR"], err)
		}
		if tc.got["TAU_DATASETS_DIR"] != filepath.Join(data, "datasets") {
			t.Fatalf("%s datasets_dir = %q, want %q", tc.name, tc.got["TAU_DATASETS_DIR"], filepath.Join(data, "datasets"))
		}
		if tc.got["TAU_CHECKPOINTS_DIR"] != filepath.Join(data, "checkpoints") {
			t.Fatalf("%s checkpoints_dir = %q, want %q", tc.name, tc.got["TAU_CHECKPOINTS_DIR"], filepath.Join(data, "checkpoints"))
		}
	}
	if gotA["TAU_HOT_DIR"] == gotB["TAU_HOT_DIR"] {
		t.Fatalf("concurrent pods got identical hot_dir %q", gotA["TAU_HOT_DIR"])
	}
}
