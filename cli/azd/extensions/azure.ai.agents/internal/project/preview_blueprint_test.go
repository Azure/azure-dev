// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"encoding/json"
	"testing"

	"azureaiagent/internal/pkg/agents/agent_api"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestBlueprintAuthorizationPreview(t *testing.T) {
	for _, operation := range []string{"add", "restrict", "unchanged", "omitted"} {
		t.Run(operation, func(t *testing.T) {
			service := previewService(t)
			service.AdditionalProperties.Fields["agentEndpoint"], _ = structpb.NewValue(map[string]any{
				"authorizationSchemes": []any{map[string]any{"type": "AgentBlueprint", "tokenValidationRules": map[string]any{
					"allowedAudiences": []any{"https://private.example.com?sig=private-secret"}, "allowedClients": []any{},
				}}},
			})
			request, inputs := preparePresencePreview(t, service, t.TempDir())
			remote := remotePreviewAgent(request)
			remote.AgentEndpoint = request.AgentEndpoint
			if operation == "add" {
				remote.AgentEndpoint = nil
			} else if operation == "restrict" {
				remote.AgentEndpoint = &agent_api.AgentEndpoint{AuthorizationSchemes: []agent_api.AgentEndpointAuthorizationScheme{
					{Type: agent_api.AgentEndpointAuthSchemeAgentBlueprint},
				}}
			} else if operation == "omitted" {
				delete(service.AdditionalProperties.Fields, "agentEndpoint")
				request, inputs = preparePresencePreview(t, service, t.TempDir())
			}
			result, err := comparePreviewRequest(service.Name, request, remote, inputs)
			require.NoError(t, err)
			if operation == "unchanged" || operation == "omitted" {
				require.Equal(t, "noChange", result.Data.AsMap()["status"])
			} else {
				require.Equal(t, "update", result.Data.AsMap()["status"])
				require.Contains(t, result.Message, "Endpoint authorization")
				require.Contains(t, result.Message, "[redacted]")
			}
			data, err := json.Marshal(result.Data.AsMap())
			require.NoError(t, err)
			require.NotContains(t, string(data), "private-")
			require.NotContains(t, result.Message, "private-")
		})
	}
}
