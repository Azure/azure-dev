// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/pkg/agents/agent_api"
	"azureaiagent/internal/pkg/agents/agent_yaml"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/foundry"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestTokenProtectionDefinitionRoundTrip(t *testing.T) {
	agent := sampleContainerAgent()
	agent.EgressPolicy = &agent_yaml.HostedEgressPolicy{CredentialRules: []agent_api.CredentialRule{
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

func TestTokenProtectionRemovedModeMigration(t *testing.T) {
	for _, mode := range []any{"audit", "enforced", "", nil, false} {
		for _, source := range []string{"inline", "root", "overridden-root"} {
			t.Run(fmt.Sprintf("%s/%v", source, mode), func(t *testing.T) {
				root := t.TempDir()
				values := map[string]any{"kind": "hosted", "name": "test-agent",
					"egressPolicy": map[string]any{"mode": mode, "credentialRules": []any{}}}
				if source != "inline" {
					data, err := json.Marshal(values)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(root, "agent.yaml"), data, 0o600))
					values = map[string]any{"$ref": "./agent.yaml"}
					if source == "overridden-root" {
						values["egressPolicy"] = map[string]any{"credentialRules": []any{}}
					}
				}
				svc := &azdext.ServiceConfig{Name: "test-agent", Host: "azure.ai.agent", AdditionalProperties: mustStruct(t, values)}
				_, err := ValidateAgentServiceDefinition(svc, root)
				require.ErrorContains(t, err, agent_api.InlineEgressModeUnsupportedMessage)
				_, _, _, err = LoadHostedAgentDefinition(svc, root)
				require.ErrorContains(t, err, agent_api.InlineEgressModeUnsupportedMessage)
			})
		}
		for name, schema := range tokenProtectionSchemas(t) {
			require.Error(t, schema.Validate(map[string]any{"kind": "hosted", "name": "test-agent",
				"egressPolicy": map[string]any{"mode": mode}}), name)
		}
	}
}

func TestTokenProtectionRemovedModeReferenceLimit(t *testing.T) {
	for _, count := range []int{32, 33} {
		root := t.TempDir()
		for i := 1; i <= count; i++ {
			contents := "egressPolicy:\n  mode: audit\n"
			if i < count {
				contents = fmt.Sprintf("$ref: ./settings%d.yaml\n", i+1)
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("settings%d.yaml", i)),
				[]byte(contents), 0o600))
		}
		values := map[string]any{"kind": "hosted", "name": "test-agent", "$ref": "./settings1.yaml",
			"egressPolicy": map[string]any{"credentialRules": []any{}}}
		err := validateEgressReferenceChain(values, root, "test-agent")
		if count == 32 {
			require.ErrorContains(t, err, agent_api.InlineEgressModeUnsupportedMessage)
		} else {
			require.NoError(t, err, "preflight must not follow the unsupported 33rd reference")
		}
	}
}

func TestTokenProtectionRemovedModeMixedYAMLKeys(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "agent.yaml"),
		[]byte("kind: hosted\nname: test-agent\negressPolicy: {mode: audit, 1: legacy}\n"), 0o600))
	svc := &azdext.ServiceConfig{Name: "test-agent", Host: "azure.ai.agent", AdditionalProperties: mustStruct(t,
		map[string]any{"$ref": "./agent.yaml", "egressPolicy": map[string]any{"credentialRules": []any{}}})}
	_, err := ValidateAgentServiceDefinition(svc, root)
	require.ErrorContains(t, err, agent_api.InlineEgressModeUnsupportedMessage)
}

