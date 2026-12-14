// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build !windows && !darwin

package osutil

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMkdirPrivateTemp(t *testing.T) {
	t.Parallel()
	dir, err := MkdirPrivateTemp()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.Remove(dir)) })

	info, err := os.Lstat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
	require.Zero(t, info.Mode().Perm()&0o077)
}
