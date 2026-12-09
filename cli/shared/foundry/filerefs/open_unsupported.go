// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build !unix && !windows

package filerefs

import (
	"os"

	"github.com/azure/azure-dev/cli/shared/foundry/ferrors"
)

type rootExtra struct{}

func buildRootExtra(_, _ string) rootExtra {
	return rootExtra{}
}

func (r *Root) relWithinOpenedRoot(_ string) (string, bool) {
	return "", false
}

func platformSupported() bool {
	return false
}

func normalizeRootInput(p string) (string, error) {
	return p, nil
}

func openHandleConfinedRoot(_ string) (*os.Root, string, error) {
	return nil, "", ferrors.InvalidFileRefInternal(
		"handle-confined file resolution is not supported on this platform",
	)
}

func openRegularHandle(_ *os.Root, _ containedPath) (*os.File, os.FileInfo, error) {
	return nil, nil, ferrors.InvalidFileRefInternal(
		"handle-confined file resolution is not supported on this platform",
	)
}
