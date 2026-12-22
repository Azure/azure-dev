// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"azure.ai.projects/internal/provisioning"
	"azure.ai.projects/synthesis"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestValidateProjectACRBuildsWithoutEnvironment(t *testing.T) {
	for _, tt := range []struct {
		name       string
		envName    string
		currentErr error
		readErr    error
		wantErr    string
	}{
		{name: "empty environment"},
		{name: "not found", currentErr: status.Error(codes.NotFound, "environment not found")},
		{name: "no default", currentErr: status.Error(codes.Unknown, "default environment not found")},
		{name: "unavailable", currentErr: status.Error(codes.Unavailable, "service unavailable"),
			wantErr: "service unavailable"},
		{name: "corrupt", currentErr: status.Error(codes.Unknown, "invalid environment metadata"),
			wantErr: "invalid environment metadata"},
		{name: "canceled", currentErr: status.Error(codes.Canceled, "request canceled"), wantErr: "request canceled"},
		{name: "values read failure", envName: "test", readErr: status.Error(codes.NotFound, "values missing"),
			wantErr: "values missing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			client, _, env, _, _ := newSelfInitializingDeploymentClient(t, root)
			env.current = tt.envName
			env.currentErr = tt.currentErr
			env.readErr = tt.readErr
			args := &azdext.ProjectEventArgs{Project: &azdext.ProjectConfig{
				Path: root,
				Services: map[string]*azdext.ServiceConfig{
					"project": {Host: aiProjectHost},
					"agent": {Host: "azure.ai.agent", AdditionalProperties: mustProjectProperties(t, map[string]any{
						"kind": "hosted", "docker": map[string]any{"remoteBuild": true},
					})},
				},
			}}
			err := validateProjectACRBuilds(t.Context(), client, args)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Empty(t, env.setLog)
			require.Error(t, projectLifecycleHandler(t.Context(), client, args))
			require.Empty(t, env.setLog)
		})
	}
}

func TestLoadProjectServiceConfig(t *testing.T) {
	t.Parallel()

	deployment := synthesis.Deployment{
		Name: "gpt-4.1-mini",
		Model: synthesis.DeploymentModel{
			Format:  "OpenAI",
			Name:    "gpt-4.1-mini",
			Version: "2025-04-14",
		},
		Sku: synthesis.DeploymentSku{
			Name:     "GlobalStandard",
			Capacity: 10,
		},
	}
	props := mustProjectProperties(t, map[string]any{
		"endpoint": "https://example.services.ai.azure.com/" +
			"api/projects/example",
		"deployments": []any{
			map[string]any{
				"name": deployment.Name,
				"model": map[string]any{
					"format":  deployment.Model.Format,
					"name":    deployment.Model.Name,
					"version": deployment.Model.Version,
				},
				"sku": map[string]any{
					"name":     deployment.Sku.Name,
					"capacity": deployment.Sku.Capacity,
				},
			},
		},
	})

	tests := []struct {
		name     string
		service  *azdext.ServiceConfig
		wantSeen bool
	}{
		{
			name: "inline properties",
			service: &azdext.ServiceConfig{
				Host:                 aiProjectHost,
				AdditionalProperties: props,
			},
			wantSeen: true,
		},
		{
			name: "legacy config",
			service: &azdext.ServiceConfig{
				Host:   aiProjectHost,
				Config: props,
			},
			wantSeen: true,
		},
		{
			name: "unrelated host",
			service: &azdext.ServiceConfig{
				Host: "azure.ai.agent",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cfg, found, err := loadProjectServiceConfig(
				map[string]*azdext.ServiceConfig{
					"service": test.service,
				},
				"",
			)
			require.NoError(t, err)
			assert.Equal(t, test.wantSeen, found)
			if !found {
				return
			}
			require.Len(t, cfg.Deployments, 1)
			assert.Equal(t, deployment, cfg.Deployments[0])
		})
	}
}

func TestLoadProjectServiceConfigRejectsDuplicates(t *testing.T) {
	t.Parallel()

	services := map[string]*azdext.ServiceConfig{
		"zeta":  {Host: aiProjectHost},
		"alpha": {Host: aiProjectHost},
	}

	_, _, err := loadProjectServiceConfig(services, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "alpha, zeta")
}

func TestDefaultModelDeploymentName(t *testing.T) {
	t.Parallel()

	service := map[string]any{
		"deployments": []any{map[string]any{"name": "yaml-chat"}},
	}
	encoded, err := provisioning.EncodeProjectDeployments([]synthesis.Deployment{{
		Name:  "env-chat",
		Model: synthesis.DeploymentModel{Name: "gpt-4.1", Format: "OpenAI", Version: "1"},
		Sku:   synthesis.DeploymentSku{Name: "Standard", Capacity: 1},
	}, {
		Name:  "env-embedding",
		Model: synthesis.DeploymentModel{Name: "text-embedding-3-small", Format: "OpenAI", Version: "1"},
		Sku:   synthesis.DeploymentSku{Name: "Standard", Capacity: 1},
	}})
	require.NoError(t, err)

	name, err := defaultModelDeploymentName(encoded, service)
	require.NoError(t, err)
	assert.Equal(t, "env-chat", name)

	name, err = defaultModelDeploymentName(
		`[{"name":"raw-chat","model":{"name":"gpt-4.1","format":"OpenAI","version":"1"},`+
			`"sku":{"name":"Standard","capacity":1}}]`, service,
	)
	require.NoError(t, err)
	assert.Equal(t, "raw-chat", name)

	name, err = defaultModelDeploymentName("[]", service)
	require.NoError(t, err)
	assert.Empty(t, name)

	name, err = defaultModelDeploymentName("  ", service)
	require.NoError(t, err)
	assert.Equal(t, "yaml-chat", name)

	_, err = defaultModelDeploymentName("{", service)
	require.ErrorContains(t, err, projectDeploymentsEnvKey)
}

func TestFirstProjectDeploymentName(t *testing.T) {
	t.Parallel()

	assert.Equal(
		t,
		"first",
		firstProjectDeploymentName(map[string]any{
			"deployments": []any{
				map[string]any{"name": "first"},
				map[string]any{"name": "second"},
			},
		}),
	)
	assert.Empty(t, firstProjectDeploymentName(map[string]any{}))
	assert.Empty(t, firstProjectDeploymentName(map[string]any{
		"deployments": []any{"invalid"},
	}))
}

