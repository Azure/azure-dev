// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build darwin

package osutil

import (
	"fmt"
	"os"
	"os/exec"
)

func createOwnerOnly(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, PermissionFileOwnerOnly)
	if err != nil {
		return nil, err
	}

	// macOS inherits directory ACL entries independently of POSIX mode bits.
	// Remove the inherited ACL before returning the file to its caller to write
	// sensitive contents.
	if err := exec.Command("chmod", "-N", path).Run(); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("removing inherited ACLs from owner-only file: %w", err)
	}

	return file, nil
}
