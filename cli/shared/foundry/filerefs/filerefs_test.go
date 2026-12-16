// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package filerefs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/azure/azure-dev/cli/shared/foundry/ferrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func writeFixture(t *testing.T, dir, rel string, content []byte) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o700))
	require.NoError(t, os.WriteFile(full, content, 0o600))
}

func writeTextFixture(t *testing.T, dir, rel, content string) {
	t.Helper()
	writeFixture(t, dir, rel, []byte(content))
}

func parseYAMLMap(t *testing.T, content string) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(content), &out))
	return out
}

func requireInvalidFileRef(t *testing.T, err error, substr string) *ferrors.Error {
	t.Helper()
	require.Error(t, err)
	ferr, ok := errors.AsType[*ferrors.Error](err)
	require.True(t, ok, "expected *ferrors.Error, got %T: %v", err, err)
	assert.Equal(t, ferrors.CodeInvalidFileRef, ferr.Code)
	assert.Equal(t, ferrors.CategoryValidation, ferr.Category)
	if substr != "" {
		assert.Contains(t, ferr.Error(), substr)
	}
	return ferr
}

func requireInvalidFileRefInternal(t *testing.T, err error, substr string) *ferrors.Error {
	t.Helper()
	require.Error(t, err)
	ferr, ok := errors.AsType[*ferrors.Error](err)
	require.True(t, ok, "expected *ferrors.Error, got %T: %v", err, err)
	assert.Equal(t, ferrors.CodeInvalidFileRef, ferr.Code)
	assert.Equal(t, ferrors.CategoryInternal, ferr.Category)
	if substr != "" {
		assert.Contains(t, ferr.Error(), substr)
	}
	return ferr
}

func requireType[T any](t *testing.T, v any) T {
	t.Helper()
	typed, ok := v.(T)
	require.True(t, ok, "expected %T, got %T (%#v)", *new(T), v, v)
	return typed
}

func TestResolve_NilAndInlineWithEmptyRoot(t *testing.T) {
	gotNil, err := Resolve(nil, "")
	require.NoError(t, err)
	assert.Nil(t, gotNil)

	gotNilWithDir, err := Resolve(nil, t.TempDir())
	require.NoError(t, err)
	assert.Nil(t, gotNilWithDir)

	cfg := parseYAMLMap(t, `
endpoint: https://my-account.services.ai.azure.com/api/projects/my-project
agents:
  - name: a
    kind: hosted
    project: src/a
  - name: b
    kind: prompt
    instructions: prompts/b.md
`)
	want := parseYAMLMap(t, `
endpoint: https://my-account.services.ai.azure.com/api/projects/my-project
agents:
  - name: a
    kind: hosted
    project: src/a
  - name: b
    kind: prompt
    instructions: prompts/b.md
`)

	// Inline-only configs must perform zero filesystem I/O and succeed even with empty
	// or nonexistent projectRoot values.
	for _, root := range []string{"", filepath.Join(t.TempDir(), "does-not-exist")} {
		got, err := Resolve(cfg, root, WithPathKeys("source"))
		require.NoError(t, err)
		assert.Equal(t, want, got)

		// Mutating the resolved result must not alias the caller's input map.
		got["endpoint"] = "mutated"
		gotAgents := requireType[[]any](t, got["agents"])
		require.NotEmpty(t, gotAgents)
		requireType[map[string]any](t, gotAgents[0])["name"] = "mutated"
		assert.Equal(t, want, cfg)
	}
}

