// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"archive/zip"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAgentIgnore_NoFile_UsesDefaults(t *testing.T) {
	dir := t.TempDir()

	m, err := newAgentIgnoreMatcher(t.Context(), dir)
	require.NoError(t, err)
	require.False(t, m.hasUserIgnore)

	// Default exclusions
	require.True(t, m.ShouldExclude("__pycache__", true))
	require.True(t, m.ShouldExclude(".venv", true))
	require.True(t, m.ShouldExclude("venv", true))
	require.True(t, m.ShouldExclude("node_modules", true))
	require.True(t, m.ShouldExclude("bin", true))
	require.True(t, m.ShouldExclude("obj", true))
	require.True(t, m.ShouldExclude(".vs", true))
	require.True(t, m.ShouldExclude(".git", true))
	require.True(t, m.ShouldExclude(".mypy_cache", true))
	require.True(t, m.ShouldExclude(".pytest_cache", true))
	require.True(t, m.ShouldExclude("foo.pyc", false))
	require.True(t, m.ShouldExclude("bar.pyo", false))
	require.True(t, m.ShouldExclude("x.user", false))
	require.True(t, m.ShouldExclude("y.suo", false))
	require.True(t, m.ShouldExclude("agent.yaml", false))
	require.True(t, m.ShouldExclude("agent.manifest.yaml", false))
	require.True(t, m.ShouldExclude("azure.yaml", false))
	require.True(t, m.ShouldExclude("connection.yaml", false))
	require.True(t, m.ShouldExclude("connection.yml", false))
	require.True(t, m.ShouldExclude("toolbox.yaml", false))
	require.True(t, m.ShouldExclude("toolbox.yml", false))
	require.True(t, m.ShouldExclude(".agentignore", false))
	require.True(t, m.ShouldExclude(".env", false))
	require.True(t, m.ShouldExclude(".env.local", false))
	require.True(t, m.ShouldExclude(".azure", true))
	require.True(t, m.ShouldExclude("Dockerfile", false))
	require.True(t, m.ShouldExclude(".dockerignore", false))

	// Should NOT exclude normal files
	require.False(t, m.ShouldExclude("main.py", false))
	require.False(t, m.ShouldExclude("requirements.txt", false))
	require.False(t, m.ShouldExclude("src", true))
}

func TestAgentIgnore_UserFileOverridesDefaults(t *testing.T) {
	dir := t.TempDir()
	// User only excludes *.log — defaults like __pycache__ should NOT apply
	err := os.WriteFile(filepath.Join(dir, ".agentignore"), []byte("*.log\n"), 0600)
	require.NoError(t, err)

	m, err := newAgentIgnoreMatcher(t.Context(), dir)
	require.NoError(t, err)
	require.True(t, m.hasUserIgnore)

	// User-specified exclusion works
	require.True(t, m.ShouldExclude("debug.log", false))

	// Default exclusions no longer apply (user took control)
	require.False(t, m.ShouldExclude("__pycache__", true))
	require.False(t, m.ShouldExclude("node_modules", true))
	require.False(t, m.ShouldExclude("foo.pyc", false))

	// Paths that commonly hold secrets stay excluded even though the user's file
	// doesn't list them.
	require.True(t, m.ShouldExclude(".env", false))
	require.True(t, m.ShouldExclude("config/.env.local", false))
	require.True(t, m.ShouldExclude(".azure", true))
	require.True(t, m.ShouldExclude(".git", true))

	// Canonical resource definitions are azd-managed defaults so existing
	// .agentignore files do not accidentally package Connection credentials.
	require.True(t, m.ShouldExclude("connection.yaml", false))
	require.True(t, m.ShouldExclude("toolbox.yaml", false))
}

func TestAgentIgnore_AlwaysExcludesGeneratedTeamsArtifacts(t *testing.T) {
	for _, name := range []string{
		"appPackage.zip",
		"build/appPackage.zip",
		".appPackage.zip.azd-generated",
		"build/.appPackage.zip.azd-generated",
		"TEAMS_APP_SETUP.md",
		"build/TEAMS_APP_SETUP.md",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			err := os.WriteFile(filepath.Join(dir, ".agentignore"), []byte(""), 0600)
			require.NoError(t, err)

			m, err := newAgentIgnoreMatcher(t.Context(), dir)
			require.NoError(t, err)
			require.True(t, m.hasUserIgnore)
			require.True(t, m.ShouldExclude(name, false))
		})
	}
}

