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

func TestSnapshotTempComponentTrusted(t *testing.T) {
	t.Parallel()
	const uid = 1000
	for _, tt := range []struct {
		name  string
		mode  os.FileMode
		owner uint32
		want  bool
	}{
		{"private", os.ModeDir | 0o700, uid, true},
		{"root-owned", os.ModeDir | 0o755, 0, true},
		{"sticky shared", os.ModeDir | os.ModeSticky | 0o777, 0, true},
		{"group writable", os.ModeDir | 0o775, uid, false},
		{"untrusted owner", os.ModeDir | 0o700, 2000, false},
		{"not a directory", 0o600, uid, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, snapshotTempComponentTrusted(tt.mode, tt.owner, uid))
		})
	}
}
