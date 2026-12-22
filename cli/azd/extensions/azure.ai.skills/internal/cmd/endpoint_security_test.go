// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProjectEndpointRejectsUntrustedHosts(t *testing.T) {
	require.NoError(t, validateEndpoint("https://account.services.ai.azure.com/api/projects/project"))
	for _, endpoint := range []string{
		"http://account.services.ai.azure.com/api/projects/project",
		"https://evil.example.com/api/projects/project",
		"https://account.services.ai.azure.com.evil.example.com/api/projects/project",
		"https://user:secret@account.services.ai.azure.com/api/projects/project",
		"https://account.services.ai.azure.com:443/api/projects/project",
	} {
		err := validateEndpoint(endpoint)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	}
}
