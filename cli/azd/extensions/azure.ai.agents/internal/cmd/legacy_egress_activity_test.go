// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"azureaiagent/internal/project"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type activityCleanupEnvironment struct {
	azdext.UnimplementedEnvironmentServiceServer
	reads atomic.Int32
}

func (s *activityCleanupEnvironment) GetValue(
	_ context.Context, req *azdext.GetEnvRequest,
) (*azdext.KeyValueResponse, error) {
	if req.Key == "AZURE_SUBSCRIPTION_ID" {
		s.reads.Add(1)
	}
	return nil, errors.New("stop before Azure authentication")
}

func TestLegacyEgressModeActivityBotCleanup(t *testing.T) {
	t.Setenv("AGENT_DEFINITION_PATH", "")
	for _, source := range []string{"inline protocol", "root protocol", "endpoint protocol", "non-activity"} {
		t.Run(source, func(t *testing.T) {
			root := t.TempDir()
			values := map[string]any{"kind": "hosted", "name": "existing-agent",
				"egressPolicy": map[string]any{"mode": "enforced"}}
			switch source {
			case "inline protocol":
				values["protocols"] = []any{map[string]any{"protocol": "activity_protocol", "version": "2.0.0"}}
			case "root protocol":
				require.NoError(t, os.WriteFile(filepath.Join(root, "agent.yaml"), []byte(
					"kind: hosted\nname: existing-agent\negressPolicy: {mode: enforced}\n"+
						"protocols: [{protocol: activity, version: 2.0.0}]\n"), 0o600))
				values = map[string]any{"$ref": "./agent.yaml"}
			case "endpoint protocol":
				values["agentEndpoint"] = map[string]any{"protocols": []any{"activity"}}
			case "non-activity":
				values["protocols"] = []any{map[string]any{"protocol": "invocations", "version": "1.0.0"}}
			}
			service := &azdext.ServiceConfig{Name: "agent", Host: AiAgentHost, AdditionalProperties: mustStruct(t, values)}
			config := &azdext.ProjectConfig{Path: root, Services: map[string]*azdext.ServiceConfig{"agent": service}}
			before := proto.CloneOf(config)
			environment := &activityCleanupEnvironment{}
			client := newHelpersTestAzdClient(t, &helpersProjectServer{project: config}, &helpersPromptServer{}, environment)
			teardownActivityBots(t.Context(), client, "test", config)
			wantReads := int32(1)
			if source == "non-activity" {
				wantReads = 0
			}
			require.Equal(t, wantReads, environment.reads.Load(), "Activity cleanup must reach its environment/ownership path")
			_, _, _, err := project.LoadHostedAgentDefinition(service, root)
			require.ErrorContains(t, err, "egressPolicy.mode", "deployment must still reject legacy mode")
			require.True(t, proto.Equal(before, config))
		})
	}
}
