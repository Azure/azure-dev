// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/featureflags"
	"azureaiagent/internal/pkg/agents/agent_yaml"
	"azureaiagent/internal/project"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

type legacyDeploymentPromptServer struct {
	recordingPromptAiModelServer
	deployments []*azdext.PromptAiDeploymentRequest
	failAt      int
}

func (s *legacyDeploymentPromptServer) PromptAiDeployment(
	_ context.Context, request *azdext.PromptAiDeploymentRequest,
) (*azdext.PromptAiDeploymentResponse, error) {
	s.deployments = append(s.deployments, request)
	if s.failAt == len(s.deployments) {
		return nil, errors.New("deployment selection cancelled")
	}
	return &azdext.PromptAiDeploymentResponse{Deployment: &azdext.AiModelDeployment{
		ModelName: request.ModelName, Format: "OpenAI", Version: "env-version",
		Sku: &azdext.AiModelSku{Name: "Standard"}, Capacity: 2,
	}}, nil
}

func TestUpdateLegacyProjectDeploymentsPrecedence(t *testing.T) {
	for _, test := range []struct {
		name, value          string
		noPrompt, wantPrompt bool
		failAt               int
	}{
		{name: "interactive missing", wantPrompt: true},
		{name: "interactive blank", value: " \t", wantPrompt: true},
		{name: "no-prompt YAML", noPrompt: true},
		{name: "set preserves override", value: `[{\"name\":\"env-b\"}]`},
		{name: "empty skips prompts", value: "[]"},
		{name: "no-prompt preserves override", noPrompt: true, value: "[]"},
		{name: "legacy leaves malformed for provider validation", value: "{"},
		{name: "selection failure is atomic", wantPrompt: true, failAt: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("AZD_NO_PROMPT", strconv.FormatBool(test.noPrompt))
			t.Setenv("AI_PROJECT_DEPLOYMENTS", `[{"name":"process-must-not-win"}]`)
			env := &testEnvironmentServiceServer{
				current: &azdext.Environment{Name: "env-b"},
				values: map[string]map[string]string{"env-b": {
					"AI_PROJECT_DEPLOYMENTS": test.value,
					"AZURE_SUBSCRIPTION_ID":  "sub-b",
					"AZURE_LOCATION":         "westus",
				}},
			}
			prompt := &legacyDeploymentPromptServer{failAt: test.failAt}
			client := newTestAzdClient(t, env, nil, prompt)
			declarations := []project.Deployment{
				{Name: "chat", Model: project.DeploymentModel{Name: "yaml-model", Version: "yaml-version"},
					Sku: project.DeploymentSku{Name: "YamlSku", Capacity: 100}},
				{Name: "embedding", Model: project.DeploymentModel{Name: "yaml-embedding"}},
			}
			service := mustMarshalConfig(t, &project.ServiceTargetAgentConfig{Deployments: declarations})
			service.Name, service.Host = "agent", AiAgentHost
			service.AdditionalProperties, service.Config = service.Config, nil
			services := map[string]*azdext.ServiceConfig{"agent": service}
			err := updateLegacyProjectDeployments(t.Context(), client, services, "")
			if test.failAt > 0 {
				require.Error(t, err)
				assert.Empty(t, env.setKeys, "do not persist a partial selection")
				assert.Equal(t, test.value, env.values["env-b"]["AI_PROJECT_DEPLOYMENTS"])
				return
			}
			require.NoError(t, err)
			if test.wantPrompt {
				require.Len(t, prompt.requests, 2)
				require.Len(t, prompt.deployments, 2)
				assert.Equal(t, "yaml-model", prompt.requests[0].DefaultValue)
				assert.Equal(t, "yaml-embedding", prompt.requests[1].DefaultValue)
				for _, request := range prompt.requests {
					assert.Equal(t, "sub-b", request.AzureContext.Scope.SubscriptionId)
					assert.Equal(t, "westus", request.AzureContext.Scope.Location)
					assert.Equal(t, []string{"westus"}, request.Filter.Locations)
					assert.Empty(t, request.Filter.Capabilities, "do not exclude non-agent models such as embeddings")
					assert.Equal(t, float64(1), request.Quota.MinRemainingCapacity)
				}
				for _, request := range prompt.deployments {
					assert.Equal(t, []string{"westus"}, request.Options.Locations)
					assert.Empty(t, request.Options.Versions)
					assert.Empty(t, request.Options.Skus)
					assert.Nil(t, request.Options.Capacity)
					assert.Equal(t, float64(1), request.Quota.MinRemainingCapacity)
				}
				value := env.values["env-b"]["AI_PROJECT_DEPLOYMENTS"]
				assert.Contains(t, value, `\"name\":\"chat\"`)
				assert.Contains(t, value, `\"name\":\"embedding\"`)
				assert.Contains(t, value, `\"version\":\"env-version\"`)
				require.NoError(t, updateLegacyProjectDeployments(t.Context(), client, services, ""))
				assert.Len(t, prompt.requests, 2)
			} else if test.value == "" {
				assert.Empty(t, prompt.requests)
				expected, err := json.Marshal(declarations)
				require.NoError(t, err)
				escaped := strings.ReplaceAll(string(expected), "\\", "\\\\")
				escaped = strings.ReplaceAll(escaped, "\"", "\\\"")
				assert.Equal(t, escaped, env.values["env-b"]["AI_PROJECT_DEPLOYMENTS"])
			} else {
				assert.Empty(t, prompt.requests)
				assert.Empty(t, env.setKeys)
				assert.Equal(t, test.value, env.values["env-b"]["AI_PROJECT_DEPLOYMENTS"])
			}
		})
	}
}

type concurrentLegacyEnvServer struct {
	azdext.UnimplementedEnvironmentServiceServer
	mu      sync.Mutex
	current *azdext.Environment
	values  map[string]map[string]string
	reads   atomic.Int32
	writes  atomic.Int32
}

func (s *concurrentLegacyEnvServer) GetCurrent(
	context.Context, *azdext.EmptyRequest,
) (*azdext.EnvironmentResponse, error) {
	return &azdext.EnvironmentResponse{Environment: s.current}, nil
}

func (s *concurrentLegacyEnvServer) GetValues(
	_ context.Context, req *azdext.GetEnvironmentRequest,
) (*azdext.KeyValueListResponse, error) {
	s.reads.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	values := s.values[req.Name]
	keyValues := make([]*azdext.KeyValue, 0, len(values))
	for key, value := range values {
		keyValues = append(keyValues, &azdext.KeyValue{Key: key, Value: value})
	}
	return &azdext.KeyValueListResponse{KeyValues: keyValues}, nil
}

func (s *concurrentLegacyEnvServer) SetValue(
	_ context.Context, req *azdext.SetEnvRequest,
) (*azdext.EmptyResponse, error) {
	s.writes.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values[req.EnvName] == nil {
		s.values[req.EnvName] = map[string]string{}
	}
	s.values[req.EnvName][req.Key] = req.Value
	return &azdext.EmptyResponse{}, nil
}

type gatingLegacyPromptServer struct {
	legacyDeploymentPromptServer
	mu         sync.Mutex
	entered    chan struct{}
	release    chan struct{}
	once       sync.Once
	modelCalls atomic.Int32
}

func (s *gatingLegacyPromptServer) PromptAiModel(
	ctx context.Context, request *azdext.PromptAiModelRequest,
) (*azdext.PromptAiModelResponse, error) {
	s.modelCalls.Add(1)
	wait := false
	s.once.Do(func() { wait = true })
	if wait {
		close(s.entered)
		<-s.release
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.legacyDeploymentPromptServer.PromptAiModel(ctx, request)
}

func (s *gatingLegacyPromptServer) PromptAiDeployment(
	ctx context.Context, request *azdext.PromptAiDeploymentRequest,
) (*azdext.PromptAiDeploymentResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.legacyDeploymentPromptServer.PromptAiDeployment(ctx, request)
}

func TestUpdateLegacyProjectDeploymentsSerializesConcurrentHandlers(t *testing.T) {
	t.Setenv("AZD_NO_PROMPT", "false")
	t.Setenv("AI_PROJECT_DEPLOYMENTS", `[{"name":"process-must-not-win"}]`)
	env := &concurrentLegacyEnvServer{
		current: &azdext.Environment{Name: "env-b"},
		values: map[string]map[string]string{"env-b": {
			"AZURE_SUBSCRIPTION_ID": "sub-b",
			"AZURE_LOCATION":        "westus",
		}},
	}
	prompt := &gatingLegacyPromptServer{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(prompt.release) })
	}
	t.Cleanup(release)
	client := newTestAzdClient(t, env, nil, prompt)
	declarations := []project.Deployment{
		{Name: "chat", Model: project.DeploymentModel{Name: "yaml-model"}},
		{Name: "embedding", Model: project.DeploymentModel{Name: "yaml-embedding"}},
	}
	service := mustMarshalConfig(t, &project.ServiceTargetAgentConfig{Deployments: declarations})
	service.Name, service.Host = "agent", AiAgentHost
	service.AdditionalProperties, service.Config = service.Config, nil
	services := map[string]*azdext.ServiceConfig{"agent": service}

	errs := make(chan error, 2)
	go func() {
		errs <- updateLegacyProjectDeployments(t.Context(), client, services, "")
	}()
	select {
	case <-prompt.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first handler did not reach model selection")
	}
	started := make(chan struct{})
	go func() {
		close(started)
		errs <- updateLegacyProjectDeployments(t.Context(), client, services, "")
	}()
	<-started
	require.Never(t, func() bool {
		return prompt.modelCalls.Load() > 1 || env.reads.Load() > 1
	}, 200*time.Millisecond, 10*time.Millisecond)

	release()
	require.NoError(t, <-errs)
	require.NoError(t, <-errs)
	assert.Equal(t, int32(2), prompt.modelCalls.Load())
	assert.Len(t, prompt.requests, 2)
	assert.Len(t, prompt.deployments, 2)
	assert.Equal(t, int32(1), env.writes.Load())
	env.mu.Lock()
	value := env.values["env-b"]["AI_PROJECT_DEPLOYMENTS"]
	env.mu.Unlock()
	assert.Contains(t, value, `\"name\":\"chat\"`)
	assert.Contains(t, value, `\"name\":\"embedding\"`)
}

func TestUpdateLegacyProjectDeploymentsSplitNoOp(t *testing.T) {
	t.Parallel()
	services := map[string]*azdext.ServiceConfig{
		"project": {Host: AiProjectHost},
		"agent": {
			Host: AiAgentHost,
			AdditionalProperties: mustStruct(t, map[string]any{
				"deployments": []any{map[string]any{"name": "ignored"}},
			}),
		},
	}
	require.NoError(t, updateLegacyProjectDeployments(t.Context(), nil, services, ""))
}

