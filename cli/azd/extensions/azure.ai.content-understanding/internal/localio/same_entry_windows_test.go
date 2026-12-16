// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package localio

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSameDirectoryEntryOnNTFS(t *testing.T) {
	dir := testutil.TempDir(t)
	stored := filepath.Join(dir, "stored-result-name.json")
	require.NoError(t, os.WriteFile(stored, []byte("saved"), 0o600))

	upper := filepath.Join(dir, strings.ToUpper(filepath.Base(stored)))
	same, err := SameDirectoryEntry(upper, stored)
	require.NoError(t, err)
	assert.True(t, same, "a case variant names the same entry")

	short, err := testutil.ShortPath(stored)
	require.NoError(t, err)
	if filepath.Base(short) == filepath.Base(stored) {
		t.Skipf("the volume does not provide an 8.3 name for %q", stored)
	}
	t.Logf("8.3 alias: %s", short)
	same, err = SameDirectoryEntry(short, stored)
	require.NoError(t, err)
	assert.True(t, same, "an 8.3 alias names the same entry")

	// NTFS does not give a new hard link an 8.3 name, so take the 8.3 name of
	// the original entry and add the distinct hard link afterward.
	original := filepath.Join(dir, "original-result-name.json")
	require.NoError(t, os.WriteFile(original, []byte("other"), 0o600))
	originalShort, err := testutil.ShortPath(original)
	require.NoError(t, err)
	if filepath.Base(originalShort) == filepath.Base(original) {
		t.Skipf("the volume does not provide an 8.3 name for %q", original)
	}
	link := filepath.Join(dir, "linked-result-name.json")
	require.NoError(t, os.Link(original, link))
	linkInfo, err := os.Stat(link)
	require.NoError(t, err)
	shortInfo, err := os.Stat(originalShort)
	require.NoError(t, err)
	require.True(t, os.SameFile(linkInfo, shortInfo))

	same, err = SameDirectoryEntry(originalShort, link)
	require.NoError(t, err)
	assert.False(t, same, "the 8.3 name of a distinct hard link is a different entry")
	same, err = SameDirectoryEntry(original, link)
	require.NoError(t, err)
	assert.False(t, same, "a distinct hard link is a different entry")
	same, err = SameDirectoryEntry(originalShort, original)
	require.NoError(t, err)
	assert.True(t, same)
}
