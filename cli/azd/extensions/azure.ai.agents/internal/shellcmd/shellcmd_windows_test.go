// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package shellcmd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRenderCmdRoundTrip(t *testing.T) {
	t.Parallel()
	for _, filename := range []string{
		"staging.json", "prod west.json", "prod(west).json", "=equals.json", `O'Brien's templates\azure.yaml`,
	} {
		t.Run(filename, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, filename)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
			require.NoError(t, os.WriteFile(path, nil, 0600))
			hint := Render("fc.exe", "/b", filename, filename)
			require.False(t, hint.POSIXOnly)
			require.NotEmpty(t, hint.Line)
			cmd := exec.CommandContext(t.Context(), "cmd.exe")
			cmd.Dir = dir
			cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: "cmd.exe /d /c " + hint.Line}
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "cmd.exe could not compare %q via %q: %s", filename, hint.Line, out)
		})
	}
}

func TestRenderPwshCmdWrapperRoundTrip(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		args []string
	}{
		{
			name: "parentheses in scope",
			args: []string{
				"echo-args.cmd", "--scope",
				"/subscriptions/sub/resourceGroups/rg-prod(west)/providers/Microsoft.CognitiveServices/accounts/acct",
			},
		},
		{
			name: "ampersand in scope",
			args: []string{"echo-args.cmd", "--scope", "rg&echo"},
		},
		{
			name: "pipe in scope",
			args: []string{"echo-args.cmd", "--scope", "rg|more"},
		},
		{
			name: "redirect in scope",
			args: []string{"echo-args.cmd", "--scope", "rg<in"},
		},
		{
			name: "redirect out scope",
			args: []string{"echo-args.cmd", "--scope", "rg>out"},
		},
		{
			name: "equals without spaces",
			args: []string{"echo-args.cmd", "--tag", "env=prod"},
		},
		{
			name: "semicolon without spaces",
			args: []string{"echo-args.cmd", "--tag", "a;b"},
		},
		{
			name: "comma without spaces",
			args: []string{"echo-args.cmd", "--tag", "a,b"},
		},
		{
			name: "empty argument",
			args: []string{"echo-args.cmd", "--assignee", "", "--scope", "/subscriptions/sub"},
		},
	} {
		t.Run("posix-only/"+tc.name, func(t *testing.T) {
			t.Parallel()
			hint := Render(tc.args...)
			require.True(t, hint.POSIXOnly, "expected POSIXOnly for %q, got %q", tc.args, hint.Line)
			require.NotContains(t, hint.Line, `""`)
		})
	}

	dir := t.TempDir()
	script := strings.Join([]string{
		"@echo off",
		`if exist "%~f0" (`,
		"    call :dump %*",
		"    exit /b 0",
		")",
		"exit /b 1",
		":dump",
		"setlocal EnableDelayedExpansion",
		":loop",
		`if "%~1"=="" goto :eof`,
		`set "arg=%~1"`,
		"echo [!arg!]",
		"shift",
		"goto :loop",
		"",
	}, "\r\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "echo-args.cmd"), []byte(script), 0600))

	wantArgs := []string{
		"role", "assignment", "create",
		"--role", "Foundry User",
		"--assignee", "00123",
		"--scope", "/subscriptions/sub/resourceGroups/rg-prod/providers/Microsoft.CognitiveServices/accounts/acct",
		"--tag", "a = b",
		"--label", "-my.env",
		"--version", "1.0",
		"--size", "4gb",
		"--id", "1234e567",
		"--marker", "--",
		"--path", `O'Brien's templates\azure.yaml`,
	}
	hint := Render(append([]string{"echo-args.cmd"}, wantArgs...)...)
	require.False(t, hint.POSIXOnly)
	require.NotEmpty(t, hint.Line)

	for _, shellName := range []string{"pwsh", "powershell.exe"} {
		t.Run("portable/"+shellName, func(t *testing.T) {
			t.Parallel()
			shellPath, err := exec.LookPath(shellName)
			if err != nil {
				t.Skip(shellName + " not available on PATH")
			}
			// #nosec G204 -- invokes a known PowerShell executable with a fixed set of test arguments.
			cmd := exec.CommandContext(
				t.Context(), shellPath, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", hint.Line,
			)
			cmd.Dir = dir
			cmd.Env = envWithPrependedPath(dir)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			require.NoError(t, err, "%s failed for %q: %s", shellName, hint.Line, stderr.String())

			rawLines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n")), "\n")
			got := make([]string, len(rawLines))
			for i, line := range rawLines {
				require.True(t, strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"),
					"unexpected line %q from %q", line, hint.Line)
				got[i] = line[1 : len(line)-1]
			}
			require.Equal(t, wantArgs, got)
		})
	}
}

func envWithPrependedPath(dir string) []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+1)
	var existingPath string
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, "PATH") {
			existingPath = v
			continue
		}
		out = append(out, kv)
	}
	newPath := dir
	if existingPath != "" {
		newPath += string(os.PathListSeparator) + existingPath
	}
	return append(out, "PATH="+newPath)
}
