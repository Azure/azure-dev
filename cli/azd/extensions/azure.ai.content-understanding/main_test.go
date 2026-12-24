// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStandaloneFailureExitsNonzeroAndWritesStderr(t *testing.T) {
	const child = "CU_TEST_STANDALONE_FAILURE"
	if os.Getenv(child) == "1" {
		os.Args = []string{os.Args[0], "version", "unexpected-argument"}
		main()
		return
	}

	binary, err := os.Executable()
	require.NoError(t, err)
	// #nosec G204 -- Re-execute this test binary to exercise main's exit path.
	command := exec.CommandContext(t.Context(), binary, "-test.run=^TestStandaloneFailureExitsNonzeroAndWritesStderr$")
	command.Dir = t.TempDir()
	command.Env = append(os.Environ(), child+"=1", "AZD_SERVER=", "AZD_CWD=", "NO_COLOR=1")
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err = command.Run()
	exit, ok := errors.AsType[*exec.ExitError](err)
	require.True(t, ok, "expected a process failure, got %v", err)
	assert.NotZero(t, exit.ExitCode())
	assert.Empty(t, stdout.String())
	assert.Contains(t, stderr.String(), "Error: The command arguments or options are invalid.")
}
