// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"azureaiagent/internal/featureflags"
	projectpkg "azureaiagent/internal/project"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestLegacyEgressModeGatedRuntimeSelection(t *testing.T) {
	for _, referenced := range []bool{false, true} {
		t.Run(map[bool]string{false: "inline", true: "root reference"}[referenced], func(t *testing.T) {
			clearPreviewProcess(t)
			t.Setenv("AGENT_DEFINITION_PATH", "")
			root := t.TempDir()
			props := mustStruct(t, map[string]any{
				"kind": "hosted", "name": "existing-agent",
				"egressPolicy": map[string]any{"mode": "enforced"},
			})
			if referenced {
				require.NoError(t, os.WriteFile(filepath.Join(root, "definition.yaml"),
					[]byte("kind: hosted\nname: existing-agent\negressPolicy: {mode: enforced}\n"), 0o600))
				props = mustStruct(t, map[string]any{"$ref": "definition.yaml"})
			}
			service := &azdext.ServiceConfig{Name: "agent", Host: AiAgentHost, AdditionalProperties: props}
			config := &azdext.ProjectConfig{Path: root, Services: map[string]*azdext.ServiceConfig{"agent": service}}
			before := proto.CloneOf(config)
			client := newHelpersTestAzdClient(t, &helpersProjectServer{project: config}, &helpersPromptServer{})
			selected, project, err := resolveAgentService(gatedContext(t.Context()), client, "agent", true)
			require.NoError(t, err)
			require.Equal(t, "agent", selected.GetName())
			_, prompt, err := promptDefinitionForService(selected, project.Path, project.Path)
			require.NoError(t, err)
			require.False(t, prompt)
			_, _, _, err = projectpkg.LoadHostedAgentDefinition(selected, project.Path)
			require.ErrorContains(t, err, "egressPolicy.mode")
			require.True(t, proto.Equal(before, config))

			service.AdditionalProperties.Fields["enableMemorySnapshot"] = structpb.NewBoolValue(true)
			_, _, err = resolveAgentService(gatedContext(t.Context()), client, "agent", true)
			require.ErrorContains(t, err, featureflags.MemorySnapshot.ID)
			t.Setenv(featureflags.MemorySnapshot.EnvVar, "true")
			var notice bytes.Buffer
			ctx := context.WithValue(t.Context(), serviceGateKey{}, serviceGateContext{noticeWriter: &notice})
			_, _, err = resolveAgentService(ctx, client, "agent", true)
			require.NoError(t, err)
			require.Contains(t, notice.String(), featureflags.MemorySnapshot.EnvVar+"=true")
		})
	}
}

func TestRuntimeFeatureGatePreservesSourceAndReferenceChecks(t *testing.T) {
	for _, tc := range []struct {
		name, definition, environmentPath, want string
		nestedConfig                            bool
	}{
		{name: "missing reference", want: "missing.yaml"},
		{name: "malformed reference", definition: "kind: [", want: "not a valid YAML or JSON object"},
		{name: "referenced core field", definition: "kind: hosted\nimage: example.com/agent:v1\n", want: "core field"},
		{name: "unsupported environment source", environmentPath: "legacy.yaml", want: "AGENT_DEFINITION_PATH"},
		{name: "unsupported nested config", nestedConfig: true, want: "nested config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearPreviewProcess(t)
			t.Setenv("AGENT_DEFINITION_PATH", tc.environmentPath)
			root := t.TempDir()
			if tc.definition != "" {
				require.NoError(t, os.WriteFile(filepath.Join(root, "missing.yaml"), []byte(tc.definition), 0o600))
			}
			service := &azdext.ServiceConfig{Name: "agent", Host: AiAgentHost,
				AdditionalProperties: mustStruct(t, map[string]any{
					"kind": "hosted", "$ref": "missing.yaml", "egressPolicy": map[string]any{"mode": "enforced"},
				})}
			if tc.nestedConfig {
				service.Config = mustStruct(t, map[string]any{"kind": "hosted"})
			}
			config := &azdext.ProjectConfig{Path: root, Services: map[string]*azdext.ServiceConfig{"agent": service}}
			before := proto.CloneOf(config)
			client := newHelpersTestAzdClient(t, &helpersProjectServer{project: config}, &helpersPromptServer{})
			_, _, err := resolveAgentService(gatedContext(t.Context()), client, "agent", true)
			require.ErrorContains(t, err, tc.want)
			require.True(t, isServiceGateError(err))
			require.True(t, proto.Equal(before, config))
		})
	}
}