func TestAgentIgnore_GeneratedTeamsArtifactsCanBeNegated(t *testing.T) {
	dir := t.TempDir()
	content := "!appPackage.zip\n!TEAMS_APP_SETUP.md\n"
	err := os.WriteFile(filepath.Join(dir, ".agentignore"), []byte(content), 0600)
	require.NoError(t, err)

	m, err := newAgentIgnoreMatcher(t.Context(), dir)
	require.NoError(t, err)
	require.True(t, m.hasUserIgnore)
	require.False(t, m.ShouldExclude("appPackage.zip", false))
	require.False(t, m.ShouldExclude("build/appPackage.zip", false))
	require.False(t, m.ShouldExclude("TEAMS_APP_SETUP.md", false))
	require.False(t, m.ShouldExclude("build/TEAMS_APP_SETUP.md", false))
	require.True(t, m.ShouldExclude(".appPackage.zip.azd-generated", false))
}

func TestAgentIgnore_ResourceDefinitionsCanBeNegated(t *testing.T) {
	dir := t.TempDir()
	content := "!connection.yaml\n!toolbox.yaml\n"
	err := os.WriteFile(filepath.Join(dir, ".agentignore"), []byte(content), 0600)
	require.NoError(t, err)

	m, err := newAgentIgnoreMatcher(t.Context(), dir)
	require.NoError(t, err)
	require.False(t, m.ShouldExclude("connection.yaml", false))
	require.False(t, m.ShouldExclude("toolbox.yaml", false))
}

func TestZipSourceDirExcludesResourceDefinitionsWithExistingIgnore(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"main.py":         "print('ready')\n",
		"agent.yaml":      "name: test\n",
		"connection.yaml": "credentials:\n  key: secret\n",
		"toolbox.yaml":    "name: tools\n",
		// Simulates an .agentignore generated before the resource definitions
		// became separate canonical files.
		".agentignore": "agent.yaml\n.agentignore\n",
	}
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0600))
	}

	zipPath, _, err := zipSourceDir(t.Context(), dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(zipPath) })

	archive, err := zip.OpenReader(zipPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = archive.Close() })
	names := make([]string, len(archive.File))
	for i, file := range archive.File {
		names[i] = file.Name
	}
	require.Equal(t, []string{"main.py"}, names)
}

func TestAgentIgnore_NegationWorks(t *testing.T) {
	dir := t.TempDir()
	// Exclude all .txt but keep important.txt
	content := "*.txt\n!important.txt\n"
	err := os.WriteFile(filepath.Join(dir, ".agentignore"), []byte(content), 0600)
	require.NoError(t, err)

	m, err := newAgentIgnoreMatcher(t.Context(), dir)
	require.NoError(t, err)

	require.True(t, m.ShouldExclude("notes.txt", false))
	require.False(t, m.ShouldExclude("important.txt", false))
}

func TestAgentIgnore_SymlinkRejected(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real_ignore")
	err := os.WriteFile(target, []byte("*.log\n"), 0600)
	require.NoError(t, err)

	link := filepath.Join(dir, ".agentignore")
	err = os.Symlink(target, link)
	if err != nil {
		t.Skip("symlinks not supported on this platform")
	}

	_, err = newAgentIgnoreMatcher(t.Context(), dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "must be a regular file")
}

func TestAgentIgnore_UTF8BOM(t *testing.T) {
	dir := t.TempDir()
	// Write file with UTF-8 BOM
	content := append([]byte{0xEF, 0xBB, 0xBF}, []byte("*.log\n")...)
	err := os.WriteFile(filepath.Join(dir, ".agentignore"), content, 0600)
	require.NoError(t, err)

	m, err := newAgentIgnoreMatcher(t.Context(), dir)
	require.NoError(t, err)

	require.True(t, m.ShouldExclude("app.log", false))
}

func TestAgentIgnore_EmptyFile(t *testing.T) {
	dir := t.TempDir()
	err := os.WriteFile(filepath.Join(dir, ".agentignore"), []byte(""), 0600)
	require.NoError(t, err)

	m, err := newAgentIgnoreMatcher(t.Context(), dir)
	require.NoError(t, err)
	require.True(t, m.hasUserIgnore)

	// Defaults no longer apply, but the always-applied secret and azd-generated
	// exclusions are prepended to the user's file.
	require.False(t, m.ShouldExclude("main.py", false))
	require.False(t, m.ShouldExclude("__pycache__", true))
	require.True(t, m.ShouldExclude(".env", false))
	require.True(t, m.ShouldExclude("appPackage.zip", false))
}

