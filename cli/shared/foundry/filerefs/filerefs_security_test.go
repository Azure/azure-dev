// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package filerefs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createSymlinkOrSkip(t *testing.T, target, linkPath string) {
	t.Helper()
	err := os.Symlink(target, linkPath)
	if err == nil {
		return
	}
	if runtime.GOOS == "windows" {
		t.Skipf("symbolic links require Developer Mode or elevated privileges on Windows: %v", err)
	}
	require.NoError(t, err)
}

func TestOpen_RejectsInvalidRootsWithoutLeakingHostPaths(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "not-a-dir.yaml")
	require.NoError(t, os.WriteFile(filePath, []byte("name: a\n"), 0o600))
	missingPath := filepath.Join(dir, "secret-missing-project-root")

	tests := []struct {
		name         string
		root         string
		wantSubstr   string
		wantNotExist bool
		forbidTexts  []string
	}{
		{name: "empty", root: "", wantSubstr: "must not be empty"},
		{name: "whitespace", root: "   \t  ", wantSubstr: "must not be empty"},
		{
			name:        "nul byte",
			root:        filepath.Join(dir, "bad\x00root"),
			wantSubstr:  "NUL",
			forbidTexts: []string{dir, "bad\x00root"},
		},
		{
			name:         "nonexistent",
			root:         missingPath,
			wantSubstr:   "does not exist",
			wantNotExist: true,
			forbidTexts:  []string{dir, "secret-missing-project-root"},
		},
		{
			name:        "regular file",
			root:        filePath,
			wantSubstr:  "not a directory",
			forbidTexts: []string{dir, "not-a-dir.yaml"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := Open(tt.root)
			assert.Nil(t, r)
			ferr := requireInvalidFileRef(t, err, tt.wantSubstr)
			if tt.wantNotExist {
				assert.ErrorIs(t, err, fs.ErrNotExist)
				assert.Equal(t, fs.ErrNotExist, errors.Unwrap(ferr))
			}
			for _, forbidden := range tt.forbidTexts {
				assert.NotContains(t, err.Error(), forbidden)
			}
		})
	}
}

func TestConfinement_TraversalSiblingPrefixAndOutsidePaths(t *testing.T) {
	parent := t.TempDir()
	project := filepath.Join(parent, "project")
	sibling := filepath.Join(parent, "project-sibling")
	require.NoError(t, os.MkdirAll(project, 0o700))
	require.NoError(t, os.MkdirAll(sibling, 0o700))

	writeTextFixture(t, parent, "outside.yaml", "secret: parent\n")
	writeTextFixture(t, sibling, "secret.yaml", "secret: sibling\n")
	writeTextFixture(t, project, "agents/a.yaml", "name: a\n")

	root, err := Open(project)
	require.NoError(t, err)
	defer root.Close()

	blockedPaths := []struct {
		name       string
		path       string
		wantSubstr string
	}{
		{name: "parent traversal", path: "../outside.yaml", wantSubstr: "project root"},
		{name: "nested parent traversal", path: "agents/../../outside.yaml", wantSubstr: "project root"},
		{name: "double dot", path: "..", wantSubstr: "project root"},
		{name: "dot root", path: ".", wantSubstr: "project root"},
		{name: "dot slash root", path: "./", wantSubstr: "project root"},
		{name: "root absolute", path: project, wantSubstr: "project root"},
		{name: "trailing slash on file", path: "agents/a.yaml/", wantSubstr: "not a directory"},
		{name: "trailing dot segment on file", path: "agents/a.yaml/.", wantSubstr: "not a directory"},
		{name: "trailing slash on dir", path: "agents/", wantSubstr: "not a directory"},
		{name: "sibling prefix trap", path: filepath.Join(sibling, "secret.yaml"), wantSubstr: "project root"},
		{name: "outside absolute", path: filepath.Join(parent, "outside.yaml"), wantSubstr: "project root"},
	}

	for _, tc := range blockedPaths {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := root.ReadFile(tc.path)
			requireInvalidFileRef(t, err, tc.wantSubstr)
			assert.NotErrorIs(t, err, fs.ErrNotExist)
			assert.NotContains(t, err.Error(), parent)
			assert.NotContains(t, err.Error(), "project-sibling")
			assert.NotContains(t, err.Error(), "outside.yaml")

			_, err = root.LoadDocument(tc.path)
			requireInvalidFileRef(t, err, tc.wantSubstr)
			assert.NotErrorIs(t, err, fs.ErrNotExist)
			assert.NotContains(t, err.Error(), parent)

			_, err = root.Resolve(map[string]any{"$ref": tc.path})
			requireInvalidFileRef(t, err, tc.wantSubstr)
			assert.NotErrorIs(t, err, fs.ErrNotExist)
			assert.NotContains(t, err.Error(), parent)
		})
	}
}

