// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build windows

package filerefs

import (
	"os"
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

func TestWindows_VerbatimRootPrefixValidation(t *testing.T) {
	valid := []struct {
		name string
		in   string
		want string
	}{
		{name: "DOS absolute", in: `\\?\C:\workspace\project`, want: `C:\workspace\project`},
		{name: "lowercase drive", in: `\\?\c:\workspace\project`, want: `c:\workspace\project`},
		{name: "DOS drive root", in: `\\?\C:\`, want: `C:\`},
		{name: "UNC share root", in: `\\?\UNC\server\share`, want: `\\server\share`},
		{name: "lowercase UNC subdir", in: `\\?\unc\server\share\project`, want: `\\server\share\project`},
	}
	for _, tc := range valid {
		t.Run("strip/"+tc.name, func(t *testing.T) {
			got, ok := stripWindowsVerbatimPrefix(tc.in)
			assert.True(t, ok)
			assert.Equal(t, tc.want, got)
		})
	}

	notStripped := []struct {
		name string
		in   string
	}{
		{name: "volume GUID", in: `\\?\Volume{12345678-1234-1234-1234-1234567890ab}\project`},
		{name: "GLOBALROOT", in: `\\?\GLOBALROOT\Device\HarddiskVolume1\project`},
		{name: "drive-relative under verbatim", in: `\\?\C:relative`},
		{name: "bare drive volume device", in: `\\?\C:`},
		{name: "forward slash after drive", in: `\\?\C:/project`},
		{name: "empty UNC", in: `\\?\UNC\`},
		{name: "UNC missing share", in: `\\?\UNC\server`},
		{name: "UNC empty share", in: `\\?\UNC\server\`},
		{name: "UNC empty server", in: `\\?\UNC\\share`},
		{name: "UNC dot server device spoof", in: `\\?\UNC\.\PhysicalDrive0`},
		{name: "UNC question server device spoof", in: `\\?\UNC\?\Volume{1234}`},
		{name: "UNC slash in share", in: `\\?\UNC\server\share/sub`},
		{name: "bare verbatim prefix", in: `\\?\`},
		{name: "Win32 device prefix", in: `\\.\C:\project`},
		{name: "NT namespace prefix", in: `\??\C:\project`},
		{name: "ordinary DOS path", in: `C:\project`},
	}
	for _, tc := range notStripped {
		t.Run("no-strip/"+tc.name, func(t *testing.T) {
			got, ok := stripWindowsVerbatimPrefix(tc.in)
			assert.False(t, ok)
			assert.Empty(t, got)
		})
	}

	// End-to-end: even when matching relative directories exist under the current working directory,
	// non-DOS verbatim and device-namespace project roots must be rejected instead of resolving to cwd.
	workDir := t.TempDir()
	volumeRel := `Volume{12345678-1234-1234-1234-1234567890ab}\project`
	globalRootRel := `GLOBALROOT\project`
	require.NoError(t, os.MkdirAll(filepath.Join(workDir, volumeRel), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(workDir, globalRootRel), 0o700))
	writeTextFixture(t, workDir, "agents/a.yaml", "name: ok\n")
	t.Chdir(workDir)

	rejectedRoots := []struct {
		name string
		path string
	}{
		{name: "verbatim volume GUID matching cwd subdir", path: `\\?\` + volumeRel},
		{name: "verbatim GLOBALROOT matching cwd subdir", path: `\\?\` + globalRootRel},
		{name: "verbatim drive-relative", path: `\\?\C:relative`},
		{name: "verbatim bare drive", path: `\\?\C:`},
		{name: "verbatim malformed UNC", path: `\\?\UNC\server`},
		{name: "verbatim UNC device spoof", path: `\\?\UNC\.\share`},
		{name: "Win32 device prefix", path: `\\.\` + workDir},
		{name: "NT namespace prefix", path: `\??\` + workDir},
		{name: "slash verbatim prefix", path: `//?/` + filepath.ToSlash(workDir)},
	}
	for _, tc := range rejectedRoots {
		t.Run("open-reject/"+tc.name, func(t *testing.T) {
			root, err := Open(tc.path)
			if root != nil {
				_ = root.Close()
			}
			requireInvalidFileRef(t, err, "Windows device")
			assert.NotContains(t, err.Error(), workDir)
			assert.NotContains(t, err.Error(), "Volume{")
			assert.NotContains(t, err.Error(), "GLOBALROOT")
		})
	}

	// Valid verbatim DOS path still opens and reads normally.
	root, err := Open(`\\?\` + workDir)
	require.NoError(t, err)
	defer root.Close()
	got, err := root.Resolve(map[string]any{"$ref": "./agents/a.yaml"})
	require.NoError(t, err)
	assert.Equal(t, "ok", got["name"])
}