// An .agentignore written only to keep Python bytecode must not stop the package from
// leaving out credentials, azd environment values, and git history.
func TestZipSourceDirExcludesSecretsWithUserIgnore(t *testing.T) {
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		".agentignore":         "!__pycache__/\n!*.pyc\n",
		"main.py":              "print('ready')\n",
		"__pycache__/main.pyc": "bytecode",
		".env":                 "API_KEY=secret\n",
		".env.local":           "API_KEY=secret\n",
		"config/.env":          "API_KEY=secret\n",
		".azure/dev/.env":      "AZURE_ENV_NAME=dev\n",
		".git/HEAD":            "ref: refs/heads/main\n",
	})

	zipPath, _, err := zipSourceDir(t.Context(), dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(zipPath) })

	archive, err := zip.OpenReader(zipPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = archive.Close() })
	names := make([]string, len(archive.File))
	for i, file := range archive.File {
		names[i] = file.Name
	}
	require.ElementsMatch(t, []string{".agentignore", "__pycache__/main.pyc", "main.py"}, names)

	sensitive, err := codePackageSensitivePathsFromZip(t.Context(), zipPath)
	require.NoError(t, err)
	require.Empty(t, sensitive)
}

func TestCodePackageSensitivePathsReportsNegatedSecrets(t *testing.T) {
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		".agentignore":         "!.env\n!.git/\n",
		"main.py":              "print('ready')\n",
		".env":                 "API_KEY=secret\n",
		".env.local":           "API_KEY=secret\n",
		"config/.env":          "API_KEY=secret\n",
		".azure/dev/.env":      "AZURE_ENV_NAME=dev\n",
		".git/HEAD":            "ref: refs/heads/main\n",
		".git/refs/heads/main": "0123abcd\n",
	})

	zipPath, _, err := zipSourceDir(t.Context(), dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(zipPath) })

	// Only the negated patterns are re-included, and a re-included directory is
	// reported once rather than file by file.
	sensitive, err := codePackageSensitivePathsFromZip(t.Context(), zipPath)
	require.NoError(t, err)
	require.Equal(t, []string{".env", ".git/", "config/.env"}, sensitive)
}

// writeTestFiles writes files, keyed by slash-separated path relative to dir.
func writeTestFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
}

func TestDefaultAgentIgnoreContent(t *testing.T) {
	content := DefaultAgentIgnoreContent()
	require.Contains(t, content, "__pycache__/")
	require.Contains(t, content, "node_modules/")
	require.Contains(t, content, "agent.yaml")
	require.Contains(t, content, "connection.yaml")
	require.Contains(t, content, "connection.yml")
	require.Contains(t, content, "toolbox.yaml")
	require.Contains(t, content, "toolbox.yml")
	require.Contains(t, content, ".agentignore")
	require.Contains(t, content, "bin/")
	require.Contains(t, content, ".env")
	require.Contains(t, content, ".azure/")
	require.Contains(t, content, ".git/")
	require.Contains(t, content, "Dockerfile")
	require.Contains(t, content, ".dockerignore")
	require.Contains(t, content, "appPackage.zip")
	require.Contains(t, content, ".appPackage.zip.azd-generated")
	require.Contains(t, content, "TEAMS_APP_SETUP.md")
}

// writeInstalledDist lays out a pip-installed distribution in dir: its files, plus a
// <name>.dist-info/RECORD that lists them.
func writeInstalledDist(t *testing.T, dir, name string, files []string) {
	t.Helper()
	record := ""
	for _, rel := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0700))
		require.NoError(t, os.WriteFile(full, []byte("x"), 0600))
		record += rel + ",sha256=abc,1\n"
	}
	distInfo := filepath.Join(dir, name+".dist-info")
	require.NoError(t, os.MkdirAll(distInfo, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(distInfo, "RECORD"), []byte(record), 0600))
}

func zipEntryNames(t *testing.T, dir string) []string {
	t.Helper()
	zipPath, _, err := zipSourceDir(t.Context(), dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(zipPath) })

	archive, err := zip.OpenReader(zipPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = archive.Close() })

	names := make([]string, len(archive.File))
	for i, file := range archive.File {
		names[i] = file.Name
	}
	return names
}

