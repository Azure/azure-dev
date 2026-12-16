// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"azure.ai.content-understanding/internal/localio"
)

var foldCase = cases.Fold() // This caser is stateless and concurrency-safe.

func foldedName(name string) string {
	return norm.NFD.String(foldCase.String(norm.NFD.String(name)))
}

// pathsConflict compares resolved paths without changing the selected spelling.
func pathsConflict(first string, firstRemote bool, second string, secondRemote bool) bool {
	return pathsConflictWithSemantics(first, firstRemote, second, secondRemote, localio.DirectoryNameSemantics)
}

func pathsConflictWithSemantics(
	first string, firstRemote bool, second string, secondRemote bool,
	semantics func(string) localio.NameSemantics,
) bool {
	conflict, err := pathsConflictWithSemanticsChecked(
		first, firstRemote, second, secondRemote, semantics, os.Stat,
	)
	return conflict || err != nil
}

func pathsConflictWithSemanticsChecked(
	first string, firstRemote bool, second string, secondRemote bool,
	semantics func(string) localio.NameSemantics, stat func(string) (os.FileInfo, error),
) (bool, error) {
	foldURLCase := firstRemote || secondRemote
	if pathComponentsOverlap(first, second, false, foldURLCase, semantics) {
		return true, nil
	}
	sameFile, err := sameExistingFileChecked(first, second, stat)
	if err != nil {
		return false, err
	}
	if sameFile {
		return true, nil
	}
	return parentIdentityConflictChecked(first, second, foldURLCase, semantics, stat)
}

// parentIdentityConflict catches aliases in existing directory components,
// such as an NTFS 8.3 name, even when both destination leaves are absent.
// Any path-resolution error is treated as a conflict so preflight fails closed.
func parentIdentityConflict(
	first, second string, foldURLCase bool,
	semantics func(string) localio.NameSemantics,
	stat func(string) (os.FileInfo, error),
) bool {
	conflict, err := parentIdentityConflictChecked(first, second, foldURLCase, semantics, stat)
	return conflict || err != nil
}

func parentIdentityConflictChecked(
	first, second string, foldURLCase bool,
	semantics func(string) localio.NameSemantics,
	stat func(string) (os.FileInfo, error),
) (bool, error) {
	firstParent, firstInfo, ok, err := existingParent(first, stat)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, &pathResolutionError{path: first, err: errors.New("no existing parent directory")}
	}
	secondParent, secondInfo, ok, err := existingParent(second, stat)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, &pathResolutionError{path: second, err: errors.New("no existing parent directory")}
	}
	if !os.SameFile(firstInfo, secondInfo) {
		return false, nil
	}

	firstAbsolute, err := filepath.Abs(first)
	if err != nil {
		return false, &pathResolutionError{path: first, err: err}
	}
	secondAbsolute, err := filepath.Abs(second)
	if err != nil {
		return false, &pathResolutionError{path: second, err: err}
	}
	firstRelative, err := filepath.Rel(firstParent, firstAbsolute)
	if err != nil {
		return false, &pathResolutionError{path: first, err: err}
	}
	secondRelative, err := filepath.Rel(secondParent, secondAbsolute)
	if err != nil {
		return false, &pathResolutionError{path: second, err: err}
	}

	// Compare the remaining suffixes under one spelling of the shared parent.
	// This preserves the normal case/normalization rules without rewriting the
	// selected destination paths used by reports or guarded I/O.
	firstSuffix := filepath.Join(firstParent, firstRelative)
	secondSuffix := filepath.Join(firstParent, secondRelative)
	return pathComponentsOverlap(firstSuffix, secondSuffix, false, foldURLCase, semantics), nil
}

func existingParent(
	path string, stat func(string) (os.FileInfo, error),
) (string, os.FileInfo, bool, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", nil, false, &pathResolutionError{path: path, err: err}
	}
	parent := filepath.Dir(absolute)
	for {
		info, err := stat(parent)
		switch {
		case err == nil && info != nil && info.IsDir():
			return parent, info, true, nil
		case err == nil:
			if info == nil {
				return "", nil, false, &pathResolutionError{
					path: parent, err: errors.New("filesystem returned no information"),
				}
			}
			// A non-directory component cannot be a usable parent, but a
			// higher existing directory still anchors the unresolved suffix.
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
			// Missing parents are expected during destination planning.
			// ENOTDIR means the path cannot name an existing parent; guarded
			// destination inspection will reject it before any analyze call.
		default:
			return "", nil, false, &pathResolutionError{path: parent, err: err}
		}
		next := filepath.Dir(parent)
		if next == parent {
			return "", nil, false, &pathResolutionError{
				path: parent, err: errors.New("no existing parent directory"),
			}
		}
		parent = next
	}
}

type pathResolutionError struct {
	path string
	err  error
}

func (e *pathResolutionError) Error() string { return e.err.Error() }

func (e *pathResolutionError) Unwrap() error { return e.err }

// pathComponentsOverlap detects equal paths and file/directory conflicts. Only
// potentially equivalent nonidentical components require a parent capability
// check. Indexed URL names avoid case aliases even on case-sensitive storage,
// independently of whether that storage distinguishes Unicode spellings.
func pathComponentsOverlap(
	a, b string, prefixOnly, foldURLCase bool, semantics func(string) localio.NameSemantics,
) bool {
	if a == b {
		return true
	}
	sep := string(filepath.Separator)
	left, right := strings.Split(a, sep), strings.Split(b, sep)
	if prefixOnly && len(left) > len(right) {
		return false
	}
	for n := range min(len(left), len(right)) {
		x, y := left[n], right[n]
		if x == y {
			continue
		}
		if foldedName(x) != foldedName(y) {
			return false
		}
		var rules localio.NameSemantics
		if n > 0 { // A volume component has no parent directory.
			leftParent := strings.Join(left[:n], sep)
			rightParent := strings.Join(right[:n], sep)
			if n == 1 {
				leftParent += sep
				rightParent += sep
			}
			rules = semantics(leftParent)
			if leftParent != rightParent {
				// For example, URL collision policy can equate two differently
				// cased directories even when they are distinct on disk.
				rightRules := semantics(rightParent)
				rules.CaseDistinct = rules.CaseDistinct && rightRules.CaseDistinct
				rules.NormalizationDistinct = rules.NormalizationDistinct && rightRules.NormalizationDistinct
			}
		}
		switch {
		case rules.CaseDistinct && !foldURLCase:
			if rules.NormalizationDistinct || norm.NFD.String(x) != norm.NFD.String(y) {
				return false
			}
		case rules.NormalizationDistinct:
			if foldCase.String(x) != foldCase.String(y) {
				return false
			}
		}
	}
	return true
}

func sameExistingFileChecked(
	a, b string, stat func(string) (os.FileInfo, error),
) (bool, error) {
	first, err := stat(a)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return false, &pathResolutionError{path: a, err: err}
		}
		return false, nil
	}
	second, err := stat(b)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return false, &pathResolutionError{path: b, err: err}
		}
		return false, nil
	}
	return os.SameFile(first, second), nil
}
