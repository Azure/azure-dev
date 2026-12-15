// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build !windows

package cmd

import "github.com/azure/azure-dev/cli/azd/pkg/ux"

// terminalWrapWidth returns the column where the terminal wraps text.
func terminalWrapWidth() int {
	return ux.ConsoleWidth()
}
