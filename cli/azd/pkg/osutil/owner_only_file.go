// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package osutil

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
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
	if strings.ContainsAny(prefix, "/\\:") {
		return "", &os.PathError{Op: "mkdirtemp", Path: prefix, Err: os.ErrInvalid}
	}
	return createOwnerOnlyTempDir(prefix)
}

// CreateOwnerOnlyTemp is like os.CreateTemp, but the file it creates is accessible only to the current user from the
// moment it exists. See CreateOwnerOnly. If dir is empty, the default directory for temporary files is used.
func CreateOwnerOnlyTemp(dir, pattern string) (*os.File, error) {
	if dir == "" {
		dir = os.TempDir()
	}
	// Match os.CreateTemp: the pattern is a filename, never a path. Reject
	// separators before splitting around the wildcard so callers cannot escape dir.
	if strings.ContainsAny(pattern, "/\\:") || pattern == "." || pattern == ".." {
		return nil, &os.PathError{Op: "createtemp", Path: filepath.Join(dir, pattern), Err: os.ErrInvalid}
	}

	prefix, suffix := pattern, ""
	if i := strings.LastIndex(pattern, "*"); i >= 0 {
		prefix, suffix = pattern[:i], pattern[i+1:]
	}

	const maxAttempts = 100
	for range maxAttempts {
		randomBytes := make([]byte, 8)
		if _, err := rand.Read(randomBytes); err != nil {
			return nil, err
		}

		f, err := createOwnerOnly(filepath.Join(dir, prefix+hex.EncodeToString(randomBytes)+suffix))
		if errors.Is(err, os.ErrExist) {
			continue
		}

		return f, err
	}

	return nil, &os.PathError{Op: "createtemp", Path: filepath.Join(dir, pattern), Err: os.ErrExist}
}

// OpenOwnerOnlyPathLock holds an existing owner-only file open while a child
// process accesses it. On Windows it prevents delete/rename sharing; on Unix,
// callers must first verify the parent directory with VerifyOwnerOnlyDirectory.
func OpenOwnerOnlyPathLock(path string) (*os.File, error) {
	return openOwnerOnlyPathLock(path)
}