func TestAgentIgnore_InstalledPackagesKeepForeignEcosystemPaths(t *testing.T) {
	dir := t.TempDir()
	writeInstalledDist(t, dir, "onnx-1.23.2", []string{
		"onnx/__init__.py",
		"onnx/bin/__init__.py",
		"onnx/bin/checker.py",
	})
	writeInstalledDist(t, dir, "nodejs_wheel_binaries-24.19.0", []string{
		"nodejs_wheel/bin/node",
		"nodejs_wheel/lib/node_modules/npm/index.js",
		"nodejs_wheel/lib/node_modules/npm/node_modules/a/index.js",
	})
	writeInstalledDist(t, dir, "vllm-0.34.0", []string{
		"vllm/v1/kv_offload/tiering/obj/__init__.py",
		"vllm/Dockerfile",
	})

	m, err := newAgentIgnoreMatcher(t.Context(), dir)
	require.NoError(t, err)

	for _, d := range []string{
		"onnx/bin",
		"nodejs_wheel/bin",
		"nodejs_wheel/lib/node_modules",
		"nodejs_wheel/lib/node_modules/npm/node_modules",
		"vllm/v1/kv_offload/tiering/obj",
	} {
		require.False(t, m.ShouldExclude(d, true), "dir %s", d)
	}
	require.False(t, m.ShouldExclude("vllm/Dockerfile", false))

	// Python's own rules and the sensitive rules still apply.
	require.True(t, m.ShouldExclude("onnx/__pycache__", true))
	require.True(t, m.ShouldExclude("onnx/__init__.pyc", false))
}

func TestAgentIgnore_ForeignEcosystemPathsOutsidePackagesStillExcluded(t *testing.T) {
	dir := t.TempDir()
	writeInstalledDist(t, dir, "onnx-1.23.2", []string{"onnx/bin/__init__.py"})

	m, err := newAgentIgnoreMatcher(t.Context(), dir)
	require.NoError(t, err)

	// Project files: unchanged behavior.
	require.True(t, m.ShouldExclude("bin", true))
	require.True(t, m.ShouldExclude("obj", true))
	require.True(t, m.ShouldExclude("frontend/node_modules", true))
	require.True(t, m.ShouldExclude("Dockerfile", false))
	// A directory next to installed ones that RECORD doesn't list.
	require.True(t, m.ShouldExclude("onnx/obj", true))
	require.True(t, m.ShouldExclude("tools/bin", true))
}

func TestAgentIgnore_InstalledPackagesWithUserIgnore(t *testing.T) {
	dir := t.TempDir()
	// An .agentignore generated before this fix has the old lines.
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, ".agentignore"), []byte(generatedAgentIgnoreHeader+"\nbin/\nnode_modules/\nonnx/tests/\n"), 0600))
	writeInstalledDist(t, dir, "onnx-1.23.2", []string{
		"onnx/bin/__init__.py",
		"onnx/tests/test_a.py",
	})

	m, err := newAgentIgnoreMatcher(t.Context(), dir)
	require.NoError(t, err)
	require.True(t, m.hasUserIgnore)

	require.False(t, m.ShouldExclude("onnx/bin", true))
	// A rule the user wrote on purpose to trim a package is not a foreign-ecosystem rule.
	require.True(t, m.ShouldExclude("onnx/tests", true))
}

func TestAgentIgnore_SensitivePathsInsidePackagesStillExcluded(t *testing.T) {
	dir := t.TempDir()
	writeInstalledDist(t, dir, "pkg-1.0", []string{"pkg/__init__.py", "pkg/.env"})

	m, err := newAgentIgnoreMatcher(t.Context(), dir)
	require.NoError(t, err)
	require.True(t, m.ShouldExclude("pkg/.env", false))
}

func TestAgentIgnore_ConsoleScriptsInRootBinStillExcluded(t *testing.T) {
	dir := t.TempDir()
	writeInstalledDist(t, dir, "pkg-1.0", []string{"pkg/__init__.py", "bin/pkg-cli"})

	m, err := newAgentIgnoreMatcher(t.Context(), dir)
	require.NoError(t, err)
	require.True(t, m.ShouldExclude("bin", true))
}

