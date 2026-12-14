// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package osutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestMkdirPrivateTempWindows(t *testing.T) {
	t.Parallel()
	dir, err := MkdirPrivateTemp()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)

	info := windows.SECURITY_INFORMATION(windows.OWNER_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION)
	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, info)
	require.NoError(t, err)
	owner, _, err := sd.Owner()
	require.NoError(t, err)
	require.True(t, owner.Equals(user.User.Sid))
	control, _, err := sd.Control()
	require.NoError(t, err)
	require.NotZero(t, control&windows.SE_DACL_PROTECTED)
	dacl, _, err := sd.DACL()
	require.NoError(t, err)
	require.EqualValues(t, 1, dacl.AceCount)

	file := filepath.Join(dir, "output.json")
	require.NoError(t, os.WriteFile(file, []byte("synthetic snapshot output"), 0o600))
	sd, err = windows.GetNamedSecurityInfo(file, windows.SE_FILE_OBJECT, info)
	require.NoError(t, err)
	dacl, _, err = sd.DACL()
	require.NoError(t, err)
	require.EqualValues(t, 1, dacl.AceCount)
	require.Contains(t, sd.String(), user.User.Sid.String())
}