func TestConfinement_SymlinkedProjectRootAndSymlinkRules(t *testing.T) {
	parent := t.TempDir()
	realProject := filepath.Join(parent, "real-project")
	linkProject := filepath.Join(parent, "link-project")
	outsideDir := filepath.Join(parent, "outside")
	require.NoError(t, os.MkdirAll(realProject, 0o700))
	require.NoError(t, os.MkdirAll(outsideDir, 0o700))

	writeTextFixture(t, realProject, "agents/real.yaml", "name: real\nproject: ../src/real\n")
	writeTextFixture(t, outsideDir, "secret.yaml", "name: outside-secret\n")

	createSymlinkOrSkip(t, realProject, linkProject)
	createSymlinkOrSkip(t, "real.yaml", filepath.Join(realProject, "agents", "rel-link.yaml"))
	createSymlinkOrSkip(
		t,
		filepath.Join("..", "..", "outside", "secret.yaml"),
		filepath.Join(realProject, "agents", "escape-link.yaml"),
	)
	createSymlinkOrSkip(
		t,
		filepath.Join("..", "..", "outside"),
		filepath.Join(realProject, "agents", "escape-dir"),
	)
	createSymlinkOrSkip(
		t,
		filepath.Join(realProject, "agents", "real.yaml"),
		filepath.Join(realProject, "agents", "abs-internal-link.yaml"),
	)

	root, err := Open(linkProject)
	require.NoError(t, err)
	defer root.Close()

	// Relative, lexical-absolute, and canonical-absolute paths under symlinked root succeed.
	allowed := []string{
		"./agents/real.yaml",
		filepath.Join(linkProject, "agents", "real.yaml"),
		filepath.Join(realProject, "agents", "real.yaml"),
		"./agents/rel-link.yaml",
	}
	for _, p := range allowed {
		data, rel, readErr := root.ReadFile(p)
		require.NoError(t, readErr, "expected path %q to succeed", p)
		assert.Contains(t, string(data), "name: real")
		assert.NotContains(t, rel, parent)

		resolved, resErr := root.Resolve(map[string]any{"$ref": p})
		require.NoError(t, resErr, "expected $ref %q to succeed", p)
		assert.Equal(t, "src/real", resolved["project"])
	}

	// Escaping symlinks, escaping directory symlinks, and absolute internal symlinks fail closed.
	rejected := []string{
		"./agents/escape-link.yaml",
		"./agents/escape-dir/secret.yaml",
		"./agents/abs-internal-link.yaml",
		filepath.Join(outsideDir, "secret.yaml"),
	}
	for _, p := range rejected {
		_, _, readErr := root.ReadFile(p)
		requireInvalidFileRef(t, readErr, "")
		assert.NotContains(t, readErr.Error(), parent)
		assert.NotContains(t, readErr.Error(), "outside-secret")

		_, resErr := root.Resolve(map[string]any{"$ref": p})
		requireInvalidFileRef(t, resErr, "")
		assert.NotContains(t, resErr.Error(), parent)
		assert.NotContains(t, resErr.Error(), "outside-secret")
	}
}

func TestConfinement_DirectoryMissingAndClosedRoot(t *testing.T) {
	dir := t.TempDir()
	writeTextFixture(t, dir, "agents/a.yaml", "name: a\n")

	root, err := Open(dir)
	require.NoError(t, err)

	// Directory target is rejected as not a regular file.
	_, _, err = root.ReadFile("agents")
	requireInvalidFileRef(t, err, "regular file")
	assert.NotContains(t, err.Error(), dir)

	_, err = root.LoadDocument("agents")
	requireInvalidFileRef(t, err, "regular file")

	_, err = root.Resolve(map[string]any{"$ref": "./agents"})
	requireInvalidFileRef(t, err, "regular file")

	// Missing file preserves bare fs.ErrNotExist without leaking host paths.
	_, _, err = root.ReadFile("./agents/does-not-exist.yaml")
	ferr := requireInvalidFileRef(t, err, "cannot read")
	assert.Contains(t, err.Error(), "does-not-exist.yaml")
	assert.NotContains(t, err.Error(), dir)
	assert.ErrorIs(t, err, fs.ErrNotExist)
	assert.Equal(t, fs.ErrNotExist, errors.Unwrap(ferr))

	_, err = root.Resolve(map[string]any{"$ref": "./agents/does-not-exist.yaml"})
	ferr = requireInvalidFileRef(t, err, "cannot read")
	assert.Contains(t, err.Error(), "does-not-exist.yaml")
	assert.NotContains(t, err.Error(), dir)
	assert.ErrorIs(t, err, fs.ErrNotExist)
	assert.Equal(t, fs.ErrNotExist, errors.Unwrap(ferr))

	// Load a document before closing, then verify all operations fail with CategoryInternal + fs.ErrClosed.
	doc, err := root.LoadDocument("agents/a.yaml")
	require.NoError(t, err)
	require.NoError(t, root.Close())

	_, _, err = root.ReadFile("agents/a.yaml")
	ferr = requireInvalidFileRefInternal(t, err, "closed")
	assert.ErrorIs(t, err, fs.ErrClosed)
	assert.Equal(t, fs.ErrClosed, errors.Unwrap(ferr))

	_, err = root.LoadDocument("agents/a.yaml")
	requireInvalidFileRefInternal(t, err, "closed")
	assert.ErrorIs(t, err, fs.ErrClosed)

	_, err = root.Resolve(map[string]any{"name": "inline"})
	requireInvalidFileRefInternal(t, err, "closed")
	assert.ErrorIs(t, err, fs.ErrClosed)

	_, err = doc.Resolve()
	requireInvalidFileRefInternal(t, err, "closed")
	assert.ErrorIs(t, err, fs.ErrClosed)
}