func TestTokenProtectionRemovedModeMixedRootKeys(t *testing.T) {
	for _, mode := range []string{"audit", "enforced", "''", "null"} {
		for _, chained := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/chain=%t", mode, chained), func(t *testing.T) {
				root := t.TempDir()
				contents := "1: legacy\nkind: hosted\nname: test-agent\negressPolicy:\n  mode: " + mode + "\n"
				require.NoError(t, os.WriteFile(filepath.Join(root, "agent.yaml"), []byte(contents), 0o600))
				ref := "./agent.yaml"
				if chained {
					require.NoError(t, os.WriteFile(filepath.Join(root, "settings.yaml"),
						[]byte("1: legacy\n$ref: ./agent.yaml\n"), 0o600))
					ref = "./settings.yaml"
				}
				values := map[string]any{"$ref": ref, "egressPolicy": map[string]any{"credentialRules": []any{}}}
				// Prove the published resolver accepts this root document and the
				// overlay would otherwise erase the authored enforcement setting.
				resolved, err := foundry.ResolveFileRefs(values, root)
				require.NoError(t, err)
				require.NotContains(t, resolved["egressPolicy"], "mode")
				svc := &azdext.ServiceConfig{Name: "test-agent", Host: "azure.ai.agent", AdditionalProperties: mustStruct(t, values)}
				_, err = ValidateAgentServiceDefinition(svc, root)
				require.ErrorContains(t, err, agent_api.InlineEgressModeUnsupportedMessage)
				local, ok := errors.AsType[*azdext.LocalError](err)
				require.True(t, ok)
				require.Contains(t, local.Message, `agent service "test-agent"`)
				require.Contains(t, local.Message, fmt.Sprintf("%q", filepath.Join(root, "agent.yaml")))
				_, _, _, err = LoadHostedAgentDefinition(svc, root)
				require.ErrorContains(t, err, agent_api.InlineEgressModeUnsupportedMessage)
				actual, err := os.ReadFile(filepath.Join(root, "agent.yaml"))
				require.NoError(t, err)
				require.Equal(t, contents, string(actual))
			})
		}
	}
}

func TestTokenProtectionMixedRootWithoutModeStillLoads(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "agent.yaml"),
		[]byte("1: legacy\nkind: hosted\nname: test-agent\negressPolicy:\n  credentialRules: []\n"), 0o600))
	svc := &azdext.ServiceConfig{Name: "test-agent", Host: "azure.ai.agent", AdditionalProperties: mustStruct(t,
		map[string]any{"$ref": "./agent.yaml", "egressPolicy": map[string]any{"credentialRules": []any{}}})}
	agent, hosted, _, err := LoadHostedAgentDefinition(svc, root)
	require.NoError(t, err)
	require.True(t, hosted)
	require.Equal(t, "test-agent", agent.Name)
	require.NotNil(t, agent.EgressPolicy)
	require.Empty(t, agent.EgressPolicy.CredentialRules)
}

func TestTokenProtectionSchemaRejectsModeReferenceOverlay(t *testing.T) {
	for _, mode := range []any{"audit", "enforced", "", nil} {
		for name, schema := range tokenProtectionSchemas(t) {
			require.Error(t, schema.Validate(map[string]any{"$ref": "./agent.yaml",
				"egressPolicy": map[string]any{"mode": mode}}), name)
		}
	}
}

