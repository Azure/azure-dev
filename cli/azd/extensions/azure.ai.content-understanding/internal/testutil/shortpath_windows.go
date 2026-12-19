// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Provides the Windows short-path lookup used by path alias tests.

package testutil

import (
	"fmt"

	"golang.org/x/sys/windows"
)

func ShortPath(path string) (string, error) {
	input, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	const size uint32 = 32768
	buffer := make([]uint16, size)
	length, err := windows.GetShortPathName(input, &buffer[0], size)
	if err != nil {
		return "", err
	}
	if length >= size {
		return "", fmt.Errorf("GetShortPathNameW returned a path exceeding the buffer")
	}
	return windows.UTF16ToString(buffer[:length]), nil
}
