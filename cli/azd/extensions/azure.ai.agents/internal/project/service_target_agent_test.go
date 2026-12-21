// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"azureaiagent/internal/cmd/nextstep"
	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/featureflags"
	"azureaiagent/internal/pkg/agents/agent_api"
	"azureaiagent/internal/pkg/agents/agent_yaml"
	"azureaiagent/internal/pkg/botservice"
	"azureaiagent/internal/pkg/envkey"
	"azureaiagent/internal/pkg/recordproxy"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/braydonk/yaml"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestVoiceAgentInlineServicePropertiesRoundTrip_BYOM(t *testing.T) {
	instructions := "Route callers to the right team."
	voice := "alloy"
	store := true
	props, err := VoiceAgentDefinitionToServiceProperties(agent_yaml.VoiceAgent{
		Kind:         agent_yaml.AgentKindPromptVoice,
		Name:         "voice-agent",
		ModelType:    agent_yaml.VoiceModelTypeSelfDeployed,
		Model:        &agent_yaml.Model{Id: "my-realtime-deployment"},
		Instructions: &instructions,
		Voice:        &voice,
		Store:        &store,
		Telephony: &agent_yaml.VoiceTelephony{Bindings: []agent_yaml.VoiceTelephonyBinding{
			{Provider: "twilio", Identifier: "+14255550123", Connection: "telephony-twilio"},
		}},
	}, nil)
	require.NoError(t, err)

	svc := &azdext.ServiceConfig{
		Name:                 "voice-agent",
		Host:                 "azure.ai.agent",
		AdditionalProperties: props,
	}
	got, found, err := VoiceAgentFromResolvedService(svc, t.TempDir())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, agent_yaml.AgentKindPromptVoice, got.Kind)
	require.Equal(t, "voice-agent", got.Name)
	require.Equal(t, agent_yaml.VoiceModelTypeSelfDeployed, got.ModelType)
	require.NotNil(t, got.Model)
	require.Equal(t, "my-realtime-deployment", got.Model.Id)
	require.NotNil(t, got.Instructions)
	require.Equal(t, instructions, *got.Instructions)
	require.NotNil(t, got.Voice)
	require.Equal(t, voice, *got.Voice)
	require.NotNil(t, got.Store)
	require.Equal(t, store, *got.Store)
	require.NotNil(t, got.Telephony)
	require.Len(t, got.Telephony.Bindings, 1)
	require.Equal(t, "twilio", got.Telephony.Bindings[0].Provider)
	require.Equal(t, "+14255550123", got.Telephony.Bindings[0].Identifier)
	require.Equal(t, "telephony-twilio", got.Telephony.Bindings[0].Connection)
}

func TestVoiceTelephonyTransferTargetsRoundTrip_OmittedVersusEmpty(t *testing.T) {
	for _, test := range []struct {
		name    string
		targets []map[string]any
		isNil   bool
	}{
		{name: "omitted", targets: nil, isNil: true},
		{name: "explicit empty", targets: []map[string]any{}, isNil: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			props, err := VoiceAgentDefinitionToServiceProperties(agent_yaml.VoiceAgent{
				Kind: agent_yaml.AgentKindPromptVoice, Name: "voice-agent",
				ModelType: agent_yaml.VoiceModelTypeManaged,
				Model:     &agent_yaml.Model{Id: "gpt-realtime"},
				Telephony: &agent_yaml.VoiceTelephony{Bindings: []agent_yaml.VoiceTelephonyBinding{{
					Provider: "twilio", Identifier: "+14255550123", Connection: "connection",
					TransferTargets: test.targets,
				}}},
			}, nil)
			require.NoError(t, err)
			svc := &azdext.ServiceConfig{
				Name: "voice-agent", Host: "azure.ai.agent", AdditionalProperties: props,
			}
			got, found, err := VoiceAgentFromResolvedService(svc, t.TempDir())
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, test.isNil, got.Telephony.Bindings[0].TransferTargets == nil)
		})
	}
}

func TestAgentDefinitionFromStruct_RejectsTelephonyOnHosted(t *testing.T) {
	props, err := structpb.NewStruct(map[string]any{
		"kind":      "hosted",
		"name":      "hosted-agent",
		"telephony": map[string]any{"bindings": []any{}},
	})
	require.NoError(t, err)

	_, _, err = agentDefinitionFromStruct(props, "repo.azurecr.io/agent:latest", nil)
	require.ErrorContains(t, err, "telephony bindings are only supported")
}

func TestVoiceAgentInlineServicePropertiesRoundTrip_HostedAgent(t *testing.T) {
	props, err := VoiceAgentDefinitionToServiceProperties(agent_yaml.VoiceAgent{
		Kind: agent_yaml.AgentKindPromptVoice,
		Name: "voice-wrapper",
		ConversationEngine: &agent_yaml.VoiceConversationEngine{
			Type:    "hosted_agent",
			Name:    "voice-target",
			Version: "deployed",
		},
	}, nil)
	require.NoError(t, err)

	svc := &azdext.ServiceConfig{
		Name:                 "voice-wrapper",
		Host:                 "azure.ai.agent",
		AdditionalProperties: props,
	}
	got, found, err := VoiceAgentFromResolvedService(svc, t.TempDir())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "hosted_agent", got.ConversationEngine.Type)
	require.Equal(t, "voice-target", got.ConversationEngine.Name)
	require.Equal(t, "deployed", got.ConversationEngine.Version)
}

func TestVoiceAgentInlineServicePropertiesRoundTrip_GPTLive(t *testing.T) {
	store := false
	rate := 24000
	props, err := VoiceAgentDefinitionToServiceProperties(agent_yaml.VoiceAgent{
		Kind: agent_yaml.AgentKindVoice, Name: "gpt-live",
		SubProtocol: agent_yaml.VoiceSubProtocolLive,
		ModelType:   agent_yaml.VoiceModelTypeSelfDeployed,
		Model:       &agent_yaml.Model{Id: "gpt-live-1"},
		Store:       &store,
		Audio: &agent_yaml.VoiceAudio{
			Format: &agent_yaml.VoiceAudioFormat{Type: "audio/pcm", Rate: &rate},
			Output: &agent_yaml.VoiceAudioOutput{Voice: &agent_yaml.VoiceConfig{LiveName: "marin"}},
		},
		Delegation: &agent_yaml.LiveVoiceDelegation{
			Type: "foundry_managed_agent", AgentName: "teacher", AgentVersion: "3",
		},
	}, nil)
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{Name: "gpt-live", Host: "azure.ai.agent", AdditionalProperties: props}
	got, found, err := VoiceAgentFromResolvedService(svc, t.TempDir())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, agent_yaml.VoiceSubProtocolLive, got.SubProtocol)
	require.Equal(t, 24000, *got.Audio.Format.Rate)
	require.Equal(t, "marin", got.Audio.Output.Voice.LiveName)
	require.Equal(t, "teacher", got.Delegation.AgentName)
	require.NotNil(t, got.Store)
	require.False(t, *got.Store)
}

func TestBuildGPTLiveWSProtocolURL(t *testing.T) {
	t.Parallel()
	require.Equal(t,
		"wss://acct.services.ai.azure.com/api/projects/proj/agents/live/endpoint/protocols/voice/live/sessions?api-version=v1",
		buildGPTLiveWSProtocolURL("https://acct.services.ai.azure.com/api/projects/proj", "live"))
	require.Empty(t, buildGPTLiveWSProtocolURL("not-a-url", "live"))
}

func TestBuildVoiceAgentWSProtocolURL_SelectsSubProtocol(t *testing.T) {
	t.Parallel()
	const projectEndpoint = "https://acct.services.ai.azure.com/api/projects/proj"
	require.Contains(t, buildVoiceAgentWSProtocolURL(projectEndpoint, "agent", ""), "/protocols/voice?api-version=v1")
	require.Contains(t, buildVoiceAgentWSProtocolURL(projectEndpoint, "agent", agent_yaml.VoiceSubProtocolRealtime), "/protocols/voice?api-version=v1")
	require.Contains(t, buildVoiceAgentWSProtocolURL(projectEndpoint, "agent", agent_yaml.VoiceSubProtocolLive), "/protocols/voice/live/sessions?api-version=v1")
}

func TestResolveVoiceAgentDeploymentEndpoint_GPTLiveRoundTrip(t *testing.T) {
	t.Parallel()
	endpoint := buildVoiceAgentWSProtocolURL(
		"https://acct.services.ai.azure.com/api/projects/proj", "live", agent_yaml.VoiceSubProtocolLive)
	resolved, err := ResolveVoiceAgentDeploymentEndpoint(
		map[string]string{"AGENT_LIVE_ENDPOINT": endpoint}, "live")
	require.NoError(t, err)
	require.Equal(t, endpoint, resolved)
}

func TestAgentDefinitionFromService_GPTLiveInline(t *testing.T) {
	store := false
	service := inlineAgentService(t, map[string]any{
		"kind": "voice", "name": "live", "subProtocol": "live",
		"modelType": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
		"store": store,
		"audio": map[string]any{
			"format": map[string]any{"type": "audio/pcm", "rate": 24000},
			"output": map[string]any{"voice": map[string]any{"id": "custom-voice"}},
		},
		"delegation": map[string]any{
			"type": "responses", "responses": map[string]any{"model": "gpt-5.6-terra", "maxOutputTokens": 128},
		},
	})
	voice, found, err := VoiceAgentFromResolvedService(service, t.TempDir())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, agent_yaml.VoiceSubProtocolLive, voice.SubProtocol)
	require.Equal(t, 24000, *voice.Audio.Format.Rate)
	require.Equal(t, "gpt-5.6-terra", voice.Delegation.Responses.Model)
	require.Equal(t, 128, *voice.Delegation.Responses.MaxOutputTokens)
	require.NotNil(t, voice.Store)
	require.False(t, *voice.Store)
}

func TestAgentDefinitionFromService_GPTLiveInlineRaiPolicy(t *testing.T) {
	service := inlineAgentService(t, map[string]any{
		"kind": "voice", "name": "live", "subProtocol": "live",
		"modelType": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
		"policies": []any{map[string]any{"type": "rai_policy", "raiPolicyName": raiPolicyID}},
	})
	voice, found, err := VoiceAgentFromResolvedService(service, t.TempDir())
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, voice.Policies, 1)
	require.Equal(t, raiPolicyID, voice.Policies[0].RaiPolicyName)
	req, err := agent_yaml.CreateVoiceAgentAPIRequest(voice)
	require.NoError(t, err)
	def := req.Definition.(agent_api.VoiceAgentDefinition)
	require.Equal(t, raiPolicyID, def.RaiConfig.RaiPolicyName)
}

func TestVoiceAgentFromResolvedService_GPTLiveRootRef(t *testing.T) {
	root := t.TempDir()
	definition := `kind: voice
name: live
sub_protocol: live
model_type: self_deployed
model:
  id: gpt-live-1
store: false
audio:
  format: {type: audio/pcm, rate: 24000}
  output: {voice: marin}
delegation:
  type: foundry_managed_agent
  agent_name: teacher
  agent_version: "3"
`
	require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), []byte(definition), 0o600))
	ref, err := structpb.NewStruct(map[string]any{"$ref": "live.yaml"})
	require.NoError(t, err)
	service := &azdext.ServiceConfig{Name: "live", Host: "azure.ai.agent", AdditionalProperties: ref}
	got, found, err := VoiceAgentFromResolvedService(service, root)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, agent_yaml.VoiceSubProtocolLive, got.SubProtocol)
	require.Equal(t, agent_yaml.VoiceModelTypeSelfDeployed, got.ModelType)
	require.Equal(t, "teacher", got.Delegation.AgentName)
	require.Equal(t, "3", got.Delegation.AgentVersion)
}

func TestVoiceAgentFromResolvedService_RejectsLiveRawPropertiesAcrossSources(t *testing.T) {
	base := map[string]any{
		"kind": "voice", "name": "live", "subProtocol": "live",
		"modelType": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
	}
	tests := []struct {
		name    string
		invalid map[string]any
	}{
		{name: "audio output volume", invalid: map[string]any{
			"audio": map[string]any{"output": map[string]any{"volume": "loud"}},
		}},
		{name: "responses reasoning temperature", invalid: map[string]any{
			"delegation": map[string]any{"type": "responses", "responses": map[string]any{
				"model": "terra", "reasoning": map[string]any{"temperature": 0.5},
			}},
		}},
		{name: "known forbidden root", invalid: map[string]any{"client": map[string]any{}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			inline := maps.Clone(base)
			maps.Copy(inline, test.invalid)
			_, _, err := VoiceAgentFromResolvedService(inlineAgentService(t, inline), t.TempDir())
			require.Error(t, err)

			root := t.TempDir()
			definition := maps.Clone(base)
			definition["sub_protocol"] = definition["subProtocol"]
			definition["model_type"] = definition["modelType"]
			delete(definition, "subProtocol")
			delete(definition, "modelType")
			maps.Copy(definition, test.invalid)
			encoded, err := yaml.Marshal(definition)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), encoded, 0o600))
			service := inlineAgentService(t, map[string]any{"$ref": "live.yaml"})
			_, _, err = VoiceAgentFromResolvedService(service, root)
			require.Error(t, err)
		})
	}
}

func TestVoiceAgentFromResolvedService_RejectsLiveSiblingOverlayRawProperty(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), []byte(`kind: voice
name: live
sub_protocol: live
model_type: self_deployed
model: {id: gpt-live-1}
`), 0o600))
	service := inlineAgentService(t, map[string]any{
		"$ref":  "live.yaml",
		"audio": map[string]any{"output": map[string]any{"volume": "loud"}},
	})
	_, _, err := VoiceAgentFromResolvedService(service, root)
	require.ErrorContains(t, err, "audio.output.volume")
}

func TestVoiceAgentFromResolvedService_RejectsLivePolicyModerationAcrossSources(t *testing.T) {
	const policyID = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/" +
		"providers/Microsoft.CognitiveServices/accounts/account/raiPolicies/policy"
	for _, key := range []string{"invocationsModeration", "invocations_moderation"} {
		for _, source := range []string{"inline", "root-ref", "sibling-overlay"} {
			t.Run(key+"/"+source, func(t *testing.T) {
				root := t.TempDir()
				base := map[string]any{
					"kind": "voice", "name": "live", "subProtocol": "live",
					"modelType": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
				}
				policy := map[string]any{"type": "rai_policy", "raiPolicyName": policyID, key: map[string]any{}}
				var service *azdext.ServiceConfig
				switch source {
				case "inline":
					base["policies"] = []any{policy}
					service = inlineAgentService(t, base)
				case "root-ref":
					base["sub_protocol"] = base["subProtocol"]
					base["model_type"] = base["modelType"]
					delete(base, "subProtocol")
					delete(base, "modelType")
					policy["rai_policy_name"] = policy["raiPolicyName"]
					delete(policy, "raiPolicyName")
					base["policies"] = []any{policy}
					encoded, err := yaml.Marshal(base)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), encoded, 0o600))
					service = inlineAgentService(t, map[string]any{"$ref": "live.yaml"})
				case "sibling-overlay":
					require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), []byte(
						"kind: voice\nname: live\nsub_protocol: live\nmodel_type: self_deployed\nmodel: {id: gpt-live-1}\n"), 0o600))
					service = inlineAgentService(t, map[string]any{"$ref": "live.yaml", "policies": []any{policy}})
				}
				_, _, err := VoiceAgentFromResolvedService(service, root)
				require.ErrorContains(t, err, "invocationsModeration is not supported for GPT Live")
			})
		}
	}
}

func TestVoiceAgentFromResolvedService_RejectsLivePresenceAndStructuredTypesAcrossSources(t *testing.T) {
	tests := map[string]map[string]any{
		"live config empty":       {"live_config": map[string]any{}},
		"tools empty":             {"tools": []any{}},
		"avatar empty":            {"avatar": map[string]any{}},
		"output modalities empty": {"outputModalities": []any{}},
		"handoff empty":           {"handoff": map[string]any{}},
		"include empty":           {"include": []any{}},
		"greeting empty":          {"greeting": map[string]any{}},
		"structured entry":        {"structuredInputs": map[string]any{"item": "bad"}},
		"description type":        {"structuredInputs": map[string]any{"item": map[string]any{"description": 1}}},
		"schema type":             {"structuredInputs": map[string]any{"item": map[string]any{"schema": []any{}}}},
		"required type":           {"structuredInputs": map[string]any{"item": map[string]any{"required": "yes"}}},
	}
	for name, invalid := range tests {
		for _, source := range []string{"inline", "root-ref", "sibling-overlay"} {
			t.Run(name+"/"+source, func(t *testing.T) {
				root := t.TempDir()
				base := map[string]any{
					"kind": "voice", "name": "live", "subProtocol": "live",
					"modelType": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
				}
				var service *azdext.ServiceConfig
				if source == "inline" {
					maps.Copy(base, invalid)
					service = inlineAgentService(t, base)
				} else {
					require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), []byte(
						"kind: voice\nname: live\nsub_protocol: live\nmodel_type: self_deployed\nmodel: {id: gpt-live-1}\n"), 0o600))
					if source == "root-ref" {
						rootValues := maps.Clone(invalid)
						if value, found := rootValues["outputModalities"]; found {
							rootValues["output_modalities"] = value
							delete(rootValues, "outputModalities")
						}
						if value, found := rootValues["structuredInputs"]; found {
							rootValues["structured_inputs"] = value
							delete(rootValues, "structuredInputs")
						}
						encoded, err := yaml.Marshal(rootValues)
						require.NoError(t, err)
						file, err := os.OpenFile(filepath.Join(root, "live.yaml"), os.O_APPEND|os.O_WRONLY, 0o600)
						require.NoError(t, err)
						_, err = file.Write(encoded)
						require.NoError(t, err)
						require.NoError(t, file.Close())
						service = inlineAgentService(t, map[string]any{"$ref": "live.yaml"})
					} else {
						overlay := maps.Clone(invalid)
						overlay["$ref"] = "live.yaml"
						service = inlineAgentService(t, overlay)
					}
				}
				_, _, err := VoiceAgentFromResolvedService(service, root)
				require.Error(t, err)
			})
		}
	}

	for _, source := range []string{"inline", "root-ref", "sibling-overlay"} {
		t.Run("omission/"+source, func(t *testing.T) {
			root := t.TempDir()
			base := "kind: voice\nname: live\nsub_protocol: live\nmodel_type: self_deployed\nmodel: {id: gpt-live-1}\n"
			var service *azdext.ServiceConfig
			if source == "inline" {
				service = inlineAgentService(t, map[string]any{
					"kind": "voice", "name": "live", "subProtocol": "live",
					"modelType": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
				})
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), []byte(base), 0o600))
				service = inlineAgentService(t, map[string]any{"$ref": "live.yaml"})
			}
			_, found, err := VoiceAgentFromResolvedService(service, root)
			require.NoError(t, err)
			require.True(t, found)
		})
	}
}

func TestVoiceAgentFromResolvedService_SubProtocolPresence(t *testing.T) {
	validBase := map[string]any{"kind": "voice", "name": "voice", "model": map[string]any{"id": "gpt-realtime"}}
	for name, value := range map[string]any{"null": nil, "blank": "", "unknown": "Live"} {
		t.Run(name, func(t *testing.T) {
			inline := maps.Clone(validBase)
			inline["subProtocol"] = value
			_, _, err := VoiceAgentFromResolvedService(inlineAgentService(t, inline), t.TempDir())
			require.Error(t, err)

			root := t.TempDir()
			definition := maps.Clone(validBase)
			definition["sub_protocol"] = value
			encoded, err := yaml.Marshal(definition)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(root, "voice.yaml"), encoded, 0o600))
			_, _, err = VoiceAgentFromResolvedService(
				inlineAgentService(t, map[string]any{"$ref": "voice.yaml"}), root)
			require.Error(t, err)
		})
	}
	for name, value := range map[string]any{"omitted": nil, "realtime": "realtime"} {
		t.Run(name, func(t *testing.T) {
			definition := maps.Clone(validBase)
			if name != "omitted" {
				definition["subProtocol"] = value
			}
			_, found, err := VoiceAgentFromResolvedService(inlineAgentService(t, definition), t.TempDir())
			require.NoError(t, err)
			require.True(t, found)
		})
	}
	inlineAlias := maps.Clone(validBase)
	inlineAlias["sub_protocol"] = "live"
	_, _, err := VoiceAgentFromResolvedService(inlineAgentService(t, inlineAlias), t.TempDir())
	require.ErrorContains(t, err, "sub_protocol is not valid inline")
}

func TestVoiceAgentFromResolvedService_RootRefRejectsDroppedAndConflictingAliases(t *testing.T) {
	for name, suffix := range map[string]string{
		"hosted config":      "code_configuration: {runtime: python_3_13, entry_point: app.py}",
		"delegation aliases": "delegation: {type: foundry_managed_agent, agent_name: one, agentName: two}",
		"responses aliases":  "delegation: {type: responses, responses: {model: terra, max_output_tokens: 1, maxOutputTokens: 2}}",
		"input aliases":      "structured_inputs:\n  name: {default_value: Ada, defaultValue: Grace}",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			definition := "kind: voice\nname: live\nsub_protocol: live\nmodel_type: self_deployed\n" +
				"model: {id: gpt-live-1}\n" + suffix + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), []byte(definition), 0o600))
			_, _, err := VoiceAgentFromResolvedService(
				inlineAgentService(t, map[string]any{"$ref": "live.yaml"}), root)
			require.Error(t, err)
		})
	}
}

func TestVoiceAgentFromResolvedService_RejectsRootStyleSiblingOverlay(t *testing.T) {
	root := t.TempDir()
	definition := "kind: voice\nname: live\nsub_protocol: live\nmodel_type: self_deployed\nmodel: {id: gpt-live-1}\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), []byte(definition), 0o600))
	_, _, err := VoiceAgentFromResolvedService(
		inlineAgentService(t, map[string]any{"$ref": "live.yaml", "structured_inputs": map[string]any{}}), root)
	require.ErrorContains(t, err, "root-style property")
}

func TestVoiceAgentFromResolvedService_NormalizesRootMCPServerLabel(t *testing.T) {
	root := t.TempDir()
	definition := `kind: voice
name: live
sub_protocol: live
model_type: self_deployed
model: {id: gpt-live-1}
delegation:
  type: responses
  responses:
    model: terra
    tool_choice: {type: mcp, name: lookup, server_label: tools}
`
	require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), []byte(definition), 0o600))
	got, found, err := VoiceAgentFromResolvedService(
		inlineAgentService(t, map[string]any{"$ref": "live.yaml"}), root)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "tools", got.Delegation.Responses.ToolChoice.(map[string]any)["serverLabel"])
}

func TestVoiceAgentFromResolvedService_RejectsInlineLiveSnakeCaseAliases(t *testing.T) {
	base := map[string]any{
		"kind": "voice", "name": "live", "subProtocol": "live",
		"modelType": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
	}
	for name, value := range map[string]any{
		"responses": map[string]any{"delegation": map[string]any{
			"type": "responses", "responses": map[string]any{"model": "terra", "max_output_tokens": 1},
		}},
		"structured input": map[string]any{"structuredInputs": map[string]any{
			"name": map[string]any{"default_value": "Ada"},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			definition := maps.Clone(base)
			maps.Copy(definition, value.(map[string]any))
			_, _, err := VoiceAgentFromResolvedService(inlineAgentService(t, definition), t.TempDir())
			require.ErrorContains(t, err, "not valid inline")
		})
	}
}

func TestVoiceAgentFromResolvedService_RejectsEmptyLivePolicies(t *testing.T) {
	definition := map[string]any{
		"kind": "voice", "name": "live", "subProtocol": "live",
		"modelType": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
		"policies": []any{},
	}
	_, _, err := VoiceAgentFromResolvedService(inlineAgentService(t, definition), t.TempDir())
	require.ErrorContains(t, err, "exactly one named rai_policy")
}

func TestVoiceAgentFromResolvedService_RejectsExplicitEmptyManagedAgentVersion(t *testing.T) {
	for _, source := range []string{"inline", "root-ref", "sibling-overlay"} {
		for _, version := range []any{"", nil} {
			t.Run(fmt.Sprintf("%s/%v", source, version), func(t *testing.T) {
				root := t.TempDir()
				delegation := map[string]any{
					"type": "foundry_managed_agent", "agentName": "teacher", "agentVersion": version,
				}
				var service *azdext.ServiceConfig
				switch source {
				case "inline":
					service = inlineAgentService(t, map[string]any{
						"kind": "voice", "name": "live", "subProtocol": "live",
						"modelType": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
						"delegation": delegation,
					})
				case "root-ref":
					definition := map[string]any{
						"kind": "voice", "name": "live", "sub_protocol": "live",
						"model_type": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
						"delegation": map[string]any{
							"type": "foundry_managed_agent", "agent_name": "teacher", "agent_version": version,
						},
					}
					encoded, err := yaml.Marshal(definition)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), encoded, 0o600))
					service = inlineAgentService(t, map[string]any{"$ref": "live.yaml"})
				case "sibling-overlay":
					require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), []byte(
						"kind: voice\nname: live\nsub_protocol: live\nmodel_type: self_deployed\nmodel: {id: gpt-live-1}\n"), 0o600))
					service = inlineAgentService(t, map[string]any{"$ref": "live.yaml", "delegation": delegation})
				}
				_, _, err := VoiceAgentFromResolvedService(service, root)
				require.ErrorContains(t, err, "agentVersion must be a positive numeric string")
			})
		}
	}
}

func TestVoiceAgentFromResolvedService_RejectsExplicitNullLiveFields(t *testing.T) {
	for name, invalid := range map[string]map[string]any{
		"delegation":         {"delegation": nil},
		"store":              {"store": nil},
		"audio":              {"audio": nil},
		"audio format":       {"audio": map[string]any{"format": nil}},
		"audio output":       {"audio": map[string]any{"output": nil}},
		"output voice":       {"audio": map[string]any{"output": map[string]any{"voice": nil}}},
		"structuredInputs":   {"structuredInputs": nil},
		"policies":           {"policies": nil},
		"conversationEngine": {"conversationEngine": nil},
		"targetAgent":        {"targetAgent": nil},
		"client agentName":   {"delegation": map[string]any{"type": "client", "agentName": ""}},
		"client responses":   {"delegation": map[string]any{"type": "client", "responses": nil}},
		"voice":              {"voice": nil},
		"inputSchema":        {"inputSchema": nil},
		"outputSchema":       {"outputSchema": nil},
		"toolChoice":         {"toolChoice": nil},
		"parallelToolCalls":  {"parallelToolCalls": nil},
		"maxOutputTokens":    {"maxOutputTokens": nil},
		"telephony":          {"telephony": nil},
		"responses toolChoice": {"delegation": map[string]any{
			"type": "responses", "responses": map[string]any{"model": "terra", "toolChoice": nil},
		}},
		"responses tools": {"delegation": map[string]any{
			"type": "responses", "responses": map[string]any{"model": "terra", "tools": nil},
		}},
	} {
		for _, source := range []string{"inline", "root-ref", "sibling-overlay"} {
			t.Run(name+"/"+source, func(t *testing.T) {
				root := t.TempDir()
				var service *azdext.ServiceConfig
				if source == "inline" {
					definition := map[string]any{
						"kind": "voice", "name": "live", "subProtocol": "live",
						"modelType": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
					}
					maps.Copy(definition, invalid)
					service = inlineAgentService(t, definition)
				} else {
					rootDefinition := map[string]any{
						"kind": "voice", "name": "live", "sub_protocol": "live",
						"model_type": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
					}
					if source == "root-ref" {
						rootInvalid := maps.Clone(invalid)
						for inline, rootName := range map[string]string{
							"structuredInputs": "structured_inputs", "inputSchema": "input_schema",
							"outputSchema": "output_schema", "toolChoice": "tool_choice",
							"parallelToolCalls": "parallel_tool_calls", "maxOutputTokens": "max_output_tokens",
						} {
							if value, found := rootInvalid[inline]; found {
								rootInvalid[rootName] = value
								delete(rootInvalid, inline)
							}
						}
						maps.Copy(rootDefinition, rootInvalid)
					}
					encoded, err := yaml.Marshal(rootDefinition)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), encoded, 0o600))
					overlay := map[string]any{"$ref": "live.yaml"}
					if source == "sibling-overlay" {
						maps.Copy(overlay, invalid)
					}
					service = inlineAgentService(t, overlay)
				}
				_, _, err := VoiceAgentFromResolvedService(service, root)
				require.Error(t, err)
			})
		}
	}
}

func TestVoiceAgentFromResolvedService_RejectsExplicitNullResponsesFields(t *testing.T) {
	fields := map[string]string{
		"model": "model", "instructions": "instructions", "maxOutputTokens": "max_output_tokens",
		"parallelToolCalls": "parallel_tool_calls", "serviceTier": "service_tier",
		"reasoning": "reasoning", "text": "text", "toolChoice": "tool_choice", "tools": "tools",
	}
	for inlineName, rootName := range fields {
		for _, source := range []string{"inline", "root-ref", "sibling-overlay"} {
			t.Run(inlineName+"/"+source, func(t *testing.T) {
				root := t.TempDir()
				responses := map[string]any{"model": "terra", inlineName: nil}
				if source == "root-ref" {
					delete(responses, inlineName)
					responses[rootName] = nil
				}
				if inlineName == "model" {
					responses["model"] = nil
				}
				delegation := map[string]any{"type": "responses", "responses": responses}
				var service *azdext.ServiceConfig
				if source == "inline" {
					service = inlineAgentService(t, map[string]any{
						"kind": "voice", "name": "live", "subProtocol": "live",
						"modelType": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
						"delegation": delegation,
					})
				} else {
					rootDefinition := map[string]any{
						"kind": "voice", "name": "live", "sub_protocol": "live",
						"model_type": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
					}
					if source == "root-ref" {
						rootDefinition["delegation"] = delegation
					}
					encoded, err := yaml.Marshal(rootDefinition)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), encoded, 0o600))
					overlay := map[string]any{"$ref": "live.yaml"}
					if source == "sibling-overlay" {
						overlay["delegation"] = delegation
					}
					service = inlineAgentService(t, overlay)
				}
				_, _, err := VoiceAgentFromResolvedService(service, root)
				require.ErrorContains(t, err, "must not be null for GPT Live")
			})
		}
	}
}

func TestVoiceAgentFromResolvedService_RejectsExplicitNullResponsesSubfields(t *testing.T) {
	fields := map[string]map[string]any{
		"reasoning effort":  {"reasoning": map[string]any{"effort": nil}},
		"reasoning summary": {"reasoning": map[string]any{"summary": nil}},
		"text verbosity":    {"text": map[string]any{"verbosity": nil}},
	}
	for name, responseField := range fields {
		for _, source := range []string{"inline", "root-ref", "sibling-overlay"} {
			t.Run(name+"/"+source, func(t *testing.T) {
				root := t.TempDir()
				responses := map[string]any{"model": "terra"}
				maps.Copy(responses, responseField)
				delegation := map[string]any{"type": "responses", "responses": responses}
				var service *azdext.ServiceConfig
				if source == "inline" {
					service = inlineAgentService(t, map[string]any{
						"kind": "voice", "name": "live", "subProtocol": "live",
						"modelType": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
						"delegation": delegation,
					})
				} else {
					definition := map[string]any{
						"kind": "voice", "name": "live", "sub_protocol": "live",
						"model_type": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
					}
					if source == "root-ref" {
						definition["delegation"] = delegation
					}
					encoded, err := yaml.Marshal(definition)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), encoded, 0o600))
					overlay := map[string]any{"$ref": "live.yaml"}
					if source == "sibling-overlay" {
						overlay["delegation"] = delegation
					}
					service = inlineAgentService(t, overlay)
				}
				_, _, err := VoiceAgentFromResolvedService(service, root)
				require.ErrorContains(t, err, "must not be null for GPT Live")
			})
		}
	}
}

func TestVoiceAgentFromResolvedService_GPTLiveRootRefAfterInPlaceResolution(t *testing.T) {
	root := t.TempDir()
	definition := `kind: voice
name: live
sub_protocol: live
model_type: self_deployed
model: {id: gpt-live-1}
policies:
  - type: rai_policy
    rai_policy_name: /subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.CognitiveServices/accounts/account/raiPolicies/policy
delegation:
  type: responses
  responses: {model: terra}
`
	require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), []byte(definition), 0o600))
	ref, err := structpb.NewStruct(map[string]any{"$ref": "live.yaml"})
	require.NoError(t, err)
	service := &azdext.ServiceConfig{Name: "live", Host: "azure.ai.agent", AdditionalProperties: ref}
	require.NoError(t, ResolveServiceConfigInPlace(service, root))
	require.NotContains(t, service.GetAdditionalProperties().GetFields(), "$ref")
	got, found, err := VoiceAgentFromResolvedService(service, root)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, agent_yaml.VoiceSubProtocolLive, got.SubProtocol)
	require.Equal(t, agent_yaml.VoiceModelTypeSelfDeployed, got.ModelType)
	require.Equal(t, "terra", got.Delegation.Responses.Model)
	require.Len(t, got.Policies, 1)
	require.Contains(t, got.Policies[0].RaiPolicyName, "/raiPolicies/policy")
}

