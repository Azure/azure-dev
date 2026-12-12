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
