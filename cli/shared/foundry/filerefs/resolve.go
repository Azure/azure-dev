// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package filerefs

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/azure/azure-dev/cli/shared/foundry/ferrors"
)

// Option configures how $ref resolution rebases path-bearing fields.
type Option func(*resolveOptions)

type resolveOptions struct {
	pathKeys map[string]bool
}

// WithPathKeys declares additional mapping keys whose non-empty relative string values are
// filesystem paths to rebase when loaded from a referenced file.
//
// Built-in path keys ("project" and path-like "instructions") are always handled by default.
// Passing "instructions" to WithPathKeys preserves the built-in single-line .md/.txt heuristic
// so inline instruction prose is never modified.
func WithPathKeys(keys ...string) Option {
	return func(o *resolveOptions) {
		for _, key := range keys {
			if key == "" {
				continue
			}
			if o.pathKeys == nil {
				o.pathKeys = map[string]bool{}
			}
			o.pathKeys[key] = true
		}
	}
}

func buildResolveOptions(opts []Option) *resolveOptions {
	resolved := &resolveOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(resolved)
		}
	}
	return resolved
}

// Resolve resolves $ref file includes within cfg using projectRoot as the handle-confined
// project directory.
//
// If cfg is nil, Resolve returns (nil, nil). Inline configurations without $ref directives
// perform no filesystem I/O and succeed even when projectRoot is empty. When a valid local
// $ref is reached, Resolve lazily opens a confined Root for projectRoot and closes it before
// returning.
func Resolve(cfg map[string]any, projectRoot string, opts ...Option) (map[string]any, error) {
	if cfg == nil {
		return nil, nil
	}

	res := newResolver(nil, projectRoot, buildResolveOptions(opts))
	defer res.close()

	return res.resolveMap(cfg, ".", nil, 0, 0)
}

// Resolve expands $ref file includes within cfg relative to this Root.
//
// Cycle detection tracks active ancestor files by handle-derived os.FileInfo identity via
// os.SameFile, rejecting re-entry into the same underlying file even through a symbolic link
// or alternate lexical path.
func (r *Root) Resolve(cfg map[string]any, opts ...Option) (map[string]any, error) {
	if r == nil {
		return nil, nilRootError()
	}
	if r.closed.Load() {
		return nil, closedRootError()
	}
	if r.osRoot == nil {
		return nil, nilRootError()
	}
	if cfg == nil {
		return nil, nil
	}

	res := newResolver(r, "", buildResolveOptions(opts))
	return res.resolveMap(cfg, ".", nil, 0, 0)
}

// Resolve expands $ref file includes within this Document relative to its directory inside
// its owning Root, rebasing relative path-bearing fields to the project root.
//
// Cycle detection seeds the active ancestor chain with this document's handle-derived
// os.FileInfo identity via os.SameFile, rejecting direct, indirect, or symlink-aliased cycles
// back to the same underlying file.
func (d *Document) Resolve(opts ...Option) (map[string]any, error) {
	if d == nil {
		return nil, ferrors.InvalidFileRefInternal("document is nil")
	}
	if d.root == nil {
		return nil, nilRootError()
	}
	if d.root.closed.Load() {
		return nil, closedRootError()
	}
	if d.root.osRoot == nil {
		return nil, nilRootError()
	}

	res := newResolver(d.root, "", buildResolveOptions(opts))
	return res.resolveMap(d.raw, filepath.Dir(d.relOS), []os.FileInfo{d.info}, 0, 0)
}

type resolver struct {
	root             *Root
	ownedRoot        bool
	projectRoot      string
	opts             *resolveOptions
	resolvedRefs     int
	totalReadBytes   int64
	remainingNodes   int
	activeContainers map[uintptr]struct{}
}

func newResolver(root *Root, projectRoot string, opts *resolveOptions) *resolver {
	nodeBudget := defaultMaxDecodedNodes
	if root != nil && root.maxDecodedNodes > 0 {
		nodeBudget = root.maxDecodedNodes
	}
	return &resolver{
		root:             root,
		projectRoot:      projectRoot,
		opts:             opts,
		remainingNodes:   nodeBudget,
		activeContainers: map[uintptr]struct{}{},
	}
}

