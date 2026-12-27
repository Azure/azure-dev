// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"os"
	"path/filepath"
	"testing"

	"azureaiagent/internal/pkg/agents/agent_yaml"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// The published schema and azd must agree on which policy shapes are valid.
func TestPolicySchemaMatchesValidation(t *testing.T) {
	t.Parallel()
	schema := tokenProtectionSchemas(t)["azure.ai.agent.json"]

	named := map[string]any{"type": "rai_policy", "raiPolicyName": "${RAI_POLICY_ID}"}
	blank := map[string]any{"type": "rai_policy", "raiPolicyName": "   "}
	moderated := map[string]any{
		"type": "rai_policy", "raiPolicyName": "${RAI_POLICY_ID}",
		"invocationsModeration": map[string]any{
			"responseMode": "non_streaming", "inputContentType": "text", "outputContentType": "text",
		},
	}
	invocations := []any{map[string]any{"protocol": "invocations", "version": "1.0.0"}}
	responses := []any{map[string]any{"protocol": "responses", "version": "1.0.0"}}
	hosted := func(protocols []any, policies ...any) map[string]any {
		value := map[string]any{"kind": "hosted", "name": "test-agent", "policies": policies}
		if protocols != nil {
			value["protocols"] = protocols
		}
		return value
	}
	prompt := func(policies ...any) map[string]any {
		return map[string]any{"kind": "prompt", "name": "test-agent", "model": "gpt-4.1", "instructions": "Help",
			"policies": policies}
	}
	ref := func(file string, overrides map[string]any) map[string]any {
		value := map[string]any{"$ref": "./" + file}
		for key, override := range overrides {
			value[key] = override
		}
		return value
	}

	root := t.TempDir()
	for file, content := range map[string]string{
		"hosted.yaml": "kind: hosted\nname: test-agent\nprotocols:\n  - protocol: invocations\n    version: 1.0.0\n",
		"prompt.yaml": "kind: prompt\nname: test-agent\nmodel: gpt-4.1\ninstructions: Help\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(root, file), []byte(content), 0o600))
	}

	// validate runs a service entry through the same path packaging and deploy use.
	validate := func(value map[string]any) error {
		props, err := structpb.NewStruct(value)
		if err != nil {
			return err
		}
		svc := &azdext.ServiceConfig{
			Name: "test-agent", Host: "azure.ai.agent", Image: "example.azurecr.io/agent:1",
			AdditionalProperties: props,
		}
		managed, found, err := PromptAgentFromResolvedService(svc, root)
		if err != nil {
			return err
		}
		if found {
			_, err = agent_yaml.CreatePromptAgentAPIRequest(managed, nil)
			return err
		}
		_, _, _, _, err = AgentDefinitionFromResolvedService(svc, root)
		return err
	}

	tests := map[string]struct {
		value map[string]any
		valid bool
	}{
		"named policy":              {hosted(nil, named), true},
		"named prompt policy":       {prompt(named), true},
		"moderation on invocations": {hosted(invocations, moderated), true},
		"moderation with $ref":      {ref("hosted.yaml", map[string]any{"policies": []any{moderated}}), true},
		"unknown type": {
			hosted(nil, map[string]any{"type": "other", "raiPolicyName": "${RAI_POLICY_ID}"}), false,
		},
		"no name":                        {hosted(nil, map[string]any{"type": "rai_policy"}), false},
		"empty name":                     {hosted(nil, map[string]any{"type": "rai_policy", "raiPolicyName": ""}), false},
		"blank name":                     {hosted(nil, blank), false},
		"blank prompt name":              {prompt(blank), false},
		"two policies":                   {hosted(nil, named, named), false},
		"moderation without protocols":   {hosted(nil, moderated), false},
		"moderation without invocations": {hosted(responses, moderated), false},
		"moderation on a prompt agent":   {prompt(moderated), false},
		"moderation on a $ref prompt agent": {
			ref("prompt.yaml", map[string]any{"kind": "prompt", "policies": []any{moderated}}), false,
		},
		"$ref with inline responses protocol": {
			ref("hosted.yaml", map[string]any{"protocols": responses, "policies": []any{moderated}}), false,
		},
		"$ref with inline prompt kind": {
			ref("prompt.yaml", map[string]any{"kind": "prompt", "model": "gpt-4.1", "instructions": "Help",
				"protocols": invocations, "policies": []any{moderated}}), false,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			schemaErr, runtimeErr := schema.Validate(test.value), validate(test.value)
			if test.valid {
				require.NoError(t, schemaErr, "schema")
				require.NoError(t, runtimeErr, "azd")
			} else {
				require.Error(t, schemaErr, "schema")
				require.Error(t, runtimeErr, "azd")
			}
		})
	}
}
