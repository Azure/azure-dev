// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore OICI

package osutil

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// MkdirPrivateTemp sets a protected ACL at creation time. The directory's
// files and subdirectories inherit access for the current user only.
func MkdirPrivateTemp() (string, error) {
	parent, err := filepath.Abs(os.TempDir())
	if err != nil {
		return "", err
	}
	parent, err = filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	if err := requirePersistentACLs(parent); err != nil {
		return "", err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	if err := verifySnapshotWindowsAncestors(parent, user.User.Sid); err != nil {
		return "", err
	}
	sid := user.User.Sid.String()
	sd, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;OICI;FA;;;" + sid + ")")
	if err != nil {
		return "", err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	for range 10 {
		var random [16]byte
		rand.Read(random[:])
		dir := filepath.Join(parent, "azd-snapshot-"+hex.EncodeToString(random[:]))
		path, err := windows.UTF16PtrFromString(dir)
		if err != nil {
			return "", err
		}
		err = windows.CreateDirectory(path, &sa)
		runtime.KeepAlive(sd)
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			continue
		}
		if err != nil {
			return "", err
		}
		if err := verifyPrivateACL(dir, user.User.Sid); err != nil {
			_ = os.Remove(dir)
			return "", err
		}
		return dir, nil
	}
	return "", os.ErrExist
}

func verifySnapshotWindowsAncestors(parent string, user *windows.SID) error {
	rejected := errors.New("snapshot staging requires trusted Windows temporary directory ancestry")
	volume := filepath.VolumeName(parent)
	if len(volume) != 2 || volume[1] != ':' {
		return rejected
	}
	root := volume + string(filepath.Separator)
	rootPtr, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return err
	}
	if windows.GetDriveType(rootPtr) != windows.DRIVE_FIXED {
		return rejected
	}

	// Check the root first and each child only after its parent is verified.
	current := root
	if err := verifySnapshotWindowsComponent(current, user, rejected); err != nil {
		return err
	}
	for _, name := range strings.Split(strings.TrimPrefix(parent, root), string(filepath.Separator)) {
		if name == "" {
			continue
		}
		current = filepath.Join(current, name)
		if err := verifySnapshotWindowsComponent(current, user, rejected); err != nil {
			return err
		}
	}
	return nil
}

func verifySnapshotWindowsComponent(path string, user *windows.SID, rejected error) error {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	attributes, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return err
	}
	if attributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return rejected
	}

	info := windows.SECURITY_INFORMATION(windows.OWNER_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION)
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, info)
	if err != nil {
		return err
	}
	return verifySnapshotWindowsDescriptor(sd, user, rejected)
}

func verifySnapshotWindowsDescriptor(sd *windows.SECURITY_DESCRIPTOR, user *windows.SID, rejected error) error {
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if !trustedSnapshotWindowsSID(owner, user) || dacl == nil {
		return rejected
	}

	// FILE_DELETE_CHILD is not declared by x/sys/windows.
	const fileDeleteChild = 0x40
	const mutable = windows.DELETE | windows.WRITE_DAC | windows.WRITE_OWNER | fileDeleteChild |
		windows.FILE_WRITE_ATTRIBUTES | windows.GENERIC_ALL | windows.GENERIC_WRITE
	for i := range dacl.AceCount {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, uint32(i), &ace); err != nil {
			return err
		}
		if ace == nil {
			return rejected
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		// Do not infer effective access from unfamiliar or conditional ACE types.
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return rejected
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if ace.Mask&mutable != 0 && !trustedSnapshotWindowsSID(sid, user) {
			return rejected
		}
	}
	return nil
}

// The Windows Modules Installer service can own system directory ancestors.
const snapshotWindowsInstallerSID = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"

func trustedSnapshotWindowsSID(sid, user *windows.SID) bool {
	return sid != nil && (sid.Equals(user) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
		sid.IsWellKnown(windows.WinLocalSystemSid) || sid.String() == snapshotWindowsInstallerSID)
}

func requirePersistentACLs(parent string) error {
	path, err := windows.UTF16PtrFromString(parent)
	if err != nil {
		return err
	}
	volume := make([]uint16, 32768)
	if err := windows.GetVolumePathName(path, &volume[0], uint32(len(volume))); err != nil {
		return err
	}
	var flags uint32
	if err := windows.GetVolumeInformation(&volume[0], nil, 0, nil, nil, &flags, nil, 0); err != nil {
		return err
	}
	if flags&windows.FILE_PERSISTENT_ACLS == 0 {
		return errors.New("snapshot staging volume does not support persistent Windows ACLs")
	}
	return nil
}

func verifyPrivateACL(dir string, user *windows.SID) error {
	attributes := windows.SECURITY_INFORMATION(windows.OWNER_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION)
	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, attributes)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	control, _, err := sd.Control()
	if err != nil {
		return err
	}
	rejected := errors.New("snapshot staging directory does not have the expected owner-only ACL")
	if owner == nil || !owner.Equals(user) || dacl == nil || dacl.AceCount != 1 ||
		control&windows.SE_DACL_PROTECTED == 0 {
		return rejected
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		return err
	}
	if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
		return rejected
	}
	sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	if !sid.Equals(user) || ace.Header.AceFlags&(windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE) !=
		windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE {
		return rejected
	}
	return nil
}