func TestRedaction_RemoteURLsNULAndSyntaxValidationBeforeRootOpen(t *testing.T) {
	dir := t.TempDir()
	// #nosec G101 -- synthetic URL fixture verifying credential redaction in error messages.
	testURL := "https://user:supersecret@private.example.com/agents/a.yaml?token=topsecret"

	cases := []struct {
		name        string
		refVal      any
		wantSubstr  string
		forbidTexts []string
	}{
		{
			name:        "credential-bearing https URL",
			refVal:      testURL,
			wantSubstr:  "remote includes are not supported",
			forbidTexts: []string{"user", "supersecret", "private.example.com", "topsecret"},
		},
		{
			name:        "file URL",
			refVal:      "file:///etc/passwd",
			wantSubstr:  "remote includes are not supported",
			forbidTexts: []string{"file://", "/etc/passwd"},
		},
		{
			name:        "single-slash https URI typo",
			refVal:      "https:/user:supersecret@private.example.com/a.yaml?token=topsecret",
			wantSubstr:  "remote includes are not supported",
			forbidTexts: []string{"user", "supersecret", "private.example.com", "topsecret"},
		},
		{
			name:        "scheme-only file URI",
			refVal:      "file:/etc/passwd",
			wantSubstr:  "remote includes are not supported",
			forbidTexts: []string{"file:", "/etc/passwd"},
		},
		{
			name:        "foundry asset URI scheme",
			refVal:      "azureml:secret-asset:1",
			wantSubstr:  "remote includes are not supported",
			forbidTexts: []string{"azureml", "secret-asset"},
		},
		{
			name:        "protocol-relative URL",
			refVal:      "//user:supersecret@private.example.com/a.yaml",
			wantSubstr:  "remote includes are not supported",
			forbidTexts: []string{"user", "supersecret", "private.example.com"},
		},
		{
			name:        "NUL byte in ref",
			refVal:      "agents/secret\x00file.yaml",
			wantSubstr:  "NUL",
			forbidTexts: []string{"secret\x00file.yaml"},
		},
		{
			name:       "non-string ref",
			refVal:     123,
			wantSubstr: "must be a string",
		},
		{
			name:       "empty ref",
			refVal:     "",
			wantSubstr: "must not be empty",
		},
		{
			name:       "whitespace ref",
			refVal:     "   ",
			wantSubstr: "must not be empty",
		},
	}

	// Verify both valid root and empty root produce the same $ref validation error,
	// proving $ref syntax is checked before lazily opening Root.
	for _, root := range []string{dir, ""} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s/root=%t", tc.name, root != ""), func(t *testing.T) {
				_, err := Resolve(map[string]any{"$ref": tc.refVal}, root)
				requireInvalidFileRef(t, err, tc.wantSubstr)
				for _, forbidden := range tc.forbidTexts {
					assert.NotContains(t, err.Error(), forbidden)
				}
			})
		}
	}

	root, err := Open(dir)
	require.NoError(t, err)
	defer root.Close()

	_, _, err = root.ReadFile(testURL)
	requireInvalidFileRef(t, err, "remote includes are not supported")
	assert.NotContains(t, err.Error(), "supersecret")
	assert.NotContains(t, err.Error(), "topsecret")

	_, _, err = root.ReadFile("agents/a\x00b.yaml")
	requireInvalidFileRef(t, err, "NUL")

	// Query strings, fragments, and userinfo-like segments on missing relative paths are redacted.
	for _, tc := range []struct {
		path   string
		forbid []string
	}{
		{path: "./agents/missing.yaml?sv=2024&sig=SECRET_SAS", forbid: []string{"SECRET_SAS", "sv=2024"}},
		{path: "./agents/missing.yaml#secret-fragment", forbid: []string{"secret-fragment"}},
		{path: "./user:supersecret@host/missing.yaml", forbid: []string{"supersecret", "user:"}},
	} {
		_, _, readErr := root.ReadFile(tc.path)
		requireInvalidFileRef(t, readErr, "")
		for _, forbidden := range tc.forbid {
			assert.NotContains(t, readErr.Error(), forbidden)
		}
	}
}