func TestPredeployDoesNotSeedLegacyProjectDeployments(t *testing.T) {
	t.Setenv("AZD_NO_PROMPT", "true")
	t.Setenv("AZD_AGENT_SKIP_ROLE_ASSIGNMENTS", "true")
	env := &testEnvironmentServiceServer{
		current: &azdext.Environment{Name: "dev"},
		values:  map[string]map[string]string{"dev": {}},
	}
	client := newTestAzdClient(t, env, &testWorkflowServiceServer{})
	service := &azdext.ServiceConfig{
		Name: "agent",
		Host: AiAgentHost,
		AdditionalProperties: mustStruct(t, map[string]any{
			"kind":         "prompt",
			"name":         "agent",
			"model":        "chat",
			"instructions": "Help the user.",
			"deployments": []any{
				map[string]any{
					"name":  "chat",
					"model": map[string]any{"name": "gpt-4.1-mini", "version": "2025-04-14"},
					"sku":   map[string]any{"name": "GlobalStandard", "capacity": 10},
				},
			},
		}),
	}
	proj := &azdext.ProjectConfig{
		Path:     t.TempDir(),
		Services: map[string]*azdext.ServiceConfig{"agent": service},
	}

	_, err := predeployHandler(t.Context(), client, &azdext.ServiceEventArgs{
		Project: proj,
		Service: service,
	})
	require.NoError(t, err)
	assert.Empty(t, env.values["dev"]["AI_PROJECT_DEPLOYMENTS"],
		"predeploy must not seed AI_PROJECT_DEPLOYMENTS from legacy service declarations")

	require.NoError(t, preprovisionHandler(t.Context(), client, &azdext.ProjectEventArgs{Project: proj}))
	assert.Contains(t, env.values["dev"]["AI_PROJECT_DEPLOYMENTS"], `\"name\":\"chat\"`,
		"preprovision continues to seed AI_PROJECT_DEPLOYMENTS from legacy service declarations")
}

func TestPrepareContainerSettings_AppliesSettingsInMemory(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		legacy     bool
		resources  map[string]any
		wantCPU    string
		wantMemory string
	}{
		{
			name: "inline explicit resources",
			resources: map[string]any{
				"cpu":    "0.25",
				"memory": "0.5Gi",
			},
			wantCPU:    "0.25",
			wantMemory: "0.5Gi",
		},
		{
			name: "inline missing memory",
			resources: map[string]any{
				"cpu": "1",
			},
			wantCPU:    "1",
			wantMemory: project.DefaultMemory,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			props, err := structpb.NewStruct(map[string]any{
				"kind":        "hosted",
				"name":        "my-chat-agent",
				"customField": "preserved",
				"container": map[string]any{
					"resources": tt.resources,
				},
			})
			require.NoError(t, err)

			svc := &azdext.ServiceConfig{
				Name:  "agent",
				Host:  AiAgentHost,
				Image: "myregistry.azurecr.io/my-agent:${MY_TAG}",
			}
			if tt.legacy {
				svc.Config = props
			} else {
				svc.AdditionalProperties = props
			}

			require.NoError(t, prepareContainerSettings(svc, t.TempDir()))

			cfg, err := project.LoadServiceTargetAgentConfig(svc)
			require.NoError(t, err)
			require.NotNil(t, cfg.Container)
			require.NotNil(t, cfg.Container.Resources)
			require.Equal(t, tt.wantCPU, cfg.Container.Resources.Cpu)
			require.Equal(t, tt.wantMemory, cfg.Container.Resources.Memory)
			require.Equal(t, "myregistry.azurecr.io/my-agent:${MY_TAG}", svc.Image)
			require.Equal(t, "preserved",
				project.ServiceConfigProps(svc).GetFields()["customField"].GetStringValue())
		})
	}
}

func TestPrepareContainerSettings_RejectsNestedAgentConfigBeforeMutation(t *testing.T) {
	t.Parallel()

	config, err := structpb.NewStruct(map[string]any{
		"kind": "hosted",
		"name": "agent",
	})
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{
		Name:   "agent",
		Host:   AiAgentHost,
		Config: config,
	}
	before := config.AsMap()

	err = prepareContainerSettings(svc, t.TempDir())

	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	require.Equal(t, exterrors.CodeDeprecatedAgentServiceConfig, localErr.Code)
	require.Equal(t, before, svc.GetConfig().AsMap())
	require.Nil(t, svc.GetAdditionalProperties())
}

func TestPrepareContainerSettings_ValidatesResourceReferences(t *testing.T) {
	t.Parallel()
	for _, scope := range []string{"container", "resources"} {
		for _, valid := range []bool{false, true} {
			t.Run(scope+"/"+strconv.FormatBool(valid), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				resources := map[string]any{"cpu": "4", "memory": "8Gi"}
				if !valid {
					resources = map[string]any{"core": "4", "memory": "8Gi"}
				}
				fragment := any(resources)
				container := map[string]any{"resources": map[string]any{"$ref": "./resources.json"}}
				if scope == "container" {
					fragment = map[string]any{"resources": resources}
					container = map[string]any{"$ref": "./resources.json"}
				}
				data, err := json.Marshal(fragment)
				require.NoError(t, err)
				path := filepath.Join(root, "resources.json")
				require.NoError(t, os.WriteFile(path, data, 0o600))
				svc := &azdext.ServiceConfig{
					Name: "agent", Host: AiAgentHost,
					AdditionalProperties: mustStruct(t, map[string]any{
						"kind": "hosted", "name": "agent", "container": container,
						"deployments": []any{map[string]any{"$ref": "./missing-deployment.yaml"}},
					}),
				}

				err = prepareContainerSettings(svc, root)

				if valid {
					require.NoError(t, err)
					cfg, err := project.LoadServiceTargetAgentConfig(svc)
					require.NoError(t, err)
					require.Equal(t, "4", cfg.Container.Resources.Cpu)
					require.Equal(t, "8Gi", cfg.Container.Resources.Memory)
				} else {
					require.ErrorContains(t, err, "core")
				}
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, data, after)
				require.Equal(t, "./missing-deployment.yaml",
					svc.AdditionalProperties.GetFields()["deployments"].GetListValue().
						Values[0].GetStructValue().GetFields()["$ref"].GetStringValue())
			})
		}
	}
}

func TestResourceValidationBeforeLifecycleSideEffects(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"inline", "root-ref"} {
		for _, event := range []string{"preprovision", "predeploy"} {
			t.Run(source+"/"+event, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				values := map[string]any{
					"kind": "hosted", "name": "agent",
					"container": map[string]any{"resources": map[string]any{"core": "4", "memory": "1Gi"}},
				}
				content := map[string]any{"name": "test", "services": map[string]any{"agent": values}}
				data, err := yaml.Marshal(content)
				require.NoError(t, err)
				projectPath := filepath.Join(root, "azure.yaml")
				require.NoError(t, os.WriteFile(projectPath, data, 0o600))
				if source == "root-ref" {
					definition, err := json.Marshal(values)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(root, "agent.json"), definition, 0o600))
					values = map[string]any{"$ref": "./agent.json"}
				}
				svc := &azdext.ServiceConfig{
					Name: "agent", Host: AiAgentHost, AdditionalProperties: mustStruct(t, values),
				}
				proj := &azdext.ProjectConfig{Path: root, Services: map[string]*azdext.ServiceConfig{"agent": svc}}
				before := proto.CloneOf(proj)

				// A nil client proves validation precedes environment, auth and Azure calls.
				if event == "preprovision" {
					err = preprovisionHandler(t.Context(), nil, &azdext.ProjectEventArgs{Project: proj})
				} else {
					response, predeployErr := predeployHandler(
						t.Context(), nil, &azdext.ServiceEventArgs{Project: proj, Service: svc},
					)
					require.Nil(t, response)
					err = predeployErr
				}

				require.ErrorContains(t, err, "core")
				require.True(t, proto.Equal(before, proj))
				after, err := os.ReadFile(projectPath)
				require.NoError(t, err)
				require.Equal(t, data, after)
				_, err = os.Stat(filepath.Join(root, ".azure"))
				require.True(t, errors.Is(err, os.ErrNotExist))
			})
		}
	}
}

func TestValidateRuntimeAgentSources_PreservesNonAgentConfig(t *testing.T) {
	t.Parallel()

	config, err := structpb.NewStruct(map[string]any{
		"custom": "value",
	})
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{
		Name:   "web",
		Host:   "containerapp",
		Config: config,
	}
	before := config.AsMap()

	require.NoError(t, project.ValidateRuntimeAgentSources(svc))
	require.Equal(t, before, svc.GetConfig().AsMap())
}

// TestPostdeployHandler_NonHostedAgent_NoOp verifies postdeployHandler returns nil
// without any RPC calls when the service is an agent but not a hosted agent (no agent.yaml
// with kind: hostedAgent). With service-level event handlers, the core filters by host type,
// so this handler is only invoked for azure.ai.agent services.
func TestPostdeployHandler_NonHostedAgent_NoOp(t *testing.T) {
	t.Parallel()

	// Use a temp dir + explicit RelativePath so isHostedAgentService deterministically
	// returns false (no agent.yaml present) regardless of the test working directory.
	args := &azdext.ServiceEventArgs{
		Project: &azdext.ProjectConfig{
			Path: t.TempDir(),
		},
		Service: &azdext.ServiceConfig{Name: "my-agent", Host: AiAgentHost, RelativePath: "."},
	}

	// nil azdClient — the early return must fire before any RPC call.
	if err := postdeployHandler(t.Context(), nil, args); err != nil {
		t.Fatalf("expected no error for non-hosted agent service, got: %v", err)
	}
}

// TestPostdeployHandler_InlinePrompt_EntersPostdeployPath verifies an inline
// `kind: prompt` service is recognized by postdeploy rather than returning
// through the non-agent early exit.
func TestPostdeployHandler_InlinePrompt_EntersPostdeployPath(t *testing.T) {
	t.Parallel()

	envServer := &testEnvironmentServiceServer{
		current: &azdext.Environment{Name: "dev"},
	}
	azdClient := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})

	args := &azdext.ServiceEventArgs{
		Project: &azdext.ProjectConfig{Path: t.TempDir()},
		Service: &azdext.ServiceConfig{
			Name: "assistant",
			Host: AiAgentHost,
			AdditionalProperties: mustStruct(t, map[string]any{
				"kind":         "prompt",
				"name":         "assistant",
				"model":        "gpt-5-mini",
				"instructions": "Be helpful.",
			}),
		},
	}

	require.NoError(t, postdeployHandler(t.Context(), azdClient, args))
	require.Equal(t, 1, envServer.getCurrentCalls,
		"inline prompt services must gather postdeploy inputs before best-effort reporting")
}

