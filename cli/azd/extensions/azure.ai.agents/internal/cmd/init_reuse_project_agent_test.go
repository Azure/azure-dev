// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"azure.ai.projects/synthesis"
	"azureaiagent/internal/pkg/agents/agent_yaml"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

type reuseInitACREnvironmentServer struct {
	testEnvironmentServiceServer
}

func (s *reuseInitACREnvironmentServer) List(
	context.Context, *azdext.EmptyRequest,
) (*azdext.EnvironmentListResponse, error) {
	response := &azdext.EnvironmentListResponse{}
	for name := range s.environments {
		response.Environments = append(response.Environments, &azdext.EnvironmentDescription{
			Name: name, Default: s.current.GetName() == name,
		})
	}
	return response, nil
}

type reuseInitACRPromptServer struct {
	initACRPromptServer
}

func (s *reuseInitACRPromptServer) Confirm(
	context.Context, *azdext.ConfirmRequest,
) (*azdext.ConfirmResponse, error) {
	return &azdext.ConfirmResponse{Value: new(true)}, nil
}

func executeReuseInitACR(
	t *testing.T,
	environments *reuseInitACREnvironmentServer,
	workflow *recordingProjectWorkflowServer,
	prompts azdext.PromptServiceServer,
	project azdext.ProjectServiceServer,
	account *sourceInitACRAccountServer,
	noPrompt bool,
	envName string,
	args ...string,
) error {
	t.Helper()
	setTimedInitAuth(t)
	server := grpc.NewServer()
	azdext.RegisterEnvironmentServiceServer(server, environments)
	azdext.RegisterWorkflowServiceServer(server, workflow)
	azdext.RegisterProjectServiceServer(server, project)
	azdext.RegisterPromptServiceServer(server, prompts)
	azdext.RegisterAccountServiceServer(server, account)
	azdext.RegisterAiModelServiceServer(server, &initAuthOrderingAiServer{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close() })
	t.Setenv("AZD_SERVER", listener.Addr().String())
	command := newInitCommand(
		&azdext.ExtensionContext{NoPrompt: noPrompt, Environment: envName}, testProjectsACRHelp(workflow),
	)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs(args)
	return command.Execute()
}

