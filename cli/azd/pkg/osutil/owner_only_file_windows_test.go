// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build windows

package osutil

import (
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// inheritedACE is the ACE flag Windows sets on entries that came from the parent directory.
const inheritedACE = 0x10

func TestCreateOwnerOnly_WindowsDACL(t *testing.T) {
	dir := t.TempDir()

	assertOwnerOnly := func(t *testing.T, path string) {
		t.Helper()

		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		require.NoError(t, err)

		// The DACL must be protected so nothing is inherited from the parent directory.
		control, _, err := sd.Control()
		require.NoError(t, err)
		require.NotZero(t, control&windows.SE_DACL_PROTECTED, "DACL must not inherit from the parent directory")

		acl, _, err := sd.DACL()
		require.NoError(t, err)
		require.NotNil(t, acl, "file must have an explicit DACL")

		// Exactly one allow entry, for the current user, and not inherited.
		require.EqualValues(t, 1, acl.AceCount)
		var ace *windows.ACCESS_ALLOWED_ACE
		require.NoError(t, windows.GetAce(acl, 0, &ace))
		require.EqualValues(t, windows.ACCESS_ALLOWED_ACE_TYPE, ace.Header.AceType)
		require.Zero(t, ace.Header.AceFlags&inheritedACE, "entry must not be inherited")
		require.NotZero(t, ace.Mask)

		user, err := windows.GetCurrentProcessToken().GetTokenUser()
		require.NoError(t, err)
		require.True(t, windows.EqualSid(user.User.Sid, (*windows.SID)(unsafe.Pointer(&ace.SidStart))),
			"the only allowed principal must be the current user")
	}

	t.Run("CreateOwnerOnly", func(t *testing.T) {
		path := filepath.Join(dir, "private.txt")
		f, err := CreateOwnerOnly(path)
		require.NoError(t, err)
		defer f.Close()

		assertOwnerOnly(t, path)
	})

	t.Run("CreateOwnerOnlyTemp", func(t *testing.T) {
		f, err := CreateOwnerOnlyTemp(dir, "azd-*.bicepparam")
		require.NoError(t, err)
		defer f.Close()

		assertOwnerOnly(t, f.Name())
	})
}
