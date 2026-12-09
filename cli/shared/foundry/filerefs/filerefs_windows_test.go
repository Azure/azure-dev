// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build windows

package filerefs

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestWindows_RootPrefixMixedShortAndLongPaths(t *testing.T) {
	prefix := windowsRootPrefix{
		volume: "C:",
		longParts: []string{
			"Users", "runneradmin", "AppData", "Local", "Temp",
			"TestConfinement_SymlinkedProjectRootAndSymlinkRules1102924129",
			"001", "real-project",
		},
		shortParts: []string{
			"Users", "RUNNER~1", "AppData", "Local", "Temp",
			"TESTCO~1",
			"001", "REAL-P~1",
		},
	}

	allowed := []struct {
		name    string
		path    string
		wantRel string
	}{
		{
			name: "mixed 8.3 user dir and long leaf segments (GitHub Actions runner shape)",
			path: `C:\Users\RUNNER~1\AppData\Local\Temp\` +
				`TestConfinement_SymlinkedProjectRootAndSymlinkRules1102924129\001\real-project\agents\real.yaml`,
			wantRel: `agents\real.yaml`,
		},
		{
			name:    "all short segments with lowercase drive",
			path:    `c:\users\runner~1\appdata\local\temp\testco~1\001\real-p~1\agents\real.yaml`,
			wantRel: `agents\real.yaml`,
		},
		{
			name: "all long segments",
			path: `C:\Users\runneradmin\AppData\Local\Temp\` +
				`TestConfinement_SymlinkedProjectRootAndSymlinkRules1102924129\001\real-project\a.yaml`,
			wantRel: `a.yaml`,
		},
	}

	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			rel, ok := prefix.match(filepath.Clean(tc.path))
			require.True(t, ok)
			assert.Equal(t, tc.wantRel, rel)
		})
	}

	rejected := []struct {
		name string
		path string
	}{
		{
			name: "root directory itself",
			path: `C:\Users\RUNNER~1\AppData\Local\Temp\` +
				`TestConfinement_SymlinkedProjectRootAndSymlinkRules1102924129\001\real-project`,
		},
		{
			name: "sibling prefix trap on long leaf",
			path: `C:\Users\RUNNER~1\AppData\Local\Temp\` +
				`TestConfinement_SymlinkedProjectRootAndSymlinkRules1102924129\001\real-project-evil\a.yaml`,
		},
		{
			name: "sibling prefix trap on short leaf",
			path: `C:\Users\RUNNER~1\AppData\Local\Temp\TESTCO~1\001\REAL-P~1-evil\a.yaml`,
		},
		{
			name: "cleaned traversal into sibling directory",
			path: `C:\Users\RUNNER~1\AppData\Local\Temp\TESTCO~1\001\real-project\..\outside\a.yaml`,
		},
		{
			name: "different drive volume",
			path: `D:\Users\RUNNER~1\AppData\Local\Temp\TESTCO~1\001\REAL-P~1\a.yaml`,
		},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := prefix.match(filepath.Clean(tc.path))
			assert.False(t, ok)
		})
	}

	// Verify drive-root and UNC-root prefix matching.
	drivePrefix := windowsRootPrefix{volume: "C:"}
	rel, ok := drivePrefix.match(`C:\agents\a.yaml`)
	require.True(t, ok)
	assert.Equal(t, `agents\a.yaml`, rel)
	_, ok = drivePrefix.match(`C:\`)
	assert.False(t, ok)

	uncPrefix := windowsRootPrefix{
		volume:     `\\server\share`,
		longParts:  []string{"my-project"},
		shortParts: []string{"MY-PRO~1"},
	}
	rel, ok = uncPrefix.match(`\\SERVER\SHARE\my-pro~1\agents\a.yaml`)
	require.True(t, ok)
	assert.Equal(t, `agents\a.yaml`, rel)
}

func TestWindows_Short83PathEndToEnd(t *testing.T) {
	base := t.TempDir()
	longProject := filepath.Join(base, "long-project-directory-name")
	siblingProject := filepath.Join(base, "long-project-directory-name-outside")
	writeTextFixture(t, longProject, "agents/a.yaml", "name: short-ok\n")
	writeTextFixture(t, siblingProject, "secret.yaml", "name: secret\n")

	longCanon, err := queryWindowsPath(longProject, windows.GetLongPathName)
	require.NoError(t, err)
	shortCanon, err := queryWindowsPath(longCanon, windows.GetShortPathName)
	require.NoError(t, err)

	// Always verify Open with the canonical long path and with any short alias returned by Windows.
	rootFromLong, err := Open(longCanon)
	require.NoError(t, err)
	defer rootFromLong.Close()

	_, relPath, err := rootFromLong.ReadFile(filepath.Join(shortCanon, "agents", "a.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "agents/a.yaml", relPath)

	rootFromShort, err := Open(shortCanon)
	require.NoError(t, err)
	defer rootFromShort.Close()

	_, relPath, err = rootFromShort.ReadFile(filepath.Join(longCanon, "agents", "a.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "agents/a.yaml", relPath)

	got, err := rootFromShort.Resolve(map[string]any{
		"$ref": filepath.Join(longCanon, "agents", "a.yaml"),
	})
	require.NoError(t, err)
	assert.Equal(t, "short-ok", got["name"])

	// A sibling directory with a matching prefix must still be rejected in both long and short forms.
	siblingShort, err := queryWindowsPath(siblingProject, windows.GetShortPathName)
	require.NoError(t, err)
	for _, outside := range []string{
		filepath.Join(siblingProject, "secret.yaml"),
		filepath.Join(siblingShort, "secret.yaml"),
	} {
		_, _, err = rootFromShort.ReadFile(outside)
		requireInvalidFileRef(t, err, "project root")
		assert.NotContains(t, err.Error(), base)
	}

	// If this volume generates 8.3 short names, also verify a mixed path (short parent + long leaf).
	if !strings.EqualFold(shortCanon, longCanon) {
		shortParent := filepath.Dir(shortCanon)
		mixedPath := filepath.Join(shortParent, filepath.Base(longCanon), "agents", "a.yaml")
		_, relPath, err = rootFromLong.ReadFile(mixedPath)
		require.NoError(t, err)
		assert.Equal(t, "agents/a.yaml", relPath)
	}
}
