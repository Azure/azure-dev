// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package shellcmd

import (
	"os"
	"os/exec"
	"path/filepath"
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
