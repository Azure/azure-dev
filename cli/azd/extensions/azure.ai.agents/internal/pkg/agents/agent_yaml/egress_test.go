// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package agent_yaml

import (
	"encoding/json"
	"strings"
	"testing"

	"azureaiagent/internal/pkg/agents/agent_api"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func testEgressPolicy(t *testing.T) *HostedEgressPolicy {
	t.Helper()
	var policy HostedEgressPolicy
	require.NoError(t, json.Unmarshal([]byte(`{"credentialRules":[{
		"name":"storage","type":"entra","identity":"agent","mode":"mask",
		"resource":"https://storage.azure.com","destinations":[{"inject":false,
		"match":[{"host":"example.blob.core.windows.net","path":"/reports/*","methods":["GET"]}],
		"headers":[{"name":"Authorization","type":"bearer"}]}]}]}`), &policy))
	return &policy
}

func TestTokenProtectionMapping(t *testing.T) {
	for _, code := range []bool{false, true} {
		t.Run(map[bool]string{false: "image", true: "code"}[code], func(t *testing.T) {
			agent := ContainerAgent{
				Kind: AgentKindHosted, Name: "protected-agent",
				Image: "registry.example/agent:v1", EgressPolicy: testEgressPolicy(t),
				Protocols: []ProtocolVersionRecord{{Protocol: "responses", Version: "2.0.0"}},
			}
			if code {
				agent.CodeConfiguration = &CodeConfiguration{Runtime: "python_3_12", EntryPoint: "main.py"}
			}
			request, err := CreateHostedAgentAPIRequest(agent, nil)
			require.NoError(t, err)
			definition, ok := request.Definition.(agent_api.HostedAgentDefinition)
			require.True(t, ok)
			require.Equal(t, agent.EgressPolicy.CredentialRules, definition.EgressPolicy.CredentialRules)
			encoded, err := json.Marshal(definition)
			require.NoError(t, err)
			require.Contains(t, string(encoded), `"egress_policy":{"credential_rules"`)
			require.Contains(t, string(encoded), `"inject":false`)
			require.NotContains(t, string(encoded), "credentialRules")
			var readBack agent_api.HostedAgentDefinition
			require.NoError(t, json.Unmarshal(encoded, &readBack))
			require.Equal(t, definition.EgressPolicy, readBack.EgressPolicy)
			agent.EgressPolicy = nil
			request, err = CreateHostedAgentAPIRequest(agent, nil)
			require.NoError(t, err)
			encoded, err = json.Marshal(request)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), "egress_policy")
		})
	}
}

func TestTokenProtectionRejectsInlineEnforcementMode(t *testing.T) {
	for _, value := range []string{`"audit"`, `"enforced"`, `""`, `null`, `false`} {
		for _, key := range []string{"mode", "Mode"} {
			data := []byte(`{"` + key + `":` + value + `,"credentialRules":[]}`)
			var policy HostedEgressPolicy
			require.ErrorContains(t, json.Unmarshal(data, &policy), agent_api.InlineEgressModeUnsupportedMessage)
			require.ErrorContains(t, yaml.Unmarshal(data, &policy), agent_api.InlineEgressModeUnsupportedMessage)
		}
	}
}

func TestTokenProtectionEmptyRulesPreserveBaseline(t *testing.T) {
	for _, raw := range []string{`{}`, `{"credentialRules":[]}`} {
		t.Run(raw, func(t *testing.T) {
			var policy HostedEgressPolicy
			require.NoError(t, json.Unmarshal([]byte(raw), &policy))
			agent := ContainerAgent{
				Kind: AgentKindHosted, Name: "baseline",
				Image: "registry.example/agent:v1", EgressPolicy: &policy,
				Protocols: []ProtocolVersionRecord{{Protocol: "responses", Version: "1.0.0"}},
			}
			request, err := CreateHostedAgentAPIRequest(agent, nil)
			require.NoError(t, err)
			definition, ok := request.Definition.(agent_api.HostedAgentDefinition)
			require.True(t, ok)
			require.Nil(t, definition.EgressPolicy)
		})
	}
}

