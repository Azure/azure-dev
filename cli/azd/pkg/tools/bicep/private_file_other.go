// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build !windows

package bicep

// restrictToCurrentUser is a no-op on Unix-like systems, where the 0o600 mode used
// when the file is created already limits access to the owner.
func restrictToCurrentUser(string) error {
	return nil
}
