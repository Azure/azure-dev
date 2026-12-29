// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Determines whether two paths name the same directory entry rather than distinct links to one file.

package localio

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// SameDirectoryEntry reports whether two spellings name one existing directory
// entry, such as case, Unicode, or NTFS 8.3 aliases of one filename. Unlike
// os.SameFile, distinct hard links to one file are different entries, and a
// symlink leaf is never equated with its target. Missing paths are not the same
// entry.
func SameDirectoryEntry(first, second string) (bool, error) {
	var leaves, parents [2]os.FileInfo
	for side, path := range [2]string{first, second} {
		leaf, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if leaf.Mode()&fs.ModeSymlink != 0 {
			return false, nil
		}
		parent, err := os.Stat(filepath.Dir(path))
		if err != nil {
			return false, err
		}
		leaves[side], parents[side] = leaf, parent
	}
	if !os.SameFile(leaves[0], leaves[1]) || !os.SameFile(parents[0], parents[1]) {
		return false, nil
	}
	if filepath.Base(first) == filepath.Base(second) {
		return true, nil
	}
	firstName, err := entryName(first, leaves[0])
	if err != nil {
		return false, err
	}
	secondName, err := entryName(second, leaves[1])
	if err != nil {
		return false, err
	}
	return firstName != "" && firstName == secondName, nil
}
