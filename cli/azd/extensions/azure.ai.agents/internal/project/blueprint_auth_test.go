// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"azureaiagent/internal/pkg/agents/agent_api"
	"azureaiagent/internal/pkg/agents/agent_yaml"
	"azureaiagent/internal/pkg/envkey"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
)

func TestBlueprintAuthDefinitionRoundTrip(t *testing.T) {
	agent := sampleContainerAgent()
	agent.AgentEndpoint = &agent_yaml.AgentEndpoint{AuthorizationSchemes: []agent_yaml.AuthorizationScheme{
		{Type: "AzureRbac"},
		{Type: "AgentBlueprint", TokenValidationRules: &agent_yaml.TokenValidationRules{
			AllowedClients: []string{}, RequiredScopes: []string{"access_agent"},
		}},
	}}
	props, err := AgentDefinitionToServiceProperties(agent, nil)
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{Name: "local-service", Host: "azure.ai.agent", AdditionalProperties: props}
	actual, hosted, _, _, err := AgentDefinitionFromService(svc)
	require.NoError(t, err)
	require.True(t, hosted)
	require.Equal(t, agent.AgentEndpoint, actual.AgentEndpoint)
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "auth.yaml"), []byte(`agentEndpoint:
  authorizationSchemes:
    - type: AzureRbac
    - type: AgentBlueprint
      tokenValidationRules:
        allowedClients: []
        requiredScopes: [access_agent]
`), 0o600))
	svc.AdditionalProperties = mustStruct(t, map[string]any{"kind": "hosted", "name": agent.Name, "$ref": "./auth.yaml"})
	usesFile, err := AgentDefinitionUsesFileRef(svc, root)
	require.NoError(t, err)
	require.False(t, usesFile, "settings-only reference is not a complete file-owned definition")
	actual, hosted, _, err = LoadHostedAgentDefinition(svc, root)
	require.NoError(t, err)
	require.True(t, hosted)
	require.Equal(t, agent.AgentEndpoint, actual.AgentEndpoint)
}

func TestBlueprintClientIDOrdinaryHosted(t *testing.T) {
	for _, blueprint := range []*agent_api.BlueprintInfo{{ClientID: " client-id "}, nil} {
		env := &stubEnvServer{values: map[string]string{envkey.AgentBlueprintClientID("local-service"): "old-id"}}
		provider := &AgentServiceTargetProvider{azdClient: newEnvTestClient(t, env), env: &azdext.Environment{Name: "test"}}
		err := provider.registerAgentEnvironmentVariables(t.Context(),
			map[string]string{"FOUNDRY_PROJECT_ENDPOINT": "https://account.services.ai.azure.com/api/projects/test"},
			&azdext.ServiceConfig{Name: "local-service"},
			&agent_api.AgentVersionObject{Name: "different-remote-name", Version: "1", Blueprint: blueprint},
			nil, "", "", false, ActivityProfile{}, nil)
		require.NoError(t, err)
		if blueprint == nil {
			require.Empty(t, env.values[envkey.AgentBlueprintClientID("local-service")])
		} else {
			require.Equal(t, "client-id", env.values[envkey.AgentBlueprintClientID("local-service")])
		}
	}
}

func TestBlueprintAuthorizationSchemas(t *testing.T) {
	for _, test := range []struct {
		scheme string
		valid  bool
	}{
		{`{"type":"AgentBlueprint"}`, true},
		{`{"type":"AzureRbac"}`, true},
		{`{"type":"AgentBlueprint","tokenValidationRules":{"allowedClients":[]}}`, true},
		{`{"type":"AgentBlueprint","tokenValidationRules":{"allowedClients":null}}`, true},
		{`{"type":"AgentBlueprint","tokenValidationRules":{"requiredScopes":[]}}`, false},
		{`{"type":"AgentBlueprint","tokenValidationRules":{"requiredScopes":["api://a/access_agent"]}}`, false},
		{`{"type":"AgentBlueprint","tokenValidationRules":{"allowedclients":[]}}`, false},
		{`{"type":"AzureRbac","tokenValidationRules":{}}`, false},
		{`{"type":"AgentBlueprint","isolationKeySource":{"kind":"Header"}}`, false},
		{`{"type":"AgentBlueprint","isolationKeySource":{"kind":"Entra","allowedClients":["client"]}}`, false},
		{`{"type":"AgentBlueprint","isolationKeySource":{"kind":"Header","allowedClients":["client"]},
		"tokenValidationRules":{"allowedClients":["client"]}}`, true},
	} {
		var scheme any
		require.NoError(t, json.Unmarshal([]byte(test.scheme), &scheme))
		value := map[string]any{"kind": "hosted", "name": "test-agent", "agentEndpoint": map[string]any{
			"authorizationSchemes": []any{scheme},
		}}
		for name, schema := range tokenProtectionSchemas(t) {
			err := schema.Validate(value)
			if test.valid {
				require.NoError(t, err, "%s: %s", name, test.scheme)
			} else {
				require.Error(t, err, "%s: %s", name, test.scheme)
			}
		}
	}
}

func TestBlueprintAuthUnsupportedKinds(t *testing.T) {
	for _, kind := range []string{"prompt", "voice", "workflow"} {
		props := map[string]any{"kind": kind, "name": "test-agent", "agentEndpoint": map[string]any{
			"authorizationSchemes": []any{map[string]any{"type": "AgentBlueprint"}},
		}}
		svc := &azdext.ServiceConfig{Name: "test-agent", Host: "azure.ai.agent", AdditionalProperties: mustStruct(t, props)}
		_, err := ValidateAgentServiceDefinition(svc, t.TempDir())
		require.ErrorContains(t, err, "hosted agents only")
	}
}

func TestBlueprintAuthRejectsNestedReferences(t *testing.T) {
	for _, source := range []string{"inline", "root"} {
		root := t.TempDir()
		values := map[string]any{"kind": "hosted", "name": "test-agent", "agentEndpoint": map[string]any{
			"authorizationSchemes": []any{map[string]any{"type": "AgentBlueprint", "tokenValidationRules": map[string]any{
				"$ref": "./rules.yaml", "allowedClients": nil,
			}}},
		}}
		if source == "root" {
			data, err := json.Marshal(values)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(root, "agent.json"), data, 0o600))
			values = map[string]any{"$ref": "./agent.json", "agentEndpoint": map[string]any{}}
		}
		svc := &azdext.ServiceConfig{Name: "test-agent", Host: "azure.ai.agent", AdditionalProperties: mustStruct(t, values)}
		_, err := ValidateAgentServiceDefinition(svc, root)
		require.ErrorContains(t, err, "file references inside agentEndpoint are not supported")
	}
}