func TestResolve_RelativeAbsoluteAndWhitespaceRefs(t *testing.T) {
	root := t.TempDir()
	writeTextFixture(t, root, "agents/support-agent.yaml", `
name: support-agent
kind: hosted
project: ../src/support-agent
docker:
  path: Dockerfile
`)
	writeTextFixture(t, root, "agents/trimmed.yaml", `
name: trimmed
kind: hosted
project: ../src/trimmed
`)
	writeTextFixture(t, root, "agents/abs.yaml", `
name: abs
kind: prompt
instructions: hi there
`)

	absSlash := filepath.ToSlash(filepath.Join(root, "agents", "abs.yaml"))
	absNative := filepath.Join(root, "agents", "abs.yaml")

	cfg := map[string]any{
		"agents": []any{
			map[string]any{"$ref": "./agents/support-agent.yaml"},
			map[string]any{"$ref": "  ./agents/trimmed.yaml  "},
			map[string]any{"$ref": absSlash},
			map[string]any{"$ref": absNative},
		},
	}

	got, err := Resolve(cfg, root)
	require.NoError(t, err)

	want := parseYAMLMap(t, `
agents:
  - name: support-agent
    kind: hosted
    project: src/support-agent
    docker:
      path: Dockerfile
  - name: trimmed
    kind: hosted
    project: src/trimmed
  - name: abs
    kind: prompt
    instructions: hi there
  - name: abs
    kind: prompt
    instructions: hi there
`)
	assert.Equal(t, want, got)
}

