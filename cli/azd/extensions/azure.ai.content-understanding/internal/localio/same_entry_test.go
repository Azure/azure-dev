// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package localio

import (
	"os"
	"path/filepath"
	"testing"

	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSameDirectoryEntry(t *testing.T) {
	dir := testutil.TempDir(t)
	stored := filepath.Join(dir, "stored.json")
	require.NoError(t, os.WriteFile(stored, []byte("saved"), 0o600))

	same, err := SameDirectoryEntry(stored, filepath.Join(dir, ".", "stored.json"))
	require.NoError(t, err)
	assert.True(t, same)

	same, err = SameDirectoryEntry(filepath.Join(dir, "missing.json"), stored)
	require.NoError(t, err)
	assert.False(t, same, "a missing path is not an existing entry")

	link := filepath.Join(dir, "link.json")
	if err := os.Link(stored, link); err == nil {
		same, err = SameDirectoryEntry(link, stored)
		require.NoError(t, err)
		assert.False(t, same, "distinct hard links are different entries")
	}
	symlink := filepath.Join(dir, "symlink.json")
	if err := os.Symlink(stored, symlink); err == nil {
		same, err = SameDirectoryEntry(symlink, stored)
		require.NoError(t, err)
		assert.False(t, same, "a symlink is not equated with its target")
	}
}
