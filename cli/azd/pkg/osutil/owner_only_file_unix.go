// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build !windows && !darwin

package osutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

func createOwnerOnlyTempDir(prefix string) (string, error) {
	// Do not honor TMPDIR here: it can point into a project workspace, leaving
	// sensitive staged inputs behind if the process is interrupted.
	return createOwnerOnlyTempDirIn("/tmp", prefix)
}

func createOwnerOnlyTempDirIn(parent, prefix string) (string, error) {
	if runtime.GOOS != "linux" {
		return "", fmt.Errorf("private temporary directories are not supported on %s", runtime.GOOS)
	}
	absParent, err := filepath.Abs(parent)
	if err != nil {
		return "", fmt.Errorf("resolving temporary directory path: %w", err)
	}
	if err := VerifyOwnerOnlyDirectory(absParent); err != nil {
		return "", fmt.Errorf("temporary directory is not protected: %w", err)
	}
	parent, err = filepath.EvalSymlinks(absParent)
	if err != nil {
		return "", fmt.Errorf("resolving temporary directory: %w", err)
	}
	originalInfo, err := os.Stat(absParent)
	if err != nil {
		return "", fmt.Errorf("checking temporary directory identity: %w", err)
	}
	resolvedInfo, err := os.Stat(parent)
	if err != nil || !os.SameFile(originalInfo, resolvedInfo) {
		return "", fmt.Errorf("temporary directory changed while it was being verified")
	}
	dir, err := os.MkdirTemp(parent, prefix)
	if err != nil {
		return "", err
	}
	cleanup := func(cause error) (string, error) { return "", errors.Join(cause, os.RemoveAll(dir)) }
	if err := os.Chmod(dir, PermissionDirectoryOwnerOnly); err != nil {
		return cleanup(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return cleanup(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	//nolint:gosec // Unix effective UIDs are non-negative kernel identifiers.
	if !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm() != PermissionDirectoryOwnerOnly {
		return cleanup(fmt.Errorf("temporary directory does not have verified owner-only permissions"))
	}
	return dir, nil
}

func createOwnerOnly(path string) (*os.File, error) {
	if err := VerifyOwnerOnlyDirectory(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("owner-only file parent is not protected: %w", err)
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, PermissionFileOwnerOnly)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		closeErr := file.Close()
		removeErr := os.Remove(path)
		return nil, errors.Join(fmt.Errorf("verifying owner-only file permissions: %w", err), closeErr, removeErr)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	//nolint:gosec // Unix effective UIDs are non-negative kernel identifiers.
	if !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0o077 != 0 {
		closeErr := file.Close()
		removeErr := os.Remove(path)
		return nil, errors.Join(
			fmt.Errorf("filesystem does not enforce owner-only file permissions: mode %04o", info.Mode().Perm()),
			closeErr,
			removeErr,
		)
	}
	return file, nil
}

// VerifyOwnerOnlyDirectory rejects directories where another user could replace
// a private file by modifying its parent entry. A root-owned sticky directory is
// safe for per-user files because the sticky bit restricts unlink/rename.
func VerifyOwnerOnlyDirectory(path string) error {
	// The mode-bit/ACL equivalence used below is guaranteed for Linux POSIX ACLs.
	// Other Unix targets have materially different ACL models; fail closed rather
	// than treating their mode bits as proof that named ACEs cannot read/replace files.
	if runtime.GOOS != "linux" {
		return fmt.Errorf(
			"private Bicep snapshots are not supported on %s because its directory ACL model is not verified",
			runtime.GOOS,
		)
	}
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
			entryInfo, lstatErr := os.Lstat(current)
			if lstatErr != nil {
				return fmt.Errorf("checking private file path entry: %w", lstatErr)
			}
			if entryInfo.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("private file path contains a symlink component")
			}
			info, statErr := os.Stat(current)
			if statErr != nil {
				return fmt.Errorf("checking private file directory: %w", statErr)
			}
			if !info.IsDir() {
				return fmt.Errorf("private file parent is not a directory")
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			//nolint:gosec // Unix effective UIDs are non-negative kernel identifiers.
			if !ok || (stat.Uid != uint32(os.Geteuid()) && stat.Uid != 0) {
				return fmt.Errorf(
					"directory %s is not owned by the current user or root; refusing to create a private snapshot there",
					current,
				)
			}
			if info.Mode().Perm()&0o022 != 0 &&
				(info.Mode()&os.ModeSticky == 0 || (stat.Uid != 0 && stat.Uid != uint32(os.Geteuid()))) {
				return fmt.Errorf(
					"directory %s is writable by other users; refusing to create a private snapshot there",
					current,
				)
			}
			parent := filepath.Dir(current)
			if parent == current {
				break
			}
		}
	}
	return nil
}
