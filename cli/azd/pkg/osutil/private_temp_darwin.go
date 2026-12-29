// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore getconf

package osutil

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// MkdirPrivateTemp uses the OS-managed per-user directory, not TMPDIR.
// Require an already-private parent instead of removing inherited grants after creation.
func MkdirPrivateTemp() (string, error) {
	out, err := exec.Command("/usr/bin/getconf", "DARWIN_USER_TEMP_DIR").Output()
	if err != nil {
		return "", fmt.Errorf("locating the macOS user temporary directory: %w", err)
	}
	return mkdirPrivateTempUnder(string(bytes.TrimSpace(out)))
}

func mkdirPrivateTempUnder(parent string) (string, error) {
	if !filepath.IsAbs(parent) {
		return "", errors.New("macOS user temporary directory path is not absolute")
	}
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	if err := requirePrivateDarwinTempDir(parent); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(parent, "azd-snapshot-")
	if err != nil {
		return "", err
	}
	// Validate the actual staging directory before any inputs are written.
	if err := requirePrivateDarwinTempDir(dir); err != nil {
		if removeErr := os.Remove(dir); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
		return "", err
	}
	return dir, nil
}

func requirePrivateDarwinTempDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	//nolint:gosec // G115: Geteuid returns the kernel's unsigned 32-bit UID as int.
	if !info.IsDir() || !ok || owner.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0o077 != 0 {
		return errors.New("macOS snapshot staging requires an owner-only directory")
	}
	// macOS ls -e displays each ACL entry on a separate line. Checking just
	// mode bits or the trailing '+' is insufficient if extended attributes exist.
	cmd := exec.Command("/bin/ls", "-b", "-d", "-l", "-e", path)
	cmd.Env = []string{"LC_ALL=C"}
	acl, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("checking macOS temporary directory access: %w", err)
	}
	if bytes.Count(acl, []byte("\n")) != 1 {
		return errors.New("macOS snapshot staging does not allow a temporary directory ACL")
	}
	return nil
}