func TestVoiceAgentFromResolvedService_RootRefResolvesNestedSiblingRef(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), []byte(`kind: voice
name: live
sub_protocol: live
model_type: self_deployed
model: {id: gpt-live-1}
audio:
  format: {type: audio/pcm, rate: 16000}
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "audio.yaml"), []byte(`format:
  type: audio/pcm
  rate: 24000
output:
  voice: marin
`), 0o600))
	ref, err := structpb.NewStruct(map[string]any{
		"$ref":  "live.yaml",
		"audio": map[string]any{"$ref": "audio.yaml"},
	})
	require.NoError(t, err)
	service := &azdext.ServiceConfig{Name: "live", Host: "azure.ai.agent", AdditionalProperties: ref}
	require.NoError(t, ResolveServiceConfigInPlace(service, root))
	got, found, err := VoiceAgentFromResolvedService(service, root)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, 24000, *got.Audio.Format.Rate)
	require.Equal(t, "marin", got.Audio.Output.Voice.LiveName)
}

func TestVoiceAgentFromResolvedService_GPTLiveRootRefKeepsUnsupportedPolicyModeration(t *testing.T) {
	root := t.TempDir()
	definition := `kind: voice
name: live
sub_protocol: live
model_type: self_deployed
model: {id: gpt-live-1}
policies:
  - type: rai_policy
    rai_policy_name: /subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.CognitiveServices/accounts/account/raiPolicies/policy
    invocations_moderation: {enabled: true}
`
	require.NoError(t, os.WriteFile(filepath.Join(root, "live.yaml"), []byte(definition), 0o600))
	ref, err := structpb.NewStruct(map[string]any{"$ref": "live.yaml"})
	require.NoError(t, err)
	service := &azdext.ServiceConfig{Name: "live", Host: "azure.ai.agent", AdditionalProperties: ref}
	_, _, err = VoiceAgentFromResolvedService(service, root)
	require.ErrorContains(t, err, "invocationsModeration is not supported")
}

func TestVoiceAgentDefinitionMarshalJSON_OmitsNilAudio(t *testing.T) {
	t.Parallel()
	encoded, err := json.Marshal(agent_api.VoiceAgentDefinition{
		Kind:        agent_api.AgentKindVoice,
		SubProtocol: "live", ModelType: agent_api.VoiceModelTypeSelfDeployed, Model: "gpt-live-1",
	})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), `"audio"`)
}

func TestVoiceAgentInlineServicePropertiesRoundTrip_HostedAgentVoiceKind(t *testing.T) {
	props, err := VoiceAgentDefinitionToServiceProperties(agent_yaml.VoiceAgent{
		Kind: agent_yaml.AgentKindVoice, Name: "voice",
		ConversationEngine: &agent_yaml.VoiceConversationEngine{
			Type:    "hosted_agent",
			Name:    "voice-target",
			Version: "deployed",
		},
	}, nil)
	require.NoError(t, err)

	svc := &azdext.ServiceConfig{
		Name:                 "voice",
		Host:                 "azure.ai.agent",
		AdditionalProperties: props,
	}
	got, found, err := VoiceAgentFromResolvedService(svc, t.TempDir())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, agent_yaml.AgentKindVoice, got.Kind)
	require.Equal(t, "voice-target", got.ConversationEngine.Name)
}

func TestVoiceAgentInlineServicePropertiesRoundTrip_ConversationEngine(t *testing.T) {
	props, err := VoiceAgentDefinitionToServiceProperties(agent_yaml.VoiceAgent{
		Kind: agent_yaml.AgentKindVoice, Name: "voice",
		ConversationEngine: &agent_yaml.VoiceConversationEngine{
			Type: "hosted_agent",
			Name: "voice-target",
		},
	}, nil)
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{
		Name:                 "voice",
		Host:                 "azure.ai.agent",
		AdditionalProperties: props,
	}
	got, found, err := VoiceAgentFromResolvedService(svc, t.TempDir())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "hosted_agent", got.ConversationEngine.Type)
	require.Equal(t, "voice-target", got.ConversationEngine.Name)
}

func TestVoiceAgentInlineServicePropertiesRejectsProtocols(t *testing.T) {
	_, _, _, _, err := AgentDefinitionFromService(inlineAgentService(t, map[string]any{
		"kind":  "prompt-voice",
		"name":  "voice",
		"model": map[string]any{"id": "gpt-realtime"},
		"protocols": []any{map[string]any{
			"protocol": "invocations_ws",
			"version":  "1.0.0",
		}},
	}))
	require.ErrorContains(t, err, "protocols are not supported on voice agents")
}

func TestVoiceAgentInlineServicePropertiesRejectsEmptyProtocolsAndPolicies(t *testing.T) {
	for _, field := range []string{"protocols", "policies"} {
		t.Run(field, func(t *testing.T) {
			_, _, _, _, err := AgentDefinitionFromService(inlineAgentService(t, map[string]any{
				"kind": "voice", "name": "voice", "model": map[string]any{"id": "gpt-realtime"},
				field: []any{},
			}))
			require.ErrorContains(t, err, "not supported on voice agents")
		})
	}
}

func TestVoiceAgentInlineServicePropertiesRejectsCodeAndSessionConfig(t *testing.T) {
	_, _, _, _, err := AgentDefinitionFromService(inlineAgentService(t, map[string]any{
		"kind":              "voice",
		"name":              "voice",
		"model":             map[string]any{"id": "gpt-realtime"},
		"codeConfiguration": map[string]any{"runtime": "dotnet_10"},
	}))
	require.ErrorContains(t, err, "codeConfiguration is not supported on voice agents")

	_, _, _, _, err = AgentDefinitionFromService(inlineAgentService(t, map[string]any{
		"kind":                 "voice",
		"name":                 "voice",
		"model":                map[string]any{"id": "gpt-realtime"},
		"sessionConfiguration": map[string]any{"idleTimeoutMinutes": 10},
	}))
	require.ErrorContains(t, err, "sessionConfiguration is not supported on voice agents")
}

func TestVoiceAgentFromResolvedServiceRejectsInvalidVoiceFields(t *testing.T) {
	svc := inlineAgentService(t, map[string]any{
		"kind":      "voice",
		"name":      "voice",
		"modelType": "hosted_agent",
		"targetAgent": map[string]any{
			"service": "target",
			"version": "typo",
		},
	})
	_, _, err := VoiceAgentFromResolvedService(svc, t.TempDir())
	require.ErrorContains(t, err, "not supported")

	svc = inlineAgentService(t, map[string]any{
		"kind":              "voice",
		"name":              "voice",
		"model":             map[string]any{"id": "gpt-realtime"},
		"codeConfiguration": map[string]any{"runtime": "dotnet_10"},
	})
	_, _, err = VoiceAgentFromResolvedService(svc, t.TempDir())
	require.ErrorContains(t, err, "codeConfiguration is not supported on voice agents")

	svc = inlineAgentService(t, map[string]any{
		"kind":                 "voice",
		"name":                 "voice",
		"model":                map[string]any{"id": "gpt-realtime"},
		"environmentVariables": []any{map[string]any{"name": "SAMPLE", "value": "value"}},
	})
	_, _, err = VoiceAgentFromResolvedService(svc, t.TempDir())
	require.ErrorContains(t, err, "environmentVariables is not supported on voice agents")

}

func TestVoiceAgentFromResolvedServiceRejectsIgnoredServiceFields(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"inline", "root-ref"} {
		for _, field := range []string{"subagent_config", "subagentConfig", "interim_response", "interimResponse"} {
			t.Run(source+"/"+field, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				definition := map[string]any{
					"kind": "voice", "name": "voice", "model": map[string]any{"id": "gpt-realtime"},
					field: map[string]any{},
				}
				props := mustStruct(t, definition)
				if source == "root-ref" {
					data, err := yaml.Marshal(definition)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(root, "agent.yaml"), data, 0o600))
					props = mustStruct(t, map[string]any{"$ref": "agent.yaml"})
				}
				svc := &azdext.ServiceConfig{Name: "voice", Host: "azure.ai.agent", AdditionalProperties: props}
				_, _, err := VoiceAgentFromResolvedService(svc, root)
				require.ErrorContains(t, err, field+" is not supported")
			})
		}
	}
}

func TestHostedAgentInlineServicePropertiesRejectsHostedVoiceFields(t *testing.T) {
	_, _, _, _, err := AgentDefinitionFromService(inlineAgentService(t, map[string]any{
		"kind":        "hosted",
		"name":        "target",
		"modelType":   "hosted_agent",
		"targetAgent": map[string]any{"service": "other-agent"},
	}))
	require.ErrorContains(t, err, "hosted voice wrapper fields are not supported on hosted agents")
}

func TestApplyAgentMetadata(t *testing.T) {
	tests := []struct {
		name         string
		existingMeta map[string]string
	}{
		{
			name: "nil metadata initialized",
		},
		{
			name:         "preserves existing metadata",
			existingMeta: map[string]string{"authors": "test"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := &agent_api.CreateAgentRequest{
				Name:     "test-agent",
				Metadata: tt.existingMeta,
			}

			applyAgentMetadata(request)

			val, exists := request.Metadata["enableVnextExperience"]
			if !exists || val != "true" {
				t.Errorf("expected enableVnextExperience=true in metadata, got exists=%v val=%q", exists, val)
			}

			// Verify existing metadata is preserved
			if tt.existingMeta != nil {
				for k, v := range tt.existingMeta {
					if request.Metadata[k] != v {
						t.Errorf("existing metadata key %q was lost or changed: want %q, got %q", k, v, request.Metadata[k])
					}
				}
			}
		})
	}
}

func TestDeployVoiceTelephonyBindings_CreateWhenMissing(t *testing.T) {
	client := &fakeTelephonyBindingClient{}

	err := (&AgentServiceTargetProvider{}).deployVoiceTelephonyBindings(
		t.Context(), client, mustDesiredTelephonyBindings(t, twilioYAMLBinding()), voiceAgentObject())

	require.NoError(t, err)
	require.Equal(t, 2, client.listCalls)
	require.Equal(t, 1, client.createCalls)
	require.IsType(t, &agent_api.CreateTwilioTelephonyBindingRequest{}, client.createRequests[0])
	request := client.createRequests[0].(*agent_api.CreateTwilioTelephonyBindingRequest)
	require.Equal(t, "+14255550123", request.PhoneNumber)
	require.Equal(t, "connection", request.ConnectionName)
	require.NotEmpty(t, client.repeatability[0].RequestID)
	require.NotZero(t, client.repeatability[0].FirstSent)
}

func TestDeployVoiceTelephonyBindings_SkipsMatchingBinding(t *testing.T) {
	client := &fakeTelephonyBindingClient{listResults: [][]agent_api.GATelephonyBinding{{twilioGABinding("connection")}}}

	err := preflightVoiceTelephonyBindings(
		t.Context(), client, "voice-agent", mustDesiredTelephonyBindings(t, twilioYAMLBinding()))

	require.NoError(t, err)
	require.Equal(t, 1, client.listCalls)
	require.Equal(t, 0, client.createCalls)
}

func TestDeployVoiceTelephonyBindings_ConvertsTeamsResourceAccount(t *testing.T) {
	client := &fakeTelephonyBindingClient{}
	binding := agent_yaml.VoiceTelephonyBinding{
		Provider: "acs", Identifier: "28:orgid:00000000-0000-0000-0000-000000000001", Connection: "acs",
	}

	err := (&AgentServiceTargetProvider{}).deployVoiceTelephonyBindings(
		t.Context(), client, mustDesiredTelephonyBindings(t, binding), voiceAgentObject())

	require.NoError(t, err)
	require.Len(t, client.createRequests, 1)
	request := client.createRequests[0].(*agent_api.CreateTeamsPhoneTelephonyBindingRequest)
	require.Equal(t, "00000000-0000-0000-0000-000000000001", request.ResourceAccountObjectID)
	require.Equal(t, "acs", request.ConnectionName)
}

func TestDeployVoiceTelephonyBindings_TeamsMatchNormalizesUUID(t *testing.T) {
	remote := agent_api.GATelephonyBinding{
		ID: "opaque", Provider: agent_api.TelephonyProviderTeamsPhoneExtensibility,
		ResourceAccountObjectID: "00000000-0000-0000-0000-00000000000A", ConnectionName: "acs",
		Status: agent_api.TelephonyBindingStatusActive,
	}
	client := &fakeTelephonyBindingClient{listResults: [][]agent_api.GATelephonyBinding{{remote}}}
	binding := agent_yaml.VoiceTelephonyBinding{
		Provider: "acs", Identifier: "28:orgid:00000000-0000-0000-0000-00000000000a", Connection: "acs",
	}

	err := preflightVoiceTelephonyBindings(
		t.Context(), client, "voice-agent", mustDesiredTelephonyBindings(t, binding))

	require.NoError(t, err)
	require.Zero(t, client.createCalls)
}

func TestDeployVoiceTelephonyBindings_MatchesLegacyTeamsProviderAlias(t *testing.T) {
	binding := agent_yaml.VoiceTelephonyBinding{
		Provider: "acs", Identifier: "28:orgid:00000000-0000-0000-0000-00000000000a", Connection: "acs",
	}
	for _, provider := range []string{
		"teams_phone_extension",
		" TEAMS_PHONE_EXTENSION ",
		"teams_phone_extensibility",
		" TEAMS_PHONE_EXTENSIBILITY ",
	} {
		t.Run(provider, func(t *testing.T) {
			remote := agent_api.GATelephonyBinding{
				ID: "opaque", Provider: provider,
				ResourceAccountObjectID: "00000000-0000-0000-0000-00000000000A", ConnectionName: "acs",
				Status: agent_api.TelephonyBindingStatusActive,
			}
			client := &fakeTelephonyBindingClient{listResults: [][]agent_api.GATelephonyBinding{{remote}}}
			err := preflightVoiceTelephonyBindings(
				t.Context(), client, "voice-agent", mustDesiredTelephonyBindings(t, binding))
			require.NoError(t, err)
			require.Zero(t, client.createCalls)
		})
	}
}

func TestDeployVoiceTelephonyBindings_DoesNotMatchUnrelatedProvider(t *testing.T) {
	remote := agent_api.GATelephonyBinding{
		ID: "opaque", Provider: "teams_phone_extensibility_suffix",
		ResourceAccountObjectID: "00000000-0000-0000-0000-00000000000A", ConnectionName: "acs",
		Status: agent_api.TelephonyBindingStatusActive,
	}
	desired := mustDesiredTelephonyBindings(t, agent_yaml.VoiceTelephonyBinding{
		Provider: "acs", Identifier: "28:orgid:00000000-0000-0000-0000-00000000000a", Connection: "acs",
	})
	require.Empty(t, matchingGATelephonyBindings([]agent_api.GATelephonyBinding{remote}, desired[0]))
}

func TestDeployVoiceTelephonyBindings_RejectsDriftAndMultipleBeforeMutation(t *testing.T) {
	tests := []struct {
		name   string
		remote []agent_api.GATelephonyBinding
		want   string
	}{
		{name: "mutable drift", remote: []agent_api.GATelephonyBinding{twilioGABinding("other")}, want: "different mutable"},
		{name: "multiple", remote: []agent_api.GATelephonyBinding{
			twilioGABinding("connection"), twilioGABinding("connection"),
		}, want: "multiple remote telephony bindings"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeTelephonyBindingClient{listResults: [][]agent_api.GATelephonyBinding{test.remote}}
			err := preflightVoiceTelephonyBindings(
				t.Context(), client, "voice-agent", mustDesiredTelephonyBindings(t, twilioYAMLBinding()))
			require.ErrorContains(t, err, test.want)
			require.Zero(t, client.createCalls)
		})
	}
}

func TestDeployVoiceTelephonyBindings_MultipleFoundBeforeAnyCreate(t *testing.T) {
	duplicate := twilioGABinding("second")
	duplicate.PhoneNumber = "+14255550124"
	client := &fakeTelephonyBindingClient{listResults: [][]agent_api.GATelephonyBinding{{duplicate, duplicate}}}
	bindings := []agent_yaml.VoiceTelephonyBinding{
		twilioYAMLBinding(),
		{Provider: "twilio", Identifier: "+14255550124", Connection: "second"},
	}

	err := preflightVoiceTelephonyBindings(
		t.Context(), client, "voice-agent", mustDesiredTelephonyBindings(t, bindings...))

	require.ErrorContains(t, err, "multiple remote telephony bindings")
	require.Zero(t, client.createCalls)
}

func TestDeployVoiceTelephonyBindings_UnknownCreateOutcomeRelistsOnce(t *testing.T) {
	useFastTelephonyPolling(t)
	unknown := &agent_api.TelephonyWriteOutcomeUnknownError{Err: errors.New("connection reset")}
	tests := []struct {
		name       string
		relist     []agent_api.GATelephonyBinding
		wantErr    string
		shouldPass bool
	}{
		{name: "one converged", relist: []agent_api.GATelephonyBinding{twilioGABinding("connection")}, shouldPass: true},
		{name: "zero", wantErr: "could not confirm"},
		{name: "one drifted", relist: []agent_api.GATelephonyBinding{twilioGABinding("other")}, wantErr: "ambiguous or drifted"},
		{name: "multiple", relist: []agent_api.GATelephonyBinding{
			twilioGABinding("connection"), twilioGABinding("connection"),
		}, wantErr: "ambiguous or drifted"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeTelephonyBindingClient{
				listResults: [][]agent_api.GATelephonyBinding{{}, test.relist}, createErr: unknown,
			}
			err := (&AgentServiceTargetProvider{}).deployVoiceTelephonyBindings(
				t.Context(), client, mustDesiredTelephonyBindings(t, twilioYAMLBinding()), voiceAgentObject())
			if test.shouldPass {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.wantErr)
			}
			if test.name == "zero" {
				require.Equal(t, 6, client.listCalls)
			} else if test.shouldPass {
				require.Equal(t, 3, client.listCalls)
			} else {
				require.Equal(t, 2, client.listCalls)
			}
			require.Equal(t, 1, client.createCalls)
		})
	}
}

func TestDeployVoiceTelephonyBindings_RejectsUnsupportedAndAmbiguousYAML(t *testing.T) {
	tests := []struct {
		name     string
		bindings []agent_yaml.VoiceTelephonyBinding
		want     string
	}{
		{name: "legacy ACS", bindings: []agent_yaml.VoiceTelephonyBinding{{
			Provider: "acs", Identifier: "4:+14255550123", Connection: "acs",
		}}, want: "28:orgid:<guid>"},
		{name: "malformed ACS", bindings: []agent_yaml.VoiceTelephonyBinding{{
			Provider: "acs", Identifier: "28:orgid:not-a-uuid", Connection: "acs",
		}}, want: "28:orgid:<guid>"},
		{name: "malformed Twilio", bindings: []agent_yaml.VoiceTelephonyBinding{{
			Provider: "twilio", Identifier: "14255550123", Connection: "twilio",
		}}, want: "+<E.164>"},
		{name: "duplicate", bindings: []agent_yaml.VoiceTelephonyBinding{
			twilioYAMLBinding(), twilioYAMLBinding(),
		}, want: "duplicates telephony binding"},
		{name: "invalid transfer targets", bindings: []agent_yaml.VoiceTelephonyBinding{{
			Provider: "twilio", Identifier: "+14255550123", Connection: "twilio",
			TransferTargets: []map[string]any{{"kind": "phone"}},
		}}, want: "unsupported field"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeTelephonyBindingClient{}
			_, err := desiredTelephonyBindings(test.bindings)
			require.ErrorContains(t, err, test.want)
			require.Zero(t, client.listCalls)
			require.Zero(t, client.createCalls)
		})
	}
}

func TestDesiredTelephonyTransferTargets(t *testing.T) {
	first := twilioYAMLBinding()
	first.TransferTargets = yamlTransferTargets("second", "first")
	second := agent_yaml.VoiceTelephonyBinding{
		Provider: "twilio", Identifier: "+14255550124", Connection: "second",
		TransferTargets: yamlTransferTargets("first", "second"),
	}
	desired, targets, managed, err := desiredTelephonyConfiguration([]agent_yaml.VoiceTelephonyBinding{first, second})
	require.NoError(t, err)
	require.Len(t, desired, 2)
	require.True(t, managed)
	require.Len(t, targets, 2)

	second.TransferTargets[0]["description"] = "different"
	_, _, _, err = desiredTelephonyConfiguration([]agent_yaml.VoiceTelephonyBinding{first, second})
	require.ErrorContains(t, err, "conflicting transfer targets")
}

func TestDesiredTelephonyTransferTargets_UnmanagedAndExplicitEmpty(t *testing.T) {
	binding := twilioYAMLBinding()
	_, targets, managed, err := desiredTelephonyConfiguration([]agent_yaml.VoiceTelephonyBinding{binding})
	require.NoError(t, err)
	require.False(t, managed)
	require.Nil(t, targets)

	binding.TransferTargets = []map[string]any{}
	_, targets, managed, err = desiredTelephonyConfiguration([]agent_yaml.VoiceTelephonyBinding{binding})
	require.NoError(t, err)
	require.True(t, managed)
	require.Empty(t, targets)
	require.NotNil(t, targets)
}

func TestDesiredTelephonyTransferTargets_RejectsFutureYAMLFields(t *testing.T) {
	binding := twilioYAMLBinding()
	binding.TransferTargets = yamlTransferTargets("first")
	binding.TransferTargets[0]["future_field"] = true
	_, _, _, err := desiredTelephonyConfiguration([]agent_yaml.VoiceTelephonyBinding{binding})
	require.ErrorContains(t, err, "unsupported field")

	binding.TransferTargets = yamlTransferTargets("first")
	binding.TransferTargets[0]["destination"].(map[string]any)["future_field"] = true
	_, _, _, err = desiredTelephonyConfiguration([]agent_yaml.VoiceTelephonyBinding{binding})
	require.ErrorContains(t, err, "unsupported field")
}

func TestDesiredTelephonyTransferTargets_ValidatesTeamsDestinationBeforeMutation(t *testing.T) {
	for _, value := range []string{
		"not-a-guid",
		" 00000000-0000-0000-0000-000000000001 ",
		"28:orgid:not-a-guid",
	} {
		t.Run(value, func(t *testing.T) {
			binding := agent_yaml.VoiceTelephonyBinding{
				Provider: "acs", Identifier: "28:orgid:00000000-0000-0000-0000-000000000001", Connection: "acs",
				TransferTargets: []map[string]any{{
					"name": "teams", "description": "Teams transfer",
					"destination": map[string]any{"kind": "teams", "value": value},
				}},
			}
			_, _, _, err := desiredTelephonyConfiguration([]agent_yaml.VoiceTelephonyBinding{binding})
			require.ErrorContains(t, err, "canonical object GUID")
			require.NotContains(t, err.Error(), value)
		})
	}

	for _, value := range []string{
		"00000000-0000-0000-0000-000000000000",
		"00000000-0000-0000-0000-000000000001",
		"00000000-0000-0000-0000-00000000000A",
		"28:orgid:00000000-0000-0000-0000-000000000001",
		"28:ORGID:00000000-0000-0000-0000-000000000001",
	} {
		t.Run("valid-"+value, func(t *testing.T) {
			binding := agent_yaml.VoiceTelephonyBinding{
				Provider: "acs", Identifier: "28:orgid:00000000-0000-0000-0000-000000000001", Connection: "acs",
				TransferTargets: []map[string]any{{
					"name": "teams", "description": "Teams transfer",
					"destination": map[string]any{"kind": "teams", "value": value},
				}},
			}
			_, targets, _, err := desiredTelephonyConfiguration([]agent_yaml.VoiceTelephonyBinding{binding})
			require.NoError(t, err)
			require.Equal(t, value, targets[0].Destination.Value)
		})
	}
}

func TestPreflightVoiceTelephonyState_RejectsUnreconcilableTargetDrift(t *testing.T) {
	desired := desiredTelephonyState{
		bindings:        mustDesiredTelephonyBindings(t, twilioYAMLBinding()),
		transferTargets: typedTransferTargets("first"),
		targetsManaged:  true,
	}
	client := &fakeTelephonyBindingClient{
		listResults: [][]agent_api.GATelephonyBinding{
			{twilioGABinding("connection")}, {twilioGABinding("connection")},
		},
		targetResults: []*agent_api.TelephonyTransferTargets{{TransferTargets: []agent_api.TelephonyTransferTarget{}}},
	}
	err := preflightVoiceTelephonyState(t.Context(), client, "agent", desired)
	require.ErrorContains(t, err, "differ from the YAML")
}

func TestPreflightVoiceTelephonyState_Ignores404OnlyForMissingAgent(t *testing.T) {
	desired := desiredTelephonyState{
		bindings:        mustDesiredTelephonyBindings(t, twilioYAMLBinding()),
		transferTargets: typedTransferTargets("first"),
		targetsManaged:  true,
	}
	for _, test := range []struct {
		name         string
		agentMissing bool
		listErr      error
		targetGetErr error
		listResults  [][]agent_api.GATelephonyBinding
		wantErr      bool
	}{
		{name: "missing agent binding 404", agentMissing: true,
			listErr: &azcore.ResponseError{StatusCode: http.StatusNotFound}},
		{name: "existing agent binding 404", listErr: &azcore.ResponseError{StatusCode: http.StatusNotFound}, wantErr: true},
		{name: "missing agent targets 404", agentMissing: true, listResults: [][]agent_api.GATelephonyBinding{{}},
			targetGetErr: &azcore.ResponseError{StatusCode: http.StatusNotFound}},
		{name: "existing agent targets 404", listResults: [][]agent_api.GATelephonyBinding{{}},
			targetGetErr: &azcore.ResponseError{StatusCode: http.StatusNotFound}, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeTelephonyBindingClient{
				listErr: test.listErr, listResults: test.listResults, targetGetErr: test.targetGetErr,
			}
			err := preflightVoiceTelephonyState(t.Context(), client, "agent", desired, test.agentMissing)
			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestVoiceAgentDefinitionToServiceProperties_RejectsInvalidTeamsTargetBeforeConversion(t *testing.T) {
	va := agent_yaml.VoiceAgent{
		Kind: agent_yaml.AgentKindPromptVoice, Name: "voice-agent",
		Model: &agent_yaml.Model{Id: "gpt-realtime"},
		Telephony: &agent_yaml.VoiceTelephony{Bindings: []agent_yaml.VoiceTelephonyBinding{{
			Provider: "twilio", Identifier: "+14255550123", Connection: "connection",
			TransferTargets: []map[string]any{{
				"name": "teams", "description": "Teams",
				"destination": map[string]any{"kind": "teams", "value": "not-a-guid"},
			}},
		}}},
	}
	props, err := VoiceAgentDefinitionToServiceProperties(va, nil)
	require.Nil(t, props)
	require.ErrorContains(t, err, "canonical object GUID")
}

func TestDeployVoiceTelephonyState_TransferTargetBehavior(t *testing.T) {
	desiredTargets := typedTransferTargets("first", "second")
	equalReverse := typedTransferTargets("second", "first")
	tests := []struct {
		name             string
		managed          bool
		listResults      [][]agent_api.GATelephonyBinding
		remote           []agent_api.TelephonyTransferTarget
		wantErr          string
		wantGets         int
		wantReplacements int
	}{
		{name: "unmanaged", listResults: [][]agent_api.GATelephonyBinding{{twilioGABinding("connection")}}},
		{name: "equal ignores order", managed: true, listResults: [][]agent_api.GATelephonyBinding{
			{twilioGABinding("connection")}, {twilioGABinding("connection")},
		}, remote: equalReverse, wantGets: 2},
		{name: "existing drift validates only", managed: true, listResults: [][]agent_api.GATelephonyBinding{
			{twilioGABinding("connection")}, {twilioGABinding("connection")},
		}, remote: []agent_api.TelephonyTransferTarget{}, wantErr: "differ", wantGets: 2},
		{name: "created then replaces", managed: true, listResults: [][]agent_api.GATelephonyBinding{
			{}, {twilioGABinding("connection")},
		}, remote: []agent_api.TelephonyTransferTarget{}, wantGets: 2, wantReplacements: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeTelephonyBindingClient{listResults: test.listResults}
			client.targetResults = []*agent_api.TelephonyTransferTargets{{TransferTargets: test.remote, ETag: "current"}}
			err := (&AgentServiceTargetProvider{}).deployVoiceTelephonyState(t.Context(), client, desiredTelephonyState{
				bindings:        mustDesiredTelephonyBindings(t, twilioYAMLBinding()),
				transferTargets: desiredTargets,
				targetsManaged:  test.managed,
			}, voiceAgentObject())
			if test.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.wantErr)
			}
			require.Equal(t, test.wantGets, client.targetGetCalls)
			require.Equal(t, test.wantReplacements, client.targetReplaceCalls)
			if test.wantReplacements > 0 {
				require.Equal(t, []string{"current"}, client.targetIfMatches)
			}
		})
	}
}

func TestDeployVoiceTelephonyState_TargetDriftAfterInitialPreflightPreventsBindingCreate(t *testing.T) {
	desiredTargets := typedTransferTargets("first")
	changedTargets := typedTransferTargets("changed")
	client := &fakeTelephonyBindingClient{
		listResults: [][]agent_api.GATelephonyBinding{{}},
		targetResults: []*agent_api.TelephonyTransferTargets{{
			TransferTargets: changedTargets, ETag: "changed",
		}},
	}
	err := (&AgentServiceTargetProvider{}).deployVoiceTelephonyState(t.Context(), client, desiredTelephonyState{
		bindings:        mustDesiredTelephonyBindings(t, twilioYAMLBinding()),
		transferTargets: desiredTargets,
		targetsManaged:  true,
	}, voiceAgentObject())
	require.ErrorContains(t, err, "changed during deployment")
	require.Zero(t, client.createCalls)
}

func TestDeployVoiceTelephonyState_ConflictDoesNotAuthorizeTargetReplacement(t *testing.T) {
	useFastTelephonyPolling(t)
	desiredTargets := typedTransferTargets("first")
	client := &fakeTelephonyBindingClient{
		listResults: [][]agent_api.GATelephonyBinding{{}, {twilioGABinding("connection")}, {twilioGABinding("connection")}},
		createErr:   &azcore.ResponseError{StatusCode: http.StatusConflict},
		targetResults: []*agent_api.TelephonyTransferTargets{{
			TransferTargets: []agent_api.TelephonyTransferTarget{}, ETag: "etag",
		}},
	}
	err := (&AgentServiceTargetProvider{}).deployVoiceTelephonyState(t.Context(), client, desiredTelephonyState{
		bindings:        mustDesiredTelephonyBindings(t, twilioYAMLBinding()),
		transferTargets: desiredTargets,
		targetsManaged:  true,
	}, voiceAgentObject())
	require.ErrorContains(t, err, "differ from the YAML")
	require.Zero(t, client.targetReplaceCalls)
}

func TestReconcileTelephonyTransferTargets_SafetyCases(t *testing.T) {
	useFastTelephonyPolling(t)
	desired := typedTransferTargets("first")
	unknown := typedTransferTargets("remote")[0]
	unknown.Destination.Kind = "future"
	tests := []struct {
		name     string
		remote   []agent_api.TelephonyTransferTarget
		etag     string
		writeErr error
		after    []*agent_api.TelephonyTransferTargets
		wantErr  string
		wantGets int
	}{
		{name: "unknown remote kind", remote: []agent_api.TelephonyTransferTarget{unknown}, etag: "etag", wantErr: "cannot be safely replaced", wantGets: 1},
		{name: "missing etag", remote: []agent_api.TelephonyTransferTarget{}, wantErr: "current ETag", wantGets: 1},
		{name: "get error", remote: []agent_api.TelephonyTransferTarget{}, etag: "etag",
			wantErr: "target get failed", wantGets: 1},
		{name: "precondition converged", remote: []agent_api.TelephonyTransferTarget{}, etag: "etag",
			writeErr: &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed},
			after:    []*agent_api.TelephonyTransferTargets{{TransferTargets: desired, ETag: "new"}}, wantGets: 2},
		{name: "precondition nonconverged", remote: []agent_api.TelephonyTransferTarget{}, etag: "etag",
			writeErr: &azcore.ResponseError{StatusCode: http.StatusPreconditionFailed},
			wantErr:  "safely confirmed", wantGets: 6},
		{name: "unknown converged", remote: []agent_api.TelephonyTransferTarget{}, etag: "etag",
			writeErr: &agent_api.TelephonyWriteOutcomeUnknownError{Err: errors.New("private")},
			after:    []*agent_api.TelephonyTransferTargets{{TransferTargets: desired, ETag: "new"}}, wantGets: 2},
		{name: "stale success response converges", remote: []agent_api.TelephonyTransferTarget{}, etag: "etag",
			after: []*agent_api.TelephonyTransferTargets{{TransferTargets: desired, ETag: "new"}}, wantGets: 2},
		{name: "unknown nonconverged", remote: []agent_api.TelephonyTransferTarget{}, etag: "etag",
			writeErr: &agent_api.TelephonyWriteOutcomeUnknownError{Err: errors.New("private detail")},
			wantErr:  "safely confirmed", wantGets: 6},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeTelephonyBindingClient{targetReplaceErr: test.writeErr}
			if test.name == "stale success response converges" {
				client.targetReplaceResult = &agent_api.TelephonyTransferTargets{
					TransferTargets: []agent_api.TelephonyTransferTarget{}, ETag: "new",
				}
			}
			if test.name == "get error" {
				client.targetGetErr = errors.New("target get failed")
			}
			client.targetResults = append([]*agent_api.TelephonyTransferTargets{{
				TransferTargets: test.remote, ETag: test.etag,
			}}, test.after...)
			err := reconcileTelephonyTransferTargets(t.Context(), client, "agent", desired, true)
			if test.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.wantErr)
				require.NotContains(t, err.Error(), "private")
			}
			require.Equal(t, test.wantGets, client.targetGetCalls)
		})
	}
}

func yamlTransferTargets(names ...string) []map[string]any {
	targets := make([]map[string]any, 0, len(names))
	for _, name := range names {
		targets = append(targets, map[string]any{
			"name": name, "description": name + " description",
			"destination": map[string]any{"kind": "pstn", "value": "+14255550123"},
		})
	}
	return targets
}

func typedTransferTargets(names ...string) []agent_api.TelephonyTransferTarget {
	targets, err := transferTargetsFromYAML(yamlTransferTargets(names...))
	if err != nil {
		panic(err)
	}
	return targets
}

func TestDeployVoiceTelephonyBindings_DelegatesPagingToListAll(t *testing.T) {
	client := &fakeTelephonyBindingClient{listResults: [][]agent_api.GATelephonyBinding{{twilioGABinding("connection")}}}

	err := preflightVoiceTelephonyBindings(
		t.Context(), client, "voice-agent", mustDesiredTelephonyBindings(t, twilioYAMLBinding()))

	require.NoError(t, err)
	require.Equal(t, []agent_api.TelephonyBindingListOptions{{}}, client.listOptions)
}

func TestDeployVoiceTelephonyBindings_ReturnsListError(t *testing.T) {
	client := &fakeTelephonyBindingClient{listErr: errors.New("list failed")}

	err := preflightVoiceTelephonyBindings(
		t.Context(), client, "voice-agent", mustDesiredTelephonyBindings(t, twilioYAMLBinding()))

	require.ErrorContains(t, err, "list failed")
	require.Equal(t, 1, client.listCalls)
	require.Equal(t, 0, client.createCalls)
}

func TestDeployVoiceTelephonyBindings_ReconcilesCreateConflict(t *testing.T) {
	useFastTelephonyPolling(t)
	client := &fakeTelephonyBindingClient{
		listResults: [][]agent_api.GATelephonyBinding{{}, {twilioGABinding("connection")}},
		createErr:   &azcore.ResponseError{StatusCode: http.StatusConflict},
	}
	err := (&AgentServiceTargetProvider{}).deployVoiceTelephonyBindings(
		t.Context(), client, mustDesiredTelephonyBindings(t, twilioYAMLBinding()), voiceAgentObject())
	require.NoError(t, err)
	require.Equal(t, 3, client.listCalls)
	require.Equal(t, 1, client.createCalls)
}

func TestDeployVoiceTelephonyBindings_ReconcilesConflictWithLegacyTeamsAlias(t *testing.T) {
	useFastTelephonyPolling(t)
	binding := agent_yaml.VoiceTelephonyBinding{
		Provider: "acs", Identifier: "28:orgid:00000000-0000-0000-0000-000000000001", Connection: "acs",
	}
	remote := agent_api.GATelephonyBinding{
		ID: "opaque", Provider: "teams_phone_extension",
		ResourceAccountObjectID: "00000000-0000-0000-0000-000000000001", ConnectionName: "acs",
		Status: agent_api.TelephonyBindingStatusActive,
	}
	client := &fakeTelephonyBindingClient{
		listResults: [][]agent_api.GATelephonyBinding{{}, {remote}, {remote}},
		createErr:   &azcore.ResponseError{StatusCode: http.StatusConflict},
	}
	err := (&AgentServiceTargetProvider{}).deployVoiceTelephonyBindings(
		t.Context(), client, mustDesiredTelephonyBindings(t, binding), voiceAgentObject())
	require.NoError(t, err)
	require.Equal(t, 1, client.createCalls)
}

func TestDeployVoiceTelephonyBindings_RejectsInactiveBinding(t *testing.T) {
	remote := twilioGABinding("connection")
	remote.Status = agent_api.TelephonyBindingStatusSuspended
	client := &fakeTelephonyBindingClient{listResults: [][]agent_api.GATelephonyBinding{{remote}}}
	err := preflightVoiceTelephonyBindings(
		t.Context(), client, "voice-agent", mustDesiredTelephonyBindings(t, twilioYAMLBinding()))
	require.ErrorContains(t, err, "different mutable configuration")
	require.Zero(t, client.createCalls)
}

func TestDeployVoiceTelephonyBindings_PollsCreatingBindingToActive(t *testing.T) {
	useFastTelephonyPolling(t)
	creating := twilioGABinding("connection")
	creating.Status = "creating"
	client := &fakeTelephonyBindingClient{listResults: [][]agent_api.GATelephonyBinding{
		{creating}, {creating}, {twilioGABinding("connection")},
	}}
	err := (&AgentServiceTargetProvider{}).deployVoiceTelephonyBindings(
		t.Context(), client, mustDesiredTelephonyBindings(t, twilioYAMLBinding()), voiceAgentObject())
	require.NoError(t, err)
	require.Zero(t, client.createCalls)
	require.Equal(t, 3, client.listCalls)
}

func TestDeployVoiceTelephonyBindings_FinalRelistDetectsAllExistingDeletion(t *testing.T) {
	useFastTelephonyPolling(t)
	client := &fakeTelephonyBindingClient{listResults: [][]agent_api.GATelephonyBinding{
		{twilioGABinding("connection")}, {}, {}, {}, {}, {},
	}}
	err := (&AgentServiceTargetProvider{}).deployVoiceTelephonyBindings(
		t.Context(), client, mustDesiredTelephonyBindings(t, twilioYAMLBinding()), voiceAgentObject())
	require.ErrorContains(t, err, "final telephony verification")
	require.Zero(t, client.createCalls)
}

func TestDeployVoiceTelephonyBindings_PartialCompletionCount(t *testing.T) {
	first := twilioYAMLBinding()
	second := agent_yaml.VoiceTelephonyBinding{
		Provider: "twilio", Identifier: "+14255550124", Connection: "second",
	}
	client := &fakeTelephonyBindingClient{createErrs: []error{nil, errors.New("second failed")}}
	err := (&AgentServiceTargetProvider{}).deployVoiceTelephonyBindings(
		t.Context(), client, mustDesiredTelephonyBindings(t, first, second), voiceAgentObject())
	require.ErrorContains(t, err, "after confirming 1 binding")
	require.Contains(t, azdext.WrapError(err).GetSuggestion(), "rerun azd deploy")
}

func TestTelephonyPartialCompletionPreservesCancellation(t *testing.T) {
	err := telephonyPartialCompletionError(1, context.Canceled)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "after confirming 1 binding")
}

func TestTelephonyPartialCompletionPreservesStructuredGRPCMessage(t *testing.T) {
	cause := exterrors.Service("create", "forbidden", "service denied the request", "agents", "old suggestion")
	err := telephonyPartialCompletionError(1, cause)
	wrapped := azdext.WrapError(err)
	require.Contains(t, wrapped.GetMessage(), "after confirming 1 binding")
	require.Contains(t, wrapped.GetMessage(), "service denied")
	require.Contains(t, wrapped.GetSuggestion(), "rerun azd deploy")
}

func TestDeployVoiceTelephonyBindings_CancellationStopsBeforeNextCreate(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	first := twilioYAMLBinding()
	second := agent_yaml.VoiceTelephonyBinding{
		Provider: "twilio", Identifier: "+14255550124", Connection: "second",
	}
	client := &fakeTelephonyBindingClient{cancelAfterSuccess: cancel}
	err := (&AgentServiceTargetProvider{}).deployVoiceTelephonyBindings(
		ctx, client, mustDesiredTelephonyBindings(t, first, second), voiceAgentObject())
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, client.createCalls)
}

func TestDeployVoiceTelephonyBindings_CanceledUnknownWriteUsesSafetyRelist(t *testing.T) {
	useFastTelephonyPolling(t)
	ctx, cancel := context.WithCancel(t.Context())
	client := &fakeTelephonyBindingClient{
		listResults:  [][]agent_api.GATelephonyBinding{{}},
		createErr:    &agent_api.TelephonyWriteOutcomeUnknownError{Err: context.Canceled},
		cancelCreate: cancel,
	}
	err := (&AgentServiceTargetProvider{}).deployVoiceTelephonyBindings(
		ctx, client, mustDesiredTelephonyBindings(t, twilioYAMLBinding()), voiceAgentObject())
	var unknown *agent_api.TelephonyWriteOutcomeUnknownError
	require.ErrorAs(t, err, &unknown)
	require.Equal(t, 6, client.listCalls)
}

func TestConfirmAllTelephonyBindings_PreservesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	client := &fakeTelephonyBindingClient{}
	err := confirmAllTelephonyBindings(
		ctx, client, "agent", mustDesiredTelephonyBindings(t, twilioYAMLBinding()))
	require.ErrorIs(t, err, context.Canceled)
}

func TestTelephonySafetyRelistErrorPreservesBothCauses(t *testing.T) {
	unknown := &agent_api.TelephonyWriteOutcomeUnknownError{Err: errors.New("secret create detail")}
	listErr := errors.New("secret list detail")
	err := &telephonySafetyRelistError{createErr: unknown, listErr: listErr}
	require.ErrorIs(t, err, unknown)
	require.ErrorIs(t, err, listErr)
	require.NotContains(t, err.Error(), "secret create detail")
	require.NotContains(t, err.Error(), "secret list detail")
}

func TestDesiredTelephonyBindings_PrevalidatesAllConnections(t *testing.T) {
	bindings := []agent_yaml.VoiceTelephonyBinding{
		twilioYAMLBinding(),
		{Provider: "twilio", Identifier: "+14255550124", Connection: strings.Repeat("界", 257)},
	}
	_, err := desiredTelephonyBindings(bindings)
	require.ErrorContains(t, err, "256")
}

func TestDeployVoiceTelephonyBindings_RejectsMissingAgentName(t *testing.T) {
	client := &fakeTelephonyBindingClient{}
	err := (&AgentServiceTargetProvider{}).deployVoiceTelephonyBindings(
		t.Context(), client, mustDesiredTelephonyBindings(t, twilioYAMLBinding()), nil)
	require.ErrorContains(t, err, "deployed agent name")
	require.Zero(t, client.listCalls)
}

func TestTelephonyErrorsDoNotExposeBindingIdentity(t *testing.T) {
	secret := "+14255550123"
	desired := mustDesiredTelephonyBindings(t, agent_yaml.VoiceTelephonyBinding{
		Provider: "twilio", Identifier: secret, Connection: "connection",
	})
	err := telephonyBindingDriftError(desired[0])
	require.NotContains(t, err.Error(), secret)
}

func TestTelephonyTransferTargetsEqual_DistinguishesUnknownRawDestination(t *testing.T) {
	known := agent_api.TelephonyTransferTarget{
		Name: "support", Description: "Support",
		Destination: agent_api.TelephonyTransferDestination{
			Kind: agent_api.TelephonyTransferDestinationPSTN, Value: "+14255550123",
		},
	}
	unknown := known
	require.NoError(t, json.Unmarshal(
		[]byte(`{"type":"pstn","value":"+14255550123"}`),
		&unknown.Destination,
	))
	require.False(t, telephonyTransferTargetsEqual(
		[]agent_api.TelephonyTransferTarget{known},
		[]agent_api.TelephonyTransferTarget{unknown},
	))
}

type fakeTelephonyBindingClient struct {
	listResults         [][]agent_api.GATelephonyBinding
	listErr             error
	createErr           error
	createErrs          []error
	listCalls           int
	createCalls         int
	listOptions         []agent_api.TelephonyBindingListOptions
	createRequests      []agent_api.TelephonyBindingCreateRequest
	repeatability       []agent_api.TelephonyRepeatabilityOptions
	cancelCreate        context.CancelFunc
	cancelAfterSuccess  context.CancelFunc
	lastList            []agent_api.GATelephonyBinding
	targetResults       []*agent_api.TelephonyTransferTargets
	targetGetErr        error
	targetGetErrs       []error
	targetReplaceErr    error
	targetReplaceResult *agent_api.TelephonyTransferTargets
	targetGetCalls      int
	targetReplaceCalls  int
	targetRequests      []agent_api.TelephonyTransferTargets
	targetIfMatches     []string
	lastTarget          *agent_api.TelephonyTransferTargets
}

func (c *fakeTelephonyBindingClient) ListAllTelephonyBindings(
	ctx context.Context,
	agentName string,
	options agent_api.TelephonyBindingListOptions,
) ([]agent_api.GATelephonyBinding, error) {
	c.listCalls++
	c.listOptions = append(c.listOptions, options)
	if c.listErr != nil {
		return nil, c.listErr
	}
	if len(c.listResults) < c.listCalls {
		return slices.Clone(c.lastList), nil
	}
	result := c.listResults[c.listCalls-1]
	c.lastList = slices.Clone(result)
	return result, nil
}

func (c *fakeTelephonyBindingClient) CreateGATelephonyBinding(
	ctx context.Context,
	agentName string,
	request agent_api.TelephonyBindingCreateRequest,
	repeatability agent_api.TelephonyRepeatabilityOptions,
) (*agent_api.GATelephonyBinding, error) {
	c.createCalls++
	c.createRequests = append(c.createRequests, request)
	c.repeatability = append(c.repeatability, repeatability)
	if c.cancelCreate != nil {
		c.cancelCreate()
	}
	createErr := c.createErr
	if len(c.createErrs) >= c.createCalls {
		createErr = c.createErrs[c.createCalls-1]
	}
	if createErr != nil {
		return nil, createErr
	}
	created := &agent_api.GATelephonyBinding{
		ID: "opaque-service-id", Status: agent_api.TelephonyBindingStatusActive,
	}
	switch typed := request.(type) {
	case *agent_api.CreateTwilioTelephonyBindingRequest:
		created.Provider = agent_api.TelephonyProviderTwilio
		created.PhoneNumber = typed.PhoneNumber
		created.ConnectionName = typed.ConnectionName
	case *agent_api.CreateTeamsPhoneTelephonyBindingRequest:
		created.Provider = agent_api.TelephonyProviderTeamsPhoneExtensibility
		created.ResourceAccountObjectID = typed.ResourceAccountObjectID
		created.ConnectionName = typed.ConnectionName
	}
	c.lastList = append(c.lastList, *created)
	if c.cancelAfterSuccess != nil {
		c.cancelAfterSuccess()
	}
	return created, nil
}

func (c *fakeTelephonyBindingClient) GetTelephonyTransferTargets(
	ctx context.Context,
	agentName string,
) (*agent_api.TelephonyTransferTargets, error) {
	c.targetGetCalls++
	err := c.targetGetErr
	if len(c.targetGetErrs) >= c.targetGetCalls {
		err = c.targetGetErrs[c.targetGetCalls-1]
	}
	if err != nil {
		return nil, err
	}
	if len(c.targetResults) >= c.targetGetCalls {
		result := *c.targetResults[c.targetGetCalls-1]
		result.TransferTargets = slices.Clone(result.TransferTargets)
		c.lastTarget = &result
		return &result, nil
	}
	if c.lastTarget != nil {
		result := *c.lastTarget
		result.TransferTargets = slices.Clone(result.TransferTargets)
		return &result, nil
	}
	return &agent_api.TelephonyTransferTargets{TransferTargets: []agent_api.TelephonyTransferTarget{}, ETag: "etag"}, nil
}

func (c *fakeTelephonyBindingClient) ReplaceTelephonyTransferTargets(
	ctx context.Context,
	agentName string,
	request agent_api.TelephonyTransferTargets,
	ifMatch string,
) (*agent_api.TelephonyTransferTargets, error) {
	c.targetReplaceCalls++
	c.targetRequests = append(c.targetRequests, request)
	c.targetIfMatches = append(c.targetIfMatches, ifMatch)
	if c.targetReplaceErr != nil {
		return nil, c.targetReplaceErr
	}
	if c.targetReplaceResult != nil {
		result := *c.targetReplaceResult
		result.TransferTargets = slices.Clone(result.TransferTargets)
		return &result, nil
	}
	request.ETag = "new-etag"
	return &request, nil
}

func twilioYAMLBinding() agent_yaml.VoiceTelephonyBinding {
	return agent_yaml.VoiceTelephonyBinding{
		Provider: "twilio", Identifier: "+14255550123", Connection: "connection",
	}
}

func twilioGABinding(connection string) agent_api.GATelephonyBinding {
	return agent_api.GATelephonyBinding{
		ID: "opaque", Provider: agent_api.TelephonyProviderTwilio,
		PhoneNumber: "+14255550123", ConnectionName: connection,
		Status: agent_api.TelephonyBindingStatusActive,
	}
}

func mustDesiredTelephonyBindings(
	t *testing.T,
	bindings ...agent_yaml.VoiceTelephonyBinding,
) []desiredTelephonyBinding {
	t.Helper()
	desired, err := desiredTelephonyBindings(bindings)
	require.NoError(t, err)
	return desired
}

func useFastTelephonyPolling(t *testing.T) {
	t.Helper()
	previousWait := telephonyPollWait
	previousAttempts := telephonyPollMaxAttempts
	telephonyPollWait = func(context.Context) bool { return true }
	telephonyPollMaxAttempts = 5
	t.Cleanup(func() {
		telephonyPollWait = previousWait
		telephonyPollMaxAttempts = previousAttempts
	})
}

func voiceAgentObject() *agent_api.AgentObject {
	agent := &agent_api.AgentObject{Name: "voice-agent"}
	agent.Versions.Latest.Version = "1"
	return agent
}

type fakeProjectAgentChecker struct {
	err error
}

func (f fakeProjectAgentChecker) GetAgent(
	context.Context,
	string,
	string,
	bool,
) (*agent_api.AgentObject, error) {
	if f.err != nil {
		return nil, f.err
	}

	return &agent_api.AgentObject{}, nil
}

func TestWriteExistingAgentVersionWarningIfPresentSkipsErrors(t *testing.T) {
	t.Parallel()

	wroteWarning := writeExistingAgentVersionWarningIfPresent(
		t.Context(),
		fakeProjectAgentChecker{err: errors.New("lookup failed")},
		"test-agent",
	)

	require.False(t, wroteWarning)
}

func TestAgentDeploymentFailedErrorPreservesServiceDetails(t *testing.T) {
	t.Parallel()

	err := agentDeploymentFailedError(&agent_api.AgentVersionObject{
		Error: &agent_api.AgentVersionError{
			Code:    string(nextstep.UserErrorImage),
			Message: "the image could not be started",
		},
		RequestID: "request-id",
	}, "sample.services.ai.azure.com")

	serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
	require.True(t, ok)
	require.Equal(t, "create_agent.ImageError", serviceErr.ErrorCode)
	require.Equal(t, "sample.services.ai.azure.com", serviceErr.ServiceName)
	require.Contains(t, serviceErr.Message, "[ImageError] the image could not be started")
	require.Contains(t, serviceErr.Message, "request-id")
	require.Contains(t, serviceErr.Suggestion, "azd ai agent monitor --type system --follow")
}

type fakeAgentVersionStatusReader struct {
	statuses []string
	calls    int
}

func (reader *fakeAgentVersionStatusReader) GetAgentVersion(
	context.Context, string, string, string, bool,
) (*agent_api.AgentVersionObject, error) {
	status := reader.statuses[min(reader.calls, len(reader.statuses)-1)]
	reader.calls++
	if status == "error" {
		return nil, errors.New("temporary poll failure")
	}
	version := &agent_api.AgentVersionObject{Status: status}
	if status == "failed" {
		version.Error = &agent_api.AgentVersionError{
			Code: "SnapshotCreationError", Target: "HooksNotImplemented",
			Message: "The agent server does not implement the before-snapshot hook.",
		}
	}
	return version, nil
}

func TestAgentDeploymentSnapshotActivationPolling(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		statuses []string
		want     string
		calls    int
	}{
		{name: "capture pending then active", statuses: []string{"creating", "active", "active"}, want: "active", calls: 3},
		{name: "capture failed", statuses: []string{"creating", "failed", "failed"}, want: "failed", calls: 3},
		{name: "transient poll resets confirmation", statuses: []string{"active", "error", "active", "active"}, want: "active", calls: 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			reader := &fakeAgentVersionStatusReader{statuses: test.statuses}
			provider := &AgentServiceTargetProvider{}
			version, err := provider.waitForAgentActive(
				t.Context(), reader, "test.example.com", "snapshot-agent", "1", time.Nanosecond,
				time.Second, new(true), func(string) {},
			)
			if test.want == "failed" {
				require.ErrorContains(t, err, "HooksNotImplemented")
				require.Nil(t, version)
			} else {
				require.NoError(t, err)
				require.Equal(t, "active", version.Status)
			}
			require.Equal(t, test.calls, reader.calls)
		})
	}
}

func TestAgentDeploymentSnapshotActivationCancellationAndTimeout(t *testing.T) {
	t.Parallel()
	provider := &AgentServiceTargetProvider{}
	reader := &fakeAgentVersionStatusReader{statuses: []string{"creating"}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := provider.waitForAgentActive(
		ctx, reader, "test.example.com", "snapshot-agent", "1", time.Second, time.Minute, new(true), func(string) {},
	)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, reader.calls)
	_, err = provider.waitForAgentActive(
		t.Context(), reader, "test.example.com", "snapshot-agent", "1", time.Second, -time.Nanosecond, new(true), func(string) {},
	)
	require.ErrorContains(t, err, "final deployment outcome is unknown")
	require.Zero(t, reader.calls)
}

func TestAgentDeploymentSnapshotPollingErrorsTimeout(t *testing.T) {
	t.Parallel()
	for _, statuses := range [][]string{{"error"}, {"creating", "error"}} {
		t.Run(strings.Join(statuses, " then "), func(t *testing.T) {
			t.Parallel()
			reader := &fakeAgentVersionStatusReader{statuses: statuses}
			provider := &AgentServiceTargetProvider{}
			_, err := provider.waitForAgentActive(
				t.Context(), reader, "test.example.com", "snapshot-agent", "1",
				10*time.Millisecond, 100*time.Millisecond, new(true), func(string) {},
			)
			serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
			require.True(t, ok)
			require.Equal(t, "create_agent.timeout", serviceErr.ErrorCode)
			require.Contains(t, serviceErr.Message, "outcome is unknown")
			require.Contains(t, serviceErr.Message, "temporary poll failure")
			if statuses[0] == "creating" {
				require.Contains(t, serviceErr.Message, "creating")
			}
		})
	}
}

func TestAgentDeploymentPollTimeout(t *testing.T) {
	t.Parallel()
	require.Equal(t, 8*time.Minute, agentDeploymentPollTimeout)
}

func TestAgentDeploymentNonSnapshotPollingErrorPreservesClassification(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		enabled *bool
	}{
		{name: "absent"},
		{name: "disabled", enabled: new(false)},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := &AgentServiceTargetProvider{}
			reader := &fakeAgentVersionStatusReader{statuses: []string{"error"}}
			_, err := provider.waitForAgentActive(
				t.Context(), reader, "test.example.com", "ordinary-agent", "1",
				10*time.Millisecond, 100*time.Millisecond, test.enabled, func(string) {},
			)
			expected := exterrors.ServiceFromAzure(errors.New("temporary poll failure"), exterrors.OpCreateAgent)
			require.Equal(t, expected, err)
		})
	}
}

func TestAgentDeploymentFailedErrorMemorySnapshot(t *testing.T) {
	t.Parallel()
	var version agent_api.AgentVersionObject
	require.NoError(t, json.Unmarshal([]byte(`{
		"status":"failed",
		"error":{
			"code":"SnapshotCreationError",
			"target":"BeforeSnapshotHookFailed",
			"message":"The agent's before-snapshot hook failed. The hook returned HTTP status 500."
		}
	}`), &version))
	version.RequestID = "snapshot-request"
	err := agentDeploymentFailedError(&version, "test.example.com")
	serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
	require.True(t, ok)
	require.Equal(t, "create_agent.SnapshotCreationError", serviceErr.ErrorCode)
	require.Contains(t, serviceErr.Message, "BeforeSnapshotHookFailed")
	require.Contains(t, serviceErr.Message, "HTTP status 500")
	require.Contains(t, serviceErr.Message, "snapshot-request")
	require.Contains(t, serviceErr.Suggestion, "agent logs")
	require.Contains(t, serviceErr.Suggestion, "hosting library")
}

func TestAgentDeploymentErrorWithVersion(t *testing.T) {
	t.Parallel()
	const projectID = "/subscriptions/12345678-1234-1234-1234-123456789012/resourceGroups/rg-test/" +
		"providers/Microsoft.CognitiveServices/accounts/test-account/projects/test-project"
	for _, test := range []struct {
		name      string
		projectID string
		err       error
	}{
		{
			name: "first deployment capture failure", projectID: projectID,
			err: agentDeploymentFailedError(&agent_api.AgentVersionObject{
				Error: &agent_api.AgentVersionError{Code: "SnapshotCreationError", Message: "hook failed"},
			}, "test.example.com"),
		},
		{
			name: "redeployment polling failure", projectID: projectID,
			err: agentDeploymentTimeoutError(
				&agent_api.AgentVersionObject{Name: "old-agent", Version: "1", Status: "creating"},
				"test.example.com", errors.New("temporary poll failure"),
			),
		},
		{
			name: "project identity unavailable",
			err:  agentDeploymentTimeoutError(nil, "test.example.com", nil),
		},
		{
			name: "image failure remediation", projectID: projectID,
			err: agentDeploymentFailedError(&agent_api.AgentVersionObject{
				Error: &agent_api.AgentVersionError{Code: "ImageError", Message: "image failed"},
			}, "test.example.com"),
		},
		{
			name: "code failure remediation", projectID: projectID,
			err: agentDeploymentFailedError(&agent_api.AgentVersionObject{
				Error: &agent_api.AgentVersionError{Code: "CodeError", Message: "build failed"},
			}, "test.example.com"),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := agentDeploymentErrorWithVersion(test.err, test.projectID, "attempted-agent", "7")
			serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
			require.True(t, ok)
			require.Contains(t, serviceErr.Suggestion, `agent "attempted-agent" version "7"`)
			require.NotContains(t, serviceErr.Suggestion, "azd ai agent show")
			require.NotContains(t, serviceErr.Suggestion, "old-agent")
			if serviceErr.ErrorCode == "create_agent.timeout" {
				require.Contains(t, serviceErr.Message, `agent "attempted-agent" version "7"`)
				require.NotContains(t, serviceErr.Message, "old-agent")
			}
			if test.projectID != "" {
				require.Contains(t, serviceErr.Suggestion, "/build/agents/attempted-agent/build?version=7")
			}
			if test.name == "first deployment capture failure" {
				require.Contains(t, serviceErr.Suggestion, "snapshot hook diagnostics")
			} else if test.name == "redeployment polling failure" {
				require.Contains(t, serviceErr.Message, "outcome is unknown")
				require.Contains(t, serviceErr.Message, "temporary poll failure")
			} else if test.name == "image failure remediation" || test.name == "code failure remediation" {
				require.Contains(t, serviceErr.Suggestion, "azd ai agent monitor --type system --follow")
			}
		})
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		err := fmt.Errorf("deployment cancelled: %w", cause)
		wrapped := agentDeploymentErrorWithVersion(err, projectID, "attempted-agent", "7")
		require.ErrorIs(t, wrapped, cause)
		require.ErrorContains(t, wrapped, `agent "attempted-agent" version "7"`)
		require.ErrorContains(t, wrapped, "/build/agents/attempted-agent/build?version=7")
	}
}

func TestAgentDeploymentTimeoutError(t *testing.T) {
	t.Parallel()
	for _, version := range []*agent_api.AgentVersionObject{nil, {Status: "creating"}} {
		err := agentDeploymentTimeoutError(version, "test.example.com", nil)
		serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
		require.True(t, ok)
		require.Equal(t, "create_agent.timeout", serviceErr.ErrorCode)
		require.Contains(t, serviceErr.Message, "outcome is unknown")
		require.Contains(t, serviceErr.Message, "may still be running")
		require.Contains(t, serviceErr.Message, "does not mean the deployment failed")
		require.Contains(t, serviceErr.Message, "before deploying again")
		require.Contains(t, serviceErr.Message, "another deploy creates a new version")
		require.Contains(t, serviceErr.Suggestion, "Foundry portal")
		if version != nil {
			require.Contains(t, serviceErr.Message, version.Status)
		}
	}
}

func TestAgentDeploymentFailedErrorUsesFallbackCode(t *testing.T) {
	t.Parallel()

	err := agentDeploymentFailedError(&agent_api.AgentVersionObject{}, "sample.services.ai.azure.com")

	serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
	require.True(t, ok)
	require.Equal(t, "create_agent.failed", serviceErr.ErrorCode)
	require.Equal(
		t,
		"inspect the attempted agent version in the Foundry portal",
		serviceErr.Suggestion,
	)
}

func TestAgentDeploymentFailedErrorOmitsNonSnapshotTarget(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"ImageError", "CodeError", "failed"} {
		t.Run(code, func(t *testing.T) {
			err := agentDeploymentFailedError(&agent_api.AgentVersionObject{
				Error: &agent_api.AgentVersionError{
					Code: code, Message: "deployment failed", Target: "non-snapshot-target",
				},
			}, "test.example.com")
			serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
			require.True(t, ok)
			require.NotContains(t, serviceErr.Message, "non-snapshot-target")
			require.NotContains(t, serviceErr.Message, "(stage:")
		})
	}
}

func TestClassifyActivityBotErrorUsesMsaAppIDConflictCode(t *testing.T) {
	t.Parallel()

	err := classifyActivityBotError(errors.New("MsaAppId is already in use"), "client-id-1")

	serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
	require.True(t, ok)
	require.Equal(t, "ensure_activity_bot.msa_app_id_already_in_use", serviceErr.ErrorCode)
	require.Equal(t, "botservice", serviceErr.ServiceName)
	require.Equal(
		t,
		"configure the Activity Bot name to use the existing Azure Bot bound to this MsaAppID, "+
			"or remove that Bot, then retry",
		serviceErr.Suggestion,
	)
}

func TestResolveActivityBotNameReturnsMultipleBotClassification(t *testing.T) {
	t.Parallel()

	p := &AgentServiceTargetProvider{}
	_, _, err := p.resolveActivityBotName(
		t.Context(),
		fakeActivityBotFinder{err: &botservice.MultipleBotsForMsaAppIDError{}},
		"my-svc",
		"agent-a",
		"client-id-1",
		"fallback-rg",
		map[string]string{envkey.AgentBotName("my-svc"): "env-bot"},
	)

	serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
	require.True(t, ok)
	require.Equal(t, "get_activity_bot.multiple_bots_for_msa_app_id", serviceErr.ErrorCode)
	require.Empty(t, serviceErr.ServiceName)
}

func TestClassifyActivityBotErrorSeparatesTeamsChannelFailures(t *testing.T) {
	t.Parallel()

	responseErr := &azcore.ResponseError{ErrorCode: "AuthorizationFailed", StatusCode: 403}
	err := classifyActivityBotError(&botservice.TeamsChannelError{Err: responseErr}, "client-id-1")

	serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
	require.True(t, ok)
	require.Equal(t, "ensure_teams_channel.AuthorizationFailed", serviceErr.ErrorCode)
}

func TestClassifyActivityBotErrorPreservesBotServiceFailures(t *testing.T) {
	t.Parallel()

	responseErr := &azcore.ResponseError{ErrorCode: "InvalidBotConfiguration", StatusCode: 400}
	err := classifyActivityBotError(responseErr, "client-id-1")

	serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
	require.True(t, ok)
	require.Equal(t, "ensure_activity_bot.InvalidBotConfiguration", serviceErr.ErrorCode)
}

func TestAgentServiceKey_NormalizesServiceNames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"hyphens", "agent-tools", "AGENT_TOOLS"},
		{"spaces", "agent tools", "AGENT_TOOLS"},
		{"mixed", "my-agent tools", "MY_AGENT_TOOLS"},
		{"already upper", "TOOLS", "TOOLS"},
		{"lowercase", "tools", "TOOLS"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := agentServiceKey(tt.input)
			if got != tt.expected {
				t.Errorf("agentServiceKey(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestDependencyConditionLookupPrefersAzdEnvironment(t *testing.T) {
	t.Setenv("DEPLOY_TOOLS", "true")
	provider := &AgentServiceTargetProvider{dependencyEnv: map[string]string{"DEPLOY_TOOLS": "false"}}
	require.Equal(t, "false", provider.dependencyEnvValue("DEPLOY_TOOLS"))
	provider.dependencyEnv = nil
	require.Equal(t, "true", provider.dependencyEnvValue("DEPLOY_TOOLS"))
}

func TestDeployHostedCodeAgentReadsProcessLocation(t *testing.T) {
	t.Setenv("AZURE_LOCATION", "eastus2")
	provider := &AgentServiceTargetProvider{}

	_, err := provider.deployHostedCodeAgent(
		t.Context(),
		&azdext.ServiceConfig{},
		&azdext.ServiceContext{},
		func(string) {},
		agent_yaml.ContainerAgent{},
		nil,
	)

	require.Error(t, err)
	require.NotContains(t, err.Error(), "AZURE_LOCATION is not set")
	require.Contains(t, err.Error(), "code ZIP artifact not found")
}

// stubContainerServer is a minimal ContainerServiceServer that returns
// success responses for Build, Package, and Publish.
type stubContainerServer struct {
	azdext.UnimplementedContainerServiceServer
	buildCalls   atomic.Int32
	packageCalls atomic.Int32
	publishCalls atomic.Int32
	buildRequest *azdext.ContainerBuildRequest
	packRequest  *azdext.ContainerPackageRequest
	pubRequest   *azdext.ContainerPublishRequest
	packageImage string
	publishImage string
	publishErr   error
}

func (s *stubContainerServer) Build(
	_ context.Context,
	request *azdext.ContainerBuildRequest,
) (*azdext.ContainerBuildResponse, error) {
	s.buildCalls.Add(1)
	s.buildRequest = request
	return &azdext.ContainerBuildResponse{
		Result: &azdext.ServiceBuildResult{
			Artifacts: []*azdext.Artifact{{
				Kind:     azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER,
				Location: "test-image:latest",
			}},
		},
	}, nil
}

func (s *stubContainerServer) Package(
	_ context.Context,
	request *azdext.ContainerPackageRequest,
) (*azdext.ContainerPackageResponse, error) {
	s.packageCalls.Add(1)
	s.packRequest = request
	image := s.packageImage
	if image == "" {
		image = "myregistry.azurecr.io/test-image:latest"
	}
	return &azdext.ContainerPackageResponse{
		Result: &azdext.ServicePackageResult{
			Artifacts: []*azdext.Artifact{{
				Kind:         azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER,
				Location:     image,
				LocationKind: azdext.LocationKind_LOCATION_KIND_REMOTE,
			}},
		},
	}, nil
}

func (s *stubContainerServer) Publish(
	_ context.Context,
	request *azdext.ContainerPublishRequest,
) (*azdext.ContainerPublishResponse, error) {
	s.publishCalls.Add(1)
	s.pubRequest = request
	if s.publishErr != nil {
		return nil, s.publishErr
	}

	image := s.publishImage
	if image == "" {
		image = "myregistry.azurecr.io/test-image:latest"
	}
	return &azdext.ContainerPublishResponse{
		Result: &azdext.ServicePublishResult{
			Artifacts: []*azdext.Artifact{{
				Kind:         azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER,
				Location:     image,
				LocationKind: azdext.LocationKind_LOCATION_KIND_REMOTE,
			}},
		},
	}, nil
}

// newContainerTestClient spins up a gRPC server with the given container
// service and returns an AzdClient connected to it.
func newContainerTestClient(t *testing.T, containerSrv azdext.ContainerServiceServer) *azdext.AzdClient {
	t.Helper()
	return newServiceTargetTestClient(t, containerSrv, nil)
}

func newServiceTargetTestClient(
	t *testing.T,
	containerSrv azdext.ContainerServiceServer,
	promptSrv azdext.PromptServiceServer,
	projectSrvs ...azdext.ProjectServiceServer,
) *azdext.AzdClient {
	t.Helper()

	srv := grpc.NewServer()
	azdext.RegisterEnvironmentServiceServer(srv, &stubInitializeEnvServer{})
	if containerSrv != nil {
		azdext.RegisterContainerServiceServer(srv, containerSrv)
	}
	if promptSrv != nil {
		azdext.RegisterPromptServiceServer(srv, promptSrv)
	}
	if len(projectSrvs) > 0 && projectSrvs[0] != nil {
		azdext.RegisterProjectServiceServer(srv, projectSrvs[0])
	} else {
		azdext.RegisterProjectServiceServer(srv, &previewProjectServer{})
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})

	client, err := azdext.NewAzdClient(azdext.WithAddress(lis.Addr().String()))
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })

	return client
}

type stubProjectServer struct {
	azdext.UnimplementedProjectServiceServer
	project     *azdext.ProjectConfig
	configValue *structpb.Value
	getCalls    atomic.Int32
	getErr      error
}

func (s *stubProjectServer) GetServiceConfigValue(
	context.Context, *azdext.GetServiceConfigValueRequest,
) (*azdext.GetServiceConfigValueResponse, error) {
	return &azdext.GetServiceConfigValueResponse{Value: s.configValue, Found: s.configValue != nil}, nil
}

func TestDependencyConditionScalarValues(t *testing.T) {
	tests := []struct {
		name    string
		value   any
		enabled bool
	}{
		{name: "boolean false", value: false, enabled: false},
		{name: "boolean true", value: true, enabled: true},
		{name: "number zero", value: 0, enabled: false},
		{name: "number one", value: 1, enabled: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, err := structpb.NewValue(tt.value)
			require.NoError(t, err)
			client := newServiceTargetTestClient(t, nil, nil, &stubProjectServer{configValue: value})
			provider := &AgentServiceTargetProvider{azdClient: client}

			enabled, err := provider.isDependencyEnabled(t.Context(), "tools")
			require.NoError(t, err)
			require.Equal(t, tt.enabled, enabled)
		})
	}
}

func (s *stubProjectServer) Get(
	context.Context, *azdext.EmptyRequest,
) (*azdext.GetProjectResponse, error) {
	s.getCalls.Add(1)
	if s.getErr != nil {
		return nil, s.getErr
	}
	return &azdext.GetProjectResponse{Project: s.project}, nil
}

type stubInitializeEnvServer struct {
	azdext.UnimplementedEnvironmentServiceServer
}

func (s *stubInitializeEnvServer) GetValues(
	context.Context, *azdext.GetEnvironmentRequest,
) (*azdext.KeyValueListResponse, error) {
	return &azdext.KeyValueListResponse{}, nil
}

func (s *stubInitializeEnvServer) GetConfig(
	context.Context, *azdext.GetConfigRequest,
) (*azdext.GetConfigResponse, error) {
	return &azdext.GetConfigResponse{}, nil
}

func (s *stubInitializeEnvServer) GetCurrent(
	context.Context, *azdext.EmptyRequest,
) (*azdext.EnvironmentResponse, error) {
	return &azdext.EnvironmentResponse{Environment: &azdext.Environment{Name: "test-env"}}, nil
}

func (s *stubInitializeEnvServer) GetValue(
	context.Context, *azdext.GetEnvRequest,
) (*azdext.KeyValueResponse, error) {
	return &azdext.KeyValueResponse{Value: "00000000-0000-0000-0000-000000000000"}, nil
}

type stubAccountServer struct {
	azdext.UnimplementedAccountServiceServer
}

func (s *stubAccountServer) LookupTenant(
	context.Context, *azdext.LookupTenantRequest,
) (*azdext.LookupTenantResponse, error) {
	return &azdext.LookupTenantResponse{TenantId: "00000000-0000-0000-0000-000000000000"}, nil
}

func newInitializeTestClient(t *testing.T, projectRoot string) *azdext.AzdClient {
	t.Helper()

	srv := grpc.NewServer()
	azdext.RegisterProjectServiceServer(srv, &stubProjectServer{
		project: &azdext.ProjectConfig{Path: projectRoot},
	})
	azdext.RegisterEnvironmentServiceServer(srv, &stubInitializeEnvServer{})
	azdext.RegisterAccountServiceServer(srv, &stubAccountServer{})

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})

	client, err := azdext.NewAzdClient(azdext.WithAddress(lis.Addr().String()))
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })

	return client
}

type stubPromptServer struct {
	azdext.UnimplementedPromptServiceServer
	selectedIndex int32
	selectCalls   atomic.Int32
	lastSelect    *azdext.SelectRequest
	err           error
}

func (s *stubPromptServer) Select(
	_ context.Context,
	req *azdext.SelectRequest,
) (*azdext.SelectResponse, error) {
	s.selectCalls.Add(1)
	s.lastSelect = req
	if s.err != nil {
		return nil, s.err
	}
	return &azdext.SelectResponse{Value: &s.selectedIndex}, nil
}

func newPromptTestClient(t *testing.T, promptSrv azdext.PromptServiceServer) *azdext.AzdClient {
	t.Helper()
	return newServiceTargetTestClient(t, nil, promptSrv)
}

type legacyPreBuiltEnvironmentServer struct {
	stubInitializeEnvServer
}

func (s *legacyPreBuiltEnvironmentServer) GetValue(
	_ context.Context,
	_ *azdext.GetEnvRequest,
) (*azdext.KeyValueResponse, error) {
	return &azdext.KeyValueResponse{Value: "true"}, nil
}

func newLegacyPreBuiltTestClient(t *testing.T, promptSrv azdext.PromptServiceServer) *azdext.AzdClient {
	t.Helper()

	srv := grpc.NewServer()
	azdext.RegisterPromptServiceServer(srv, promptSrv)
	azdext.RegisterEnvironmentServiceServer(srv, &legacyPreBuiltEnvironmentServer{})

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})

	client, err := azdext.NewAzdClient(azdext.WithAddress(lis.Addr().String()))
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	return client
}

func TestInitializeIsCheapAndSideEffectFree(t *testing.T) {
	// azd-core calls ServiceTargetProvider.Initialize for every service on
	// every action (provision, deploy, env refresh, show, ...). Initialize
	// must not touch disk, prompt for credentials, or call Azure. The
	// agent.yaml lookup lives in ensureDeployContext and runs only when
	// a deploy-time entrypoint needs it.

	// Project root with NO agent.yaml/agent.yml anywhere.
	projectRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, "svc"), 0o750))

	provider := &AgentServiceTargetProvider{
		azdClient: newInitializeTestClient(t, projectRoot),
	}

	// Initialize must succeed and leave heavy state untouched.
	require.NoError(t, provider.Initialize(t.Context(), &azdext.ServiceConfig{Name: "echo", RelativePath: "svc"}))
	require.Empty(t, provider.agentDefinitionPath)
	require.Nil(t, provider.credential)
	require.Empty(t, provider.tenantId)

	// Same provider, called again with the same service config: still no-op.
	require.NoError(t, provider.Initialize(t.Context(), &azdext.ServiceConfig{Name: "echo", RelativePath: "svc"}))
}

func TestEndpointsPreservesProjectNotFoundError(t *testing.T) {
	t.Parallel()

	projectServer := &stubProjectServer{
		getErr: status.Error(codes.NotFound, "project not found"),
	}
	provider := &AgentServiceTargetProvider{
		azdClient: newServiceTargetTestClient(t, nil, nil, projectServer),
	}
	service := inlineAgentService(t, map[string]any{
		"kind":  "voice",
		"name":  "voice-agent",
		"model": map[string]any{"id": "gpt-realtime"},
	})

	_, err := provider.Endpoints(t.Context(), service, nil)

	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	require.Equal(t, exterrors.CodeProjectNotFound, localErr.Code)
	require.Contains(t, localErr.Message, "failed to get project while resolving agent service")
	require.Contains(t, localErr.Suggestion, "azd init")
	require.EqualValues(t, 1, projectServer.getCalls.Load())
}

func TestInitializeValidatesRegistryConnectionLifecycle(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		registry     bool
		docker       bool
		passthrough  bool
		remoteBuild  bool
		wantContains string
	}{
		{name: "registry with passthrough", registry: true, passthrough: true},
		{
			name:         "registry without docker",
			registry:     true,
			wantContains: "requires docker.imagePassthrough: true",
		},
		{
			name:         "registry with zero-value docker",
			registry:     true,
			docker:       true,
			wantContains: "requires docker.imagePassthrough: true",
		},
		{
			name:         "registry with remote build",
			registry:     true,
			passthrough:  true,
			remoteBuild:  true,
			wantContains: "cannot be combined with docker.remoteBuild",
		},
		{name: "legacy image without docker"},
		{name: "legacy image with remote build", docker: true, remoteBuild: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			agentDef := sampleContainerAgent()
			agentDef.Image = "registry.example.com/agents/my-agent:v1"
			agentDef.RegistryConnectionID = ""
			if test.registry {
				agentDef.RegistryConnectionID = "private-registry"
			}
			props, err := AgentDefinitionToServiceProperties(agentDef, nil)
			require.NoError(t, err)

			var dockerOptions *azdext.DockerProjectOptions
			if test.docker || test.passthrough || test.remoteBuild {
				dockerOptions = &azdext.DockerProjectOptions{
					RemoteBuild:      test.remoteBuild,
					ImagePassthrough: test.passthrough,
				}
			}
			provider := &AgentServiceTargetProvider{}
			err = provider.Initialize(t.Context(), &azdext.ServiceConfig{
				Name:                 "my-agent",
				Host:                 "azure.ai.agent",
				Image:                agentDef.Image,
				Docker:               dockerOptions,
				AdditionalProperties: props,
			})

			if test.wantContains != "" {
				require.ErrorContains(t, err, test.wantContains)
			} else {
				require.NoError(t, err)
			}
			require.Empty(t, provider.agentDefinitionPath)
			require.Nil(t, provider.credential)
			require.Empty(t, provider.tenantId)
		})
	}
}

func TestInitializeValidatesRegistryLifecycleFromRef(t *testing.T) {
	projectRoot := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(projectRoot, "agent.yaml"),
		[]byte("kind: hosted\nname: ref-agent\nregistryConnectionId: private-registry\n"),
		0o600,
	))
	props, err := structpb.NewStruct(map[string]any{"$ref": "./agent.yaml"})
	require.NoError(t, err)
	provider := &AgentServiceTargetProvider{
		azdClient: newInitializeTestClient(t, projectRoot),
	}

	err = provider.Initialize(t.Context(), &azdext.ServiceConfig{
		Name:                 "ref-agent",
		Host:                 foundryAgentHost,
		Image:                "registry.example.com/team/agent:v1",
		AdditionalProperties: props,
	})
	require.ErrorContains(t, err, "requires docker.imagePassthrough: true")
}

func TestInitializeRejectsLegacyDiskDefinition(t *testing.T) {
	projectRoot := t.TempDir()
	serviceDir := filepath.Join(projectRoot, "svc")
	require.NoError(t, os.MkdirAll(serviceDir, 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(serviceDir, "agent.yaml"),
		[]byte("kind: hosted\nname: disk-agent\nregistryConnectionId: private-registry\n"),
		0o600,
	))
	provider := &AgentServiceTargetProvider{
		azdClient: newInitializeTestClient(t, projectRoot),
	}

	require.NoError(t, provider.Initialize(t.Context(), &azdext.ServiceConfig{
		Name:         "disk-agent",
		Host:         foundryAgentHost,
		RelativePath: "svc",
		Image:        "registry.example.com/team/agent:v1",
	}))
	err := provider.ensureDeployContext(t.Context())
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	require.Equal(t, exterrors.CodeAgentDefinitionNotFound, localErr.Code)
	require.Contains(t, localErr.Suggestion, "explicit root $ref on the service entry")
}

func TestInitializeRejectsProjectLocalAgentYaml(t *testing.T) {
	t.Setenv("AGENT_DEFINITION_PATH", "")

	projectRoot := t.TempDir()
	serviceDir := filepath.Join(projectRoot, "svc")
	require.NoError(t, os.MkdirAll(serviceDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(serviceDir, "agent.yaml"), []byte("kind: hostedAgent\n"), 0o600))

	provider := &AgentServiceTargetProvider{
		azdClient: newInitializeTestClient(t, projectRoot),
	}

	require.NoError(t, provider.Initialize(t.Context(), &azdext.ServiceConfig{
		Name: "echo", Host: foundryAgentHost, RelativePath: "svc",
	}))
	err := provider.ensureDeployContext(t.Context())
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	require.Equal(t, exterrors.CodeAgentDefinitionNotFound, localErr.Code)
	require.Empty(t, provider.agentDefinitionPath)
}

// TestInitializeResolvesPromptAgentFileRef verifies prompt $ref content is
// expanded into the service definition during initialization.
func TestInitializeResolvesPromptAgentFileRef(t *testing.T) {
	t.Setenv("AGENT_DEFINITION_PATH", "")

	projectRoot := t.TempDir()
	serviceDir := filepath.Join(projectRoot, "svc")
	require.NoError(t, os.MkdirAll(serviceDir, 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(serviceDir, "triage.yaml"),
		[]byte("kind: prompt\nname: triage\nmodel: gpt-4.1-mini\ninstructions: hi\n"),
		0o600,
	))

	props, err := structpb.NewStruct(map[string]any{"$ref": "./svc/triage.yaml"})
	require.NoError(t, err)

	provider := &AgentServiceTargetProvider{
		azdClient: newInitializeTestClient(t, projectRoot),
	}
	require.NoError(t, provider.Initialize(t.Context(), &azdext.ServiceConfig{
		Name:                 "triage",
		Host:                 "azure.ai.agent",
		RelativePath:         "svc",
		AdditionalProperties: props,
	}))

	require.NoError(t, provider.ensureDeployContext(t.Context()))
	require.Equal(t, filepath.Join(serviceDir, "triage.yaml"), provider.agentDefinitionPath)
	require.True(t, ServiceIsPromptAgent(provider.serviceConfig))
}

func TestLifecycleResolvesFreshPromptAgentRefBeforeDispatch(t *testing.T) {
	t.Setenv("AGENT_DEFINITION_PATH", "")

	projectRoot := t.TempDir()
	agentPath := filepath.Join(projectRoot, "agent.yaml")
	require.NoError(t, os.WriteFile(
		agentPath,
		[]byte("kind: prompt\nname: ref-agent\nmodel: gpt-5-mini\ninstructions: hi\n"),
		0o600,
	))
	newConfig := func() *azdext.ServiceConfig {
		return &azdext.ServiceConfig{
			Name:                 "ref-agent",
			Host:                 foundryAgentHost,
			AdditionalProperties: mustStruct(t, map[string]any{"$ref": "./agent.yaml"}),
		}
	}

	provider := &AgentServiceTargetProvider{azdClient: newInitializeTestClient(t, projectRoot)}
	require.NoError(t, provider.Initialize(t.Context(), newConfig()))

	packageConfig := newConfig()
	packageResult, err := provider.Package(t.Context(), packageConfig, &azdext.ServiceContext{}, func(string) {})
	require.NoError(t, err)
	require.NotNil(t, packageResult)
	require.True(t, ServiceIsPromptAgent(packageConfig))

	publishConfig := newConfig()
	publishResult, err := provider.Publish(
		t.Context(), publishConfig, &azdext.ServiceContext{}, &azdext.TargetResource{},
		&azdext.PublishOptions{}, func(string) {},
	)
	require.NoError(t, err)
	require.NotNil(t, publishResult)
	require.True(t, ServiceIsPromptAgent(publishConfig))

	targetConfig := newConfig()
	defaultCalled := false
	target, err := provider.GetTargetResource(t.Context(), "subscription", targetConfig, func() (*azdext.TargetResource, error) {
		defaultCalled = true
		return nil, errors.New("default resolver must not be called")
	})
	require.NoError(t, err)
	require.False(t, defaultCalled)
	require.Equal(t, "subscription", target.SubscriptionId)
	require.True(t, ServiceIsPromptAgent(targetConfig))
}

// TestInitializeRejectsMissingPromptAgentFileRef pins that a `$ref` naming a file
// that is not there is a typo, not an opt-out: falling back to the agent.yaml
// convention would deploy a different definition than azure.yaml names.
func TestInitializeRejectsMissingPromptAgentFileRef(t *testing.T) {
	t.Setenv("AGENT_DEFINITION_PATH", "")

	projectRoot := t.TempDir()
	serviceDir := filepath.Join(projectRoot, "svc")
	require.NoError(t, os.MkdirAll(serviceDir, 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(serviceDir, "agent.yaml"),
		[]byte("kind: prompt\nname: triage\nmodel: gpt-4.1-mini\ninstructions: hi\n"),
		0o600,
	))

	props, err := structpb.NewStruct(map[string]any{"$ref": "./svc/missing.yaml"})
	require.NoError(t, err)

	provider := &AgentServiceTargetProvider{
		azdClient: newInitializeTestClient(t, projectRoot),
	}
	err = provider.Initialize(t.Context(), &azdext.ServiceConfig{
		Name:                 "triage",
		Host:                 "azure.ai.agent",
		RelativePath:         "svc",
		AdditionalProperties: props,
	})

	require.Error(t, err)
	require.Empty(t, provider.agentDefinitionPath)
}

func TestInitializeRejectsAgentYamlSymlinkEscapingRoot(t *testing.T) {
	t.Setenv("AGENT_DEFINITION_PATH", "")

	parent := t.TempDir()
	projectRoot := filepath.Join(parent, "project")
	serviceDir := filepath.Join(projectRoot, "svc")
	outside := filepath.Join(parent, "outside")
	require.NoError(t, os.MkdirAll(serviceDir, 0o750))
	require.NoError(t, os.MkdirAll(outside, 0o750))

	outsideAgentYaml := filepath.Join(outside, "agent.yaml")
	require.NoError(t, os.WriteFile(outsideAgentYaml, []byte("kind: hostedAgent\n"), 0o600))
	createSymlinkOrSkip(t, outsideAgentYaml, filepath.Join(serviceDir, "agent.yaml"))

	provider := &AgentServiceTargetProvider{
		azdClient: newInitializeTestClient(t, projectRoot),
	}

	require.NoError(t, provider.Initialize(t.Context(), &azdext.ServiceConfig{Name: "echo", RelativePath: "svc"}))

	err := provider.ensureDeployContext(t.Context())

	require.Error(t, err)
	require.Contains(t, err.Error(), "escapes project root")
	require.Empty(t, provider.agentDefinitionPath)
}

func TestDeployTimeServiceConfigReplacesInitializeSnapshot(t *testing.T) {
	// azd core re-expands ${VAR} against the environment on every
	// call, so a deploy-time config can carry a value that was still
	// unset (and therefore expanded to "") when Initialize ran.
	// `azd up` initializes service targets before provisioning
	// prompts for a missing subscription or location, so keeping the
	// Initialize snapshot would deploy those empty strings.
	t.Setenv("AGENT_DEFINITION_PATH", "")

	projectRoot := t.TempDir()
	serviceDir := filepath.Join(projectRoot, "svc")
	require.NoError(t, os.MkdirAll(serviceDir, 0o750))
	props := mustStruct(t, map[string]any{"kind": "hosted", "name": "echo"})

	provider := &AgentServiceTargetProvider{
		azdClient: newInitializeTestClient(t, projectRoot),
	}

	// AGENT_REGION references an unset variable at Initialize time.
	stale := &azdext.ServiceConfig{
		Name:                 "echo",
		Host:                 foundryAgentHost,
		RelativePath:         "svc",
		Environment:          map[string]string{"AGENT_REGION": ""},
		AdditionalProperties: props,
	}
	require.NoError(t, provider.Initialize(t.Context(), stale))
	require.NoError(t, provider.ensureDeployContext(t.Context()))

	// The user is prompted during provision, so core hands the
	// deploy-time call a config with the persisted value.
	fresh := &azdext.ServiceConfig{
		Name:                 "echo",
		Host:                 foundryAgentHost,
		RelativePath:         "svc",
		Environment:          map[string]string{"AGENT_REGION": "westus2"},
		AdditionalProperties: props,
	}

	// Deploy must adopt the config it was handed rather than reuse the
	// snapshot. It still fails further along (this stub has no Foundry
	// project), which is after the config has been adopted.
	_, err := provider.Deploy(
		t.Context(),
		fresh,
		&azdext.ServiceContext{},
		nil,
		func(string) {},
	)
	require.Error(t, err)
	require.Same(t, fresh, provider.serviceConfig)

	prep, err := provider.prepareDeploy(
		provider.serviceConfig,
		sampleContainerAgent(),
		map[string]string{"FOUNDRY_PROJECT_ENDPOINT": "https://project.example"},
		[]agent_yaml.AgentBuildOption{
			agent_yaml.WithImageURL("registry.example/agent:latest"),
		},
	)
	require.NoError(t, err)
	require.Equal(t, "westus2", prep.resolvedEnvVars["AGENT_REGION"])
}

func TestBuildVoiceWSProtocolURL(t *testing.T) {
	got := buildVoiceWSProtocolURL(
		"https://acct.services.ai.azure.com/api/projects/proj/",
		"voice-agent",
	)
	require.Equal(
		t,
		"wss://acct.services.ai.azure.com/api/projects/proj/agents/voice-agent/endpoint/protocols/voice?api-version=v1",
		got,
	)
}

func TestValidateVoiceAgentDeployResponse(t *testing.T) {
	t.Run("requires name and latest version", func(t *testing.T) {
		agent := &agent_api.AgentObject{Name: "voice-agent"}
		agent.Versions.Latest.Version = "1"
		err := validateVoiceAgentDeployResponse(agent)
		require.NoError(t, err)
	})

	t.Run("missing name rejected", func(t *testing.T) {
		err := validateVoiceAgentDeployResponse(&agent_api.AgentObject{})
		require.ErrorContains(t, err, "missing agent name")
	})

	t.Run("missing version rejected", func(t *testing.T) {
		err := validateVoiceAgentDeployResponse(&agent_api.AgentObject{Name: "voice-agent"})
		require.ErrorContains(t, err, "missing latest agent version")
	})
}

func TestShouldUpdateVoiceAgent(t *testing.T) {
	t.Run("remote found updates", func(t *testing.T) {
		update, err := shouldUpdateVoiceAgent(&agent_api.AgentObject{Name: "voice"}, nil)
		require.NoError(t, err)
		require.True(t, update)
	})

	t.Run("persisted protocol does not prohibit a new protocol version", func(t *testing.T) {
		for _, transition := range []struct {
			from agent_yaml.VoiceSubProtocol
			to   agent_yaml.VoiceSubProtocol
		}{
			{from: agent_yaml.VoiceSubProtocolRealtime, to: agent_yaml.VoiceSubProtocolLive},
			{from: agent_yaml.VoiceSubProtocolLive, to: agent_yaml.VoiceSubProtocolRealtime},
		} {
			remote := &agent_api.AgentObject{Name: "voice"}
			remote.Versions.Latest.Definition = agent_api.VoiceAgentDefinition{SubProtocol: string(transition.from)}
			update, err := shouldUpdateVoiceAgent(remote, nil)
			require.NoError(t, err)
			require.True(t, update)

			voice := agent_yaml.VoiceAgent{
				Kind: agent_yaml.AgentKindVoice, Name: "voice",
				SubProtocol: transition.to,
				Model:       &agent_yaml.Model{Id: "gpt-realtime"},
			}
			if transition.to == agent_yaml.VoiceSubProtocolLive {
				voice.ModelType = agent_yaml.VoiceModelTypeSelfDeployed
				voice.Model.Id = "gpt-live-1"
			}
			request, err := agent_yaml.CreateVoiceAgentAPIRequest(voice)
			require.NoError(t, err)
			definition := request.Definition.(agent_api.VoiceAgentDefinition)
			require.Equal(t, string(transition.to), definition.SubProtocol)
		}
	})

	t.Run("remote nil creates", func(t *testing.T) {
		update, err := shouldUpdateVoiceAgent(nil, nil)
		require.NoError(t, err)
		require.False(t, update)
	})

	t.Run("not found creates", func(t *testing.T) {
		update, err := shouldUpdateVoiceAgent(nil, &azcore.ResponseError{StatusCode: http.StatusNotFound})
		require.NoError(t, err)
		require.False(t, update)
	})

	t.Run("other get error returns error", func(t *testing.T) {
		update, err := shouldUpdateVoiceAgent(nil, &azcore.ResponseError{StatusCode: http.StatusInternalServerError})
		require.Error(t, err)
		require.False(t, update)
	})
}

func createSymlinkOrSkip(t *testing.T, oldname, newname string) {
	t.Helper()

	if err := os.Symlink(oldname, newname); err != nil {
		if errors.Is(err, os.ErrPermission) || os.IsPermission(err) ||
			strings.Contains(strings.ToLower(err.Error()), "privilege") {
			t.Skipf("symlink creation not permitted: %v", err)
		}
		t.Fatalf("create symlink: %v", err)
	}
}

// stubEnvServer records SetValue calls for testing registerAgentEnvironmentVariables.
type stubEnvServer struct {
	azdext.UnimplementedEnvironmentServiceServer
	values map[string]string
	writes []*azdext.SetEnvRequest
}

func (s *stubEnvServer) SetValue(
	_ context.Context, req *azdext.SetEnvRequest,
) (*azdext.EmptyResponse, error) {
	if s.values == nil {
		s.values = make(map[string]string)
	}
	s.values[req.Key] = req.Value
	s.writes = append(s.writes, req)
	return &azdext.EmptyResponse{}, nil
}

// newEnvTestClient serves the environment stub and optional project stub over gRPC.
func newEnvTestClient(
	t *testing.T, envSrv azdext.EnvironmentServiceServer, projectSrvs ...azdext.ProjectServiceServer,
) *azdext.AzdClient {
	t.Helper()

	srv := grpc.NewServer()
	azdext.RegisterEnvironmentServiceServer(srv, envSrv)
	if len(projectSrvs) > 0 && projectSrvs[0] != nil {
		azdext.RegisterProjectServiceServer(srv, projectSrvs[0])
		if telemetrySrv, ok := projectSrvs[0].(azdext.TelemetryServiceServer); ok {
			azdext.RegisterTelemetryServiceServer(srv, telemetrySrv)
		}
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})

	client, err := azdext.NewAzdClient(
		azdext.WithAddress(lis.Addr().String()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })

	return client
}

type snapshotPhaseProjectServer struct {
	stubProjectServer
	azdext.UnimplementedTelemetryServiceServer
	mu       sync.Mutex
	requests []*azdext.ReportUsageRequest
}

func (server *snapshotPhaseProjectServer) ReportUsage(
	_ context.Context, request *azdext.ReportUsageRequest,
) (*azdext.ReportUsageResponse, error) {
	server.mu.Lock()
	defer server.mu.Unlock()
	server.requests = append(server.requests, request)
	return &azdext.ReportUsageResponse{Accepted: false}, nil
}

type snapshotPhaseEnvironmentServer struct {
	stubEnvServer
}

func (server *snapshotPhaseEnvironmentServer) GetCurrent(
	context.Context, *azdext.EmptyRequest,
) (*azdext.EnvironmentResponse, error) {
	return &azdext.EnvironmentResponse{Environment: &azdext.Environment{Name: "test"}}, nil
}

func (server *snapshotPhaseEnvironmentServer) GetConfig(
	context.Context, *azdext.GetConfigRequest,
) (*azdext.GetConfigResponse, error) {
	return &azdext.GetConfigResponse{}, nil
}

func (server *snapshotPhaseEnvironmentServer) GetValues(
	context.Context, *azdext.GetEnvironmentRequest,
) (*azdext.KeyValueListResponse, error) {
	values := make([]*azdext.KeyValue, 0, len(server.values))
	for key, value := range server.values {
		values = append(values, &azdext.KeyValue{Key: key, Value: value})
	}
	return &azdext.KeyValueListResponse{KeyValues: values}, nil
}

func TestSnapshotDeployUsesExistingPhaseCompletion(t *testing.T) {
	t.Setenv(featureflags.MemorySnapshot.EnvVar, "true")
	t.Setenv("AGENT_DEFINITION_PATH", "")
	resourceID, err := arm.ParseResourceID("/subscriptions/sub/resourceGroups/rg/providers/" +
		"Microsoft.CognitiveServices/accounts/account/projects/project")
	require.NoError(t, err)
	transport := recordproxy.Transport
	t.Cleanup(func() { recordproxy.Transport = transport })
	recordproxy.Transport = hostedResourceErrorTransport(func(request *http.Request) (*http.Response, error) {
		code, body := http.StatusOK, `{"name":"worker","version":"1","status":"active"}`
		if request.Method == http.MethodGet && !strings.Contains(request.URL.Path, "/versions/") {
			code, body = http.StatusNotFound, `{"error":{"code":"not_found"}}`
		}
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
	})
	for _, test := range []struct {
		name       string
		properties map[string]any
		definition string
		previewOff bool
		invalidEnv bool
		prompt     bool
		wantMarker bool
		wantError  string
	}{
		{name: "unspecified"},
		{name: "disabled", properties: map[string]any{"enableMemorySnapshot": false}},
		{name: "enabled", properties: map[string]any{"enableMemorySnapshot": true}, wantMarker: true},
		{name: "failure after resolution", properties: map[string]any{"enableMemorySnapshot": true},
			invalidEnv: true, wantMarker: true, wantError: "INVALID-NAME"},
		{name: "preview disabled", properties: map[string]any{"enableMemorySnapshot": true},
			previewOff: true, wantError: featureflags.MemorySnapshot.ID},
		{name: "unresolved definition", properties: map[string]any{"$ref": "./missing.yaml"}, wantError: "missing.yaml"},
		{name: "prompt deployment", prompt: true, wantError: "FOUNDRY_PROJECT_ENDPOINT"},
		{name: "reference overridden to disabled",
			properties: map[string]any{"$ref": "./definition.yaml", "enableMemorySnapshot": false},
			definition: "kind: hosted\nname: worker\nenableMemorySnapshot: true\n" +
				"protocols:\n  - protocol: responses\n    version: '1.0.0'\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.previewOff {
				t.Setenv(featureflags.MemorySnapshot.EnvVar, "false")
			}
			root := t.TempDir()
			if test.definition != "" {
				require.NoError(t, os.WriteFile(filepath.Join(root, "definition.yaml"), []byte(test.definition), 0o600))
			}
			recorder := &snapshotPhaseProjectServer{
				project: &azdext.ProjectConfig{Path: root}}
			env := &snapshotPhaseEnvironmentServer{values: map[string]string{
				"FOUNDRY_PROJECT_ENDPOINT": "https://example.test", "AZURE_AI_PROJECT_ID": resourceID.String(),
				"AZURE_LOCATION": "eastus",
			}}
			if test.prompt {
				env.values["FOUNDRY_PROJECT_ENDPOINT"] = "not-a-url"
			}
			client := newEnvTestClient(t, env, recorder)
			provider := &AgentServiceTargetProvider{azdClient: client, projectPath: root, deployContextReady: true,
				credential: hostedResourceErrorCredential{}, foundryProject: resourceID, env: &azdext.Environment{Name: "test"}}
			definition := map[string]any{"kind": "hosted", "name": "worker",
				"protocols": []any{map[string]any{"protocol": "responses", "version": "1.0.0"}}}
			if test.prompt {
				definition = map[string]any{"kind": "prompt", "name": "worker", "model": "model", "instructions": "Help."}
			} else if _, fromRef := test.properties["$ref"]; fromRef {
				definition = map[string]any{}
			}
			maps.Copy(definition, test.properties)
			service := &azdext.ServiceConfig{Name: "agent", Host: "azure.ai.agent",
				AdditionalProperties: mustStruct(t, definition)}
			if test.invalidEnv {
				service.Environment = map[string]string{"INVALID-NAME": "value"}
			}
			result, deploymentErr := provider.Deploy(t.Context(), service,
				&azdext.ServiceContext{Publish: []*azdext.Artifact{{Kind: azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER,
					LocationKind: azdext.LocationKind_LOCATION_KIND_REMOTE, Location: "registry.example/agent:latest"}}},
				nil, func(string) {})
			want := "success"
			if test.wantError != "" {
				want = "error"
				require.ErrorContains(t, deploymentErr, test.wantError)
			} else {
				require.NoError(t, deploymentErr)
				require.NotNil(t, result)
			}
			recorder.mu.Lock()
			defer recorder.mu.Unlock()
			completed := 0
			for _, request := range recorder.requests {
				if request.EventName != "agent.phase.completed" {
					require.NotContains(t, request.Attributes, "agent.memory.snapshot")
					continue
				}
				completed++
				if test.wantMarker {
					require.Equal(t, "true", request.Attributes["agent.memory.snapshot"])
				} else {
					require.NotContains(t, request.Attributes, "agent.memory.snapshot")
				}
				require.Equal(t, want, request.Attributes["agent.phase.outcome"])
				require.NotEmpty(t, request.Attributes["agent.phase.attempt_id"])
				require.Contains(t, request.Attributes, "agent.phase.duration_ms")
			}
			require.Equal(t, 1, completed)
		})
	}
}

func TestRegisterAgentEnvironmentVariables(t *testing.T) {
	t.Parallel()

	envStub := &stubEnvServer{}
	client := newEnvTestClient(t, envStub)

	provider := &AgentServiceTargetProvider{
		azdClient: client,
		env:       &azdext.Environment{Name: "test-env"},
	}

	azdEnv := map[string]string{
		"FOUNDRY_PROJECT_ENDPOINT": "https://proj.azure.com",
	}
	protocols := []agent_yaml.ProtocolVersionRecord{
		{Protocol: "responses", Version: "1.0.0"},
		{Protocol: "invocations", Version: "1.0.0"},
		{Protocol: "voice_conversation_engine", Version: "1.0.0"},
	}
	agentVersion := &agent_api.AgentVersionObject{
		Name:    "my-agent",
		Version: "1.0.0",
	}

	err := provider.registerAgentEnvironmentVariables(
		t.Context(), azdEnv,
		&azdext.ServiceConfig{Name: "my-svc"},
		agentVersion,
		protocols,
		"",
		"",
		false,
		ActivityProfile{},
		nil,
	)
	require.NoError(t, err)

	// Verify per-protocol env vars
	require.Contains(t, envStub.values, "AGENT_MY_SVC_NAME")
	require.Equal(t, "my-agent", envStub.values["AGENT_MY_SVC_NAME"])
	require.Contains(t, envStub.values, "AGENT_MY_SVC_VERSION")
	require.Equal(t, "1.0.0", envStub.values["AGENT_MY_SVC_VERSION"])

	// Per-protocol endpoints
	require.Contains(t, envStub.values, "AGENT_MY_SVC_RESPONSES_ENDPOINT")
	require.Equal(
		t,
		"https://proj.azure.com/agents/my-agent/endpoint/protocols/openai/responses?api-version=v1",
		envStub.values["AGENT_MY_SVC_RESPONSES_ENDPOINT"],
	)
	require.Contains(t, envStub.values, "AGENT_MY_SVC_INVOCATIONS_ENDPOINT")
	require.Equal(
		t,
		"https://proj.azure.com/agents/my-agent/endpoint/protocols/invocations?api-version=v1",
		envStub.values["AGENT_MY_SVC_INVOCATIONS_ENDPOINT"],
	)
	require.Equal(
		t,
		"wss://proj.azure.com/agents/my-agent/endpoint/protocols/voice_conversation_engine?api-version=v1",
		envStub.values["AGENT_MY_SVC_VOICE_CONVERSATION_ENGINE_ENDPOINT"],
	)

	// Base agent endpoint for session management
	require.Contains(t, envStub.values, "AGENT_MY_SVC_ENDPOINT")
	require.Equal(t, "https://proj.azure.com/agents/my-agent/versions/1.0.0", envStub.values["AGENT_MY_SVC_ENDPOINT"])
	require.Equal(t, "https://proj.azure.com", envStub.values["AGENT_MY_SVC_PROJECT_ENDPOINT"])
	require.Equal(t, "AGENT_MY_SVC_VERSION", envStub.writes[0].Key)
	require.Empty(t, envStub.writes[0].Value)
	require.Equal(t, "AGENT_MY_SVC_PROTOCOL_ENDPOINTS_VERSION", envStub.writes[1].Key)
	require.Empty(t, envStub.writes[1].Value)
	require.Equal(t, "AGENT_MY_SVC_PROMPT_ENDPOINT_VERSION", envStub.writes[2].Key)
	require.Empty(t, envStub.writes[2].Value)
	require.Empty(t, envStub.values["AGENT_MY_SVC_VOICE_TARGET_NAME"])
	require.Empty(t, envStub.values["AGENT_MY_SVC_VOICE_TARGET_VERSION"])
	require.Equal(t, "AGENT_MY_SVC_VERSION", envStub.writes[len(envStub.writes)-2].Key)
	require.Equal(t, "1.0.0", envStub.writes[len(envStub.writes)-2].Value)
	require.Equal(
		t,
		"AGENT_MY_SVC_PROTOCOL_ENDPOINTS_VERSION",
		envStub.writes[len(envStub.writes)-1].Key,
	)
	require.Equal(t, "1", envStub.writes[len(envStub.writes)-1].Value)
}

func TestRegisterVoiceAgentEnvironmentVariablesClearsProtocolSnapshot(t *testing.T) {
	t.Parallel()

	envStub := &stubEnvServer{values: map[string]string{
		"AGENT_MY_SVC_PROTOCOL_ENDPOINTS_VERSION": "1",
		"AGENT_MY_SVC_PROMPT_ENDPOINT_VERSION":    promptEndpointSnapshotVersion,
		"AGENT_MY_SVC_ENDPOINT":                   "https://old.example/agent",
		"AGENT_MY_SVC_RESPONSES_ENDPOINT":         "https://old.example/responses",
		"AGENT_MY_SVC_INVOCATIONS_ENDPOINT":       "https://old.example/invocations",
		"AGENT_MY_SVC_A2A_ENDPOINT":               "https://old.example/a2a",
		"AGENT_MY_SVC_INVOCATIONS_WS_ENDPOINT":    "wss://old.example/invocations_ws",
	}}
	client := newEnvTestClient(t, envStub)
	provider := &AgentServiceTargetProvider{
		azdClient: client,
		env:       &azdext.Environment{Name: "test-env"},
	}
	agentObject := &agent_api.AgentObject{Name: "voice-agent"}
	agentObject.Versions.Latest.Version = "2.0.0"
	baseEndpoint := buildVoiceWSProtocolURL("https://proj.azure.com", agentObject.Name)

	err := provider.registerVoiceAgentEnvironmentVariables(
		t.Context(),
		&azdext.ServiceConfig{Name: "my-svc"},
		"https://proj.azure.com/",
		baseEndpoint,
		agentObject,
		nil,
	)
	require.NoError(t, err)

	require.Equal(t, "1", envStub.values["AGENT_MY_SVC_PROTOCOL_ENDPOINTS_VERSION"])
	require.Equal(t, "voice-agent", envStub.values["AGENT_MY_SVC_NAME"])
	require.Equal(t, "2.0.0", envStub.values["AGENT_MY_SVC_VERSION"])
	require.Equal(t, "https://proj.azure.com", envStub.values["AGENT_MY_SVC_PROJECT_ENDPOINT"])
	require.Equal(t, baseEndpoint, envStub.values["AGENT_MY_SVC_ENDPOINT"])
	for _, dp := range displayableProtocols {
		key := fmt.Sprintf("AGENT_MY_SVC_%s_ENDPOINT", dp.EnvSuffix)
		require.Empty(t, envStub.values[key], "stale protocol endpoint %s", key)
	}

	require.Equal(t, "AGENT_MY_SVC_PROTOCOL_ENDPOINTS_VERSION", envStub.writes[0].Key)
	require.Empty(t, envStub.writes[0].Value)
	require.Equal(t, "AGENT_MY_SVC_PROMPT_ENDPOINT_VERSION", envStub.writes[1].Key)
	require.Empty(t, envStub.writes[1].Value)
	require.Equal(t, "AGENT_MY_SVC_VERSION", envStub.writes[2].Key)
	require.Empty(t, envStub.writes[2].Value)
	for i, dp := range displayableProtocols {
		require.Equal(
			t,
			fmt.Sprintf("AGENT_MY_SVC_%s_ENDPOINT", dp.EnvSuffix),
			envStub.writes[i+3].Key,
		)
		require.Empty(t, envStub.writes[i+3].Value)
	}
	baseClearIndex := len(displayableProtocols) + 3
	require.Equal(t, "AGENT_MY_SVC_ENDPOINT", envStub.writes[baseClearIndex].Key)
	require.Empty(t, envStub.writes[baseClearIndex].Value)
	require.Equal(
		t,
		"AGENT_MY_SVC_PROTOCOL_ENDPOINTS_VERSION",
		envStub.writes[len(envStub.writes)-1].Key,
	)
	require.Equal(t, "1", envStub.writes[len(envStub.writes)-1].Value)
}

func TestRegisterAgentEnvironmentVariables_TrailingSlash(t *testing.T) {
	t.Parallel()

	envStub := &stubEnvServer{}
	client := newEnvTestClient(t, envStub)

	provider := &AgentServiceTargetProvider{
		azdClient: client,
		env:       &azdext.Environment{Name: "test-env"},
	}

	azdEnv := map[string]string{
		"FOUNDRY_PROJECT_ENDPOINT": "https://proj.azure.com/",
	}
	protocols := []agent_yaml.ProtocolVersionRecord{
		{Protocol: "responses", Version: "1.0.0"},
		{Protocol: "a2a", Version: "1.0.0"},
	}
	agentVersion := &agent_api.AgentVersionObject{
		Name:    "my-agent",
		Version: "2.0.0",
	}

	err := provider.registerAgentEnvironmentVariables(
		t.Context(), azdEnv,
		&azdext.ServiceConfig{Name: "my-svc"},
		agentVersion,
		protocols,
		"",
		"",
		false,
		ActivityProfile{},
		nil,
	)
	require.NoError(t, err)

	// Trailing slash must not produce double slashes.
	require.Equal(t, "https://proj.azure.com/agents/my-agent/versions/2.0.0", envStub.values["AGENT_MY_SVC_ENDPOINT"])
	require.Equal(
		t,
		"https://proj.azure.com/agents/my-agent/endpoint/protocols/openai/responses?api-version=v1",
		envStub.values["AGENT_MY_SVC_RESPONSES_ENDPOINT"],
	)
	require.Equal(
		t,
		"https://proj.azure.com/agents/my-agent/endpoint/protocols/a2a?api-version=v1",
		envStub.values["AGENT_MY_SVC_A2A_ENDPOINT"],
	)
}

func TestRegisterAgentEnvironmentVariables_ClearsRemovedProtocols(t *testing.T) {
	t.Parallel()

	envStub := &stubEnvServer{}
	provider := &AgentServiceTargetProvider{
		azdClient: newEnvTestClient(t, envStub),
		env:       &azdext.Environment{Name: "test-env"},
	}
	serviceConfig := &azdext.ServiceConfig{Name: "my-svc"}
	azdEnv := map[string]string{
		"FOUNDRY_PROJECT_ENDPOINT": "https://proj.azure.com",
	}
	agentVersion := &agent_api.AgentVersionObject{
		Name:    "my-agent",
		Version: "1.0.0",
	}

	err := provider.registerAgentEnvironmentVariables(
		t.Context(),
		azdEnv,
		serviceConfig,
		agentVersion,
		[]agent_yaml.ProtocolVersionRecord{
			{Protocol: "responses", Version: "1.0.0"},
			{Protocol: "invocations", Version: "1.0.0"},
		},
		"",
		"",
		false,
		ActivityProfile{},
		nil,
	)
	require.NoError(t, err)

	err = provider.registerAgentEnvironmentVariables(
		t.Context(),
		azdEnv,
		serviceConfig,
		agentVersion,
		[]agent_yaml.ProtocolVersionRecord{
			{Protocol: "a2a", Version: "1.0.0"},
		},
		"",
		"",
		false,
		ActivityProfile{},
		nil,
	)
	require.NoError(t, err)

	require.Empty(t, envStub.values["AGENT_MY_SVC_RESPONSES_ENDPOINT"])
	require.Empty(t, envStub.values["AGENT_MY_SVC_INVOCATIONS_ENDPOINT"])
	require.Empty(t, envStub.values["AGENT_MY_SVC_INVOCATIONS_WS_ENDPOINT"])
	require.Equal(
		t,
		"https://proj.azure.com/agents/my-agent/endpoint/protocols/a2a?api-version=v1",
		envStub.values["AGENT_MY_SVC_A2A_ENDPOINT"],
	)
}

func TestRegisterAgentEnvironmentVariables_PersistsActivityBotName(t *testing.T) {
	t.Parallel()

	envStub := &stubEnvServer{}
	provider := &AgentServiceTargetProvider{
		azdClient: newEnvTestClient(t, envStub),
		env:       &azdext.Environment{Name: "test-env"},
	}

	err := provider.registerAgentEnvironmentVariables(
		t.Context(),
		map[string]string{"FOUNDRY_PROJECT_ENDPOINT": "https://proj.azure.com"},
		&azdext.ServiceConfig{Name: "my-svc"},
		&agent_api.AgentVersionObject{Name: "my-agent", Version: "1.0.0"},
		nil,
		"published-bot",
		"bot-rg",
		true,
		ActivityProfile{},
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, "published-bot", envStub.values[envkey.AgentBotName("my-svc")])
	require.Equal(t, "bot-rg", envStub.values[envkey.AgentBotResourceGroup("my-svc")])
	require.Equal(t, "true", envStub.values[envkey.AgentBotOwned("my-svc")])
}

func TestRegisterAgentEnvironmentVariables_PersistsInstanceIdentity(t *testing.T) {
	t.Parallel()

	envStub := &stubEnvServer{}
	provider := &AgentServiceTargetProvider{
		azdClient: newEnvTestClient(t, envStub),
		env:       &azdext.Environment{Name: "test-env"},
	}

	err := provider.registerAgentEnvironmentVariables(
		t.Context(),
		map[string]string{"FOUNDRY_PROJECT_ENDPOINT": "https://proj.azure.com"},
		&azdext.ServiceConfig{Name: "my-svc"},
		&agent_api.AgentVersionObject{
			Name:    "my-agent",
			Version: "1.0.0",
			InstanceIdentity: &agent_api.AgentIdentityInfo{
				ClientID:    "client-id-123",
				PrincipalID: "principal-id-456",
			},
		},
		nil,
		"",
		"",
		false,
		ActivityProfile{},
		nil,
	)
	require.NoError(t, err)
	require.Equal(
		t,
		"client-id-123",
		envStub.values[envkey.AgentInstanceIdentityClientID("my-svc")],
	)
	require.Equal(
		t,
		"principal-id-456",
		envStub.values[envkey.AgentInstanceIdentityPrincipalID("my-svc")],
	)
}

type fakeActivityBotFinder struct {
	ref *botservice.BotReference
	err error
}

func (f fakeActivityBotFinder) FindByMsaAppID(
	_ context.Context,
	_ string,
) (*botservice.BotReference, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.ref, nil
}

func TestResolveActivityBotName_PrefersIdentityBoundBot(t *testing.T) {
	t.Parallel()

	p := &AgentServiceTargetProvider{}
	name, rg, err := p.resolveActivityBotName(
		t.Context(),
		fakeActivityBotFinder{ref: &botservice.BotReference{Name: "identity-bot", ResourceGroup: "identity-rg"}},
		"my-svc",
		"agent-a",
		"client-id-1",
		"fallback-rg",
		map[string]string{envkey.AgentBotName("my-svc"): "env-bot"},
	)

	require.NoError(t, err)
	require.Equal(t, "identity-bot", name)
	require.Equal(t, "identity-rg", rg)
}

func TestResolveActivityBotName_FallsBackToEnvValue(t *testing.T) {
	t.Parallel()

	p := &AgentServiceTargetProvider{}
	name, rg, err := p.resolveActivityBotName(
		t.Context(),
		fakeActivityBotFinder{},
		"my-svc",
		"agent-a",
		"client-id-1",
		"fallback-rg",
		map[string]string{envkey.AgentBotName("my-svc"): "env-bot"},
	)

	require.NoError(t, err)
	require.Equal(t, "env-bot", name)
	require.Equal(t, "", rg)
}

func TestResolveActivityBotName_FallsBackToDefaultName(t *testing.T) {
	t.Parallel()

	p := &AgentServiceTargetProvider{}
	name, rg, err := p.resolveActivityBotName(
		t.Context(),
		fakeActivityBotFinder{},
		"my-svc",
		"agent-a",
		"client-id-1",
		"fallback-rg",
		map[string]string{"AZURE_SUBSCRIPTION_ID": "sub-1"},
	)

	require.NoError(t, err)
	require.True(t, strings.HasPrefix(name, "agent-a-bot-"), name)
	require.Equal(t, "", rg)
}

func TestResolveActivityBotName_FallsBackWhenIdentityLookupFails(t *testing.T) {
	t.Parallel()

	p := &AgentServiceTargetProvider{}
	name, rg, err := p.resolveActivityBotName(
		t.Context(),
		fakeActivityBotFinder{err: errors.New("list not authorized")},
		"my-svc",
		"agent-a",
		"client-id-1",
		"fallback-rg",
		map[string]string{envkey.AgentBotName("my-svc"): "env-bot"},
	)

	require.NoError(t, err)
	require.Equal(t, "env-bot", name)
	require.Equal(t, "", rg)
}

func TestEnsureActivityBotRetriesWithBoundBotSettings(t *testing.T) {
	const boundID = "/subscriptions/sub/resourceGroups/bound-rg/providers/Microsoft.BotService/botServices/bound"
	var retry struct {
		SKU        struct{ Name string }
		Properties struct{ DisplayName string }
	}
	opts := &arm.ClientOptions{}
	opts.Transport = &http.Client{Transport: hostedResourceErrorTransport(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, "{}"
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/botServices/initial"):
			body = `{"sku":{"name":"F0"},"properties":{"displayName":"Original"}}`
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/botServices/initial"):
			status = http.StatusConflict
			body = `{"error":{"code":"Conflict","message":"MsaAppId is already in use"}}`
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/botServices"):
			body = `{"value":[{"id":"` + boundID + `","name":"bound","properties":{"msaAppId":"app-id"}}]}`
		case r.Method == http.MethodGet && r.URL.Path == boundID:
			body = `{"sku":{"name":"S1"},"properties":{"displayName":"Custom name"}}`
		case r.Method == http.MethodPut && r.URL.Path == boundID:
			require.NoError(t, json.NewDecoder(r.Body).Decode(&retry))
		case r.Method == http.MethodPut && r.URL.Path == boundID+"/channels/MsTeamsChannel":
			// Enabling Teams completes the deployment.
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})}
	client, err := botservice.NewClient("sub", hostedResourceErrorCredential{}, opts)
	require.NoError(t, err)
	cfg := botservice.BotConfig{
		ResourceGroup:     "initial-rg",
		BotName:           "initial",
		MsaAppID:          "app-id",
		TenantID:          "tenant",
		MessagingEndpoint: "https://example.com/messages",
		DisplayName:       "Agent",
	}

	owned, err := ensureActivityBot(t.Context(), client, &cfg)
	require.NoError(t, err)
	require.False(t, owned)
	require.Equal(t, "bound", cfg.BotName)
	require.Equal(t, "bound-rg", cfg.ResourceGroup)
	require.Equal(t, "S1", retry.SKU.Name)
	require.Equal(t, "Custom name", retry.Properties.DisplayName)
}

func TestActivityBotOwnership(t *testing.T) {
	t.Parallel()

	t.Run("marks a newly created bot as azd-owned", func(t *testing.T) {
		t.Parallel()

		owned, tags := activityBotOwnership(false, nil)

		require.True(t, owned)
		require.Equal(t, botservice.OwnershipTagValue, *tags[botservice.OwnershipTag])
	})

	t.Run("preserves tags on an adopted bot", func(t *testing.T) {
		t.Parallel()

		existingTags := map[string]*string{"external": new("value")}
		owned, tags := activityBotOwnership(true, existingTags)

		require.False(t, owned)
		require.Equal(t, "value", *tags["external"])
		require.NotContains(t, tags, botservice.OwnershipTag)
	})

	t.Run("preserves azd ownership across redeploys", func(t *testing.T) {
		t.Parallel()

		existingTags := map[string]*string{botservice.OwnershipTag: new(botservice.OwnershipTagValue)}
		owned, tags := activityBotOwnership(true, existingTags)

		require.True(t, owned)
		require.Equal(t, botservice.OwnershipTagValue, *tags[botservice.OwnershipTag])
	})
}

func TestRegisterAgentEnvironmentVariables_EmptyName(t *testing.T) {
	t.Parallel()

	envStub := &stubEnvServer{}
	client := newEnvTestClient(t, envStub)

	provider := &AgentServiceTargetProvider{
		azdClient: client,
		env:       &azdext.Environment{Name: "test-env"},
	}

	err := provider.registerAgentEnvironmentVariables(
		t.Context(),
		map[string]string{"FOUNDRY_PROJECT_ENDPOINT": "https://proj.azure.com"},
		&azdext.ServiceConfig{Name: "my-svc"},
		&agent_api.AgentVersionObject{Name: "", Version: "1.0.0"},
		nil,
		"",
		"",
		false,
		ActivityProfile{},
		nil,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "agent name is empty")
}

func TestRegisterAgentEnvironmentVariables_EmptyVersion(t *testing.T) {
	t.Parallel()

	envStub := &stubEnvServer{}
	client := newEnvTestClient(t, envStub)

	provider := &AgentServiceTargetProvider{
		azdClient: client,
		env:       &azdext.Environment{Name: "test-env"},
	}

	err := provider.registerAgentEnvironmentVariables(
		t.Context(),
		map[string]string{"FOUNDRY_PROJECT_ENDPOINT": "https://proj.azure.com"},
		&azdext.ServiceConfig{Name: "my-svc"},
		&agent_api.AgentVersionObject{Name: "my-agent", Version: ""},
		nil,
		"",
		"",
		false,
		ActivityProfile{},
		nil,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "agent version is empty")
}

func TestRegisterAgentEnvironmentVariables_PersistsDigitalWorkerBlueprintClientID(t *testing.T) {
	t.Parallel()

	envStub := &stubEnvServer{}
	provider := &AgentServiceTargetProvider{
		azdClient: newEnvTestClient(t, envStub),
		env:       &azdext.Environment{Name: "test-env"},
	}
	publish := &ActivityPublishConfig{PublishScope: "tenant"}

	err := provider.registerAgentEnvironmentVariables(
		t.Context(),
		map[string]string{"FOUNDRY_PROJECT_ENDPOINT": "https://proj.azure.com"},
		&azdext.ServiceConfig{Name: "my-svc"},
		&agent_api.AgentVersionObject{
			Name:    "my-agent",
			Version: "1.0.0",
			Blueprint: &agent_api.BlueprintInfo{
				ClientID: "blueprint-client-id",
			},
		},
		nil,
		"",
		"",
		false,
		ActivityProfile{IsActivity: true, UseCase: ActivityUseCaseDigitalWorker},
		&ActivitySettings{DigitalWorkerType: agent_api.DigitalWorkerTypeM365, Publish: publish},
	)
	require.NoError(t, err)
	require.Equal(t, "blueprint-client-id", envStub.values[envkey.AgentBlueprintClientID("my-svc")])
	require.Empty(t, envStub.values[envkey.AgentBotName("my-svc")])
	require.Empty(t, envStub.values[envkey.AgentBotResourceGroup("my-svc")])
	require.Empty(t, envStub.values[envkey.AgentBotOwned("my-svc")])
}

func TestDisplayableProtocolFor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		protocol        string
		wantNil         bool
		wantProtocol    agent_api.AgentProtocol
		wantEnvSuffix   string
		wantURLContains string
		wantURLScheme   string // "https" or "wss"
	}{
		{
			name:            "responses",
			protocol:        "responses",
			wantProtocol:    agent_api.AgentProtocolResponses,
			wantEnvSuffix:   "RESPONSES",
			wantURLContains: "/agents/my-agent/endpoint/protocols/openai/responses?api-version=v1",
			wantURLScheme:   "https",
		},
		{
			name:            "invocations",
			protocol:        "invocations",
			wantProtocol:    agent_api.AgentProtocolInvocations,
			wantEnvSuffix:   "INVOCATIONS",
			wantURLContains: "/agents/my-agent/endpoint/protocols/invocations",
			wantURLScheme:   "https",
		},
		{
			name:            "a2a",
			protocol:        "a2a",
			wantProtocol:    agent_api.AgentProtocolA2A,
			wantEnvSuffix:   "A2A",
			wantURLContains: "/agents/my-agent/endpoint/protocols/a2a?api-version=v1",
			wantURLScheme:   "https",
		},
		{
			name:            "invocations_ws",
			protocol:        "invocations_ws",
			wantProtocol:    agent_api.AgentProtocolInvocationsWS,
			wantEnvSuffix:   "INVOCATIONS_WS",
			wantURLContains: "/api/projects/proj/agents/my-agent/endpoint/protocols/invocations_ws",
			wantURLScheme:   "wss",
		},
		{name: "activity excluded", protocol: "activity", wantNil: true},
		{name: "legacy activity_protocol excluded", protocol: "activity_protocol", wantNil: true},
		{name: "unknown excluded", protocol: "unknown_proto", wantNil: true},
	}

	const projectEndpoint = "https://acct.services.ai.azure.com/api/projects/proj"
	const agentName = "my-agent"

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := displayableProtocolFor(tt.protocol)
			if tt.wantNil {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, tt.wantProtocol, got.Protocol)
			require.Equal(t, tt.wantEnvSuffix, got.EnvSuffix)

			// Build URL using the same logic as production code
			eps := agentInvocationEndpoints(projectEndpoint, agentName,
				[]agent_yaml.ProtocolVersionRecord{{Protocol: tt.protocol, Version: "1.0.0"}})
			require.Len(t, eps, 1)
			url := eps[0].URL
			require.True(t, strings.HasPrefix(url, tt.wantURLScheme+"://"),
				"url %q should use %s scheme", url, tt.wantURLScheme)
			require.Contains(t, url, tt.wantURLContains)
		})
	}
}

func TestAgentInvocationEndpoints(t *testing.T) {
	t.Parallel()

	const endpoint = "https://myproject.services.ai.azure.com/api/projects/proj"
	const agentName = "my-agent"
	baseURL := endpoint + "/agents/" + agentName + "/endpoint/protocols/"

	const wsURL = "wss://myproject.services.ai.azure.com" +
		"/api/projects/proj/agents/" + agentName +
		"/endpoint/protocols/invocations_ws?api-version=" + agent_api.AgentEndpointAPIVersion

	tests := []struct {
		name      string
		protocols []agent_yaml.ProtocolVersionRecord
		expected  []protocolEndpointInfo
	}{
		{
			name: "single responses protocol",
			protocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "responses", Version: "1.0.0"},
			},
			expected: []protocolEndpointInfo{
				{
					Protocol: "responses",
					URL:      baseURL + "openai/responses?api-version=v1",
				},
			},
		},
		{
			name: "single invocations protocol",
			protocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "invocations", Version: "1.0.0"},
			},
			expected: []protocolEndpointInfo{
				{
					Protocol: "invocations",
					URL:      baseURL + "invocations?api-version=v1",
				},
			},
		},
		{
			name: "single a2a protocol",
			protocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "a2a", Version: "1.0.0"},
			},
			expected: []protocolEndpointInfo{
				{
					Protocol: "a2a",
					URL:      baseURL + "a2a?api-version=v1",
				},
			},
		},
		{
			name: "single invocations_ws protocol uses path-based form",
			protocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "invocations_ws", Version: "1.0.0"},
			},
			expected: []protocolEndpointInfo{
				{
					Protocol: "invocations_ws",
					URL:      wsURL,
				},
			},
		},
		{
			name: "multiple protocols with activity_protocol excluded",
			protocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "responses", Version: "1.0.0"},
				{Protocol: "activity_protocol", Version: "1.0.0"},
				{Protocol: "invocations", Version: "1.0.0"},
				{Protocol: "invocations_ws", Version: "1.0.0"},
			},
			expected: []protocolEndpointInfo{
				{
					Protocol: "responses",
					URL:      baseURL + "openai/responses?api-version=v1",
				},
				{
					Protocol: "invocations",
					URL:      baseURL + "invocations?api-version=v1",
				},
				{
					Protocol: "invocations_ws",
					URL:      wsURL,
				},
			},
		},
		{
			name: "only activity_protocol yields empty",
			protocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "activity_protocol", Version: "1.0.0"},
			},
			expected: nil,
		},
		{
			name:      "nil protocols yields empty",
			protocols: nil,
			expected:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := agentInvocationEndpoints(endpoint, agentName, tt.protocols)
			require.Equal(t, tt.expected, got)
		})
	}
}

func TestBuildInvocationsWSProtocolURL_MalformedEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		projectEndpoint string
	}{
		{name: "empty", projectEndpoint: ""},
		{name: "missing scheme", projectEndpoint: "myproject.services.ai.azure.com/api/projects/proj"},
		{name: "leading whitespace only", projectEndpoint: "   "},
		{name: "control characters", projectEndpoint: "https://%zz/api/projects/proj"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Empty(t, buildInvocationsWSProtocolURL(tt.projectEndpoint, "my-agent"),
				"expected empty result for malformed projectEndpoint %q", tt.projectEndpoint)
		})
	}
}

func TestBuildInvocationsWSProtocolURL_TrimsWhitespace(t *testing.T) {
	t.Parallel()

	got := buildInvocationsWSProtocolURL(
		"  https://myproject.services.ai.azure.com/api/projects/proj  ",
		"my-agent",
	)
	require.NotEmpty(t, got)
	require.Contains(t, got, "wss://myproject.services.ai.azure.com")
	require.Contains(t, got, "/api/projects/proj/agents/my-agent/endpoint/protocols/invocations_ws")
	require.Contains(t, got, "api-version="+agent_api.AgentEndpointAPIVersion)
}

func TestBuildInvocationsWSProtocolURL_TrimsTrailingSlash(t *testing.T) {
	t.Parallel()

	got := buildInvocationsWSProtocolURL(
		"https://myproject.services.ai.azure.com/api/projects/proj/",
		"my-agent",
	)
	require.Equal(t,
		"wss://myproject.services.ai.azure.com/api/projects/proj/agents/my-agent/"+
			"endpoint/protocols/invocations_ws?api-version="+agent_api.AgentEndpointAPIVersion,
		got,
	)
}

func TestAgentInvocationEndpoints_SkipsInvocationsWSWithMalformedEndpoint(t *testing.T) {
	t.Parallel()

	const malformed = "not-a-url"
	const agentName = "my-agent"

	protocols := []agent_yaml.ProtocolVersionRecord{
		{Protocol: "responses", Version: "1.0.0"},
		{Protocol: "invocations_ws", Version: "1.0.0"},
	}

	got := agentInvocationEndpoints(malformed, agentName, protocols)
	require.Len(t, got, 1, "invocations_ws entry should be filtered when builder returns empty")
	require.Equal(t, "responses", got[0].Protocol)
}

func TestAgentInvocationEndpoints_ConversationEngine(t *testing.T) {
	got := agentInvocationEndpoints(
		"https://account.services.ai.azure.com/api/projects/project",
		"engine",
		[]agent_yaml.ProtocolVersionRecord{{Protocol: "voice_conversation_engine", Version: "1.0.0"}},
	)
	require.Equal(t, []protocolEndpointInfo{{
		Protocol: "voice_conversation_engine",
		URL: "wss://account.services.ai.azure.com/api/projects/project/agents/engine/endpoint/protocols/" +
			"voice_conversation_engine?api-version=v1",
	}}, got)
}

func TestDeployArtifacts_HostedAgent_ProtocolEndpoints(t *testing.T) {
	t.Parallel()

	p := &AgentServiceTargetProvider{}
	const ep = "https://myproject.services.ai.azure.com"

	protocols := []agent_yaml.ProtocolVersionRecord{
		{Protocol: "responses", Version: "1.0.0"},
		{Protocol: "invocations", Version: "1.0.0"},
	}

	artifacts := p.deployArtifacts(
		"test-agent", "1.0.0",
		"", // no project resource ID — skip playground
		ep,
		ActivityProfile{},
		protocols,
	)

	// Should have 2 endpoint artifacts (one per displayable protocol)
	require.Len(t, artifacts, 2)

	wantResponses := ep +
		"/agents/test-agent/endpoint/protocols/openai/responses?api-version=v1"
	require.Equal(t, wantResponses, artifacts[0].Location)
	require.Equal(t, "Agent endpoint (responses)", artifacts[0].Metadata["label"])
	require.Empty(t, artifacts[0].Metadata["note"],
		"note should only appear on the last endpoint")

	wantInvocations := ep +
		"/agents/test-agent/endpoint/protocols/invocations" +
		"?api-version=v1"
	require.Equal(t, wantInvocations, artifacts[1].Location)
	require.Equal(t, "Agent endpoint (invocations)", artifacts[1].Metadata["label"])
	require.Contains(t, artifacts[1].Metadata["note"], "invoking the agent")
}

func TestDeployArtifacts_ResponsesProtocol(t *testing.T) {
	t.Parallel()

	p := &AgentServiceTargetProvider{}
	const ep = "https://myproject.services.ai.azure.com"

	protocols := []agent_yaml.ProtocolVersionRecord{
		{Protocol: "responses", Version: "1.0.0"},
	}

	artifacts := p.deployArtifacts(
		"prompt-agent", "2.0.0",
		"", // no project resource ID — skip playground
		ep,
		ActivityProfile{},
		protocols,
	)

	require.Len(t, artifacts, 1)
	wantURL := ep +
		"/agents/prompt-agent/endpoint/protocols/openai/responses?api-version=v1"
	require.Equal(t, wantURL, artifacts[0].Location)
	require.Equal(t, "Agent endpoint (responses)", artifacts[0].Metadata["label"])
	require.Contains(t, artifacts[0].Metadata["note"], "invoking the agent")
}

func TestDeployArtifacts_EmptyProtocols_NoEndpoints(t *testing.T) {
	t.Parallel()

	p := &AgentServiceTargetProvider{}

	// When protocols is empty, no endpoint artifacts are produced.
	artifacts := p.deployArtifacts(
		"agent", "1.0.0",
		"", "https://ep.azure.com",
		ActivityProfile{},
		nil,
	)
	require.Empty(t, artifacts)
}

func TestDeployArtifacts_ActivityAgent_SkipsPlaygroundPortalLink(t *testing.T) {
	t.Parallel()

	p := &AgentServiceTargetProvider{}
	const ep = "https://myproject.services.ai.azure.com"

	protocols := []agent_yaml.ProtocolVersionRecord{
		{Protocol: "responses", Version: "1.0.0"},
	}

	artifacts := p.deployArtifacts(
		"activity-agent", "1.0.0",
		"/subscriptions/123/resourceGroups/rg/providers/Microsoft.CognitiveServices/accounts/acct/projects/proj",
		ep,
		ActivityProfile{IsActivity: true, UseCase: ActivityUseCaseSimple},
		protocols,
	)

	require.Len(t, artifacts, 1)
	require.Equal(t, "Agent endpoint (responses)", artifacts[0].Metadata["label"])
	require.NotContains(t, artifacts[0].Location, "/build/agents/")
}

// TestPackage_NoEarlyFailureWithoutACR is a regression test ensuring that
// Package for a hosted agent does not fail early when
// AZURE_CONTAINER_REGISTRY_ENDPOINT is unset. The ACR endpoint is resolved
// later by the azd core container service, not by the extension.
func TestPackage_NoEarlyFailureWithoutACR(t *testing.T) {
	t.Parallel()

	client := newContainerTestClient(t, &stubContainerServer{})
	svc := hostedTestService(t, "test-svc", "")

	provider := &AgentServiceTargetProvider{
		azdClient:           client,
		agentDefinitionPath: "direct-definition",
		projectPath:         t.TempDir(),
		env:                 &azdext.Environment{Name: "test-env"},
	}

	result, err := provider.Package(
		t.Context(),
		svc,
		&azdext.ServiceContext{},
		func(string) {},
	)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotEmpty(t, result.Artifacts, "expected container artifacts from Package")
}

func TestAgentPlaygroundURL_Valid(t *testing.T) {
	t.Parallel()

	// A valid ARM resource ID for a Foundry project
	projectResourceID := "/subscriptions/00000000-0000-0000-0000-000000000001/" +
		"resourceGroups/my-rg/providers/Microsoft.CognitiveServices/" +
		"accounts/my-account/projects/my-project"

	url, err := AgentPlaygroundURL(projectResourceID, "test-agent", "3")
	require.NoError(t, err)
	require.NotEmpty(t, url)
	require.Contains(t, url, "ai.azure.com/nextgen/r/")
	require.Contains(t, url, "my-rg")
	require.Contains(t, url, "my-account")
	require.Contains(t, url, "my-project")
	require.Contains(t, url, "test-agent")
	require.Contains(t, url, "version=3")
}

func TestAgentPlaygroundURL_InvalidResourceID(t *testing.T) {
	t.Parallel()

	_, err := AgentPlaygroundURL("not-a-valid-resource-id", "agent", "1")
	require.Error(t, err)
}

func TestAgentPlaygroundURL_EmptyInput(t *testing.T) {
	t.Parallel()

	// An empty string should fail ARM parsing
	_, err := AgentPlaygroundURL("", "agent", "1")
	require.Error(t, err)
}

func TestAgentPlaygroundURL_AccountLevelID(t *testing.T) {
	t.Parallel()

	// An account-level resource ID (no /projects/ child) should be rejected
	// because it would produce a malformed playground URL.
	resourceID := "/subscriptions/00000000-0000-0000-0000-000000000001/" +
		"resourceGroups/my-rg/providers/Microsoft.CognitiveServices/accounts/my-account"

	_, err := AgentPlaygroundURL(resourceID, "agent", "1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing parent account")
}

func hostedTestService(t *testing.T, name, image string) *azdext.ServiceConfig {
	t.Helper()
	props, err := AgentDefinitionToServiceProperties(agent_yaml.ContainerAgent{
		Kind: agent_yaml.AgentKindHosted,
		Name: "test-agent",
		Protocols: []agent_yaml.ProtocolVersionRecord{
			{Protocol: "invocations", Version: "1.0.0"},
		},
	}, nil)
	require.NoError(t, err)
	return &azdext.ServiceConfig{
		Name:                 name,
		Host:                 foundryAgentHost,
		Image:                image,
		AdditionalProperties: props,
	}
}

func TestLoadContainerAgentDefinitionIgnoresMalformedUnreferencedYAML(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agent.yaml"),
		[]byte("kind: hosted\nname: [\n"),
		0o600,
	))
	provider := &AgentServiceTargetProvider{
		projectPath:   dir,
		serviceConfig: hostedTestService(t, "test-svc", ""),
	}
	got, hosted, err := provider.loadContainerAgentDefinition()
	require.NoError(t, err)
	require.True(t, hosted)
	require.Equal(t, "test-agent", got.Name)
}

func TestPrepareDeployIncludesServiceEnvironment(t *testing.T) {
	t.Parallel()

	agentDef := sampleContainerAgent()
	agentDef.RegistryConnectionID = "private-registry"
	*agentDef.EnvironmentVariables = append(
		*agentDef.EnvironmentVariables,
		agent_yaml.EnvironmentVariable{
			Name:  "LEGACY_ONLY",
			Value: "${GLOBAL_VALUE}",
		},
		agent_yaml.EnvironmentVariable{
			Name:  "SHARED",
			Value: "${SHARED}",
		},
	)
	serviceConfig := &azdext.ServiceConfig{
		Name: "basic-agent",
		Environment: map[string]string{
			"SERVICE_ONLY": "literal ${NOT_A_TEMPLATE}",
			"SHARED":       "service",
		},
	}

	prep, err := (&AgentServiceTargetProvider{}).prepareDeploy(
		serviceConfig,
		agentDef,
		map[string]string{
			"FOUNDRY_PROJECT_ENDPOINT": "https://project.example",
			"GLOBAL_VALUE":             "legacy",
			"SHARED":                   "global",
		},
		[]agent_yaml.AgentBuildOption{
			agent_yaml.WithImageURL("registry.example/agent:latest"),
		},
	)
	require.NoError(t, err)
	require.Equal(
		t,
		"literal ${NOT_A_TEMPLATE}",
		prep.resolvedEnvVars["SERVICE_ONLY"],
	)
	require.Equal(t, "service", prep.resolvedEnvVars["SHARED"])
	require.Equal(t, "legacy", prep.resolvedEnvVars["LEGACY_ONLY"])
	hostedDefinition, ok := prep.request.Definition.(agent_api.HostedAgentDefinition)
	require.True(t, ok)
	require.NotNil(t, hostedDefinition.ContainerConfiguration)
	require.Equal(t, "private-registry", hostedDefinition.ContainerConfiguration.RegistryConnectionID)
}

func TestLoadContainerAgentDefinitionIgnoresUnreferencedPath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	agentPath := filepath.Join(dir, "agent.yaml")
	require.NoError(t, os.WriteFile(
		agentPath,
		[]byte("kind: hosted\nname: override-agent\nprotocols:\n  - protocol: responses\n    version: \"1.0.0\"\n"),
		0o600,
	))

	props, err := AgentDefinitionToServiceProperties(sampleContainerAgent(), nil)
	require.NoError(t, err)
	provider := &AgentServiceTargetProvider{
		agentDefinitionPath: agentPath,
		serviceConfig: &azdext.ServiceConfig{
			Name:                 "basic-agent",
			Host:                 "azure.ai.agent",
			AdditionalProperties: props,
		},
	}

	got, isHosted, err := provider.loadContainerAgentDefinition()
	require.NoError(t, err)
	require.True(t, isHosted)
	require.Equal(t, "basic-agent", got.Name)
}

func TestLoadContainerAgentDefinition_FileRef(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agent.yaml"),
		[]byte(
			"kind: hosted\n"+
				"name: referenced-agent\n"+
				"protocols:\n"+
				"  - protocol: responses\n"+
				"    version: \"1.0.0\"\n",
		),
		0o600,
	))
	props, err := structpb.NewStruct(map[string]any{
		"$ref": "./agent.yaml",
	})
	require.NoError(t, err)
	provider := &AgentServiceTargetProvider{
		projectPath: dir,
		serviceConfig: &azdext.ServiceConfig{
			Name:                 "referenced-agent",
			Host:                 "azure.ai.agent",
			AdditionalProperties: props,
		},
	}

	got, isHosted, err := provider.loadContainerAgentDefinition()

	require.NoError(t, err)
	require.True(t, isHosted)
	require.Equal(t, "referenced-agent", got.Name)
}

func TestPackageBuildsContainerAgent(t *testing.T) {
	t.Parallel()

	svc := hostedTestService(t, "referenced-agent", "")
	containerStub := &stubContainerServer{}
	client := newContainerTestClient(t, containerStub)
	provider := &AgentServiceTargetProvider{
		azdClient:           client,
		agentDefinitionPath: "direct-definition",
		projectPath:         t.TempDir(),
		env:                 &azdext.Environment{Name: "test-env"},
		serviceConfig:       svc,
	}

	_, err := provider.Package(
		t.Context(),
		svc,
		&azdext.ServiceContext{},
		func(string) {},
	)

	require.NoError(t, err)
	require.Equal(t, int32(1), containerStub.buildCalls.Load())
	require.Equal(t, int32(1), containerStub.packageCalls.Load())
}

func TestPrepareDeployAppliesDefaultResources(t *testing.T) {
	t.Parallel()

	agentDef := sampleContainerAgent()
	agentDef.Resources = nil
	props, err := AgentDefinitionToServiceProperties(
		agentDef,
		&ServiceTargetAgentConfig{},
	)
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{
		Name:                 "basic-agent",
		AdditionalProperties: props,
	}

	provider := &AgentServiceTargetProvider{}

	prep, err := provider.prepareDeploy(
		svc,
		agentDef,
		map[string]string{
			"FOUNDRY_PROJECT_ENDPOINT": "https://example",
		},
		[]agent_yaml.AgentBuildOption{
			agent_yaml.WithImageURL("registry.example/agent:v1"),
		},
	)

	require.NoError(t, err)
	definition, ok := prep.request.Definition.(agent_api.HostedAgentDefinition)
	require.True(t, ok)
	require.Equal(t, DefaultCpu, definition.CPU)
	require.Equal(t, DefaultMemory, definition.Memory)
}

func TestPrepareDeploySetsDigitalWorkerType(t *testing.T) {
	t.Parallel()

	agentDef := sampleContainerAgent()
	agentDef.Protocols = []agent_yaml.ProtocolVersionRecord{{Protocol: "activity", Version: "2.0.0"}}
	agentDef.AgentEndpoint = &agent_yaml.AgentEndpoint{
		Protocols: []string{"activity"},
		AuthorizationSchemes: []agent_yaml.AuthorizationScheme{
			{Type: string(agent_api.AgentEndpointAuthSchemeBotServiceRbac)},
		},
	}
	props, err := AgentDefinitionToServiceProperties(agentDef, &ServiceTargetAgentConfig{
		Activity: &ActivitySettings{DigitalWorkerType: agent_api.DigitalWorkerTypeM365},
	})
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{
		Name:                 "digital-worker",
		AdditionalProperties: props,
	}

	prep, err := (&AgentServiceTargetProvider{}).prepareDeploy(
		svc,
		agentDef,
		map[string]string{"FOUNDRY_PROJECT_ENDPOINT": "https://example"},
		[]agent_yaml.AgentBuildOption{
			agent_yaml.WithImageURL("registry.example/worker:v1"),
		},
	)

	require.NoError(t, err)
	require.Equal(t, agent_api.DigitalWorkerTypeM365, prep.request.DigitalWorkerType)
	require.NotNil(t, prep.request.AgentEndpoint)
	require.Equal(
		t,
		[]agent_api.AgentEndpointProtocol{agent_api.AgentEndpointProtocolActivity},
		prep.request.AgentEndpoint.Protocols,
	)
	require.Len(t, prep.request.AgentEndpoint.AuthorizationSchemes, 1)
	require.Equal(t, agent_api.AgentEndpointAuthSchemeBotServiceRbac, prep.request.AgentEndpoint.AuthorizationSchemes[0].Type)
}

func TestPrepareDeployLeavesOmittedDigitalWorkerEndpointNil(t *testing.T) {
	t.Parallel()

	agentDef := sampleContainerAgent()
	agentDef.Protocols = []agent_yaml.ProtocolVersionRecord{{Protocol: "activity", Version: "2.0.0"}}
	agentDef.AgentEndpoint = nil
	agentDef.AgentCard = nil
	props, err := AgentDefinitionToServiceProperties(agentDef, &ServiceTargetAgentConfig{
		Activity: &ActivitySettings{DigitalWorkerType: agent_api.DigitalWorkerTypeM365},
	})
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{
		Name:                 "digital-worker",
		AdditionalProperties: props,
	}

	prep, err := (&AgentServiceTargetProvider{}).prepareDeploy(
		svc,
		agentDef,
		map[string]string{"FOUNDRY_PROJECT_ENDPOINT": "https://example"},
		[]agent_yaml.AgentBuildOption{
			agent_yaml.WithImageURL("registry.example/worker:v1"),
		},
	)

	require.NoError(t, err)
	require.Equal(t, agent_api.DigitalWorkerTypeM365, prep.request.DigitalWorkerType)
	require.Nil(t, prep.request.AgentEndpoint)
	require.Nil(t, prep.request.AgentCard)
}

func TestPrepareDeployPreservesOmittedSimpleActivityAuthorizationSchemes(t *testing.T) {
	t.Parallel()

	agentDef := sampleContainerAgent()
	agentDef.Protocols = []agent_yaml.ProtocolVersionRecord{{Protocol: "activity", Version: "2.0.0"}}
	agentDef.AgentEndpoint = &agent_yaml.AgentEndpoint{Protocols: []string{"activity"}}
	props, err := AgentDefinitionToServiceProperties(agentDef, nil)
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{
		Name:                 "simple-activity",
		AdditionalProperties: props,
	}

	prep, err := (&AgentServiceTargetProvider{}).prepareDeploy(
		svc,
		agentDef,
		map[string]string{"FOUNDRY_PROJECT_ENDPOINT": "https://example"},
		[]agent_yaml.AgentBuildOption{
			agent_yaml.WithImageURL("registry.example/activity:v1"),
		},
	)

	require.NoError(t, err)
	require.Empty(t, prep.request.DigitalWorkerType)
	require.NotNil(t, prep.request.AgentEndpoint)
	require.Equal(
		t,
		[]agent_api.AgentEndpointProtocol{agent_api.AgentEndpointProtocolActivity},
		prep.request.AgentEndpoint.Protocols,
	)
	require.Empty(t, prep.request.AgentEndpoint.AuthorizationSchemes)
}

func TestEnsureActivityEndpointAuthSchemeForPromotedDigitalWorkerPreservesExplicitScheme(t *testing.T) {
	t.Parallel()

	request := &agent_api.CreateAgentRequest{
		AgentEndpoint: &agent_api.AgentEndpoint{
			Protocols: []agent_api.AgentEndpointProtocol{agent_api.AgentEndpointProtocolActivity},
			AuthorizationSchemes: []agent_api.AgentEndpointAuthorizationScheme{
				{Type: agent_api.AgentEndpointAuthSchemeEntra},
				{Type: agent_api.AgentEndpointAuthSchemeBotServiceRbac},
			},
		},
	}

	ensureActivityEndpointAuthSchemeForProfile(request, ActivityProfile{
		IsActivity: true,
		UseCase:    ActivityUseCaseDigitalWorker,
	})

	require.Equal(t, []agent_api.AgentEndpointAuthorizationScheme{
		{Type: agent_api.AgentEndpointAuthSchemeEntra},
		{Type: agent_api.AgentEndpointAuthSchemeBotServiceRbac},
	}, request.AgentEndpoint.AuthorizationSchemes)
}

func TestEnsureActivityEndpointAuthSchemeForDigitalWorkerUsesServiceDefault(t *testing.T) {
	t.Parallel()

	request := &agent_api.CreateAgentRequest{}

	ensureActivityEndpointAuthSchemeForProfile(request, ActivityProfile{
		IsActivity: true,
		UseCase:    ActivityUseCaseDigitalWorker,
	})

	require.Nil(t, request.AgentEndpoint)
}

func TestEnsureActivityEndpointAuthSchemeForDigitalWorkerPreservesEndpointWithoutAddingScheme(t *testing.T) {
	t.Parallel()

	request := &agent_api.CreateAgentRequest{
		AgentEndpoint: &agent_api.AgentEndpoint{
			Protocols: []agent_api.AgentEndpointProtocol{agent_api.AgentEndpointProtocolResponses},
		},
	}

	ensureActivityEndpointAuthSchemeForProfile(request, ActivityProfile{
		IsActivity: true,
		UseCase:    ActivityUseCaseDigitalWorker,
	})

	require.Equal(t, []agent_api.AgentEndpointProtocol{
		agent_api.AgentEndpointProtocolResponses,
		agent_api.AgentEndpointProtocolActivity,
	}, request.AgentEndpoint.Protocols)
	require.Empty(t, request.AgentEndpoint.AuthorizationSchemes)
}

func TestEnsureActivityEndpointAuthSchemeForSimpleActivityUsesServiceDefault(t *testing.T) {
	t.Parallel()

	request := &agent_api.CreateAgentRequest{}

	ensureActivityEndpointAuthSchemeForProfile(request, ActivityProfile{
		IsActivity: true,
		UseCase:    ActivityUseCaseSimple,
	})

	require.Nil(t, request.AgentEndpoint)
}

func TestEnsureActivityEndpointAuthSchemePreservesExplicitLegacyBotService(t *testing.T) {
	t.Parallel()

	for _, useCase := range []ActivityUseCase{
		ActivityUseCaseDigitalWorker,
		ActivityUseCaseSimple,
	} {
		t.Run(string(useCase), func(t *testing.T) {
			request := &agent_api.CreateAgentRequest{
				AgentEndpoint: &agent_api.AgentEndpoint{
					AuthorizationSchemes: []agent_api.AgentEndpointAuthorizationScheme{
						{Type: agent_api.AgentEndpointAuthSchemeEntra},
						{Type: agent_api.AgentEndpointAuthSchemeBotService},
					},
				},
			}

			ensureActivityEndpointAuthSchemeForProfile(request, ActivityProfile{
				IsActivity: true,
				UseCase:    useCase,
			})

			require.Equal(t, []agent_api.AgentEndpointAuthorizationScheme{
				{Type: agent_api.AgentEndpointAuthSchemeEntra},
				{Type: agent_api.AgentEndpointAuthSchemeBotService},
			}, request.AgentEndpoint.AuthorizationSchemes)
		})
	}
}

func TestEnsureActivityEndpointAuthSchemeForNonActivityDoesNotCreateEndpoint(t *testing.T) {
	t.Parallel()

	request := &agent_api.CreateAgentRequest{}

	ensureActivityEndpointAuthSchemeForProfile(request, ActivityProfile{})

	require.Nil(t, request.AgentEndpoint)
}

func TestActivityProfileFromCreateRequest(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name    string
		request *agent_api.CreateAgentRequest
		want    ActivityProfile
	}{
		{
			name: "digital worker",
			request: &agent_api.CreateAgentRequest{
				DigitalWorkerType: agent_api.DigitalWorkerTypeM365,
			},
			want: ActivityProfile{IsActivity: true, UseCase: ActivityUseCaseDigitalWorker},
		},
		{
			name: "simple activity",
			request: &agent_api.CreateAgentRequest{
				AgentEndpoint: &agent_api.AgentEndpoint{
					Protocols: []agent_api.AgentEndpointProtocol{agent_api.AgentEndpointProtocolActivity},
				},
			},
			want: ActivityProfile{IsActivity: true, UseCase: ActivityUseCaseSimple},
		},
		{
			name: "non activity",
			request: &agent_api.CreateAgentRequest{
				AgentEndpoint: &agent_api.AgentEndpoint{
					Protocols: []agent_api.AgentEndpointProtocol{agent_api.AgentEndpointProtocolResponses},
				},
			},
			want: ActivityProfile{},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, activityProfileFromCreateRequest(test.request))
		})
	}
}

func TestValidateRegistryConnectionDefinition(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		agent       agent_yaml.ContainerAgent
		wantContain string
	}{
		{name: "unset"},
		{
			name: "valid",
			agent: agent_yaml.ContainerAgent{
				Image: "registry.example.com/agent:v1", RegistryConnectionID: "private-registry",
			},
		},
		{
			name: "missing image", agent: agent_yaml.ContainerAgent{RegistryConnectionID: "private-registry"},
			wantContain: "requires a pre-built container image",
		},
		{
			name: "unqualified image",
			agent: agent_yaml.ContainerAgent{
				Image: "agent:v1", RegistryConnectionID: "private-registry",
			},
			wantContain: "explicit registry host and repository",
		},
		{
			name: "image URL scheme",
			agent: agent_yaml.ContainerAgent{
				Image: "https://registry.example.com/agent:v1", RegistryConnectionID: "private-registry",
			},
			wantContain: "explicit registry host and repository",
		},
		{
			name: "code deploy",
			agent: agent_yaml.ContainerAgent{
				Image: "registry.example.com/agent:v1", RegistryConnectionID: "private-registry",
				CodeConfiguration: &agent_yaml.CodeConfiguration{},
			},
			wantContain: "codeConfiguration",
		},
		{
			name: "whitespace", agent: agent_yaml.ContainerAgent{RegistryConnectionID: "  "},
			wantContain: "empty or whitespace",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := validateRegistryConnectionDefinition(test.agent)
			if test.wantContain == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, test.wantContain)
		})
	}
}

func TestShouldUsePreBuiltImage_NoImageDefaultsToBuild(t *testing.T) {
	t.Parallel()

	provider := &AgentServiceTargetProvider{}

	result, err := provider.shouldUsePreBuiltImage(t.Context(), agent_yaml.ContainerAgent{})
	require.NoError(t, err)
	require.False(t, result, "should default to build when no image is configured")
}

func TestShouldUsePreBuiltImage_LegacyInitImageUsesCompatibilityMarker(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		docker *azdext.DockerProjectOptions
	}{
		{name: "docker absent"},
		{name: "mapped zero-value docker", docker: &azdext.DockerProjectOptions{}},
		{name: "configured docker", docker: &azdext.DockerProjectOptions{RemoteBuild: true}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			promptStub := &stubPromptServer{selectedIndex: 0}
			provider := &AgentServiceTargetProvider{
				azdClient: newLegacyPreBuiltTestClient(t, promptStub),
				env:       &azdext.Environment{Name: "test-env"},
				serviceConfig: &azdext.ServiceConfig{
					Docker: test.docker,
				},
			}

			result, err := provider.shouldUsePreBuiltImage(t.Context(), agent_yaml.ContainerAgent{
				Image: "registry.example.com/agent:v1",
			})
			require.NoError(t, err)
			require.True(t, result)
			require.Equal(t, int32(0), promptStub.selectCalls.Load())
		})
	}
}

func TestShouldUsePreBuiltImage_RegistryConnectionForcesPreBuilt(t *testing.T) {
	t.Parallel()

	promptStub := &stubPromptServer{selectedIndex: 0}
	provider := &AgentServiceTargetProvider{azdClient: newPromptTestClient(t, promptStub)}
	result, err := provider.shouldUsePreBuiltImage(t.Context(), agent_yaml.ContainerAgent{
		Image:                "registry.example.com/agent:v1",
		RegistryConnectionID: "private-registry",
	})
	require.NoError(t, err)
	require.True(t, result)
	require.Equal(t, int32(0), promptStub.selectCalls.Load(), "registry-backed images must not prompt to build")
}

func TestShouldUsePreBuiltImage_RegistryConnectionRequiresImage(t *testing.T) {
	t.Parallel()

	provider := &AgentServiceTargetProvider{}
	_, err := provider.shouldUsePreBuiltImage(t.Context(), agent_yaml.ContainerAgent{
		RegistryConnectionID: "private-registry",
	})
	require.ErrorContains(t, err, "requires a pre-built container image")
}

func TestShouldUsePreBuiltImage_SelectsPreBuiltImage(t *testing.T) {
	t.Parallel()

	imageURL := "myregistry.azurecr.io/myimage:v1"

	promptStub := &stubPromptServer{selectedIndex: 1}
	client := newPromptTestClient(t, promptStub)

	provider := &AgentServiceTargetProvider{
		azdClient: client,
	}

	result, err := provider.shouldUsePreBuiltImage(t.Context(), agent_yaml.ContainerAgent{Image: imageURL})
	require.NoError(t, err)
	require.True(t, result)
	require.Equal(t, int32(1), promptStub.selectCalls.Load())
	require.NotNil(t, promptStub.lastSelect)
	require.NotNil(t, promptStub.lastSelect.Options)
	require.Len(t, promptStub.lastSelect.Options.Choices, 2)
	require.NotNil(t, promptStub.lastSelect.Options.SelectedIndex)
	require.Equal(t, int32(0), *promptStub.lastSelect.Options.SelectedIndex)
	require.Equal(t, "Build a new image for me", promptStub.lastSelect.Options.Choices[0].Label)
	require.Equal(t, "Create hosted agent from "+imageURL, promptStub.lastSelect.Options.Choices[1].Label)
}

func TestShouldUsePreBuiltImage_SelectsDockerfileBuild(t *testing.T) {
	t.Parallel()

	promptStub := &stubPromptServer{selectedIndex: 0}
	client := newPromptTestClient(t, promptStub)

	provider := &AgentServiceTargetProvider{
		azdClient: client,
	}

	result, err := provider.shouldUsePreBuiltImage(
		t.Context(),
		agent_yaml.ContainerAgent{Image: "myregistry.azurecr.io/myimage:v1"},
	)
	require.NoError(t, err)
	require.False(t, result)
	require.Equal(t, int32(1), promptStub.selectCalls.Load())
}

func TestShouldUsePreBuiltImage_DefaultIndexIsBuild(t *testing.T) {
	t.Parallel()

	// Verify that the default selection index points to "build",
	// so that in --no-prompt mode the framework returns "build" automatically.
	promptStub := &stubPromptServer{selectedIndex: 0}
	client := newPromptTestClient(t, promptStub)

	provider := &AgentServiceTargetProvider{
		azdClient: client,
	}

	result, err := provider.shouldUsePreBuiltImage(
		t.Context(),
		agent_yaml.ContainerAgent{Image: "myregistry.azurecr.io/myimage:v1"},
	)
	require.NoError(t, err)
	require.False(t, result, "default selection (index 0) should mean build from Dockerfile")
	require.NotNil(t, promptStub.lastSelect)
	require.NotNil(t, promptStub.lastSelect.Options.SelectedIndex)
	require.Equal(t, int32(0), *promptStub.lastSelect.Options.SelectedIndex)
	require.Equal(t, "build", promptStub.lastSelect.Options.Choices[0].Value)
}

func TestShouldUsePreBuiltImage_PromptErrorCanRetry(t *testing.T) {
	t.Parallel()

	promptStub := &stubPromptServer{err: fmt.Errorf("prompt failed")}
	client := newPromptTestClient(t, promptStub)

	provider := &AgentServiceTargetProvider{
		azdClient: client,
	}
	agentDef := agent_yaml.ContainerAgent{Image: "myregistry.azurecr.io/myimage:v1"}

	_, err := provider.shouldUsePreBuiltImage(t.Context(), agentDef)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to select hosted agent container image source")

	_, err = provider.shouldUsePreBuiltImage(t.Context(), agentDef)
	require.Error(t, err)
	require.Equal(t, int32(2), promptStub.selectCalls.Load())
}

func TestPackage_DelegatesImagePassthroughToCore(t *testing.T) {
	const image = "registry.example.com/agents/my-agent:v1"
	tests := []struct {
		name               string
		registryConnection string
	}{
		{name: "BYO image"},
		{name: "private registry image", registryConnection: "production-registry"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			svc := hostedTestService(t, "test-svc", image)
			if test.registryConnection != "" {
				svc.AdditionalProperties.Fields["registryConnectionId"] =
					structpb.NewStringValue(test.registryConnection)
			}

			containerStub := &stubContainerServer{packageImage: image}
			promptStub := &stubPromptServer{selectedIndex: 0}
			dockerOptions := &azdext.DockerProjectOptions{ImagePassthrough: true}
			svc.Docker = dockerOptions
			provider := &AgentServiceTargetProvider{
				azdClient:           newServiceTargetTestClient(t, containerStub, promptStub),
				agentDefinitionPath: "direct-definition",
				projectPath:         t.TempDir(),
				env:                 &azdext.Environment{Name: "test-env"},
			}

			result, err := provider.Package(
				t.Context(),
				svc,
				&azdext.ServiceContext{},
				func(string) {},
			)

			require.NoError(t, err)
			require.Len(t, result.Artifacts, 1)
			require.Equal(t, image, result.Artifacts[0].Location)
			require.Equal(t, azdext.LocationKind_LOCATION_KIND_REMOTE, result.Artifacts[0].LocationKind)
			require.Equal(t, int32(0), containerStub.buildCalls.Load())
			require.Equal(t, int32(1), containerStub.packageCalls.Load())
			require.Equal(t, int32(0), promptStub.selectCalls.Load())
		})
	}
}

func TestPackage_ReusesCoreImagePassthroughArtifact(t *testing.T) {
	t.Parallel()

	const image = "registry.example.com/agents/my-agent:v1"
	containerStub := &stubContainerServer{packageImage: image}
	dockerOptions := &azdext.DockerProjectOptions{ImagePassthrough: true}
	svc := hostedTestService(t, "test-svc", image)
	svc.Docker = dockerOptions
	provider := &AgentServiceTargetProvider{
		azdClient:           newContainerTestClient(t, containerStub),
		agentDefinitionPath: "direct-definition",
		projectPath:         t.TempDir(),
		env:                 &azdext.Environment{Name: "test-env"},
	}
	serviceContext := &azdext.ServiceContext{Package: []*azdext.Artifact{{
		Kind:         azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER,
		Location:     image,
		LocationKind: azdext.LocationKind_LOCATION_KIND_REMOTE,
		Metadata:     map[string]string{"imagePassthrough": "true"},
	}}}

	result, err := provider.Package(
		t.Context(),
		svc,
		serviceContext,
		func(string) {},
	)

	require.NoError(t, err)
	require.Empty(t, result.Artifacts, "core already added the passthrough artifact to the shared context")
	require.Len(t, serviceContext.Package, 1)
	require.Equal(t, int32(0), containerStub.packageCalls.Load())
}

func TestPackage_CodeDeployTakesPrecedenceOverImagePassthrough(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "app.py"), []byte("print('hello')\n"), 0o600))
	svc := hostedTestService(t, "test-svc", "registry.example.com/agents/test-agent:v1")
	svc.RelativePath = "."
	svc.Docker = &azdext.DockerProjectOptions{ImagePassthrough: true}
	svc.AdditionalProperties.Fields["codeConfiguration"] = structpb.NewStructValue(mustStruct(t, map[string]any{
		"runtime":    "python_3_13",
		"entryPoint": "app.py",
	}))

	containerStub := &stubContainerServer{}
	provider := &AgentServiceTargetProvider{
		azdClient:           newContainerTestClient(t, containerStub),
		agentDefinitionPath: "direct-definition",
		projectPath:         dir,
		servicePath:         dir,
		env:                 &azdext.Environment{Name: "test-env"},
	}

	result, err := provider.Package(
		t.Context(),
		svc,
		&azdext.ServiceContext{},
		func(string) {},
	)

	require.NoError(t, err)
	require.Len(t, result.Artifacts, 1)
	require.Equal(t, azdext.ArtifactKind_ARTIFACT_KIND_ARCHIVE, result.Artifacts[0].Kind)
	require.Equal(t, "code-zip", result.Artifacts[0].Metadata["type"])
	require.Equal(t, int32(0), containerStub.buildCalls.Load())
	require.Equal(t, int32(0), containerStub.packageCalls.Load())
	t.Cleanup(func() { require.NoError(t, os.Remove(result.Artifacts[0].Location)) })
}

func TestPackage_SkipsWhenPreBuiltImageChosen(t *testing.T) {
	t.Parallel()

	imageURL := "myregistry.azurecr.io/myimage:v1"
	svc := hostedTestService(t, "test-svc", imageURL)
	promptStub := &stubPromptServer{selectedIndex: 1}
	client := newPromptTestClient(t, promptStub)

	provider := &AgentServiceTargetProvider{
		azdClient:           client,
		agentDefinitionPath: "direct-definition",
		projectPath:         t.TempDir(),
		env:                 &azdext.Environment{Name: "test-env"},
	}

	var progressMessages []string
	result, err := provider.Package(
		t.Context(),
		svc,
		&azdext.ServiceContext{},
		func(msg string) { progressMessages = append(progressMessages, msg) },
	)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, result.Artifacts, 1)
	require.Equal(t, imageURL, result.Artifacts[0].Location)
	require.Equal(t, azdext.LocationKind_LOCATION_KIND_REMOTE, result.Artifacts[0].LocationKind)
	require.Equal(t, preBuiltImageArtifactSource, result.Artifacts[0].Metadata[preBuiltImageArtifactSourceKey])
	require.Contains(t, progressMessages, "Using pre-built container image, skipping package")
}

func TestPackage_BuildsWhenUserChoseDockerfile(t *testing.T) {
	t.Parallel()

	svc := hostedTestService(t, "test-svc", "myregistry.azurecr.io/myimage:v1")

	containerStub := &stubContainerServer{}
	promptStub := &stubPromptServer{selectedIndex: 0}
	client := newServiceTargetTestClient(t, containerStub, promptStub)

	provider := &AgentServiceTargetProvider{
		azdClient:           client,
		agentDefinitionPath: "direct-definition",
		projectPath:         t.TempDir(),
		env:                 &azdext.Environment{Name: "test-env"},
	}

	result, err := provider.Package(
		t.Context(),
		svc,
		&azdext.ServiceContext{},
		func(string) {},
	)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotEmpty(t, result.Artifacts, "expected container artifacts when building from Dockerfile")
	require.Equal(t, int32(1), promptStub.selectCalls.Load())
	require.Equal(t, int32(1), containerStub.buildCalls.Load())
	require.Equal(t, int32(1), containerStub.packageCalls.Load())
}

func TestPublish_DelegatesImagePassthroughToCore(t *testing.T) {
	t.Parallel()

	const image = "registry.example.com/agents/my-agent:v1"
	containerStub := &stubContainerServer{publishImage: image}
	dockerOptions := &azdext.DockerProjectOptions{ImagePassthrough: true}
	svc := hostedTestService(t, "test-svc", image)
	svc.Docker = dockerOptions
	provider := &AgentServiceTargetProvider{
		azdClient:           newContainerTestClient(t, containerStub),
		agentDefinitionPath: "direct-definition",
		projectPath:         t.TempDir(),
		env:                 &azdext.Environment{Name: "test-env"},
	}

	result, err := provider.Publish(
		t.Context(),
		svc,
		&azdext.ServiceContext{Package: []*azdext.Artifact{{
			Kind:         azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER,
			Location:     image,
			LocationKind: azdext.LocationKind_LOCATION_KIND_REMOTE,
			Metadata:     map[string]string{"imagePassthrough": "true"},
		}}},
		&azdext.TargetResource{},
		&azdext.PublishOptions{},
		func(string) {},
	)

	require.NoError(t, err)
	require.Len(t, result.Artifacts, 1)
	require.Equal(t, image, result.Artifacts[0].Location)
	require.Equal(t, int32(1), containerStub.publishCalls.Load())
}

func TestPublish_CodeDeployTakesPrecedenceOverPreBuiltArtifact(t *testing.T) {
	t.Parallel()

	svc := hostedTestService(t, "test-svc", "registry.example.com/agents/test-agent:v1")
	svc.AdditionalProperties.Fields["codeConfiguration"] = structpb.NewStructValue(mustStruct(t, map[string]any{
		"runtime":    "python_3_13",
		"entryPoint": "app.py",
	}))

	containerStub := &stubContainerServer{}
	provider := &AgentServiceTargetProvider{
		azdClient:           newContainerTestClient(t, containerStub),
		agentDefinitionPath: "direct-definition",
		projectPath:         t.TempDir(),
		env:                 &azdext.Environment{Name: "test-env"},
	}

	result, err := provider.Publish(
		t.Context(),
		svc,
		&azdext.ServiceContext{Package: []*azdext.Artifact{
			preBuiltImageArtifact("registry.example.com/agents/test-agent:v1"),
		}},
		&azdext.TargetResource{},
		&azdext.PublishOptions{},
		func(string) {},
	)

	require.NoError(t, err)
	require.Empty(t, result.Artifacts)
	require.Equal(t, int32(0), containerStub.publishCalls.Load())
}

func TestPublish_SkipsWhenPreBuiltImageChosen(t *testing.T) {
	t.Parallel()

	imageURL := "myregistry.azurecr.io/myimage:v1"
	svc := hostedTestService(t, "test-svc", imageURL)

	provider := &AgentServiceTargetProvider{
		azdClient:           newContainerTestClient(t, &stubContainerServer{}),
		agentDefinitionPath: "direct-definition",
		projectPath:         t.TempDir(),
		env:                 &azdext.Environment{Name: "test-env"},
	}

	var progressMessages []string
	result, err := provider.Publish(
		t.Context(),
		svc,
		&azdext.ServiceContext{Package: []*azdext.Artifact{preBuiltImageArtifact(imageURL)}},
		&azdext.TargetResource{},
		&azdext.PublishOptions{},
		func(msg string) { progressMessages = append(progressMessages, msg) },
	)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, result.Artifacts, 1)
	require.Equal(t, imageURL, result.Artifacts[0].Location)
	require.Contains(t, progressMessages, "Using pre-built container image, skipping publish")
}

func TestGetTargetResource_PromptAgentDoesNotUseTaggedResourceResolver(t *testing.T) {
	provider := &AgentServiceTargetProvider{}
	service := &azdext.ServiceConfig{
		Name: "prompt-agent",
		AdditionalProperties: mustStruct(t, map[string]any{
			"kind":         "prompt",
			"name":         "prompt-agent",
			"model":        "gpt-5-mini",
			"instructions": "Be helpful.",
		}),
	}
	defaultCalled := false

	target, err := provider.GetTargetResource(t.Context(), "subscription", service, func() (*azdext.TargetResource, error) {
		defaultCalled = true
		return nil, errors.New("tagged resource not found")
	})

	require.NoError(t, err)
	require.False(t, defaultCalled)
	require.Equal(t, "subscription", target.SubscriptionId)
}

func TestPublish_PublishesWhenPackageBuiltFromDockerfile(t *testing.T) {
	t.Parallel()

	svc := hostedTestService(t, "test-svc", "myregistry.azurecr.io/myimage:v1")
	containerStub := &stubContainerServer{}
	client := newContainerTestClient(t, containerStub)

	provider := &AgentServiceTargetProvider{
		azdClient:           client,
		agentDefinitionPath: "direct-definition",
		projectPath:         t.TempDir(),
		env:                 &azdext.Environment{Name: "test-env"},
		serviceConfig:       svc,
	}

	result, err := provider.Publish(
		t.Context(),
		svc,
		&azdext.ServiceContext{Package: []*azdext.Artifact{{
			Kind:         azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER,
			Location:     "test-image:latest",
			LocationKind: azdext.LocationKind_LOCATION_KIND_LOCAL,
		}}},
		&azdext.TargetResource{},
		&azdext.PublishOptions{},
		func(string) {},
	)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotEmpty(t, result.Artifacts, "expected published container artifacts")
	require.Equal(t, int32(1), containerStub.publishCalls.Load())
}

func TestPublish_PrivateACRNetworkAccessGuidance(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
	}{
		{
			name: "remote build failed and local fallback unavailable with acr context",
			err: errors.New(
				"remote build failed: myregistry.azurecr.io firewall blocked source upload\n\n" +
					"Local fallback unavailable: Docker is not installed",
			),
		},
		{
			name: "acr client ip denied",
			err: errors.New(
				"pushing image: denied: client with IP address '203.0.113.10' " +
					"is not allowed access to registry myregistry.azurecr.io",
			),
		},
		{
			name: "private endpoint without public access on ARM call",
			err: errors.New(
				"POST https://management.azure.com/.../Microsoft.ContainerRegistry/registries/myregistry/" +
					"listBuildSourceUploadUrl: private endpoint required; public network access disabled",
			),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := publishWithContainerError(t, tt.err)

			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected LocalError, got %T: %v", err, err)
			require.Equal(t, exterrors.CodePrivateACRNetworkAccessFailed, localErr.Code)
			require.Equal(t, azdext.LocalErrorCategoryDependency, localErr.Category)
			require.Contains(t, localErr.Message, tt.err.Error())
			require.Contains(t, localErr.Suggestion, "allowlist the public outbound IP/CIDR")
			require.Contains(t, localErr.Suggestion, "docker.remoteBuild: false")
			require.Contains(t, localErr.Suggestion, "Docker or Podman")
			require.NotContains(t, localErr.Suggestion, "docker login")
		})
	}
}

// initTest15RemoteBuildRBACError is the wire-format error captured on
// 2026-05-29 from a repro on the init-test-15 project when running
// `azd deploy` as a service principal with Reader-only access. It exercises
// the new default container deploy path (docker.remoteBuild: true) hitting
// ARM's listBuildSourceUploadUrl with no ACR push role. The error is
// preserved verbatim so future refactors cannot silently re-introduce the
// pre-2026-05 misclassification ("Container Registry may be blocking network
// access") on what is actually an RBAC failure.
const initTest15RemoteBuildRBACError = "rpc error: code = Unknown desc = remote build failed: " +
	"POST https://management.azure.com/subscriptions/5f416acb-98a5-411a-808e-f37c0fbbbdb5/" +
	"resourceGroups/rg-init-test-15-dev/providers/Microsoft.ContainerRegistry/" +
	"registries/crpjhtjmfdtwcau/listBuildSourceUploadUrl\n" +
	"--------------------------------------------------------------------------------\n" +
	"RESPONSE 403: 403 Forbidden\n" +
	"ERROR CODE: AuthorizationFailed\n" +
	"--------------------------------------------------------------------------------\n" +
	"{\n" +
	"  \"error\": {\n" +
	"    \"code\": \"AuthorizationFailed\",\n" +
	"    \"message\": \"The client 'cdd73b03-a291-42d1-8fd5-903957338f08' with object id " +
	"'209256b0-0f0c-41f4-a7e2-bceaba1ca711' does not have authorization to perform action " +
	"'Microsoft.ContainerRegistry/registries/listBuildSourceUploadUrl/action' over scope " +
	"'/subscriptions/5f416acb-98a5-411a-808e-f37c0fbbbdb5/resourceGroups/rg-init-test-15-dev/" +
	"providers/Microsoft.ContainerRegistry/registries/crpjhtjmfdtwcau' or the scope is invalid. " +
	"If access was recently granted, please refresh your credentials.\"\n" +
	"  }\n" +
	"}\n" +
	"--------------------------------------------------------------------------------\n\n" +
	"Local fallback unavailable: the docker service is not running, please start it: exit code: 1"

func TestPublish_ACRPermissionGuidance(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                string
		err                 error
		expectedPrimaryRole string
		expectedRoleID      string
		expectedPathContext string
	}{
		{
			name:                "init-test-15 remote build RBAC fixture",
			err:                 errors.New(initTest15RemoteBuildRBACError),
			expectedPrimaryRole: "Container Registry Tasks Contributor",
			expectedRoleID:      roleContainerRegistryTasksContributor,
			expectedPathContext: "ACR Tasks remote build",
		},
		{
			name: "docker push denied requested access",
			err: errors.New(
				"failed to push image to myregistry.azurecr.io/app:v1: " +
					"denied: requested access to the resource is denied",
			),
			expectedPrimaryRole: "AcrPush",
			expectedRoleID:      roleAcrPush,
			expectedPathContext: "data-plane push",
		},
		{
			name: "docker push 401 unauthorized authentication required",
			err: errors.New(
				"pushing to myregistry.azurecr.io: 401 Unauthorized: authentication required",
			),
			expectedPrimaryRole: "AcrPush",
			expectedRoleID:      roleAcrPush,
			expectedPathContext: "data-plane push",
		},
		{
			name: "acr token exchange failure",
			err: errors.New(
				"failed to fetch oauth token for myregistry.azurecr.io: insufficient_scope",
			),
			expectedPrimaryRole: "AcrPush",
			expectedRoleID:      roleAcrPush,
			expectedPathContext: "data-plane push",
		},
		{
			name: "actionable docker login suggestion is overridden",
			err: actionableStatusError(
				t,
				"pushing image to myregistry.azurecr.io failed: 403 Forbidden",
				"When pushing to an external registry, run 'docker login' and try again",
			),
			expectedPrimaryRole: "AcrPush",
			expectedRoleID:      roleAcrPush,
			expectedPathContext: "data-plane push",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := publishWithContainerError(t, tt.err)

			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected LocalError, got %T: %v", err, err)
			require.Equal(t, exterrors.CodeACRPermissionDenied, localErr.Code,
				"should classify as permission denied, not %q", localErr.Code)
			require.Equal(t, azdext.LocalErrorCategoryDependency, localErr.Category)
			require.Contains(t, localErr.Message,
				"does not have permission to push")
			require.Contains(t, localErr.Suggestion, tt.expectedPathContext,
				"suggestion should identify the failing path")
			require.Contains(t, localErr.Suggestion, tt.expectedPrimaryRole,
				"suggestion prose should name the role")
			require.Contains(t, localErr.Suggestion, tt.expectedRoleID,
				"suggestion should include the role ID alongside the name")
			require.Contains(t, localErr.Suggestion,
				fmt.Sprintf(`--role %s`, tt.expectedRoleID),
				"az command should use the role GUID for stability")
			require.NotContains(t, localErr.Suggestion,
				fmt.Sprintf(`--role "%s"`, tt.expectedPrimaryRole),
				"az command should not use the display name -- use the GUID instead")
			require.Contains(t, localErr.Suggestion, "AZD_AGENT_SKIP_ACR")
			require.Contains(t, localErr.Suggestion,
				"codeConfiguration:\n          runtime: python_3_13")
			require.Contains(t, localErr.Suggestion, "entryPoint: app.py")
			require.NotContains(t, localErr.Suggestion, "code_configuration")
			require.NotContains(t, localErr.Suggestion, "entry_point")
			require.Contains(t, localErr.Suggestion, "azd up")
			require.NotContains(t, localErr.Suggestion, "docker login")
			require.NotContains(t, localErr.Suggestion, "allowlist the public outbound IP/CIDR")
		})
	}
}

// TestPublish_ACRPermissionGuidance_DynamicSubstitution verifies that when the
// underlying ARM error includes the principal object id and ACR resource scope
// (typical of remoteBuild=true RBAC failures), those values are substituted
// into the example `az role assignment create` command so the user can copy
// and paste it directly. Also confirms the remote-build path triggers the
// "Container Registry Tasks Contributor" recommendation (via GUID), not
// "AcrPush" (AcrPush is data-plane only and does NOT grant
// listBuildSourceUploadUrl).
func TestPublish_ACRPermissionGuidance_DynamicSubstitution(t *testing.T) {
	t.Parallel()

	err := publishWithContainerError(t, errors.New(initTest15RemoteBuildRBACError))

	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok, "expected LocalError, got %T: %v", err, err)
	require.Equal(t, exterrors.CodeACRPermissionDenied, localErr.Code)

	// Both identifiers from the captured fixture must appear inline in the
	// command -- not as placeholders -- so the user can paste it as-is.
	// The role is identified by its definition GUID, not its display name,
	// so the command remains valid even if Azure ever renames the role.
	expectedCmd := fmt.Sprintf(
		`az role assignment create `+
			`--assignee 209256b0-0f0c-41f4-a7e2-bceaba1ca711 `+
			`--role %s `+
			`--scope /subscriptions/5f416acb-98a5-411a-808e-f37c0fbbbdb5/`+
			`resourceGroups/rg-init-test-15-dev/providers/Microsoft.ContainerRegistry/`+
			`registries/crpjhtjmfdtwcau`,
		roleContainerRegistryTasksContributor,
	)
	require.Contains(t, localErr.Suggestion, expectedCmd)
	require.NotContains(t, localErr.Suggestion, "<your-object-id>")
	require.NotContains(t, localErr.Suggestion, "<acr-resource-id>")
}

// TestPublish_ACRPermissionGuidance_PlaceholderFallback verifies that when the
// error shape lacks an object id and/or ACR scope (e.g. docker-push errors
// from the local-build path), the suggestion gracefully falls back to
// placeholder tokens rather than emitting a broken command. The local-push
// path also gets the AcrPush GUID recommendation, not Tasks Contributor.
func TestPublish_ACRPermissionGuidance_PlaceholderFallback(t *testing.T) {
	t.Parallel()

	err := publishWithContainerError(t, errors.New(
		"failed to push image to myregistry.azurecr.io/app:v1: "+
			"denied: requested access to the resource is denied",
	))

	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok, "expected LocalError, got %T: %v", err, err)
	require.Equal(t, exterrors.CodeACRPermissionDenied, localErr.Code)
	require.Contains(t, localErr.Suggestion, "<your-object-id>")
	require.Contains(t, localErr.Suggestion, "<acr-resource-id>")
	require.Contains(t, localErr.Suggestion, fmt.Sprintf(
		`az role assignment create --assignee <your-object-id> --role %s --scope <acr-resource-id>`,
		roleAcrPush,
	))
}

func TestPublish_GenericPublishErrorsAreNotClassifiedAsPrivateACR(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
	}{
		{
			name: "generic publish failure",
			err:  errors.New("registry returned unexpected 500"),
		},
		{
			name: "non-acr denied failure",
			err:  errors.New("denied: requested access to the resource is denied"),
		},
		{
			name: "non-acr 403 forbidden",
			err:  errors.New("403 forbidden from foundry control plane"),
		},
		{
			name: "remote build dockerfile failure without acr context",
			err: errors.New(
				"remote build failed: Dockerfile parse error\n\n" +
					"Local fallback unavailable: Docker is not installed",
			),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := publishWithContainerError(t, tt.err)

			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected LocalError, got %T: %v", err, err)
			require.Equal(t, exterrors.OpContainerPublish, localErr.Code,
				"should fall through to internal, not %q", localErr.Code)
			require.Equal(t, azdext.LocalErrorCategoryInternal, localErr.Category)
			require.Contains(t, localErr.Message, "container publish failed")
		})
	}
}

func TestPublish_PreservesNonACRHostActionableGuidance(t *testing.T) {
	t.Parallel()

	const suggestion = "run the custom remediation and try again"
	err := publishWithContainerError(t, actionableStatusError(t, "publish failed", suggestion))

	actionable := azdext.ActionableErrorDetailFromError(err)
	require.NotNil(t, actionable)
	require.Equal(t, suggestion, actionable.GetSuggestion())
}

func TestPublish_PreservesHostServiceDetails(t *testing.T) {
	t.Parallel()

	st := status.New(codes.Unknown, "registry request failed")
	withDetails, err := st.WithDetails(&azdext.ServiceErrorDetail{
		ErrorCode:   "TooManyRequests",
		StatusCode:  429,
		ServiceName: "management.azure.com",
	})
	require.NoError(t, err)

	publishErr := publishWithContainerError(t, withDetails.Err())

	serviceErr, ok := errors.AsType[*azdext.ServiceError](publishErr)
	require.True(t, ok)
	require.Equal(t, "container_publish.TooManyRequests", serviceErr.ErrorCode)
	require.Equal(t, 429, serviceErr.StatusCode)
	require.Equal(t, "management.azure.com", serviceErr.ServiceName)
}

func TestPublish_PreservesRelayedHostServiceError(t *testing.T) {
	t.Parallel()

	source := &azdext.ServiceError{
		Message:     "could not get Foundry project",
		ErrorCode:   "get_foundry_project.AuthorizationFailed",
		StatusCode:  403,
		ServiceName: "management.azure.com",
		Suggestion:  "request the required role",
	}
	st, err := status.New(codes.Unknown, "container publish failed").WithDetails(azdext.WrapError(source))
	require.NoError(t, err)

	publishErr := publishWithContainerError(t, st.Err())

	serviceErr, ok := errors.AsType[*azdext.ServiceError](publishErr)
	require.True(t, ok)
	require.Equal(t, source.Message, serviceErr.Message)
	require.Equal(t, source.ErrorCode, serviceErr.ErrorCode)
	require.Equal(t, source.StatusCode, serviceErr.StatusCode)
	require.Equal(t, source.ServiceName, serviceErr.ServiceName)
	require.Equal(t, source.Suggestion, serviceErr.Suggestion)
}

func TestPublish_PreservesRelayedHostLocalError(t *testing.T) {
	t.Parallel()

	source := &azdext.LocalError{
		Message:    "invalid Foundry project resource ID",
		Code:       "invalid_ai_project_id",
		Category:   azdext.LocalErrorCategoryValidation,
		Suggestion: "verify AZURE_AI_PROJECT_ID",
	}
	st, err := status.New(codes.Unknown, "container publish failed").WithDetails(azdext.WrapError(source))
	require.NoError(t, err)

	publishErr := publishWithContainerError(t, st.Err())

	localErr, ok := errors.AsType[*azdext.LocalError](publishErr)
	require.True(t, ok)
	require.Equal(t, source.Message, localErr.Message)
	require.Equal(t, source.Code, localErr.Code)
	require.Equal(t, source.Category, localErr.Category)
	require.Equal(t, source.Suggestion, localErr.Suggestion)
}

func publishWithContainerError(t *testing.T, publishErr error) error {
	t.Helper()

	containerStub := &stubContainerServer{publishErr: publishErr}
	client := newContainerTestClient(t, containerStub)
	svc := hostedTestService(t, "test-svc", "myregistry.azurecr.io/myimage:v1")

	provider := &AgentServiceTargetProvider{
		azdClient:           client,
		agentDefinitionPath: "direct-definition",
		projectPath:         t.TempDir(),
		env:                 &azdext.Environment{Name: "test-env"},
	}

	_, err := provider.Publish(
		t.Context(),
		svc,
		&azdext.ServiceContext{Package: []*azdext.Artifact{{
			Kind:         azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER,
			Location:     "test-image:latest",
			LocationKind: azdext.LocationKind_LOCATION_KIND_LOCAL,
		}}},
		&azdext.TargetResource{},
		&azdext.PublishOptions{},
		func(string) {},
	)
	require.Error(t, err)
	require.Equal(t, int32(1), containerStub.publishCalls.Load())

	return err
}

func actionableStatusError(t *testing.T, message, suggestion string) error {
	t.Helper()

	st := status.New(codes.Unknown, message)
	stWithDetails, err := st.WithDetails(&azdext.ActionableErrorDetail{Suggestion: suggestion})
	require.NoError(t, err)
	return stWithDetails.Err()
}

func TestAugmentDeployNote_NoReadme_AppendsBelowAkaMsLink(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	// No README written; readmeExists closure should return false.

	state := &nextstep.State{
		Services: []nextstep.ServiceState{
			{
				Name:         "echo",
				RelativePath: "src/echo",
				Protocol:     "invocations",
				IsDeployed:   true,
			},
		},
	}

	artifact := &azdext.Artifact{
		Kind: azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
		Metadata: map[string]string{
			"label": "Agent endpoint (invocations)",
			"note":  "static aka.ms link",
		},
	}

	augmentDeployNote(state, []*azdext.Artifact{artifact}, tmp, "" /* no configDir → cache lookup is a no-op */)

	got := artifact.Metadata["note"]
	require.Contains(t, got, "static aka.ms link", "aka.ms link should be preserved when no README is present")
	require.Contains(t, got, "Next:", "Next: block should be appended")
	require.Contains(t, got, "azd ai agent invoke ", "should suggest invoking the deployed agent")
	require.Equal(t, 1, strings.Count(got, "Next:"), "Next: header should appear exactly once")
}

func TestAugmentDeployNote_WithReadme_ReplacesAkaMsLink(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	servicePath := filepath.Join(tmp, "src", "echo")
	require.NoError(t, os.MkdirAll(servicePath, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(servicePath, "README.md"), []byte("sample"), 0o600))

	state := &nextstep.State{
		Services: []nextstep.ServiceState{
			{
				Name:         "echo",
				RelativePath: "src/echo",
				Protocol:     "invocations",
				IsDeployed:   true,
			},
		},
	}

	artifact := &azdext.Artifact{
		Kind: azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
		Metadata: map[string]string{
			"label": "Agent endpoint (invocations)",
			"note":  "static aka.ms link",
		},
	}

	augmentDeployNote(state, []*azdext.Artifact{artifact}, tmp, "")

	got := artifact.Metadata["note"]
	require.NotContains(t, got, "static aka.ms link",
		"aka.ms line must be replaced when a local README provides richer guidance")
	require.Contains(t, got, "Next:", "Next: block should be present")
	require.Contains(t, got, "see src/echo/README.md", "README pointer should be present")
}

func TestAugmentDeployNote_WithRootReadme_ReplacesAkaMsLink(t *testing.T) {
	t.Parallel()

	for _, rel := range []string{"", "."} {
		t.Run(fmt.Sprintf("rel=%q", rel), func(t *testing.T) {
			t.Parallel()

			tmp := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(tmp, "README.md"), []byte("sample"), 0o600))

			state := &nextstep.State{
				Services: []nextstep.ServiceState{
					{
						Name:         "echo",
						RelativePath: rel,
						Protocol:     "invocations",
						IsDeployed:   true,
					},
				},
			}

			artifact := &azdext.Artifact{
				Kind: azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
				Metadata: map[string]string{
					"label": "Agent endpoint (invocations)",
					"note":  "static aka.ms link",
				},
			}

			augmentDeployNote(state, []*azdext.Artifact{artifact}, tmp, "")

			got := artifact.Metadata["note"]
			require.NotContains(t, got, "static aka.ms link",
				"aka.ms line must be replaced when a local README provides richer guidance")
			require.Contains(t, got, "see README.md", "README pointer should be present")
		})
	}
}

func TestAugmentDeployNote_ReadmeTraversalDoesNotReplaceAkaMsLink(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	projectRoot := filepath.Join(parent, "project")
	outside := filepath.Join(parent, "outside")
	require.NoError(t, os.MkdirAll(projectRoot, 0o750))
	require.NoError(t, os.MkdirAll(outside, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "README.md"), []byte("outside"), 0o600))

	state := &nextstep.State{
		Services: []nextstep.ServiceState{
			{
				Name:         "echo",
				RelativePath: "../outside",
				Protocol:     "invocations",
				IsDeployed:   true,
			},
		},
	}

	artifact := &azdext.Artifact{
		Kind: azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
		Metadata: map[string]string{
			"label": "Agent endpoint (invocations)",
			"note":  "static aka.ms link",
		},
	}

	augmentDeployNote(state, []*azdext.Artifact{artifact}, projectRoot, "")

	got := artifact.Metadata["note"]
	require.Contains(t, got, "static aka.ms link")
	require.Contains(t, got, "Next:")
}

func TestAugmentDeployNote_CachedSpecYieldsPayloadOverride(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	configDir := filepath.Join(tmp, ".azure", "dev")
	require.NoError(t, os.MkdirAll(configDir, 0o750))
	// ReadCachedOpenAPISpec / sanitizeAgentName: the filename uses the agent
	// name verbatim when it contains only safe characters.
	spec := `{
  "paths": {
    "/invocations": {
      "post": {
        "requestBody": {
          "content": {
            "application/json": {
              "example": {"prompt": "from cache"}
            }
          }
        }
      }
    }
  }
}`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "openapi-echo-local.json"), []byte(spec), 0o600))

	state := &nextstep.State{
		Services: []nextstep.ServiceState{
			{
				Name:         "echo",
				RelativePath: "src/echo",
				Protocol:     "invocations",
				IsDeployed:   true,
			},
		},
	}

	artifact := &azdext.Artifact{
		Kind: azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
		Metadata: map[string]string{
			"label": "Agent endpoint (invocations)",
			"note":  "static aka.ms link",
		},
	}

	augmentDeployNote(state, []*azdext.Artifact{artifact}, tmp, configDir)

	got := artifact.Metadata["note"]
	require.Contains(t, got, `"prompt":"from cache"`,
		"cached OpenAPI example should drive the suggested invoke payload")
}

func TestAugmentDeployNote_NoteAttachedToLastEndpoint(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()

	state := &nextstep.State{
		Services: []nextstep.ServiceState{
			{
				Name:         "echo",
				RelativePath: "src/echo",
				Protocol:     "invocations",
				IsDeployed:   true,
			},
		},
	}

	playground := &azdext.Artifact{
		Kind:     azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
		Metadata: map[string]string{"label": "Agent playground (portal)"},
	}
	first := &azdext.Artifact{
		Kind:     azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
		Metadata: map[string]string{"label": "Agent endpoint (responses)"},
	}
	last := &azdext.Artifact{
		Kind: azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
		Metadata: map[string]string{
			"label": "Agent endpoint (invocations)",
			"note":  "static aka.ms link",
		},
	}

	augmentDeployNote(state, []*azdext.Artifact{playground, first, last}, tmp, "")

	require.NotContains(t, playground.Metadata["note"], "Next:", "playground artifact must remain untouched")
	require.NotContains(t, first.Metadata["note"], "Next:", "non-note endpoint must remain untouched")
	require.Contains(t, last.Metadata["note"], "Next:", "augmentation must target the last note-bearing artifact")
}

func TestAugmentDeployNote_NilStateIsNoOp(t *testing.T) {
	t.Parallel()

	artifact := &azdext.Artifact{
		Kind: azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
		Metadata: map[string]string{
			"label": "Agent endpoint (invocations)",
			"note":  "static aka.ms link",
		},
	}
	augmentDeployNote(nil, []*azdext.Artifact{artifact}, "/tmp", "")
	require.Equal(t, "static aka.ms link", artifact.Metadata["note"], "nil state must leave the static note intact")
}

func TestAugmentDeployNote_NoNoteBearingArtifactIsNoOp(t *testing.T) {
	t.Parallel()

	state := &nextstep.State{
		Services: []nextstep.ServiceState{
			{Name: "echo", RelativePath: "src/echo", Protocol: "invocations", IsDeployed: true},
		},
	}
	playground := &azdext.Artifact{
		Kind:     azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
		Metadata: map[string]string{"label": "Agent playground (portal)"},
	}
	augmentDeployNote(state, []*azdext.Artifact{playground}, "/tmp", "")
	require.Empty(t, playground.Metadata["note"], "no note-bearing artifact → nothing to augment")
}

// TestAugmentDeployNote_NoServicesIsNoOp covers a partial-state branch:
// ResolveAfterDeploy short-circuits on len(state.Services) == 0, so the
// existing static note must survive unchanged.
func TestAugmentDeployNote_NoServicesIsNoOp(t *testing.T) {
	t.Parallel()

	artifact := &azdext.Artifact{
		Kind: azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
		Metadata: map[string]string{
			"label": "Agent endpoint (invocations)",
			"note":  "static aka.ms link",
		},
	}
	augmentDeployNote(&nextstep.State{}, []*azdext.Artifact{artifact}, "/tmp", "")
	require.Equal(t, "static aka.ms link", artifact.Metadata["note"])
}

// TestAugmentDeployNote_LowercaseReadme_DoesNotReplaceFallback locks the
// casing-mismatch guard: when only a lowercase readme.md exists on a
// case-sensitive filesystem, the resolver would still emit a literal
// "README.md" pointer that does not resolve on disk  and the aka.ms
// fallback would be lost. The fix tightens readmeExists to the canonical
// casing so the append branch fires and the static link is preserved.
func TestAugmentDeployNote_LowercaseReadme_DoesNotReplaceFallback(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	// Detect case-sensitivity at runtime; the fix is meaningful only on
	// case-sensitive filesystems (Linux, WSL). On Windows NTFS and default
	// macOS APFS the OS resolves "README.md" → "readme.md" transparently,
	// which would make readmeExists return true even after the fix.
	probe := filepath.Join(tmp, "case-probe.txt")
	require.NoError(t, os.WriteFile(probe, nil, 0o600))
	if _, err := os.Stat(filepath.Join(tmp, "CASE-PROBE.TXT")); err == nil {
		t.Skip("case-insensitive filesystem — readmeExists casing guard is a no-op here")
	}

	servicePath := filepath.Join(tmp, "src", "echo")
	require.NoError(t, os.MkdirAll(servicePath, 0o750))
	// Only lowercase readme.md exists; canonical README.md does not.
	require.NoError(t, os.WriteFile(filepath.Join(servicePath, "readme.md"), []byte("sample"), 0o600))

	state := &nextstep.State{
		Services: []nextstep.ServiceState{
			{
				Name:         "echo",
				RelativePath: "src/echo",
				Protocol:     "invocations",
				IsDeployed:   true,
			},
		},
	}

	artifact := &azdext.Artifact{
		Kind: azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
		Metadata: map[string]string{
			"label": "Agent endpoint (invocations)",
			"note":  "static aka.ms link",
		},
	}

	augmentDeployNote(state, []*azdext.Artifact{artifact}, tmp, "")

	got := artifact.Metadata["note"]
	require.Contains(t, got, "static aka.ms link",
		"aka.ms fallback must survive when only lowercase readme.md exists on disk")
	require.NotContains(t, got, "see src/echo/README.md",
		"resolver must not emit a README pointer that does not match what is on disk")
}

// TestAugmentDeployNote_MultiServiceState_ScopedToDeployedService locks
// the deploy-hook contract that the rendered Next: block reflects only
// the service whose artifact note is being augmented. The hook applies
// filterServicesByName to the assembled state before invoking the
// resolver.
func TestAugmentDeployNote_MultiServiceState_ScopedToDeployedService(t *testing.T) {
	t.Parallel()

	state := &nextstep.State{
		Services: []nextstep.ServiceState{
			{Name: "alpha", RelativePath: "src/alpha", Protocol: "invocations", IsDeployed: true},
			{Name: "beta", RelativePath: "src/beta", Protocol: "invocations", IsDeployed: true},
		},
	}
	state.Services = filterServicesByName(state.Services, "alpha")

	artifact := &azdext.Artifact{
		Kind: azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
		Metadata: map[string]string{
			"label": "Agent endpoint (invocations)",
			"note":  "static aka.ms link",
		},
	}

	augmentDeployNote(state, []*azdext.Artifact{artifact}, "/tmp", "")

	got := artifact.Metadata["note"]
	require.NotContains(t, got, "beta",
		"other-service guidance must not leak into the deployed service's note")
	require.Contains(t, got, "Next:", "Next: block should be present for the deployed service")
}

// TestFilterServicesByName covers the helper used at the deploy-hook call site.
func TestFilterServicesByName(t *testing.T) {
	t.Parallel()

	services := []nextstep.ServiceState{
		{Name: "alpha"},
		{Name: "beta"},
		{Name: "gamma"},
	}

	require.Equal(t, []nextstep.ServiceState{{Name: "beta"}}, filterServicesByName(services, "beta"),
		"match returns single-element slice")
	require.Nil(t, filterServicesByName(services, "missing"),
		"no match returns nil  caller short-circuits on empty Services")
	require.Equal(t, services, filterServicesByName(services, ""),
		"empty name returns input unchanged (defensive)")
}

func TestValidatePythonBundledDeps_NoRequirements(t *testing.T) {
	dir := t.TempDir()
	// No requirements.txt — should pass
	err := validatePythonBundledDeps(dir)
	require.NoError(t, err)
}

func TestValidatePythonBundledDeps_EmptyRequirements(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte("# just a comment\n\n"), 0600))

	err := validatePythonBundledDeps(dir)
	require.NoError(t, err)
}

func TestValidatePythonBundledDeps_NoDepsInstalled(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte("azure-ai-agents>=1.0\n"), 0600))

	err := validatePythonBundledDeps(dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no installed packages were found")
}

func TestValidatePythonBundledDeps_TopLevelDistInfo(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte("azure-ai-agents>=1.0\n"), 0600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "azure_ai_agents-1.0.dist-info"), 0o750))

	err := validatePythonBundledDeps(dir)
	require.NoError(t, err)
}

func TestValidatePythonBundledDeps_SubdirDistInfo(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte("azure-ai-agents>=1.0\n"), 0600))
	// Installed into vendor/ subdir
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "vendor", "azure_ai_agents-1.0.dist-info"), 0o750))

	err := validatePythonBundledDeps(dir)
	require.NoError(t, err)
}

func TestValidatePythonBundledDeps_ErrorCodeCorrect(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte("some-package\n"), 0600))

	err := validatePythonBundledDeps(dir)
	require.Error(t, err)

	var localErr *azdext.LocalError
	require.True(t, errors.As(err, &localErr))
	require.Equal(t, exterrors.CodeBundledDepsNotFound, localErr.Code)
}

// endpointsTestEnvServer serves GetCurrent/GetValues for Endpoints() tests.
type endpointsTestEnvServer struct {
	azdext.UnimplementedEnvironmentServiceServer
	values map[string]string
}

func (s *endpointsTestEnvServer) GetCurrent(
	context.Context, *azdext.EmptyRequest,
) (*azdext.EnvironmentResponse, error) {
	return &azdext.EnvironmentResponse{Environment: &azdext.Environment{Name: "test-env"}}, nil
}

func (s *endpointsTestEnvServer) GetValues(
	context.Context, *azdext.GetEnvironmentRequest,
) (*azdext.KeyValueListResponse, error) {
	kvs := make([]*azdext.KeyValue, 0, len(s.values))
	for k, v := range s.values {
		kvs = append(kvs, &azdext.KeyValue{Key: k, Value: v})
	}
	return &azdext.KeyValueListResponse{KeyValues: kvs}, nil
}

func newEndpointsTestClient(
	t *testing.T, projectRoot string, envValues map[string]string,
) *azdext.AzdClient {
	t.Helper()
	client, _ := newEndpointsTestClientWithProjectServer(t, projectRoot, envValues)
	return client
}

func newEndpointsTestClientWithProjectServer(
	t *testing.T, projectRoot string, envValues map[string]string,
) (*azdext.AzdClient, *stubProjectServer) {
	t.Helper()

	srv := grpc.NewServer()
	projectServer := &stubProjectServer{
		project: &azdext.ProjectConfig{Path: projectRoot},
	}
	azdext.RegisterProjectServiceServer(srv, projectServer)
	azdext.RegisterEnvironmentServiceServer(srv, &endpointsTestEnvServer{values: envValues})

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})

	client, err := azdext.NewAzdClient(azdext.WithAddress(lis.Addr().String()))
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	return client, projectServer
}

// TestEndpoints_VoiceRootRef_ResolvesProjectRoot verifies Initialize resolves
// the project root before Endpoints validates a root-ref voice definition.
func TestEndpoints_VoiceRootRef_ResolvesProjectRoot(t *testing.T) {
	t.Parallel()

	projectRoot := t.TempDir()
	serviceDir := filepath.Join(projectRoot, "src", "voice")
	require.NoError(t, os.MkdirAll(serviceDir, 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(serviceDir, "agent.yaml"),
		[]byte("kind: prompt-voice\nname: my-voice\nmodel:\n  id: gpt-realtime\n"),
		0o600,
	))

	const endpoint = "wss://proj.services.ai.azure.com/api/projects/project/agents/my-voice/" +
		"endpoint/protocols/voice?api-version=v1"
	client, projectServer := newEndpointsTestClientWithProjectServer(t, projectRoot, map[string]string{
		"FOUNDRY_PROJECT_ENDPOINT": "https://proj.services.ai.azure.com/api/projects/project",
		"AGENT_VOICE_NAME":         "my-voice",
		"AGENT_VOICE_ENDPOINT":     endpoint,
		// Deliberately model a legacy persisted environment with no VERSION.
	})

	provider := &AgentServiceTargetProvider{azdClient: client}
	service := &azdext.ServiceConfig{
		Name: "voice", Host: foundryAgentHost, RelativePath: "src/voice",
		AdditionalProperties: mustStruct(t, map[string]any{"$ref": "src/voice/agent.yaml"}),
	}
	require.NoError(t, provider.Initialize(t.Context(), service))
	require.Equal(t, projectRoot, provider.projectPath)
	require.EqualValues(t, 1, projectServer.getCalls.Load())

	got, err := provider.Endpoints(t.Context(), service, nil)
	require.NoError(t, err)
	require.Equal(t, []string{endpoint}, got)
	require.EqualValues(t, 1, projectServer.getCalls.Load())
}

func TestEndpoints_GPTLiveUsesPersistedLiveEndpoint(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	const endpoint = "wss://proj.services.ai.azure.com/api/projects/project/agents/live/" +
		"endpoint/protocols/voice/live/sessions?api-version=v1"
	client := newEndpointsTestClient(t, projectRoot, map[string]string{
		"FOUNDRY_PROJECT_ENDPOINT": "https://proj.services.ai.azure.com/api/projects/project",
		"AGENT_LIVE_NAME":          "live",
		"AGENT_LIVE_VERSION":       "1",
		"AGENT_LIVE_ENDPOINT":      endpoint,
	})
	provider := &AgentServiceTargetProvider{azdClient: client}
	service := &azdext.ServiceConfig{
		Name: "live", Host: foundryAgentHost,
		AdditionalProperties: mustStruct(t, map[string]any{
			"kind": "voice", "name": "live", "subProtocol": "live",
			"modelType": "self_deployed", "model": map[string]any{"id": "gpt-live-1"},
		}),
	}
	require.NoError(t, provider.Initialize(t.Context(), service))
	got, err := provider.Endpoints(t.Context(), service, nil)
	require.NoError(t, err)
	require.Equal(t, []string{endpoint}, got)
}

func TestEndpoints_PromptRootRef_ValidatesConventionsBesideDefinition(t *testing.T) {
	t.Parallel()

	t.Run("conflicting skill versions are rejected", func(t *testing.T) {
		t.Parallel()

		projectRoot := t.TempDir()
		serviceDir := filepath.Join(projectRoot, "src", "prompt")
		definitionDir := filepath.Join(projectRoot, "definitions")
		require.NoError(t, os.MkdirAll(serviceDir, 0o750))
		require.NoError(t, os.MkdirAll(definitionDir, 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(definitionDir, "agent.yaml"),
			[]byte(
				"kind: prompt\nname: my-prompt\nmodel: gpt-4.1-mini\ninstructions: Help the user.\n"+
					"skills:\n  - name: invalid-skill\n    version: \"1\"\n  - name: invalid-skill\n    version: \"2\"\n",
			),
			0o600,
		))

		client := newEndpointsTestClient(t, projectRoot, map[string]string{
			"FOUNDRY_PROJECT_ENDPOINT": "https://proj.services.ai.azure.com",
			"AGENT_PROMPT_NAME":        "my-prompt",
			"AGENT_PROMPT_VERSION":     "1",
		})
		provider := &AgentServiceTargetProvider{azdClient: client}
		service := &azdext.ServiceConfig{
			Name: "prompt", Host: foundryAgentHost, RelativePath: "src/prompt",
			AdditionalProperties: mustStruct(t, map[string]any{"$ref": "definitions/agent.yaml"}),
		}

		require.NoError(t, provider.Initialize(t.Context(), service))
		require.False(t, serviceConfigHasRef(service))

		_, err := provider.Endpoints(t.Context(), service, nil)
		localErr, ok := errors.AsType[*azdext.LocalError](err)
		require.True(t, ok)
		require.Equal(t, exterrors.CodeInvalidAgentManifest, localErr.Code)
		require.ErrorContains(t, err, `conflicting authored versions "1" and "2"`)
	})

	t.Run("local skills folder is ignored", func(t *testing.T) {
		t.Parallel()

		projectRoot := t.TempDir()
		serviceDir := filepath.Join(projectRoot, "src", "prompt")
		definitionDir := filepath.Join(projectRoot, "definitions")
		skillDir := filepath.Join(definitionDir, "skills", "invalid-skill")
		require.NoError(t, os.MkdirAll(serviceDir, 0o750))
		require.NoError(t, os.MkdirAll(skillDir, 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(definitionDir, "agent.yaml"),
			[]byte("kind: prompt\nname: my-prompt\nmodel: gpt-4.1-mini\ninstructions: Help the user.\nskills:\n  - invalid-skill\n"),
			0o600,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(skillDir, "SKILL.md"),
			[]byte("---\nname: invalid-skill\n---\nMissing a description.\n"),
			0o600,
		))

		const projectEndpoint = "https://proj.services.ai.azure.com/api/projects/project"
		const endpoint = projectEndpoint + "/agents/my-prompt/endpoint/protocols/openai/responses?api-version=v1"
		client := newEndpointsTestClient(t, projectRoot, map[string]string{
			"FOUNDRY_PROJECT_ENDPOINT":             projectEndpoint,
			"AGENT_PROMPT_NAME":                    "my-prompt",
			"AGENT_PROMPT_VERSION":                 "1",
			"AGENT_PROMPT_ENDPOINT":                endpoint,
			"AGENT_PROMPT_PROJECT_ENDPOINT":        projectEndpoint,
			"AGENT_PROMPT_PROMPT_ENDPOINT_VERSION": promptEndpointSnapshotVersion,
		})
		provider := &AgentServiceTargetProvider{azdClient: client}
		service := &azdext.ServiceConfig{
			Name: "prompt", Host: foundryAgentHost, RelativePath: "src/prompt",
			AdditionalProperties: mustStruct(t, map[string]any{"$ref": "definitions/agent.yaml"}),
		}

		require.NoError(t, provider.Initialize(t.Context(), service))
		got, err := provider.Endpoints(t.Context(), service, nil)
		require.NoError(t, err)
		require.Equal(t, []string{endpoint}, got)
	})
}

func TestEndpoints_RootRefPreservesSiblingKindOverride(t *testing.T) {
	t.Parallel()

	projectRoot := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(projectRoot, "agent.yaml"),
		[]byte("kind: hosted\nname: hosted-agent\n"),
		0o600,
	))

	const projectEndpoint = "https://deployed.example/api/projects/project"
	const endpoint = projectEndpoint + "/openai/v1/responses"
	client := newEndpointsTestClient(t, projectRoot, map[string]string{
		"AGENT_PROMPT_ENDPOINT":                endpoint,
		"AGENT_PROMPT_PROJECT_ENDPOINT":        projectEndpoint,
		"AGENT_PROMPT_PROMPT_ENDPOINT_VERSION": promptEndpointSnapshotVersion,
		"AGENT_PROMPT_VERSION":                 "1",
	})
	service := &azdext.ServiceConfig{
		Name: "prompt", Host: foundryAgentHost, RelativePath: ".",
		AdditionalProperties: mustStruct(t, map[string]any{
			"$ref":         "agent.yaml",
			"kind":         "prompt",
			"name":         "prompt-agent",
			"model":        "gpt-5-mini",
			"instructions": "Be helpful.",
		}),
	}
	provider := &AgentServiceTargetProvider{azdClient: client}

	require.NoError(t, provider.Initialize(t.Context(), service))
	require.False(t, serviceConfigHasRef(service))

	got, err := provider.Endpoints(t.Context(), service, nil)
	require.NoError(t, err)
	require.Equal(t, []string{endpoint}, got)
}

func TestEndpointsRejectsAgentDefinitionPath(t *testing.T) {
	projectRoot := t.TempDir()
	overridePath := filepath.Join(projectRoot, "custom-voice.yaml")
	require.NoError(t, os.WriteFile(
		overridePath,
		[]byte("kind: prompt-voice\nname: my-voice\n"),
		0o600,
	))
	t.Setenv("AGENT_DEFINITION_PATH", overridePath)

	const endpoint = "https://proj.services.ai.azure.com/voice/my-voice"
	client := newEndpointsTestClient(t, projectRoot, map[string]string{
		"FOUNDRY_PROJECT_ENDPOINT": "https://proj.services.ai.azure.com",
		"AGENT_VOICE_NAME":         "my-voice",
		"AGENT_VOICE_ENDPOINT":     endpoint,
		// Deliberately model a legacy persisted environment with no VERSION.
	})

	provider := &AgentServiceTargetProvider{azdClient: client}

	_, err := provider.Endpoints(
		t.Context(),
		&azdext.ServiceConfig{Name: "voice", Host: foundryAgentHost, RelativePath: "src/voice"},
		nil,
	)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	require.Equal(t, exterrors.CodeUnsupportedAgentDefinitionPath, localErr.Code)
}

// resolution added for voice does not change hosted behavior: a hosted service
// (no voice manifest) with a lingering ENDPOINT but no VERSION must still
// surface the actionable missing-env-vars error.
func TestEndpoints_HostedMissingVersion_StillErrors(t *testing.T) {
	t.Parallel()

	projectRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, "src", "hosted"), 0o750))

	client := newEndpointsTestClient(t, projectRoot, map[string]string{
		"FOUNDRY_PROJECT_ENDPOINT": "https://proj.services.ai.azure.com",
		"AGENT_HOSTED_ENDPOINT":    "https://proj.services.ai.azure.com/agents/hosted",
		// no VERSION and no voice manifest -> must error, not fall through.
	})

	provider := &AgentServiceTargetProvider{azdClient: client}

	_, err := provider.Endpoints(
		t.Context(),
		&azdext.ServiceConfig{
			Name: "hosted", RelativePath: "src/hosted",
			AdditionalProperties: mustStruct(t, map[string]any{
				"kind": "hosted",
				"name": "hosted",
			}),
		},
		nil,
	)
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	require.Equal(t, exterrors.CodeMissingAgentEnvVars, localErr.Code)
}

func TestEndpoints_PromptUsesPersistedEndpointDespiteDefinitionChanges(t *testing.T) {
	t.Parallel()

	projectRoot := t.TempDir()
	client, projectServer := newEndpointsTestClientWithProjectServer(t, projectRoot, map[string]string{
		"AGENT_RAI_AGENT_NAME": "deployed-agent",
		"AGENT_RAI_AGENT_ENDPOINT": "https://deployed.example/api/projects/project/agents/deployed-agent/" +
			"endpoint/protocols/openai/responses?api-version=v1",
		"AGENT_RAI_AGENT_PROJECT_ENDPOINT":        "https://deployed.example/api/projects/project",
		"AGENT_RAI_AGENT_PROMPT_ENDPOINT_VERSION": promptEndpointSnapshotVersion,
		"AGENT_RAI_AGENT_VERSION":                 "3",
	})
	service := inlineAgentService(t, map[string]any{
		"kind":         "prompt",
		"name":         "locally-edited-agent",
		"model":        "gpt-5-mini",
		"instructions": "Be helpful.",
	})
	var versionLookups atomic.Int32
	provider := &AgentServiceTargetProvider{
		azdClient: client,
		promptAgentVersionResolver: func(
			context.Context, string, string, string,
		) (*agent_api.AgentVersionObject, error) {
			versionLookups.Add(1)
			return nil, errors.New("unexpected prompt version lookup")
		},
	}
	require.NoError(t, provider.Initialize(t.Context(), service))
	require.Empty(t, provider.projectPath)
	require.EqualValues(t, 0, projectServer.getCalls.Load())

	got, err := provider.Endpoints(t.Context(), service, nil)
	require.NoError(t, err)
	require.Equal(
		t,
		[]string{"https://deployed.example/api/projects/project/agents/deployed-agent/" +
			"endpoint/protocols/openai/responses?api-version=v1"},
		got,
	)
	require.Equal(t, projectRoot, provider.projectPath)
	require.EqualValues(t, 1, projectServer.getCalls.Load())
	require.EqualValues(t, 0, versionLookups.Load())
}

func TestEndpoints_PromptRepairsLegacyEndpointFromDeployedDefinition(t *testing.T) {
	t.Parallel()

	const projectEndpoint = "https://acct.services.ai.azure.com/api/projects/project"
	tests := []struct {
		name       string
		definition any
		want       string
	}{
		{
			name: "Microsoft Copilot endpoint is repaired",
			definition: map[string]any{
				"kind": "prompt",
				"harness": map[string]any{
					"type": agent_api.ManagedAgentHarnessMicrosoftCopilot,
				},
			},
			want: projectEndpoint + "/agents/deployed-agent/endpoint/protocols/openai/responses?api-version=v1",
		},
		{
			name: "legacy GitHub Copilot backend response is preserved",
			definition: map[string]any{
				"kind": "prompt",
				"harness": map[string]any{
					"type": agent_api.ManagedAgentHarnessGitHubCopilot,
				},
			},
			want: projectEndpoint + "/agents/deployed-agent/endpoint/protocols/openai/responses?api-version=v1",
		},
		{
			name:       "plain endpoint is preserved",
			definition: map[string]any{"kind": "prompt"},
			want:       projectEndpoint + "/openai/v1/responses",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			projectRoot := t.TempDir()
			client := newEndpointsTestClient(t, projectRoot, map[string]string{
				"AGENT_RAI_AGENT_NAME":             "deployed-agent",
				"AGENT_RAI_AGENT_ENDPOINT":         projectEndpoint + "/openai/v1/responses",
				"AGENT_RAI_AGENT_PROJECT_ENDPOINT": projectEndpoint,
				"AGENT_RAI_AGENT_VERSION":          "3",
			})
			service := inlineAgentService(t, map[string]any{
				"kind":         "prompt",
				"name":         "locally-edited-agent",
				"model":        "gpt-5-mini",
				"instructions": "Be helpful.",
			})
			var versionLookups atomic.Int32
			provider := &AgentServiceTargetProvider{
				azdClient: client,
				promptAgentVersionResolver: func(
					_ context.Context,
					gotProjectEndpoint, gotAgentName, gotAgentVersion string,
				) (*agent_api.AgentVersionObject, error) {
					versionLookups.Add(1)
					require.Equal(t, projectEndpoint, gotProjectEndpoint)
					require.Equal(t, "deployed-agent", gotAgentName)
					require.Equal(t, "3", gotAgentVersion)
					return &agent_api.AgentVersionObject{Definition: test.definition}, nil
				},
			}

			got, err := provider.Endpoints(t.Context(), service, nil)
			require.NoError(t, err)
			require.Equal(t, []string{test.want}, got)
			require.EqualValues(t, 1, versionLookups.Load())
			if test.name == "legacy GitHub Copilot backend response is preserved" {
				definition, ok := test.definition.(map[string]any)
				require.True(t, ok)
				harness, ok := definition["harness"].(map[string]any)
				require.True(t, ok)
				require.Equal(t, "github_copilot_preview", harness["type"])
			}
		})
	}
}

func TestEndpoints_PromptCurrentPlainSnapshotSkipsVersionLookup(t *testing.T) {
	t.Parallel()

	const projectEndpoint = "https://acct.services.ai.azure.com/api/projects/project"
	projectRoot := t.TempDir()
	client := newEndpointsTestClient(t, projectRoot, map[string]string{
		"AGENT_RAI_AGENT_NAME":                    "deployed-agent",
		"AGENT_RAI_AGENT_ENDPOINT":                projectEndpoint + "/openai/v1/responses",
		"AGENT_RAI_AGENT_PROJECT_ENDPOINT":        projectEndpoint,
		"AGENT_RAI_AGENT_PROMPT_ENDPOINT_VERSION": promptEndpointSnapshotVersion,
		"AGENT_RAI_AGENT_VERSION":                 "3",
	})
	service := inlineAgentService(t, map[string]any{
		"kind":         "prompt",
		"name":         "prompt-agent",
		"model":        "gpt-5-mini",
		"instructions": "Be helpful.",
	})
	var versionLookups atomic.Int32
	provider := &AgentServiceTargetProvider{
		azdClient: client,
		promptAgentVersionResolver: func(
			context.Context, string, string, string,
		) (*agent_api.AgentVersionObject, error) {
			versionLookups.Add(1)
			return nil, errors.New("unexpected prompt version lookup")
		},
	}

	got, err := provider.Endpoints(t.Context(), service, nil)
	require.NoError(t, err)
	require.Equal(t, []string{projectEndpoint + "/openai/v1/responses"}, got)
	require.EqualValues(t, 0, versionLookups.Load())
}

func TestEndpoints_PromptRequiresCompleteDeployment(t *testing.T) {
	tests := []struct {
		name    string
		values  map[string]string
		missing string
	}{
		{
			name: "missing endpoint",
			values: map[string]string{
				"AGENT_RAI_AGENT_VERSION": "3",
			},
			missing: "AGENT_RAI_AGENT_ENDPOINT",
		},
		{
			name: "missing version",
			values: map[string]string{
				"AGENT_RAI_AGENT_ENDPOINT": "https://deployed.example/responses",
			},
			missing: "AGENT_RAI_AGENT_VERSION",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			projectRoot := t.TempDir()
			client := newEndpointsTestClient(t, projectRoot, test.values)
			service := inlineAgentService(t, map[string]any{
				"kind":         "prompt",
				"name":         "prompt-agent",
				"model":        "gpt-5-mini",
				"instructions": "Be helpful.",
			})
			provider := &AgentServiceTargetProvider{azdClient: client}

			_, err := provider.Endpoints(t.Context(), service, nil)

			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			require.Equal(t, exterrors.CodeMissingAgentEnvVars, localErr.Code)
			require.Contains(t, localErr.Message, test.missing)
			require.Contains(t, localErr.Suggestion, "azd deploy")
		})
	}
}

func TestEndpointsRejectsCrossKindEndpointState(t *testing.T) {
	tests := []struct {
		name       string
		definition map[string]any
		values     map[string]string
		wantKind   string
	}{
		{
			name: "hosted endpoint is not prompt endpoint",
			definition: map[string]any{
				"kind":         "prompt",
				"name":         "prompt-agent",
				"model":        "gpt-5-mini",
				"instructions": "Be helpful.",
			},
			values: map[string]string{
				"AGENT_RAI_AGENT_NAME":             "hosted-agent",
				"AGENT_RAI_AGENT_ENDPOINT":         "https://acct.example/api/projects/project/agents/hosted/versions/1",
				"AGENT_RAI_AGENT_PROJECT_ENDPOINT": "https://acct.example/api/projects/project",
				"AGENT_RAI_AGENT_VERSION":          "1",
			},
			wantKind: "prompt",
		},
		{
			name: "prompt endpoint is not voice endpoint",
			definition: map[string]any{
				"kind":  "voice",
				"name":  "voice-agent",
				"model": map[string]any{"id": "gpt-realtime"},
			},
			values: map[string]string{
				"AGENT_RAI_AGENT_ENDPOINT": "https://acct.example/api/projects/project/openai/v1/responses",
			},
			wantKind: "voice",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			projectRoot := t.TempDir()
			client := newEndpointsTestClient(t, projectRoot, test.values)
			service := inlineAgentService(t, test.definition)
			provider := &AgentServiceTargetProvider{azdClient: client}

			_, err := provider.Endpoints(t.Context(), service, nil)

			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			require.Equal(t, exterrors.CodeMissingAgentEnvVars, localErr.Code)
			require.Contains(t, localErr.Message, test.wantKind+" agent endpoint")
			require.Contains(t, localErr.Suggestion, "azd deploy")
		})
	}
}

func TestResolvePromptAgentDeploymentEndpointClassifiesResolverError(t *testing.T) {
	const projectEndpoint = "https://acct.services.ai.azure.com/api/projects/project"
	envValues := map[string]string{
		"AGENT_RAI_AGENT_NAME":             "deployed-agent",
		"AGENT_RAI_AGENT_ENDPOINT":         projectEndpoint + "/openai/v1/responses",
		"AGENT_RAI_AGENT_PROJECT_ENDPOINT": projectEndpoint,
		"AGENT_RAI_AGENT_VERSION":          "3",
	}

	t.Run("structured error is preserved", func(t *testing.T) {
		structured := exterrors.Dependency("test_code", "test message", "test suggestion")
		_, err := ResolvePromptAgentDeploymentEndpoint(
			t.Context(),
			nil,
			envValues,
			"rai-agent",
			func(context.Context, string, string, string) (*agent_api.AgentVersionObject, error) {
				return nil, structured
			},
		)

		require.Same(t, structured, err)
	})

	t.Run("plain error gains operation context", func(t *testing.T) {
		_, err := ResolvePromptAgentDeploymentEndpoint(
			t.Context(),
			nil,
			envValues,
			"rai-agent",
			func(context.Context, string, string, string) (*agent_api.AgentVersionObject, error) {
				return nil, errors.New("resolver failed")
			},
		)

		localErr, ok := errors.AsType[*azdext.LocalError](err)
		require.True(t, ok)
		require.Equal(t, azdext.LocalErrorCategoryInternal, localErr.Category)
		require.Contains(t, localErr.Message, `resolving the deployed prompt endpoint for agent "deployed-agent" version "3"`)
		require.Contains(t, localErr.Message, "resolver failed")
	})
}

func TestEndpoints_VoiceDoesNotRequireHostedEnvironmentValues(t *testing.T) {
	t.Parallel()

	projectRoot := t.TempDir()
	client := newEndpointsTestClient(t, projectRoot, map[string]string{})
	service := inlineAgentService(t, map[string]any{
		"kind":  "voice",
		"name":  "voice-agent",
		"model": map[string]any{"id": "gpt-realtime"},
	})
	provider := &AgentServiceTargetProvider{azdClient: client}

	_, err := provider.Endpoints(t.Context(), service, nil)

	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	require.Equal(t, exterrors.CodeMissingAgentEnvVars, localErr.Code)
	require.Contains(t, localErr.Message, "AGENT_RAI_AGENT_ENDPOINT")
	require.NotContains(t, localErr.Message, "FOUNDRY_PROJECT_ENDPOINT")
	require.NotContains(t, localErr.Message, "VERSION")
}

func TestEndpoints_RejectsWorkflowDefinition(t *testing.T) {
	t.Parallel()

	projectRoot := t.TempDir()
	client := newEndpointsTestClient(t, projectRoot, map[string]string{})
	service := inlineAgentService(t, map[string]any{
		"kind": "workflow",
		"name": "workflow-agent",
	})
	provider := &AgentServiceTargetProvider{azdClient: client}

	_, err := provider.Endpoints(t.Context(), service, nil)

	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	require.Equal(t, exterrors.CodeUnsupportedAgentKind, localErr.Code)
	require.Contains(t, localErr.Message, "unsupported kind")
	require.Contains(t, localErr.Suggestion, "set kind")
	require.NotContains(t, localErr.Message, "FOUNDRY_PROJECT_ENDPOINT")
	require.NotContains(t, localErr.Message, "VERSION")
}
