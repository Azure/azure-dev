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
	batchWrapper := len(args) > 0 && isBatchWrapper(args[0])
	for i, arg := range args {
		switch {
		case !utf8.ValidString(arg), strings.ContainsFunc(arg, unsafeControlRune):
			return Hint{}
		case unquotedToken(arg):
			parts[i] = arg
		case portableDoubleQuoted(arg, batchWrapper):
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

func unquotedToken(arg string) bool {
	if arg == "" || strings.ContainsFunc(arg, func(r rune) bool { return !plainRune(r) }) {
		return false
	}
	if arg[0] == '-' {
		return isCleanFlag(arg)
	}
	if (isASCIIDigit(arg[0]) || arg[0] == '+' || arg[0] == '.') && isPowerShellNumber(arg) {
		return false
	}
	return true
}

func isCleanFlag(arg string) bool {
	if !strings.HasPrefix(arg, "-") {
		return false
	}
	rest := arg[1:]
	if strings.HasPrefix(rest, "-") {
		rest = rest[1:]
	}
	if rest == "" || !isASCIIAlpha(rest[0]) {
		return false
	}
	for i := 1; i < len(rest); i++ {
		c := rest[i]
		if !isASCIIAlpha(c) && !isASCIIDigit(c) && c != '-' {
			return false
		}
	}
	return true
}

func isPowerShellNumber(s string) bool {
	if s == "" {
		return false
	}
	if s[0] == '+' {
		s = s[1:]
		if s == "" {
			return false
		}
	}

	if len(s) >= 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X' || s[1] == 'b' || s[1] == 'B') {
		isHex := s[1] == 'x' || s[1] == 'X'
		rest := s[2:]
		n := 0
		for n < len(rest) {
			c := rest[n]
			if isHex {
				if !isASCIIDigit(c) && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
					break
				}
			} else if c != '0' && c != '1' {
				break
			}
			n++
		}
		if n == 0 {
			return false
		}
		return isPowerShellNumericSuffix(rest[n:], false)
	}

	i := 0
	for i < len(s) && isASCIIDigit(s[i]) {
		i++
	}
	intDigits := i
	if i < len(s) && s[i] == '.' {
		if i+1 >= len(s) || !isASCIIDigit(s[i+1]) {
			return false
		}
		i++
		for i < len(s) && isASCIIDigit(s[i]) {
			i++
		}
	} else if intDigits == 0 {
		return false
	}

	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		j := i + 1
		if j < len(s) && (s[j] == '+' || s[j] == '-') {
			j++
		}
		expStart := j
		for j < len(s) && isASCIIDigit(s[j]) {
			j++
		}
		if j == expStart {
			return false
		}
		i = j
	}

	return isPowerShellNumericSuffix(s[i:], true)
}

func isPowerShellNumericSuffix(suffix string, allowDecimal bool) bool {
	s := strings.ToLower(suffix)
	if len(s) >= 2 {
		switch s[len(s)-2:] {
		case "kb", "mb", "gb", "tb", "pb":
			s = s[:len(s)-2]
		}
	}
	switch s {
	case "", "u", "l", "y", "s", "n", "ul", "uy", "us":
		return true
	case "d":
		return allowDecimal
	default:
		return false
	}
}

func isASCIIAlpha(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isBatchWrapper(cmd string) bool {
	lower := strings.ToLower(cmd)
	return lower == "az" || strings.HasSuffix(lower, ".cmd") || strings.HasSuffix(lower, ".bat")
}

func portableDoubleQuoted(arg string, batchWrapper bool) bool {
	if arg == "" {
		return false
	}
	if batchWrapper {
		if strings.ContainsAny(arg, "&|<>()") {
			return false
		}
		if strings.ContainsAny(arg, ";,=") && !strings.ContainsRune(arg, ' ') {
			return false
		}
	}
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
