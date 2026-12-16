// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build unix

package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/spf13/cobra"
)

func shortUnixSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ts-")
	if err != nil {
		t.Fatal(err)
	}
	if len(filepath.Join(dir, "sub", "ep.sock")) >= 100 {
		_ = os.RemoveAll(dir)
		dir, err = os.MkdirTemp("/tmp", "ts-")
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(dir)
	})
	return dir
}

func createTestUnixSocket(t *testing.T, sockPath string) {
	t.Helper()
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
	})
}

func TestExtractTarStreamRejectsExistingFIFOAndUnixSocket(t *testing.T) {
	dest := shortUnixSocketDir(t)
	if err := os.MkdirAll(filepath.Join(dest, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	fifoPath := filepath.Join(dest, "sub", "pipe")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	sockPath := filepath.Join(dest, "sub", "ep.sock")
	createTestUnixSocket(t, sockPath)

	for _, tc := range []struct {
		name     string
		entry    string
		path     string
		wantMode os.FileMode
	}{
		{name: "fifo", entry: "sub/pipe", path: fifoPath, wantMode: os.ModeNamedPipe},
		{name: "unix-socket", entry: "sub/ep.sock", path: sockPath, wantMode: os.ModeSocket},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := makeTarArchive(t, []tarTestEntry{
				{hdr: tar.Header{Name: tc.entry, Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("overwrite")},
			})
			if _, _, err := extractTarStream(bytes.NewReader(archive), dest); err == nil {
				t.Fatalf("extractTarStream unexpectedly overwrote existing %s", tc.name)
			}
			fi, err := os.Lstat(tc.path)
			if err != nil {
				t.Fatalf("lstat %s after rejection: %v", tc.path, err)
			}
			if fi.Mode()&tc.wantMode == 0 {
				t.Fatalf("%s mode changed to %v, want %v intact", tc.name, fi.Mode(), tc.wantMode)
			}
		})
	}

	// Also verify commit() rejects a FIFO/socket that appears after staging (TOCTOU guard).
	toctouDest := shortUnixSocketDir(t)
	archive := makeTarArchive(t, []tarTestEntry{
		{hdr: tar.Header{Name: "late-pipe", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("overwrite")},
	})
	staged, err := stageTarStream(bytes.NewReader(archive), toctouDest)
	if err != nil {
		t.Fatalf("stageTarStream: %v", err)
	}
	defer func() { _ = staged.cleanup() }()
	lateFIFO := filepath.Join(toctouDest, "late-pipe")
	if err := syscall.Mkfifo(lateFIFO, 0o600); err != nil {
		t.Fatalf("mkfifo late: %v", err)
	}
	if err := staged.commit(); err == nil {
		t.Fatal("commit() unexpectedly replaced non-regular destination created after staging")
	}
	if fi, err := os.Lstat(lateFIFO); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("late FIFO was modified: fi=%v err=%v", fi, err)
	}
}

func TestSingleFileDownloadRejectsExistingFIFOAndUnixSocket(t *testing.T) {
	dir := shortUnixSocketDir(t)
	fifoPath := filepath.Join(dir, "pipe.bin")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	sockPath := filepath.Join(dir, "ep.sock")
	createTestUnixSocket(t, sockPath)

	cmd := &cobra.Command{}
	cmd.SetOut(io.Discard)

	for _, tc := range []struct {
		name       string
		directDest string
		remotePath string
		wantMode   os.FileMode
	}{
		{name: "fifo", directDest: fifoPath, remotePath: "/data/run/pipe.bin", wantMode: os.ModeNamedPipe},
		{name: "unix-socket", directDest: sockPath, remotePath: "/data/run/ep.sock", wantMode: os.ModeSocket},
	} {
		t.Run(tc.name+"/direct-dest", func(t *testing.T) {
			err := saveRunGetFile(cmd, "table", tc.directDest, tc.remotePath, "blob-training", []byte("data"))
			if err == nil || !strings.Contains(err.Error(), "refusing non-regular destination") {
				t.Fatalf("saveRunGetFile(direct %s) = %v, want non-regular rejection", tc.name, err)
			}
			err = writeStagedFile(tc.directDest, 0o644, func(w io.Writer) error {
				_, werr := w.Write([]byte("data"))
				return werr
			})
			if err == nil || !strings.Contains(err.Error(), "refusing non-regular destination") {
				t.Fatalf("writeStagedFile(direct %s) = %v, want non-regular rejection", tc.name, err)
			}
			fi, statErr := os.Lstat(tc.directDest)
			if statErr != nil || fi.Mode()&tc.wantMode == 0 {
				t.Fatalf("%s was modified: fi=%v err=%v", tc.name, fi, statErr)
			}
		})

		t.Run(tc.name+"/dir-dest", func(t *testing.T) {
			err := saveRunGetFile(cmd, "table", dir, tc.remotePath, "blob-training", []byte("data"))
			if err == nil || !strings.Contains(err.Error(), "refusing non-regular destination") {
				t.Fatalf("saveRunGetFile(dir %s) = %v, want non-regular rejection", tc.name, err)
			}

			execCtx, cancelExec := context.WithCancel(context.Background())
			defer cancelExec()
			streamCmd := exec.CommandContext(execCtx, "sh", "-c", "exit 99")
			_, _, err = streamPVCFileCommandToDest(cancelExec, streamCmd, tc.remotePath, "blob-training", dir)
			if err == nil || !strings.Contains(err.Error(), "refusing non-regular destination") {
				t.Fatalf("streamPVCFileCommandToDest(dir %s) = %v, want non-regular rejection", tc.name, err)
			}
			fi, statErr := os.Lstat(tc.directDest)
			if statErr != nil || fi.Mode()&tc.wantMode == 0 {
				t.Fatalf("%s in dir was modified: fi=%v err=%v", tc.name, fi, statErr)
			}
		})
	}
}

func TestPVCObjectTypeProbeScriptDetectsNonRegularFileAsOther(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	brokenLink := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "missing-target"), brokenLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "fifo", path: fifoPath},
		{name: "broken-symlink", path: brokenLink},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command("sh", "-c", pvcObjectTypeProbeScript(), "helper", tc.path).Output()
			if err != nil {
				t.Fatalf("probe failed: %v", err)
			}
			got, err := parsePVCObjectType(string(out))
			if err != nil || got != pvcObjectTypeOther {
				t.Fatalf("parsePVCObjectType(%q) = (%q, %v), want (%q, nil)", string(out), got, err, pvcObjectTypeOther)
			}
		})
	}
}