func TestProjectLifecycleHandlerWritesDeployments(t *testing.T) {
	t.Setenv("AZD_NO_PROMPT", "true")

	envServer := &recordingProjectEnvironmentServer{
		envName: "dev",
	}
	client := newProjectEnvironmentClient(t, envServer)
	props := mustProjectProperties(t, map[string]any{
		"deployments": []any{
			map[string]any{
				"name": "gpt-4.1-mini",
				"model": map[string]any{
					"format":  "OpenAI",
					"name":    "gpt-4.1-mini",
					"version": "2025-04-14",
				},
				"sku": map[string]any{
					"name":     "GlobalStandard",
					"capacity": 10,
				},
			},
		},
	})

	err := projectLifecycleHandler(
		t.Context(),
		client,
		&azdext.ProjectEventArgs{
			Project: &azdext.ProjectConfig{
				Services: map[string]*azdext.ServiceConfig{
					"project": {
						Host:                 aiProjectHost,
						AdditionalProperties: props,
					},
				},
			},
		},
	)
	require.NoError(t, err)

	envServer.mu.Lock()
	defer envServer.mu.Unlock()
	assert.Equal(t, "dev", envServer.envNameSet)
	assert.Equal(t, "gpt-4.1-mini", envServer.values["AZURE_AI_MODEL_DEPLOYMENT_NAME"])
	assert.Equal(
		t,
		`[{\"name\":\"gpt-4.1-mini\",`+
			`\"model\":{\"name\":\"gpt-4.1-mini\",`+
			`\"format\":\"OpenAI\",\"version\":\"2025-04-14\"},`+
			`\"sku\":{\"name\":\"GlobalStandard\",`+
			`\"capacity\":10}}]`,
		envServer.values[projectDeploymentsEnvKey],
	)
}

func TestProjectLifecycleHandlerClearsEmptyDeployments(t *testing.T) {
	t.Parallel()

	envServer := &recordingProjectEnvironmentServer{
		envName: "dev",
	}
	client := newProjectEnvironmentClient(t, envServer)

	err := projectLifecycleHandler(
		t.Context(),
		client,
		&azdext.ProjectEventArgs{
			Project: &azdext.ProjectConfig{
				Services: map[string]*azdext.ServiceConfig{
					"project": {Host: aiProjectHost},
				},
			},
		},
	)
	require.NoError(t, err)

	envServer.mu.Lock()
	defer envServer.mu.Unlock()
	assert.Equal(t, "[]", envServer.value)
}

func TestProjectLifecycleHandlerResolvesDeploymentRefs(t *testing.T) {
	t.Setenv("AZD_NO_PROMPT", "true")
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte("name: test\n"), 0600))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "deployment.yaml"),
		[]byte("name: gpt-4o\nmodel: {name: gpt-4o, format: OpenAI, version: '2024-08-06'}\n"+
			"sku: {name: Standard, capacity: 10}\n"),
		0600,
	))

	envServer := &recordingProjectEnvironmentServer{envName: "dev"}
	client := newProjectEnvironmentClient(t, envServer)
	err := projectLifecycleHandler(
		t.Context(),
		client,
		&azdext.ProjectEventArgs{
			Project: &azdext.ProjectConfig{
				Path: root,
				Services: map[string]*azdext.ServiceConfig{
					"project": {
						Host: aiProjectHost,
						AdditionalProperties: mustProjectProperties(t, map[string]any{
							"deployments": []any{
								map[string]any{"$ref": "./deployment.yaml"},
							},
						}),
					},
				},
			},
		},
	)
	require.NoError(t, err)

	envServer.mu.Lock()
	defer envServer.mu.Unlock()
	assert.Contains(t, envServer.values[projectDeploymentsEnvKey], `\"name\":\"gpt-4o\"`)
}

func mustProjectProperties(
	t *testing.T,
	value map[string]any,
) *structpb.Struct {
	t.Helper()

	props, err := structpb.NewStruct(value)
	require.NoError(t, err)
	return props
}

type recordingProjectEnvironmentServer struct {
	azdext.UnimplementedEnvironmentServiceServer

	mu                sync.Mutex
	envName           string
	envNameSet        string
	key               string
	value             string
	values            map[string]string
	models            []*azdext.PromptAiModelRequest
	deployments       []*azdext.PromptAiDeploymentRequest
	failAt            int
	failDeploymentErr error
	remainingQuota    *float64
	resolveCandidates []*azdext.AiModelDeployment
	modelVersions     []*azdext.AiModelVersion
	failKey           string
	currentErr        error
	namedErr          error
	config            map[string][]byte
}

func (s *recordingProjectEnvironmentServer) GetConfig(
	_ context.Context, request *azdext.GetConfigRequest,
) (*azdext.GetConfigResponse, error) {
	if s.config != nil {
		if request.GetEnvName() != s.envName {
			return nil, fmt.Errorf("unexpected config environment %q", request.GetEnvName())
		}
		value, found := s.config[request.GetPath()]
		return &azdext.GetConfigResponse{Value: value, Found: found}, nil
	}
	return &azdext.GetConfigResponse{}, nil
}

func (s *recordingProjectEnvironmentServer) Get(
	_ context.Context, request *azdext.GetEnvironmentRequest,
) (*azdext.EnvironmentResponse, error) {
	if s.namedErr != nil {
		return nil, s.namedErr
	}
	if request.GetName() != s.envName {
		return nil, fmt.Errorf("unexpected named environment %q", request.GetName())
	}
	return &azdext.EnvironmentResponse{Environment: &azdext.Environment{Name: s.envName}}, nil
}

func (s *recordingProjectEnvironmentServer) GetValues(
	_ context.Context,
	request *azdext.GetEnvironmentRequest,
) (*azdext.KeyValueListResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if request.GetName() != s.envName {
		return nil, fmt.Errorf("unexpected environment %q", request.GetName())
	}
	response := &azdext.KeyValueListResponse{}
	for key, value := range s.values {
		response.KeyValues = append(response.KeyValues, &azdext.KeyValue{Key: key, Value: value})
	}
	return response, nil
}

type recordingProjectPromptServer struct {
	azdext.UnimplementedPromptServiceServer
	azdext.UnimplementedAiModelServiceServer
	environment *recordingProjectEnvironmentServer
}

func (p *recordingProjectPromptServer) ResolveModelDeployments(
	_ context.Context, request *azdext.ResolveModelDeploymentsRequest,
) (*azdext.ResolveModelDeploymentsResponse, error) {
	s := p.environment
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.resolveCandidates) > 0 {
		return &azdext.ResolveModelDeploymentsResponse{
			Deployments: s.resolveCandidates,
		}, nil
	}
	if s.remainingQuota == nil {
		return &azdext.ResolveModelDeploymentsResponse{}, nil
	}
	return &azdext.ResolveModelDeploymentsResponse{
		Deployments: []*azdext.AiModelDeployment{
			{
				ModelName: request.GetModelName(),
				Format:    "OpenAI",
				Version:   "env-version",
				Sku: &azdext.AiModelSku{
					Name:            "GlobalStandard",
					MinCapacity:     1,
					MaxCapacity:     1000,
					CapacityStep:    1,
					DefaultCapacity: 10,
				},
				Capacity:       10,
				RemainingQuota: s.remainingQuota,
			},
		},
	}, nil
}