func TestDecode_SingleObjectValidationAndYAMLRedaction(t *testing.T) {
	tests := []struct {
		name        string
		content     []byte
		wantSubstr  string
		forbidTexts []string
	}{
		{
			name:        "malformed first document redacts content",
			content:     []byte("name: support\n  secret_token_value: : [\n"),
			wantSubstr:  "not a valid YAML or JSON object at line 2",
			forbidTexts: []string{"secret_token_value"},
		},
		{
			name:        "unknown anchor in first document redacted",
			content:     []byte("name: *secret_first_anchor\n"),
			wantSubstr:  "not a valid YAML or JSON object",
			forbidTexts: []string{"secret_first_anchor"},
		},
		{
			name:        "scalar redacts value",
			content:     []byte("secret_scalar_marker"),
			wantSubstr:  "not a valid YAML or JSON object at line 1",
			forbidTexts: []string{"secret_scalar_marker"},
		},
		{
			name:       "array",
			content:    []byte(`[{"name":"first"}]`),
			wantSubstr: "not a valid YAML or JSON object at line 1",
		},
		{
			name:       "top-level sequence",
			content:    []byte("- one\n- two\n"),
			wantSubstr: "not a valid YAML or JSON object at line 1",
		},
		{
			name:       "null",
			content:    []byte("null"),
			wantSubstr: "is empty or not a mapping",
		},
		{
			name:       "empty",
			content:    []byte(""),
			wantSubstr: "is empty or not a mapping",
		},
		{
			name:       "BOM only",
			content:    []byte{0xEF, 0xBB, 0xBF},
			wantSubstr: "is empty or not a mapping",
		},
		{
			name:       "comment only",
			content:    []byte("# no object\n"),
			wantSubstr: "is empty or not a mapping",
		},
		{
			name:       "adjacent JSON objects",
			content:    []byte(`{"name":"first"} {"name":"second"}`),
			wantSubstr: "must contain exactly one YAML or JSON object",
		},
		{
			name:       "newline JSON objects",
			content:    []byte("{\"name\":\"first\"}\n{\"name\":\"second\"}"),
			wantSubstr: "must contain exactly one YAML or JSON object",
		},
		{
			name:       "trailing invalid JSON",
			content:    []byte(`{"name":"first"} garbage`),
			wantSubstr: "must contain exactly one YAML or JSON object",
		},
		{
			name:       "multiple YAML documents",
			content:    []byte("name: first\n---\nname: second\n"),
			wantSubstr: "must contain exactly one YAML or JSON object",
		},
		{
			name:       "empty second document",
			content:    []byte("name: first\n---\n"),
			wantSubstr: "must contain exactly one YAML or JSON object",
		},
		{
			name:       "malformed second document preserves line",
			content:    []byte("name: first\n---\n["),
			wantSubstr: "trailing YAML or JSON is invalid at line 3",
		},
		{
			name:        "unknown anchor in second document redacted",
			content:     []byte("name: first\n---\n*private_fixture_marker"),
			wantSubstr:  "trailing YAML or JSON is invalid",
			forbidTexts: []string{"private_fixture_marker"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFixture(t, dir, "selected.yaml", tt.content)

			got, err := Resolve(map[string]any{"$ref": "./selected.yaml"}, dir)
			assert.Nil(t, got)
			requireInvalidFileRef(t, err, tt.wantSubstr)
			assert.Contains(t, err.Error(), "selected.yaml")
			assert.NotContains(t, err.Error(), dir)
			for _, forbidden := range tt.forbidTexts {
				assert.NotContains(t, err.Error(), forbidden)
			}
		})
	}
}

