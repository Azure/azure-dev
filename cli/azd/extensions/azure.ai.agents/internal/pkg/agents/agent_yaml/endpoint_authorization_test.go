// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package agent_yaml

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestBlueprintAuthorizationMapping(t *testing.T) {
	var endpoint AgentEndpoint
	require.NoError(t, json.Unmarshal([]byte(`{"authorizationSchemes":[
		{"type":"AzureRbac","isolationKeySource":{"kind":"Entra"}},
		{"type":"AgentBlueprint","isolationKeySource":{"kind":"Entra"},"tokenValidationRules":{
		"allowedAudiences":[],"allowedTenants":["tenant"],"allowedClients":[],
		"allowedPrincipals":["principal"],"requiredScopes":["access_agent"]}}]}`), &endpoint))
	request, err := createAgentAPIRequest(AgentDefinition{Kind: AgentKindHosted, Name: "test-agent"}, nil, &endpoint, nil)
	require.NoError(t, err)
	data, err := json.Marshal(request.AgentEndpoint)
	require.NoError(t, err)
	require.JSONEq(t, `{"authorization_schemes":[
		{"type":"AzureRbac","isolation_key_source":{"kind":"Entra"}},
		{"type":"AgentBlueprint","isolation_key_source":{"kind":"Entra"},"token_validation_rules":{
		"allowed_audiences":[],"allowed_tenants":["tenant"],"allowed_clients":[],
		"allowed_principals":["principal"],"required_scopes":["access_agent"]}}]}`, string(data))

	for _, value := range []string{`{}`, `{"tokenValidationRules":null}`} {
		var scheme AuthorizationScheme
		require.NoError(t, json.Unmarshal([]byte(value), &scheme))
		require.Nil(t, scheme.TokenValidationRules)
	}
	request, err = createAgentAPIRequest(AgentDefinition{Name: "test-agent"}, nil, nil, nil)
	require.NoError(t, err)
	require.Nil(t, request.AgentEndpoint)
}

func TestBlueprintAuthorizationValidation(t *testing.T) {
	for _, test := range []struct{ value, errorText string }{
		{`{}`, ""},
		{`{"authorizationSchemes":null}`, ""},
		{`{"authorizationSchemes":[]}`, "must not be empty"},
		{`{"authorizationSchemes":[{"type":"AgentBlueprint"},{"type":"AgentBlueprint"}]}`, "duplicates"},
		{`{"authorizationSchemes":[{"type":"AzureRbac"},{"type":"Entra"}]}`, "alias"},
		{`{"authorizationSchemes":[{"type":"Entra","isolationKeySource":{}}]}`, "kind"},
		{`{"authorizationSchemes":[{"type":"AgentBlueprint"}]}`, ""},
		{`{"authorizationSchemes":[{"type":"Entra"},{"type":"BotServiceRbac"}]}`, ""},
		{`{"authorizationSchemes":[{"type":"AgentBlueprint","tokenValidationRules":{"allowedClients":[]}}]}`, ""},
		{`{"authorizationSchemes":[{"type":"AgentBlueprint","tokenValidationRules":{"requiredScopes":[]}}]}`, "must not be empty"},
		{`{"authorizationSchemes":[{"type":"AgentBlueprint","tokenValidationRules":{"allowedTenants":[""]}}]}`, "nonempty"},
		{`{"authorizationSchemes":[{"type":"AzureRbac","tokenValidationRules":{}}]}`, "only supported"},
		{`{"authorizationSchemes":[{"type":"AgentBlueprint","tokenValidationRules":{"requiredScopes":["api://x/access_agent"]}}]}`, "permission names"},
		{`{"authorizationSchemes":[{"type":"AgentBlueprint","tokenValidationRules":{"allowedclients":[]}}]}`, "unknown"},
		{`{"authorizationSchemes":[{"type":"AgentBlueprint","token_validation_rules":{}}]}`, "unknown"},
		{`{"authorization_schemes":[{"type":"AgentBlueprint"}]}`, "unknown"},
		{`{"authorizationSchemes":[{"Type":"AgentBlueprint"}]}`, "unknown"},
		{`{"authorizationSchemes":[{"type":"AgentBlueprint","isolationKeySource":{"kind":"Header"}}]}`, "both"},
		{`{"authorizationSchemes":[{"type":"Entra","isolationKeySource":{"kind":"Header","allowedClients":["client"]}}]}`, "requires"},
	} {
		t.Run(test.value, func(t *testing.T) {
			var value any
			require.NoError(t, json.Unmarshal([]byte(test.value), &value))
			err := ValidateEndpointAuthorizationProperties(map[string]any{"kind": "hosted", "agentEndpoint": value})
			if test.errorText == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.errorText)
			}
		})
	}
	endpoint := &AgentEndpoint{AuthorizationSchemes: []AuthorizationScheme{{Type: "AgentBlueprint",
		TokenValidationRules: &TokenValidationRules{AllowedClients: strings.Fields(strings.Repeat("client ", 11))}}}}
	require.ErrorContains(t, validateEndpointAuthorization(endpoint), "at most 10")
	endpoint.AuthorizationSchemes[0].TokenValidationRules.AllowedClients = make([]string, 10)
	for i := range 10 {
		endpoint.AuthorizationSchemes[0].TokenValidationRules.AllowedClients[i] = "client"
	}
	require.NoError(t, validateEndpointAuthorization(endpoint))
}

