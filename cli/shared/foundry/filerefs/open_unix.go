// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build unix

package filerefs

import (
	"cmp"
	"os"
	"path/filepath"
	"syscall"
)

type rootExtra struct{}

func buildRootExtra(_, _ string) rootExtra {
	return rootExtra{}
}

func (r *Root) relWithinOpenedRoot(cleaned string) (string, bool) {
	if rel, ok := relWithinRoot(r.lexicalRoot, cleaned); ok {
		return rel, true
	}
	if r.realRoot != r.lexicalRoot {
		return relWithinRoot(r.realRoot, cleaned)
	}
	return "", false
}

func platformSupported() bool {
	return true
}

func normalizeRootInput(p string) (string, error) {
	return p, nil
}

func openHandleConfinedRoot(lexicalRoot string) (*os.Root, string, error) {
	// Stat before os.OpenRoot so a FIFO passed as projectRoot fails immediately instead of
	// blocking inside Go's open(name, O_CLOEXEC, 0).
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

	dotInfo, err := osRoot.Stat(".")
	if err != nil {
		_ = osRoot.Close()
		return nil, "", err
	}
	if !dotInfo.IsDir() {
		_ = osRoot.Close()
		return nil, "", errNotDirectory
	}

	realRoot := lexicalRoot
	if evalRoot, evalErr := filepath.EvalSymlinks(lexicalRoot); evalErr == nil {
		if evalInfo, evalStatErr := os.Stat(evalRoot); evalStatErr == nil && os.SameFile(dotInfo, evalInfo) {
			realRoot = filepath.Clean(evalRoot)
		}
	}
	return osRoot, realRoot, nil
}

func openRegularHandle(osRoot *os.Root, target containedPath) (*os.File, os.FileInfo, error) {
	// O_NONBLOCK prevents opening a FIFO from hanging before fstat verifies a regular file;
	// O_NOCTTY prevents acquiring a controlling terminal if a target resolves to a TTY device.
	file, err := osRoot.OpenFile(target.relOS, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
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

	// Clear O_NONBLOCK now that fstat confirmed a regular file so subsequent reads on
	// network or FUSE filesystems block normally instead of failing with EAGAIN.
	rawConn, err := file.SyscallConn()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	var setErr error
	if ctrlErr := rawConn.Control(func(fd uintptr) {
		setErr = syscall.SetNonblock(int(fd), false) //nolint:gosec // Unix file descriptors fit in int
	}); ctrlErr != nil || setErr != nil {
		_ = file.Close()
		return nil, nil, cmp.Or(setErr, ctrlErr)
	}
	return file, info, nil
}