func TestInitACRReusePlansBeforeEnvironmentCreation(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "true")
	for _, tt := range []struct {
		name               string
		prompted           string
		subscription       string
		envName            string
		registry           string
		wantError          string
		promptError        error
		existing, noPrompt bool
		wantPrompts        int
		directoryGroup     bool
	}{
		{name: "prompted mismatch", envName: "fresh", prompted: "other",
			wantError: "same subscription", wantPrompts: 1},
		{name: "cancelled subscription", envName: "fresh",
			promptError: status.Error(codes.Canceled, "subscription selection cancelled"),
			wantError:   "cancelled", wantPrompts: 1},
		{name: "derived teardown group", prompted: "sub",
			registry:  strings.Replace(testInitACRID, "/registry-rg/", "/rg-test-agent-dev/", 1),
			wantError: "resource group"},
		{name: "configured teardown group", existing: true, envName: "test-agent-dev", subscription: "sub",
			registry:  strings.Replace(testInitACRID, "/registry-rg/", "/rg-test-agent-dev/", 1),
			wantError: "azd down deletes"},
		{name: "headless teardown group", noPrompt: true,
			registry:  strings.Replace(testInitACRID, "/registry-rg/", "/rg-test-agent-dev/", 1),
			wantError: "resource group"},
		{name: "configured mismatch", existing: true, envName: "test", subscription: "other",
			wantError: "same subscription"},
		{name: "matching prompted subscription", envName: "fresh", prompted: "SUB", wantPrompts: 1},
		{name: "matching derived environment", prompted: "sub", wantPrompts: 1},
		{name: "unused directory group", prompted: "sub", wantPrompts: 1, directoryGroup: true},
		{name: "headless unused directory group", noPrompt: true, directoryGroup: true},
		{name: "existing environment without subscription", existing: true, envName: "test",
			prompted: "sub", wantPrompts: 1},
		{name: "matching configured subscription", existing: true, envName: "test", subscription: "sub"},
		{name: "headless missing scope defers", envName: "fresh", noPrompt: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			content := []byte("name: test\nservices:\n  foundry:\n    host: azure.ai.project\n" +
				"  agent:\n    host: azure.ai.agent\n    kind: hosted\n    name: test-agent\n")
			require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), content, 0o600))
			project := &helpersProjectServer{project: &azdext.ProjectConfig{
				Path: root,
				Services: map[string]*azdext.ServiceConfig{
					"agent": inlineAgentService(t, "agent", "test-agent"),
				},
			}}
			beforeProject := proto.Clone(project.project)
			environments := &reuseInitACREnvironmentServer{testEnvironmentServiceServer: testEnvironmentServiceServer{
				environments: map[string]*azdext.Environment{},
				values:       map[string]map[string]string{},
				config:       map[string][]byte{},
			}}
			if tt.existing {
				environments.current = &azdext.Environment{Name: tt.envName}
				environments.environments[tt.envName] = environments.current
				environments.values[tt.envName] = map[string]string{
					"AZURE_SUBSCRIPTION_ID": tt.subscription,
					"AZURE_TENANT_ID":       "resource-tenant",
				}
			}
			beforeValues := maps.Clone(environments.values[tt.envName])
			beforeCurrent := proto.Clone(environments.current)
			beforeConfig := maps.Clone(environments.config)
			beforeEnvironmentCount := len(environments.environments)
			prompts := &reuseInitACRPromptServer{initACRPromptServer: initACRPromptServer{
				subscription: &azdext.Subscription{
					Id: tt.prompted, TenantId: "resource-tenant", UserTenantId: "user-tenant",
				},
				err: tt.promptError,
			}}
			account := &sourceInitACRAccountServer{}
			envName := tt.envName
			if envName == "" {
				envName = "test-agent-dev"
			}
			workflow := &recordingProjectWorkflowServer{}
			workflow.runHook = func(call int) error {
				args := workflow.requests[call-1].Workflow.Steps[0].Command.Args
				if len(args) >= 2 && args[0] == "env" && args[1] == "new" {
					if !slices.Equal(args, []string{"env", "new", envName}) {
						return fmt.Errorf("unexpected environment creation arguments: %v", args)
					}
					environment := &azdext.Environment{Name: envName}
					environments.environments[envName] = environment
					environments.current = environment
					environments.values[envName] = map[string]string{}
					return nil
				}
				if tt.wantError != "" {
					return errors.New("authoring reached before registry scope preflight")
				}
				if !tt.noPrompt {
					values := environments.values[envName]
					if values["AZURE_SUBSCRIPTION_ID"] == "" || values["AZURE_TENANT_ID"] != "user-tenant" {
						return errors.New("authoring would require another subscription selection")
					}
				}
				return nil
			}
			registry := tt.registry
			if registry == "" {
				registry = testInitACRID
			}
			if tt.directoryGroup {
				group := "rg-" + deriveEnvName(&initFlags{}, ".")
				require.NotEqual(t, "rg-"+envName, group)
				registry = strings.Replace(testInitACRID, "/registry-rg/", "/"+group+"/", 1)
			}
			args := []string{"--acr-resource-id", registry}
			err := executeReuseInitACR(t, environments, workflow, prompts, project, account, tt.noPrompt, tt.envName, args...)
			require.Equal(t, tt.wantPrompts, prompts.calls)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				require.Empty(t, workflow.requests)
				require.Empty(t, environments.setKeys)
				require.Equal(t, beforeValues, environments.values[tt.envName])
				require.Equal(t, beforeConfig, environments.config)
				require.True(t, proto.Equal(beforeCurrent, environments.current))
				require.Empty(t, account.subscriptions)
				require.Len(t, environments.environments, beforeEnvironmentCount)
			} else {
				require.NoError(t, err)
				wantCalls := 2
				if tt.existing {
					wantCalls = 1
				}
				require.Len(t, workflow.requests, wantCalls)
				projectArgs := []string{"ai", "project", "add"}
				if tt.noPrompt {
					projectArgs = append(projectArgs, "--no-prompt")
					require.Empty(t, environments.setKeys)
					require.Empty(t, account.subscriptions)
				} else {
					values := environments.values[envName]
					require.True(t, strings.EqualFold("sub", values["AZURE_SUBSCRIPTION_ID"]))
					require.Equal(t, "user-tenant", values["AZURE_TENANT_ID"])
					require.Equal(t, []string{values["AZURE_SUBSCRIPTION_ID"]}, account.subscriptions)
				}
				projectArgs = append(projectArgs, "--output", "none", "--new-project", "--acr-resource-id", registry)
				require.Equal(t, expectedProjectWorkflowArgs(t, root, projectArgs...),
					workflowArgs(t, workflow, wantCalls-1))
				require.Equal(t, envName, environments.current.GetName())
			}
			require.True(t, proto.Equal(beforeProject, project.project))
			after, readErr := os.ReadFile(filepath.Join(root, "azure.yaml"))
			require.NoError(t, readErr)
			require.Equal(t, content, after)
			require.NoDirExists(t, filepath.Join(root, ".azure"))
		})
	}
}