// TestPostdeployHandler_MissingTelemetryEnv_ReturnsNil verifies that a hosted
// agent whose environment is missing the optional telemetry inputs
// (FOUNDRY_PROJECT_ENDPOINT / AZURE_TENANT_ID) does NOT fail the post-deploy
// hook. Since the client-side agent-identity RBAC assignment was removed, this
// endpoint/tenant/credential setup now feeds only best-effort optimization
// reporting, so a missing value is logged and skipped rather than propagated as
// an error that would fail an otherwise-successful deploy (PR #8941 follow-up).
func TestPostdeployHandler_MissingTelemetryEnv_ReturnsNil(t *testing.T) {
	t.Parallel()

	// Lay down a minimal hosted agent.yaml so isHostedAgentService returns true
	// and the handler proceeds past the non-hosted early return.
	projectRoot := t.TempDir()
	serviceDir := filepath.Join(projectRoot, "echo")
	if err := os.MkdirAll(serviceDir, 0o750); err != nil {
		t.Fatalf("failed to create service dir: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(serviceDir, "agent.yaml"),
		[]byte("kind: hostedAgent\nname: echo\n"), 0o600); err != nil {
		t.Fatalf("failed to write agent.yaml: %v", err)
	}

	tests := []struct {
		name   string
		values map[string]map[string]string
	}{
		{
			name:   "FOUNDRY_PROJECT_ENDPOINT not set",
			values: nil, // GetValue returns an empty value for every missing key
		},
		{
			name:   "FOUNDRY_PROJECT_ENDPOINT empty",
			values: map[string]map[string]string{"dev": {"FOUNDRY_PROJECT_ENDPOINT": ""}},
		},
		{
			name: "AZURE_TENANT_ID not set",
			values: map[string]map[string]string{
				"dev": {"FOUNDRY_PROJECT_ENDPOINT": "https://example.services.ai.azure.com/api/projects/p"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			envServer := &testEnvironmentServiceServer{
				current: &azdext.Environment{Name: "dev"},
				values:  tt.values,
			}
			azdClient := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})

			args := &azdext.ServiceEventArgs{
				Project: &azdext.ProjectConfig{Path: projectRoot},
				Service: &azdext.ServiceConfig{Name: "echo", Host: AiAgentHost, RelativePath: "echo"},
			}

			if err := postdeployHandler(t.Context(), azdClient, args); err != nil {
				t.Fatalf("expected nil (best-effort telemetry setup must not fail deploy), got: %v", err)
			}
		})
	}
}

func TestIsHostedAgentServiceRejectsTraversal(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	projectRoot := filepath.Join(parent, "project")
	outside := filepath.Join(parent, "outside")
	if err := os.MkdirAll(projectRoot, 0o750); err != nil {
		t.Fatalf("failed to create project root: %v", err)
	}
	if err := os.MkdirAll(outside, 0o750); err != nil {
		t.Fatalf("failed to create outside directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "agent.yaml"), []byte("kind: hostedAgent\n"), 0o600); err != nil {
		t.Fatalf("failed to write outside agent.yaml: %v", err)
	}

	svc := &azdext.ServiceConfig{Name: "echo", Host: AiAgentHost, RelativePath: "../outside"}
	proj := &azdext.ProjectConfig{Path: projectRoot}

	if isHostedAgentService(svc, proj) {
		t.Fatal("expected traversal service path to be rejected")
	}
}

func TestPrepareContainerSettings_ResolvesFileRefInMemory(
	t *testing.T,
) {
	t.Parallel()

	root := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "agent.yaml"),
		[]byte(
			"kind: hosted\n"+
				"name: echo\n"+
				"container:\n"+
				"  resources:\n"+
				"    cpu: \"2\"\n"+
				"    memory: 4Gi\n",
		),
		0o600,
	))
	props, err := structpb.NewStruct(map[string]any{
		"$ref": "./agent.yaml",
	})
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{
		Name:                 "echo",
		Host:                 AiAgentHost,
		RelativePath:         "src/echo",
		AdditionalProperties: props,
	}
	err = prepareContainerSettings(svc, root)

	require.NoError(t, err)
	require.Equal(t, "src/echo", svc.GetRelativePath())
	cfg, err := project.LoadServiceTargetAgentConfig(svc)
	require.NoError(t, err)
	require.NotNil(t, cfg.Container)
	require.NotNil(t, cfg.Container.Resources)
	require.Equal(t, "2", cfg.Container.Resources.Cpu)
	require.Equal(t, "4Gi", cfg.Container.Resources.Memory)
}

func TestPrepareContainerSettings_PreservesNestedFileRef(t *testing.T) {
	t.Parallel()

	props, err := structpb.NewStruct(map[string]any{
		"kind": "hosted",
		"name": "echo",
		"deployments": []any{
			map[string]any{"$ref": "./missing-deployment.yaml"},
		},
	})
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{
		Name:                 "echo",
		Host:                 AiAgentHost,
		AdditionalProperties: props,
	}
	err = prepareContainerSettings(svc, t.TempDir())

	require.NoError(t, err)
	deployments, ok := svc.GetAdditionalProperties().
		AsMap()["deployments"].([]any)
	require.True(t, ok)
	require.Len(t, deployments, 1)
	deployment, ok := deployments[0].(map[string]any)
	require.True(t, ok)
	require.Equal(
		t,
		"./missing-deployment.yaml",
		deployment["$ref"],
	)
	cfg, err := project.LoadServiceTargetAgentConfig(svc)
	require.NoError(t, err)
	require.NotNil(t, cfg.Container)
	require.NotNil(t, cfg.Container.Resources)
	require.Equal(t, project.DefaultCpu, cfg.Container.Resources.Cpu)
	require.Equal(t, project.DefaultMemory, cfg.Container.Resources.Memory)
}

func TestPrepareContainerSettings_EgressReferences(t *testing.T) {
	for _, nested := range []bool{false, true} {
		t.Run(strconv.FormatBool(nested), func(t *testing.T) {
			root := t.TempDir()
			contents := "credentialRules:\n  - name: storage\n    type: entra\n    identity: agent\n" +
				"    resource: https://storage.azure.com\n    mode: real\n"
			var policy any = map[string]any{"$ref": "./policy.yaml"}
			if nested {
				contents = "name: storage\ntype: entra\nidentity: agent\nresource: https://storage.azure.com\nmode: real\n"
				policy = map[string]any{"credentialRules": []any{map[string]any{"$ref": "./policy.yaml"}}}
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, "policy.yaml"), []byte(contents), 0o600))
			props, err := structpb.NewStruct(map[string]any{
				"kind": "hosted", "name": "test-agent", "egressPolicy": policy,
				"protocols": []any{map[string]any{"protocol": "invocations", "version": "2.0.0"}},
			})
			require.NoError(t, err)
			svc := &azdext.ServiceConfig{Name: "test-agent", Host: AiAgentHost, AdditionalProperties: props}
			_, err = project.ValidateAgentServiceDefinition(svc, root)
			require.ErrorContains(t, err, "file references inside egressPolicy are not supported")
			require.ErrorContains(t, prepareContainerSettings(svc, root),
				"file references inside egressPolicy are not supported")
			actual, err := os.ReadFile(filepath.Join(root, "policy.yaml"))
			require.NoError(t, err)
			require.Equal(t, contents, string(actual))
		})
	}
}

func TestPrepareContainerSettings_InvalidEgressReferences(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(strconv.FormatBool(missing), func(t *testing.T) {
			root := t.TempDir()
			if !missing {
				require.NoError(t, os.WriteFile(filepath.Join(root, "policy.yaml"),
					[]byte("credentialrules: []\n"), 0o600))
			}
			props, err := structpb.NewStruct(map[string]any{
				"kind": "hosted", "name": "test-agent", "egressPolicy": map[string]any{"$ref": "./policy.yaml"},
			})
			require.NoError(t, err)
			svc := &azdext.ServiceConfig{Name: "test-agent", Host: AiAgentHost, AdditionalProperties: props}
			require.Error(t, prepareContainerSettings(svc, root))
			require.NotContains(t, svc.AdditionalProperties.AsMap(), "container")
		})
	}
}

func TestPrepareContainerSettings_ToolboxFileRefOwnership(t *testing.T) {
	t.Parallel()
	for _, definition := range []bool{false, true} {
		t.Run(strconv.FormatBool(definition), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			contents := "name: tools\n"
			if definition {
				contents += "tools: []\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, "toolbox.yaml"), []byte(contents), 0o600))
			props, err := structpb.NewStruct(map[string]any{
				"kind": "hosted", "name": "agent",
				"toolboxes": []any{map[string]any{"$ref": "./toolbox.yaml"}},
			})
			require.NoError(t, err)
			svc := &azdext.ServiceConfig{Name: "agent", Host: AiAgentHost, AdditionalProperties: props}
			err = prepareContainerSettings(svc, root)
			if definition {
				require.ErrorContains(t, err, "azure.ai.toolbox services")
			} else {
				require.NoError(t, err)
				cfg, err := project.LoadServiceTargetAgentConfig(svc)
				require.NoError(t, err)
				require.Equal(t, []project.Toolbox{{Name: "tools"}}, cfg.Toolboxes)
			}
		})
	}
}

func TestPrepareContainerSettings_NormalizesInlineEnvironment(t *testing.T) {
	t.Parallel()

	props, err := structpb.NewStruct(map[string]any{
		"kind": "hosted",
		"name": "echo",
		"env": map[string]any{
			"ENABLED": true,
		},
	})
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{
		Name:                 "echo",
		Host:                 AiAgentHost,
		AdditionalProperties: props,
	}
	err = prepareContainerSettings(svc, t.TempDir())

	require.NoError(t, err)
	require.Equal(
		t,
		"true",
		svc.GetAdditionalProperties().
			GetFields()["env"].GetStructValue().
			GetFields()["ENABLED"].GetStringValue(),
	)
}

func TestPrepareContainerSettings_WithoutProperties(t *testing.T) {
	t.Parallel()

	svc := &azdext.ServiceConfig{Name: "echo", Host: AiAgentHost}
	err := prepareContainerSettings(svc, t.TempDir())

	require.NoError(t, err)
	cfg, err := project.LoadServiceTargetAgentConfig(svc)
	require.NoError(t, err)
	require.NotNil(t, cfg.Container)
	require.NotNil(t, cfg.Container.Resources)
	require.Equal(t, project.DefaultCpu, cfg.Container.Resources.Cpu)
	require.Equal(t, project.DefaultMemory, cfg.Container.Resources.Memory)
}

