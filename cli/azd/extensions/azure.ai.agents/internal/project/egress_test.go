// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"os"
	"path/filepath"
	"testing"

	"azureaiagent/internal/pkg/agents/agent_api"
	"azureaiagent/internal/pkg/agents/agent_yaml"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
)

func TestTokenProtectionDefinitionRoundTrip(t *testing.T) {
	agent := sampleContainerAgent()
	agent.EgressPolicy = &agent_yaml.HostedEgressPolicy{Mode: "audit", CredentialRules: []agent_api.CredentialRule{
		{Name: "storage", Type: "entra", Identity: "agent", Mode: "real", Resource: "https://storage.azure.com"},
	}}
	props, err := AgentDefinitionToServiceProperties(agent, nil)
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{Host: "azure.ai.agent", Name: agent.Name, AdditionalProperties: props}
	actual, hosted, _, _, err := AgentDefinitionFromService(svc)
	require.NoError(t, err)
	require.True(t, hosted)
	require.Equal(t, agent.EgressPolicy, actual.EgressPolicy)

	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "agent.yaml"), []byte(`kind: hosted
name: protected-agent
protocols:
  - protocol: responses
    version: 2.0.0
egressPolicy:
  mode: audit
  credentialRules:
    - name: storage
      type: entra
      identity: agent
      mode: real
      resource: https://storage.azure.com
`), 0o600))
	svc.AdditionalProperties = mustStruct(t, map[string]any{"$ref": "./agent.yaml"})
	actual, hosted, _, err = LoadHostedAgentDefinition(svc, root)
	require.NoError(t, err)
	require.True(t, hosted)
	require.Equal(t, agent.EgressPolicy, actual.EgressPolicy)
}

func TestTokenProtectionUnsupportedKinds(t *testing.T) {
	for _, kind := range []string{"prompt", "voice", "workflow"} {
		t.Run(kind, func(t *testing.T) {
			svc := &azdext.ServiceConfig{Host: "azure.ai.agent", AdditionalProperties: mustStruct(t, map[string]any{
				"kind": kind, "name": "test-agent", "egressPolicy": map[string]any{"credentialRules": []any{}},
			})}
			_, _, _, _, err := AgentDefinitionFromService(svc)
			require.ErrorContains(t, err, "only supported on hosted")
			_, _, _, err = LoadHostedAgentDefinition(svc, t.TempDir())
			require.ErrorContains(t, err, "only supported on hosted")
			_, _, err = PromptAgentFromResolvedService(svc, t.TempDir())
			require.ErrorContains(t, err, "only supported on hosted")
		})
	}
}

func TestTokenProtectionRejectsNoncanonicalPolicyKeys(t *testing.T) {
	for _, kind := range []string{"hosted", "prompt", "voice"} {
		for _, key := range []string{"EgressPolicy", "egresspolicy", "EGRESS_POLICY"} {
			svc := &azdext.ServiceConfig{Host: "azure.ai.agent", AdditionalProperties: mustStruct(t, map[string]any{
				"kind": kind, "name": "test-agent", key: map[string]any{},
			})}
			_, _, _, _, err := AgentDefinitionFromService(svc)
			require.ErrorContains(t, err, "use egressPolicy")
			_, _, err = PromptAgentFromResolvedService(svc, t.TempDir())
			require.ErrorContains(t, err, "use egressPolicy")
		}
	}
}

func TestTokenProtectionSchema(t *testing.T) {
	schema := loadDocSchema(t, filepath.Join("..", ".."))
	for _, kind := range []string{"hosted", "prompt", "voice"} {
		value := map[string]any{
			"kind": kind, "name": "test-agent", "model": "gpt-4.1", "instructions": "Help",
			"egressPolicy": map[string]any{"credentialRules": []any{
				map[string]any{"name": "storage", "type": "entra", "identity": "agent",
					"mode": "real", "resource": "https://storage.azure.com"},
			}},
		}
		if kind == "hosted" {
			require.NoError(t, schema.validate(value))
		} else {
			require.Error(t, schema.validate(value))
		}
	}
}