func (p *recordingProjectPromptServer) PromptAiModel(
	_ context.Context, request *azdext.PromptAiModelRequest,
) (*azdext.PromptAiModelResponse, error) {
	s := p.environment
	s.mu.Lock()
	defer s.mu.Unlock()
	s.models = append(s.models, request)
	if s.failAt == len(s.models) {
		return nil, errors.New("model selection cancelled")
	}
	return &azdext.PromptAiModelResponse{Model: &azdext.AiModel{
		Name:     "env-model",
		Versions: s.modelVersions,
	}}, nil
}

func (p *recordingProjectPromptServer) PromptAiDeployment(
	_ context.Context, request *azdext.PromptAiDeploymentRequest,
) (*azdext.PromptAiDeploymentResponse, error) {
	s := p.environment
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deployments = append(s.deployments, request)
	if len(s.resolveCandidates) > 0 {
		opts := request.GetOptions()
		var matched []*azdext.AiModelDeployment
		for _, c := range s.resolveCandidates {
			if len(opts.GetVersions()) > 0 && c.GetVersion() != opts.GetVersions()[0] {
				continue
			}
			if len(opts.GetSkus()) > 0 && c.GetSku().GetName() != opts.GetSkus()[0] {
				continue
			}
			sku := c.GetSku()
			capVal := sku.GetDefaultCapacity()
			if opts.Capacity != nil && deploymentCapacityValid(sku, opts.GetCapacity()) {
				capVal = opts.GetCapacity()
			}
			if c.RemainingQuota != nil && float64(capVal) > *c.RemainingQuota {
				continue
			}
			matched = append(matched, &azdext.AiModelDeployment{
				ModelName: c.GetModelName(),
				Format:    c.GetFormat(),
				Version:   c.GetVersion(),
				Sku:       sku,
				Capacity:  capVal,
			})
		}
		if len(matched) == 0 {
			return nil, s.failDeploymentErr
		}
		return &azdext.PromptAiDeploymentResponse{
			Deployment: matched[len(matched)-1],
		}, nil
	}
	if s.failDeploymentErr != nil && len(s.deployments) == 1 &&
		request.GetOptions().GetCapacity() == provisioning.DefaultDeploymentCapacity {
		return nil, s.failDeploymentErr
	}
	capVal := int32(3)
	if s.remainingQuota != nil && request.GetOptions().Capacity != nil {
		capVal = request.GetOptions().GetCapacity()
	}
	return &azdext.PromptAiDeploymentResponse{Deployment: &azdext.AiModelDeployment{
		ModelName: "env-model", Format: "OpenAI", Version: "env-version",
		Sku: &azdext.AiModelSku{Name: "Standard"}, Capacity: capVal,
	}}, nil
}

func (s *recordingProjectEnvironmentServer) GetCurrent(
	context.Context,
	*azdext.EmptyRequest,
) (*azdext.EnvironmentResponse, error) {
	if s.currentErr != nil {
		return nil, s.currentErr
	}
	return &azdext.EnvironmentResponse{
		Environment: &azdext.Environment{Name: s.envName},
	}, nil
}

func (s *recordingProjectEnvironmentServer) SetValue(
	_ context.Context,
	request *azdext.SetEnvRequest,
) (*azdext.EmptyResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if request.Key == s.failKey {
		return nil, errors.New("environment write failed")
	}
	s.envNameSet = request.EnvName
	s.key = request.Key
	s.value = request.Value
	if s.values == nil {
		s.values = map[string]string{}
	}
	s.values[request.Key] = request.Value
	return &azdext.EmptyResponse{}, nil
}

func newProjectEnvironmentClient(
	t *testing.T,
	envServer azdext.EnvironmentServiceServer,
) *azdext.AzdClient {
	t.Helper()

	server := grpc.NewServer()
	azdext.RegisterEnvironmentServiceServer(server, envServer)
	if recording, ok := envServer.(*recordingProjectEnvironmentServer); ok {
		promptServer := &recordingProjectPromptServer{environment: recording}
		azdext.RegisterPromptServiceServer(server, promptServer)
		azdext.RegisterAiModelServiceServer(server, promptServer)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	go func() {
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
	})

	client, err := azdext.NewAzdClient(
		azdext.WithAddress(listener.Addr().String()),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Close()
	})
	return client
}

func TestProjectLifecycleHandlerPromptFailureDoesNotWrite(t *testing.T) {
	t.Setenv("AZD_NO_PROMPT", "false")
	server := &recordingProjectEnvironmentServer{
		envName: "env-b", failAt: 2,
		values: map[string]string{"AZURE_SUBSCRIPTION_ID": "sub-b", "AZURE_LOCATION": "westus"},
	}
	client := newProjectEnvironmentClient(t, server)
	err := projectLifecycleHandler(t.Context(), client, &azdext.ProjectEventArgs{Project: &azdext.ProjectConfig{
		Services: map[string]*azdext.ServiceConfig{"project": {
			Host: aiProjectHost,
			AdditionalProperties: mustProjectProperties(t, map[string]any{"deployments": []any{
				map[string]any{"name": "chat", "model": map[string]any{"name": "yaml-model"}},
				map[string]any{"name": "embedding", "model": map[string]any{"name": "yaml-embedding"}},
			}}),
		}},
	}})
	require.ErrorContains(t, err, "model selection cancelled")
	assert.Empty(t, server.key)
	assert.NotContains(t, server.values, projectDeploymentsEnvKey)
	assert.Len(t, server.models, 2)
	assert.Len(t, server.deployments, 1)
}

func TestProjectLifecycleHandlerEjectedDoesNotPrompt(t *testing.T) {
	t.Setenv("AZD_NO_PROMPT", "false")
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte("name: test\n"), 0600))
	infra := filepath.Join(root, "infra")
	require.NoError(t, os.Mkdir(infra, 0750))
	for name, content := range map[string]string{
		"main.bicep":           "// ejected",
		"main.parameters.json": "{}",
		foundryEjectionMarker:  foundryBicepMarkerVersion,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(infra, name), []byte(content), 0600))
	}
	server := &recordingProjectEnvironmentServer{envName: "dev"}
	client := newProjectEnvironmentClient(t, server)
	require.NoError(t, projectLifecycleHandler(t.Context(), client, &azdext.ProjectEventArgs{
		Project: &azdext.ProjectConfig{Path: root, Services: map[string]*azdext.ServiceConfig{"project": {
			Host: aiProjectHost,
			AdditionalProperties: mustProjectProperties(t, map[string]any{"deployments": []any{
				map[string]any{"name": "chat"},
			}}),
		}}},
	}))
	assert.Empty(t, server.models)
	assert.Contains(t, server.values[projectDeploymentsEnvKey], `\"name\":\"chat\"`)
}

