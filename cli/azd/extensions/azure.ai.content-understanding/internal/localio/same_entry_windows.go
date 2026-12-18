// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Resolves Windows path aliases to the long filename stored in the parent directory.

package localio

import (
	"os"

	"golang.org/x/sys/windows"
)

// entryName returns the long name stored in the parent directory, which is
// the same for every case or 8.3 spelling of one entry and differs between
// hard links.
func entryName(path string, _ os.FileInfo) (string, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	var data windows.Win32finddata
	handle, err := windows.FindFirstFile(name, &data)
	if err != nil {
		return "", &os.PathError{Op: "FindFirstFile", Path: path, Err: err}
	}
	if err := windows.FindClose(handle); err != nil {
		return "", &os.PathError{Op: "FindClose", Path: path, Err: err}
	}
	return windows.UTF16ToString(data.FileName[:]), nil
}