func TestBlueprintAuthorizationListPresence(t *testing.T) {
	for _, field := range []string{"allowedAudiences", "allowedTenants", "allowedClients", "allowedPrincipals"} {
		for _, value := range []string{"null", "[]", `["value"]`} {
			var rules TokenValidationRules
			require.NoError(t, json.Unmarshal([]byte(`{"`+field+`":`+value+`}`), &rules))
			encoded, err := json.Marshal(rules)
			require.NoError(t, err)
			if value == "null" {
				require.JSONEq(t, `{}`, string(encoded))
			} else {
				require.JSONEq(t, `{"`+field+`":`+value+`}`, string(encoded))
			}
			// Internal YAML projection must retain explicit [] as well.
			data, err := yaml.Marshal(rules)
			require.NoError(t, err)
			var readBack TokenValidationRules
			require.NoError(t, yaml.Unmarshal(data, &readBack))
			require.Equal(t, rules, readBack)
		}
	}
}

func TestBlueprintLegacyEndpointRequestUnchanged(t *testing.T) {
	request, err := createAgentAPIRequest(AgentDefinition{Name: "test-agent"}, nil,
		&AgentEndpoint{AuthorizationSchemes: []AuthorizationScheme{
			{Type: "Entra", IsolationKeySource: &IsolationKeySource{Kind: "Entra"}},
			{Type: "BotServiceRbac"},
		}}, nil)
	require.NoError(t, err)
	data, err := json.Marshal(request.AgentEndpoint)
	require.NoError(t, err)
	require.JSONEq(t, `{"authorization_schemes":[
		{"type":"Entra","isolation_key_source":{"kind":"Entra"}}, {"type":"BotServiceRbac"}]}`, string(data))
}

func TestBlueprintDirectYAMLListPresence(t *testing.T) {
	var endpoint AgentEndpoint
	require.NoError(t, yaml.Unmarshal([]byte(`authorization_schemes:
  - type: AzureRbac
    isolation_key_source:
      kind: Entra
  - type: AgentBlueprint
    isolation_key_source:
      kind: Entra
    token_validation_rules:
      allowed_clients: []
      required_scopes: [access_agent]
`), &endpoint))
	require.NoError(t, validateEndpointAuthorization(&endpoint))
	request, err := createAgentAPIRequest(AgentDefinition{Kind: AgentKindHosted, Name: "test-agent"}, nil, &endpoint, nil)
	require.NoError(t, err)
	require.NotNil(t, request.AgentEndpoint.AuthorizationSchemes[1].TokenValidationRules.AllowedClients)
	require.Empty(t, request.AgentEndpoint.AuthorizationSchemes[1].TokenValidationRules.AllowedClients)
	encoded, err := yaml.Marshal(endpoint)
	require.NoError(t, err)
	var actual AgentEndpoint
	require.NoError(t, yaml.Unmarshal(encoded, &actual))
	require.Equal(t, endpoint, actual)
}

func TestBlueprintHeaderIsolationMapping(t *testing.T) {
	endpoint := &AgentEndpoint{AuthorizationSchemes: []AuthorizationScheme{{Type: "AgentBlueprint",
		IsolationKeySource:   &IsolationKeySource{Kind: "Header", AllowedClients: []string{"client"}},
		TokenValidationRules: &TokenValidationRules{AllowedClients: []string{"client"}},
	}}}
	request, err := createAgentAPIRequest(AgentDefinition{Name: "test-agent"}, nil, endpoint, nil)
	require.NoError(t, err)
	data, err := json.Marshal(request.AgentEndpoint.AuthorizationSchemes[0])
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"AgentBlueprint","isolation_key_source":{"kind":"Header","allowed_clients":["client"]},
		"token_validation_rules":{"allowed_clients":["client"]}}`, string(data))
}
