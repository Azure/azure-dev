// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package foundryendpoint

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsHostUsesASCIICaseMatching(t *testing.T) {
	t.Parallel()

	require.True(t, IsHost("ACCOUNT.SERVICES.AI.AZURE.COM"))
	require.False(t, IsHost("account.serv\u0130ces.ai.azure.com"))
	require.False(t, IsHost("\u212A.services.ai.azure.com"))
}
