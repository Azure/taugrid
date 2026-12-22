// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build !unix

package cli

import "testing"

func setTestUmask(t *testing.T, _ int) {
	t.Helper()
	t.Skip("umask is Unix-specific")
}
