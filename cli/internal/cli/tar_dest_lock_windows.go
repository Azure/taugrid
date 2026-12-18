// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build windows

package cli

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

const tarDestLockRangeLen uint32 = 0xFFFFFFFF

func tryTarDestFileLock(f *os.File) error {
	handle := windows.Handle(f.Fd())
	var ol windows.Overlapped
	return windows.LockFileEx(
		handle,
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		tarDestLockRangeLen, tarDestLockRangeLen,
		&ol,
	)
}

func releaseTarDestFileLock(f *os.File) error {
	handle := windows.Handle(f.Fd())
	var ol windows.Overlapped
	return windows.UnlockFileEx(handle, 0, tarDestLockRangeLen, tarDestLockRangeLen, &ol)
}

func isTarDestLockBusy(err error) bool {
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_IO_PENDING)
}
