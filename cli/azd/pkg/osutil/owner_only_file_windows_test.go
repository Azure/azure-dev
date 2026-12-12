// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build windows

package osutil

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// inheritedACE is the ACE flag Windows sets on entries that came from the parent directory.
const (
	inheritedACE  = 0x10
	fileAllAccess = 0x001F01FF
)

func TestCreateOwnerOnly_WindowsDACL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shared")
	require.NoError(t, os.Mkdir(dir, 0o700))

	// Give Everyone inheritable read access on the parent. The created file must
	// remain private by protecting its DACL rather than inheriting this grant.
	parentUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	parentDescriptor, err := windows.SecurityDescriptorFromString(
		"D:(A;;FA;;;" + parentUser.User.Sid.String() + ")(A;OICI;GR;;;WD)",
	)
	require.NoError(t, err)
	parentDACL, _, err := parentDescriptor.DACL()
	require.NoError(t, err)
	require.NoError(t, windows.SetNamedSecurityInfo(
		dir,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, parentDACL, nil,
	))

	assertPersistentACLs := func(t *testing.T, f *os.File) {
		t.Helper()
		var flags uint32
		require.NoError(t, windows.GetVolumeInformationByHandle(windows.Handle(f.Fd()), nil, 0, nil, nil, &flags, nil, 0))
		require.NotZero(t, flags&windows.FILE_PERSISTENT_ACLS, "volume must enforce persistent ACLs")
	}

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
		require.Zero(t, ace.Header.AceFlags&(inheritedACE|
			windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE),
			"the only allow entry must not be inherited or propagate")
		require.EqualValues(t, fileAllAccess, ace.Mask)

		user, err := windows.GetCurrentProcessToken().GetTokenUser()
		require.NoError(t, err)
		require.True(t, windows.EqualSid(user.User.Sid, (*windows.SID)(unsafe.Pointer(&ace.SidStart))),
			"the only allowed principal must be the current user")
	}

	t.Run("CreateOwnerOnly", func(t *testing.T) {
		path := filepath.Join(dir, "private.txt")
		f, err := CreateOwnerOnly(path)
		require.NoError(t, err)
		require.Equal(t, path, f.Name())
		defer f.Close()

		assertPersistentACLs(t, f)
		assertOwnerOnly(t, path)
	})

}

func TestCreateOwnerOnly_WindowsDACL_OnlyCurrentUserCanAccessFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owner-only.txt")
	file, err := CreateOwnerOnly(path)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	require.NoError(t, err)
	owner, _, err := descriptor.Owner()
	require.NoError(t, err)
	current, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	require.True(t, windows.EqualSid(owner, current.User.Sid))
	acl, _, err := descriptor.DACL()
	require.NoError(t, err)
	require.NotNil(t, acl)
	require.EqualValues(t, 1, acl.AceCount, "no broad or inherited principal may receive access")
	var ace *windows.ACCESS_ALLOWED_ACE
	require.NoError(t, windows.GetAce(acl, 0, &ace))
	require.EqualValues(t, windows.ACCESS_ALLOWED_ACE_TYPE, ace.Header.AceType)
	require.True(t, windows.EqualSid(current.User.Sid, (*windows.SID)(unsafe.Pointer(&ace.SidStart))))
}

func TestVerifyOwnerOnlyDirectoryRejectsOtherUserWriteAccess(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shared")
	require.NoError(t, os.Mkdir(dir, 0o700))
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	descriptor, err := windows.SecurityDescriptorFromString(
		"D:P(A;;FA;;;" + user.User.Sid.String() + ")(A;;WD;;;WD)(A;;DC;;;WD)",
	)
	require.NoError(t, err)
	dacl, _, err := descriptor.DACL()
	require.NoError(t, err)
	require.NoError(t, windows.SetNamedSecurityInfo(
		dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil,
	))
	require.Error(t, VerifyOwnerOnlyDirectory(dir))
}

