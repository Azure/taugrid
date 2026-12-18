// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build !windows

package cli

import (
	"errors"
	"os"
	"syscall"
)

func tryTarDestFileLock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

func releaseTarDestFileLock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

func isTarDestLockBusy(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}
