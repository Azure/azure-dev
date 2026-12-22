// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package agent_api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBlueprintAuthorizationPatchRoundTrip(t *testing.T) {
	endpoint := &AgentEndpoint{AuthorizationSchemes: []AgentEndpointAuthorizationScheme{
		{Type: AgentEndpointAuthSchemeAzureRbac},
		{Type: AgentEndpointAuthSchemeAgentBlueprint, TokenValidationRules: &TokenValidationRules{
			AllowedClients: []string{}, RequiredScopes: []string{"access_agent"},
		}},
		{Type: AgentEndpointAuthSchemeBotServiceRbac},
	}}
	wire, err := json.Marshal(endpoint)
	require.NoError(t, err)
	transport := &capturingTransport{statusCode: http.StatusOK,
		respBody: `{"name":"agent","agent_endpoint":` + string(wire) + `}`}
	client := newTestClient("https://example.com/api/projects/test", transport)
	response, err := client.PatchAgent(t.Context(), "agent", &PatchAgentRequest{AgentEndpoint: endpoint}, "v1")
	require.NoError(t, err)
	require.Equal(t, http.MethodPatch, transport.lastReq.Method)
	require.Equal(t, "/api/projects/test/agents/agent", transport.lastReq.URL.Path)
	require.Equal(t, "v1", transport.lastReq.URL.Query().Get("api-version"))
	require.JSONEq(t, `{"agent_endpoint":{"authorization_schemes":[{"type":"AzureRbac"},
		{"type":"AgentBlueprint","token_validation_rules":{"allowed_clients":[],"required_scopes":["access_agent"]}},
		{"type":"BotServiceRbac"}]}}`, string(transport.lastBody))
	require.Equal(t, endpoint, response.AgentEndpoint)
	require.Equal(t, 1, transport.requestCount)
	// This authorization feature does not opt agent definitions into credential brokering.
	require.Empty(t, transport.lastReq.Header.Get("Foundry-Features"))
}