func (res *resolver) ensureRoot() (*Root, error) {
	if res.root != nil {
		if res.root.closed.Load() {
			return nil, closedRootError()
		}
		if res.root.osRoot == nil {
			return nil, nilRootError()
		}
		return res.root, nil
	}

	root, err := Open(res.projectRoot)
	if err != nil {
		return nil, err
	}
	res.root = root
	res.ownedRoot = true
	if root.maxDecodedNodes > 0 && root.maxDecodedNodes < res.remainingNodes {
		res.remainingNodes = root.maxDecodedNodes
	}
	return root, nil
}

func (res *resolver) close() {
	if res.ownedRoot && res.root != nil {
		_ = res.root.Close()
		res.root = nil
		res.ownedRoot = false
	}
}

func (res *resolver) enterContainer(ptr uintptr, containerDepth int) (func(), error) {
	if containerDepth > defaultMaxYAMLDepth {
		return nil, ferrors.InvalidFileRefValidation(
			fmt.Sprintf("configuration nesting exceeds maximum depth of %d", defaultMaxYAMLDepth),
			"Reduce nesting depth in the configuration.",
		)
	}
	if ptr != 0 {
		if _, active := res.activeContainers[ptr]; active {
			return nil, ferrors.InvalidFileRefValidation(
				"cyclic in-memory configuration container detected",
				"Remove circular references from the configuration structure.",
			)
		}
		res.activeContainers[ptr] = struct{}{}
	}
	return func() {
		if ptr != 0 {
			delete(res.activeContainers, ptr)
		}
	}, nil
}

func (res *resolver) consumeEntryBudget() error {
	res.remainingNodes--
	if res.remainingNodes < 0 {
		return ferrors.InvalidFileRefValidation(
			"configuration resolution exceeds maximum allowed complexity budget",
			"Reduce the total number of entries or $ref expansions in the configuration.",
		)
	}
	return nil
}

func (res *resolver) resolveMap(
	m map[string]any,
	baseRelDir string,
	chain []os.FileInfo,
	refDepth int,
	containerDepth int,
) (map[string]any, error) {
	out, err := res.resolveValue(m, baseRelDir, chain, refDepth, containerDepth)
	if err != nil {
		return nil, err
	}
	mapped, ok := out.(map[string]any)
	if !ok {
		return nil, ferrors.InvalidFileRefInternal("resolved configuration is not a mapping")
	}
	return mapped, nil
}

