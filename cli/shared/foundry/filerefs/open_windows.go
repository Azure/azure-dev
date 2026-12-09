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
