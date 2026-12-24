// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build !windows

// Looks up the stored directory entry name on non-Windows systems.

package localio

import (
	"os"
	"path/filepath"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// ExpandShortDestination leaves the destination unchanged on non-Windows systems.
func ExpandShortDestination(path string) (string, error) { return path, nil }

// entryName returns the name listed in the parent directory for path. A
// literal listing wins; otherwise the unique listed case or Unicode variant
// that is the same file. An ambiguous or absent listing returns "".
func entryName(path string, leaf os.FileInfo) (string, error) {
	parent, base := filepath.Dir(path), filepath.Base(path)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return "", err
	}
	fold := cases.Fold()
	key := norm.NFD.String(fold.String(norm.NFD.String(base)))
	found := ""
	for _, entry := range entries {
		name := entry.Name()
		if name == base {
			return name, nil
		}
		if norm.NFD.String(fold.String(norm.NFD.String(name))) != key {
			continue
		}
		info, err := os.Lstat(filepath.Join(parent, name))
		if err != nil || !os.SameFile(info, leaf) {
			continue
		}
		if found != "" {
			return "", nil
		}
		found = name
	}
	return found, nil
}