func (res *resolver) resolveValue(
	v any,
	baseRelDir string,
	chain []os.FileInfo,
	refDepth int,
	containerDepth int,
) (any, error) {
	if err := res.consumeEntryBudget(); err != nil {
		return nil, err
	}

	switch typed := v.(type) {
	case map[string]any:
		if typed == nil {
			return map[string]any(nil), nil
		}
		leave, err := res.enterContainer(reflect.ValueOf(typed).Pointer(), containerDepth)
		if err != nil {
			return nil, err
		}
		defer leave()

		if _, isRef := typed[refKey]; isRef {
			return res.resolveRef(typed, baseRelDir, chain, refDepth, containerDepth)
		}

		out := make(map[string]any, len(typed))
		for _, key := range slices.Sorted(maps.Keys(typed)) {
			resolvedChild, err := res.resolveMapEntry(
				key,
				typed[key],
				baseRelDir,
				chain,
				refDepth,
				containerDepth+1,
			)
			if err != nil {
				return nil, err
			}
			out[key] = resolvedChild
		}
		return out, nil
	case map[any]any:
		if typed == nil {
			return map[any]any(nil), nil
		}
		leave, err := res.enterContainer(reflect.ValueOf(typed).Pointer(), containerDepth)
		if err != nil {
			return nil, err
		}
		defer leave()

		if _, isRef := typed[refKey]; isRef {
			strMap := make(map[string]any, len(typed))
			for key, child := range typed {
				strKey, ok := key.(string)
				if !ok {
					return nil, ferrors.InvalidFileRefValidation(
						fmt.Sprintf("%s object keys must be strings, got %T", refKey, key),
						fmt.Sprintf("Use string keys for all fields in an object containing %s.", refKey),
					)
				}
				strMap[strKey] = child
			}
			return res.resolveRef(strMap, baseRelDir, chain, refDepth, containerDepth)
		}

		out := make(map[any]any, len(typed))
		for _, key := range sortedAnyMapKeys(typed) {
			child := typed[key]
			var (
				resolvedChild any
				childErr      error
			)
			if strKey, ok := key.(string); ok {
				resolvedChild, childErr = res.resolveMapEntry(
					strKey,
					child,
					baseRelDir,
					chain,
					refDepth,
					containerDepth+1,
				)
			} else {
				resolvedChild, childErr = res.resolveValue(
					child,
					baseRelDir,
					chain,
					refDepth,
					containerDepth+1,
				)
			}
			if childErr != nil {
				return nil, childErr
			}
			out[key] = resolvedChild
		}
		return out, nil
	case []any:
		if typed == nil {
			return []any(nil), nil
		}
		// Only track non-empty slices; empty slices can share Go's zero-size base address.
		var slicePtr uintptr
		if len(typed) > 0 {
			slicePtr = reflect.ValueOf(typed).Pointer()
		}
		leave, err := res.enterContainer(slicePtr, containerDepth)
		if err != nil {
			return nil, err
		}
		defer leave()

		out := make([]any, len(typed))
		for i, item := range typed {
			resolvedItem, err := res.resolveValue(item, baseRelDir, chain, refDepth, containerDepth+1)
			if err != nil {
				return nil, err
			}
			out[i] = resolvedItem
		}
		return out, nil
	default:
		return v, nil
	}
}

func sortedAnyMapKeys(m map[any]any) []any {
	keys := make([]any, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b any) int {
		aStr, aIsStr := a.(string)
		bStr, bIsStr := b.(string)
		switch {
		case aIsStr && bIsStr:
			return cmp.Compare(aStr, bStr)
		case aIsStr:
			return -1
		case bIsStr:
			return 1
		default:
			return cmp.Compare(fmt.Sprintf("%T:%v", a, a), fmt.Sprintf("%T:%v", b, b))
		}
	})
	return keys
}

func (res *resolver) resolveMapEntry(
	key string,
	child any,
	baseRelDir string,
	chain []os.FileInfo,
	refDepth int,
	containerDepth int,
) (any, error) {
	resolvedChild, err := res.resolveValue(child, baseRelDir, chain, refDepth, containerDepth)
	if err != nil {
		return nil, err
	}

	if value, ok := resolvedChild.(string); ok &&
		baseRelDir != "." &&
		baseRelDir != "" &&
		isPathKey(key, value, res.opts) {
		return rebasePath(value, baseRelDir), nil
	}
	return resolvedChild, nil
}