// legacyConfigAgentService builds the deprecated shape, where the agent
// definition is nested under config: rather than inline on the service entry.
func legacyConfigAgentService(serviceName, agentName string) *azdext.ServiceConfig {
	return &azdext.ServiceConfig{
		Name: serviceName,
		Host: AiAgentHost,
		Config: &structpb.Struct{Fields: map[string]*structpb.Value{
			"kind": structpb.NewStringValue(string(agent_yaml.AgentKindHosted)),
			"name": structpb.NewStringValue(agentName),
		}},
	}
}

func TestProjectAgentServicesFrom(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		services map[string]*azdext.ServiceConfig
		want     []projectAgentService
		wantErr  string
	}{
		{
			name: "inline agent definition on the service entry",
			services: map[string]*azdext.ServiceConfig{
				"chat": inlineAgentService(t, "chat", "my-chat-agent"),
			},
			want: []projectAgentService{{ServiceName: "chat", AgentName: "my-chat-agent"}},
		},
		{
			name: "deprecated config-nested definition",
			services: map[string]*azdext.ServiceConfig{
				"chat": legacyConfigAgentService("chat", "legacy-agent"),
			},
			wantErr: "unsupported nested config block",
		},
		{
			name: "service without a definition is not reusable",
			services: map[string]*azdext.ServiceConfig{
				"chat": {Name: "chat", Host: AiAgentHost},
			},
			wantErr: "agent definition not found",
		},
		{
			name: "multiple agents are sorted by service name",
			services: map[string]*azdext.ServiceConfig{
				"zeta":  inlineAgentService(t, "zeta", "zeta-agent"),
				"alpha": inlineAgentService(t, "alpha", "alpha-agent"),
			},
			want: []projectAgentService{
				{ServiceName: "alpha", AgentName: "alpha-agent"},
				{ServiceName: "zeta", AgentName: "zeta-agent"},
			},
		},
		{
			name: "non-agent Foundry services are ignored",
			services: map[string]*azdext.ServiceConfig{
				"project": {Name: "project", Host: "azure.ai.project"},
				"api":     {Name: "api", Host: "containerapp"},
			},
			want: nil,
		},
		{
			name:     "project with no services",
			services: nil,
			want:     nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := projectAgentServicesFrom(tt.services, t.TempDir())
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestProjectAgentServicesFrom_DiskDefinition(t *testing.T) {
	t.Parallel()

	for _, filename := range []string{"agent.yaml", "agent.yml"} {
		t.Run(filename, func(t *testing.T) {
			t.Parallel()

			projectRoot := t.TempDir()
			serviceDir := filepath.Join(projectRoot, "src", "chat")
			require.NoError(t, os.MkdirAll(serviceDir, 0o750))
			require.NoError(t, os.WriteFile(
				filepath.Join(serviceDir, filename),
				[]byte("kind: hosted\nname: disk-agent\nprotocols:\n"+
					"  - protocol: responses\n    version: \"1.0.0\"\n"),
				0o600,
			))

			services, err := projectAgentServicesFrom(map[string]*azdext.ServiceConfig{
				"chat": {
					Name:         "chat",
					Host:         AiAgentHost,
					RelativePath: "src/chat",
				},
			}, projectRoot)

			require.ErrorContains(t, err, "legacy file")
			assert.Empty(t, services)
		})
	}
}

func TestProjectAgentServicesFrom_RejectsUnsafeServicePaths(t *testing.T) {
	projectRoot := t.TempDir()
	outsideDir := t.TempDir()
	traversalPath, err := filepath.Rel(projectRoot, outsideDir)
	require.NoError(t, err)

	tests := []struct {
		name         string
		relativePath string
	}{
		{name: "absolute path", relativePath: outsideDir},
		{name: "traversal path", relativePath: traversalPath},
	}
	if runtime.GOOS != "windows" {
		linkPath := filepath.Join(projectRoot, "linked-agent")
		require.NoError(t, os.Symlink(outsideDir, linkPath))
		tests = append(tests, struct {
			name         string
			relativePath string
		}{name: "symlink escape", relativePath: "linked-agent"})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := inlineAgentService(t, "chat", "inline-agent")
			svc.RelativePath = tt.relativePath

			services, err := projectAgentServicesFrom(
				map[string]*azdext.ServiceConfig{"chat": svc},
				projectRoot,
			)
			assert.Empty(t, services)
			require.ErrorContains(t, err, "invalid project path")
		})
	}
}

