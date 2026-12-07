// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package shellcmd

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRender(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name  string
		value string
		want  Hint
	}{
		{"plain", "staging", Hint{Line: "azd staging"}},
		{"spaces", "prod west", Hint{Line: `azd "prod west"`}},
		{"parentheses", "prod(west)", Hint{Line: `azd "prod(west)"`}},
		{"apostrophe", "O'Brien", Hint{Line: `azd "O'Brien"`}},
		{"leading equals", "=templates/azure.yaml", Hint{Line: `azd "=templates/azure.yaml"`}},
		{"embedded equals", "token=abc==", Hint{Line: `azd "token=abc=="`}},
		{"non-ASCII", "caf\u00e9", Hint{Line: "azd \"caf\u00e9\""}},
		{"dollar", "$HOME", Hint{Line: "azd '$HOME'", POSIXOnly: true}},
		{"backtick", "part`name", Hint{Line: "azd 'part`name'", POSIXOnly: true}},
		{"double quote", `say "hi"`, Hint{Line: `azd 'say "hi"'`, POSIXOnly: true}},
		{"cmd expansion", "%TEMP%", Hint{Line: "azd '%TEMP%'", POSIXOnly: true}},
		{"delayed expansion", "!TEMP!", Hint{Line: "azd '!TEMP!'", POSIXOnly: true}},
		{"Windows path", `C:\agent templates\azure.yaml`, Hint{Line: `azd "C:\agent templates\azure.yaml"`}},
		{"UNC path", `\\host\share\azure.yaml`, Hint{Line: `azd '\\host\share\azure.yaml'`, POSIXOnly: true}},
		{"trailing backslash", `C:\temp\`, Hint{Line: `azd 'C:\temp\'`, POSIXOnly: true}},
		{"smart double quote", "a\u201cb", Hint{Line: "azd 'a\u201cb'", POSIXOnly: true}},
		{"newline", "first\nsecond", Hint{}},
		{"carriage return", "first\rsecond", Hint{}},
		{"terminal escape", "first\x1b[0m", Hint{}},
		{"nul", "first\x00second", Hint{}},
		{"line separator", "first\u2028second", Hint{}},
		{"bidi override", "safe\u202eexe", Hint{}},
		{"bidi isolate", "safe\u2066name", Hint{}},
		{"zero-width format", "my\u200bagent", Hint{}},
		{"invalid UTF-8", "value\xff", Hint{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, Render("azd", tt.value))
		})
	}
}

func TestRenderPortableShellRoundTrip(t *testing.T) {
	t.Parallel()
	want := []string{
		"staging", "prod west", "prod(west)", `C:\O'Brien's templates\azure.yaml`,
		"=templates/azure.yaml", "token=abc==",
		"https://example.test/manifest?ref=dev&v=1",
	}
	hint := Render(want...)
	require.False(t, hint.POSIXOnly)
	require.NotEmpty(t, hint.Line)

	for _, shell := range []struct {
		name   string
		args   []string
		prefix string
	}{
		{"sh", []string{"-c"}, `set -- ` + hint.Line + `; printf '%s\n' "$@"`},
		{"zsh", []string{"-c"}, `set -- ` + hint.Line + `; printf '%s\n' "$@"`},
		{"pwsh", []string{"-NoProfile", "-NonInteractive", "-Command"}, `& { $args } ` + hint.Line},
	} {
		t.Run(shell.name, func(t *testing.T) {
			t.Parallel()
			shellPath, err := exec.LookPath(shell.name)
			if err != nil {
				t.Skip(shell.name + " not available on PATH")
			}
			// #nosec G204 -- invokes a known shell with a fixed set of test arguments.
			out, err := exec.CommandContext(t.Context(), shellPath, append(shell.args, shell.prefix)...).Output()
			require.NoError(t, err)
			lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n")), "\n")
			require.Equal(t, want, lines)
		})
	}
}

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
