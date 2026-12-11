// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package exec

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewRunArgs(t *testing.T) {
	t.Run("WithDefaults", func(t *testing.T) {
		runArgs := NewRunArgs("az", "login")

		require.Equal(t, "az", runArgs.Cmd)
		require.Len(t, runArgs.Args, 1)
		require.Equal(t, []string{"login"}, runArgs.Args)
		require.Equal(t, false, runArgs.Interactive)
		require.Equal(t, false, runArgs.UseShell)
		require.False(t, runArgs.shellSet)
		require.Empty(t, runArgs.WindowsCommandLine)
		require.Equal(t, "", runArgs.Cwd)
		require.Nil(t, runArgs.DebugLogging)
		require.False(t, runArgs.DebugStderrOnly)
		require.Len(t, runArgs.Env, 0)
	})

	t.Run("WithOverrides", func(t *testing.T) {
		runArgs := NewRunArgs("az", "login").
			WithCwd("cwd").
			WithEnv([]string{"foo", "bar"}).
			WithInteractive(true).
			WithShell(true).
			WithDebugLogging(true).
			WithDebugStderrOnly().
			AppendParams("param1", "param2")

		require.Equal(t, "az", runArgs.Cmd)
		require.Len(t, runArgs.Args, 3)
		require.Equal(t, []string{"login", "param1", "param2"}, runArgs.Args)
		require.Equal(t, true, runArgs.Interactive)
		require.Equal(t, true, runArgs.UseShell)
		require.True(t, runArgs.shellSet)
		require.Equal(t, "cwd", runArgs.Cwd)
		require.Equal(t, true, *runArgs.DebugLogging)
		require.True(t, runArgs.DebugStderrOnly)
		require.Len(t, runArgs.Env, 2)
		require.Equal(t, runArgs.Env, []string{"foo", "bar"})
	})

	t.Run("ExplicitNoShell", func(t *testing.T) {
		args := NewRunArgs("azd").WithShell(false)
		require.False(t, args.UseShell)
		require.True(t, args.shellSet)
	})
}
