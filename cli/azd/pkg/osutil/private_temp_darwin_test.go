// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package osutil

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMkdirPrivateTempUnderDarwin(t *testing.T) {
	t.Run("private parent", func(t *testing.T) {
		parent := t.TempDir()
		require.NoError(t, os.Chmod(parent, 0o700))
		dir, err := mkdirPrivateTempUnder(parent)
		require.NoError(t, err)
		wantParent, err := filepath.EvalSymlinks(parent)
		require.NoError(t, err)
		require.Equal(t, wantParent, filepath.Dir(dir))
		info, err := os.Stat(dir)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		require.NoError(t, requirePrivateDarwinTempDir(dir))
	})

	t.Run("reject a directory shared by mode before staging", func(t *testing.T) {
		parent := t.TempDir()
		require.NoError(t, os.Chmod(parent, 0o750))
		dir, err := mkdirPrivateTempUnder(parent)
		require.ErrorContains(t, err, "owner-only directory")
		require.Empty(t, dir)
		children, err := os.ReadDir(parent)
		require.NoError(t, err)
		require.Empty(t, children)
	})

	t.Run("reject inheritable ACL before staging", func(t *testing.T) {
		parent := t.TempDir()
		require.NoError(t, os.Chmod(parent, 0o700))
		// Even an ACL granting access back to the same owner must not be inherited.
		currentUser, err := user.Current()
		require.NoError(t, err)
		entry := "user:" + currentUser.Username + " allow list,file_inherit,directory_inherit"
		out, err := exec.Command("/bin/chmod", "+a", entry, parent).CombinedOutput()
		require.NoError(t, err, "%s", out)
		t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-N", parent).Run() })
		dir, err := mkdirPrivateTempUnder(parent)
		require.ErrorContains(t, err, "temporary directory ACL")
		require.Empty(t, dir)
		children, err := os.ReadDir(parent)
		require.NoError(t, err)
		require.Empty(t, children)
	})
}
