// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package ioc

// binding records a scoped registration to replay with a fresh cache in child scopes.
type binding struct {
	name     string
	resolver any
}
