// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build unix

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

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