func TestKindEnvUpdateRejectsTraversal(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	projectRoot := filepath.Join(parent, "project")
	outside := filepath.Join(parent, "outside")
	if err := os.MkdirAll(projectRoot, 0o750); err != nil {
		t.Fatalf("failed to create project root: %v", err)
	}
	if err := os.MkdirAll(outside, 0o750); err != nil {
		t.Fatalf("failed to create outside directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "agent.yaml"), []byte("kind: hostedAgent\n"), 0o600); err != nil {
		t.Fatalf("failed to write outside agent.yaml: %v", err)
	}

	svc := &azdext.ServiceConfig{Name: "echo", Host: AiAgentHost, RelativePath: "../outside"}
	proj := &azdext.ProjectConfig{Path: projectRoot}

	err := kindEnvUpdate(t.Context(), nil, proj, svc, "dev")

	if err == nil || !strings.Contains(err.Error(), "invalid service path") {
		t.Fatalf("expected invalid service path error, got: %v", err)
	}
}

// TestKindEnvUpdate_NoAgentYaml_IsNoOp covers the bicepless inline-agents
// path: agents declared inline in azure.yaml under
// `services.<name>.agents[]` don't require an on-disk agent.yaml.
// preprovision's kindEnvUpdate must short-circuit cleanly when the
// file is missing, NOT return "failed to read YAML file" (the bug
// described in test-results-bicepless.md Finding #3).
//
// Verified by passing a nil azdClient: if kindEnvUpdate progressed to
// the only meaningful side effect (setEnvVar for kind=hosted), it
// would nil-panic. Returning nil before that point is the contract
// we're locking in.
func TestKindEnvUpdate_NoAgentYaml_IsNoOp(t *testing.T) {
	t.Parallel()

	projectRoot := t.TempDir()
	// RelativePath points into projectRoot but we deliberately do NOT
	// write an agent.yaml there -- this is the inline-agents shape.
	svc := &azdext.ServiceConfig{Name: "inline-agent", Host: AiAgentHost, RelativePath: "."}
	proj := &azdext.ProjectConfig{Path: projectRoot}

	err := kindEnvUpdate(t.Context(), nil, proj, svc, "dev")
	require.NoError(t, err,
		"missing agent.yaml on the bicepless inline-agents path must NOT error; "+
			"see test-results-bicepless.md Finding #3 for the bug this guards against")
}

func TestKindEnvUpdate_UnreferencedInvalidYamlIsIgnored(t *testing.T) {
	t.Parallel()

	projectRoot := t.TempDir()
	// Write a syntactically-fine but semantically-invalid agent.yaml
	// (kind not in the allowed set). ValidateAgentDefinition should
	// reject it.
	require.NoError(t, os.WriteFile(
		filepath.Join(projectRoot, "agent.yaml"),
		[]byte("name: x\nkind: not-a-real-kind\n"),
		0o600,
	))

	svc := &azdext.ServiceConfig{Name: "agent", Host: AiAgentHost, RelativePath: "."}
	proj := &azdext.ProjectConfig{Path: projectRoot}

	err := kindEnvUpdate(t.Context(), nil, proj, svc, "dev")
	require.NoError(t, err)
}

func TestParseConnectionIDs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		json      string
		expected  map[string]string
		wantError bool
	}{
		{
			name:     "valid array",
			json:     `[{"name":"my-conn","id":"/subscriptions/123/resourceGroups/rg/providers/Microsoft.CognitiveServices/accounts/ai/projects/proj/connections/my-conn"}]`,
			expected: map[string]string{"my-conn": "/subscriptions/123/resourceGroups/rg/providers/Microsoft.CognitiveServices/accounts/ai/projects/proj/connections/my-conn"},
		},
		{
			name:     "empty string",
			json:     "",
			expected: map[string]string{},
		},
		{
			name:     "empty array",
			json:     "[]",
			expected: map[string]string{},
		},
		{
			name:      "invalid JSON",
			json:      "not-json",
			wantError: true,
		},
		{
			name: "multiple connections",
			json: `[{"name":"conn-a","id":"id-a"},{"name":"conn-b","id":"id-b"}]`,
			expected: map[string]string{
				"conn-a": "id-a",
				"conn-b": "id-b",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseConnectionIDs(tt.json)
			if tt.wantError {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(result) != len(tt.expected) {
				t.Fatalf("got %d entries, want %d", len(result), len(tt.expected))
			}
			for k, v := range tt.expected {
				if result[k] != v {
					t.Errorf("key %q: got %q, want %q", k, result[k], v)
				}
			}
		})
	}
}

func TestResolveToolboxConnectionIDs(t *testing.T) {
	t.Parallel()

	connIDs := map[string]string{
		"github_mcp_connection": "/subscriptions/123/connections/github_mcp_connection",
	}

	toolbox := project.Toolbox{
		Name: "test",
		Tools: []map[string]any{
			{"type": "web_search"},
			{"type": "mcp", "project_connection_id": "{{ github_mcp_connection }}"},
			{"type": "mcp", "project_connection_id": "unknown_conn"},
			{"type": "mcp", "project_connection_id": "github_mcp_connection"},
		},
	}

	resolveToolboxConnectionIDs(&toolbox, connIDs)

	// Tool without project_connection_id: unchanged
	if _, has := toolbox.Tools[0]["project_connection_id"]; has {
		t.Error("tool 0 should not have project_connection_id")
	}

	// Template ref {{ name }}: resolved to ARM ID
	if toolbox.Tools[1]["project_connection_id"] != "/subscriptions/123/connections/github_mcp_connection" {
		t.Errorf("tool 1 project_connection_id = %v, want ARM ID",
			toolbox.Tools[1]["project_connection_id"])
	}

	// Unknown connection: left as-is
	if toolbox.Tools[2]["project_connection_id"] != "unknown_conn" {
		t.Errorf("tool 2 project_connection_id = %v, want 'unknown_conn'",
			toolbox.Tools[2]["project_connection_id"])
	}

	// Bare name (no braces): also resolved
	if toolbox.Tools[3]["project_connection_id"] != "/subscriptions/123/connections/github_mcp_connection" {
		t.Errorf("tool 3 project_connection_id = %v, want ARM ID",
			toolbox.Tools[3]["project_connection_id"])
	}
}

func TestEnrichToolboxFromConnectionsUsesAllConnectionTypes(t *testing.T) {
	t.Parallel()

	config := &project.ServiceTargetAgentConfig{
		Connections: []project.Connection{
			{
				Name:   "shared-mcp",
				Target: "https://shared.example.com/mcp/",
			},
		},
		ToolConnections: []project.ToolConnection{
			{
				Name:   "tool-mcp",
				Target: "https://tool.example.com/mcp/",
			},
		},
	}
	testToolbox := project.Toolbox{
		Name: "test",
		Tools: []map[string]any{
			{"type": "mcp", "project_connection_id": "shared-mcp"},
			{"type": "mcp", "project_connection_id": "tool-mcp"},
			{"type": "mcp", "project_connection_id": "missing-mcp"},
		},
	}

	enrichToolboxFromConnections(&testToolbox, toolboxConnectionsByName(config))

	if testToolbox.Tools[0]["server_url"] != "https://shared.example.com/mcp/" {
		t.Errorf("tool 0 server_url = %v", testToolbox.Tools[0]["server_url"])
	}
	if testToolbox.Tools[0]["server_label"] != "shared-mcp" {
		t.Errorf("tool 0 server_label = %v", testToolbox.Tools[0]["server_label"])
	}
	if testToolbox.Tools[1]["server_url"] != "https://tool.example.com/mcp/" {
		t.Errorf("tool 1 server_url = %v", testToolbox.Tools[1]["server_url"])
	}
	if testToolbox.Tools[1]["server_label"] != "tool-mcp" {
		t.Errorf("tool 1 server_label = %v", testToolbox.Tools[1]["server_label"])
	}
	if _, has := testToolbox.Tools[2]["server_url"]; has {
		t.Errorf("tool 2 should not have server_url")
	}
}

func TestResolveTemplateRef(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  string
	}{
		{"{{ my_conn }}", "my_conn"},
		{"{{my_conn}}", "my_conn"},
		{"{{  spaced  }}", "spaced"},
		{"my_conn", "my_conn"},
		{"", ""},
		{"{not_template}", "{not_template}"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			t.Parallel()
			if got := resolveTemplateRef(tt.input); got != tt.want {
				t.Errorf("resolveTemplateRef(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestAgentListenersDoNotProjectSplitConnections(t *testing.T) {
	t.Setenv(featureflags.A2A.EnvVar, "true")

	for _, event := range []string{"preprovision", "predeploy"} {
		t.Run(event, func(t *testing.T) {
			envServer := &testEnvironmentServiceServer{
				current: &azdext.Environment{Name: "dev"},
				values: map[string]map[string]string{"dev": {
					"AI_PROJECT_CONNECTIONS":            "owned-by-connections",
					"AI_PROJECT_CONNECTION_CREDENTIALS": "owned-secret-state",
				}},
			}
			client := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})
			agent := agentService(t, "agent", project.ToolConnection{Name: "runtime", Target: "${AGENT_ENDPOINT}"})
			agent.AdditionalProperties.Fields["kind"] = structpb.NewStringValue("prompt-voice")
			agent.AdditionalProperties.Fields["name"] = structpb.NewStringValue("agent")
			agent.AdditionalProperties.Fields["model"], _ = structpb.NewValue(map[string]any{"id": "gpt-realtime"})
			connection := connectionService(t, "search", project.Connection{
				Name: "search", Target: "${SEARCH_ENDPOINT}", Credentials: map[string]any{"key": "${SEARCH_KEY}"},
			})
			// Invalid sibling refs must be left for the owning extension too.
			invalid, err := structpb.NewStruct(map[string]any{"$ref": "./missing-connection.yaml"})
			require.NoError(t, err)
			proj := &azdext.ProjectConfig{Path: t.TempDir(), Services: map[string]*azdext.ServiceConfig{
				"agent": agent, "search": connection,
				"unresolved": {Name: "unresolved", Host: AiConnectionHost, AdditionalProperties: invalid},
			}}
			before := connection.GetConfig().AsMap()
			if event == "preprovision" {
				err = preprovisionHandler(t.Context(), client, &azdext.ProjectEventArgs{Project: proj})
			} else {
				_, err = predeployHandler(t.Context(), client, &azdext.ServiceEventArgs{Project: proj, Service: agent})
			}
			require.NoError(t, err)
			require.Equal(t, before, connection.GetConfig().AsMap())
			require.Equal(t, "owned-by-connections", envServer.values["dev"]["AI_PROJECT_CONNECTIONS"])
			require.Equal(t, "owned-secret-state", envServer.values["dev"]["AI_PROJECT_CONNECTION_CREDENTIALS"])
			require.Contains(t, envServer.values["dev"]["AI_PROJECT_TOOL_CONNECTIONS"], "runtime")
			require.Contains(t, envServer.values["dev"]["AI_PROJECT_TOOL_CONNECTIONS"], "${AGENT_ENDPOINT}")
		})
	}
}

func TestPreprovisionValidatesAllAgentServicesBeforeEnvironmentMutation(t *testing.T) {
	t.Setenv("AGENT_DEFINITION_PATH", "")

	activityProps, err := structpb.NewStruct(map[string]any{
		"kind": "hosted",
		"name": "activity-agent",
		"protocols": []any{
			map[string]any{"protocol": "activity", "version": "2.0.0"},
		},
	})
	require.NoError(t, err)
	invalidConfig, err := structpb.NewStruct(map[string]any{
		"kind": "hosted",
		"name": "invalid-agent",
	})
	require.NoError(t, err)
	nonAgentConfig, err := structpb.NewStruct(map[string]any{"custom": "preserved"})
	require.NoError(t, err)

	envServer := &testEnvironmentServiceServer{
		current: &azdext.Environment{Name: "dev"},
		values: map[string]map[string]string{"dev": {
			"AZURE_SUBSCRIPTION_ID": "sub",
			"AZURE_RESOURCE_GROUP":  "rg",
		}},
	}
	client := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})
	proj := &azdext.ProjectConfig{
		Path: t.TempDir(),
		Services: map[string]*azdext.ServiceConfig{
			"a-activity": {
				Name:                 "a-activity",
				Host:                 AiAgentHost,
				AdditionalProperties: activityProps,
			},
			"middle-web": {
				Name:   "middle-web",
				Host:   "containerapp",
				Config: nonAgentConfig,
			},
			"z-invalid": {
				Name:   "z-invalid",
				Host:   AiAgentHost,
				Config: invalidConfig,
			},
		},
	}

	err = preprovisionHandler(t.Context(), client, &azdext.ProjectEventArgs{Project: proj})

	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	require.Equal(t, exterrors.CodeDeprecatedAgentServiceConfig, localErr.Code)
	require.Empty(t, envServer.setKeys)
	require.Zero(t, envServer.getCurrentCalls)
	require.Zero(t, envServer.getValuesCalls)
	require.Equal(t, map[string]any{"custom": "preserved"}, nonAgentConfig.AsMap())
}

