// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"testing"

	"azureaiagent/internal/pkg/agents/agent_yaml"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
)

func TestPromptGraphAgentNodeModerationSuggestion(t *testing.T) {
	t.Parallel()
	graph := &promptGraph{managed: &agent_yaml.PromptAgent{
		AgentDefinition: agent_yaml.AgentDefinition{Name: "test-agent", Kind: agent_yaml.AgentKindPrompt},
		Model:           "gpt-4.1",
		Instructions:    "Help",
		Policies: []agent_yaml.Policy{{
			Type:                  agent_yaml.PolicyTypeRai,
			RaiPolicyName:         "${RAI_POLICY_ID}",
			InvocationsModeration: &agent_yaml.InvocationsModeration{},
		}},
	}}

	var local *azdext.LocalError
	require.ErrorAs(t, graph.agentNode().Validate(), &local)
	require.Contains(t, local.Message, "only supported for 'hosted' agents")
	require.Contains(t, local.Suggestion, "remove the invocationsModeration block")
}
