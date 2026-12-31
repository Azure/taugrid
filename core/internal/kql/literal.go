// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Package kql contains shared Kusto query syntax.
package kql

import (
	"fmt"
	"strings"
	"unicode"
)

// QuoteString encodes value as a Kusto verbatim string literal.
func QuoteString(value string) string {
	var b strings.Builder
	b.WriteString("@'")
	for _, r := range value {
		switch {
		case unicode.IsControl(r):
			fmt.Fprintf(&b, "' '\\u%04x' @'", r)
		case r == '\'':
			b.WriteString("''")
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}
