// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package osutil

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCreateOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private.txt")

	f, err := CreateOwnerOnly(path)
	require.NoError(t, err)
	_, err = f.WriteString("secret")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "secret", string(data))

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, PermissionFileOwnerOnly, info.Mode().Perm())
	}

	// An existing file is never reused or reopened.
	_, err = CreateOwnerOnly(path)
	require.ErrorIs(t, err, os.ErrExist)
}

func TestCreateOwnerOnlyTemp(t *testing.T) {
	dir := t.TempDir()

	first, err := CreateOwnerOnlyTemp(dir, "azd-*.bicepparam")
	require.NoError(t, err)
	defer first.Close()
	second, err := CreateOwnerOnlyTemp(dir, "azd-*.bicepparam")
	require.NoError(t, err)
	defer second.Close()

	require.NotEqual(t, first.Name(), second.Name())
	for _, f := range []*os.File{first, second} {
		require.Equal(t, dir, filepath.Dir(f.Name()))
		require.True(t, strings.HasPrefix(filepath.Base(f.Name()), "azd-"))
		require.True(t, strings.HasSuffix(f.Name(), ".bicepparam"))
	}

	if runtime.GOOS != "windows" {
		info, err := first.Stat()
		require.NoError(t, err)
		require.Equal(t, PermissionFileOwnerOnly, info.Mode().Perm())
	}
}

func TestCreateOwnerOnlyTempRejectsPathSeparators(t *testing.T) {
	dir := t.TempDir()
	for _, pattern := range []string{"../escape-*", `..\escape-*`, "nested/name-*", "C:stream-*"} {
		t.Run(pattern, func(t *testing.T) {
			f, err := CreateOwnerOnlyTemp(dir, pattern)
			require.ErrorIs(t, err, os.ErrInvalid)
			require.Nil(t, f)
		})
	}
}

func TestVerifyOwnerOnlyDirectoryRejectsSharedWritableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses non-delete-shareable file handles")
	}
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o777))
	require.Error(t, VerifyOwnerOnlyDirectory(dir))
}

func TestVerifyOwnerOnlyDirectoryAcceptsPrivateDirectory(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, VerifyOwnerOnlyDirectory(dir))
}

func TestVerifyOwnerOnlyDirectoryChecksAncestors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses non-delete-shareable file handles")
	}
	base := t.TempDir()
	shared := filepath.Join(base, "shared")
	require.NoError(t, os.Mkdir(shared, 0o700))
	require.NoError(t, os.Chmod(shared, 0o777))
	private := filepath.Join(shared, "private")
	require.NoError(t, os.Mkdir(private, 0o700))
	require.Error(t, VerifyOwnerOnlyDirectory(private), "an unsafe ancestor can replace the entire private directory")
}

func TestVerifyOwnerOnlyDirectoryChecksSymlinkParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has a separate ACL-based directory check")
	}
	base := t.TempDir()
	target := filepath.Join(base, "private-target")
	require.NoError(t, os.Mkdir(target, 0o700))
	shared := filepath.Join(base, "shared")
	require.NoError(t, os.Mkdir(shared, 0o700))
	require.NoError(t, os.Chmod(shared, 0o777))
	link := filepath.Join(shared, "project-link")
	require.NoError(t, os.Symlink(target, link))
	require.Error(t, VerifyOwnerOnlyDirectory(link), "the writable lexical parent must also be checked")
}

func TestCreateOwnerOnlyTempDir(t *testing.T) {
	dir, err := CreateOwnerOnlyTempDir("azd-private-test-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
	if runtime.GOOS != "windows" {
		require.Equal(t, PermissionDirectoryOwnerOnly, info.Mode().Perm())
	}
}

func TestCreateOwnerOnlyTempDirRejectsPathPrefix(t *testing.T) {
	for _, prefix := range []string{"../escape-", `..\escape-`, "C:stream-"} {
		t.Run(prefix, func(t *testing.T) {
			dir, err := CreateOwnerOnlyTempDir(prefix)
			require.ErrorIs(t, err, os.ErrInvalid)
			require.Empty(t, dir)
		})
	}
}