func TestPredeployValidatesAllAgentServicesBeforeMutation(t *testing.T) {
	const (
		missingSuggestion = "add the direct agent definition to the azure.ai.agent service in azure.yaml, " +
			"or add an explicit root $ref on the service entry to a direct agent definition"
		nestedSuggestion = "move the agent definition to service-level properties in azure.yaml, " +
			"or add an explicit root $ref on the service entry to a direct agent definition"
		overrideSuggestion = "unset AGENT_DEFINITION_PATH, then move the agent definition to " +
			"the azure.ai.agent service in azure.yaml, or add an explicit root $ref on the service entry to a direct agent definition"
		legacySuggestion = "move the direct agent definition into the azure.ai.agent service in azure.yaml, " +
			"or move any env, project, language, image, or docker fields onto the service before adding " +
			"an explicit root $ref on the service entry to the remaining direct definition"
	)

	tests := []struct {
		name           string
		definitionPath string
		setupInvalid   func(t *testing.T, root string) map[string]*azdext.ServiceConfig
		wantCode       string
		wantSuggestion string
		wantMessage    string
	}{
		{
			name: "missing definition",
			setupInvalid: func(t *testing.T, _ string) map[string]*azdext.ServiceConfig {
				t.Helper()
				return map[string]*azdext.ServiceConfig{
					"a-invalid": {Name: "a-invalid", Host: AiAgentHost},
				}
			},
			wantCode:       exterrors.CodeAgentDefinitionNotFound,
			wantSuggestion: missingSuggestion,
		},
		{
			name: "nested agent config",
			setupInvalid: func(t *testing.T, _ string) map[string]*azdext.ServiceConfig {
				t.Helper()
				return map[string]*azdext.ServiceConfig{
					"a-invalid": {
						Name: "a-invalid",
						Host: AiAgentHost,
						Config: mustStruct(t, map[string]any{
							"kind": "prompt", "name": "invalid", "model": "gpt-4.1",
						}),
					},
				}
			},
			wantCode:       exterrors.CodeDeprecatedAgentServiceConfig,
			wantSuggestion: nestedSuggestion,
		},
		{
			name:           "definition path override",
			definitionPath: "missing-override.yaml",
			setupInvalid: func(t *testing.T, _ string) map[string]*azdext.ServiceConfig {
				t.Helper()
				return map[string]*azdext.ServiceConfig{
					"a-invalid": {
						Name: "a-invalid",
						Host: AiAgentHost,
						AdditionalProperties: mustStruct(t, map[string]any{
							"kind": "prompt", "name": "invalid", "model": "gpt-4.1",
						}),
					},
				}
			},
			wantCode:       exterrors.CodeUnsupportedAgentDefinitionPath,
			wantSuggestion: overrideSuggestion,
		},
		{
			name: "implicit legacy file",
			setupInvalid: func(t *testing.T, root string) map[string]*azdext.ServiceConfig {
				t.Helper()
				legacyDir := filepath.Join(root, "legacy")
				require.NoError(t, os.MkdirAll(legacyDir, 0o750))
				require.NoError(t, os.WriteFile(
					filepath.Join(legacyDir, "agent.yaml"),
					[]byte("kind: prompt\nname: invalid\nmodel: gpt-4.1\n"),
					0o600,
				))
				return map[string]*azdext.ServiceConfig{
					"a-invalid": {
						Name: "a-invalid", Host: AiAgentHost, RelativePath: "legacy",
					},
				}
			},
			wantCode:       exterrors.CodeAgentDefinitionNotFound,
			wantSuggestion: legacySuggestion,
		},
		{
			name: "malformed authoritative root ref",
			setupInvalid: func(t *testing.T, root string) map[string]*azdext.ServiceConfig {
				t.Helper()
				require.NoError(t, os.WriteFile(
					filepath.Join(root, "invalid.yaml"),
					[]byte("kind: [not-valid"),
					0o600,
				))
				return map[string]*azdext.ServiceConfig{
					"a-invalid": {
						Name: "a-invalid",
						Host: AiAgentHost,
						AdditionalProperties: mustStruct(t, map[string]any{
							"$ref": "./invalid.yaml",
						}),
					},
				}
			},
			wantMessage: "invalid.yaml",
		},
		{
			name: "deterministic first failing service",
			setupInvalid: func(t *testing.T, _ string) map[string]*azdext.ServiceConfig {
				t.Helper()
				return map[string]*azdext.ServiceConfig{
					"a-missing": {Name: "a-missing", Host: AiAgentHost},
					"z-nested": {
						Name: "z-nested",
						Host: AiAgentHost,
						Config: mustStruct(t, map[string]any{
							"kind": "prompt", "name": "invalid", "model": "gpt-4.1",
						}),
					},
				}
			},
			wantCode:       exterrors.CodeAgentDefinitionNotFound,
			wantSuggestion: missingSuggestion,
			wantMessage:    "a-missing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AGENT_DEFINITION_PATH", tt.definitionPath)
			root := t.TempDir()
			current := &azdext.ServiceConfig{
				Name: "m-current",
				Host: AiAgentHost,
				AdditionalProperties: mustStruct(t, map[string]any{
					"kind": "prompt", "name": "current", "model": "gpt-4.1",
				}),
			}
			nonAgentConfig := mustStruct(t, map[string]any{"custom": "preserved"})
			services := map[string]*azdext.ServiceConfig{
				"m-current": current,
				"web": {
					Name: "web", Host: "containerapp", Config: nonAgentConfig,
				},
			}
			maps.Copy(services, tt.setupInvalid(t, root))
			proj := &azdext.ProjectConfig{Path: root, Services: services}
			before := proto.Clone(proj).(*azdext.ProjectConfig)
			envServer := &testEnvironmentServiceServer{
				current: &azdext.Environment{Name: "dev"},
				values:  map[string]map[string]string{"dev": {}},
			}
			client := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})

			_, err := predeployHandler(t.Context(), client, &azdext.ServiceEventArgs{
				Project: proj,
				Service: current,
			})

			require.Error(t, err)
			if tt.wantCode != "" {
				localErr, ok := errors.AsType[*azdext.LocalError](err)
				require.True(t, ok)
				require.Equal(t, tt.wantCode, localErr.Code)
				require.Equal(t, tt.wantSuggestion, localErr.Suggestion)
			}
			if tt.wantMessage != "" {
				require.ErrorContains(t, err, tt.wantMessage)
			}
			require.True(t, proto.Equal(before, proj))
			require.Zero(t, envServer.getCurrentCalls)
			require.Zero(t, envServer.getValuesCalls)
			require.Empty(t, envServer.setKeys)
			require.Equal(t, map[string]any{"custom": "preserved"}, nonAgentConfig.AsMap())
		})
	}
}

func TestPredeployAcceptsValidDirectAndRootRefServices(t *testing.T) {
	t.Setenv("AGENT_DEFINITION_PATH", "")
	root := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "referenced.yaml"),
		[]byte("kind: prompt\nname: referenced\nmodel: gpt-4.1\ninstructions: Help the user.\n"),
		0o600,
	))
	current := &azdext.ServiceConfig{
		Name: "direct",
		Host: AiAgentHost,
		AdditionalProperties: mustStruct(t, map[string]any{
			"kind": "prompt", "name": "direct", "model": "gpt-4.1", "instructions": "Help the user.",
		}),
	}
	referenced := &azdext.ServiceConfig{
		Name: "referenced",
		Host: AiAgentHost,
		AdditionalProperties: mustStruct(t, map[string]any{
			"$ref": "./referenced.yaml",
		}),
	}
	nonAgentConfig := mustStruct(t, map[string]any{"custom": "preserved"})
	proj := &azdext.ProjectConfig{
		Path: root,
		Services: map[string]*azdext.ServiceConfig{
			"direct":     current,
			"referenced": referenced,
			"web": {
				Name: "web", Host: "containerapp", Config: nonAgentConfig,
			},
		},
	}
	envServer := &testEnvironmentServiceServer{
		current: &azdext.Environment{Name: "dev"},
		values:  map[string]map[string]string{"dev": {}},
	}
	client := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})

	_, err := predeployHandler(t.Context(), client, &azdext.ServiceEventArgs{
		Project: proj,
		Service: current,
	})

	require.NoError(t, err)
	require.Positive(t, envServer.getCurrentCalls)
	require.Equal(t, map[string]any{"custom": "preserved"}, nonAgentConfig.AsMap())
}

