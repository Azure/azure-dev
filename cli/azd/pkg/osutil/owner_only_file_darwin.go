// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build darwin

package osutil

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func createOwnerOnlyTempDir(prefix string) (string, error) {
	parent := "/private/tmp"
	if err := VerifyOwnerOnlyDirectory(parent); err != nil {
		return "", fmt.Errorf("temporary directory is not protected: %w", err)
	}
	dir, err := os.MkdirTemp(parent, prefix)
	if err != nil {
		return "", err
	}
	cleanup := func(cause error) (string, error) { return "", errors.Join(cause, os.RemoveAll(dir)) }
	if err := exec.Command("/bin/chmod", "-N", dir).Run(); err != nil {
		return cleanup(fmt.Errorf("removing inherited ACLs from private temporary directory: %w", err))
	}
	if err := os.Chmod(dir, PermissionDirectoryOwnerOnly); err != nil {
		return cleanup(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return cleanup(err)
	}
	if len(entries) != 0 {
		return cleanup(fmt.Errorf("private temporary directory was modified during ACL hardening"))
	}
	info, err := os.Stat(dir)
	if err != nil {
		return cleanup(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm() != PermissionDirectoryOwnerOnly {
		return cleanup(fmt.Errorf("temporary directory does not have verified owner-only permissions"))
	}
	return dir, nil
}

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
	if err := exec.Command("/bin/chmod", "-N", stagingDir).Run(); err != nil {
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

	info, err := file.Stat()
	if err != nil {
		closeErr := file.Close()
		removeErr := os.Remove(stagedPath)
		cleanupDir()
		return nil, errors.Join(fmt.Errorf("verifying owner-only file permissions: %w", err), closeErr, removeErr)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0o077 != 0 {
		closeErr := file.Close()
		removeErr := os.Remove(stagedPath)
		cleanupDir()
		return nil, errors.Join(
			fmt.Errorf("filesystem does not enforce owner-only file permissions: mode %04o", info.Mode().Perm()),
			closeErr,
			removeErr,
		)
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
	// The original descriptor still refers to the unlinked staging name. Return
	// a close-on-exec duplicate whose Name is the published path so callers that
	// remove or reopen File.Name() operate on the actual file.
	fd, err := unix.FcntlInt(file.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		cleanupDir()
		return nil, fmt.Errorf("duplicating published owner-only file handle: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = unix.Close(fd)
		_ = os.Remove(path)
		cleanupDir()
		return nil, err
	}
	cleanupDir()
	return os.NewFile(uintptr(fd), path), nil
}

// VerifyOwnerOnlyDirectory rejects writable directories and directories with
// inherited ACL entries that could permit another user to replace private files.
func VerifyOwnerOnlyDirectory(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolving private file directory: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return fmt.Errorf("resolving private file directory symlinks: %w", err)
	}
	for _, start := range []string{filepath.Clean(absolute), filepath.Clean(resolved)} {
		for current := start; ; current = filepath.Dir(current) {
			info, statErr := os.Stat(current)
			if statErr != nil {
				return fmt.Errorf("checking private file directory: %w", statErr)
			}
			if !info.IsDir() {
				return fmt.Errorf("private file parent is not a directory")
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || (stat.Uid != uint32(os.Geteuid()) && stat.Uid != 0) {
				return fmt.Errorf(
					"directory %s is not owned by the current user or root; refusing to create a private snapshot there",
					current,
				)
			}
			if info.Mode().Perm()&0o022 != 0 && !(info.Mode()&os.ModeSticky != 0 && stat.Uid == 0) {
				return fmt.Errorf("directory %s is writable by other users; refusing to create a private snapshot there", current)
			}
			output, lsErr := exec.Command("/bin/ls", "-lde", current).CombinedOutput()
			if lsErr != nil {
				return fmt.Errorf("checking directory ACLs: %w", lsErr)
			}
			for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n")[1:] {
				if strings.Contains(line, " allow ") {
					return fmt.Errorf(
						"directory %s has an access-granting ACL entry; refusing to create a private snapshot there",
						current,
					)
				}
			}
			parent := filepath.Dir(current)
			if parent == current {
				break
			}
		}
	}
	return nil
}

func openOwnerOnlyPathLock(path string) (*os.File, error) { return os.Open(path) }
