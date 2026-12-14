// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package e2elive

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPromptE2EModelFromEnv(t *testing.T) {
	require.Equal(t, "gpt-5.4-mini", promptE2EModelFromEnv(""))
	require.Equal(t, "gpt-5.4-mini", promptE2EModelFromEnv("   "))
	require.Equal(t, "gpt-4.1-mini", promptE2EModelFromEnv(" gpt-4.1-mini "))
}

func TestHasPromptPreviewNotice(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{
			name: "plain notice",
			raw:  "(!) Prompt agents are a preview feature of the azd CLI experience.",
			want: true,
		},
		{
			name: "colored ANSI notice",
			raw:  "\x1b[33m(!) Prompt agents are a \x1b[0m\x1b[33;1mpreview feature of the azd CLI experience\x1b[0m.",
			want: true,
		},
		{
			name: "missing preview notice",
			raw:  "Agent added to your azd project.",
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, hasPromptPreviewNotice(tc.raw))
		})
	}
}

func TestParseAndUpdatePromptProjectManifest(t *testing.T) {
	validYAML := []byte(`name: e2e-prompt-abc
services:
  ai-project:
    host: azure.ai.project
  my-prompt-agent:
    host: azure.ai.agent
    kind: prompt
    model: gpt-5.4-mini
    instructions: You are a concise assistant. Remember facts the user tells you.
`)

	info, err := parsePromptProjectManifest(validYAML)
	require.NoError(t, err)
	require.Equal(t, "ai-project", info.ProjectService)
	require.Equal(t, "my-prompt-agent", info.AgentService)
	require.Equal(t, "prompt", info.Kind)
	require.Equal(t, "gpt-5.4-mini", info.Model)
	require.Equal(t, "You are a concise assistant. Remember facts the user tells you.", info.Instructions)

	updated, err := updatePromptAgentInstructions(
		validYAML, "my-prompt-agent", "You are a concise assistant. Always recall facts accurately.",
	)
	require.NoError(t, err)

	updatedInfo, err := parsePromptProjectManifest(updated)
	require.NoError(t, err)
	require.Equal(t, "You are a concise assistant. Always recall facts accurately.", updatedInfo.Instructions)
	require.Equal(t, "gpt-5.4-mini", updatedInfo.Model)
	require.Equal(t, "prompt", updatedInfo.Kind)

	t.Run("missing project service fails", func(t *testing.T) {
		_, err := parsePromptProjectManifest([]byte("services:\n  a:\n    host: azure.ai.agent\n    kind: prompt\n"))
		require.ErrorContains(t, err, foundryProjectHost)
	})

	t.Run("missing agent service fails", func(t *testing.T) {
		_, err := parsePromptProjectManifest([]byte("services:\n  p:\n    host: azure.ai.project\n"))
		require.ErrorContains(t, err, promptAgentHost)
	})
}

func TestPromptEndpointHelpers(t *testing.T) {
	require.Equal(t, "AGENT_E2E_PROMPT_ABC12_ENDPOINT", promptEndpointEnvKey("e2e-prompt-abc12"))
	require.Equal(
		t,
		"https://acct.services.ai.azure.com/api/projects/proj/openai/v1/responses",
		expectedPromptEndpoint("https://acct.services.ai.azure.com/api/projects/proj/"),
	)
}

func TestDeployOutputHasPackagingStep(t *testing.T) {
	require.False(t, deployOutputHasPackagingStep("Packaging services (azd package)\nDeploying services (azd deploy)\n"))
	require.True(t, deployOutputHasPackagingStep("  - Packaging code\n"))
	require.True(t, deployOutputHasPackagingStep("Running docker build for agent"))
	require.True(t, deployOutputHasPackagingStep("Starting ACR build"))
}

func TestParsePromptShowJSONAndTable(t *testing.T) {
	showJSON := `{
  "name": "e2e-prompt-1",
  "versions": {
    "latest": {
      "version": "2",
      "status": "active",
      "definition": {
        "kind": "prompt",
        "model": "gpt-5.4-mini",
        "instructions": "Updated instructions."
      }
    }
  }
}`
	summary, err := parsePromptShowJSON(showJSON)
	require.NoError(t, err)
	require.Equal(t, "e2e-prompt-1", summary.Name)
	require.Equal(t, "prompt", summary.Kind)
	require.Equal(t, "2", summary.Version)
	require.Equal(t, "active", summary.Status)
	require.Equal(t, "gpt-5.4-mini", summary.Model)
	require.Equal(t, "Updated instructions.", summary.Instructions)

	_, err = parsePromptShowJSON("not json")
	require.Error(t, err)

	table := "Name:     e2e-prompt-1\nKind:     prompt\nVersion:  2\nStatus:   active\n"
	require.NoError(t, promptShowTableMatches(table, "prompt", "2", "active"))
	require.ErrorContains(t, promptShowTableMatches(table, "prompt", "1", "active"), "Version")
	require.ErrorContains(t, promptShowTableMatches(table, "hosted", "2", "active"), "Kind")
}

func TestContainsCodeWord(t *testing.T) {
	require.True(t, containsCodeWord("[agent] The code word is AURORA.", "AURORA"))
	require.True(t, containsCodeWord("[agent] aurora", "AURORA"))
	require.False(t, containsCodeWord("[agent] I do not know any code word.", "AURORA"))
	require.False(t, containsCodeWord("[agent] AURORABOREALIS", "AURORA"))
}

func TestParseAzureResourceCount(t *testing.T) {
	count, err := parseAzureResourceCount("[]")
	require.NoError(t, err)
	require.Equal(t, 0, count)

	count, err = parseAzureResourceCount(`[{"name":"myacr"}]`)
	require.NoError(t, err)
	require.Equal(t, 1, count)

	_, err = parseAzureResourceCount("ERROR: not logged in")
	require.Error(t, err)
}

func TestFindPromptConversationIDs(t *testing.T) {
	configDir := t.TempDir()

	ids, err := findPromptConversationIDs(configDir, "e2e-prompt-1")
	require.NoError(t, err)
	require.Empty(t, ids)

	agentsDir := filepath.Join(configDir, "state", "extensions", "azure.ai.agents", "agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "a.json"), []byte(`{
  "version": 1,
  "agentKey": "https://acct.services.ai.azure.com/api/projects/p/agents/e2e-prompt-1/remote",
  "conversationId": "conv_abc123"
}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "b.json"), []byte(`{
  "version": 1,
  "agentKey": "https://acct.services.ai.azure.com/api/projects/p/agents/other-agent/remote",
  "conversationId": "conv_other"
}`), 0o600))

	ids, err = findPromptConversationIDs(configDir, "e2e-prompt-1")
	require.NoError(t, err)
	require.Equal(t, []string{"conv_abc123"}, ids)

	// Clearing the state file leaves no conversation IDs.
	require.NoError(t, os.Remove(filepath.Join(agentsDir, "a.json")))
	ids, err = findPromptConversationIDs(configDir, "e2e-prompt-1")
	require.NoError(t, err)
	require.Empty(t, ids)
}
