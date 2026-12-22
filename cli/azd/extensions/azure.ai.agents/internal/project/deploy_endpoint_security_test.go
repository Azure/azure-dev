// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeployProjectEndpointRejectsUntrustedOrigins(t *testing.T) {
	got, err := validateDeployProjectEndpoint("https://account.services.ai.azure.com/api/projects/project/")
	require.NoError(t, err)
	require.Equal(t, "https://account.services.ai.azure.com/api/projects/project", got)
	for _, endpoint := range []string{
		"http://account.services.ai.azure.com/api/projects/project",
		"https://evil.example.com/api/projects/project",
		"https://account.services.ai.azure.com.evil.example.com/api/projects/project",
		"https://user:secret@account.services.ai.azure.com/api/projects/project",
		"https://account.services.ai.azure.com:443/api/projects/project",
	} {
		_, err := validateDeployProjectEndpoint(endpoint)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	}
}