func TestTokenProtectionReferencedFragment(t *testing.T) {
	root := t.TempDir()
	fragment := []byte(`egressPolicy:
  credentialRules:
    - name: storage
      type: entra
      identity: agent
      mode: real
      resource: https://storage.azure.com
`)
	require.NoError(t, os.WriteFile(filepath.Join(root, "settings.yaml"), fragment, 0o600))
	for _, kind := range []string{"hosted", "prompt", "voice"} {
		t.Run(kind, func(t *testing.T) {
			svc := &azdext.ServiceConfig{Name: "test-agent", Host: "azure.ai.agent", AdditionalProperties: mustStruct(t,
				map[string]any{"kind": kind, "name": "test-agent", "$ref": "./settings.yaml"})}
			usesRef, err := AgentDefinitionUsesFileRef(svc, root)
			require.NoError(t, err) // Provenance is not effective-definition validation.
			require.False(t, usesRef)
			agent, hosted, _, err := LoadHostedAgentDefinition(svc, root)
			if kind == "hosted" {
				require.NoError(t, err)
				require.True(t, hosted)
				require.Equal(t, "storage", agent.EgressPolicy.CredentialRules[0].Name)
			} else {
				require.ErrorContains(t, err, "only supported on hosted")
			}
		})
	}
	actual, err := os.ReadFile(filepath.Join(root, "settings.yaml"))
	require.NoError(t, err)
	require.Equal(t, fragment, actual)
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

func TestTokenProtectionRejectsMisplacedRules(t *testing.T) {
	schemas := tokenProtectionSchemas(t)
	for _, key := range []string{"credentialRules", "credential_rules", "CredentialRules", "CREDENTIAL_RULES"} {
		for _, kind := range []string{"hosted", "prompt", "voice"} {
			t.Run(kind+"/"+key, func(t *testing.T) {
				svc := &azdext.ServiceConfig{Name: "test-agent", Host: "azure.ai.agent", AdditionalProperties: mustStruct(t,
					map[string]any{"kind": kind, "name": "test-agent", key: []any{}})}
				_, err := ValidateAgentServiceDefinition(svc, t.TempDir())
				require.ErrorContains(t, err, "egressPolicy.credentialRules")
				if kind == "hosted" && (key == "credentialRules" || key == "credential_rules") {
					for name, schema := range schemas {
						require.Error(t, schema.Validate(svc.AdditionalProperties.AsMap()), name)
					}
				}
				_, _, _, _, err = AgentDefinitionFromService(svc)
				require.ErrorContains(t, err, "egressPolicy.credentialRules")
			})
		}
	}
}

func TestTokenProtectionRejectsMisspelledPolicyBlock(t *testing.T) {
	for _, source := range []string{"inline", "root-ref"} {
		t.Run(source, func(t *testing.T) {
			root := t.TempDir()
			values := map[string]any{"kind": "hosted", "name": "test-agent",
				"egressPolciy": map[string]any{"credentialRules": []any{}}}
			if source == "root-ref" {
				data, err := json.Marshal(values)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(root, "agent.json"), data, 0o600))
				values = map[string]any{"$ref": "./agent.json"}
			}
			svc := &azdext.ServiceConfig{Name: "test-agent", Host: "azure.ai.agent", AdditionalProperties: mustStruct(t, values)}
			_, err := ValidateAgentServiceDefinition(svc, root)
			require.ErrorContains(t, err, "egressPolicy.credentialRules")
		})
	}
}

func TestTokenProtectionRejectsNestedReferencesBeforeExpansion(t *testing.T) {
	for _, policy := range []map[string]any{
		{"$ref": "./policy.yaml"},
		{"$ref": "./policy.yaml", "credentialRules": []any{}},
		{"credentialRules": []any{map[string]any{"$ref": "./rule.yaml"}}},
	} {
		for _, source := range []string{"inline", "root", "chain"} {
			t.Run(source, func(t *testing.T) {
				root := t.TempDir()
				props := map[string]any{"kind": "hosted", "name": "test-agent", "egressPolicy": policy}
				if source != "inline" {
					data, err := json.Marshal(props)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(root, "agent.json"), data, 0o600))
					props = map[string]any{"$ref": "./agent.json", "egressPolicy": map[string]any{"credentialRules": []any{}}}
					if source == "chain" {
						require.NoError(t, os.WriteFile(filepath.Join(root, "settings.yaml"),
							[]byte("$ref: ./agent.json\n"), 0o600))
						props["$ref"] = "./settings.yaml"
					}
				}
				svc := &azdext.ServiceConfig{Name: "test-agent", Host: "azure.ai.agent", AdditionalProperties: mustStruct(t, props)}
				_, err := ValidateAgentServiceDefinition(svc, root)
				require.ErrorContains(t, err, "file references inside egressPolicy are not supported")
				_, _, _, err = LoadHostedAgentDefinition(svc, root)
				require.ErrorContains(t, err, "file references inside egressPolicy are not supported")
			})
		}
	}
}

