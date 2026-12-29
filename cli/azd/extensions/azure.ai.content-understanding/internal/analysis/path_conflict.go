// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Detects overlapping destinations by comparing path spellings and existing filesystem entries.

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

type statFunc func(string) (os.FileInfo, error)

// pathComparer reports confirmed overlap (true), proven separation (false), or
// an inspection failure (*pathInspectionError) that proves neither.
type pathComparer func(first string, firstRemote bool, second string, secondRemote bool) (bool, error)

// pathsConflict compares resolved paths without changing the selected spelling.
func pathsConflict(first string, firstRemote bool, second string, secondRemote bool) (bool, error) {
	return pathsConflictWithSemantics(
		first, firstRemote, second, secondRemote, localio.DirectoryNameSemantics, os.Stat,
	)
}

// newPathComparer shares filesystem lookups across one validation pass.
func newPathComparer() pathComparer {
	stat := cachedStat(os.Stat)
	return func(first string, firstRemote bool, second string, secondRemote bool) (bool, error) {
		return pathsConflictWithSemantics(
			first, firstRemote, second, secondRemote, localio.DirectoryNameSemantics, stat,
		)
	}
}

func cachedStat(stat statFunc) statFunc {
	type lookup struct {
		info os.FileInfo
		err  error
	}
	seen := map[string]lookup{}
	return func(path string) (os.FileInfo, error) {
		if found, ok := seen[path]; ok {
			return found.info, found.err
		}
		info, err := stat(path)
		seen[path] = lookup{info, err}
		return info, err
	}
}

func pathsConflictWithSemantics(
	first string, firstRemote bool, second string, secondRemote bool,
	semantics func(string) localio.NameSemantics, stat statFunc,
) (bool, error) {
	return comparePaths(first, second, false, firstRemote || secondRemote, semantics, stat)
}

// pathCovers reports whether ancestor names path or one of its ancestors.
func pathCovers(
	ancestor, path string, semantics func(string) localio.NameSemantics, stat statFunc,
) (bool, error) {
	return comparePaths(ancestor, path, true, true, semantics, stat)
}

// comparePaths walks both absolute paths from the volume root. Equal names
// beneath one directory identify one entry. Where names differ, compare the
// identities of existing components, so NTFS 8.3, case, and Unicode aliases
// of an existing directory or file are detected at any depth; only components
// absent on both sides fall back to name semantics. Guarded I/O rejects
// symlinked components, so aliases cannot change the component depth.
//
// Paths overlap when they are equal or one is an ancestor of the other. With
// prefixOnly, only first covering second counts. Components are inspected only
// where the spellings diverge: a distinct existing sibling proves separation
// without inspecting either path's deeper components.
func comparePaths(
	first, second string, prefixOnly, foldURLCase bool,
	semantics func(string) localio.NameSemantics, stat statFunc,
) (bool, error) {
	a, err := filepath.Abs(first)
	if err != nil {
		return false, inspectionError(0, first, err)
	}
	b, err := filepath.Abs(second)
	if err != nil {
		return false, inspectionError(1, second, err)
	}
	sep := string(filepath.Separator)
	volumeA, volumeB := filepath.VolumeName(a), filepath.VolumeName(b)
	left, right := pathComponents(a[len(volumeA):]), pathComponents(b[len(volumeB):])
	if prefixOnly && len(left) > len(right) {
		return false, nil
	}
	if a == b {
		return true, nil
	}
	prefixA, prefixB := volumeA+sep, volumeB+sep
	missing := false
	if volumeA != volumeB {
		// For example, C: and c:, or a substituted drive naming the same volume.
		relation, err := compareExisting(prefixA, prefixB, stat)
		switch {
		case err != nil:
			return false, err
		case relation == existingDifferent:
			return false, nil
		case relation == existingMissing:
			if foldedName(volumeA) != foldedName(volumeB) {
				return false, nil
			}
			missing = true
		}
	}
	for n := range min(len(left), len(right)) {
		x, y := left[n], right[n]
		parentA, parentB := prefixA, prefixB
		prefixA, prefixB = filepath.Join(prefixA, x), filepath.Join(prefixB, y)
		if x == y {
			continue // One name beneath one (or one name-equivalent) directory.
		}
		folded := foldedName(x) == foldedName(y)
		if !missing {
			if foldURLCase && folded && componentNamesMayAlias(x, y, parentA, parentB, true, semantics) {
				// URL collision policy equates case variants even where the
				// storage keeps them distinct; normalization follows the storage.
				continue
			}
			relation, err := compareExisting(prefixA, prefixB, stat)
			switch {
			case err != nil:
				return false, err
			case relation == existingSame:
				continue
			case relation == existingDifferent:
				return false, nil
			}
			missing = true
		}
		// Neither component exists: only the directory's name rules decide.
		if !folded || !componentNamesMayAlias(x, y, parentA, parentB, foldURLCase, semantics) {
			return false, nil
		}
	}
	return true, nil
}