func TestProjectLifecycleHandlerUnmarkedBicepDoesNotPrompt(t *testing.T) {
	t.Setenv("AZD_NO_PROMPT", "false")
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte("name: test\n"), 0600))
	infra := filepath.Join(root, "infra")
	require.NoError(t, os.Mkdir(infra, 0750))
	require.NoError(t, os.WriteFile(filepath.Join(infra, "main.bicep"), []byte("// user authored"), 0600))
	server := &recordingProjectEnvironmentServer{envName: "dev"}
	client := newProjectEnvironmentClient(t, server)
	require.NoError(t, projectLifecycleHandler(t.Context(), client, &azdext.ProjectEventArgs{
		Project: &azdext.ProjectConfig{Path: root, Services: map[string]*azdext.ServiceConfig{"project": {
			Host: aiProjectHost,
			AdditionalProperties: mustProjectProperties(t, map[string]any{"deployments": []any{
				map[string]any{"name": "chat"},
			}}),
		}}},
	}))
	assert.Empty(t, server.models)
	assert.Contains(t, server.values[projectDeploymentsEnvKey], `\"name\":\"chat\"`)
}

func TestProjectLifecycleHandlerBicepparamDoesNotPrompt(t *testing.T) {
	t.Setenv("AZD_NO_PROMPT", "false")
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte("name: test\n"), 0600))
	infra := filepath.Join(root, "infra")
	require.NoError(t, os.Mkdir(infra, 0750))
	require.NoError(t, os.WriteFile(filepath.Join(infra, "main.bicepparam"), []byte("// user authored"), 0600))
	server := &recordingProjectEnvironmentServer{envName: "dev"}
	client := newProjectEnvironmentClient(t, server)
	require.NoError(t, projectLifecycleHandler(t.Context(), client, &azdext.ProjectEventArgs{
		Project: &azdext.ProjectConfig{Path: root, Services: map[string]*azdext.ServiceConfig{"project": {
			Host: aiProjectHost,
			AdditionalProperties: mustProjectProperties(t, map[string]any{"deployments": []any{
				map[string]any{"name": "chat"},
			}}),
		}}},
	}))
	assert.Empty(t, server.models)
	assert.Contains(t, server.values[projectDeploymentsEnvKey], `\"name\":\"chat\"`)
}

func TestProjectLifecycleHandlerDeploymentPrecedence(t *testing.T) {
	const override = `[{"name":"env-only","model":{"name":"gpt-4.1","format":"OpenAI","version":"1"},` +
		`"sku":{"name":"Standard","capacity":1}}]`
	for _, test := range []struct {
		name, value                     string
		noPrompt, wantPrompt, wantError bool
	}{
		{name: "interactive missing", wantPrompt: true},
		{name: "interactive whitespace", value: " \t", wantPrompt: true},
		{name: "no-prompt defaults", noPrompt: true},
		{name: "existing override", value: override},
		{name: "existing escaped", value: strings.ReplaceAll(override, `"`, `\"`)},
		{name: "intentional empty", value: "[]"},
		{name: "no-prompt override", value: "[]", noPrompt: true},
		{name: "malformed", value: "{", wantError: true},
		{name: "malformed no-prompt", value: "null", noPrompt: true, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("AZD_NO_PROMPT", strconv.FormatBool(test.noPrompt))
			t.Setenv(projectDeploymentsEnvKey, `[{"name":"process-must-not-win"}]`)
			server := &recordingProjectEnvironmentServer{
				envName: "env-b",
				values: map[string]string{
					projectDeploymentsEnvKey: test.value,
					"AZURE_SUBSCRIPTION_ID":  "sub-b",
					"AZURE_LOCATION":         "westus",
				},
			}

			client := newProjectEnvironmentClient(t, server)
			args := &azdext.ProjectEventArgs{Project: &azdext.ProjectConfig{
				Services: map[string]*azdext.ServiceConfig{"project": {
					Host: aiProjectHost,
					AdditionalProperties: mustProjectProperties(t, map[string]any{
						"deployments": []any{
							map[string]any{
								"name":  "chat",
								"model": map[string]any{"name": "yaml-model", "version": "yaml-version"},
								"sku":   map[string]any{"name": "YamlSku", "capacity": 100},
							},
							map[string]any{"name": "embedding", "model": map[string]any{"name": "yaml-embedding"}},
						},
					}),
				}},
			}}
			err := projectLifecycleHandler(t.Context(), client, args)
			if test.wantError {
				require.ErrorContains(t, err, projectDeploymentsEnvKey)
				assert.Empty(t, server.key)
				assert.Empty(t, server.models)
				assert.Equal(t, test.value, server.values[projectDeploymentsEnvKey])
				return
			}
			require.NoError(t, err)
			if test.wantPrompt {
				require.Len(t, server.models, 2)
				require.Len(t, server.deployments, 2)
				assert.Equal(t, "yaml-model", server.models[0].DefaultValue)
				assert.Equal(t, "yaml-embedding", server.models[1].DefaultValue)
				for _, request := range server.models {
					assert.Equal(t, "sub-b", request.AzureContext.Scope.SubscriptionId)
					assert.Equal(t, "westus", request.AzureContext.Scope.Location)
					assert.Equal(t, []string{"westus"}, request.Filter.Locations)
					assert.Empty(t, request.Filter.Capabilities)
					assert.Equal(t, float64(1), request.Quota.MinRemainingCapacity)
				}
				wantCapacities := []int32{100, provisioning.DefaultDeploymentCapacity}
				for i, request := range server.deployments {
					assert.Equal(t, "env-model", request.ModelName)
					assert.Equal(t, []string{"westus"}, request.Options.Locations)
					assert.Empty(t, request.Options.Versions)
					assert.Empty(t, request.Options.Skus)
					require.NotNil(t, request.Options.Capacity)
					assert.Equal(t, wantCapacities[i], request.Options.GetCapacity())
					assert.Equal(t, float64(1), request.Quota.MinRemainingCapacity)
				}
				resolved, _, err := provisioning.DecodeProjectDeployments(server.values[projectDeploymentsEnvKey])
				require.NoError(t, err)
				require.Len(t, resolved, 2)
				assert.Equal(t, "chat", resolved[0].Name)
				assert.Equal(t, "embedding", resolved[1].Name)
				assert.Equal(t, "env-model", resolved[0].Model.Name)
				assert.Equal(t, "env-version", resolved[0].Model.Version)
				assert.Equal(t, 3, resolved[0].Sku.Capacity)
				assert.Equal(t, "chat", server.values["AZURE_AI_MODEL_DEPLOYMENT_NAME"])
				require.NoError(t, projectLifecycleHandler(t.Context(), client, args))
				assert.Len(t, server.models, 2, "persisted environment must not prompt again")
			} else {
				assert.Empty(t, server.models)
				if test.value == "" {
					assert.Contains(t, server.values[projectDeploymentsEnvKey], `\"name\":\"yaml-model\"`)
					assert.Contains(t, server.values[projectDeploymentsEnvKey], `\"capacity\":100`)
				} else {
					assert.Equal(t, test.value, server.values[projectDeploymentsEnvKey])
				}
			}
		})
	}
}