func TestTokenProtectionValidation(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*HostedEgressPolicy)
		want string
	}{
		{"valid", func(*HostedEgressPolicy) {}, ""},
		{"empty", func(p *HostedEgressPolicy) { p.CredentialRules = nil }, ""},
		{"too many rules", func(p *HostedEgressPolicy) {
			p.CredentialRules = make([]agent_api.CredentialRule, 51)
		}, "at most 50"},
		{"user", func(p *HostedEgressPolicy) { p.CredentialRules[0].Identity = "agent_on_behalf_of_user" }, "identity"},
		{"connection", func(p *HostedEgressPolicy) { p.CredentialRules[0].Type = "connection" }, "type"},
		{"resource", func(p *HostedEgressPolicy) { p.CredentialRules[0].Resource = "" }, "resource"},
		{"missing mode", func(p *HostedEgressPolicy) { p.CredentialRules[0].Mode = "" }, "mode"},
		{"destinations", func(p *HostedEgressPolicy) { p.CredentialRules[0].Destinations = nil }, "destinations"},
		{"match", func(p *HostedEgressPolicy) { p.CredentialRules[0].Destinations[0].Match = nil }, "match"},
		{"empty headers", func(p *HostedEgressPolicy) {
			p.CredentialRules[0].Destinations[0].Headers = []agent_api.CredentialHeader{}
		}, "headers"},
		{"empty methods", func(p *HostedEgressPolicy) {
			p.CredentialRules[0].Destinations[0].Match[0].Methods = []string{}
		}, "methods"},
		{"invalid header", func(p *HostedEgressPolicy) {
			p.CredentialRules[0].Destinations[0].Headers[0].Type = "raw"
			p.CredentialRules[0].Destinations[0].Headers[0].Format = "missing-placeholder"
		}, "raw"},
		{"raw header", func(p *HostedEgressPolicy) {
			p.CredentialRules[0].Destinations[0].Headers[0] = agent_api.CredentialHeader{
				Name: "X-Token", Type: "raw", Format: "token {0}",
			}
		}, ""},
		{"default header", func(p *HostedEgressPolicy) {
			p.CredentialRules[0].Destinations[0].Headers[0] = agent_api.CredentialHeader{
				Type: "raw",
			}
		}, ""},
		{"default custom header format", func(p *HostedEgressPolicy) {
			p.CredentialRules[0].Destinations[0].Headers[0] = agent_api.CredentialHeader{Name: "x-api-token"}
		}, ""},
		{"unsupported basic", func(p *HostedEgressPolicy) {
			p.CredentialRules[0].Destinations[0].Headers[0].Type = "basic"
		}, "bearer or raw"},
		{"host", func(p *HostedEgressPolicy) { p.CredentialRules[0].Destinations[0].Match[0].Host = "" }, "host"},
		{"real", func(p *HostedEgressPolicy) {
			p.CredentialRules[0].Mode = "real"
			p.CredentialRules[0].Destinations = nil
		}, ""},
		{"real needs inject", func(p *HostedEgressPolicy) { p.CredentialRules[0].Mode = "real" }, "inject"},
		{"wildcard", func(p *HostedEgressPolicy) {
			p.CredentialRules[0].Type = "entra_wildcard"
			p.CredentialRules[0].Resource = ""
		}, ""},
		{"wildcard inject", func(p *HostedEgressPolicy) {
			p.CredentialRules[0].Type = "entra_wildcard"
			p.CredentialRules[0].Resource = ""
			p.CredentialRules[0].Destinations[0].Inject = new(true)
		}, "inject"},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy := testEgressPolicy(t)
			test.edit(policy)
			err := validateEgressPolicy(policy, nil)
			if test.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.want)
			}
		})
	}
	for _, version := range []string{"1.0.0", "", "2", "garbage", "1.99.0"} {
		require.ErrorContains(t, validateEgressPolicy(testEgressPolicy(t),
			[]ProtocolVersionRecord{{Version: version}}), "2.0.0")
	}
	for _, version := range []string{"2.0.0", "2.1.0", "10.0.0"} {
		require.NoError(t, validateEgressPolicy(testEgressPolicy(t), []ProtocolVersionRecord{{Version: version}}))
	}
}