func TestPredeployAgentRBACRunsPerService(t *testing.T) {
	t.Setenv("AZD_AGENT_SKIP_ROLE_ASSIGNMENTS", "true")

	prompt := &azdext.ServiceConfig{
		Name: "assistant",
		Host: AiAgentHost,
		AdditionalProperties: mustStruct(t, map[string]any{
			"kind": "prompt", "name": "assistant", "model": "gpt-4.1", "instructions": "Help the user.",
		}),
	}
	hosted := &azdext.ServiceConfig{
		Name: "worker", Host: AiAgentHost,
		AdditionalProperties: mustStruct(t, map[string]any{"kind": "hosted", "name": "worker"}),
	}
	proj := &azdext.ProjectConfig{Path: t.TempDir(), Services: map[string]*azdext.ServiceConfig{
		"assistant": prompt, "worker": hosted,
	}}
	envServer := &testEnvironmentServiceServer{current: &azdext.Environment{Name: "dev"}}
	client := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})

	response, err := predeployHandler(t.Context(), client, &azdext.ServiceEventArgs{Project: proj, Service: prompt})
	require.NoError(t, err)
	require.Empty(t, response.Messages)
	firstCalls := envServer.getCurrentCalls
	require.GreaterOrEqual(t, firstCalls, 2)
	response, err = predeployHandler(t.Context(), client, &azdext.ServiceEventArgs{Project: proj, Service: hosted})
	require.NoError(t, err)
	require.Empty(t, response.Messages)
	require.GreaterOrEqual(t, envServer.getCurrentCalls, firstCalls+2)
}

func TestPredeployVoiceRunsDeveloperRBAC(t *testing.T) {
	t.Setenv("AZD_AGENT_SKIP_ROLE_ASSIGNMENTS", "true")
	for _, kind := range []string{"voice", "prompt-voice"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("AZD_AGENT_SKIP_ROLE_ASSIGNMENTS", "true")
			svc := &azdext.ServiceConfig{
				Name: "voice-agent",
				Host: AiAgentHost,
				AdditionalProperties: mustStruct(t, map[string]any{
					"kind": kind, "name": "voice-agent", "modelType": "managed",
					"model": map[string]any{"id": "gpt-realtime"},
				}),
			}
			proj := &azdext.ProjectConfig{Path: t.TempDir(), Services: map[string]*azdext.ServiceConfig{
				"voice-agent": svc,
			}}
			require.False(t, isHostedAgentService(svc, proj))
			require.False(t, isPromptAgentService(svc, proj))
			envServer := &testEnvironmentServiceServer{current: &azdext.Environment{Name: "dev"}}
			client := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})

			response, err := predeployHandler(t.Context(), client, &azdext.ServiceEventArgs{
				Project: proj, Service: svc,
			})
			require.NoError(t, err)
			require.Empty(t, response.Messages)
			require.GreaterOrEqual(t, envServer.getCurrentCalls, 2)
		})
	}
}

func TestPredeployReturnsPreviewFeatureNotice(t *testing.T) {
	clearPreviewProcess(t)
	t.Setenv(featureflags.MemorySnapshot.EnvVar, "true")
	t.Setenv("AZD_AGENT_SKIP_ROLE_ASSIGNMENTS", "true")
	service := &azdext.ServiceConfig{
		Name: "snapshot-agent",
		Host: AiAgentHost,
		AdditionalProperties: mustStruct(t, map[string]any{
			"kind": "hosted", "name": "snapshot-agent", "enableMemorySnapshot": true,
		}),
	}
	project := &azdext.ProjectConfig{
		Path: t.TempDir(), Services: map[string]*azdext.ServiceConfig{"snapshot-agent": service},
	}
	client := newTestAzdClient(
		t,
		&testEnvironmentServiceServer{current: &azdext.Environment{Name: "dev"}},
		&testWorkflowServiceServer{},
	)

	response, err := predeployHandler(t.Context(), client, &azdext.ServiceEventArgs{
		Project: project,
		Service: service,
	})
	require.NoError(t, err)
	require.Len(t, response.Messages, 1)
	require.Equal(t, azdext.BetaServiceEventMessageWarning, response.Messages[0].Kind)
	require.Contains(t, response.Messages[0].Message, "Preview feature enabled:")
	require.Contains(t, response.Messages[0].Message, featureflags.MemorySnapshot.EnvVar+"=true")
	require.Contains(t, response.Messages[0].Message, "Preview behavior may change.")
}

func TestPredeployWarnsAboutSecretsInCodePackage(t *testing.T) {
	clearPreviewProcess(t)
	t.Setenv("AZD_AGENT_SKIP_ROLE_ASSIGNMENTS", "true")
	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	require.NoError(t, os.MkdirAll(srcDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, ".agentignore"), []byte("!.env\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, ".env"), []byte("API_KEY=secret\n"), 0o600))
	service := &azdext.ServiceConfig{
		Name:         "code-agent",
		Host:         AiAgentHost,
		RelativePath: "src",
		AdditionalProperties: mustStruct(t, map[string]any{
			"kind": "hosted", "name": "code-agent",
			"codeConfiguration": map[string]any{"runtime": "python_3_13", "entryPoint": "main.py"},
		}),
	}
	project := &azdext.ProjectConfig{
		Path: root, Services: map[string]*azdext.ServiceConfig{"code-agent": service},
	}
	packageFile, err := os.CreateTemp(root, "code-*.zip")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(packageFile.Name()) })
	zipWriter := zip.NewWriter(packageFile)
	zipEntry, err := zipWriter.Create(".env")
	require.NoError(t, err)
	_, err = zipEntry.Write([]byte("API_KEY=secret\n"))
	require.NoError(t, err)
	require.NoError(t, zipWriter.Close())
	require.NoError(t, packageFile.Close())

	client := newTestAzdClient(
		t,
		&testEnvironmentServiceServer{current: &azdext.Environment{Name: "dev"}},
		&testWorkflowServiceServer{},
	)

	response, err := predeployHandler(t.Context(), client, &azdext.ServiceEventArgs{
		Project: project,
		Service: service,
		ServiceContext: &azdext.ServiceContext{Package: []*azdext.Artifact{{
			Location: packageFile.Name(),
			Metadata: map[string]string{"type": "code-zip"},
		}}},
	})
	require.NoError(t, err)
	require.Len(t, response.Messages, 1)
	require.Equal(t, azdext.BetaServiceEventMessageWarning, response.Messages[0].Kind)
	require.Contains(t, response.Messages[0].Message, ".agentignore re-includes them: .env")
}

func TestPredeployRejectsDisabledMemorySnapshotBeforeMutation(t *testing.T) {
	clearPreviewProcess(t)
	t.Setenv("AGENT_DEFINITION_PATH", "")
	svc := &azdext.ServiceConfig{
		Name: "snapshot-agent", Host: AiAgentHost,
		AdditionalProperties: mustStruct(t, map[string]any{
			"kind": "hosted", "name": "snapshot-agent", "enableMemorySnapshot": true,
		}),
	}
	proj := &azdext.ProjectConfig{
		Path: t.TempDir(), Services: map[string]*azdext.ServiceConfig{"snapshot-agent": svc},
	}
	before := proto.Clone(proj)
	envServer := &testEnvironmentServiceServer{current: &azdext.Environment{Name: "dev"}}
	client := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})
	response, err := predeployHandler(t.Context(), client, &azdext.ServiceEventArgs{
		Project: proj, Service: svc,
	})
	require.Nil(t, response)
	require.ErrorContains(t, err, featureflags.MemorySnapshot.ID)
	require.True(t, proto.Equal(before, proj))
	require.Zero(t, envServer.getCurrentCalls)
	require.Zero(t, envServer.getValuesCalls)
	require.Empty(t, envServer.setKeys)
}

func TestPredownRejectsUnsupportedRuntimeSourcesBeforeCleanup(t *testing.T) {
	tests := []struct {
		name           string
		definitionPath string
		setup          func(t *testing.T, root string) *azdext.ServiceConfig
		wantCode       string
		wantSuggestion string
	}{
		{
			name:           "definition path override",
			definitionPath: "missing-override.yaml",
			setup: func(t *testing.T, _ string) *azdext.ServiceConfig {
				t.Helper()
				return &azdext.ServiceConfig{
					Name: "agent",
					Host: AiAgentHost,
					AdditionalProperties: mustStruct(t, map[string]any{
						"kind": "prompt", "name": "agent", "model": "gpt-4.1", "instructions": "Help the user.",
					}),
				}
			},
			wantCode: exterrors.CodeUnsupportedAgentDefinitionPath,
			wantSuggestion: "unset AGENT_DEFINITION_PATH, then move the agent definition to " +
				"the azure.ai.agent service in azure.yaml, or add an explicit root $ref on the service entry to a direct agent definition",
		},
		{
			name: "nested config",
			setup: func(t *testing.T, _ string) *azdext.ServiceConfig {
				t.Helper()
				return &azdext.ServiceConfig{
					Name: "agent",
					Host: AiAgentHost,
					Config: mustStruct(t, map[string]any{
						"kind": "prompt", "name": "agent", "model": "gpt-4.1",
					}),
				}
			},
			wantCode: exterrors.CodeDeprecatedAgentServiceConfig,
			wantSuggestion: "move the agent definition to service-level properties in azure.yaml, " +
				"or add an explicit root $ref on the service entry to a direct agent definition",
		},
		{
			name: "implicit legacy file",
			setup: func(t *testing.T, root string) *azdext.ServiceConfig {
				t.Helper()
				require.NoError(t, os.WriteFile(
					filepath.Join(root, "agent.yaml"),
					[]byte("kind: prompt\nname: agent\nmodel: gpt-4.1\n"),
					0o600,
				))
				return &azdext.ServiceConfig{Name: "agent", Host: AiAgentHost, RelativePath: "."}
			},
			wantCode: exterrors.CodeAgentDefinitionNotFound,
			wantSuggestion: "move the direct agent definition into the azure.ai.agent service in azure.yaml, " +
				"or move any env, project, language, image, or docker fields onto the service before adding " +
				"an explicit root $ref on the service entry to the remaining direct definition",
		},
		{
			name: "missing definition",
			setup: func(t *testing.T, _ string) *azdext.ServiceConfig {
				t.Helper()
				return &azdext.ServiceConfig{Name: "agent", Host: AiAgentHost}
			},
			wantCode: exterrors.CodeAgentDefinitionNotFound,
			wantSuggestion: "add the direct agent definition to the azure.ai.agent service in azure.yaml, " +
				"or add an explicit root $ref on the service entry to a direct agent definition",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AGENT_DEFINITION_PATH", tt.definitionPath)
			root := t.TempDir()
			envServer := &testEnvironmentServiceServer{
				current: &azdext.Environment{Name: "dev"},
			}
			client := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})
			err := predownHandler(t.Context(), client, &azdext.ProjectEventArgs{
				Project: &azdext.ProjectConfig{
					Path: root,
					Services: map[string]*azdext.ServiceConfig{
						"agent": tt.setup(t, root),
					},
				},
			})

			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			require.Equal(t, tt.wantCode, localErr.Code)
			require.Equal(t, tt.wantSuggestion, localErr.Suggestion)
			require.Zero(t, envServer.getCurrentCalls)
			require.Zero(t, envServer.getValuesCalls)
			require.Empty(t, envServer.setKeys)
		})
	}
}