func TestPromptProjectDeploymentsFallsBackWhenDefaultCapacityExceedsQuota(t *testing.T) {
	for _, reason := range []string{
		azdext.AiErrorReasonNoValidSkus,
		azdext.AiErrorReasonNoDeploymentMatch,
	} {
		t.Run(reason, func(t *testing.T) {
			st, err := status.New(codes.FailedPrecondition, reason).WithDetails(&errdetails.ErrorInfo{
				Reason: reason,
				Domain: azdext.AiErrorDomain,
			})
			require.NoError(t, err)

			server := &recordingProjectEnvironmentServer{
				envName:           "env-fallback",
				failDeploymentErr: st.Err(),
			}
			client := newProjectEnvironmentClient(t, server)
			resolved, err := provisioning.PromptProjectDeployments(
				t.Context(),
				client,
				&azdext.AzureContext{
					Scope: &azdext.AzureScope{
						SubscriptionId: "sub-b",
						Location:       "westus",
					},
				},
				[]synthesis.Deployment{
					{
						Name:  "chat",
						Model: synthesis.DeploymentModel{Name: "gpt-5"},
					},
				},
			)
			require.NoError(t, err)
			require.Len(t, resolved, 1)
			require.Len(t, server.deployments, 2)
			require.NotNil(t, server.deployments[0].GetOptions().Capacity)
			assert.Equal(
				t,
				provisioning.DefaultDeploymentCapacity,
				server.deployments[0].GetOptions().GetCapacity(),
			)
			assert.Nil(t, server.deployments[1].GetOptions().Capacity)
			assert.Equal(t, 3, resolved[0].Sku.Capacity)
		})

		t.Run(reason+"_clamps_to_remaining_quota", func(t *testing.T) {
			st, err := status.New(codes.FailedPrecondition, reason).WithDetails(&errdetails.ErrorInfo{
				Reason: reason,
				Domain: azdext.AiErrorDomain,
			})
			require.NoError(t, err)

			server := &recordingProjectEnvironmentServer{
				envName:           "env-fallback-clamped",
				failDeploymentErr: st.Err(),
				remainingQuota:    new(float64(120)),
			}
			client := newProjectEnvironmentClient(t, server)
			resolved, err := provisioning.PromptProjectDeployments(
				t.Context(),
				client,
				&azdext.AzureContext{
					Scope: &azdext.AzureScope{
						SubscriptionId: "sub-b",
						Location:       "westus",
					},
				},
				[]synthesis.Deployment{
					{
						Name:  "chat",
						Model: synthesis.DeploymentModel{Name: "gpt-5"},
					},
				},
			)
			require.NoError(t, err)
			require.Len(t, resolved, 1)
			require.Len(t, server.deployments, 1)
			require.NotNil(t, server.deployments[0].GetOptions().Capacity)
			assert.Equal(t, int32(120), server.deployments[0].GetOptions().GetCapacity())
			assert.Empty(t, server.deployments[0].GetOptions().GetVersions())
			assert.Empty(t, server.deployments[0].GetOptions().GetSkus())
			assert.Equal(t, 120, resolved[0].Sku.Capacity)
		})

		t.Run(reason+"_scopes_candidate_across_differing_steps", func(t *testing.T) {
			st, err := status.New(codes.FailedPrecondition, reason).WithDetails(&errdetails.ErrorInfo{
				Reason: reason,
				Domain: azdext.AiErrorDomain,
			})
			require.NoError(t, err)

			server := &recordingProjectEnvironmentServer{
				envName:           "env-fallback-multi",
				failDeploymentErr: st.Err(),
				resolveCandidates: []*azdext.AiModelDeployment{
					{
						ModelName: "env-model",
						Format:    "OpenAI",
						Version:   "2025-08-07",
						Sku: &azdext.AiModelSku{
							Name:            "GlobalStandard",
							MinCapacity:     1,
							MaxCapacity:     1000,
							CapacityStep:    1,
							DefaultCapacity: 10,
						},
						Capacity:       10,
						RemainingQuota: new(float64(120)),
					},
					{
						ModelName: "env-model",
						Format:    "OpenAI",
						Version:   "2025-08-07",
						Sku: &azdext.AiModelSku{
							Name:            "Standard",
							MinCapacity:     10,
							MaxCapacity:     1000,
							CapacityStep:    20,
							DefaultCapacity: 10,
						},
						Capacity:       10,
						RemainingQuota: new(float64(100)),
					},
				},
			}
			client := newProjectEnvironmentClient(t, server)
			resolved, err := provisioning.PromptProjectDeployments(
				t.Context(),
				client,
				&azdext.AzureContext{
					Scope: &azdext.AzureScope{
						SubscriptionId: "sub-b",
						Location:       "westus",
					},
				},
				[]synthesis.Deployment{
					{
						Name:  "chat",
						Model: synthesis.DeploymentModel{Name: "gpt-5"},
					},
				},
			)
			require.NoError(t, err)
			require.Len(t, resolved, 1)
			require.Len(t, server.deployments, 1)
			assert.Equal(t, []string{"2025-08-07"}, server.deployments[0].GetOptions().GetVersions())
			assert.Equal(t, []string{"GlobalStandard"}, server.deployments[0].GetOptions().GetSkus())
			assert.Equal(t, int32(120), server.deployments[0].GetOptions().GetCapacity())
			assert.Equal(t, "GlobalStandard", resolved[0].Sku.Name)
			assert.Equal(t, 120, resolved[0].Sku.Capacity)
		})

		t.Run(reason+"_prefers_clamped_GlobalStandard_over_higher_quota_secondary_skus", func(t *testing.T) {
			server := &recordingProjectEnvironmentServer{
				envName: "env-fallback-gpt6-luna",
				resolveCandidates: []*azdext.AiModelDeployment{
					{
						ModelName: "gpt-6-luna",
						Format:    "OpenAI",
						Version:   "2026-09-22",
						Sku: &azdext.AiModelSku{
							Name:            "GlobalBatch",
							MinCapacity:     1,
							MaxCapacity:     1000,
							CapacityStep:    1,
							DefaultCapacity: 10,
						},
						Capacity:       10,
						RemainingQuota: new(float64(1000)),
					},
					{
						ModelName: "gpt-6-luna",
						Format:    "OpenAI",
						Version:   "2026-09-22",
						Sku: &azdext.AiModelSku{
							Name:            "DataZoneStandard",
							MinCapacity:     1,
							MaxCapacity:     1000,
							CapacityStep:    1,
							DefaultCapacity: 10,
						},
						Capacity:       10,
						RemainingQuota: new(float64(233)),
					},
					{
						ModelName: "gpt-6-luna",
						Format:    "OpenAI",
						Version:   "2026-09-22",
						Sku: &azdext.AiModelSku{
							Name:            "GlobalStandard",
							MinCapacity:     1,
							MaxCapacity:     1000,
							CapacityStep:    1,
							DefaultCapacity: 10,
						},
						Capacity:       10,
						RemainingQuota: new(float64(125)),
					},
				},
			}
			client := newProjectEnvironmentClient(t, server)
			resolved, err := provisioning.PromptProjectDeployments(
				t.Context(),
				client,
				&azdext.AzureContext{
					Scope: &azdext.AzureScope{
						SubscriptionId: "sub-b",
						Location:       "eastus",
					},
				},
				[]synthesis.Deployment{
					{
						Name:  "chat",
						Model: synthesis.DeploymentModel{Name: "gpt-6-luna"},
					},
				},
			)
			require.NoError(t, err)
			require.Len(t, resolved, 1)
			require.Len(t, server.deployments, 1)
			assert.Equal(t, []string{"2026-09-22"}, server.deployments[0].GetOptions().GetVersions())
			assert.Equal(t, []string{"GlobalStandard"}, server.deployments[0].GetOptions().GetSkus())
			assert.Equal(t, int32(125), server.deployments[0].GetOptions().GetCapacity())
			assert.Equal(t, "GlobalStandard", resolved[0].Sku.Name)
			assert.Equal(t, 125, resolved[0].Sku.Capacity)
		})

		t.Run(reason+"_prefers_default_version_when_clamping", func(t *testing.T) {
			server := &recordingProjectEnvironmentServer{
				envName: "env-fallback-default-version",
				modelVersions: []*azdext.AiModelVersion{
					{Version: "2025-01-01", IsDefault: false},
					{Version: "2025-08-07", IsDefault: true},
				},
				resolveCandidates: []*azdext.AiModelDeployment{
					{
						ModelName: "env-model",
						Format:    "OpenAI",
						Version:   "2025-01-01",
						Sku: &azdext.AiModelSku{
							Name:            "GlobalStandard",
							MinCapacity:     1,
							MaxCapacity:     1000,
							CapacityStep:    1,
							DefaultCapacity: 10,
						},
						Capacity:       10,
						RemainingQuota: new(float64(180)),
					},
					{
						ModelName: "env-model",
						Format:    "OpenAI",
						Version:   "2025-08-07",
						Sku: &azdext.AiModelSku{
							Name:            "GlobalStandard",
							MinCapacity:     1,
							MaxCapacity:     1000,
							CapacityStep:    1,
							DefaultCapacity: 10,
						},
						Capacity:       10,
						RemainingQuota: new(float64(120)),
					},
				},
			}
			client := newProjectEnvironmentClient(t, server)
			resolved, err := provisioning.PromptProjectDeployments(
				t.Context(),
				client,
				&azdext.AzureContext{
					Scope: &azdext.AzureScope{
						SubscriptionId: "sub-b",
						Location:       "eastus",
					},
				},
				[]synthesis.Deployment{
					{
						Name:  "chat",
						Model: synthesis.DeploymentModel{Name: "gpt-5"},
					},
				},
			)
			require.NoError(t, err)
			require.Len(t, resolved, 1)
			require.Len(t, server.deployments, 1)
			assert.Equal(t, []string{"2025-08-07"}, server.deployments[0].GetOptions().GetVersions())
			assert.Equal(t, []string{"GlobalStandard"}, server.deployments[0].GetOptions().GetSkus())
			assert.Equal(t, int32(120), server.deployments[0].GetOptions().GetCapacity())
			assert.Equal(t, "2025-08-07", resolved[0].Model.Version)
			assert.Equal(t, 120, resolved[0].Sku.Capacity)
		})
	}
}

