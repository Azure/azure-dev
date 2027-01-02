// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build !windows && !darwin

package osutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// MkdirPrivateTemp creates a temporary directory accessible only to its owner.
func MkdirPrivateTemp() (string, error) {
	parent, err := trustedSnapshotTempParent(os.TempDir())
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(parent, "azd-snapshot-")
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err == nil {
		owner, ok := info.Sys().(*syscall.Stat_t)
		if !info.IsDir() || !ok || owner.Uid != snapshotEffectiveUID() || info.Mode().Perm()&0o077 != 0 {
			err = errors.New("snapshot staging requires an owner-only temporary directory")
		}
	}
	if err != nil {
		if removeErr := os.Remove(dir); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("removing unverified temporary directory: %w", removeErr))
		}
		return "", err
	}
	return dir, nil
}

func trustedSnapshotTempParent(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}

	// Check from the root down so each component is inspected only after
	// verifying the directory that controls its name.
	current := string(filepath.Separator)
	uid := snapshotEffectiveUID()
	if err := checkSnapshotTempComponent(current, uid); err != nil {
		return "", err
	}
	for name := range strings.SplitSeq(strings.TrimPrefix(resolved, current), current) {
		if name == "" {
			continue
		}
		current = filepath.Join(current, name)
		if err := checkSnapshotTempComponent(current, uid); err != nil {
			return "", err
		}
	}
	return resolved, nil
}

func snapshotEffectiveUID() uint32 {
	// Compare the kernel's UID in the same representation as syscall.Stat_t.Uid.
	//nolint:gosec // G115: Geteuid returns the kernel's unsigned 32-bit UID as int.
	return uint32(os.Geteuid())
}

func checkSnapshotTempComponent(path string, uid uint32) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !snapshotTempComponentTrusted(info.Mode(), stat.Uid, uid) {
		return errors.New("snapshot staging requires trusted temporary directory ancestry")
	}
	return nil
}

func snapshotTempComponentTrusted(mode os.FileMode, owner, uid uint32) bool {
	if !mode.IsDir() || (owner != 0 && owner != uid) {
		return false
	}
	// A sticky directory such as /tmp protects entries owned by root or this
	// user from deletion by unrelated users. The next component's owner is
	// checked by the caller.
	return mode.Perm()&0o022 == 0 || mode&os.ModeSticky != 0
}