func TestInitializeRejectsNestedEgressReferencesRegardlessOfFileExistence(t *testing.T) {
	t.Setenv("AGENT_DEFINITION_PATH", "")
	for _, exists := range []bool{false, true} {
		for _, rule := range []bool{false, true} {
			t.Run(fmt.Sprintf("exists=%t/rule=%t", exists, rule), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "fragment.yaml")
				if exists {
					require.NoError(t, os.WriteFile(path, []byte("credentialRules: []\n"), 0o600))
				}
				policy := map[string]any{"$ref": path}
				if rule {
					policy = map[string]any{"credentialRules": []any{map[string]any{"$ref": path}}}
				}
				service := &azdext.ServiceConfig{Name: "test-agent", Host: foundryAgentHost,
					AdditionalProperties: mustStruct(t, map[string]any{"kind": "hosted", "egressPolicy": policy})}
				before := proto.CloneOf(service)
				// No client: initialization must reject the shape without resolving
				// files, reading environment state, or authenticating.
				provider := &AgentServiceTargetProvider{}
				err := provider.Initialize(t.Context(), service)
				require.ErrorContains(t, err, "file references inside egressPolicy are not supported")
				local, ok := errors.AsType[*azdext.LocalError](err)
				require.True(t, ok)
				require.Equal(t, exterrors.CodeInvalidAgentManifest, local.Code)
				require.Contains(t, local.Message, `agent service "test-agent"`)
				require.Contains(t, local.Suggestion, "service-root")
				require.True(t, proto.Equal(before, service))
				require.Empty(t, provider.projectPath)
				require.Nil(t, provider.credential)
			})
		}
	}
}

