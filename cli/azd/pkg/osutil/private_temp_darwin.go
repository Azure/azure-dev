// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package osutil

import (
	"fmt"
	"os"
	"os/exec"
)

// MkdirPrivateTemp clears any inherited access before the directory contains data.
func MkdirPrivateTemp() (string, error) {
	dir, err := os.MkdirTemp("", "azd-snapshot-")
	if err != nil {
		return "", err
	}
	if err := exec.Command("/bin/chmod", "-N", dir).Run(); err != nil {
		_ = os.Remove(dir)
		return "", fmt.Errorf("clearing inherited access on private temporary directory: %w", err)
	}
	return dir, nil
}
