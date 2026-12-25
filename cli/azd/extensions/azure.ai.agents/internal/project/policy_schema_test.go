// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The published schema must reject the policy shapes azd rejects.
func TestPolicySchemaMatchesValidation(t *testing.T) {
	t.Parallel()
	schema := tokenProtectionSchemas(t)["azure.ai.agent.json"]

	named := map[string]any{"type": "rai_policy", "raiPolicyName": "${RAI_POLICY_ID}"}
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

	tests := map[string]struct {
		value map[string]any
		valid bool
	}{
		"named policy":              {hosted(nil, named), true},
		"moderation on invocations": {hosted(invocations, moderated), true},
		"moderation with $ref": {
			map[string]any{"$ref": "./agent.yaml", "policies": []any{moderated}}, true,
		},
		"unknown type":                   {hosted(nil, map[string]any{"type": "other", "raiPolicyName": "name"}), false},
		"no name":                        {hosted(nil, map[string]any{"type": "rai_policy"}), false},
		"empty name":                     {hosted(nil, map[string]any{"type": "rai_policy", "raiPolicyName": ""}), false},
		"two policies":                   {hosted(nil, named, named), false},
		"moderation without protocols":   {hosted(nil, moderated), false},
		"moderation without invocations": {hosted(responses, moderated), false},
		"moderation on a prompt agent": {
			map[string]any{"kind": "prompt", "name": "test-agent", "model": "gpt-4.1", "instructions": "Help",
				"protocols": invocations, "policies": []any{moderated}}, false,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if test.valid {
				require.NoError(t, schema.Validate(test.value))
			} else {
				require.Error(t, schema.Validate(test.value))
			}
		})
	}
}
