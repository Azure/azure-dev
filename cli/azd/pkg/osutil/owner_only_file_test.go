// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package osutil

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func resolvedOwnerOnlyTestTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(resolved, 0o700))
	}
	return resolved
}

func TestCreateOwnerOnly(t *testing.T) {
	path := filepath.Join(resolvedOwnerOnlyTestTempDir(t), "private.txt")

	f, err := CreateOwnerOnly(path)
	require.NoError(t, err)
	_, err = f.WriteString("secret")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "secret", string(data))

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, PermissionFileOwnerOnly, info.Mode().Perm())
	}

	// An existing file is never reused or reopened.
	_, err = CreateOwnerOnly(path)
	require.ErrorIs(t, err, os.ErrExist)
}

func TestCreateOwnerOnlyNormalizesPathBeforeVerificationAndCreation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink dot-dot resolution is Unix-specific")
	}
	root := resolvedOwnerOnlyTestTempDir(t)
	actualParent := filepath.Join(root, "actual")
	require.NoError(t, os.Mkdir(actualParent, 0o700))
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(filepath.Join(actualParent, "nested"), link))
	// With the original uncleaned path, POSIX resolution of link/.. lands in
	// actualParent. The normalized path lands in root and must be used for both
	// verification and creation.
	path := link + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "private.txt"
	f, err := CreateOwnerOnly(path)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	_, err = os.Stat(filepath.Join(root, "private.txt"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(actualParent, "private.txt"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestVerifyOwnerOnlyDirectoryRejectsSharedWritableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses ACL-based directory verification")
	}
	dir := resolvedOwnerOnlyTestTempDir(t)
	require.NoError(t, os.Chmod(dir, 0o777))
	require.Error(t, VerifyOwnerOnlyDirectory(dir))
}

func TestVerifyOwnerOnlyDirectoryAcceptsCurrentUserStickyWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows directory protection is ACL-based")
	}
	dir := filepath.Join(resolvedOwnerOnlyTestTempDir(t), "sticky")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.Chmod(dir, os.ModeSticky|0o770))
	require.NoError(t, VerifyOwnerOnlyDirectory(dir))
}

func TestVerifyOwnerOnlyDirectoryAcceptsPrivateDirectory(t *testing.T) {
	dir := resolvedOwnerOnlyTestTempDir(t)
	require.NoError(t, VerifyOwnerOnlyDirectory(dir))
}

func TestVerifyOwnerOnlyDirectoryChecksAncestors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses ACL-based directory verification")
	}
	base := resolvedOwnerOnlyTestTempDir(t)
	shared := filepath.Join(base, "shared")
	require.NoError(t, os.Mkdir(shared, 0o700))
	require.NoError(t, os.Chmod(shared, 0o777))
	private := filepath.Join(shared, "private")
	require.NoError(t, os.Mkdir(private, 0o700))
	require.Error(t, VerifyOwnerOnlyDirectory(private), "an unsafe ancestor can replace the entire private directory")
}

func TestVerifyOwnerOnlyDirectoryChecksSymlinkParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses a separate ACL-based directory check")
	}
	base := resolvedOwnerOnlyTestTempDir(t)
	target := filepath.Join(base, "private-target")
	require.NoError(t, os.Mkdir(target, 0o700))
	shared := filepath.Join(base, "shared")
	require.NoError(t, os.Mkdir(shared, 0o700))
	require.NoError(t, os.Chmod(shared, 0o777))
	link := filepath.Join(shared, "project-link")
	require.NoError(t, os.Symlink(target, link))
	require.Error(t, VerifyOwnerOnlyDirectory(link), "the writable lexical parent must also be checked")
}

func TestCreateOwnerOnlyTempDir(t *testing.T) {
	dir, err := CreateOwnerOnlyTempDir("azd-private-test-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
	if runtime.GOOS != "windows" {
		require.Equal(t, PermissionDirectoryOwnerOnly, info.Mode().Perm())
	}
}

func TestCreateOwnerOnlyTempDirRejectsPathPrefix(t *testing.T) {
	for _, prefix := range []string{"../escape-", `..\escape-`, "C:stream-"} {
		t.Run(prefix, func(t *testing.T) {
			dir, err := CreateOwnerOnlyTempDir(prefix)
			require.ErrorIs(t, err, os.ErrInvalid)
			require.Empty(t, dir)
		})
	}
}

func TestCreateOwnerOnlyTempDirIn(t *testing.T) {
	parent := resolvedOwnerOnlyTestTempDir(t)
	dir, err := CreateOwnerOnlyTempDirIn(parent, "azd-private-in-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	parentInfo, err := os.Stat(parent)
	require.NoError(t, err)
	actualParentInfo, err := os.Stat(filepath.Dir(dir))
	require.NoError(t, err)
	require.True(t, os.SameFile(parentInfo, actualParentInfo))
	require.True(t, filepath.IsAbs(dir))
}

func TestCreateOwnerOnlyTempDirResolvesRelativeTMPDIR(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("relative TMPDIR behavior is specific to Linux")
	}
	root := resolvedOwnerOnlyTestTempDir(t)
	relativeTemp := filepath.Join(root, "relative-tmp")
	require.NoError(t, os.Mkdir(relativeTemp, 0o700))
	t.Chdir(root)
	t.Setenv("TMPDIR", "relative-tmp")
	dir, err := CreateOwnerOnlyTempDir("azd-relative-tmp-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	require.True(t, filepath.IsAbs(dir), dir)
	require.Equal(t, "/tmp", filepath.Dir(dir))
}

func TestCreateOwnerOnlyTempDirFallsBackFromSharedTMPDIR(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux temporary-directory fallback")
	}
	shared := filepath.Join(resolvedOwnerOnlyTestTempDir(t), "shared")
	require.NoError(t, os.Mkdir(shared, 0o700))
	require.NoError(t, os.Chmod(shared, 0o775))
	t.Setenv("TMPDIR", shared)
	dir, err := CreateOwnerOnlyTempDir("azd-fallback-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	require.NotEqual(t, shared, filepath.Dir(dir))
	require.Equal(t, "/tmp", filepath.Dir(dir))
}

func TestHasUnsafeDirectoryAccess(t *testing.T) {
	tests := []struct {
		name string
		mask uint32
		want bool
	}{
		{name: "read only", mask: 0x00000001},
		{name: "create subdirectory only", mask: 0x00000004},
		{name: "add file", mask: 0x00000002, want: true},
		{name: "delete child", mask: 0x00000040, want: true},
		{name: "delete", mask: 0x00010000, want: true},
		{name: "generic write", mask: 0x40000000, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, hasUnsafeDirectoryAccess(tt.mask))
		})
	}
}