func TestPredownRejectsMalformedAuthoritativeRefBeforeCleanup(t *testing.T) {
	t.Setenv("AGENT_DEFINITION_PATH", "")
	for _, tt := range []struct {
		name       string
		ref        any
		definition string
	}{
		{"malformed YAML", "./definition.yaml", "kind: [not-valid"},
		{"missing file", "./missing.yaml", "kind: prompt\n"},
		{"path traversal", "../definition.yaml", "kind: prompt\n"},
		{"non-string ref", true, "kind: prompt\n"},
		{"core field in ref", "./definition.yaml", "kind: prompt\nproject: src\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.WriteFile(
				filepath.Join(root, "definition.yaml"), []byte(tt.definition), 0o600,
			))
			envServer := &testEnvironmentServiceServer{current: &azdext.Environment{Name: "dev"}}
			client := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})
			proj := &azdext.ProjectConfig{
				Path: root,
				Services: map[string]*azdext.ServiceConfig{
					"agent": {
						Name: "agent", Host: AiAgentHost,
						AdditionalProperties: mustStruct(t, map[string]any{
							"$ref": tt.ref,
							"kind": "prompt", "name": "agent", "model": "gpt-4.1", "instructions": "Help.",
						}),
					},
				},
			}
			before := proto.Clone(proj)

			err := predownHandler(t.Context(), client, &azdext.ProjectEventArgs{Project: proj})

			require.Error(t, err)
			require.True(t, proto.Equal(before, proj))
			require.Zero(t, envServer.getCurrentCalls)
			require.Zero(t, envServer.getValuesCalls)
			require.Empty(t, envServer.setKeys)
		})
	}
}

func TestPredownIgnoresPromptDeploymentReadiness(t *testing.T) {
	t.Setenv("AGENT_DEFINITION_PATH", "")
	for _, tt := range []struct {
		name         string
		instructions string
		brokenSkill  bool
		wantError    string
	}{
		{"empty instructions", "", false, "non-empty instructions"},
		{"blank instructions", " \t", false, "non-empty instructions"},
		{"conflicting skill versions", "Help.", true, `conflicting authored versions "1" and "2"`},
	} {
		for _, source := range []string{"direct", "root ref"} {
			t.Run(tt.name+"/"+source, func(t *testing.T) {
				root := t.TempDir()
				propValues := map[string]any{
					"kind": "prompt", "name": "agent", "model": "gpt-4.1", "instructions": tt.instructions,
				}
				if tt.brokenSkill {
					propValues["skills"] = []any{
						map[string]any{"name": "broken", "version": "1"},
						map[string]any{"name": "broken", "version": "2"},
					}
				}
				props := mustStruct(t, propValues)
				if source == "root ref" {
					data, err := json.Marshal(props.AsMap())
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(root, "definition.yaml"), data, 0o600))
					props = mustStruct(t, map[string]any{"$ref": "./definition.yaml"})
				}
				proj := &azdext.ProjectConfig{
					Path: root,
					Services: map[string]*azdext.ServiceConfig{
						"agent": {Name: "agent", Host: AiAgentHost, RelativePath: ".", AdditionalProperties: props},
					},
				}
				before := proto.Clone(proj)
				require.ErrorContains(t, validateRuntimeAgentServices(proj, true), tt.wantError)
				envServer := &testEnvironmentServiceServer{
					current: &azdext.Environment{Name: "dev"},
					values:  map[string]map[string]string{"dev": {}},
				}
				client := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})

				require.NoError(t, predownHandler(t.Context(), client, &azdext.ProjectEventArgs{Project: proj}))

				require.Positive(t, envServer.getCurrentCalls, "cleanup must proceed past definition validation")
				require.Positive(t, envServer.getValuesCalls)
				require.Empty(t, envServer.setKeys)
				require.True(t, proto.Equal(before, proj))
			})
		}
	}
}

func TestLegacyEgressModeAllowsRuntimeAndTeardown(t *testing.T) {
	for _, source := range []string{"inline", "root-ref"} {
		t.Run(source, func(t *testing.T) {
			root := t.TempDir()
			values := map[string]any{"kind": "hosted", "name": "existing-agent",
				"egressPolicy": map[string]any{"mode": "audit"}}
			if source == "root-ref" {
				data, err := json.Marshal(values)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(root, "agent.yaml"), data, 0o600))
				values = map[string]any{"$ref": "./agent.yaml"}
			}
			svc := &azdext.ServiceConfig{Name: "agent", Host: AiAgentHost, RelativePath: ".",
				AdditionalProperties: mustStruct(t, values)}
			proj := &azdext.ProjectConfig{Path: root, Services: map[string]*azdext.ServiceConfig{"agent": svc}}
			before := proto.Clone(proj)
			_, prompt, err := promptDefinitionForService(svc, root, root)
			require.NoError(t, err)
			require.False(t, prompt, "existing Hosted invocation must fall through to its runtime endpoint")
			require.ErrorContains(t, validateRuntimeAgentServices(proj, true), "egressPolicy.mode")
			require.NoError(t, validateRuntimeAgentServices(proj, false))
			envServer := &testEnvironmentServiceServer{current: &azdext.Environment{Name: "dev"},
				values: map[string]map[string]string{"dev": {}}}
			client := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})
			require.NoError(t, predownHandler(t.Context(), client, &azdext.ProjectEventArgs{Project: proj}))
			require.Positive(t, envServer.getCurrentCalls)
			require.True(t, proto.Equal(before, proj), "classification must not remove policy intent from configuration")
		})
	}
}

func TestPredownPreservesValidPromptAndActivityDefinitions(t *testing.T) {
	t.Setenv("AGENT_DEFINITION_PATH", "")

	tests := []struct {
		name  string
		setup func(t *testing.T, root string) *azdext.ServiceConfig
	}{
		{
			name: "direct prompt",
			setup: func(t *testing.T, _ string) *azdext.ServiceConfig {
				t.Helper()
				return &azdext.ServiceConfig{
					Name: "agent",
					Host: AiAgentHost,
					AdditionalProperties: mustStruct(t, map[string]any{
						"kind": "prompt", "name": "agent", "model": "gpt-4.1", "instructions": "Help the user.",
					}),
				}
			},
		},
		{
			name: "root ref prompt",
			setup: func(t *testing.T, root string) *azdext.ServiceConfig {
				t.Helper()
				require.NoError(t, os.WriteFile(
					filepath.Join(root, "definition.yaml"),
					[]byte("kind: prompt\nname: agent\nmodel: gpt-4.1\ninstructions: Help the user.\n"),
					0o600,
				))
				return &azdext.ServiceConfig{
					Name: "agent",
					Host: AiAgentHost,
					AdditionalProperties: mustStruct(t, map[string]any{
						"$ref": "./definition.yaml",
					}),
				}
			},
		},
		{
			name: "direct activity",
			setup: func(t *testing.T, _ string) *azdext.ServiceConfig {
				t.Helper()
				return &azdext.ServiceConfig{
					Name: "agent",
					Host: AiAgentHost,
					AdditionalProperties: mustStruct(t, map[string]any{
						"kind": "hosted",
						"name": "agent",
						"protocols": []any{
							map[string]any{"protocol": "activity", "version": "2.0.0"},
						},
					}),
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			envServer := &testEnvironmentServiceServer{
				current: &azdext.Environment{Name: "dev"},
				values:  map[string]map[string]string{"dev": {}},
			}
			client := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})
			err := predownHandler(t.Context(), client, &azdext.ProjectEventArgs{
				Project: &azdext.ProjectConfig{
					Path: root,
					Services: map[string]*azdext.ServiceConfig{
						"agent": tt.setup(t, root),
					},
				},
			})
			require.NoError(t, err)
		})
	}
}

// ---------------------------------------------------------------------------
// isHostedAgentService
// ---------------------------------------------------------------------------

func TestIsHostedAgentService_HostedKind(t *testing.T) {
	t.Parallel()

	props, err := structpb.NewStruct(map[string]any{"kind": "hosted", "name": "my-agent"})
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{Name: "svc", AdditionalProperties: props}
	proj := &azdext.ProjectConfig{Path: t.TempDir()}

	assert.True(t, isHostedAgentService(svc, proj))
}

func TestIsHostedAgentService_NonHostedKind(t *testing.T) {
	t.Parallel()

	props, err := structpb.NewStruct(map[string]any{"kind": "local", "name": "my-agent"})
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{Name: "svc", AdditionalProperties: props}
	proj := &azdext.ProjectConfig{Path: t.TempDir()}

	assert.False(t, isHostedAgentService(svc, proj))
}

func TestIsHostedAgentService_NoAgentYaml(t *testing.T) {
	t.Parallel()

	svc := &azdext.ServiceConfig{Name: "svc", RelativePath: "."}
	proj := &azdext.ProjectConfig{Path: t.TempDir()}

	assert.False(t, isHostedAgentService(svc, proj))
}

func TestIsHostedAgentService_InvalidYaml(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agent.yaml"),
		[]byte(":::invalid yaml:::"), 0600,
	))

	svc := &azdext.ServiceConfig{Name: "svc", RelativePath: "."}
	proj := &azdext.ProjectConfig{Path: dir}

	assert.False(t, isHostedAgentService(svc, proj))
}

func TestIsHostedAgentService_MissingKindField(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agent.yaml"),
		[]byte("name: my-agent\n"), 0600,
	))

	svc := &azdext.ServiceConfig{Name: "svc", RelativePath: "."}
	proj := &azdext.ProjectConfig{Path: dir}

	assert.False(t, isHostedAgentService(svc, proj))
}

func TestIsHostedAgentService_SubDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	props, err := structpb.NewStruct(map[string]any{"kind": "hosted", "name": "bot"})
	require.NoError(t, err)
	svc := &azdext.ServiceConfig{
		Name: "bot", RelativePath: "agents/bot", AdditionalProperties: props,
	}
	proj := &azdext.ProjectConfig{Path: dir}

	assert.True(t, isHostedAgentService(svc, proj))
}

