// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build windows

package osutil

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

func createOwnerOnlyTempDir(prefix string) (string, error) {
	return createOwnerOnlyTempDirIn(os.TempDir(), prefix)
}

func createOwnerOnlyTempDirIn(parent, prefix string) (string, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("getting current user: %w", err)
	}
	sid := user.User.Sid.String()
	descriptor, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;OICI;FA;;;" + sid + ")")
	if err != nil {
		return "", fmt.Errorf("building private directory security descriptor: %w", err)
	}
	attributes := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: descriptor,
	}
	absoluteParent, err := filepath.Abs(parent)
	if err != nil {
		return "", fmt.Errorf("resolving temporary directory path: %w", err)
	}
	if err := VerifyOwnerOnlyDirectory(absoluteParent); err != nil {
		return "", fmt.Errorf("temporary directory is not protected: %w", err)
	}
	parent, err = filepath.EvalSymlinks(absoluteParent)
	if err != nil {
		return "", fmt.Errorf("resolving temporary directory: %w", err)
	}
	originalInfo, err := os.Stat(absoluteParent)
	if err != nil {
		return "", fmt.Errorf("checking temporary directory identity: %w", err)
	}
	resolvedInfo, err := os.Stat(parent)
	if err != nil || !os.SameFile(originalInfo, resolvedInfo) {
		return "", fmt.Errorf("temporary directory changed while it was being verified")
	}
	for range 100 {
		randomBytes := make([]byte, 12)
		if _, err := rand.Read(randomBytes); err != nil {
			return "", err
		}
		name := filepath.Join(parent, prefix+hex.EncodeToString(randomBytes))
		pathPtr, err := windows.UTF16PtrFromString(name)
		if err != nil {
			return "", err
		}
		if err := windows.CreateDirectory(pathPtr, attributes); err != nil {
			if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
				continue
			}
			return "", fmt.Errorf("creating private temporary directory: %w", err)
		}
		h, err := windows.CreateFile(pathPtr, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err != nil {
			_ = os.Remove(name)
			return "", err
		}
		var flags uint32
		aclErr := windows.GetVolumeInformationByHandle(h, nil, 0, nil, nil, &flags, nil, 0)
		_ = windows.CloseHandle(h)
		if aclErr == nil && flags&windows.FILE_PERSISTENT_ACLS != 0 {
			var sd *windows.SECURITY_DESCRIPTOR
			sd, aclErr = windows.GetNamedSecurityInfo(name, windows.SE_FILE_OBJECT,
				windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
			if aclErr == nil {
				control, _, controlErr := sd.Control()
				owner, _, ownerErr := sd.Owner()
				acl, _, daclErr := sd.DACL()
				if controlErr != nil || ownerErr != nil || daclErr != nil ||
					control&windows.SE_DACL_PROTECTED == 0 || owner == nil ||
					!windows.EqualSid(owner, user.User.Sid) || acl == nil || acl.AceCount != 1 {
					aclErr = fmt.Errorf("private temporary directory DACL is not owner-only")
				} else {
					var ace *windows.ACCESS_ALLOWED_ACE
					if aceErr := windows.GetAce(acl, 0, &ace); aceErr != nil {
						aclErr = aceErr
					} else {
						sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
						inheritFlags := uint8(windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE)
						if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE ||
							ace.Header.AceFlags&inheritFlags != inheritFlags || ace.Mask != 0x001F01FF ||
							!windows.EqualSid(sid, user.User.Sid) {
							aclErr = fmt.Errorf("private temporary directory DACL grants access beyond the current user")
						}
					}
				}
			}
		}
		if aclErr != nil || flags&windows.FILE_PERSISTENT_ACLS == 0 {
			_ = os.Remove(name)
			if aclErr != nil {
				return "", fmt.Errorf("checking temporary directory ACL support: %w", aclErr)
			}
			return "", fmt.Errorf("temporary filesystem does not enforce persistent ACLs")
		}
		return name, nil
	}
	return "", fmt.Errorf("could not create a unique private temporary directory")
}

