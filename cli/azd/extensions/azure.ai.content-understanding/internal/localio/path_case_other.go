// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

//go:build !linux && !darwin

// Leaves filename case and Unicode distinctions unknown on platforms without a capability query.

package localio

// Do not assume case or normalization distinctions on Windows (which can
// access remote filesystems) or on other systems without a capability query.
func directoryNameSemantics(string) NameSemantics { return NameSemantics{} }
