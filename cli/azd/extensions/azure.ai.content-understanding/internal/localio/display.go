// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Formats filesystem paths for messages that users can copy into a shell.

package localio

import (
	"runtime"
	"strconv"
	"strings"
	"unicode/utf8"
)

// QuotePath quotes path so it can be pasted literally into PowerShell on Windows and into
// POSIX shells such as bash and zsh elsewhere. Ordinary paths use double quotes without
// escaping backslashes. Paths with characters those shells expand or treat as quotes use
// single quotes instead. Go escaping handles invalid UTF-8 and runes that are not
// printable, keeping messages unambiguous and free of terminal control sequences.
func QuotePath(path string) string {
	return quotePath(path, runtime.GOOS == "windows")
}

func quotePath(path string, windows bool) string {
	if !utf8.ValidString(path) || strings.ContainsFunc(path, func(r rune) bool { return !strconv.IsPrint(r) }) {
		return strconv.Quote(path)
	}
	// PowerShell also treats typographic quotes as string delimiters.
	doubleSpecial := "$`\"!“”„"
	if !windows {
		doubleSpecial = "$`\"!\\"
	}
	if !strings.ContainsAny(path, doubleSpecial) {
		return `"` + path + `"`
	}
	if windows {
		return "'" + strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛").Replace(path) + "'"
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}
