// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Package shellcmd formats shell-safe command arguments for copyable CLI hints.
package shellcmd

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Hint is a copyable command line. An empty Line means a value cannot be displayed safely.
type Hint struct {
	Line      string
	POSIXOnly bool
}

// Render prefers syntax shared by POSIX shells, PowerShell, and cmd.exe.
// Printable values outside that subset use POSIX quoting and must be labeled.
func Render(args ...string) Hint {
	parts := make([]string, len(args))
	var posixOnly bool
	for i, arg := range args {
		switch {
		case !utf8.ValidString(arg), strings.ContainsFunc(arg, unsafeControlRune):
			return Hint{}
		case arg != "" && !strings.ContainsFunc(arg, func(r rune) bool { return !plainRune(r) }):
			parts[i] = arg
		case portableDoubleQuoted(arg):
			parts[i] = `"` + arg + `"`
		default:
			parts[i] = SingleQuote(arg)
			posixOnly = true
		}
	}
	return Hint{Line: strings.Join(parts, " "), POSIXOnly: posixOnly}
}

func unsafeControlRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029'
}

func plainRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
		strings.ContainsRune("-_./:+", r)
}

func portableDoubleQuoted(arg string) bool {
	// Interior, isolated backslashes are literal; pairs and trailing backslashes are not.
	return !strings.ContainsAny(arg, "$`\"%!^\u2018\u2019\u201a\u201b\u201c\u201d\u201e\u201f") &&
		!strings.Contains(arg, `\\`) && !strings.HasSuffix(arg, `\`)
}

// ShellSuffix labels a POSIX-only hint without changing its command line.
func (h Hint) ShellSuffix() string {
	if h.POSIXOnly {
		return " (POSIX shell)"
	}
	return ""
}

// Inline formats a hint for prose, or gives non-command guidance when it cannot be rendered.
func (h Hint) Inline(fallback string) string {
	if h.Line == "" {
		return fallback
	}
	fence := "`"
	for strings.Contains(h.Line, fence) {
		fence += "`"
	}
	return fence + h.Line + fence + h.ShellSuffix()
}

// SingleQuote wraps s in POSIX single quotes so characters such as spaces,
// $, backticks, double quotes, backslashes, and non-ASCII runes remain literal
// when pasted into a POSIX shell. Embedded apostrophes are escaped with the
// standard close/escape/reopen single-quote sequence.
// Use Render for terminal hints; SingleQuote does not reject control characters.
func SingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