func TestProjectLifecycleHandlerOnDiskRuntimeDefault(t *testing.T) {
	const key = "AZURE_AI_MODEL_DEPLOYMENT_NAME"
	kinds := []string{
		"bicep", "bicepparam", "terraform", "terraform-layer", "user-tf", "user-tf-layer",
	}
	for _, kind := range kinds {
		for _, override := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/override=%v", kind, override), func(t *testing.T) {
				t.Setenv("AZD_NO_PROMPT", "false")
				root := t.TempDir()
				raw := "name: test\n"
				switch kind {
				case "terraform-layer":
					raw += "infra:\n  layers:\n    - name: foundry\n      provider: terraform\n      path: infra\n"
				case "user-tf-layer":
					raw += "infra:\n  layers:\n    - name: aks\n      provider: terraform\n      path: infra\n"
				}
				require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(raw), 0600))
				infra := filepath.Join(root, "infra")
				require.NoError(t, os.Mkdir(infra, 0750))
				switch {
				case strings.HasPrefix(kind, "terraform"):
					require.NoError(t, os.WriteFile(
						filepath.Join(infra, foundryEjectionMarker), []byte(foundryTerraformMarkerVersion), 0600,
					))
					require.NoError(t, os.WriteFile(filepath.Join(infra, "main.tf"), []byte("terraform {}\n"), 0600))
				case strings.HasPrefix(kind, "user-tf"):
					require.NoError(t, os.WriteFile(filepath.Join(infra, "main.tf"), []byte("terraform {}\n"), 0600))
				default:
					require.NoError(t, os.WriteFile(filepath.Join(infra, "main."+kind), []byte("// on disk"), 0600))
				}
				require.NoError(t, os.WriteFile(filepath.Join(infra, "main.parameters.json"),
					[]byte(`{"parameters":{"deployments":{"value":[{"name":"on-disk-chat"}]}}}`), 0600))
				server := &recordingProjectEnvironmentServer{envName: "new-env", values: map[string]string{}}
				if override {
					server.values[projectDeploymentsEnvKey] = `[{"name":"env-chat",` +
						`"model":{"name":"gpt-4.1","format":"OpenAI","version":"1"},` +
						`"sku":{"name":"Standard","capacity":1}}]`
				}
				client := newProjectEnvironmentClient(t, server)
				args := &azdext.ProjectEventArgs{Project: &azdext.ProjectConfig{
					Path: root, Services: map[string]*azdext.ServiceConfig{"project": {
						Host: aiProjectHost,
						AdditionalProperties: mustProjectProperties(t, map[string]any{
							"deployments": []any{map[string]any{
								"name":  "yaml-chat",
								"model": map[string]any{"name": "gpt-4.1", "format": "OpenAI", "version": "1"},
								"sku":   map[string]any{"name": "Standard", "capacity": 1},
							}},
						}),
					}},
				}}
				require.NoError(t, projectLifecycleHandler(t.Context(), client, args))
				assert.NotContains(t, server.values, key)
				assert.Empty(t, server.models)
				server.values[key] = "on-disk-chat"
				require.NoError(t, projectLifecycleHandler(t.Context(), client, args))
				assert.Equal(t, "on-disk-chat", server.values[key])
			})
		}
	}
}

