// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build darwin

package osutil

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func createOwnerOnly(path string) (*os.File, error) {
	parent := filepath.Dir(path)
	// Create an empty staging directory first. It may briefly inherit ACLs, but
	// contains no file or secret data during that interval. Remove its ACLs and
	// restrict it before creating the file, so no inherited ACE can be attached
	// to a file while another process holds an open handle.
	stagingDir, err := os.MkdirTemp(parent, ".azd-private-")
	if err != nil {
		return nil, err
	}
	cleanupDir := func() { _ = os.RemoveAll(stagingDir) }
	if err := exec.Command("chmod", "-N", stagingDir).Run(); err != nil {
		cleanupDir()
		return nil, fmt.Errorf("removing inherited ACLs from private staging directory: %w", err)
	}
	if err := os.Chmod(stagingDir, 0o700); err != nil {
		cleanupDir()
		return nil, fmt.Errorf("restricting private staging directory: %w", err)
	}

	stagedPath := filepath.Join(stagingDir, "content")
	file, err := os.OpenFile(stagedPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, PermissionFileOwnerOnly)
	if err != nil {
		cleanupDir()
		return nil, err
	}

	// Hard-link publication is atomic and fails if path already exists. The
	// staging directory is under the destination parent, so both names share
	// a filesystem and the file's protected ACL is preserved.
	if err := os.Link(stagedPath, path); err != nil {
		_ = file.Close()
		cleanupDir()
		return nil, err
	}
	if err := os.Remove(stagedPath); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		cleanupDir()
		return nil, fmt.Errorf("publishing owner-only file: %w", err)
	}
	cleanupDir()
	return file, nil
}