func TestCycles_DirectSymlinkAliasAndDocumentSelfCycle(t *testing.T) {
	dir := t.TempDir()
	writeTextFixture(t, dir, "a.yaml", "name: a\nnext:\n  $ref: ./b.yaml\n")
	writeTextFixture(t, dir, "b.yaml", "name: b\nnext:\n  $ref: ./a.yaml\n")
	writeTextFixture(t, dir, "self.yaml", "name: self\nnext:\n  $ref: ./self.yaml\n")

	_, err := Resolve(map[string]any{"$ref": "./a.yaml"}, dir)
	requireInvalidFileRef(t, err, "cyclic")
	assert.NotContains(t, err.Error(), dir)

	root, err := Open(dir)
	require.NoError(t, err)
	defer root.Close()

	// Document.Resolve seeds the active chain with the document's FileInfo.
	selfDoc, err := root.LoadDocument("self.yaml")
	require.NoError(t, err)
	_, err = selfDoc.Resolve()
	requireInvalidFileRef(t, err, "cyclic")

	// Hard-link alias cycle must be caught by os.SameFile identity on both Windows and Unix.
	writeTextFixture(t, dir, "hard-origin.yaml", "name: hard\nnext:\n  $ref: ./hard-link.yaml\n")
	require.NoError(t, os.Link(filepath.Join(dir, "hard-origin.yaml"), filepath.Join(dir, "hard-link.yaml")))

	_, err = root.Resolve(map[string]any{"$ref": "./hard-origin.yaml"})
	requireInvalidFileRef(t, err, "cyclic")

	hardDoc, err := root.LoadDocument("hard-origin.yaml")
	require.NoError(t, err)
	_, err = hardDoc.Resolve()
	requireInvalidFileRef(t, err, "cyclic")

	// In-memory cyclic maps and slices must fail with validation errors instead of stack overflow.
	cyclicMap := map[string]any{"name": "cycle"}
	cyclicMap["self"] = cyclicMap
	_, err = root.Resolve(cyclicMap)
	requireInvalidFileRef(t, err, "nesting exceeds maximum depth")

	cyclicSlice := []any{nil}
	cyclicSlice[0] = cyclicSlice
	_, err = root.Resolve(map[string]any{"items": cyclicSlice})
	requireInvalidFileRef(t, err, "nesting exceeds maximum depth")

	cyclicAnyMap := map[any]any{1: "cycle"}
	cyclicAnyMap["self"] = cyclicAnyMap
	_, err = root.Resolve(map[string]any{"any": cyclicAnyMap})
	requireInvalidFileRef(t, err, "nesting exceeds maximum depth")

	// Symlink alias cycle must be caught by os.SameFile identity even via a different path.
	writeTextFixture(t, dir, "alias-origin.yaml", "name: origin\nnext:\n  $ref: ./alias-link.yaml\n")
	createSymlinkOrSkip(t, "alias-origin.yaml", filepath.Join(dir, "alias-link.yaml"))

	_, err = root.Resolve(map[string]any{"$ref": "./alias-origin.yaml"})
	requireInvalidFileRef(t, err, "cyclic")

	aliasDoc, err := root.LoadDocument("alias-origin.yaml")
	require.NoError(t, err)
	_, err = aliasDoc.Resolve()
	requireInvalidFileRef(t, err, "cyclic")

	// Escaping dangling symlink must not leak fs.ErrNotExist existence oracle, and symlink loops fail closed.
	createSymlinkOrSkip(t, "../../outside/does-not-exist.yaml", filepath.Join(dir, "dangling-escape.yaml"))
	_, _, err = root.ReadFile("./dangling-escape.yaml")
	requireInvalidFileRef(t, err, "")
	assert.NotErrorIs(t, err, fs.ErrNotExist)
	assert.NotContains(t, err.Error(), "does-not-exist.yaml")

	createSymlinkOrSkip(t, "loop-b.yaml", filepath.Join(dir, "loop-a.yaml"))
	createSymlinkOrSkip(t, "loop-a.yaml", filepath.Join(dir, "loop-b.yaml"))
	_, _, err = root.ReadFile("./loop-a.yaml")
	requireInvalidFileRef(t, err, "")
}