func TestProjectLifecycleHandlerSeedsRuntimeModelName(t *testing.T) {
	const key = "AZURE_AI_MODEL_DEPLOYMENT_NAME"
	const override = `[{"name":"env-chat","model":{"name":"gpt-4.1","format":"OpenAI","version":"1"},` +
		`"sku":{"name":"Standard","capacity":1}}]`
	for _, test := range []struct {
		name, override, current, want string
		failKey                       string
	}{
		{name: "fresh environment", want: "yaml-chat"},
		{name: "existing override", override: override, want: "env-chat"},
		{name: "escaped override", override: strings.ReplaceAll(override, `"`, `\"`), want: "env-chat"},
		{name: "blank default", override: override, current: " \t", want: "env-chat"},
		{name: "explicit default", current: "custom-chat", want: "custom-chat"},
		{name: "reused default", override: override, current: "reused-chat", want: "reused-chat"},
		{name: "empty override", override: "[]"},
		{name: "empty override preserves reuse", override: "[]", current: "reused-chat", want: "reused-chat"},
		{name: "list write failure", failKey: projectDeploymentsEnvKey},
		{name: "default write failure", failKey: key},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("AZD_NO_PROMPT", "true")
			t.Setenv(key, "process-must-not-win")
			server := &recordingProjectEnvironmentServer{
				envName: "fresh-env", failKey: test.failKey,
				values: map[string]string{projectDeploymentsEnvKey: test.override, key: test.current},
			}
			client := newProjectEnvironmentClient(t, server)
			args := &azdext.ProjectEventArgs{Project: &azdext.ProjectConfig{
				Services: map[string]*azdext.ServiceConfig{"project": {
					Host: aiProjectHost,
					AdditionalProperties: mustProjectProperties(t, map[string]any{
						"deployments": []any{map[string]any{
							"name":  "yaml-chat",
							"model": map[string]any{"name": "gpt-4.1", "format": "OpenAI", "version": "1"},
							"sku":   map[string]any{"name": "Standard", "capacity": 1},
						}},
					}),
				}},
			}}
			err := projectLifecycleHandler(t.Context(), client, args)
			if test.failKey != "" {
				require.ErrorContains(t, err, test.failKey)
				assert.Equal(t, test.current, server.values[key])
				if test.failKey == key {
					server.failKey = ""
					require.NoError(t, projectLifecycleHandler(t.Context(), client, args))
					assert.Equal(t, "yaml-chat", server.values[key])
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, server.values[key])
			if test.want != test.current {
				assert.Equal(t, "fresh-env", server.envNameSet)
			}
			if test.override != "" {
				assert.Equal(t, test.override, server.values[projectDeploymentsEnvKey])
			}
			require.NoError(t, projectLifecycleHandler(t.Context(), client, args))
			assert.Equal(t, test.want, server.values[key])
			assert.Empty(t, server.models)
		})
	}
}

