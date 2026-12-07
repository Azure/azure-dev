// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Package shellcmd formats shell-safe command arguments for copyable CLI hints.
package shellcmd

import "strings"

// SingleQuote wraps s in POSIX single quotes so characters such as spaces,
// $, backticks, double quotes, backslashes, and non-ASCII runes remain literal
// when pasted into a POSIX shell. Embedded apostrophes are escaped with the
// standard close/escape/reopen single-quote sequence.
func SingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
