// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"os"
	"path/filepath"
	"testing"

	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/require"
)

func TestChooseURLEntryAcceptsCaseAliasForSameWindowsFile(t *testing.T) {
	dir := testutil.TempDir(t)
	storedPath := filepath.Join(dir, "invoice.json")
	selectedPath := filepath.Join(dir, "INVOICE.json")
	require.NoError(t, os.WriteFile(storedPath, []byte("saved result"), 0o600))
	storedInfo, err := os.Stat(storedPath)
	require.NoError(t, err)
	selectedInfo, err := os.Stat(selectedPath)
	if err != nil {
		t.Skipf("test directory does not provide case-insensitive lookup: %v", err)
	}
	require.True(t, os.SameFile(storedInfo, selectedInfo))

	source, err := describeURL("https://example.com/invoice.pdf")
	require.NoError(t, err)
	const id = "test entry"
	selected, err := chooseURLEntry(
		t.Context(), map[string]urlEntry{id: {Path: storedPath, Name: "stored"}},
		id, source, "", selectedPath, nil,
	)
	require.NoError(t, err)
	require.Equal(t, filepath.Clean(storedPath), filepath.Clean(selected.Path))
}
