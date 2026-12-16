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
	"golang.org/x/sys/windows"
)

func shortPath(t *testing.T, path string) string {
	t.Helper()
	long, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err)
	const size uint32 = windows.MAX_LONG_PATH
	buffer := make([]uint16, size)
	n, err := windows.GetShortPathName(long, &buffer[0], size)
	require.NoError(t, err)
	short := windows.UTF16ToString(buffer[:n])
	if filepath.Base(short) == filepath.Base(path) {
		t.Skipf("the volume does not provide an 8.3 name for %q", path)
	}
	return short
}

func TestSameDirectoryEntryOnNTFS(t *testing.T) {
	dir := testutil.TempDir(t)
	stored := filepath.Join(dir, "stored-result-name.json")
	require.NoError(t, os.WriteFile(stored, []byte("saved"), 0o600))

	upper := filepath.Join(dir, strings.ToUpper(filepath.Base(stored)))
	same, err := SameDirectoryEntry(upper, stored)
	require.NoError(t, err)
	assert.True(t, same, "a case variant names the same entry")

	short := shortPath(t, stored)
	t.Logf("8.3 alias: %s", short)
	same, err = SameDirectoryEntry(short, stored)
	require.NoError(t, err)
	assert.True(t, same, "an 8.3 alias names the same entry")

	// NTFS does not give a new hard link an 8.3 name, so take the 8.3 name of
	// the original entry and add the distinct hard link afterward.
	original := filepath.Join(dir, "original-result-name.json")
	require.NoError(t, os.WriteFile(original, []byte("other"), 0o600))
	originalShort := shortPath(t, original)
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
