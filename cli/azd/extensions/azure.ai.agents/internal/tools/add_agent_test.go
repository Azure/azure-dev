// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package tools

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUnifiedInitGuidanceUsesTemplateFlag(t *testing.T) {
	t.Parallel()
	guidance := unifiedInitGuidance(`C:\O'Brien's templates\azure.yaml`)

	require.NotContains(t, guidance, "(POSIX shell)")
	require.Contains(t, guidance, `azd ai agent init -t "C:\O'Brien's templates\azure.yaml"`)
	require.NotContains(t, guidance, "azd ai agent init -m")
}

func TestUnifiedInitGuidanceShellRoundTrip(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not available on PATH")
	}

	locations := []string{
		"agent templates/azure.yaml",
		`C:\agent templates\azure.yaml`,
		"https://example.com/$(printf INJECTED)/`printf INJECTED`/azure.yaml",
		`bob's "agent" dir/café/azure.yaml`,
	}

	for _, loc := range locations {
		t.Run(loc, func(t *testing.T) {
			t.Parallel()
			guidance := unifiedInitGuidance(loc)
			var cmdLine string
			for line := range strings.SplitSeq(guidance, "\n") {
				if strings.HasPrefix(line, "azd ai agent init -t ") {
					cmdLine = line
					break
				}
			}
			require.NotEmpty(t, cmdLine)

			script := `azd() { printf '%s\n' "$@"; }; ` + cmdLine
			// #nosec G204 -- test invokes system sh to verify command guidance parses literally.
			out, err := exec.CommandContext(t.Context(), "sh", "-c", script).Output()
			require.NoError(t, err)
			lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
			require.Equal(t, []string{"ai", "agent", "init", "-t", loc}, lines)
		})
	}
}