// An implicit on-disk definition is not a reusable unified project service.
func TestDetectProjectAgentServices_ConfiguredDiskDefinitionFromServiceDir(t *testing.T) {
	projectRoot := t.TempDir()
	serviceDir := filepath.Join(projectRoot, "src", "chat")
	require.NoError(t, os.MkdirAll(serviceDir, 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(serviceDir, "agent.yaml"),
		[]byte("kind: hosted\nname: disk-agent\nprotocols:\n"+
			"  - protocol: responses\n    version: \"1.0.0\"\n"),
		0o600,
	))
	writeReuseTestFile(t, projectRoot, "azure.yaml", "name: test\n")
	t.Chdir(projectRoot)

	client := newHelpersTestAzdClient(t,
		&helpersProjectServer{project: &azdext.ProjectConfig{
			Path: projectRoot,
			Services: map[string]*azdext.ServiceConfig{
				"chat": {
					Name:         "chat",
					Host:         AiAgentHost,
					RelativePath: "src/chat",
				},
			},
		}},
		&helpersPromptServer{},
	)

	detection, err := detectProjectAgentServices(t.Context(), client)
	require.Error(t, err)
	assert.Empty(t, detection.services)
}

// Ordering must not depend on Go's randomized map iteration, so the same input
// is evaluated repeatedly.
func TestProjectAgentServicesFrom_OrderingIsStable(t *testing.T) {
	t.Parallel()

	services := map[string]*azdext.ServiceConfig{
		"delta":   inlineAgentService(t, "delta", "delta"),
		"alpha":   inlineAgentService(t, "alpha", "alpha"),
		"charlie": inlineAgentService(t, "charlie", "c-agent"),
		"bravo":   inlineAgentService(t, "bravo", "bravo"),
	}
	want := []projectAgentService{
		{ServiceName: "alpha", AgentName: "alpha"},
		{ServiceName: "bravo", AgentName: "bravo"},
		{ServiceName: "charlie", AgentName: "c-agent"},
		{ServiceName: "delta", AgentName: "delta"},
	}
	projectRoot := t.TempDir()

	for range 20 {
		got, err := projectAgentServicesFrom(services, projectRoot)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
}

func TestValidateExistingProjectAgentServices(t *testing.T) {
	t.Run("direct and root ref ignore stale unreferenced legacy files", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(root, "definition.yaml"),
			[]byte("kind: hosted\nname: referenced-agent\n"),
			0o600,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(root, "agent.yaml"),
			[]byte("not: [valid"),
			0o600,
		))
		refProps, err := structpb.NewStruct(map[string]any{"$ref": "./definition.yaml"})
		require.NoError(t, err)

		project := &azdext.ProjectConfig{
			Path: root,
			Services: map[string]*azdext.ServiceConfig{
				"direct": inlineAgentService(t, "direct", "direct-agent"),
				"ref": {
					Name:                 "ref",
					Host:                 AiAgentHost,
					AdditionalProperties: refProps,
				},
			},
		}
		require.NoError(t, validateExistingProjectAgentServices(project))
	})

	for _, tt := range []struct {
		name    string
		setup   func(t *testing.T, root string) *azdext.ServiceConfig
		wantErr string
	}{
		{
			name: "implicit legacy file",
			setup: func(t *testing.T, root string) *azdext.ServiceConfig {
				require.NoError(t, os.WriteFile(
					filepath.Join(root, "agent.yaml"),
					[]byte("kind: hosted\nname: legacy\n"),
					0o600,
				))
				return &azdext.ServiceConfig{Name: "agent", Host: AiAgentHost}
			},
			wantErr: "found legacy file agent.yaml",
		},
		{
			name: "missing definition",
			setup: func(*testing.T, string) *azdext.ServiceConfig {
				return &azdext.ServiceConfig{Name: "agent", Host: AiAgentHost}
			},
			wantErr: "agent definition not found",
		},
		{
			name: "nested config",
			setup: func(*testing.T, string) *azdext.ServiceConfig {
				return legacyConfigAgentService("agent", "legacy")
			},
			wantErr: "unsupported nested config block",
		},
		{
			name: "malformed authoritative ref",
			setup: func(t *testing.T, _ string) *azdext.ServiceConfig {
				props, err := structpb.NewStruct(map[string]any{"$ref": "./missing.yaml"})
				require.NoError(t, err)
				return &azdext.ServiceConfig{
					Name:                 "agent",
					Host:                 AiAgentHost,
					AdditionalProperties: props,
				}
			},
			wantErr: "missing.yaml",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			err := validateExistingProjectAgentServices(&azdext.ProjectConfig{
				Path: root,
				Services: map[string]*azdext.ServiceConfig{
					"agent": tt.setup(t, root),
				},
			})
			require.ErrorContains(t, err, tt.wantErr)
			_, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected structured validation error, got %T", err)
		})
	}

	t.Run("environment override is rejected", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("AGENT_DEFINITION_PATH", filepath.Join(root, "agent.yaml"))
		err := validateExistingProjectAgentServices(&azdext.ProjectConfig{
			Path: root,
			Services: map[string]*azdext.ServiceConfig{
				"agent": inlineAgentService(t, "agent", "agent"),
			},
		})
		require.ErrorContains(t, err, "AGENT_DEFINITION_PATH")
	})

	t.Run("no agent services is allowed", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, validateExistingProjectAgentServices(&azdext.ProjectConfig{
			Path: t.TempDir(),
			Services: map[string]*azdext.ServiceConfig{
				"web": {Name: "web", Host: "containerapp"},
			},
		}))
	})

	t.Run("validation order is deterministic", func(t *testing.T) {
		t.Parallel()
		err := validateExistingProjectAgentServices(&azdext.ProjectConfig{
			Path: t.TempDir(),
			Services: map[string]*azdext.ServiceConfig{
				"zeta":  {Name: "zeta", Host: AiAgentHost},
				"alpha": {Name: "alpha", Host: AiAgentHost},
			},
		})
		require.ErrorContains(t, err, `service "alpha"`)
	})
}

