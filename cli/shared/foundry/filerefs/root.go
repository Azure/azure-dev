// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Package filerefs provides handle-confined file reading and $ref include resolution
// for Microsoft Foundry configuration files within a project root directory.
package filerefs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/azure/azure-dev/cli/shared/foundry/ferrors"
)

const (
	// refKey is the include directive key. Any object that contains it is replaced by the
	// loaded file, with the object's remaining keys overlaid on top (a shallow merge).
	refKey = "$ref"

	defaultMaxRefDepth       = 32
	defaultMaxFileBytes      = 10 << 20 // 10 MiB per referenced file
	defaultMaxResolvedRefs   = 256
	defaultMaxTotalReadBytes = 32 << 20 // 32 MiB aggregate read budget per Resolve call
	defaultMaxDecodedNodes   = 250_000  // Cumulative YAML node and container entry budget per Resolve call
)

// remoteRefPattern matches URI schemes with at least two characters (such as https:, file:,
// azureml:, data:) without matching single-letter Windows drive prefixes like C:\.
var remoteRefPattern = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]+:`)

var (
	errNotDirectory   = errors.New("not a directory")
	errNotRegularFile = errors.New("not a regular file")
	errFileTooLarge   = errors.New("file exceeds size limit")
)

// containedPath is a validated, root-relative path constructed exclusively by (*Root).containPath.
type containedPath struct {
	relOS    string
	relSlash string
	display  string
}

// Root is a handle-confined project directory for reading Foundry files and resolving $ref includes.
//
// A Root is safe for concurrent use by multiple goroutines. Call Close when finished to release
// the underlying directory handle. Calling Close concurrently with in-flight operations is safe:
// active operations either complete normally or fail with an *ferrors.Error wrapping fs.ErrClosed.
type Root struct {
	lexicalRoot string
	realRoot    string
	extra       rootExtra
	osRoot      *os.Root

	closeOnce sync.Once
	closed    atomic.Bool

	// Overridable in package tests to exercise limits without constructing huge fixtures.
	maxDepth          int
	maxFileBytes      int64
	maxResolvedRefs   int
	maxTotalReadBytes int64
	maxDecodedNodes   int
}

// Document is a parsed YAML or JSON object loaded from a regular file inside a Root.
//
// Pre-expansion state is immutable from the caller's perspective: Raw returns a defensive deep
// copy, and Resolve expands $ref directives anchored to the document's directory while preventing
// self-referential cycles back to this file.
type Document struct {
	root     *Root
	relOS    string
	relSlash string
	info     os.FileInfo
	raw      map[string]any
}

// Open opens projectRoot as a handle-confined directory for reading files and resolving $ref
// includes. It rejects empty, invalid, or non-directory project roots without echoing host paths
// in returned errors.
func Open(projectRoot string) (*Root, error) {
	trimmed := strings.TrimSpace(projectRoot)
	if trimmed == "" {
		return nil, ferrors.InvalidFileRefValidation(
			"project root must not be empty",
			"Provide an existing directory path as the project root.",
		)
	}
	if strings.ContainsRune(trimmed, 0) {
		return nil, ferrors.InvalidFileRefValidation(
			"project root contains an invalid NUL byte",
			"Provide an existing directory path as the project root.",
		)
	}

	normalizedRoot, err := normalizeRootInput(trimmed)
	if err != nil {
		return nil, err
	}

	absRoot, err := filepath.Abs(normalizedRoot)
	if err != nil {
		return nil, ferrors.InvalidFileRefValidation(
			"project root path is invalid",
			"Provide an existing directory path as the project root.",
		)
	}
	lexicalRoot := filepath.Clean(absRoot)

	osRoot, realRoot, err := openHandleConfinedRoot(lexicalRoot)
	if err != nil {
		return nil, classifyRootOpenError(err)
	}

	return &Root{
		lexicalRoot:       lexicalRoot,
		realRoot:          realRoot,
		extra:             buildRootExtra(lexicalRoot, realRoot),
		osRoot:            osRoot,
		maxDepth:          defaultMaxRefDepth,
		maxFileBytes:      defaultMaxFileBytes,
		maxResolvedRefs:   defaultMaxResolvedRefs,
		maxTotalReadBytes: defaultMaxTotalReadBytes,
		maxDecodedNodes:   defaultMaxDecodedNodes,
	}, nil
}

// Close releases the underlying handle-confined directory descriptor.
// Close is safe on a nil receiver and idempotent across repeated calls.
// Concurrent in-flight calls may either complete or fail with an *ferrors.Error wrapping fs.ErrClosed.
func (r *Root) Close() error {
	if r == nil {
		return nil
	}
	var closeErr error
	r.closeOnce.Do(func() {
		r.closed.Store(true)
		if r.osRoot == nil {
			return
		}
		if err := r.osRoot.Close(); err != nil && !errors.Is(err, fs.ErrClosed) {
			closeErr = ferrors.InvalidFileRefInternal("cannot close project root")
		}
	})
	return closeErr
}

// ReadFile reads a bounded regular file contained within the Root and returns its unmodified bytes
// (preserving any leading UTF-8 BOM) along with its clean, root-relative forward-slash path.
func (r *Root) ReadFile(path string) ([]byte, string, error) {
	if r == nil {
		return nil, "", nilRootError()
	}
	if r.closed.Load() {
		return nil, "", closedRootError()
	}
	if r.osRoot == nil {
		return nil, "", nilRootError()
	}

	target, err := r.containPath(path, "", "file path")
	if err != nil {
		return nil, "", err
	}

	file, info, err := openRegularHandle(r.osRoot, target)
	if err != nil {
		return nil, "", classifyOpenError(err, target, "file")
	}

	data, err := readAndCloseRegularHandle(file, info, target, "file", r.maxFileBytes, -1)
	if err != nil {
		return nil, "", err
	}
	return data, target.relSlash, nil
}

// LoadDocument reads and parses a single YAML or JSON object from a regular file contained within
// the Root. The returned Document retains its handle-derived identity for cycle detection in Resolve.
func (r *Root) LoadDocument(path string) (*Document, error) {
	if r == nil {
		return nil, nilRootError()
	}
	if r.closed.Load() {
		return nil, closedRootError()
	}
	if r.osRoot == nil {
		return nil, nilRootError()
	}

	target, err := r.containPath(path, "", "file path")
	if err != nil {
		return nil, err
	}

	file, info, err := openRegularHandle(r.osRoot, target)
	if err != nil {
		return nil, classifyOpenError(err, target, "file")
	}

	data, err := readAndCloseRegularHandle(file, info, target, "file", r.maxFileBytes, -1)
	if err != nil {
		return nil, err
	}

	nodeBudget := defaultMaxYAMLNodes
	if r.maxDecodedNodes > 0 && r.maxDecodedNodes < nodeBudget {
		nodeBudget = r.maxDecodedNodes
	}
	raw, err := decodeSingleObject(data, target.display, "file", &nodeBudget)
	if err != nil {
		return nil, err
	}

	return &Document{
		root:     r,
		relOS:    target.relOS,
		relSlash: target.relSlash,
		info:     info,
		raw:      raw,
	}, nil
}

// Path returns the document's clean, root-relative forward-slash path.
func (d *Document) Path() string {
	if d == nil {
		return ""
	}
	return d.relSlash
}

// Raw returns a defensive deep copy of the document's unexpanded mapping.
func (d *Document) Raw() map[string]any {
	if d == nil || d.raw == nil {
		return nil
	}
	return cloneMap(d.raw)
}

func validatePathSyntax(rawPath, label string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		msg := label + " must not be empty"
		if label == refKey {
			msg = refKey + " value must not be empty"
		}
		return "", ferrors.InvalidFileRefValidation(
			msg,
			"Provide a relative or in-project path to a file within the project root.",
		)
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", ferrors.InvalidFileRefValidation(
			fmt.Sprintf("%s contains an invalid NUL byte", label),
			"Use a valid local file path within the project root.",
		)
	}
	if remoteRefPattern.MatchString(trimmed) || isProtocolRelative(trimmed) {
		return "", ferrors.InvalidFileRefValidation(
			fmt.Sprintf("%s is a URL; remote includes are not supported", label),
			"Use a local file path within the project root.",
		)
	}
	return trimmed, nil
}

func isProtocolRelative(p string) bool {
	return strings.HasPrefix(p, "//")
}

// containPath validates rawPath using purely lexical checks against the pinned root paths
// (never probing untrusted paths on the filesystem) and returns a root-relative containedPath.
func (r *Root) containPath(rawPath, baseRelDir, label string) (containedPath, error) {
	trimmed, err := validatePathSyntax(rawPath, label)
	if err != nil {
		return containedPath{}, err
	}

	if filepath.Separator == '\\' {
		if isWindowsDevicePrefix(trimmed) {
			return containedPath{}, ferrors.InvalidFileRefValidation(
				fmt.Sprintf("%s uses an unsupported Windows device or namespace prefix", label),
				"Reference a regular file inside the project root.",
			)
		}
		vol := filepath.VolumeName(trimmed)
		if vol != "" && !filepath.IsAbs(trimmed) {
			return containedPath{}, ferrors.InvalidFileRefValidation(
				fmt.Sprintf("%s must not be a drive-relative path", label),
				"Use a relative or full path within the project root.",
			)
		}
		if isRootedWithoutVolume(trimmed) {
			return containedPath{}, ferrors.InvalidFileRefValidation(
				fmt.Sprintf("%s must not be a root-relative path", label),
				"Use a relative or full path within the project root.",
			)
		}
		if strings.ContainsRune(trimmed[len(vol):], ':') {
			return containedPath{}, ferrors.InvalidFileRefValidation(
				fmt.Sprintf("%s contains an invalid Windows alternate data stream", label),
				"Reference a regular file inside the project root without alternate data streams.",
			)
		}
	}

	var relOS string
	if filepath.IsAbs(trimmed) {
		cleaned := filepath.Clean(trimmed)
		rel, ok := r.relWithinOpenedRoot(cleaned)
		if !ok {
			return containedPath{}, ferrors.InvalidFileRefValidation(
				fmt.Sprintf("%s must stay within the project root", label),
				"Reference a file inside the project root directory.",
			)
		}
		relOS = rel
	} else {
		relOS = filepath.Clean(filepath.Join(baseRelDir, trimmed))
	}

	if relOS == "." || !filepath.IsLocal(relOS) {
		return containedPath{}, ferrors.InvalidFileRefValidation(
			fmt.Sprintf("%s must refer to a file within the project root", label),
			"Reference a regular file inside the project root directory.",
		)
	}
	if hasDirectoryOnlySuffix(trimmed) {
		return containedPath{}, ferrors.InvalidFileRefValidation(
			fmt.Sprintf("%s must refer to a regular file, not a directory", label),
			"Reference a regular file inside the project root rather than a directory.",
		)
	}

	relSlash := filepath.ToSlash(relOS)
	return containedPath{
		relOS:    relOS,
		relSlash: relSlash,
		display:  sanitizeErrorDisplay(relSlash),
	}, nil
}

func hasDirectoryOnlySuffix(p string) bool {
	if p == "" {
		return false
	}
	if os.IsPathSeparator(p[len(p)-1]) {
		return true
	}
	if p == "." || p == ".." {
		return true
	}
	if strings.HasSuffix(p, "/.") || strings.HasSuffix(p, "/..") {
		return true
	}
	return filepath.Separator == '\\' && (strings.HasSuffix(p, `\.`) || strings.HasSuffix(p, `\..`))
}

// sanitizeErrorDisplay redacts query strings, fragments, and userinfo-like segments from
// relative paths shown in error messages while leaving normal project-relative paths intact.
func sanitizeErrorDisplay(relSlash string) string {
	sanitized := relSlash
	if idx := strings.IndexByte(sanitized, '?'); idx >= 0 {
		sanitized = sanitized[:idx] + "?<redacted>"
	}
	if idx := strings.IndexByte(sanitized, '#'); idx >= 0 {
		sanitized = sanitized[:idx] + "#<redacted>"
	}
	if strings.ContainsRune(sanitized, '@') {
		parts := strings.Split(sanitized, "/")
		for i, part := range parts {
			if strings.ContainsRune(part, '@') {
				parts[i] = "<redacted>"
			}
		}
		sanitized = strings.Join(parts, "/")
	}
	return sanitized
}

func relWithinRoot(root, target string) (string, bool) {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return "", false
	}
	rel = filepath.Clean(rel)
	if rel == "." || !filepath.IsLocal(rel) {
		return "", false
	}
	return rel, true
}

func isWindowsDevicePrefix(p string) bool {
	if len(p) < 3 {
		return false
	}
	isSep := func(b byte) bool { return b == '\\' || b == '/' }
	if isSep(p[0]) && isSep(p[1]) && (p[2] == '.' || p[2] == '?') {
		return len(p) == 3 || isSep(p[3])
	}
	if len(p) >= 4 && isSep(p[0]) && p[1] == '?' && p[2] == '?' && isSep(p[3]) {
		return true
	}
	return false
}

func isRootedWithoutVolume(p string) bool {
	if filepath.Separator != '\\' || p == "" {
		return false
	}
	return (p[0] == '\\' || p[0] == '/') && filepath.VolumeName(p) == ""
}

// openRegularHandle verifies target is a regular file inside osRoot before and after opening it,
// preventing non-regular files (directories, FIFOs, devices) from being opened or read.
func openRegularHandle(osRoot *os.Root, target containedPath) (*os.File, os.FileInfo, error) {
	statInfo, err := osRoot.Stat(target.relOS)
	if err != nil {
		return nil, nil, err
	}
	if !statInfo.Mode().IsRegular() {
		return nil, nil, errNotRegularFile
	}

	file, err := osRoot.Open(target.relOS)
	if err != nil {
		return nil, nil, err
	}

	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, nil, errNotRegularFile
	}
	return file, info, nil
}

// readAndCloseRegularHandle reads up to the configured per-file and optional aggregate byte
// caps and closes file before returning, ensuring at most one regular-file descriptor stays open.
func readAndCloseRegularHandle(
	file *os.File,
	info os.FileInfo,
	target containedPath,
	fileLabel string,
	maxFileBytes int64,
	remainingTotalBytes int64,
) ([]byte, error) {
	defer file.Close()

	if info.Size() > maxFileBytes {
		return nil, classifyOpenError(errFileTooLarge, target, fileLabel)
	}
	if remainingTotalBytes >= 0 && info.Size() > remainingTotalBytes {
		return nil, ferrors.InvalidFileRefValidation(
			fmt.Sprintf(
				"cannot read %s %q: aggregate read size exceeds maximum allowed budget",
				fileLabel,
				target.display,
			),
			"Reduce the total size of referenced files expanded during resolution.",
		)
	}

	readLimit := maxFileBytes
	if remainingTotalBytes >= 0 && remainingTotalBytes < readLimit {
		readLimit = remainingTotalBytes
	}

	data, err := io.ReadAll(io.LimitReader(file, readLimit+1))
	if err != nil {
		return nil, classifyOpenError(err, target, fileLabel)
	}
	if int64(len(data)) > maxFileBytes {
		return nil, classifyOpenError(errFileTooLarge, target, fileLabel)
	}
	if remainingTotalBytes >= 0 && int64(len(data)) > remainingTotalBytes {
		return nil, ferrors.InvalidFileRefValidation(
			fmt.Sprintf(
				"cannot read %s %q: aggregate read size exceeds maximum allowed budget",
				fileLabel,
				target.display,
			),
			"Reduce the total size of referenced files expanded during resolution.",
		)
	}
	return data, nil
}

func nilRootError() *ferrors.Error {
	return ferrors.InvalidFileRefInternal("project root is not open")
}

func closedRootError() *ferrors.Error {
	err := ferrors.InvalidFileRefInternal("project root is closed")
	err.Cause = fs.ErrClosed
	return err
}

func classifyRootOpenError(err error) *ferrors.Error {
	if typedErr, ok := errors.AsType[*ferrors.Error](err); ok {
		return typedErr
	}
	if errors.Is(err, errNotDirectory) {
		return ferrors.InvalidFileRefValidation(
			"project root is not a directory",
			"Provide an existing directory path as the project root.",
		)
	}
	if errors.Is(err, fs.ErrNotExist) {
		res := ferrors.InvalidFileRefValidation(
			"project root directory does not exist",
			"Check that the project root directory exists and is accessible.",
		)
		res.Cause = fs.ErrNotExist
		return res
	}
	if errors.Is(err, fs.ErrPermission) {
		res := ferrors.InvalidFileRefValidation(
			"project root directory is not accessible",
			"Check directory permissions for the project root.",
		)
		res.Cause = fs.ErrPermission
		return res
	}
	return ferrors.InvalidFileRefValidation(
		"cannot open project root directory",
		"Check that the project root exists, is a directory, and is accessible.",
	)
}

func classifyOpenError(err error, target containedPath, fileLabel string) *ferrors.Error {
	if typedErr, ok := errors.AsType[*ferrors.Error](err); ok {
		return typedErr
	}
	if errors.Is(err, fs.ErrClosed) {
		return closedRootError()
	}
	if errors.Is(err, errNotRegularFile) {
		return ferrors.InvalidFileRefValidation(
			fmt.Sprintf("cannot read %s %q: target must be a regular file", fileLabel, target.display),
			"Reference a regular file inside the project root rather than a directory, FIFO, or device.",
		)
	}
	if errors.Is(err, errFileTooLarge) {
		return ferrors.InvalidFileRefValidation(
			fmt.Sprintf("cannot read %s %q: file exceeds maximum allowed size", fileLabel, target.display),
			"Keep referenced files within the maximum allowed size.",
		)
	}
	if errors.Is(err, fs.ErrNotExist) {
		res := ferrors.InvalidFileRefValidation(
			fmt.Sprintf("cannot read %s %q: file does not exist", fileLabel, target.display),
			"Check that the path is correct and the file exists inside the project root.",
		)
		res.Cause = fs.ErrNotExist
		return res
	}
	if errors.Is(err, fs.ErrPermission) {
		res := ferrors.InvalidFileRefValidation(
			fmt.Sprintf("cannot read %s %q: permission denied", fileLabel, target.display),
			"Check file permissions so the referenced file is readable.",
		)
		res.Cause = fs.ErrPermission
		return res
	}
	return ferrors.InvalidFileRefValidation(
		fmt.Sprintf(
			"cannot read %s %q: target cannot be opened as a readable regular file inside the project root",
			fileLabel,
			target.display,
		),
		"Check that the path refers to a readable regular file inside the project root "+
			"and does not traverse escaping or absolute symbolic links.",
	)
}
