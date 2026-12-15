// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/windows"
)

func TestBufferWrapWidth_BufferWiderThanWindow(t *testing.T) {
	// A 20-column window over a 120-column screen buffer wraps text at 120 columns.
	info := windows.ConsoleScreenBufferInfo{
		Size:   windows.Coord{X: 120, Y: 9001},
		Window: windows.SmallRect{Left: 0, Top: 0, Right: 19, Bottom: 29},
	}
	assert.Equal(t, 120, bufferWrapWidth(info))
}
