// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package osutil

import (
	"os"
	"path/filepath"
	"strings"
)

// unsafeDirectoryAccess contains Windows directory rights that allow an untrusted
// principal to add files, delete entries, or take ownership/change the DACL. The
// FILE_ADD_SUBDIRECTORY right (0x4) alone is excluded because it cannot replace an
// existing private entry.
const unsafeDirectoryAccess = uint32(
	0x00000002 | 0x00000040 | 0x00010000 | 0x00040000 | 0x00080000 | 0x40000000 | 0x10000000,
)

func hasUnsafeDirectoryAccess(mask uint32) bool {
	return mask&unsafeDirectoryAccess != 0
}

// CreateOwnerOnly creates a new, empty file at path that only the current user can access, and returns it opened for
// reading and writing. It fails if the file already exists.
//
// The restriction is applied atomically as part of creating the file, so the contents are never reachable through the
// permissions inherited from the parent directory, not even briefly. On Unix-like systems this is mode 0600. On Windows,
// where file modes have no effect, the file is created with a DACL that grants access to the current user only and does
// not inherit from the parent directory.
func CreateOwnerOnly(path string) (*os.File, error) {
	// Verify and create against the exact same normalized destination. In
	// particular, do not verify a cleaned parent and then create through the
	// caller-provided path containing dot-dot components.
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	return createOwnerOnly(filepath.Clean(absPath))
}

// CreateOwnerOnlyTempDir creates a private temporary directory outside the project workspace.
// The directory is protected at creation time so child-process output cannot be redirected
// by replacing a path component in a shared workspace. The caller must remove it when done.
func CreateOwnerOnlyTempDir(prefix string) (string, error) {
	return CreateOwnerOnlyTempDirIn("", prefix)
}

// CreateOwnerOnlyTempDirIn creates a private temporary directory under parent.
// An empty parent selects the platform's default temporary directory.
func CreateOwnerOnlyTempDirIn(parent, prefix string) (string, error) {
	if strings.ContainsAny(prefix, "/\\:") {
		return "", &os.PathError{Op: "mkdirtemp", Path: prefix, Err: os.ErrInvalid}
	}
	if parent == "" {
		return createOwnerOnlyTempDir(prefix)
	}
	return createOwnerOnlyTempDirIn(parent, prefix)
}
