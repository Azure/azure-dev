// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package osutil

import (
	"os"
	"strings"
)

// CreateOwnerOnly creates a new, empty file at path that only the current user can access, and returns it opened for
// reading and writing. It fails if the file already exists.
//
// The restriction is applied atomically as part of creating the file, so the contents are never reachable through the
// permissions inherited from the parent directory, not even briefly. On Unix-like systems this is mode 0600. On Windows,
// where file modes have no effect, the file is created with a DACL that grants access to the current user only and does
// not inherit from the parent directory.
func CreateOwnerOnly(path string) (*os.File, error) {
	return createOwnerOnly(path)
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