func pathComponents(rest string) []string {
	rest = strings.Trim(rest, string(filepath.Separator))
	if rest == "" {
		return nil
	}
	return strings.Split(rest, string(filepath.Separator))
}

type existingRelation int

const (
	existingSame existingRelation = iota
	existingDifferent
	existingMissing // Both are absent beneath the same (or a name-equivalent) parent.
)

// compareExisting compares two spellings beneath one directory identity.
func compareExisting(first, second string, stat statFunc) (existingRelation, error) {
	var (
		infos    [2]os.FileInfo
		exists   [2]bool
		failures pathInspectionError
		failed   bool
	)
	// Inspect both spellings so each uninspectable side can be attributed.
	for side, path := range [2]string{first, second} {
		info, err := stat(path)
		switch {
		case err == nil && info != nil:
			infos[side], exists[side] = info, true
		case err == nil:
			err = errors.New("filesystem returned no information")
			fallthrough
		case !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR):
			failures.paths[side], failures.errs[side] = path, err
			failed = true
		}
	}
	switch {
	case failed:
		return 0, &failures
	case exists[0] && exists[1]:
		if !os.SameFile(infos[0], infos[1]) {
			return existingDifferent, nil
		}
		if !infos[0].Mode().IsRegular() || anySymlink(first, second) {
			return existingSame, nil
		}
		// Guarded writes replace directory entries rather than writing
		// through an inode, so distinct hard links are independent.
		same, err := localio.SameDirectoryEntry(first, second)
		switch {
		case err != nil:
			failures.paths, failures.errs = [2]string{first, second}, [2]error{err, err}
			return 0, &failures
		case same:
			return existingSame, nil
		}
		return existingDifferent, nil
	case exists[0] || exists[1]:
		// Aliases share existence, so an entry present under only one
		// spelling is a different entry.
		return existingDifferent, nil
	default:
		return existingMissing, nil
	}
}

// anySymlink keeps a symlinked leaf conservative: guarded I/O rejects it later.
func anySymlink(paths ...string) bool {
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&fs.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// pathInspectionError records which compared path could not be inspected.
// Neither overlap nor separation is established.
type pathInspectionError struct {
	paths [2]string
	errs  [2]error
}

func inspectionError(side int, path string, err error) *pathInspectionError {
	var failure pathInspectionError
	failure.paths[side], failure.errs[side] = path, err
	return &failure
}

func (e *pathInspectionError) Error() string { return errors.Join(e.errs[0], e.errs[1]).Error() }

func (e *pathInspectionError) Unwrap() []error {
	var errs []error
	for _, err := range e.errs {
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// failure returns the checked path and its error; the error is nil when side n was inspected.
func (e *pathInspectionError) failure(n int) (path string, err error) {
	return e.paths[n], e.errs[n]
}

// pathComponentsOverlap detects equal paths and file/directory conflicts
// lexically, without inspecting the filesystem. Only potentially equivalent
// nonidentical components require a parent capability check. Indexed URL names
// avoid case aliases even on case-sensitive storage, independently of whether
// that storage distinguishes Unicode spellings.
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
		if n == 0 { // A volume component has no parent directory.
			continue
		}
		leftParent := strings.Join(left[:n], sep)
		rightParent := strings.Join(right[:n], sep)
		if n == 1 {
			leftParent += sep
			rightParent += sep
		}
		if !componentNamesMayAlias(x, y, leftParent, rightParent, foldURLCase, semantics) {
			return false
		}
	}
	return true
}

// componentNamesMayAlias decides whether two case-folded-equal names may name
// one entry under the given parent spellings.
func componentNamesMayAlias(
	x, y, leftParent, rightParent string, foldURLCase bool, semantics func(string) localio.NameSemantics,
) bool {
	rules := semantics(leftParent)
	if leftParent != rightParent {
		// For example, URL collision policy can equate two differently
		// cased directories even when they are distinct on disk.
		rightRules := semantics(rightParent)
		rules.CaseDistinct = rules.CaseDistinct && rightRules.CaseDistinct
		rules.NormalizationDistinct = rules.NormalizationDistinct && rightRules.NormalizationDistinct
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
	return true
}

// inspectionFailure stages the failed side of a comparison for its owner.
func inspectionFailure(err error, n int, stage, selected string) error {
	if inspection, ok := errors.AsType[*pathInspectionError](err); ok {
		if path, cause := inspection.failure(n); cause != nil {
			return &destinationCheckError{path: path, stage: stage, err: cause}
		}
	}
	return &destinationCheckError{path: selected, stage: stage, err: err}
}

// inspectionFailedSide reports whether side n of a comparison failed inspection.
func inspectionFailedSide(err error, n int) bool {
	inspection, ok := errors.AsType[*pathInspectionError](err)
	if !ok {
		return true // Unknown errors cannot be attributed; fail closed on both sides.
	}
	_, cause := inspection.failure(n)
	return cause != nil
}
