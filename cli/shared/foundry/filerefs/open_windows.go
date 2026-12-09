// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build windows

package filerefs

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

const finalPathNormalizedDOS uint32 = 0 // FILE_NAME_NORMALIZED | VOLUME_NAME_DOS

type windowsRootPrefix struct {
	volume     string
	longParts  []string
	shortParts []string
}

type rootExtra struct {
	prefixes []windowsRootPrefix
}

func buildRootExtra(lexicalRoot, realRoot string) rootExtra {
	prefixes := make([]windowsRootPrefix, 0, 2)
	if p, ok := newWindowsRootPrefix(lexicalRoot); ok {
		prefixes = append(prefixes, p)
	}
	if !strings.EqualFold(realRoot, lexicalRoot) {
		if p, ok := newWindowsRootPrefix(realRoot); ok {
			prefixes = append(prefixes, p)
		}
	}
	return rootExtra{prefixes: prefixes}
}

// newWindowsRootPrefix records the long and 8.3 short segment aliases of a trusted,
// already-opened project root so containPath can match mixed 8.3 short and long absolute paths
// without probing untrusted user input on the filesystem.
func newWindowsRootPrefix(rootPath string) (windowsRootPrefix, bool) {
	base := filepath.Clean(rootPath)
	longPath := base
	if lp, err := queryWindowsPath(base, windows.GetLongPathName); err == nil && lp != "" {
		longPath = filepath.Clean(lp)
	}

	shortPath := base
	if sp, err := queryWindowsPath(longPath, windows.GetShortPathName); err == nil && sp != "" {
		shortPath = filepath.Clean(sp)
	} else if sp, err := queryWindowsPath(base, windows.GetShortPathName); err == nil && sp != "" {
		shortPath = filepath.Clean(sp)
	}

	longVol, longParts := splitWindowsRootPath(longPath)
	if longVol == "" {
		return windowsRootPrefix{}, false
	}

	shortVol, shortParts := splitWindowsRootPath(shortPath)
	if !strings.EqualFold(shortVol, longVol) || len(shortParts) != len(longParts) {
		baseVol, baseParts := splitWindowsRootPath(base)
		if strings.EqualFold(baseVol, longVol) && len(baseParts) == len(longParts) {
			shortParts = baseParts
		} else {
			shortParts = nil
		}
	}

	return windowsRootPrefix{
		volume:     longVol,
		longParts:  longParts,
		shortParts: shortParts,
	}, true
}

func (p windowsRootPrefix) match(cleaned string) (string, bool) {
	targetVol, targetParts := splitWindowsRootPath(cleaned)
	if p.volume == "" || !strings.EqualFold(targetVol, p.volume) {
		return "", false
	}
	if len(targetParts) <= len(p.longParts) {
		return "", false
	}
	for i := range p.longParts {
		seg := targetParts[i]
		if strings.EqualFold(seg, p.longParts[i]) {
			continue
		}
		if i < len(p.shortParts) && strings.EqualFold(seg, p.shortParts[i]) {
			continue
		}
		return "", false
	}

	rel := filepath.Clean(filepath.Join(targetParts[len(p.longParts):]...))
	if rel == "." || !filepath.IsLocal(rel) {
		return "", false
	}
	return rel, true
}

