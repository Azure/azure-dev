// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"golang.org/x/sys/windows"

	"github.com/azure/azure-dev/cli/azd/pkg/ux"
)

// terminalWrapWidth returns the column where the console wraps text. A classic Windows console
// can have a screen buffer wider than its visible window, and text wraps at the buffer width,
// while ux.ConsoleWidth reports the window width. Using the window width there would over-count
// rows and erase output above the progress table.
func terminalWrapWidth() int {
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(windows.Stdout, &info); err == nil {
		if width := bufferWrapWidth(info); width > 0 {
			return width
		}
	}
	return ux.ConsoleWidth()
}

// bufferWrapWidth returns the wrap width from console screen buffer info: the buffer width,
// not the visible window width.
func bufferWrapWidth(info windows.ConsoleScreenBufferInfo) int {
	return int(info.Size.X)
}
