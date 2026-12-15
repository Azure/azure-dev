// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestTasksDeepJSONOutputIsBounded(t *testing.T) {
	for _, operation := range []string{"list", "show"} {
		t.Run(operation, func(t *testing.T) {
			const depth = 3000
			raw := json.RawMessage(`{"unknown":` + strings.Repeat("[", depth) +
				`90071992547409931234567890` + strings.Repeat("]", depth) + `}`)
			api := &tasksAPIMock{}
			if operation == "list" {
				api.On("ListTasks", mock.Anything, mock.Anything).Return(raw, nil).Once()
			} else {
				api.On("GetTask", mock.Anything, "id").Return(raw, nil).Once()
			}
			var writer bytes.Buffer
			action := &tasksAction{api: api, flags: &tasksFlags{}, target: &AgentContext{Name: "worker"}, writer: &writer}
			require.NoError(t, action.run(t.Context(), operation, []string{"id"}))
			t.Logf("input bytes=%d output bytes=%d", len(raw), writer.Len())
			require.LessOrEqual(t, writer.Len(), len(raw)+1, "formatting must not amplify deep payloads")
			require.Equal(t, string(raw)+"\n", writer.String())
			api.AssertExpectations(t)
		})
	}
}

func TestTasksLegacyDeploymentEndpointValidation(t *testing.T) {
	for _, endpoint := range []string{
		"https://user:password@account.services.ai.azure.com/api/projects/agents/agents/worker/versions/1",
		tasksTestEndpoint + "/agents/worker/versions/1?token=secret",
		tasksTestEndpoint + "/agents/worker/versions/1#secret",
		"https://account.services.ai.azure.com/api/projects/a%2Fb/agents/worker/versions/1",
	} {
		raw := tasksDeploymentEndpoint(map[string]string{"AGENT_WORKER_ENDPOINT": endpoint}, "worker")
		_, err := tasksProjectEndpoint(raw)
		require.Error(t, err, "deriving the project must not bypass endpoint validation")
	}
	const fallback = tasksTestEndpoint + "-legacy"
	require.Equal(t, fallback, tasksDeploymentEndpoint(map[string]string{
		"FOUNDRY_PROJECT_ENDPOINT": fallback,
	}, "worker"))
}

func TestTasksLegacyDeploymentProjectNamedAgents(t *testing.T) {
	const endpoint = "https://account.services.ai.azure.com/api/projects/agents"
	for _, agent := range []string{"worker", "deployed", ""} {
		t.Run(agent, func(t *testing.T) {
			env := &testEnvironmentServiceServer{current: &azdext.Environment{Name: "dev"},
				values: map[string]map[string]string{"dev": {
					"AGENT_WORKER_NAME": "deployed", "AGENT_WORKER_VERSION": "1",
					"AGENT_WORKER_ENDPOINT":    endpoint + "/agents/deployed/versions/1",
					"FOUNDRY_PROJECT_ENDPOINT": endpoint,
				}}}
			host := newHelpersTestAzdClient(t, &helpersProjectServer{project: &azdext.ProjectConfig{
				Path: t.TempDir(), Services: map[string]*azdext.ServiceConfig{
					"worker": {Name: "worker", Host: AiAgentHost},
				},
			}}, &helpersPromptServer{}, env)
			target, err := resolveTasksTarget(t.Context(), host, tasksTargetOptions{list: true, agentName: agent})
			require.NoError(t, err)
			require.Equal(t, &AgentContext{ProjectEndpoint: endpoint, Name: "deployed"}, target)
			require.Empty(t, env.setKeys)
		})
	}
}
