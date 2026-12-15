// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build mage

package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGoModVersion(t *testing.T) {
	for _, test := range []struct {
		name      string
		directive string
		want      string
	}{
		{name: "uses minimum without override", want: "1.26.4"},
		{name: "uses preferred toolchain", directive: "toolchain go1.27.5 // build version\n", want: "1.27.5"},
		{name: "default keeps minimum", directive: "toolchain default\n", want: "1.26.4"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			content := "module example.com/test\n\ngo 1.26.4\n\n" + test.directive
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := goModVersion(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("goModVersion() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestUpdateGoVersionClearsCoreToolchainOverride(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	coreDir := filepath.Join(root, "cli", "azd")
	extensionDir := filepath.Join(coreDir, "extensions", "test")
	if err := os.MkdirAll(extensionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	core := filepath.Join(coreDir, "go.mod")
	extension := filepath.Join(extensionDir, "go.mod")
	if err := os.WriteFile(core, []byte("module example.com/core\n\ngo 1.26.4\n\ntoolchain go1.27.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extension, []byte("module example.com/ext\n\ngo 1.26.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := UpdateGoVersion("1.27.5"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{core, extension} {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(content), "\ngo 1.27.5\n") || strings.Contains(string(content), "\ntoolchain ") {
			t.Errorf("expected %s to use only the synchronized Go directive, got:\n%s", path, content)
		}
	}
}

func TestFindContainerRuntime(t *testing.T) {
	tests := []struct {
		name      string
		available map[string]bool
		want      string
		wantErr   bool
	}{
		{name: "prefers docker", available: map[string]bool{"docker": true, "wslc.exe": true}, want: "docker"},
		{name: "falls back to wslc", available: map[string]bool{"wslc.exe": true}, want: "wslc.exe"},
		{name: "neither available", available: map[string]bool{}, wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := findContainerRuntime(func(name string) (string, error) {
				if test.available[name] {
					return name, nil
				}
				return "", errors.New("not found")
			})
			if test.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != test.want {
				t.Fatalf("want %q, got %q", test.want, got)
			}
		})
	}
}

func TestFormatJSONPreservesPropertyOrder(t *testing.T) {
	input := []byte(`{"z": 1, "nested": {"b": 2, "a": 3}}`)
	want := "{\n    \"z\": 1,\n    \"nested\": {\n        \"b\": 2,\n        \"a\": 3\n    }\n}\n"

	got, err := formatJSON(input)
	if err != nil {
		t.Fatalf("formatJSON() unexpected error: %v", err)
	}
	if string(got) != want {
		t.Fatalf("formatJSON() = %q, want %q", got, want)
	}
}

func TestFormatJSONRejectsInvalidJSON(t *testing.T) {
	if _, err := formatJSON([]byte(`{"missing": }`)); err == nil {
		t.Fatal("formatJSON() expected an error for invalid JSON")
	}
}

func TestFormatSchemaFilesFormatsNestedJSON(t *testing.T) {
	repoRoot := t.TempDir()
	schemaPath := filepath.Join(repoRoot, "schemas", "nested", "schema.json")
	if err := os.MkdirAll(filepath.Dir(schemaPath), 0o755); err != nil {
		t.Fatalf("mkdir schema directory: %v", err)
	}
	if err := os.WriteFile(schemaPath, []byte(`{"first":1,"second":2}`), 0o644); err != nil {
		t.Fatalf("write schema: %v", err)
	}

	if err := formatSchemaFiles(repoRoot, false); err == nil {
		t.Fatal("formatSchemaFiles() check expected an unformatted file error")
	}
	if err := formatSchemaFiles(repoRoot, true); err != nil {
		t.Fatalf("formatSchemaFiles() format error: %v", err)
	}
	if err := formatSchemaFiles(repoRoot, false); err != nil {
		t.Fatalf("formatSchemaFiles() check after format error: %v", err)
	}

	formatted, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read formatted schema: %v", err)
	}
	if !bytes.HasSuffix(formatted, []byte("\n")) || bytes.HasSuffix(formatted, []byte("\n\n")) {
		t.Fatalf("formatted schema should have exactly one trailing newline: %q", formatted)
	}
}

// ----------------------------------------------------------------------------
// resolveCoverageFile — pure filesystem; covers the env-override + default
// fallback contract used by Coverage.Diff / Coverage.PR.
// ----------------------------------------------------------------------------

func TestResolveCoverageFile_EnvOverride_Exists(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "override.out")
	if err := os.WriteFile(envFile, []byte("mode: set\n"), 0o644); err != nil {
		t.Fatalf("seed env file: %v", err)
	}
	defaultFile := filepath.Join(dir, "default.out") // intentionally not created

	got, err := resolveCoverageFile(envFile, defaultFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != envFile {
		t.Fatalf("want %q, got %q", envFile, got)
	}
}

func TestResolveCoverageFile_EnvOverride_Missing(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "missing.out") // not created
	defaultFile := filepath.Join(dir, "default.out")
	if err := os.WriteFile(defaultFile, []byte("mode: set\n"), 0o644); err != nil {
		t.Fatalf("seed default file: %v", err)
	}

	// Env override takes precedence even when missing — must error rather
	// than silently falling back to the default (callers explicitly opted
	// in to a specific file).
	_, err := resolveCoverageFile(envFile, defaultFile)
	if err == nil {
		t.Fatal("expected error for missing env-override file, got nil")
	}
	if !strings.Contains(err.Error(), "file not found") {
		t.Fatalf("expected 'file not found' error, got: %v", err)
	}
}

func TestResolveCoverageFile_DefaultExists(t *testing.T) {
	dir := t.TempDir()
	defaultFile := filepath.Join(dir, "default.out")
	if err := os.WriteFile(defaultFile, []byte("mode: set\n"), 0o644); err != nil {
		t.Fatalf("seed default file: %v", err)
	}

	got, err := resolveCoverageFile("", defaultFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != defaultFile {
		t.Fatalf("want %q, got %q", defaultFile, got)
	}
}

func TestResolveCoverageFile_DefaultMissing(t *testing.T) {
	dir := t.TempDir()
	defaultFile := filepath.Join(dir, "missing.out") // not created

	_, err := resolveCoverageFile("", defaultFile)
	if err == nil {
		t.Fatal("expected error for missing default file, got nil")
	}
	if !strings.Contains(err.Error(), "file not found") {
		t.Fatalf("expected 'file not found' error, got: %v", err)
	}
}

// ----------------------------------------------------------------------------
// resolveBaselineFile — env override + default; the CI-download fallback
// is intentionally not exercised here (requires az login).
// ----------------------------------------------------------------------------

func TestResolveBaselineFile_EnvOverride_Exists(t *testing.T) {
	t.Setenv("COVERAGE_BASELINE", "")
	dir := t.TempDir()
	envFile := filepath.Join(dir, "baseline.out")
	if err := os.WriteFile(envFile, []byte("mode: set\n"), 0o644); err != nil {
		t.Fatalf("seed env baseline: %v", err)
	}
	t.Setenv("COVERAGE_BASELINE", envFile)

	got, err := resolveBaselineFile(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != envFile {
		t.Fatalf("want %q, got %q", envFile, got)
	}
}

func TestResolveBaselineFile_EnvOverride_Missing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("COVERAGE_BASELINE", filepath.Join(dir, "missing.out"))

	_, err := resolveBaselineFile(dir)
	if err == nil {
		t.Fatal("expected error for missing baseline override, got nil")
	}
	if !strings.Contains(err.Error(), "baseline file not found") {
		t.Fatalf("expected 'baseline file not found' error, got: %v", err)
	}
}

func TestResolveBaselineFile_DefaultExists(t *testing.T) {
	t.Setenv("COVERAGE_BASELINE", "")
	dir := t.TempDir()
	defaultBaseline := filepath.Join(dir, "cover-ci-combined.out")
	if err := os.WriteFile(defaultBaseline, []byte("mode: set\n"), 0o644); err != nil {
		t.Fatalf("seed default baseline: %v", err)
	}

	got, err := resolveBaselineFile(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != defaultBaseline {
		t.Fatalf("want %q, got %q", defaultBaseline, got)
	}
}

// ----------------------------------------------------------------------------
// resolveChangedFilesForDiff — uses real git in temp repos so we exercise
// the actual git invocations the function relies on.
// ----------------------------------------------------------------------------

// initTempRepo seeds a fresh git repo in t.TempDir() with one commit on main.
// Returns the repo dir and the initial commit SHA.
func initTempRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on PATH; skipping git-backed test")
	}
	dir := t.TempDir()
	mustGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		// Repo-local identity so CI runners without global config still work.
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	mustGit("init", "-b", "main")
	mustGit("config", "user.email", "test@example.com")
	mustGit("config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(dir, "seed.txt"), []byte("seed\n"), 0o644); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	mustGit("add", ".")
	mustGit("commit", "-m", "seed")
	return dir
}

func TestResolveChangedFilesForDiff_OnMain_NonStrict(t *testing.T) {
	dir := initTempRepo(t)

	got, err := resolveChangedFilesForDiff(dir, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "" {
		t.Fatalf("expected empty path on main, got %q", got)
	}
}

func TestResolveChangedFilesForDiff_OnMain_Strict(t *testing.T) {
	dir := initTempRepo(t)

	_, err := resolveChangedFilesForDiff(dir, true)
	if err == nil {
		t.Fatal("expected error in strict mode on main, got nil")
	}
	if !strings.Contains(err.Error(), "on main branch") {
		t.Fatalf("expected 'on main branch' error, got: %v", err)
	}
}

func TestResolveChangedFilesForDiff_DetachedHEAD_NonStrict(t *testing.T) {
	dir := initTempRepo(t)

	// Detach HEAD by checking out the commit SHA directly.
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = dir
	shaOut, err := cmd.Output()
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v", err)
	}
	sha := strings.TrimSpace(string(shaOut))
	cmd = exec.Command("git", "checkout", "--detach", sha)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git checkout --detach: %v\n%s", err, out)
	}

	got, err := resolveChangedFilesForDiff(dir, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "" {
		t.Fatalf("expected empty path on detached HEAD, got %q", got)
	}
}

// Validates the happy path: a feature branch with diffs vs origin/main
// returns a file containing the changed-file list.
//
// We simulate `origin/main` by creating a bare upstream repo, pushing main to
// it, then branching locally and diffing against origin/main.
func TestResolveChangedFilesForDiff_FeatureBranch_HappyPath(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on PATH")
	}

	// Upstream "remote" — bare repo to push to.
	upstream := t.TempDir()
	cmd := exec.Command("git", "init", "--bare", "-b", "main", upstream)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}

	// Working repo with origin pointing at upstream.
	work := initTempRepo(t)
	mustGit := func(args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = work
		c.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	mustGit("remote", "add", "origin", upstream)
	mustGit("push", "-u", "origin", "main")

	// Branch off, add a Go file (per-package gate cares about Go files).
	mustGit("checkout", "-b", "feature/test")
	pkgDir := filepath.Join(work, "pkg", "foo")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir pkg: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "foo.go"), []byte("package foo\n"), 0o644); err != nil {
		t.Fatalf("write foo.go: %v", err)
	}
	mustGit("add", ".")
	mustGit("commit", "-m", "add foo")

	got, err := resolveChangedFilesForDiff(work, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got == "" {
		t.Fatal("expected non-empty path on feature branch with diff")
	}
	defer os.Remove(got)

	body, err := os.ReadFile(got)
	if err != nil {
		t.Fatalf("read changed-files output: %v", err)
	}
	if !strings.Contains(string(body), filepath.ToSlash(filepath.Join("pkg", "foo", "foo.go"))) {
		t.Fatalf("expected changed-files output to include pkg/foo/foo.go, got:\n%s", body)
	}

	got2, err := resolveChangedFilesForDiff(work, false)
	if err != nil {
		t.Fatalf("second resolve unexpected error: %v", err)
	}
	defer os.Remove(got2)
	if got == got2 {
		t.Fatalf("expected two resolves to produce distinct paths, both got %q", got)
	}
}
