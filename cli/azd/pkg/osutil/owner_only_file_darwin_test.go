// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build darwin

package osutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCreateOwnerOnly_DoesNotInheritParentACL(t *testing.T) {
	dir := t.TempDir()
	command := exec.Command(
		"chmod", "+a",
		"everyone allow read,readattr,readextattr,readsecurity,file_inherit,directory_inherit",
		dir,
	)
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))

	path := filepath.Join(dir, "private.txt")
	file, err := CreateOwnerOnly(path)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	output, err = exec.Command("ls", "-le", path).CombinedOutput()
	require.NoError(t, err, string(output))
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	require.Len(t, lines, 1, "the created file must not retain inherited ACL entries")

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, PermissionFileOwnerOnly, info.Mode().Perm())
}
