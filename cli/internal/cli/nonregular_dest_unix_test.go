// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build unix

package cli

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/spf13/cobra"
)

func shortUnixSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ts-")
	must(t, err)
	if len(filepath.Join(dir, "sub", "ep.sock")) >= 100 {
		_ = os.RemoveAll(dir)
		dir, err = os.MkdirTemp("/tmp", "ts-")
		must(t, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestNonRegularDestinationsRejected(t *testing.T) {
	dest := shortUnixSocketDir(t)
	sub := filepath.Join(dest, "sub")
	must(t, os.MkdirAll(sub, 0o755))
	fifoPath, sockPath := filepath.Join(sub, "pipe.bin"), filepath.Join(sub, "ep.sock")
	must(t, syscall.Mkfifo(fifoPath, 0o600))
	ln, err := net.Listen("unix", sockPath)
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	cmd := &cobra.Command{}
	cmd.SetOut(io.Discard)

	for _, tc := range []struct {
		entry, path, remote string
		wantMode            os.FileMode
	}{
		{"sub/pipe.bin", fifoPath, "/data/run/pipe.bin", os.ModeNamedPipe},
		{"sub/ep.sock", sockPath, "/data/run/ep.sock", os.ModeSocket},
	} {
		_, _, err := extractTarStream(bytes.NewReader(makeTarArchive(t, []tarTestEntry{regTar(tc.entry, "x", 0o644)})), dest)
		assertErr(t, err, "")
		ctx, cancel := context.WithCancel(context.Background())
		_, _, streamErr := streamPVCFileCommandToDest(cancel, exec.CommandContext(ctx, "sh", "-c", "exit 99"), tc.remote, "blob-training", sub)
		cancel()
		for _, err := range []error{
			saveRunGetFile(cmd, "table", tc.path, tc.remote, "blob-training", []byte("x")),
			writeStagedFile(tc.path, 0o644, func(w io.Writer) error { _, e := w.Write([]byte("x")); return e }),
			saveRunGetFile(cmd, "table", sub, tc.remote, "blob-training", []byte("x")),
			streamErr,
		} {
			assertErr(t, err, "refusing non-regular destination")
		}
		if fi, err := os.Lstat(tc.path); err != nil || fi.Mode()&tc.wantMode == 0 {
			t.Fatalf("%s modified: fi=%v err=%v", tc.entry, fi, err)
		}
	}

	// TOCTOU guard: commit() rejects a FIFO created after staging.
	toctouDest := shortUnixSocketDir(t)
	staged, err := stageTarStream(bytes.NewReader(makeTarArchive(t, []tarTestEntry{regTar("late-pipe", "x", 0o644)})), toctouDest)
	must(t, err)
	defer func() { _ = staged.cleanup() }()
	lateFIFO := filepath.Join(toctouDest, "late-pipe")
	must(t, syscall.Mkfifo(lateFIFO, 0o600))
	assertErr(t, staged.commit(), "")
	if fi, err := os.Lstat(lateFIFO); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("late FIFO modified: fi=%v err=%v", fi, err)
	}
}

func TestPVCObjectTypeProbeScriptDetectsNonRegularFileAsOther(t *testing.T) {
	dir := t.TempDir()
	fifoPath, brokenLink := filepath.Join(dir, "pipe"), filepath.Join(dir, "dangling")
	must(t, syscall.Mkfifo(fifoPath, 0o600))
	must(t, os.Symlink(filepath.Join(dir, "missing-target"), brokenLink))
	for _, p := range []string{fifoPath, brokenLink} {
		out, err := exec.Command("sh", "-c", pvcObjectTypeProbeScript(), "helper", p).Output()
		must(t, err)
		if got, err := parsePVCObjectType(string(out)); err != nil || got != pvcObjectTypeOther {
			t.Fatalf("parse(%q) = (%q, %v), want %q", string(out), got, err, pvcObjectTypeOther)
		}
	}
}