func splitWindowsRootPath(cleaned string) (string, []string) {
	vol := filepath.VolumeName(cleaned)
	if vol == "" {
		return "", nil
	}
	rest := strings.Trim(cleaned[len(vol):], `\/`)
	if rest == "" {
		return vol, nil
	}
	return vol, strings.Split(rest, `\`)
}

func queryWindowsPath(
	path string,
	fn func(src *uint16, dst *uint16, bufLen uint32) (uint32, error),
) (string, error) {
	src, err := windows.UTF16FromString(path)
	if err != nil {
		return "", err
	}
	buf := make([]uint16, max(windows.MAX_PATH, len(src)+1))
	for {
		n, callErr := fn(
			&src[0],
			&buf[0],
			uint32(len(buf)), //nolint:gosec // buffer length is bounded well below math.MaxUint32
		)
		if callErr != nil {
			return "", callErr
		}
		if n == 0 {
			return "", nil
		}
		if int(n) < len(buf) {
			return stripWindowsVerbatimPrefix(windows.UTF16ToString(buf[:n])), nil
		}
		if n > 1<<16 {
			return "", windows.ERROR_BUFFER_OVERFLOW
		}
		buf = make([]uint16, int(n)+1)
	}
}

func (r *Root) relWithinOpenedRoot(cleaned string) (string, bool) {
	if rel, ok := relWithinRoot(r.lexicalRoot, cleaned); ok {
		return rel, true
	}
	if r.realRoot != r.lexicalRoot {
		if rel, ok := relWithinRoot(r.realRoot, cleaned); ok {
			return rel, true
		}
	}
	for _, prefix := range r.extra.prefixes {
		if rel, ok := prefix.match(cleaned); ok {
			return rel, true
		}
	}
	return "", false
}

func platformSupported() bool {
	return true
}

func normalizeRootInput(p string) string {
	return stripWindowsVerbatimPrefix(p)
}

func stripWindowsVerbatimPrefix(p string) string {
	switch {
	case len(p) >= len(`\\?\UNC\`) && strings.EqualFold(p[:len(`\\?\UNC\`)], `\\?\UNC\`):
		return `\\` + p[len(`\\?\UNC\`):]
	case strings.HasPrefix(p, `\\?\`):
		return p[len(`\\?\`):]
	default:
		return p
	}
}

func openHandleConfinedRoot(lexicalRoot string) (*os.Root, string, error) {
	statInfo, err := os.Stat(lexicalRoot)
	if err != nil {
		return nil, "", err
	}
	if !statInfo.IsDir() {
		return nil, "", errNotDirectory
	}

	osRoot, err := os.OpenRoot(lexicalRoot)
	if err != nil {
		return nil, "", err
	}

	dotFile, err := osRoot.Open(".")
	if err != nil {
		_ = osRoot.Close()
		return nil, "", err
	}
	defer dotFile.Close()

	dotInfo, err := dotFile.Stat()
	if err != nil {
		_ = osRoot.Close()
		return nil, "", err
	}
	if !dotInfo.IsDir() {
		_ = osRoot.Close()
		return nil, "", errNotDirectory
	}

	// Derive the canonical path directly from the pinned directory handle so NTFS directory
	// junctions, mounted volumes, and symlinks resolve without EvalSymlinks failures or TOCTOU.
	realRoot := lexicalRoot
	if finalPath, finalErr := finalPathFromFile(dotFile); finalErr == nil && finalPath != "" {
		realRoot = filepath.Clean(finalPath)
	}
	return osRoot, realRoot, nil
}

func finalPathFromFile(file *os.File) (string, error) {
	rawConn, err := file.SyscallConn()
	if err != nil {
		return "", err
	}

	var (
		resolved string
		callErr  error
	)
	ctrlErr := rawConn.Control(func(fd uintptr) {
		handle := windows.Handle(fd)
		buf := make([]uint16, windows.MAX_PATH)
		for {
			n, getErr := windows.GetFinalPathNameByHandle(
				handle,
				&buf[0],
				uint32(len(buf)), //nolint:gosec // buffer length is bounded well below math.MaxUint32
				finalPathNormalizedDOS,
			)
			if getErr != nil {
				callErr = getErr
				return
			}
			if n == 0 {
				return
			}
			if int(n) < len(buf) {
				resolved = stripWindowsVerbatimPrefix(windows.UTF16ToString(buf[:n]))
				return
			}
			if n > 1<<16 {
				callErr = windows.ERROR_BUFFER_OVERFLOW
				return
			}
			buf = make([]uint16, int(n)+1)
		}
	})
	if ctrlErr != nil {
		return "", ctrlErr
	}
	if callErr != nil {
		return "", callErr
	}
	return resolved, nil
}

func openRegularHandle(osRoot *os.Root, target containedPath) (*os.File, os.FileInfo, error) {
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
