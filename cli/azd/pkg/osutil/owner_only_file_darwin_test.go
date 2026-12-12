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
	dir := resolvedOwnerOnlyTestTempDir(t)
	command := exec.Command(
		"chmod", "+a",
		"everyone allow read,readattr,readextattr,readsecurity,file_inherit,directory_inherit",
		dir,
	)
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))

	// A PATH-provided chmod wrapper must not be able to bypass ACL removal.
	wrapperDir := resolvedOwnerOnlyTestTempDir(t)
	wrapper := filepath.Join(wrapperDir, "chmod")
	require.NoError(t, os.WriteFile(wrapper, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	t.Setenv("PATH", wrapperDir)

	path := filepath.Join(dir, "private.txt")
	file, err := CreateOwnerOnly(path)
	require.NoError(t, err)
	require.Equal(t, path, file.Name(), "returned handle must name the published file")
	require.NoError(t, file.Close())

	output, err = exec.Command("/bin/ls", "-le", path).CombinedOutput()
	require.NoError(t, err, string(output))
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	require.Len(t, lines, 1, "the created file must not retain inherited ACL entries")

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, PermissionFileOwnerOnly, info.Mode().Perm())
}

func TestCreateOwnerOnlyTempDirIn_DoesNotInheritParentACL(t *testing.T) {
	parent := resolvedOwnerOnlyTestTempDir(t)
	command := exec.Command(
		"/bin/chmod", "+a",
		"everyone allow read,readattr,readextattr,readsecurity,file_inherit,directory_inherit",
		parent,
	)
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))

	dir, err := CreateOwnerOnlyTempDirIn(parent, "azd-private-acl-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	output, err = exec.Command("/bin/ls", "-lde", dir).CombinedOutput()
	require.NoError(t, err, string(output))
	require.Len(t, strings.Split(strings.TrimSpace(string(output)), "\n"), 1,
		"private snapshot directory must not retain inherited ACL entries")
}

func TestVerifyOwnerOnlyDirectoryAllowsDenyOnlyACL(t *testing.T) {
	dir := resolvedOwnerOnlyTestTempDir(t)
	output, err := exec.Command("/bin/chmod", "+a", "everyone deny delete", dir).CombinedOutput()
	if err != nil {
		t.Skipf("filesystem does not support test ACLs: %s", output)
	}
	require.NoError(t, VerifyOwnerOnlyDirectory(dir))
}

func TestVerifyOwnerOnlyDirectoryRejectsWriteACL(t *testing.T) {
	dir := resolvedOwnerOnlyTestTempDir(t)
	output, err := exec.Command("/bin/chmod", "+a", "everyone allow delete", dir).CombinedOutput()
	if err != nil {
		t.Skipf("filesystem does not support test ACLs: %s", output)
	}
	require.Error(t, VerifyOwnerOnlyDirectory(dir))
}

func TestMacOSACLAllowsDirectoryMutation(t *testing.T) {
	require.False(t, macOSACLAllowsDirectoryMutation("0: everyone deny delete", "adithya", "501"))
	require.False(t, macOSACLAllowsDirectoryMutation("0: everyone allow read,readattr", "adithya", "501"))
	require.False(t, macOSACLAllowsDirectoryMutation("0: user:adithya allow delete", "adithya", "501"))
	require.True(t, macOSACLAllowsDirectoryMutation("0: everyone allow delete", "adithya", "501"))
	require.True(t, macOSACLAllowsDirectoryMutation("0: group:staff allow add_subdirectory", "adithya", "501"))
	require.True(t, macOSACLAllowsDirectoryMutation("0: group:owner allow delete", "adithya", "501"))
	require.True(t, macOSACLAllowsDirectoryMutation("1: user:other allow delete", "adithya", "501"))
	require.False(t, macOSACLAllowsDirectoryMutation("0: user:501 allow delete", "adithya", "501"))
}