func TestTokenProtectionReferencePreflightPathParity(t *testing.T) {
	for _, form := range []string{"padded", "absolute", "parent", "extensionless", "chained", "local-scheme-segment"} {
		t.Run(form, func(t *testing.T) {
			if form == "local-scheme-segment" && runtime.GOOS == "windows" {
				t.Skip("Windows filenames cannot contain a colon")
			}
			parent := t.TempDir()
			root := filepath.Join(parent, "project")
			require.NoError(t, os.Mkdir(root, 0o750))
			path := filepath.Join(root, "agent.yaml")
			ref := " agent.yaml "
			switch form {
			case "absolute":
				ref = path
			case "parent":
				path = filepath.Join(parent, "agent.yaml")
				ref = "../agent.yaml"
			case "extensionless", "chained":
				path = filepath.Join(root, "agent")
				ref = "agent"
			case "local-scheme-segment":
				require.NoError(t, os.Mkdir(filepath.Join(root, "config:"), 0o750))
				path = filepath.Join(root, "config:", "agent.yaml")
				ref = "./config://agent.yaml"
			}
			require.NoError(t, os.WriteFile(path, []byte("kind: hosted\nname: test-agent\n"+
				"egressPolicy:\n  $ref: ./policy.yaml\n  credentialRules: []\n"), 0o600))
			if form == "chained" {
				require.NoError(t, os.WriteFile(filepath.Join(root, "entry.yaml"),
					[]byte("$ref: ' agent '\n"), 0o600))
				ref = "entry.yaml"
			}
			svc := &azdext.ServiceConfig{Name: "test-agent", Host: "azure.ai.agent", AdditionalProperties: mustStruct(t,
				map[string]any{"$ref": ref, "egressPolicy": map[string]any{"credentialRules": []any{}}})}
			_, err := ValidateAgentServiceDefinition(svc, root)
			require.ErrorContains(t, err, "file references inside egressPolicy are not supported")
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
	for schemaName, schema := range tokenProtectionSchemas(t) {
		t.Run(schemaName, func(t *testing.T) {
			for _, kind := range []string{"hosted", "prompt", "voice"} {
				if kind == "voice" && schemaName == "Agent.json" {
					continue // This schema has no Voice definition; runtime guards are tested separately.
				}
				value := map[string]any{"kind": kind, "name": "test-agent"}
				if kind == "prompt" {
					value["instructions"] = "Help"
					if schemaName == "azure.ai.agent.json" {
						value["model"] = "gpt-4.1"
					}
				}
				if kind == "voice" {
					value["modelType"] = "managed"
					value["model"] = map[string]any{"id": "gpt-realtime"}
				}
				require.NoError(t, schema.Validate(value), "baseline %s/%s", schemaName, kind)
				value["egressPolicy"] = map[string]any{"credentialRules": []any{
					map[string]any{"name": "storage", "type": "entra", "identity": "agent",
						"mode": "real", "resource": "https://storage.azure.com"},
				}}
				if kind == "hosted" {
					require.NoError(t, schema.Validate(value))
				} else {
					require.Error(t, schema.Validate(value))
				}
			}
		})
	}
}

func tokenProtectionSchemas(t *testing.T) map[string]*jsonschema.Schema {
	t.Helper()
	compiler := jsonschema.NewCompiler()
	const base = "https://raw.githubusercontent.com/Azure/azure-dev/main/" +
		"cli/azd/extensions/azure.ai.agents/schemas/"
	for _, name := range []string{"Agent.json", "FileRef.json", "azure.ai.agent.json"} {
		raw, err := os.ReadFile(filepath.Join(extensionRoot(t), "schemas", name))
		require.NoError(t, err)
		var resource map[string]any
		require.NoError(t, json.Unmarshal(raw, &resource))
		require.NoError(t, compiler.AddResource(base+name, resource))
	}
	result := map[string]*jsonschema.Schema{}
	for _, name := range []string{"Agent.json", "azure.ai.agent.json"} {
		schema, err := compiler.Compile(base + name)
		require.NoError(t, err)
		result[name] = schema
	}
	return result
}

func TestTokenProtectionStructuredValidation(t *testing.T) {
	for _, ref := range []bool{false, true} {
		root := t.TempDir()
		props := mustStruct(t, map[string]any{"kind": "hosted", "name": "invalid", "egressPolicy": map[string]any{"mode": ""}})
		if ref {
			require.NoError(t, os.WriteFile(filepath.Join(root, "agent.yaml"),
				[]byte("kind: hosted\nname: invalid\negressPolicy:\n  mode: ''\n"), 0o600))
			props = mustStruct(t, map[string]any{"$ref": "./agent.yaml"})
		}
		_, _, _, err := LoadHostedAgentDefinition(&azdext.ServiceConfig{
			Name: "invalid", Host: "azure.ai.agent", AdditionalProperties: props,
		}, root)
		var local *azdext.LocalError
		require.True(t, errors.As(err, &local))
		require.Equal(t, exterrors.CodeInvalidAgentManifest, local.Code)
		require.NotEmpty(t, local.Suggestion)
	}
}

func TestTokenProtectionSchemaCombinations(t *testing.T) {
	schemas := tokenProtectionSchemas(t)
	for _, test := range []struct {
		policy string
		valid  bool
	}{
		{`{"credentialRules":[{"name":"test","type":"entra","identity":"agent",
		"resource":"https://storage.azure.com","mode":"real",
		"destinations":[{"match":[{"host":"example.com"}]}]}]}`, false},
		{`{"credentialRules":[{"name":"test","type":"entra","identity":"agent",
		"resource":"https://storage.azure.com","mode":"real",
		"destinations":[{"inject":true,"match":[{"host":"example.com"}]}]}]}`, true},
		{`{"credentialRules":[{"name":"test","type":"entra_wildcard","identity":"agent","mode":"mask",
		"destinations":[{"inject":true,"match":[{"host":"example.com"}]}]}]}`, false},
		{`{"credentialRules":[{"name":"test","type":"entra_wildcard","identity":"agent","mode":"real",
		"destinations":[{"inject":true,"match":[{"host":"example.com"}]}]}]}`, false},
		{`{"credentialRules":[{"name":"test","type":"entra","identity":"agent",
		"resource":"https://storage.azure.com","mode":"mask","destinations":[{"match":[{"host":"example.com"}],
		"headers":[{"type":"bearer","format":"{0}"}]}]}]}`, false},
		{`{"credentialRules":[{"name":"test","type":"entra","identity":"agent",
		"resource":"https://storage.azure.com","mode":"mask","destinations":[{"match":[{"host":"example.com"}],
		"headers":[{"name":"authorization","format":"{0}"}]}]}]}`, false},
		{`{"credentialRules":[{"name":"test","type":"entra","identity":"agent",
		"resource":"https://storage.azure.com","mode":"mask","destinations":[{"match":[{"host":"example.com"}],
		"headers":[{"name":"x-token","format":"{0}"}]}]}]}`, true},
		{`{"credentialRules":[{"name":"test","type":"entra","identity":"agent",
		"resource":"https://storage.azure.com","mode":"mask","destinations":[{"match":[{"host":"example.com"}],
		"headers":[{"type":"raw","format":"token"}]}]}]}`, false},
		{`{"credentialRules":[{"name":"test","type":"entra","identity":"agent",
		"resource":"https://storage.azure.com","mode":"mask","destinations":[{"match":[{"host":"example.com"}],
		"headers":[{"type":"raw","format":"{0}{0}"}]}]}]}`, false},
	} {
		var policy any
		require.NoError(t, json.Unmarshal([]byte(test.policy), &policy))
		value := map[string]any{"kind": "hosted", "name": "test-agent", "egressPolicy": policy}
		for name, schema := range schemas {
			require.NoError(t, schema.Validate(map[string]any{"kind": "hosted", "name": "test-agent"}))
			err := schema.Validate(value)
			if test.valid {
				require.NoError(t, err, "%s: %s", name, test.policy)
			} else {
				require.Error(t, err, "%s: %s", name, test.policy)
			}
		}
	}
}

func TestTokenProtectionSchemaFileReferences(t *testing.T) {
	schemas := tokenProtectionSchemas(t)
	for _, test := range []struct {
		policy string
		valid  bool
	}{
		{`{"$ref":"./policy.yaml"}`, false},
		{`{"credentialRules":[{"$ref":"./rule.yaml"}]}`, false},
		{`{"credentialRules":[{"name":"r","type":"entra","identity":"agent","mode":"real",
		"resource":"https://storage.azure.com","destinations":[{"$ref":"./destination.yaml"}]}]}`, false},
		{`{"credentialRules":[{"name":"r","type":"entra","identity":"agent","mode":"mask",
		"resource":"https://storage.azure.com","destinations":[{"match":[{"$ref":"./match.yaml"}],
		"headers":[{"$ref":"./header.yaml"}]}]}]}`, false},
		{`{"$ref":""}`, false},
		{`{"$ref":"   "}`, false},
		{`{"$REF":"./policy.yaml"}`, false},
		{`{"$ref":"./policy.yaml","unknown":true}`, false},
		{`{"credentialRules":[{"$ref":""}]}`, false},
	} {
		var policy any
		require.NoError(t, json.Unmarshal([]byte(test.policy), &policy))
		for name, schema := range schemas {
			value := map[string]any{"kind": "hosted", "name": "test-agent", "egressPolicy": policy}
			err := schema.Validate(value)
			if test.valid {
				require.NoError(t, err, "%s: %s", name, test.policy)
			} else {
				require.Error(t, err, "%s: %s", name, test.policy)
			}
		}
	}
}
