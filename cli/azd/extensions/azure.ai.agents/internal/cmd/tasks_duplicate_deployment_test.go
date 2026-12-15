// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
)

func TestTasksDeployedNamePrefersCompletedMatch(t *testing.T) {
	for _, tt := range []struct {
		name, firstVersion, secondVersion string
		wantError                         bool
	}{
		{name: "first deployment interrupted", secondVersion: "2"},
		{name: "second deployment interrupted", firstVersion: "1"},
		{name: "both deployments interrupted", wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := &testEnvironmentServiceServer{current: &azdext.Environment{Name: "dev"},
				values: map[string]map[string]string{"dev": {
					"AGENT_FIRST_NAME": "deployed", "AGENT_FIRST_PROJECT_ENDPOINT": tasksTestEndpoint,
					"AGENT_FIRST_VERSION": tt.firstVersion,
					"AGENT_SECOND_NAME":   "deployed", "AGENT_SECOND_PROJECT_ENDPOINT": tasksTestEndpoint,
					"AGENT_SECOND_VERSION": tt.secondVersion,
				}}}
			prompt := &helpersPromptServer{}
			host := newHelpersTestAzdClient(t, &helpersProjectServer{project: &azdext.ProjectConfig{
				Path: t.TempDir(), Services: map[string]*azdext.ServiceConfig{
					"first": {Name: "first", Host: AiAgentHost}, "second": {Name: "second", Host: AiAgentHost},
				},
			}}, prompt, env)

			target, err := resolveTasksTarget(t.Context(), host, tasksTargetOptions{list: true, agentName: "deployed"})

			if tt.wantError {
				require.ErrorContains(t, err, "no completed agent deployment")
				require.Nil(t, target)
			} else {
				require.NoError(t, err)
				require.Equal(t, tasksTestEndpoint, target.ProjectEndpoint)
				require.Equal(t, "deployed", target.Name)
			}
			require.Zero(t, prompt.selectCalls.Load())
			require.Empty(t, env.setKeys)
		})
	}
}
