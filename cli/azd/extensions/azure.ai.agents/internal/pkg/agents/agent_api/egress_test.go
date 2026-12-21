// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package agent_api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTokenProtectionRequests(t *testing.T) {
	for _, operation := range []string{"create", "version", "update", "zip create", "zip update"} {
		for _, enabled := range []bool{false, true} {
			t.Run(operation+map[bool]string{false: "/legacy", true: "/protected"}[enabled], func(t *testing.T) {
				transport := &capturingTransport{statusCode: http.StatusOK, respBody: `{"name":"agent","version":"1"}`}
				client := newTestClient("https://example.com/api/projects/test", transport)
				definition := HostedAgentDefinition{Kind: AgentKindHosted}
				if enabled {
					definition.EgressPolicy = &HostedEgressPolicy{CredentialRules: []CredentialRule{
						{Name: "storage", Type: "entra", Identity: "agent", Mode: "real", Resource: "https://storage.azure.com"},
					}}
				}
				request := &CreateAgentVersionRequest{Definition: definition}
				var err error
				switch operation {
				case "create":
					request.DigitalWorkerType = DigitalWorkerTypeM365
					_, err = client.CreateAgentWithHeaders(t.Context(),
						&CreateAgentRequest{Name: "agent", CreateAgentVersionRequest: *request}, "v1",
						map[string]string{"Foundry-Features": "Other=V1Preview"})
				case "version":
					_, err = client.CreateAgentVersion(t.Context(), "agent", request, "v1")
				case "update":
					_, err = client.UpdateAgent(t.Context(), "agent", &UpdateAgentRequest{Definition: definition}, "v1")
				case "zip create":
					_, err = client.CreateAgentFromZip(t.Context(), "agent", request, []byte("zip"), "hash", "v1")
				case "zip update":
					_, err = client.UpdateAgentFromZip(t.Context(), "agent", request, []byte("zip"), "hash", "v1")
				}
				require.NoError(t, err)
				require.Equal(t, 1, transport.requestCount)
				features := transport.lastReq.Header.Get("Foundry-Features")
				require.Equal(t, enabled, strings.Contains(features, "EgressCredentialRules=V1Preview"))
				if operation == "create" {
					require.Contains(t, features, "Other=V1Preview")
					require.Contains(t, features, DigitalWorkerPreviewFeature)
				}
				body := transport.lastBody
				if strings.HasPrefix(operation, "zip") {
					_, params, parseErr := mime.ParseMediaType(transport.lastReq.Header.Get("Content-Type"))
					require.NoError(t, parseErr)
					part, parseErr := multipart.NewReader(bytes.NewReader(body), params["boundary"]).NextPart()
					require.NoError(t, parseErr)
					body, parseErr = io.ReadAll(part)
					require.NoError(t, parseErr)
				}
				var payload struct {
					Definition HostedAgentDefinition `json:"definition"`
				}
				require.NoError(t, json.Unmarshal(body, &payload))
				require.Equal(t, definition.EgressPolicy, payload.Definition.EgressPolicy)
				if enabled {
					var raw map[string]any
					require.NoError(t, json.Unmarshal(body, &raw))
					policy := raw["definition"].(map[string]any)["egress_policy"].(map[string]any)
					require.NotContains(t, policy, "mode")
					require.Equal(t, "real", policy["credential_rules"].([]any)[0].(map[string]any)["mode"])
				}
			})
		}
	}
}

func TestTokenProtectionRejectedByService(t *testing.T) {
	transport := &capturingTransport{
		statusCode: http.StatusForbidden,
		respBody:   `{"error":{"code":"preview_feature_required","message":"not enabled"}}`,
	}
	client := newTestClient("https://example.com/api/projects/test", transport)
	_, err := client.CreateAgentVersion(t.Context(), "agent", &CreateAgentVersionRequest{
		Definition: HostedAgentDefinition{
			AgentDefinition: AgentDefinition{Kind: AgentKindHosted},
			EgressPolicy: &HostedEgressPolicy{CredentialRules: []CredentialRule{
				{Name: "storage", Type: "entra", Identity: "agent", Mode: "real", Resource: "https://storage.azure.com"},
			}},
		},
	}, "v1")
	require.ErrorContains(t, err, "preview_feature_required")
	require.Equal(t, 1, transport.requestCount) // Never retry without the security configuration.
	require.Contains(t, string(transport.lastBody), "credential_rules")
}