func TestCreateOwnerOnlyTempDir_WindowsDACL(t *testing.T) {
	dir, err := CreateOwnerOnlyTempDir("azd-private-test-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	require.NoError(t, err)
	control, _, err := sd.Control()
	require.NoError(t, err)
	require.NotZero(t, control&windows.SE_DACL_PROTECTED)
	owner, _, err := sd.Owner()
	require.NoError(t, err)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	require.True(t, windows.EqualSid(owner, user.User.Sid))
	acl, _, err := sd.DACL()
	require.NoError(t, err)
	require.NotNil(t, acl)
	require.EqualValues(t, 1, acl.AceCount)
	var ace *windows.ACCESS_ALLOWED_ACE
	require.NoError(t, windows.GetAce(acl, 0, &ace))
	require.EqualValues(t, windows.ACCESS_ALLOWED_ACE_TYPE, ace.Header.AceType)
	require.EqualValues(t, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE,
		ace.Header.AceFlags&(windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE))
	require.EqualValues(t, fileAllAccess, ace.Mask)
	require.True(t, windows.EqualSid(user.User.Sid, (*windows.SID)(unsafe.Pointer(&ace.SidStart))))
}

func TestVerifyOwnerOnlyDirectoryAllowsAncestorCreateSubdirectoryGrant(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent")
	require.NoError(t, os.Mkdir(parent, 0o700))
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	descriptor, err := windows.SecurityDescriptorFromString(
		"D:P(A;;FA;;;" + user.User.Sid.String() + ")(A;;AD;;;WD)",
	)
	require.NoError(t, err)
	dacl, _, err := descriptor.DACL()
	require.NoError(t, err)
	require.NoError(t, windows.SetNamedSecurityInfo(parent, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil))
	child := filepath.Join(parent, "private")
	require.NoError(t, os.Mkdir(child, 0o700))
	require.NoError(t, VerifyOwnerOnlyDirectory(child),
		"an ancestor's create-subdirectory-only grant cannot replace the existing private child")
}

func TestCreateOwnerOnlyTempDirIn_WindowsDACL(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent")
	require.NoError(t, os.Mkdir(parent, 0o700))
	dir, err := CreateOwnerOnlyTempDirIn(parent, "azd-private-dir-")
	require.NoError(t, err)
	parentInfo, err := os.Stat(parent)
	require.NoError(t, err)
	actualParentInfo, err := os.Stat(filepath.Dir(dir))
	require.NoError(t, err)
	require.True(t, os.SameFile(parentInfo, actualParentInfo))
	defer os.RemoveAll(dir)

	pathPtr, err := windows.UTF16PtrFromString(dir)
	require.NoError(t, err)
	handle, err := windows.CreateFile(
		pathPtr,
		windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	require.NoError(t, err)
	defer windows.CloseHandle(handle)
	var volumeFlags uint32
	require.NoError(t, windows.GetVolumeInformationByHandle(
		handle, nil, 0, nil, nil, &volumeFlags, nil, 0,
	))
	require.NotZero(t, volumeFlags&windows.FILE_PERSISTENT_ACLS)

	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	require.NoError(t, err)
	control, _, err := sd.Control()
	require.NoError(t, err)
	require.NotZero(t, control&windows.SE_DACL_PROTECTED)
	owner, _, err := sd.Owner()
	require.NoError(t, err)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	require.True(t, windows.EqualSid(owner, user.User.Sid))
	acl, _, err := sd.DACL()
	require.NoError(t, err)
	require.NotNil(t, acl)
	require.EqualValues(t, 1, acl.AceCount)
	var ace *windows.ACCESS_ALLOWED_ACE
	require.NoError(t, windows.GetAce(acl, 0, &ace))
	require.EqualValues(t, windows.ACCESS_ALLOWED_ACE_TYPE, ace.Header.AceType)
	require.EqualValues(t, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE,
		ace.Header.AceFlags&(windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE))
	require.EqualValues(t, fileAllAccess, ace.Mask)
	require.True(t, windows.EqualSid(user.User.Sid, (*windows.SID)(unsafe.Pointer(&ace.SidStart))))
}