func createOwnerOnly(path string) (*os.File, error) {
	if err := VerifyOwnerOnlyDirectory(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("owner-only file parent is not protected: %w", err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("getting current user: %w", err)
	}

	// Protected DACL ("P") with a single entry granting file-all access to the current user: nothing is inherited
	// from the parent directory and nobody else is granted access.
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return nil, fmt.Errorf("building owner-only security descriptor: %w", err)
	}

	attributes := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: descriptor,
	}

	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}

	// The descriptor is applied when the file is created, so there is no window in which the file exists with
	// inherited permissions.
	handle, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		attributes,
		windows.CREATE_NEW,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}

	cleanupOnFailure := func(cause error) error {
		closeErr := windows.CloseHandle(handle)
		removeErr := windows.DeleteFile(pathPtr)
		return errors.Join(cause, closeErr, removeErr)
	}
	var volumeFlags uint32
	if err := windows.GetVolumeInformationByHandle(handle, nil, 0, nil, nil, &volumeFlags, nil, 0); err != nil {
		return nil, fmt.Errorf("checking filesystem ACL support for %s: %w", path, cleanupOnFailure(err))
	}
	if volumeFlags&windows.FILE_PERSISTENT_ACLS == 0 {
		return nil, fmt.Errorf("filesystem for %s does not support persistent access-control lists: %w", path,
			cleanupOnFailure(errors.New("owner-only ACL enforcement is unavailable")))
	}

	return os.NewFile(uintptr(handle), path), nil
}

// VerifyOwnerOnlyDirectory checks every ancestor because write access to an ancestor
// can allow a different user to rename the directory containing the private files.
// It fails closed for ACL entries that grant write/delete rights to any principal
// other than the current user, LocalSystem, or Administrators.
func VerifyOwnerOnlyDirectory(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolving private file directory: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return fmt.Errorf("resolving private file directory reparse points: %w", err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("getting current user: %w", err)
	}
	trusted := map[string]bool{
		user.User.Sid.String(): true,
		"S-1-5-18":             true, // LocalSystem
		"S-1-5-32-544":         true, // Builtin Administrators
		"S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464": true, // TrustedInstaller
	}
	for _, start := range []string{filepath.Clean(absolute), filepath.Clean(resolved)} {
		for current := start; ; current = filepath.Dir(current) {
			pathPtr, pathErr := windows.UTF16PtrFromString(current)
			if pathErr != nil {
				return fmt.Errorf("encoding private file path: %w", pathErr)
			}
			attributes, attributeErr := windows.GetFileAttributes(pathPtr)
			if attributeErr != nil {
				return fmt.Errorf("checking private file path attributes: %w", attributeErr)
			}
			if attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
				return fmt.Errorf("private file path contains a reparse point")
			}
			entryInfo, lstatErr := os.Lstat(current)
			if lstatErr != nil {
				return fmt.Errorf("checking private file path entry: %w", lstatErr)
			}
			if entryInfo.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("private file path contains a symlink")
			}
			info, statErr := os.Stat(current)
			if statErr != nil {
				return fmt.Errorf("checking private file directory: %w", statErr)
			}
			if !info.IsDir() {
				return fmt.Errorf("private file parent is not a directory")
			}
			sd, aclErr := windows.GetNamedSecurityInfo(
				current, windows.SE_FILE_OBJECT,
				windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION,
			)
			if aclErr != nil {
				return fmt.Errorf("checking directory access-control list: %w", aclErr)
			}
			if sd == nil {
				return fmt.Errorf(
					"directory %s has no security descriptor; refusing to create a private snapshot there",
					current,
				)
			}
			owner, _, ownerErr := sd.Owner()
			if ownerErr != nil || owner == nil || !trusted[owner.String()] {
				return fmt.Errorf("directory %s is not owned by the current user or a trusted system principal", current)
			}
			acl, _, aclErr := sd.DACL()
			if aclErr != nil {
				return fmt.Errorf("reading directory access-control list: %w", aclErr)
			}
			if acl == nil {
				return fmt.Errorf("directory %s has a null DACL; refusing to create a private snapshot there", current)
			}
			for i := uint32(0); i < uint32(acl.AceCount); i++ {
				var ace *windows.ACCESS_ALLOWED_ACE
				if err := windows.GetAce(acl, i, &ace); err != nil {
					return fmt.Errorf("reading directory ACL entry: %w", err)
				}
				if ace.Header.AceFlags&0x08 != 0 {
					continue
				} // inherit-only
				if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
					continue
				}
				if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
					return fmt.Errorf("directory %s has an unsupported ACL entry; refusing to assume it is safe", current)
				}
				if !hasUnsafeDirectoryAccess(uint32(ace.Mask)) {
					continue
				}
				sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
				if !trusted[sid.String()] {
					return fmt.Errorf(
						"directory %s grants other users write or delete access; "+
							"refusing to create a private snapshot there",
						current,
					)
				}
			}
			parent := filepath.Dir(current)
			if parent == current {
				break
			}
		}
	}
	return nil
}
