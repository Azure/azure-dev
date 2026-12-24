// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Resolves Windows path aliases to the long filename stored in the parent directory.

package localio

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// ExpandShortDestination resolves an existing destination's final NTFS 8.3
// name without following the final entry or changing the parent spelling.
// A missing destination retains its original spelling.
func ExpandShortDestination(path string) (string, error) {
	// Stat first so FindFirstFile cannot interpret a wildcard as a pattern.
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	name, err := entryName(path, info)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(name, filepath.Base(path)) {
		return path, nil
	}
	return filepath.Join(filepath.Dir(path), name), nil
}

// entryName returns the long name stored in the parent directory, which is
// the same for every case or 8.3 spelling of one entry and differs between
// hard links.
func entryName(path string, _ os.FileInfo) (string, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	var data windows.Win32finddata
	handle, err := windows.FindFirstFile(name, &data)
	if err != nil {
		return "", &os.PathError{Op: "FindFirstFile", Path: path, Err: err}
	}
	if err := windows.FindClose(handle); err != nil {
		return "", &os.PathError{Op: "FindClose", Path: path, Err: err}
	}
	return windows.UTF16ToString(data.FileName[:]), nil
}
