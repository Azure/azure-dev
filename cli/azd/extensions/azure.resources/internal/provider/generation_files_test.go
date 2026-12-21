// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package provider

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteGeneratedFilesForceReplacesRegularFileWithPrivatePermissions(t *testing.T) {
	project := t.TempDir()
	output := filepath.Join(project, "infra")
	require.NoError(t, os.Mkdir(output, 0o700))
	target := filepath.Join(output, "main.bicep")
	require.NoError(t, os.WriteFile(target, []byte("old, longer contents"), 0o600))
	require.NoError(t, os.Chmod(target, 0o600))

	require.NoError(t, writeGeneratedFiles(t.Context(), project, "infra", map[string][]byte{
		"main.bicep": []byte("new"),
	}, true))

	root, err := os.OpenRoot(output)
	require.NoError(t, err)
	defer root.Close()

	body, err := root.ReadFile("main.bicep")
	require.NoError(t, err)
	require.Equal(t, "new", string(body))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}
