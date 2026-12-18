// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build unix

package cli

import (
	"syscall"
	"testing"
)

func setTestUmask(t *testing.T, mask int) {
	t.Helper()
	old := syscall.Umask(mask)
	t.Cleanup(func() {
		syscall.Umask(old)
	})
}
