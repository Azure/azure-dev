// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package foundryendpoint

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsHostUsesASCIICaseMatching(t *testing.T) {
	t.Parallel()

	require.True(t, IsHost("ACCOUNT.SERVICES.AI.AZURE.COM"))
	require.False(t, IsHost("account.serv\u0130ces.ai.azure.com"))
	require.False(t, IsHost("\u212A.services.ai.azure.com"))
}

func TestIsHostDNSLabelRules(t *testing.T) {
	t.Parallel()

	label := strings.Repeat("a", 63)
	prefix := strings.Repeat(label+".", 3)
	remaining := 253 - len(prefix) - len(HostSuffix)
	cases := []struct {
		name string
		host string
		want bool
	}{
		{"multi-label prefix", "project.region" + HostSuffix, true},
		{"maximum label", label + HostSuffix, true},
		{"label too long", label + "a" + HostSuffix, false},
		{"maximum hostname", prefix + strings.Repeat("a", remaining) + HostSuffix, true},
		{"hostname too long", prefix + strings.Repeat("a", remaining+1) + HostSuffix, false},
		{"leading hyphen", "-project" + HostSuffix, false},
		{"trailing hyphen", "project-" + HostSuffix, false},
		{"invalid character", "project_region" + HostSuffix, false},
		{"empty label", "project..region" + HostSuffix, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, IsHost(tc.host))
		})
	}
}
