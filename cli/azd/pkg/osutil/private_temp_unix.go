// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build !windows && !darwin

package osutil

import (
	"errors"
	"fmt"
	"os"
)

// MkdirPrivateTemp creates a temporary directory accessible only to its owner.
func MkdirPrivateTemp() (string, error) {
	dir, err := os.MkdirTemp("", "azd-snapshot-")
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err == nil && (!info.IsDir() || info.Mode().Perm()&0o077 != 0) {
		err = errors.New("snapshot staging requires an owner-only temporary directory")
	}
	if err != nil {
		if removeErr := os.Remove(dir); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("removing unverified temporary directory: %w", removeErr))
		}
		return "", err
	}
	return dir, nil
}