func TestTokenProtectionRejectsUnknownFields(t *testing.T) {
	for _, key := range []string{"metadata", "env", "environmentVariables"} {
		require.NoError(t, ValidateEgressProperties(map[string]any{
			"kind": "hosted", key: map[string]any{"credentialRules": "external-policy", "CREDENTIAL_RULES": "value"},
		}))
	}
	for _, raw := range []string{
		`{"credential_rules":[]}`,
		`{"credentialRules":[],"credentialrules":[]}`,
		`{"credentialRules":[{"destinations":[{"match":[{"Path":""}]}]}]}`,
		`{"credentialRules":[{"name":"a","scopes":["User.Read"]}]}`,
		`{"credentialRules":[{"destinations":[{"injet":true}]}]}`,
		`{"credentialRules":[{"destinations":[{"match":[{"hosts":"example.com"}]}]}]}`,
	} {
		var policy HostedEgressPolicy
		require.ErrorContains(t, json.Unmarshal([]byte(raw), &policy), "unknown field")
	}
	for _, raw := range []string{
		`{"credentialRules":null}`,
		`{"credentialRules":[null]}`,
		`{"credentialRules":[{"destinations":[{"inject":null}]}]}`,
		`{"credentialRules":[{"destinations":[{"match":[{"methods":null}]}]}]}`,
	} {
		var policy HostedEgressPolicy
		require.ErrorContains(t, json.Unmarshal([]byte(raw), &policy), "must not be null")
	}
	var emptyPath HostedEgressPolicy
	require.ErrorContains(t, json.Unmarshal([]byte(
		`{"credentialRules":[{"destinations":[{"match":[{"host":"example.com","path":""}]}]}]}`),
		&emptyPath), "path must not be empty")
	var emptyMode HostedEgressPolicy
	require.ErrorContains(t, json.Unmarshal([]byte(`{"mode":""}`), &emptyMode), "configure enforcement in the RAI policy")
	for _, kind := range []string{"prompt", "voice", "workflow"} {
		raw := "kind: " + kind + "\nname: test-agent\negressPolicy:\n  credentialRules: []\n"
		require.ErrorContains(t, ValidateAgentDefinition([]byte(raw)), "only supported on hosted")
		for _, key := range []string{"EgressPolicy", "egresspolicy", "EGRESS_POLICY"} {
			require.ErrorContains(t, ValidateAgentDefinition([]byte(
				"kind: "+kind+"\nname: test-agent\n"+key+": {}\n")), "use egressPolicy")
		}
	}
	raw := "kind: hosted\nname: test-agent\negress_policy: {}\n"
	require.ErrorContains(t, ValidateAgentDefinition([]byte(raw)), "use egressPolicy")
	policy := testEgressPolicy(t)
	data, err := json.Marshal(policy)
	require.NoError(t, err)
	// Raw validation covers the complete nested object before typed conversion.
	require.NoError(t, ValidateAgentDefinition([]byte(
		"kind: hosted\nname: test-agent\negressPolicy: "+string(data)+"\n")))
	require.ErrorContains(t, ValidateAgentDefinition([]byte(strings.ReplaceAll(
		"kind: hosted\nname: test-agent\negressPolicy: "+string(data)+"\n", "\"inject\"", "\"injet\""))), "field")
}

func TestTokenProtectionMatchLimits(t *testing.T) {
	for _, length := range []int{2048, 2049} {
		policy := testEgressPolicy(t)
		policy.CredentialRules[0].Destinations[0].Match[0].Path = strings.Repeat("x", length)
		err := validateEgressPolicy(policy, nil)
		if length == 2048 {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "2048")
		}
	}
	policy := testEgressPolicy(t)
	rule := policy.CredentialRules[0]
	destination := rule.Destinations[0]
	destination.Match = nil
	for range 10 {
		destination.Match = append(destination.Match, agent_api.CredentialMatch{Host: "example.com"})
	}
	rule.Destinations = nil
	for range 5 {
		rule.Destinations = append(rule.Destinations, destination)
	}
	second := rule
	second.Name = "second"
	policy.CredentialRules = []agent_api.CredentialRule{rule, second}
	require.NoError(t, validateEgressPolicy(policy, nil)) // 100 matches
	third := rule
	third.Name = "third"
	third.Destinations = []agent_api.CredentialDestination{{Match: []agent_api.CredentialMatch{{Host: "third.example"}}}}
	policy.CredentialRules = append(policy.CredentialRules, third)
	require.ErrorContains(t, validateEgressPolicy(policy, nil), "100 matches")
	policy.CredentialRules = []agent_api.CredentialRule{rule}
	policy.CredentialRules[0].Destinations = append(rule.Destinations, destination)
	require.ErrorContains(t, validateEgressPolicy(policy, nil), "1-5")
}