// Reuse is only safe when the caller did not describe an agent to set up.
// Under --no-prompt reuse is unconditional, so any of these flags being ignored
// would silently no-op a scripted run.
func TestAgentDefiningFlagsSet(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		flags          *initFlags
		srcBlocksReuse bool
		want           bool
	}{
		{name: "no flags", flags: &initFlags{}, want: false},
		{name: "agent-name", flags: &initFlags{agentName: "my-agent"}, want: true},
		{name: "deploy-mode", flags: &initFlags{deployMode: "code"}, want: true},
		{name: "runtime", flags: &initFlags{runtime: "python_3_13"}, want: true},
		{name: "entry-point", flags: &initFlags{entryPoint: "app.py"}, want: true},
		{name: "dep-resolution", flags: &initFlags{depResolution: "bundled"}, want: true},
		{name: "model", flags: &initFlags{model: "gpt-5.4-mini"}, want: true},
		{name: "model-deployment", flags: &initFlags{modelDeployment: "my-deployment"}, want: true},
		{name: "project-id", flags: &initFlags{projectResourceId: "/subscriptions/x"}, want: true},
		{name: "acr-connection", flags: &initFlags{acrConnection: "my-acr"}, want: true},
		{name: "image", flags: &initFlags{image: "myacr.azurecr.io/agent:1"}, want: true},
		{name: "kind", flags: &initFlags{kind: "prompt-voice"}, want: true},
		{name: "voice", flags: &initFlags{voice: "en-US-AvaNeural"}, want: true},
		{name: "registry connection", flags: &initFlags{registryConnection: "private-registry"}, want: true},
		{name: "protocol", flags: &initFlags{protocols: []string{"responses"}}, want: true},

		// An explicit --src names where a new agent's source goes, so it opts
		// out. A positional path is classified separately against the project
		// root after detection.
		{
			name:           "explicit --src",
			flags:          &initFlags{src: "agents/chat"},
			srcBlocksReuse: true,
			want:           true,
		},
		{
			name:  "src folded from a positional arg is not an explicit flag",
			flags: &initFlags{src: "."},
			want:  false,
		},

		// Neither describes the agent, so both stay compatible with reuse.
		{name: "env alone does not opt out", flags: &initFlags{env: "dev"}, want: false},
		{name: "infra alone does not opt out", flags: &initFlags{infra: "bicep"}, want: false},
		{name: "no-prompt alone does not opt out", flags: &initFlags{noPrompt: true}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, agentDefiningFlagsSet(tt.flags, tt.srcBlocksReuse))
		})
	}
}

