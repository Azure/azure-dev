// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build !windows

package filerefs

import (
	"os"
	"path/filepath"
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

func normalizeRootInput(p string) (string, error) {
	return p, nil
}

func openHandleConfinedRoot(lexicalRoot string) (*os.Root, string, error) {
	// Stat before os.OpenRoot so non-directories (such as regular files or FIFOs) fail
	// immediately instead of blocking on open.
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