// ---------------------------------------------------------------------------
// resolveEnvValue / resolveMapValues / resolveAnyValue
// ---------------------------------------------------------------------------

func TestResolveEnvValue(t *testing.T) {
	t.Parallel()

	env := map[string]string{
		"DB_HOST": "mydb.postgres.azure.com",
		"DB_PORT": "5432",
	}

	tests := []struct {
		input string
		want  string
	}{
		{"${DB_HOST}", "mydb.postgres.azure.com"},
		{"host=${DB_HOST}:${DB_PORT}", "host=mydb.postgres.azure.com:5432"},
		{"no-var", "no-var"},
		{"${UNDEFINED}", ""},
		{"", ""},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, resolveEnvValue(tt.input, env))
		})
	}
}

func TestResolveMapValues(t *testing.T) {
	t.Parallel()

	env := map[string]string{"KEY": "val"}
	m := map[string]any{
		"a": "${KEY}",
		"b": "literal",
		"c": 42,
	}

	got := resolveMapValues(m, env)
	assert.Equal(t, "val", got["a"])
	assert.Equal(t, "literal", got["b"])
	assert.Equal(t, 42, got["c"])
}

func TestResolveAnyValue_NestedStructures(t *testing.T) {
	t.Parallel()

	env := map[string]string{"X": "resolved"}

	// Nested map
	nested := map[string]any{
		"inner": map[string]any{"key": "${X}"},
	}
	got := resolveAnyValue(nested, env)
	gotMap := got.(map[string]any)
	inner := gotMap["inner"].(map[string]any)
	assert.Equal(t, "resolved", inner["key"])

	// Slice
	slice := []any{"${X}", "plain", 99}
	gotSlice := resolveAnyValue(slice, env).([]any)
	assert.Equal(t, "resolved", gotSlice[0])
	assert.Equal(t, "plain", gotSlice[1])
	assert.Equal(t, 99, gotSlice[2])

	// Non-string type passthrough
	assert.Equal(t, true, resolveAnyValue(true, env))
}

// ---------------------------------------------------------------------------
// resolveToolboxEnvVars
// ---------------------------------------------------------------------------

func TestResolveToolboxEnvVars(t *testing.T) {
	t.Parallel()

	env := map[string]string{
		"TB_NAME": "my-toolbox",
		"TB_DESC": "A test toolbox",
		"URL":     "https://example.com",
	}

	tb := project.Toolbox{
		Name:        "${TB_NAME}",
		Description: "${TB_DESC}",
		Tools: []map[string]any{
			{"server_url": "${URL}", "type": "web_search"},
		},
	}

	resolveToolboxEnvVars(&tb, env)

	assert.Equal(t, "my-toolbox", tb.Name)
	assert.Equal(t, "A test toolbox", tb.Description)
	assert.Equal(t, "https://example.com", tb.Tools[0]["server_url"])
	assert.Equal(t, "web_search", tb.Tools[0]["type"])
}

// ---------------------------------------------------------------------------
// toolboxConnectionsByName
// ---------------------------------------------------------------------------

func TestToolboxConnectionsByName_NilConfig(t *testing.T) {
	t.Parallel()
	assert.Empty(t, toolboxConnectionsByName(nil))
}

func TestToolboxConnectionsByName_MergesBothTypes(t *testing.T) {
	t.Parallel()

	config := &project.ServiceTargetAgentConfig{
		Connections: []project.Connection{
			{Name: "conn-a", Target: "https://a.com"},
		},
		ToolConnections: []project.ToolConnection{
			{Name: "tool-b", Target: "https://b.com"},
		},
	}

	result := toolboxConnectionsByName(config)
	assert.Len(t, result, 2)
	assert.Equal(t, "https://a.com", result["conn-a"].Target)
	assert.Equal(t, "https://b.com", result["tool-b"].Target)
}

// ---------------------------------------------------------------------------
// enrichToolboxFromConnections — server_url already set
// ---------------------------------------------------------------------------

func TestEnrichToolboxFromConnections_DoesNotOverrideExistingServerURL(t *testing.T) {
	t.Parallel()

	connByName := map[string]toolboxConnection{
		"my-conn": {Name: "my-conn", Target: "https://conn-target.com"},
	}

	tb := project.Toolbox{
		Name: "test",
		Tools: []map[string]any{
			{
				"type":                  "mcp",
				"project_connection_id": "my-conn",
				"server_url":            "https://custom-url.com",
			},
		},
	}

	enrichToolboxFromConnections(&tb, connByName)

	// server_url was already set — should not be overridden.
	assert.Equal(t, "https://custom-url.com", tb.Tools[0]["server_url"])
	// server_label should still be filled in.
	assert.Equal(t, "my-conn", tb.Tools[0]["server_label"])
}

func TestEnrichToolboxFromConnections_EmptyTarget(t *testing.T) {
	t.Parallel()

	connByName := map[string]toolboxConnection{
		"no-target": {Name: "no-target", Target: ""},
	}

	tb := project.Toolbox{
		Name: "test",
		Tools: []map[string]any{
			{"type": "mcp", "project_connection_id": "no-target"},
		},
	}

	enrichToolboxFromConnections(&tb, connByName)

	// Empty target → server_url should NOT be set.
	_, hasURL := tb.Tools[0]["server_url"]
	assert.False(t, hasURL)
	// server_label should still be set.
	assert.Equal(t, "no-target", tb.Tools[0]["server_label"])
}

// ---------------------------------------------------------------------------
// findDuplicateAgentNames
// ---------------------------------------------------------------------------

// inlineAgentService builds an azure.ai.agent service whose inline definition
// resolves to a hosted agent with the given Foundry agent name. serviceName is
// the azure.yaml service key; agentName is the unique Foundry identifier.
func inlineAgentService(t *testing.T, serviceName, agentName string) *azdext.ServiceConfig {
	t.Helper()
	ca := agent_yaml.ContainerAgent{
		Kind:        agent_yaml.AgentKindHosted,
		Name:        agentName,
		Description: new("test agent"),
		Protocols: []agent_yaml.ProtocolVersionRecord{
			{Protocol: "responses", Version: "1.0.0"},
		},
	}
	props, err := project.AgentDefinitionToServiceProperties(ca, nil)
	require.NoError(t, err)
	return &azdext.ServiceConfig{Name: serviceName, Host: AiAgentHost, AdditionalProperties: props}
}

func TestFindDuplicateAgentNames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		services map[string]*azdext.ServiceConfig
		want     []duplicateAgentNameGroup
	}{
		{
			name:     "no services",
			services: nil,
			want:     nil,
		},
		{
			name: "unique agent names",
			services: map[string]*azdext.ServiceConfig{
				"svc-a": inlineAgentService(t, "svc-a", "agent-a"),
				"svc-b": inlineAgentService(t, "svc-b", "agent-b"),
			},
			want: nil,
		},
		{
			name: "two services share one name",
			services: map[string]*azdext.ServiceConfig{
				// Mirrors the issue: two service keys, same agent name.
				"toolbox-agent-4": inlineAgentService(t, "toolbox-agent-4", "toolbox-agent-2"),
				"toolbox-agent-2": inlineAgentService(t, "toolbox-agent-2", "toolbox-agent-2"),
				"other":           inlineAgentService(t, "other", "other-agent"),
			},
			want: []duplicateAgentNameGroup{
				{agentName: "toolbox-agent-2", serviceNames: []string{"toolbox-agent-2", "toolbox-agent-4"}},
			},
		},
		{
			name: "three services share one name",
			services: map[string]*azdext.ServiceConfig{
				"svc-c": inlineAgentService(t, "svc-c", "shared"),
				"svc-a": inlineAgentService(t, "svc-a", "shared"),
				"svc-b": inlineAgentService(t, "svc-b", "shared"),
			},
			want: []duplicateAgentNameGroup{
				{agentName: "shared", serviceNames: []string{"svc-a", "svc-b", "svc-c"}},
			},
		},
		{
			name: "multiple duplicate groups sorted by agent name",
			services: map[string]*azdext.ServiceConfig{
				"z1": inlineAgentService(t, "z1", "zebra"),
				"z2": inlineAgentService(t, "z2", "zebra"),
				"a1": inlineAgentService(t, "a1", "alpha"),
				"a2": inlineAgentService(t, "a2", "alpha"),
			},
			want: []duplicateAgentNameGroup{
				{agentName: "alpha", serviceNames: []string{"a1", "a2"}},
				{agentName: "zebra", serviceNames: []string{"z1", "z2"}},
			},
		},
		{
			name: "non-agent host and unresolvable services are skipped",
			services: map[string]*azdext.ServiceConfig{
				// Same name as the agent but a different host — not a collision.
				"web":   {Name: "web", Host: "containerapp", RelativePath: "."},
				"agent": inlineAgentService(t, "agent", "shared-name"),
				// azure.ai.agent host but no resolvable definition — skipped.
				"empty": {Name: "empty", Host: AiAgentHost, RelativePath: "."},
			},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			proj := &azdext.ProjectConfig{Path: t.TempDir(), Services: tt.services}
			require.Equal(t, tt.want, findDuplicateAgentNames(proj))
		})
	}
}

func TestFindDuplicateAgentNames_NilProject(t *testing.T) {
	t.Parallel()
	require.Nil(t, findDuplicateAgentNames(nil))
}

func TestWarnDuplicateAgentNames_WritesWarningOnce(t *testing.T) {
	// Do not run in parallel: this test temporarily redirects process stderr.
	proj := &azdext.ProjectConfig{
		Path: t.TempDir(),
		Services: map[string]*azdext.ServiceConfig{
			"toolbox-agent-4": inlineAgentService(t, "toolbox-agent-4", "toolbox-agent-2"),
			"toolbox-agent-2": inlineAgentService(t, "toolbox-agent-2", "toolbox-agent-2"),
			"other":           inlineAgentService(t, "other", "other-agent"),
		},
	}

	oldStderr := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w
	t.Cleanup(func() {
		os.Stderr = oldStderr
		_ = r.Close()
		_ = w.Close()
	})

	var once sync.Once
	once.Do(func() { warnDuplicateAgentNames(proj) })
	once.Do(func() { warnDuplicateAgentNames(proj) })

	require.NoError(t, w.Close())
	os.Stderr = oldStderr

	var buf bytes.Buffer
	_, err = buf.ReadFrom(r)
	require.NoError(t, err)

	warning := buf.String()
	assert.Equal(t, 1, strings.Count(warning, "WARNING: agent name"))
	assert.Contains(t, warning, `agent name "toolbox-agent-2"`)
	assert.Contains(t, warning, "toolbox-agent-2, toolbox-agent-4")
	assert.Contains(t, warning, "azure.yaml")
	assert.NotContains(t, warning, "other-agent")
}