func TestCanReuseExistingAgentConfiguration(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		flags            *initFlags
		manifestDeclined bool
		srcBlocksReuse   bool
		want             bool
	}{
		{name: "no caller intent allows reuse", flags: &initFlags{}, want: true},
		{
			name:  "no-prompt alone allows reuse",
			flags: &initFlags{noPrompt: true},
			want:  true,
		},
		{
			name: "agent-defining flags block reuse under no-prompt",
			flags: &initFlags{
				noPrompt:   true,
				deployMode: "code",
				runtime:    "python_3_13",
				entryPoint: "app.py",
			},
		},
		{
			name:  "manifest pointer blocks reuse",
			flags: &initFlags{templatePointer: "agent.manifest.yaml"},
		},
		{
			name:  "force blocks reuse",
			flags: &initFlags{force: true},
		},
		{
			name:             "declined manifest blocks rediscovery",
			flags:            &initFlags{},
			manifestDeclined: true,
		},
		{
			name:           "explicit source blocks reuse",
			flags:          &initFlags{src: "src/new"},
			srcBlocksReuse: true,
		},
		{
			name: "explicit source is valid for bare-definition reuse",
			flags: &initFlags{
				src: "src/existing",
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, canReuseExistingAgentConfiguration(
				tt.flags,
				tt.manifestDeclined,
				tt.srcBlocksReuse,
			))
		})
	}
}

// Regression guard for the positional form documented in the command's Use
// string: `azd ai agent init .` resolves to flags.src via applyPositionalArg,
// which must not be mistaken for an explicit --src before it is compared with
// the active project root (#9154).
func TestAgentDefiningFlagsSet_PositionalPathKeepsReuse(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	flags := &initFlags{}
	cmd := newInitCommand(&azdext.ExtensionContext{})

	require.NoError(t, applyPositionalArg(dir, flags, cmd))
	require.Equal(t, dir, flags.src, "a positional directory is folded into flags.src")

	assert.False(t, agentDefiningFlagsSet(flags, cmd.Flags().Changed("src")),
		"a positional path must not be treated as an explicit --src flag")
}