func TestBudgets_MaxDepthDiamondFanoutFileSizeAndAggregateBytes(t *testing.T) {
	t.Run("max depth 32 allows 32 and rejects 33", func(t *testing.T) {
		dir := t.TempDir()
		writeTextFixture(t, dir, "d32.yaml", "leaf: ok\n")
		for i := 31; i >= 1; i-- {
			writeTextFixture(t, dir, fmt.Sprintf("d%d.yaml", i), fmt.Sprintf("$ref: ./d%d.yaml\n", i+1))
		}

		// Depth 32: cfg -> d1 -> d2 -> ... -> d32 succeeds.
		got, err := Resolve(map[string]any{"$ref": "./d1.yaml"}, dir)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"leaf": "ok"}, got)

		// Depth 33: cfg -> d0 -> d1 -> ... -> d32 fails before opening d32.
		writeTextFixture(t, dir, "d0.yaml", "$ref: ./d1.yaml\n")
		_, err = Resolve(map[string]any{"$ref": "./d0.yaml"}, dir)
		requireInvalidFileRef(t, err, "nesting exceeds 32 levels")
		assert.NotContains(t, err.Error(), dir)

		// Document.Resolve enforces the exact same 32-level include depth as Root.Resolve:
		// d0 (loaded document) -> d1 -> ... -> d32 is 32 $ref hops and succeeds.
		root, openErr := Open(dir)
		require.NoError(t, openErr)
		defer root.Close()

		doc32, loadErr := root.LoadDocument("d0.yaml")
		require.NoError(t, loadErr)
		gotDoc32, resErr := doc32.Resolve()
		require.NoError(t, resErr)
		assert.Equal(t, map[string]any{"leaf": "ok"}, gotDoc32)

		// d_pre (loaded document) -> d0 -> d1 -> ... -> d32 is 33 $ref hops and fails.
		writeTextFixture(t, dir, "d_pre.yaml", "$ref: ./d0.yaml\n")
		doc33, loadErr := root.LoadDocument("d_pre.yaml")
		require.NoError(t, loadErr)
		_, resErr = doc33.Resolve()
		requireInvalidFileRef(t, resErr, "nesting exceeds 32 levels")
	})

	t.Run("duplicate keys and alias amplification bounded by node budget", func(t *testing.T) {
		dir := t.TempDir()
		writeTextFixture(t, dir, "dup.yaml", "secret_key: first\nsecret_key: second\n")
		_, err := Resolve(map[string]any{"$ref": "./dup.yaml"}, dir)
		requireInvalidFileRef(t, err, "not a valid YAML or JSON object at line 2")
		assert.NotContains(t, err.Error(), "secret_key")

		// Build a compact alias bomb (2^12 leaf copies from < 500 bytes of YAML).
		var sb strings.Builder
		sb.WriteString("a0: &a0 [1, 2]\n")
		for i := 1; i <= 12; i++ {
			fmt.Fprintf(&sb, "a%d: &a%d [*a%d, *a%d]\n", i, i, i-1, i-1)
		}
		writeTextFixture(t, dir, "bomb.yaml", sb.String())

		root, openErr := Open(dir)
		require.NoError(t, openErr)
		defer root.Close()
		root.maxDecodedNodes = 256

		_, err = root.Resolve(map[string]any{"$ref": "./bomb.yaml"})
		requireInvalidFileRef(t, err, "complexity budget")
	})

	t.Run("mapping key count cap prevents quadratic yaml/v3 decode", func(t *testing.T) {
		dir := t.TempDir()

		buildMappingYAML := func(prefix string, count int) string {
			var sb strings.Builder
			for i := range count {
				fmt.Fprintf(&sb, "%ssecret_key_%04d: %d\n", prefix, i, i)
			}
			return sb.String()
		}

		// Exact cap (defaultMaxYAMLMappingKeys) succeeds via both LoadDocument and Resolve.
		writeTextFixture(t, dir, "at-cap.yaml", buildMappingYAML("", defaultMaxYAMLMappingKeys))
		// One key over cap fails closed at both root and nested mapping levels without leaking key names.
		writeTextFixture(t, dir, "over-cap.yaml", buildMappingYAML("", defaultMaxYAMLMappingKeys+1))
		writeTextFixture(t, dir, "nested-over-cap.yaml", "nested:\n"+buildMappingYAML("  ", defaultMaxYAMLMappingKeys+1))

		root, openErr := Open(dir)
		require.NoError(t, openErr)
		defer root.Close()

		doc, err := root.LoadDocument("at-cap.yaml")
		require.NoError(t, err)
		assert.Len(t, doc.Raw(), defaultMaxYAMLMappingKeys)

		got, err := root.Resolve(map[string]any{"$ref": "./at-cap.yaml"})
		require.NoError(t, err)
		assert.Len(t, got, defaultMaxYAMLMappingKeys)

		for _, file := range []string{"over-cap.yaml", "nested-over-cap.yaml"} {
			_, err = root.LoadDocument(file)
			requireInvalidFileRef(t, err, "exceeds maximum mapping key count")
			assert.NotContains(t, err.Error(), dir)
			assert.NotContains(t, err.Error(), "secret_key_")

			_, err = root.Resolve(map[string]any{"$ref": "./" + file})
			requireInvalidFileRef(t, err, "exceeds maximum mapping key count")
			assert.NotContains(t, err.Error(), dir)
			assert.NotContains(t, err.Error(), "secret_key_")
		}
	})

	t.Run("cyclic YAML aliases fail immediately without echoing anchor names while DAG reuse succeeds", func(t *testing.T) {
		dir := t.TempDir()

		cyclicCases := []struct {
			name        string
			content     string
			forbidTexts []string
		}{
			{
				name:        "direct sequence self-alias",
				content:     "a: &secret_seq_anchor [*secret_seq_anchor]\n",
				forbidTexts: []string{"secret_seq_anchor"},
			},
			{
				name:        "direct mapping self-alias",
				content:     "a: &secret_map_anchor\n  self: *secret_map_anchor\n",
				forbidTexts: []string{"secret_map_anchor"},
			},
			{
				name:        "mutual alias cycle",
				content:     "a: &secret_a\n  b: &secret_b\n    back: *secret_a\n",
				forbidTexts: []string{"secret_a", "secret_b"},
			},
			{
				name:        "merge key self-alias",
				content:     "a: &secret_merge\n  <<: *secret_merge\n",
				forbidTexts: []string{"secret_merge"},
			},
			{
				name:        "root anchor self-alias",
				content:     "&secret_root\nself: *secret_root\n",
				forbidTexts: []string{"secret_root"},
			},
		}

		for _, tc := range cyclicCases {
			t.Run(tc.name, func(t *testing.T) {
				fileName := strings.ReplaceAll(tc.name, " ", "-") + ".yaml"
				writeTextFixture(t, dir, fileName, tc.content)

				_, err := Resolve(map[string]any{"$ref": "./" + fileName}, dir)
				requireInvalidFileRef(t, err, "cyclic YAML alias")
				assert.NotContains(t, err.Error(), "nesting depth")
				assert.NotContains(t, err.Error(), dir)
				for _, forbidden := range tc.forbidTexts {
					assert.NotContains(t, err.Error(), forbidden)
				}
			})
		}

		// Valid acyclic DAG reuse across sibling and nested anchors must still succeed.
		writeTextFixture(t, dir, "dag.yaml", `
base: &base
  x: 1
mid: &mid
  p: *base
  q: *base
top:
  one: *mid
  two: *mid
`)
		got, err := Resolve(map[string]any{"$ref": "./dag.yaml"}, dir)
		require.NoError(t, err)
		top := requireType[map[string]any](t, got["top"])
		assert.Equal(t, map[string]any{
			"p": map[string]any{"x": 1},
			"q": map[string]any{"x": 1},
		}, top["one"])
		assert.Equal(t, top["one"], top["two"])
	})

	t.Run("diamond DAG fanout stops at maxResolvedRefs", func(t *testing.T) {
		dir := t.TempDir()
		writeTextFixture(t, dir, "l9.yaml", "v: 1\n")
		for i := 8; i >= 0; i-- {
			content := fmt.Sprintf("a:\n  $ref: ./l%d.yaml\nb:\n  $ref: ./l%d.yaml\n", i+1, i+1)
			writeTextFixture(t, dir, fmt.Sprintf("l%d.yaml", i), content)
		}

		// Acyclic depth-9 binary DAG has 1023 total $ref expansions (> default 256).
		_, err := Resolve(map[string]any{"$ref": "./l0.yaml"}, dir)
		requireInvalidFileRef(t, err, "maximum limit of 256")
		assert.NotContains(t, err.Error(), dir)
	})

	t.Run("per-file size cap enforced via internal test seam", func(t *testing.T) {
		dir := t.TempDir()
		okContent := "k: " + strings.Repeat("a", 40) + "\n"
		tooBigContent := "k: " + strings.Repeat("a", 80) + "\n"
		writeTextFixture(t, dir, "ok.yaml", okContent)
		writeTextFixture(t, dir, "big.yaml", tooBigContent)

		root, err := Open(dir)
		require.NoError(t, err)
		defer root.Close()
		root.maxFileBytes = 64

		_, _, err = root.ReadFile("ok.yaml")
		require.NoError(t, err)

		_, _, err = root.ReadFile("big.yaml")
		requireInvalidFileRef(t, err, "exceeds maximum allowed size")

		_, err = root.LoadDocument("big.yaml")
		requireInvalidFileRef(t, err, "exceeds maximum allowed size")

		_, err = root.Resolve(map[string]any{"$ref": "./big.yaml"})
		requireInvalidFileRef(t, err, "exceeds maximum allowed size")
	})

	t.Run("aggregate read bytes cap enforced via internal test seam", func(t *testing.T) {
		dir := t.TempDir()
		chunk := "k: " + strings.Repeat("b", 50) + "\n" // 54 bytes
		writeTextFixture(t, dir, "c1.yaml", chunk)
		writeTextFixture(t, dir, "c2.yaml", chunk)
		writeTextFixture(t, dir, "c3.yaml", chunk)

		root, err := Open(dir)
		require.NoError(t, err)
		defer root.Close()
		root.maxFileBytes = 100
		root.maxTotalReadBytes = 128

		// Two files (108 bytes <= 128) succeed.
		got, err := root.Resolve(map[string]any{
			"one": map[string]any{"$ref": "./c1.yaml"},
			"two": map[string]any{"$ref": "./c2.yaml"},
		})
		require.NoError(t, err)
		assert.Contains(t, got, "one")
		assert.Contains(t, got, "two")

		// Three files (162 bytes > 128) exceed the aggregate budget.
		_, err = root.Resolve(map[string]any{
			"one":   map[string]any{"$ref": "./c1.yaml"},
			"two":   map[string]any{"$ref": "./c2.yaml"},
			"three": map[string]any{"$ref": "./c3.yaml"},
		})
		requireInvalidFileRef(t, err, "aggregate read size exceeds maximum allowed budget")
	})
}