func TestTokenProtectionPreviewHeaderDeduplicates(t *testing.T) {
	client, transport := newCaptureClient(http.StatusOK, `{"name":"agent"}`)
	_, err := client.CreateAgentWithHeaders(t.Context(), &CreateAgentRequest{
		Name: "agent",
		Definition: map[string]any{
			"kind": "hosted", "egress_policy": map[string]any{"credential_rules": []any{
				map[string]any{"name": "storage", "type": "entra", "identity": "agent", "mode": "real"},
			}},
		},
	}, "v1", map[string]string{"Foundry-Features": "Other=V1Preview,EgressCredentialRules=V1Preview"})
	require.NoError(t, err)
	require.Equal(t, "Other=V1Preview,EgressCredentialRules=V1Preview",
		transport.requests[0].Header.Get("Foundry-Features"))
}

func TestTokenProtectionMapEmptyPolicyNormalization(t *testing.T) {
	for _, operation := range []string{"version", "zip"} {
		for _, policy := range []string{`{}`, `{"credential_rules":[]}`} {
			t.Run(operation+policy, func(t *testing.T) {
				var definition map[string]any
				require.NoError(t, json.Unmarshal([]byte(
					`{"kind":"hosted","image":"example:v1","future_field":"keep","egress_policy":`+policy+`}`),
					&definition))
				transport := &capturingTransport{statusCode: http.StatusOK, respBody: `{"name":"agent","version":"1"}`}
				client := newTestClient("https://example.com/api/projects/test", transport)
				request := &CreateAgentVersionRequest{Definition: definition}
				var err error
				if operation == "zip" {
					_, err = client.CreateAgentFromZip(t.Context(), "agent", request, []byte("zip"), "hash", "v1")
				} else {
					_, err = client.CreateAgentVersion(t.Context(), "agent", request, "v1")
				}
				require.NoError(t, err)
				require.Contains(t, string(transport.lastBody), `"future_field":"keep"`)
				require.NotContains(t, string(transport.lastBody), "egress_policy")
				require.Empty(t, transport.lastReq.Header.Get("Foundry-Features"))
			})
		}
	}
}

func TestTokenProtectionWritesRejectInlineMode(t *testing.T) {
	for _, operation := range []string{"create", "version", "update", "zip create", "zip update"} {
		for _, value := range []any{"audit", "enforced", "", nil, false} {
			t.Run(fmt.Sprintf("%s/%v", operation, value), func(t *testing.T) {
				transport := &capturingTransport{statusCode: http.StatusOK, respBody: `{"name":"agent","version":"1"}`}
				client := newTestClient("https://example.com/api/projects/test", transport)
				definition := map[string]any{"kind": "hosted", "egress_policy": map[string]any{
					"mode": value, "credential_rules": []any{}, "future_field": "preserve",
				}}
				request := &CreateAgentVersionRequest{Definition: definition}
				var err error
				switch operation {
				case "create":
					_, err = client.CreateAgent(t.Context(), &CreateAgentRequest{Name: "agent", Definition: definition}, "v1")
				case "version":
					_, err = client.CreateAgentVersion(t.Context(), "agent", request, "v1")
				case "update":
					_, err = client.UpdateAgent(t.Context(), "agent", &UpdateAgentRequest{Definition: definition}, "v1")
				case "zip create":
					_, err = client.CreateAgentFromZip(t.Context(), "agent", request, []byte("zip"), "hash", "v1")
				case "zip update":
					_, err = client.UpdateAgentFromZip(t.Context(), "agent", request, []byte("zip"), "hash", "v1")
				}
				require.ErrorContains(t, err, InlineEgressModeUnsupportedMessage)
				require.Zero(t, transport.requestCount)
				require.Contains(t, definition["egress_policy"], "mode", "do not mutate caller-owned configuration")
			})
		}
	}
}