func TestProjectPredeployHandlerDoesNotWriteDeploymentsOrPrompt(t *testing.T) {
	for _, noPrompt := range []bool{false, true} {
		t.Run(fmt.Sprintf("noPrompt=%v", noPrompt), func(t *testing.T) {
			t.Setenv("AZD_NO_PROMPT", strconv.FormatBool(noPrompt))
			server := &recordingProjectEnvironmentServer{
				envName: "dev",
				values: map[string]string{
					"AZURE_SUBSCRIPTION_ID": "sub",
					"AZURE_LOCATION":        "westus",
				},
			}
			client := newProjectEnvironmentClient(t, server)
			args := &azdext.ProjectEventArgs{
				Project: &azdext.ProjectConfig{
					Services: map[string]*azdext.ServiceConfig{
						"project": {
							Host: aiProjectHost,
							AdditionalProperties: mustProjectProperties(t, map[string]any{
								"deployments": []any{
									map[string]any{
										"name":  "chat",
										"model": map[string]any{"name": "gpt-4.1-mini", "version": "2025-04-14"},
										"sku":   map[string]any{"name": "GlobalStandard", "capacity": 10},
									},
								},
							}),
						},
					},
				},
			}

			require.NoError(t, projectPredeployHandler(t.Context(), client, args))
			assert.Empty(t, server.models)
			assert.Empty(t, server.deployments)
			assert.NotContains(t, server.values, projectDeploymentsEnvKey)
			assert.Equal(t, "chat", server.values["AZURE_AI_MODEL_DEPLOYMENT_NAME"])
		})
	}

	t.Run("seeds from AI_PROJECT_DEPLOYMENTS override or skips when empty or on-disk", func(t *testing.T) {
		const key = "AZURE_AI_MODEL_DEPLOYMENT_NAME"
		const override = `[{"name":"env-chat","model":{"name":"gpt-4.1","format":"OpenAI","version":"1"},` +
			`"sku":{"name":"Standard","capacity":1}}]`
		for _, tc := range []struct {
			name     string
			override string
			onDisk   bool
			want     string
		}{
			{name: "from AI_PROJECT_DEPLOYMENTS", override: override, want: "env-chat"},
			{name: "empty AI_PROJECT_DEPLOYMENTS", override: "[]", want: ""},
			{name: "on-disk infra present", onDisk: true, want: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte("name: test\n"), 0o600))
				if tc.onDisk {
					infra := filepath.Join(root, "infra")
					require.NoError(t, os.MkdirAll(infra, 0o750))
					require.NoError(t, os.WriteFile(filepath.Join(infra, "main.bicep"), []byte("// on disk\n"), 0o600))
				}
				values := map[string]string{}
				if tc.override != "" {
					values[projectDeploymentsEnvKey] = tc.override
				}
				server := &recordingProjectEnvironmentServer{
					envName: "dev",
					values:  values,
				}
				client := newProjectEnvironmentClient(t, server)
				args := &azdext.ProjectEventArgs{
					Project: &azdext.ProjectConfig{
						Path: root,
						Services: map[string]*azdext.ServiceConfig{
							"project": {
								Host: aiProjectHost,
								AdditionalProperties: mustProjectProperties(t, map[string]any{
									"deployments": []any{
										map[string]any{"name": "yaml-chat"},
									},
								}),
							},
						},
					},
				}

				require.NoError(t, projectPredeployHandler(t.Context(), client, args))
				assert.Empty(t, server.models)
				assert.Empty(t, server.deployments)
				assert.Equal(t, tc.override, server.values[projectDeploymentsEnvKey])
				assert.Equal(t, tc.want, server.values[key])
			})
		}
	})

	t.Run("validates project and ACR reuse", func(t *testing.T) {
		require.ErrorContains(t, projectPredeployHandler(t.Context(), nil, nil), "no project")

		// No azure.ai.project service is a no-op before environment lookup.
		require.NoError(t, projectPredeployHandler(t.Context(), nil, &azdext.ProjectEventArgs{
			Project: &azdext.ProjectConfig{
				Services: map[string]*azdext.ServiceConfig{
					"agent": {Host: "azure.ai.agent"},
				},
			},
		}))

		// Duplicate azure.ai.project services fail config validation.
		require.ErrorContains(t, projectPredeployHandler(t.Context(), nil, &azdext.ProjectEventArgs{
			Project: &azdext.ProjectConfig{
				Services: map[string]*azdext.ServiceConfig{
					"first":  {Host: aiProjectHost},
					"second": {Host: aiProjectHost},
				},
			},
		}), "multiple services")

		// ACR reuse gate runs during predeploy.
		t.Setenv(synthesis.ACRReuseEnvVar, "false")
		root := t.TempDir()
		raw := []byte("infra:\n  provider: microsoft.foundry\nservices:\n  project:\n    host: azure.ai.project\n")
		require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), raw, 0o600))
		server := &recordingProjectEnvironmentServer{
			envName: "dev",
			values:  map[string]string{},
			config: map[string][]byte{
				synthesis.ACRPendingConfigKey: []byte(`{"version":1}`),
			},
		}
		client := newProjectEnvironmentClient(t, server)
		err := projectPredeployHandler(t.Context(), client, &azdext.ProjectEventArgs{
			Project: &azdext.ProjectConfig{
				Path: root,
				Services: map[string]*azdext.ServiceConfig{
					"project": {Host: aiProjectHost},
				},
			},
		})
		require.ErrorContains(t, err, synthesis.ACRReuseEnvVar)
	})
}

func TestProjectOnDiskFoundryTemplatePresentEdgeCases(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, infra, file, wantErr string
		want                       bool
	}{
		{
			name:  "user Terraform is not subject to Foundry path or module rules",
			infra: "  provider: terraform\n  path: ../shared-tf\n  module: stack.v1\n",
			want:  true,
		},
		{
			name: "inspect only the active Foundry layer",
			infra: "  layers:\n    - name: shared\n      provider: terraform\n      path: ../shared-tf\n" +
				"    - name: foundry\n      provider: microsoft.foundry\n",
			file: "main.bicep",
			want: true,
		},
		{
			name:    "reject an escaping Foundry layer path before inspecting it",
			infra:   "  layers:\n    - name: foundry\n      provider: microsoft.foundry\n      path: ../outside\n",
			wantErr: "must be inside the project",
		},
		{
			name:  "explicit Foundry provider ignores stray Terraform files",
			infra: "  provider: microsoft.foundry\n",
			file:  "extra.tf",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			raw := "name: test\ninfra:\n" + tc.infra
			require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(raw), 0o600))
			if tc.file != "" {
				infraDir := filepath.Join(root, "infra")
				require.NoError(t, os.Mkdir(infraDir, 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(infraDir, tc.file), []byte("// on disk\n"), 0o600))
			}
			present, err := projectOnDiskFoundryTemplatePresent(&azdext.ProjectConfig{Path: root})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, present)
		})
	}
}

func TestProjectOnDiskFoundryTemplatePresentUsesFilesystemCaseRules(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	raw := "name: test\ninfra:\n  provider: microsoft.foundry\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(raw), 0o600))
	infra := filepath.Join(root, "infra")
	require.NoError(t, os.Mkdir(infra, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(infra, "Main.bicep"), []byte("// on disk\n"), 0o600))

	_, lookupErr := os.Stat(filepath.Join(infra, "main.bicep"))
	if lookupErr != nil {
		require.ErrorIs(t, lookupErr, os.ErrNotExist)
	}
	present, err := projectOnDiskFoundryTemplatePresent(&azdext.ProjectConfig{Path: root})
	require.NoError(t, err)
	assert.Equal(t, lookupErr == nil, present, "ownership must agree with the template path lookup")
}

func TestProjectOnDiskFoundryTemplatePresentExternalDefaultDirectory(t *testing.T) {
	t.Parallel()
	root, external := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(external, "main.bicep"), []byte("// user owned\n"), 0o600))
	if err := os.Symlink(external, filepath.Join(root, "infra")); err != nil {
		t.Skipf("cannot create directory symlink: %v", err)
	}

	manifest := filepath.Join(root, "azure.yaml")
	require.NoError(t, os.WriteFile(manifest, []byte("name: test\n"), 0o600))
	project := &azdext.ProjectConfig{Path: root}
	present, err := projectOnDiskFoundryTemplatePresent(project)
	require.NoError(t, err)
	assert.True(t, present, "implicit infrastructure stays user-owned without scanning it")
	_, err = projectInfraOwnsDeployments(project, projectInfraDeclaration{})
	require.ErrorContains(t, err, "escapes the project through a symbolic link")

	require.NoError(t, os.WriteFile(manifest, []byte("name: test\ninfra:\n  provider: microsoft.foundry\n"), 0o600))
	_, err = projectOnDiskFoundryTemplatePresent(project)
	require.ErrorContains(t, err, "escapes the project through a symbolic link")
}
