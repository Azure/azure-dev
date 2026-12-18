// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Uses Linux filesystem types and directory flags to determine which filename variants are distinct.

package localio

import "golang.org/x/sys/unix"

func directoryNameSemantics(path string) NameSemantics {
	var stat unix.Statfs_t
	if unix.Statfs(path, &stat) != nil {
		return NameSemantics{}
	}
	switch uint32(stat.Type) { //nolint:gosec // Filesystem magic numbers are 32-bit bit patterns.
	case unix.EXT4_SUPER_MAGIC, unix.F2FS_SUPER_MAGIC:
		dir, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return NameSemantics{}
		}
		defer unix.Close(dir)
		const caseFoldFlag = 0x40000000 // FS_CASEFOLD_FL in linux/fs.h.
		flags, err := unix.IoctlGetInt(dir, unix.FS_IOC_GETFLAGS)
		distinct := err == nil && flags&caseFoldFlag == 0
		return NameSemantics{CaseDistinct: distinct, NormalizationDistinct: distinct}
	case unix.TMPFS_MAGIC, unix.BTRFS_SUPER_MAGIC:
		return NameSemantics{CaseDistinct: true, NormalizationDistinct: true}
	case unix.XFS_SUPER_MAGIC:
		// XFS can use ASCII case-insensitive lookup, but does not normalize Unicode.
		return NameSemantics{NormalizationDistinct: true}
	default:
		return NameSemantics{}
	}
}