func TestRuntimeRejectsNestedEgressReferencesBeforeExpansion(t *testing.T) {
	t.Setenv("AGENT_DEFINITION_PATH", "")
	for _, source := range []string{"inline", "root", "overridden root"} {
		for _, nestedRule := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/rule=%t", source, nestedRule), func(t *testing.T) {
				root := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(root, "policy.yaml"), []byte("credentialRules: []\n"), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(root, "rule.yaml"), []byte("name: storage\ntype: entra\n"), 0o600))
				policy := map[string]any{"$ref": "./policy.yaml"}
				if nestedRule {
					policy = map[string]any{"credentialRules": []any{map[string]any{"$ref": "./rule.yaml"}}}
				}
				values := map[string]any{"kind": "hosted", "name": "existing-agent", "egressPolicy": policy,
					"protocols": []any{map[string]any{"protocol": "activity", "version": "2.0.0"}}}
				if source != "inline" {
					data, err := json.Marshal(values)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(root, "definition.yaml"), data, 0o600))
					values = map[string]any{"$ref": "./definition.yaml"}
					if source == "overridden root" {
						values["egressPolicy"] = map[string]any{"credentialRules": []any{}}
					}
				}
				service := &azdext.ServiceConfig{Name: "agent", Host: AiAgentHost, AdditionalProperties: mustStruct(t, values)}
				config := &azdext.ProjectConfig{Path: root, Services: map[string]*azdext.ServiceConfig{"agent": service}}
				before := proto.CloneOf(config)
				client := newHelpersTestAzdClient(t, &helpersProjectServer{project: config}, &helpersPromptServer{})
				_, _, err := resolveAgentService(gatedContext(t.Context()), client, "agent", true)
				require.ErrorContains(t, err, "file references inside egressPolicy are not supported")
				require.True(t, isServiceGateError(err))
				_, err = projectpkg.IsHostedActivityAgentForRuntime(service, root)
				require.ErrorContains(t, err, "file references inside egressPolicy are not supported")
				environment := &activityCleanupEnvironment{}
				cleanupClient := newHelpersTestAzdClient(t, &helpersProjectServer{project: config}, &helpersPromptServer{}, environment)
				teardownActivityBots(t.Context(), cleanupClient, "test", config)
				require.Zero(t, environment.reads.Load(), "invalid sources must not reach Azure cleanup")
				require.True(t, proto.Equal(before, config))
			})
		}
	}
}

func TestLegacyEgressModeBrownfieldRuntimeLookup(t *testing.T) {
	for _, tc := range []struct {
		name, deployedName, wantName, wantError string
		exists                                  bool
		lookupError, environmentError           error
		wantChecks                              int
	}{
		{name: "verified inline name", exists: true, wantName: "inline-agent", wantChecks: 1},
		{name: "missing remote agent", wantChecks: 1},
		{name: "remote lookup failure", lookupError: errors.New("lookup unavailable"),
			wantError: "lookup unavailable", wantChecks: 1},
		{name: "deployed name wins", deployedName: "deployed-agent", wantName: "deployed-agent"},
		{name: "environment failure", environmentError: errors.New("environment unavailable"),
			wantError: "environment unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearPreviewProcess(t)
			t.Setenv("AGENT_DEFINITION_PATH", "")
			const endpoint = "https://account.services.ai.azure.com/api/projects/existing"
			service := &azdext.ServiceConfig{Name: "agent", Host: AiAgentHost, Uses: []string{"project"},
				AdditionalProperties: mustStruct(t, map[string]any{
					"kind": "hosted", "name": "inline-agent", "egressPolicy": map[string]any{"mode": "audit"},
				})}
			config := &azdext.ProjectConfig{Path: t.TempDir(), Services: map[string]*azdext.ServiceConfig{
				"agent": service,
				"project": {Name: "project", Host: AiProjectHost,
					AdditionalProperties: mustStruct(t, map[string]any{"endpoint": endpoint})},
			}}
			before := proto.CloneOf(config)
			env := &helpersFailingEnvironmentServer{current: &azdext.Environment{Name: "test"},
				values:       map[string]map[string]string{"test": {"AGENT_AGENT_NAME": tc.deployedName}},
				getValuesErr: tc.environmentError}
			client := newHelpersTestAzdClient(t, &helpersProjectServer{project: config}, &helpersPromptServer{}, env)
			checks := 0
			info, err := resolveAgentServiceFromProject(gatedContext(t.Context()), client, "agent", true,
				withBrownfieldAgentExistenceResolver(func(_ context.Context, projectEndpoint, name string) (bool, error) {
					checks++
					require.Equal(t, endpoint, projectEndpoint)
					require.Equal(t, "inline-agent", name)
					return tc.exists, tc.lookupError
				}))
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
			require.NotNil(t, info)
			require.Equal(t, tc.wantName, info.AgentName)
			require.Equal(t, tc.wantChecks, checks)
			if tc.exists {
				require.Equal(t, endpoint, info.ProjectEndpoint)
			}
			require.True(t, proto.Equal(before, config))
		})
	}
}