func TestResolve_JSONYAMLUTF8BOMEmptyObjectAndAliases(t *testing.T) {
	root := t.TempDir()
	writeTextFixture(t, root, "a.json", `{"name":"json-agent","kind":"prompt","instructions":"hello"}`)
	writeFixture(t, root, "bom.json", append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"name":"bom-json"}`)...))
	writeFixture(t, root, "bom.yaml", append([]byte{0xEF, 0xBB, 0xBF}, []byte("name: bom-yaml\n")...))
	writeTextFixture(t, root, "empty.yaml", `{}`)
	writeTextFixture(t, root, "aliases.yaml",
		"name: &name first\nalias: *name\ncount: 2\nenabled: true\n"+
			"items: [one, two]\noptional: null\n...\n# trailing comment\n")

	cfg := map[string]any{
		"items": []any{
			map[string]any{"$ref": "./a.json"},
			map[string]any{"$ref": "./bom.json"},
			map[string]any{"$ref": "./bom.yaml"},
			map[string]any{"$ref": "./empty.yaml"},
			map[string]any{"$ref": "./aliases.yaml"},
		},
	}

	got, err := Resolve(cfg, root)
	require.NoError(t, err)

	items, ok := got["items"].([]any)
	require.True(t, ok)
	require.Len(t, items, 5)
	assert.Equal(t, map[string]any{"name": "json-agent", "kind": "prompt", "instructions": "hello"}, items[0])
	assert.Equal(t, map[string]any{"name": "bom-json"}, items[1])
	assert.Equal(t, map[string]any{"name": "bom-yaml"}, items[2])
	assert.Equal(t, map[string]any{}, items[3])
	assert.Equal(t, map[string]any{
		"name":     "first",
		"alias":    "first",
		"count":    2,
		"enabled":  true,
		"items":    []any{"one", "two"},
		"optional": nil,
	}, items[4])
}

func TestResolve_ShallowOverlayAndDirectiveDirectoryRebasing(t *testing.T) {
	root := t.TempDir()
	writeTextFixture(t, root, "base/agent.yaml", `
name: base
kind: hosted
project: ../src/base
protocols:
  - protocol: responses
    version: "1.0.0"
env:
  A: "1"
  B: "2"
`)
	writeTextFixture(t, root, "agents/local-skill.yaml", `
name: local-skill
instructions: ../prompts/local.md
`)
	writeTextFixture(t, root, "agents/derived.yaml", `
$ref: ../base/agent.yaml
name: derived
project: ../src/derived
skill:
  $ref: ./local-skill.yaml
env:
  C: "3"
protocols:
  - protocol: a2a
    version: "2.0.0"
extra: true
`)

	cfg := parseYAMLMap(t, `
$ref: ./agents/derived.yaml
topOverride: true
`)

	got, err := Resolve(cfg, root)
	require.NoError(t, err)

	want := parseYAMLMap(t, `
name: derived
kind: hosted
project: src/derived
skill:
  name: local-skill
  instructions: prompts/local.md
protocols:
  - protocol: a2a
    version: "2.0.0"
env:
  C: "3"
extra: true
topOverride: true
`)
	assert.Equal(t, want, got)
}

func TestResolve_NestedIncludeAndDiamondReuse(t *testing.T) {
	root := t.TempDir()
	writeTextFixture(t, root, "shared/skill.yaml", `
name: shared
instructions: ../prompts/shared.md
`)
	writeTextFixture(t, root, "agents/a.yaml", `
name: a
kind: hosted
project: ../src/a
skill:
  $ref: ../shared/skill.yaml
`)
	writeTextFixture(t, root, "agents/b.yaml", `
name: b
kind: hosted
project: ../src/b
skill:
  $ref: ../shared/skill.yaml
`)

	cfg := parseYAMLMap(t, `
agents:
  - $ref: ./agents/a.yaml
  - $ref: ./agents/b.yaml
`)

	got, err := Resolve(cfg, root)
	require.NoError(t, err)

	want := parseYAMLMap(t, `
agents:
  - name: a
    kind: hosted
    project: src/a
    skill:
      name: shared
      instructions: prompts/shared.md
  - name: b
    kind: hosted
    project: src/b
    skill:
      name: shared
      instructions: prompts/shared.md
`)
	assert.Equal(t, want, got)
}

func TestResolve_PathKeysAndInstructionsPrecedence(t *testing.T) {
	root := t.TempDir()
	writeTextFixture(t, root, "a/b/inner.yaml", `
name: quality
project: ../../src/quality
instructions: ../../prompts/quality.TXT
source: ./rubric.json
external: https://example.com/rubric.json
parentOut: ../../../outside.md
untouched: ./keep-me.json
`)
	writeTextFixture(t, root, "a/outer.yaml", `
$ref: ./b/inner.yaml
`)
	writeTextFixture(t, root, "skills/prose.yaml", `
name: prose
instructions: |
  Review the code carefully.
  Do not treat this prose as a path even if it ends with notes.md
`)
	writeTextFixture(t, root, "skills/inline-one-line.yaml", `
name: one-line
instructions: Keep responses brief and accurate.
`)

	cfg := parseYAMLMap(t, `
inlineSource: ./stay-as-written.json
evaluators:
  - $ref: ./a/outer.yaml
skills:
  - $ref: ./skills/prose.yaml
  - $ref: ./skills/inline-one-line.yaml
`)

	// Passing "instructions" to WithPathKeys must NOT override the built-in single-line
	// .md/.txt heuristic, so inline instruction prose remains untouched.
	got, err := Resolve(
		cfg,
		root,
		nil,
		WithPathKeys("", "source", "external", "parentOut", "instructions"),
	)
	require.NoError(t, err)

	assert.Equal(t, "./stay-as-written.json", got["inlineSource"])

	evals := requireType[[]any](t, got["evaluators"])
	require.Len(t, evals, 1)
	eval0 := requireType[map[string]any](t, evals[0])
	assert.Equal(t, "src/quality", eval0["project"])
	assert.Equal(t, "prompts/quality.TXT", eval0["instructions"])
	assert.Equal(t, "a/b/rubric.json", eval0["source"])
	assert.Equal(t, "https://example.com/rubric.json", eval0["external"])
	assert.Equal(t, "../outside.md", eval0["parentOut"])
	assert.Equal(t, "./keep-me.json", eval0["untouched"])

	skills := requireType[[]any](t, got["skills"])
	require.Len(t, skills, 2)
	prose := requireType[map[string]any](t, skills[0])
	assert.Contains(t, prose["instructions"], "Review the code carefully.")
	oneLine := requireType[map[string]any](t, skills[1])
	assert.Equal(t, "Keep responses brief and accurate.", oneLine["instructions"])
}

func TestDocument_PathRawImmutabilityAndResolve(t *testing.T) {
	dir := t.TempDir()
	writeTextFixture(t, dir, "shared/base.yaml", `
base: true
source: ./base.json
`)
	writeTextFixture(t, dir, "agents/entry.yaml", `
name: entry
project: ../src/entry
source: ./entry.json
nested:
  $ref: ../shared/base.yaml
items:
  - label: one
nonStringMap:
  1: alpha
`)
	writeTextFixture(t, dir, "root-doc.yaml", `
name: root
project: ./src/root
`)

	root, err := Open(dir)
	require.NoError(t, err)
	defer root.Close()

	doc, err := root.LoadDocument("./agents/entry.yaml")
	require.NoError(t, err)
	assert.Equal(t, "agents/entry.yaml", doc.Path())

	raw1 := doc.Raw()
	assert.Equal(t, "../src/entry", raw1["project"])
	assert.Equal(t, "./entry.json", raw1["source"])

	// Mutate every container returned by Raw(), including nested map[string]any,
	// map[any]any, and []any, and verify the Document remains unchanged.
	raw1["name"] = "tampered"
	requireType[map[string]any](t, raw1["nested"])["$ref"] = "./tampered.yaml"
	raw1Items := requireType[[]any](t, raw1["items"])
	require.NotEmpty(t, raw1Items)
	requireType[map[string]any](t, raw1Items[0])["label"] = "tampered"
	switch nonStr := raw1["nonStringMap"].(type) {
	case map[any]any:
		nonStr[1] = "tampered"
	case map[string]any:
		nonStr["1"] = "tampered"
	default:
		t.Fatalf("unexpected nonStringMap type %T", nonStr)
	}

	raw2 := doc.Raw()
	assert.Equal(t, "entry", raw2["name"])
	assert.Equal(t, "../shared/base.yaml", requireType[map[string]any](t, raw2["nested"])["$ref"])
	raw2Items := requireType[[]any](t, raw2["items"])
	require.NotEmpty(t, raw2Items)
	assert.Equal(t, "one", requireType[map[string]any](t, raw2Items[0])["label"])
	assert.Equal(t, "alpha", requireType[map[any]any](t, raw2["nonStringMap"])[1])

	resolvedDefault, err := doc.Resolve()
	require.NoError(t, err)
	assert.Equal(t, "src/entry", resolvedDefault["project"])
	assert.Equal(t, "./entry.json", resolvedDefault["source"])
	assert.Equal(t, "./base.json", requireType[map[string]any](t, resolvedDefault["nested"])["source"])

	// Mutating a map[any]any returned by Document.Resolve() must not mutate subsequent Document.Raw() calls.
	requireType[map[any]any](t, resolvedDefault["nonStringMap"])[1] = "tampered-via-resolve"
	assert.Equal(t, "alpha", requireType[map[any]any](t, doc.Raw()["nonStringMap"])[1])

	resolvedWithSource, err := doc.Resolve(WithPathKeys("source"))
	require.NoError(t, err)
	assert.Equal(t, "agents/entry.json", resolvedWithSource["source"])
	assert.Equal(t, "shared/base.json", requireType[map[string]any](t, resolvedWithSource["nested"])["source"])

	// Root-level documents leave inline paths anchored at the root unchanged.
	rootDoc, err := root.LoadDocument("root-doc.yaml")
	require.NoError(t, err)
	assert.Equal(t, "root-doc.yaml", rootDoc.Path())
	rootResolved, err := rootDoc.Resolve()
	require.NoError(t, err)
	assert.Equal(t, "./src/root", rootResolved["project"])

	// Nil and zero-value Document methods fail closed with CategoryInternal without panicking.
	var nilDoc *Document
	assert.Empty(t, nilDoc.Path())
	assert.Nil(t, nilDoc.Raw())
	_, err = nilDoc.Resolve()
	requireInvalidFileRefInternal(t, err, "document is nil")

	var zeroDoc Document
	assert.Empty(t, zeroDoc.Path())
	assert.Nil(t, zeroDoc.Raw())
	_, err = zeroDoc.Resolve()
	requireInvalidFileRefInternal(t, err, "project root is not open")
}

func TestResolve_WhitespaceRebasing(t *testing.T) {
	dir := t.TempDir()
	writeTextFixture(t, dir, "agents/base.yaml", `
name: base
project: "  ../src/base  "
instructions: "  https://example.com/guide.md  "
blankProject: "   "
absInstr: "  /abs/prompt.md  "
`)

	got, err := Resolve(map[string]any{
		"item": map[string]any{
			"$ref": "./agents/base.yaml",
			"name": "overridden",
		},
	}, dir, WithPathKeys("blankProject"))
	require.NoError(t, err)
	item := requireType[map[string]any](t, got["item"])
	assert.Equal(t, "overridden", item["name"])
	assert.Equal(t, "src/base", item["project"])
	assert.Equal(t, "  https://example.com/guide.md  ", item["instructions"])
	assert.Equal(t, "   ", item["blankProject"])
	assert.Equal(t, "  /abs/prompt.md  ", item["absInstr"])
}

func TestResolve_NestedMapAnyAny(t *testing.T) {
	dir := t.TempDir()
	writeTextFixture(t, dir, "agents/base.yaml", `
name: base
project: ../src/base
`)
	writeTextFixture(t, dir, "agents/mixed-ref.yaml", `
nested:
  $ref: ./base.yaml
  1: numeric-sibling
`)
	writeTextFixture(t, dir, "agents/mixed-nonref.yaml", `
nested:
  1: alpha
  2:
    $ref: ./base.yaml
  project: ../src/from-mixed
  child:
    $ref: ./base.yaml
`)
	writeTextFixture(t, dir, "agents/mixed-invalid-child.yaml", `
nested:
  1: alpha
  child:
    $ref: https://user:supersecret@private.example.com/a.yaml
`)

	// Pure-string map[any]any containing $ref resolves and overlays sibling keys.
	callerAny := map[any]any{1: "orig"}
	var nilAnyMap map[any]any
	got, err := Resolve(map[string]any{
		"item": map[any]any{
			"$ref": "./agents/base.yaml",
			"name": "overridden",
		},
		"keep":   callerAny,
		"nilAny": nilAnyMap,
	}, dir)
	require.NoError(t, err)
	item := requireType[map[string]any](t, got["item"])
	assert.Equal(t, "overridden", item["name"])
	assert.Equal(t, "src/base", item["project"])
	assert.Nil(t, requireType[map[any]any](t, got["nilAny"]))

	// Mutating the resolved map[any]any must not alias the caller's input map.
	requireType[map[any]any](t, got["keep"])[1] = "mutated"
	assert.Equal(t, "orig", callerAny[1])

	// Mixed non-string sibling keys on a $ref object fail explicitly instead of silently skipping $ref.
	_, err = Resolve(map[string]any{"$ref": "./agents/mixed-ref.yaml"}, dir)
	requireInvalidFileRef(t, err, "$ref object keys must be strings")

	// Non-$ref map[any]any resolves nested $ref children (under string and non-string keys) and rebases path keys.
	mixedGot, err := Resolve(map[string]any{"$ref": "./agents/mixed-nonref.yaml"}, dir)
	require.NoError(t, err)
	nested := requireType[map[any]any](t, mixedGot["nested"])
	assert.Equal(t, "alpha", nested[1])
	assert.Equal(t, "src/from-mixed", nested["project"])
	assert.Equal(t, "base", requireType[map[string]any](t, nested["child"])["name"])
	assert.Equal(t, "src/base", requireType[map[string]any](t, nested["child"])["project"])
	assert.Equal(t, "base", requireType[map[string]any](t, nested[2])["name"])

	// Invalid/remote $ref nested inside a map[any]any is validated and credentials are redacted.
	_, err = Resolve(map[string]any{"$ref": "./agents/mixed-invalid-child.yaml"}, dir)
	requireInvalidFileRef(t, err, "remote includes are not supported")
	assert.NotContains(t, err.Error(), "supersecret")
	assert.NotContains(t, err.Error(), "private.example.com")
}

func TestReadFile_PreservesRawBytesAndUTF8BOM(t *testing.T) {
	dir := t.TempDir()
	rawBytes := append([]byte{0xEF, 0xBB, 0xBF}, []byte("name: bom-preserved\r\n")...)
	writeFixture(t, dir, "agents/bom.yaml", rawBytes)

	root, err := Open(dir)
	require.NoError(t, err)
	defer root.Close()

	data, relPath, err := root.ReadFile("./agents/bom.yaml")
	require.NoError(t, err)
	assert.Equal(t, "agents/bom.yaml", relPath)
	assert.Equal(t, rawBytes, data)

	absData, absRelPath, err := root.ReadFile(filepath.Join(dir, "agents", "bom.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "agents/bom.yaml", absRelPath)
	assert.Equal(t, rawBytes, absData)
}

func TestRoot_ReuseNilZeroCloseIdempotentAndConcurrentAccess(t *testing.T) {
	var nilRoot *Root
	require.NoError(t, nilRoot.Close())
	_, _, err := nilRoot.ReadFile("a.yaml")
	requireInvalidFileRefInternal(t, err, "project root is not open")
	_, err = nilRoot.LoadDocument("a.yaml")
	requireInvalidFileRefInternal(t, err, "project root is not open")
	_, err = nilRoot.Resolve(map[string]any{"a": 1})
	requireInvalidFileRefInternal(t, err, "project root is not open")

	var zeroRoot Root
	require.NoError(t, zeroRoot.Close())
	_, _, err = zeroRoot.ReadFile("a.yaml")
	requireInvalidFileRefInternal(t, err, "project root is closed")

	var unclosedZeroRoot Root
	_, _, err = unclosedZeroRoot.ReadFile("a.yaml")
	requireInvalidFileRefInternal(t, err, "project root is not open")
	_, err = unclosedZeroRoot.LoadDocument("a.yaml")
	requireInvalidFileRefInternal(t, err, "project root is not open")
	_, err = unclosedZeroRoot.Resolve(map[string]any{"a": 1})
	requireInvalidFileRefInternal(t, err, "project root is not open")

	dir := t.TempDir()
	writeTextFixture(t, dir, "agents/a.yaml", "name: a\nproject: ../src/a\n")

	root, err := Open(dir)
	require.NoError(t, err)

	gotNil, err := root.Resolve(nil)
	require.NoError(t, err)
	assert.Nil(t, gotNil)

	// Concurrent reads and resolutions on a shared Root must succeed race-free.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 10 {
				data, rel, readErr := root.ReadFile("./agents/a.yaml")
				if assert.NoError(t, readErr) {
					assert.Equal(t, "agents/a.yaml", rel)
					assert.Contains(t, string(data), "name: a")
				}
				doc, loadErr := root.LoadDocument("agents/a.yaml")
				if assert.NoError(t, loadErr) {
					resolved, resErr := doc.Resolve()
					if assert.NoError(t, resErr) {
						assert.Equal(t, "src/a", resolved["project"])
					}
				}
				resolved, resErr := root.Resolve(map[string]any{"$ref": "./agents/a.yaml"})
				if assert.NoError(t, resErr) {
					assert.Equal(t, "src/a", resolved["project"])
				}
			}
		})
	}
	wg.Wait()

	doc, err := root.LoadDocument("agents/a.yaml")
	require.NoError(t, err)

	// Concurrent Close with in-flight operations must either succeed or fail with fs.ErrClosed.
	var closeWG sync.WaitGroup
	for range 4 {
		closeWG.Go(func() {
			for range 20 {
				if _, _, readErr := root.ReadFile("agents/a.yaml"); readErr != nil {
					assert.ErrorIs(t, readErr, fs.ErrClosed)
				}
				if _, loadErr := root.LoadDocument("agents/a.yaml"); loadErr != nil {
					assert.ErrorIs(t, loadErr, fs.ErrClosed)
				}
				if _, resErr := root.Resolve(map[string]any{"$ref": "./agents/a.yaml"}); resErr != nil {
					assert.ErrorIs(t, resErr, fs.ErrClosed)
				}
				if _, docErr := doc.Resolve(); docErr != nil {
					assert.ErrorIs(t, docErr, fs.ErrClosed)
				}
			}
		})
	}
	require.NoError(t, root.Close())
	require.NoError(t, root.Close()) // idempotent
	closeWG.Wait()
}
