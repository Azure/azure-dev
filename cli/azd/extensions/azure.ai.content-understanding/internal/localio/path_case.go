// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Determines whether a directory or its nearest existing ancestor distinguishes case and Unicode filename variants.

package localio

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// NameSemantics records which filename differences are known to be significant.
// The zero value means unknown or insensitive, so callers assume a possible alias.
type NameSemantics struct {
	CaseDistinct          bool
	NormalizationDistinct bool
}

// DirectoryNameSemantics reads the capabilities of a directory or its nearest
// existing ancestor without creating a probe. Missing directories are assumed
// to inherit the ancestor's rules. Unsafe or inaccessible paths are unknown.
func DirectoryNameSemantics(path string) NameSemantics {
	for {
		info, err := os.Lstat(path)
		if err == nil {
			if info.IsDir() {
				return directoryNameSemantics(path)
			}
			return NameSemantics{}
		}
		parent := filepath.Dir(path)
		if parent == path || !errors.Is(err, fs.ErrNotExist) {
			return NameSemantics{}
		}
		path = parent
	}
}
