// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build darwin

package osutil

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func createOwnerOnlyTempDir(prefix string) (string, error) {
	return createOwnerOnlyTempDirIn("/private/tmp", prefix)
}

func createOwnerOnlyTempDirIn(parent, prefix string) (string, error) {
	absolute, err := filepath.Abs(parent)
	if err != nil {
		return "", fmt.Errorf("resolving temporary directory path: %w", err)
	}
	if err := VerifyOwnerOnlyDirectory(absolute); err != nil {
		return "", fmt.Errorf("temporary directory is not protected: %w", err)
	}
	parent, err = filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", fmt.Errorf("resolving temporary directory: %w", err)
	}
	originalInfo, err := os.Stat(absolute)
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
	aclOutput, aclErr := exec.Command("/bin/ls", "-lde", dir).CombinedOutput()
	if aclErr != nil {
		return cleanup(fmt.Errorf("verifying private temporary directory ACLs: %w", aclErr))
	}
	if len(strings.Split(strings.TrimSpace(string(aclOutput)), "\n")) != 1 {
		return cleanup(fmt.Errorf("private temporary directory retained inherited ACL entries"))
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
	if err := VerifyOwnerOnlyDirectory(parent); err != nil {
		return nil, fmt.Errorf("owner-only file parent is not protected: %w", err)
	}

	// Keep the staging directory empty until inherited ACLs have been removed.
	// The parent is verified against write/delete grants, so another user cannot
	// replace this directory while it is being hardened.
	stagingDir, err := os.MkdirTemp(parent, ".azd-private-")
	if err != nil {
		return nil, err
	}
	cleanupDir := func() { _ = os.RemoveAll(stagingDir) }
	if err := exec.Command("/bin/chmod", "-N", stagingDir).Run(); err != nil {
		cleanupDir()
		return nil, fmt.Errorf("removing inherited ACLs from private staging directory: %w", err)
	}
	if err := os.Chmod(stagingDir, PermissionDirectoryOwnerOnly); err != nil {
		cleanupDir()
		return nil, fmt.Errorf("restricting private staging directory: %w", err)
	}

	stagedPath := filepath.Join(stagingDir, "content")
	file, err := os.OpenFile(stagedPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, PermissionFileOwnerOnly)
	if err != nil {
		cleanupDir()
		return nil, err
	}
	cleanupFile := func(cause error) error {
		return errors.Join(cause, file.Close(), os.Remove(stagedPath), os.RemoveAll(stagingDir))
	}
	if err := exec.Command("/bin/chmod", "-N", stagedPath).Run(); err != nil {
		return nil, cleanupFile(fmt.Errorf("removing inherited ACLs from private file: %w", err))
	}
	info, err := file.Stat()
	if err != nil {
		return nil, cleanupFile(fmt.Errorf("verifying owner-only file permissions: %w", err))
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0o077 != 0 {
		return nil, cleanupFile(fmt.Errorf("filesystem does not enforce owner-only file permissions"))
	}
	output, err := exec.Command("/bin/ls", "-le", stagedPath).CombinedOutput()
	if err != nil {
		return nil, cleanupFile(fmt.Errorf("verifying owner-only file ACLs: %w", err))
	}
	if lines := strings.Split(strings.TrimSpace(string(output)), "\n"); len(lines) != 1 {
		return nil, cleanupFile(fmt.Errorf("private file retained inherited ACL entries"))
	}

	// Hard-link publication is atomic and fails if the destination already exists.
	if err := os.Link(stagedPath, path); err != nil {
		return nil, cleanupFile(err)
	}
	if err := os.Remove(stagedPath); err != nil {
		_ = os.Remove(path)
		return nil, cleanupFile(fmt.Errorf("publishing owner-only file: %w", err))
	}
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

// VerifyOwnerOnlyDirectory rejects writable directories and ACL entries that
// could let another user modify or replace private files.
func VerifyOwnerOnlyDirectory(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolving private file directory: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return fmt.Errorf("resolving private file directory symlinks: %w", err)
	}
	currentUser, userErr := user.Current()
	if userErr != nil {
		return fmt.Errorf("resolving current user for directory ACL verification: %w", userErr)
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
			if !ok || (stat.Uid != uint32(os.Geteuid()) && stat.Uid != 0) {
				return fmt.Errorf(
					"directory %s is not owned by the current user or root; refusing to create a private snapshot there",
					current,
				)
			}
			if info.Mode().Perm()&0o022 != 0 && !(info.Mode()&os.ModeSticky != 0 && (stat.Uid == 0 || stat.Uid == uint32(os.Geteuid()))) {
				return fmt.Errorf(
					"directory %s is writable by other users; refusing to create a private snapshot there",
					current,
				)
			}
			output, lsErr := exec.Command("/bin/ls", "-lde", current).CombinedOutput()
			if lsErr != nil {
				return fmt.Errorf("checking directory ACLs: %w", lsErr)
			}
			for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n")[1:] {
				if macOSACLAllowsDirectoryMutation(line, currentUser.Username, currentUser.Uid) {
					return fmt.Errorf(
						"directory %s grants another user write or delete access; "+
							"refusing to create a private snapshot there",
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

func macOSACLAllowsDirectoryMutation(line, username, uid string) bool {
	lower := strings.ToLower(line)
	// ls -le prefixes each ACE with an index (for example, "0: user:alice").
	// Remove only that display prefix, then exempt exact current-user principals.
	if _, remainder, hasIndex := strings.Cut(lower, ": "); hasIndex {
		lower = remainder
	}
	principal, permissions, ok := strings.Cut(lower, " allow ")
	if !ok {
		return false
	}
	if principal == "user:"+strings.ToLower(username) || principal == "user:"+uid {
		return false
	}
	for _, permission := range strings.Split(permissions, ",") {
		switch strings.TrimSpace(permission) {
		case "write", "append", "delete", "add_file", "add_subdirectory", "delete_child",
			"writesecurity", "chown":
			return true
		}
	}
	return false
}
