// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package envfile

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name   string
		dotenv string
		want   map[string]string
	}{
		{"EndsWithQuote", `A="say \"hi\""`, map[string]string{"A": `say "hi"`}},
		{"OnlyQuotes", `A="\"\""`, map[string]string{"A": `""`}},
		{"EndsWithBackslash", "A=\"C:\\\\dir\\\\\"\nB=\"b\"", map[string]string{"A": `C:\dir\`, "B": "b"}},
		{"EndsWithBackslashAndQuote", `A="x\\\""`, map[string]string{"A": `x\"`}},
		{"MultipleLines", "A=\"one\n\\\"two\\\"\"\nB=\"b\"", map[string]string{"A": "one\n\"two\"", "B": "b"}},
		{"WindowsLineEnds", "A=\"\\\"a\\\"\"\r\nB=\"C:\\\\\"\r\n", map[string]string{"A": `"a"`, "B": `C:\`}},
		{"Comment", `A="C:\\dir\\" # note`, map[string]string{"A": `C:\dir\`}},
		{"ExpandedVariable", "A=\"\\\"a\\\"\"\nB=\"${A}!\"", map[string]string{"A": `"a"`, "B": `"a"!`}},
		{"QuoteAfterBackslashes", `A="a\\"b"`, map[string]string{"A": `a\"b`}},
		{"HashAfterBackslashes", `A="a\\"#b"`, map[string]string{"A": `a\"#b`}},
		{"SingleQuotes", `A='say "hi"'`, map[string]string{"A": `say "hi"`}},
		{"Unquoted", `A=C:\dir\`, map[string]string{"A": `C:\dir\`}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse(strings.NewReader(tt.dotenv))
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestParse_ErrorShowsOriginalText(t *testing.T) {
	_, err := Parse(strings.NewReader("A=\"\\\"a\\\"\"\nB=\"b"))
	require.ErrorContains(t, err, "unterminated quoted value")
	require.NotContains(t, err.Error(), endMarker)
}
