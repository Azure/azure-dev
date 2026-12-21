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

func TestTokenProtectionPreviewChanges(t *testing.T) {
	for _, operation := range []string{"add", "update", "remove", "clear", "unchanged"} {
		t.Run(operation, func(t *testing.T) {
			service := previewService(t)
			service.AdditionalProperties.Fields["egressPolicy"], _ = structpb.NewValue(map[string]any{
				"credentialRules": []any{map[string]any{"name": "private-policy", "type": "entra", "identity": "agent",
					"mode": "real", "resource": "https://private.example.com?sig=private-secret"}},
			})
			request, inputs := preparePresencePreview(t, service, t.TempDir())
			remote := remotePreviewAgent(request)
			hosted := request.Definition.(agent_api.HostedAgentDefinition)
			switch operation {
			case "add":
				hosted.EgressPolicy = nil
				remote.Versions.Latest.Definition = hosted
			case "update":
				hosted.EgressPolicy = &agent_api.HostedEgressPolicy{CredentialRules: []agent_api.CredentialRule{
					{Name: "other", Type: "entra", Identity: "agent", Mode: "real", Resource: "https://other.example.com"},
				}}
				remote.Versions.Latest.Definition = hosted
			case "remove":
				delete(service.AdditionalProperties.Fields, "egressPolicy")
				request, inputs = preparePresencePreview(t, service, t.TempDir())
			case "clear":
				remote.Versions.Latest.Definition = hosted
				service.AdditionalProperties.Fields["egressPolicy"], _ = structpb.NewValue(map[string]any{
					"credentialRules": []any{},
				})
				request, inputs = preparePresencePreview(t, service, t.TempDir())
			}
			result, err := comparePreviewRequest(service.Name, request, remote, inputs)
			require.NoError(t, err)
			if operation == "unchanged" {
				require.Equal(t, "noChange", result.Data.AsMap()["status"])
				require.Empty(t, result.Data.AsMap()["changes"])
			} else {
				require.Equal(t, "update", result.Data.AsMap()["status"])
				require.Contains(t, result.Message, "Credential policy")
				require.Contains(t, result.Message, "definition.egress_policy.")
				require.Contains(t, result.Message, "[redacted]")
			}
			data, err := json.Marshal(result.Data.AsMap())
			require.NoError(t, err)
			require.NotContains(t, string(data), "private-")
			require.NotContains(t, result.Message, "private-")
		})
	}
}