func TestWindows_PathFormsReservedDevicesAndADS(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific path semantics")
	}

	dir := t.TempDir()
	writeTextFixture(t, dir, "agents/a.yaml", "name: a\n")
	vol := filepath.VolumeName(dir)
	require.NotEmpty(t, vol)

	root, err := Open(dir)
	require.NoError(t, err)
	defer root.Close()

	blocked := []struct {
		name       string
		path       string
		wantSubstr string
	}{
		{name: "drive-relative", path: vol + `agents\a.yaml`, wantSubstr: "drive-relative"},
		{name: "backslash root-relative", path: `\agents\a.yaml`, wantSubstr: "root-relative"},
		{name: "slash root-relative", path: `/agents/a.yaml`, wantSubstr: "root-relative"},
		{name: "win32 device prefix", path: `\\.\` + filepath.Join(dir, "agents", "a.yaml"), wantSubstr: "Windows device"},
		{name: "win32 verbatim prefix", path: `\\?\` + filepath.Join(dir, "agents", "a.yaml"), wantSubstr: "Windows device"},
		{name: "slash device prefix", path: `//./agents/a.yaml`, wantSubstr: "remote includes"},
		{name: "slash verbatim prefix", path: `//?/agents/a.yaml`, wantSubstr: "remote includes"},
		{name: "NT namespace prefix", path: `\??\` + filepath.Join(dir, "agents", "a.yaml"), wantSubstr: "Windows device"},
		{name: "reserved device NUL", path: "NUL", wantSubstr: "project root"},
		{name: "reserved device CON in subdir", path: `agents\CON`, wantSubstr: "project root"},
		{name: "reserved device COM1", path: "COM1", wantSubstr: "project root"},
		{name: "relative ADS", path: "agents/a.yaml:stream", wantSubstr: "alternate data stream"},
		{name: "relative ADS $DATA", path: "agents/a.yaml:hidden:$DATA", wantSubstr: "alternate data stream"},
		{
			name:       "absolute ADS",
			path:       filepath.Join(dir, "agents", "a.yaml") + ":stream",
			wantSubstr: "alternate data stream",
		},
		{name: "cleaned-away ADS segment", path: `agents\dir:stream\..\a.yaml`, wantSubstr: "alternate data stream"},
		{name: "trailing backslash dot on file", path: `agents\a.yaml\.`, wantSubstr: "not a directory"},
	}

	for _, tc := range blocked {
		t.Run(tc.name, func(t *testing.T) {
			_, _, readErr := root.ReadFile(tc.path)
			requireInvalidFileRef(t, readErr, tc.wantSubstr)
			assert.NotErrorIs(t, readErr, fs.ErrNotExist)
			assert.NotContains(t, readErr.Error(), dir)

			_, resErr := root.Resolve(map[string]any{"$ref": tc.path})
			requireInvalidFileRef(t, resErr, tc.wantSubstr)
			assert.NotErrorIs(t, resErr, fs.ErrNotExist)
			assert.NotContains(t, resErr.Error(), dir)
		})
	}

	// Verify rebasePath leaves Windows drive-relative and root-relative paths unchanged.
	assert.Equal(t, vol+`prompts\p.md`, rebasePath(vol+`prompts\p.md`, "agents"))
	assert.Equal(t, `\prompts\p.md`, rebasePath(`\prompts\p.md`, "agents"))
	assert.Equal(t, `/prompts/p.md`, rebasePath(`/prompts/p.md`, "agents"))
	assert.Equal(t, "prompts/p.md", rebasePath(`..\prompts\p.md`, "agents"))
}

func TestWindows_NTFSJunctionRootsAncestorsAndEscapes(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific NTFS junction semantics")
	}

	parent := t.TempDir()
	realWorkspace := filepath.Join(parent, "real-workspace")
	realProject := filepath.Join(realWorkspace, "project")
	outsideDir := filepath.Join(parent, "outside")
	require.NoError(t, os.MkdirAll(realProject, 0o700))
	require.NoError(t, os.MkdirAll(outsideDir, 0o700))

	writeTextFixture(t, realProject, "agents/a.yaml", "name: junction-ok\nproject: ../src/a\n")
	writeTextFixture(t, outsideDir, "secret.yaml", "name: outside-secret\n")

	makeJunction := func(linkPath, targetPath string) {
		t.Helper()
		// #nosec G204 -- test invokes cmd mklink /J on t.TempDir() paths only.
		cmd := exec.Command("cmd", "/c", "mklink", "/J", linkPath, targetPath)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "mklink /J failed: %s", string(out))
	}

	// Case 1: NTFS directory junction as an ancestor of projectRoot.
	ancestorJunction := filepath.Join(parent, "workspace-junction")
	makeJunction(ancestorJunction, realWorkspace)
	ancestorProject := filepath.Join(ancestorJunction, "project")

	rootViaAncestor, err := Open(ancestorProject)
	require.NoError(t, err)
	defer rootViaAncestor.Close()

	for _, refPath := range []string{
		"./agents/a.yaml",
		filepath.Join(ancestorProject, "agents", "a.yaml"),
		filepath.Join(realProject, "agents", "a.yaml"),
	} {
		resolved, resErr := rootViaAncestor.Resolve(map[string]any{"$ref": refPath})
		require.NoError(t, resErr, "expected %q to succeed under junction ancestor", refPath)
		assert.Equal(t, "junction-ok", resolved["name"])
		assert.Equal(t, "src/a", resolved["project"])
	}

	// Case 2: projectRoot itself is an NTFS directory junction, and verbatim \\?\ root path.
	projectJunction := filepath.Join(parent, "project-junction")
	makeJunction(projectJunction, realProject)

	for _, openPath := range []string{projectJunction, `\\?\` + realProject} {
		root, openErr := Open(openPath)
		require.NoError(t, openErr)
		resolved, resErr := root.Resolve(map[string]any{"$ref": filepath.Join(realProject, "agents", "a.yaml")})
		require.NoError(t, resErr)
		assert.Equal(t, "junction-ok", resolved["name"])
		require.NoError(t, root.Close())
	}

	// Case 3: Escaping NTFS junction inside projectRoot must be blocked by os.Root.
	escapeJunction := filepath.Join(realProject, "agents", "escape-junction")
	makeJunction(escapeJunction, outsideDir)

	_, _, err = rootViaAncestor.ReadFile("./agents/escape-junction/secret.yaml")
	requireInvalidFileRef(t, err, "")
	assert.NotContains(t, err.Error(), parent)
	assert.NotContains(t, err.Error(), "outside-secret")
}