func TestPositionalSourceOptsOutOfReuse(t *testing.T) {
	t.Parallel()

	projectRoot := t.TempDir()
	agentDir := filepath.Join(projectRoot, "agents", "new")
	otherDir := filepath.Join(projectRoot, "agents", "other")
	outsideDir := t.TempDir()
	require.NoError(t, os.MkdirAll(agentDir, 0o750))
	require.NoError(t, os.MkdirAll(otherDir, 0o750))
	traversalPath, err := filepath.Rel(projectRoot, outsideDir)
	require.NoError(t, err)

	tests := []struct {
		name                string
		src                 string
		projectRoot         string
		serviceRelativePath string
		want                bool
	}{
		{
			name:        "project root keeps reuse",
			src:         projectRoot,
			projectRoot: projectRoot,
			want:        false,
		},
		{
			name:                "configured service directory keeps reuse",
			src:                 agentDir,
			projectRoot:         projectRoot,
			serviceRelativePath: "agents/new",
			want:                false,
		},
		{
			name:                "unconfigured agent directory opts out",
			src:                 otherDir,
			projectRoot:         projectRoot,
			serviceRelativePath: "agents/new",
			want:                true,
		},
		{
			name:                "no positional source keeps reuse",
			src:                 "",
			projectRoot:         projectRoot,
			serviceRelativePath: "agents/new",
			want:                false,
		},
		{
			name:                "missing project root opts out conservatively",
			src:                 projectRoot,
			projectRoot:         "",
			serviceRelativePath: "agents/new",
			want:                true,
		},
		{
			name:                "absolute service path cannot authorize reuse",
			src:                 outsideDir,
			projectRoot:         projectRoot,
			serviceRelativePath: outsideDir,
			want:                true,
		},
		{
			name:                "traversal service path cannot authorize reuse",
			src:                 outsideDir,
			projectRoot:         projectRoot,
			serviceRelativePath: traversalPath,
			want:                true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			services := []projectAgentService{{
				ServiceName:  "new",
				RelativePath: tt.serviceRelativePath,
			}}
			assert.Equal(t, tt.want, positionalSourceOptsOutOfReuse(
				tt.src,
				tt.projectRoot,
				services,
			))
		})
	}
}

func TestPositionalSourceOptsOutOfReuse_RejectsSymlinkEscape(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires elevated privileges on some Windows hosts")
	}

	projectRoot := t.TempDir()
	outsideDir := t.TempDir()
	linkPath := filepath.Join(projectRoot, "linked-agent")
	require.NoError(t, os.Symlink(outsideDir, linkPath))

	services := []projectAgentService{{
		ServiceName:  "linked",
		RelativePath: "linked-agent",
	}}
	assert.True(t, positionalSourceOptsOutOfReuse(linkPath, projectRoot, services),
		"a service path that resolves outside the project must not authorize reuse")
}

func TestDescribeProjectAgentServices(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		services []projectAgentService
		want     string
	}{
		{
			name:     "agent name differs from the service key",
			services: []projectAgentService{{ServiceName: "chat", AgentName: "my-chat-agent"}},
			want:     `"chat" (agent: my-chat-agent)`,
		},
		{
			name:     "agent name matching the service key is not repeated",
			services: []projectAgentService{{ServiceName: "chat", AgentName: "chat"}},
			want:     `"chat"`,
		},
		{
			name: "multiple services are comma separated",
			services: []projectAgentService{
				{ServiceName: "alpha", AgentName: "alpha"},
				{ServiceName: "zeta", AgentName: "zeta-agent"},
			},
			want: `"alpha", "zeta" (agent: zeta-agent)`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, describeProjectAgentServices(tt.services))
		})
	}
}