func TestAgentIgnore_RecordPathsOutsideTargetIgnored(t *testing.T) {
	dir := t.TempDir()
	writeInstalledDist(t, dir, "pkg-1.0", nil)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "pkg-1.0.dist-info", "RECORD"), []byte("../../etc/passwd,,\n/abs/path,,\n"), 0600))

	require.Nil(t, loadInstalledPackages(dir))
}

func TestAgentIgnore_BadRecordKeepsEntriesReadBeforeDamage(t *testing.T) {
	dir := t.TempDir()
	writeInstalledDist(t, dir, "pkg-1.0", nil)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "pkg-1.0.dist-info", "RECORD"),
		[]byte("pkg/bin/good.py,,\n\"unterminated\npkg/obj/later.py,,\n"), 0600))

	m, err := newAgentIgnoreMatcher(t.Context(), dir)
	require.NoError(t, err)
	require.False(t, m.ShouldExclude("pkg/bin/good.py", false))
	require.True(t, m.ShouldExclude("pkg/obj", true))
}

func TestAgentIgnore_HeaderMustBeFirstLine(t *testing.T) {
	dir := t.TempDir()
	content := "# mine\n" + generatedAgentIgnoreHeader + "\nbin/\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".agentignore"), []byte(content), 0600))
	writeInstalledDist(t, dir, "pkg-1.0", []string{"pkg/bin/tool.py"})

	require.NotContains(t, zipEntryNames(t, dir), "pkg/bin/tool.py")
}

func TestZipSourceDirMarksLinuxBinaryExecutable(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "node"), []byte("\x7fELF"), 0600))

	zipPath, _, err := zipSourceDir(t.Context(), dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(zipPath) })
	archive, err := zip.OpenReader(zipPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = archive.Close() })

	require.Len(t, archive.File, 1)
	require.Equal(t, os.FileMode(0755), archive.File[0].Mode().Perm())
}

func TestAgentIgnore_HandWrittenRulesStayAuthoritative(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".agentignore"), []byte("Dockerfile\n"), 0600))
	writeInstalledDist(t, dir, "pkg-1.0", []string{"pkg/Dockerfile"})

	require.NotContains(t, zipEntryNames(t, dir), "pkg/Dockerfile")
}

func TestZipSourceDirOverlappingRulesAndUnlistedSiblings(t *testing.T) {
	dir := t.TempDir()
	writeInstalledDist(t, dir, "onnx-1.23.2", []string{"onnx/bin/__init__.py", "onnx/.env.user"})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "onnx", "bin", "local.txt"), []byte("x"), 0600))

	names := zipEntryNames(t, dir)

	require.Contains(t, names, "onnx/bin/__init__.py")
	require.NotContains(t, names, "onnx/bin/local.txt")
	require.NotContains(t, names, "onnx/.env.user")
}

func TestZipSourceDirPackagesVendoredInstalls(t *testing.T) {
	dir := t.TempDir()
	writeInstalledDist(t, filepath.Join(dir, "vendor"), "onnx-1.23.2", []string{"onnx/bin/__init__.py", "bin/cli"})

	names := zipEntryNames(t, dir)

	require.Contains(t, names, "vendor/onnx/bin/__init__.py")
	require.NotContains(t, names, "vendor/bin/cli")
}

func TestZipSourceDirKeepsExecutableMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no executable permission bits")
	}
	dir := t.TempDir()
	tool := filepath.Join(dir, "tool")
	require.NoError(t, os.WriteFile(tool, []byte("x"), 0600))
	require.NoError(t, os.Chmod(tool, 0700))

	zipPath, _, err := zipSourceDir(t.Context(), dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(zipPath) })
	archive, err := zip.OpenReader(zipPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = archive.Close() })

	require.Len(t, archive.File, 1)
	require.Equal(t, os.FileMode(0755), archive.File[0].Mode().Perm())
}

func TestZipSourceDirPackagesInstalledForeignEcosystemPaths(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.py"), []byte("print('hi')\n"), 0600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "bin"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bin", "tool"), []byte("x"), 0600))
	writeInstalledDist(t, dir, "onnx-1.23.2", []string{"onnx/__init__.py", "onnx/bin/__init__.py"})

	names := zipEntryNames(t, dir)

	require.Contains(t, names, "main.py")
	require.Contains(t, names, "onnx/__init__.py")
	require.Contains(t, names, "onnx/bin/__init__.py")
	require.Contains(t, names, "onnx-1.23.2.dist-info/RECORD")
	require.NotContains(t, names, "bin/tool")
}
