// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build !windows && !darwin

package osutil

import "os"

// MkdirPrivateTemp creates a temporary directory accessible only to its owner.
func MkdirPrivateTemp() (string, error) {
	return os.MkdirTemp("", "azd-snapshot-")
}
