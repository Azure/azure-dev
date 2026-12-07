// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package shellcmd

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSingleQuote(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: "''"},
		{name: "simple", in: "my-agent", want: "'my-agent'"},
		{name: "spaces", in: "prod west", want: "'prod west'"},
		{name: "dollar expansion", in: "$HOME/$(id)", want: "'$HOME/$(id)'"},
		{name: "backticks", in: "`uname -a`", want: "'`uname -a`'"},
		{name: "single quote", in: "bob's agent", want: `'bob'\''s agent'`},
		{name: "only single quote", in: "'", want: `''\'''`},
		{name: "double quotes", in: `say "hi"`, want: `'say "hi"'`},
		{name: "windows path backslashes", in: `C:\agent templates\azure.yaml`, want: `'C:\agent templates\azure.yaml'`},
		{name: "non-ASCII", in: "café/日本語", want: "'café/日本語'"},
		{name: "shell metacharacters", in: "a; echo pwned | cat && true", want: "'a; echo pwned | cat && true'"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, SingleQuote(tc.in))
		})
	}
}

func TestSingleQuotePOSIXShellRoundTrip(t *testing.T) {
	t.Parallel()

	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("POSIX sh not available on PATH")
	}

	inputs := []string{
		"",
		"my-agent",
		"prod west",
		"$HOME",
		"$(printf INJECTED)",
		"`printf INJECTED`",
		"bob's agent",
		"'",
		"''",
		`'leading and trailing'`,
		`say "hello" && $(id)`,
		`C:\agent templates\azure.yaml`,
		"café/日本語/🚀",
		"line1\nline2",
		"a; echo INJECTED | cat > /dev/null",
	}

	for _, input := range inputs {
		t.Run(input, func(t *testing.T) {
			t.Parallel()

			script := "set -- " + SingleQuote(input) + `; printf '%d:%s' "$#" "$1"`
			// #nosec G204 -- test invokes system sh with SingleQuote output to prove literal parsing.
			out, err := exec.CommandContext(t.Context(), shPath, "-c", script).CombinedOutput()
			require.NoError(t, err, "sh -c failed: %s", string(out))
			require.Equal(t, "1:"+input, string(out))
		})
	}
}
