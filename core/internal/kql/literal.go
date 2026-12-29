// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Package kql contains shared Kusto query syntax.
package kql

import "strings"

// QuoteString encodes value as a Kusto verbatim string literal.
func QuoteString(value string) string {
	return "@'" + strings.ReplaceAll(value, "'", "''") + "'"
}
