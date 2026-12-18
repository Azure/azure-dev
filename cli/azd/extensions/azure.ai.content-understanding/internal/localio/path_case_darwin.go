// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Queries filename case sensitivity on macOS without assuming that Unicode variants are distinct.

package localio

import "golang.org/x/sys/unix"

func directoryNameSemantics(path string) NameSemantics {
	const pcCaseSensitive = 11 // _PC_CASE_SENSITIVE in Darwin's unistd.h.
	value, err := unix.Pathconf(path, pcCaseSensitive)
	// Case-sensitive APFS and HFS+ can still alias canonically equivalent
	// spellings. Pathconf only answers the case question.
	return NameSemantics{CaseDistinct: err == nil && value == 1}
}