func (res *resolver) resolveRef(
	directive map[string]any,
	baseRelDir string,
	chain []os.FileInfo,
	refDepth int,
	containerDepth int,
) (any, error) {
	// Validate $ref syntax before lazily opening a Root so an empty or invalid projectRoot
	// never masks a malformed $ref directive.
	rawRef, ok := directive[refKey].(string)
	if !ok {
		return nil, ferrors.InvalidFileRefValidation(
			fmt.Sprintf("%s value must be a string, got %T", refKey, directive[refKey]),
			fmt.Sprintf("Set %s to a relative or in-project path to a YAML or JSON file.", refKey),
		)
	}
	trimmedRef, err := validatePathSyntax(rawRef, refKey)
	if err != nil {
		return nil, err
	}

	root, err := res.ensureRoot()
	if err != nil {
		return nil, err
	}

	target, err := root.containPath(trimmedRef, baseRelDir, refKey)
	if err != nil {
		return nil, err
	}

	if refDepth >= root.maxDepth {
		return nil, ferrors.InvalidFileRefValidation(
			fmt.Sprintf("%s include nesting exceeds %d levels at %q", refKey, root.maxDepth, target.display),
			"Reduce the depth of nested $ref includes.",
		)
	}

	if res.resolvedRefs >= root.maxResolvedRefs {
		return nil, ferrors.InvalidFileRefValidation(
			fmt.Sprintf(
				"%s resolution exceeds maximum limit of %d included files at %q",
				refKey,
				root.maxResolvedRefs,
				target.display,
			),
			"Reduce the total number of $ref expansions in the configuration.",
		)
	}
	res.resolvedRefs++

	file, info, err := openRegularHandle(root.osRoot, target)
	if err != nil {
		return nil, classifyOpenError(err, target, "$ref file")
	}

	// Check canonical file identity on the open handle before reading any bytes so direct,
	// indirect, and symlink-aliased cycles fail immediately.
	if slices.ContainsFunc(chain, func(seen os.FileInfo) bool {
		return os.SameFile(seen, info)
	}) {
		_ = file.Close()
		return nil, ferrors.InvalidFileRefValidation(
			fmt.Sprintf("cyclic %s include detected at %q", refKey, target.display),
			"Remove the circular reference between the included files.",
		)
	}

	remainingTotal := max(0, root.maxTotalReadBytes-res.totalReadBytes)
	data, err := readAndCloseRegularHandle(
		file,
		info,
		target,
		"$ref file",
		root.maxFileBytes,
		remainingTotal,
	)
	if err != nil {
		return nil, err
	}
	res.totalReadBytes += int64(len(data))

	loaded, err := decodeSingleObject(data, target.display, "$ref file", &res.remainingNodes)
	if err != nil {
		return nil, err
	}

	nextChain := append(slices.Clone(chain), info)
	resolvedLoaded, err := res.resolveMap(
		loaded,
		filepath.Dir(target.relOS),
		nextChain,
		refDepth+1,
		containerDepth,
	)
	if err != nil {
		return nil, err
	}

	// Overlay sibling keys shallowly. Siblings belong to the directive's file, so they resolve
	// and rebase against baseRelDir and the caller's chain rather than the loaded file.
	for _, key := range slices.Sorted(maps.Keys(directive)) {
		if key == refKey {
			continue
		}
		resolvedChild, err := res.resolveMapEntry(
			key,
			directive[key],
			baseRelDir,
			chain,
			refDepth,
			containerDepth+1,
		)
		if err != nil {
			return nil, err
		}
		resolvedLoaded[key] = resolvedChild
	}
	return resolvedLoaded, nil
}

// isPathKey reports whether a string value for key should be rebased when loaded from a $ref file.
func isPathKey(key, value string, opts *resolveOptions) bool {
	trimmed := strings.TrimSpace(value)
	switch key {
	case "project":
		return trimmed != ""
	case "instructions":
		return looksLikeInstructionsPath(value)
	default:
		return trimmed != "" && opts != nil && opts.pathKeys[key]
	}
}

func looksLikeInstructionsPath(value string) bool {
	if value == "" || strings.ContainsAny(value, "\r\n") {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(value))
	return strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".txt")
}

// rebasePath anchors a relative path from baseRelDir back to the project root in forward-slash
// form while leaving empty values, URLs, absolute paths, and Windows volume/root-relative paths
// unchanged.
func rebasePath(value, baseRelDir string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" ||
		remoteRefPattern.MatchString(trimmed) ||
		isProtocolRelative(trimmed) ||
		filepath.IsAbs(trimmed) ||
		filepath.VolumeName(trimmed) != "" ||
		isRootedWithoutVolume(trimmed) {
		return value
	}
	return filepath.ToSlash(filepath.Join(baseRelDir, trimmed))
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for key, val := range src {
		out[key] = cloneValue(val)
	}
	return out
}

func cloneValue(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		return cloneMap(typed)
	case map[any]any:
		if typed == nil {
			return map[any]any(nil)
		}
		out := make(map[any]any, len(typed))
		for key, val := range typed {
			out[key] = cloneValue(val)
		}
		return out
	case []any:
		if typed == nil {
			return []any(nil)
		}
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = cloneValue(item)
		}
		return out
	default:
		return v
	}
}
