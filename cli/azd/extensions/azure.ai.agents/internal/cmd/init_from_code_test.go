// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"azure.ai.projects/synthesis"
	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/featureflags"
	"azureaiagent/internal/pkg/agents/agent_yaml"
	"azureaiagent/internal/project"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestSanitizeAgentName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "simple lowercase name",
			input:    "my-agent",
			expected: "my-agent",
		},
		{
			name:     "uppercase converted to lowercase",
			input:    "My-Agent",
			expected: "my-agent",
		},
		{
			name:     "spaces replaced with hyphens",
			input:    "my agent name",
			expected: "my-agent-name",
		},
		{
			name:     "special characters replaced with hyphens",
			input:    "my_agent@name!",
			expected: "my-agent-name",
		},
		{
			name:     "consecutive hyphens collapsed",
			input:    "my---agent",
			expected: "my-agent",
		},
		{
			name:     "leading and trailing hyphens stripped",
			input:    "-my-agent-",
			expected: "my-agent",
		},
		{
			name:     "mixed special chars become single hyphen",
			input:    "My Agent!!Name",
			expected: "my-agent-name",
		},
		{
			name:     "empty string returns default",
			input:    "",
			expected: "my-agent",
		},
		{
			name:     "all special characters returns default",
			input:    "!!!@@@",
			expected: "my-agent",
		},
		{
			name:     "numeric name preserved",
			input:    "agent123",
			expected: "agent123",
		},
		{
			name:     "truncate to 63 chars",
			input:    "abcdefghijklmnopqrstuvwxyz-abcdefghijklmnopqrstuvwxyz-abcdefghijklmnopqrstuvwxyz",
			expected: "abcdefghijklmnopqrstuvwxyz-abcdefghijklmnopqrstuvwxyz-abcdefghi",
		},
		{
			name:     "truncate strips trailing hyphen",
			input:    "abcdefghijklmnopqrstuvwxyz-abcdefghijklmnopqrstuvwxyz-abcdefgh-extra-long-stuff",
			expected: "abcdefghijklmnopqrstuvwxyz-abcdefghijklmnopqrstuvwxyz-abcdefgh",
		},
		{
			name:     "dots replaced with hyphens",
			input:    "my.agent.name",
			expected: "my-agent-name",
		},
		{
			name:     "underscores replaced with hyphens",
			input:    "my_agent_name",
			expected: "my-agent-name",
		},
		{
			name:     "only hyphens returns default",
			input:    "---",
			expected: "my-agent",
		},
		{
			name:     "non-ASCII characters stripped",
			input:    "Ünö Ägent",
			expected: "n-gent",
		},
		{
			name:     "all non-ASCII falls back to default",
			input:    "日本語エージェント",
			expected: "my-agent",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := sanitizeAgentName(tt.input)
			if result != tt.expected {
				t.Errorf("sanitizeAgentName(%q) = %q, want %q", tt.input, result, tt.expected)
			}
			if err := agent_yaml.ValidateAgentName(result); err != nil {
				t.Errorf("sanitizeAgentName(%q) produced invalid agent name %q: %v", tt.input, result, err)
			}
		})
	}
}

func TestNormalizeForFuzzyMatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "lowercase passthrough",
			input:    "gpt4o",
			expected: "gpt4o",
		},
		{
			name:     "uppercase converted to lowercase",
			input:    "GPT4O",
			expected: "gpt4o",
		},
		{
			name:     "hyphens removed",
			input:    "gpt-4o",
			expected: "gpt4o",
		},
		{
			name:     "dots removed",
			input:    "gpt.4o",
			expected: "gpt4o",
		},
		{
			name:     "underscores removed",
			input:    "gpt_4o",
			expected: "gpt4o",
		},
		{
			name:     "spaces removed",
			input:    "gpt 4o",
			expected: "gpt4o",
		},
		{
			name:     "multiple separators removed",
			input:    "gpt-4.o_mini",
			expected: "gpt4omini",
		},
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "only separators",
			input:    "---...__",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := normalizeForFuzzyMatch(tt.input)
			if result != tt.expected {
				t.Errorf("normalizeForFuzzyMatch(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

func TestFuzzyFilterModels(t *testing.T) {
	t.Parallel()

	models := []string{
		"gpt-4o",
		"gpt-4o-mini",
		"gpt-4",
		"gpt-3.5-turbo",
		"claude-3-opus",
		"llama-3-70b",
		"text-embedding-ada-002",
	}

	tests := []struct {
		name       string
		searchTerm string
		expected   []string
	}{
		{
			name:       "empty search returns all",
			searchTerm: "",
			expected:   models,
		},
		{
			name:       "exact match",
			searchTerm: "gpt-4o",
			expected:   []string{"gpt-4o", "gpt-4o-mini"},
		},
		{
			name:       "case insensitive search",
			searchTerm: "GPT-4O",
			expected:   []string{"gpt-4o", "gpt-4o-mini"},
		},
		{
			name:       "fuzzy without separators",
			searchTerm: "gpt4o",
			expected:   []string{"gpt-4o", "gpt-4o-mini"},
		},
		{
			name:       "partial match",
			searchTerm: "llama",
			expected:   []string{"llama-3-70b"},
		},
		{
			name:       "no match",
			searchTerm: "nonexistent",
			expected:   nil,
		},
		{
			name:       "match across separator boundaries",
			searchTerm: "embedding",
			expected:   []string{"text-embedding-ada-002"},
		},
		{
			name:       "match with dot separator in search",
			searchTerm: "3.5",
			expected:   []string{"gpt-3.5-turbo"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := fuzzyFilterModels(models, tt.searchTerm)
			if !stringSlicesEqual(result, tt.expected) {
				t.Errorf("fuzzyFilterModels(%v, %q) = %v, want %v", models, tt.searchTerm, result, tt.expected)
			}
		})
	}
}

func TestFindDefaultModelIndex(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		modelNames []string
		expected   int32
	}{
		{
			name:       "gpt-4o present",
			modelNames: []string{"claude-3", "gpt-4o", "llama-3"},
			expected:   1,
		},
		{
			name:       "gpt-4o first",
			modelNames: []string{"gpt-4o", "gpt-4o-mini", "gpt-4"},
			expected:   0,
		},
		{
			name:       "no gpt-4o but gpt-4 prefix present",
			modelNames: []string{"claude-3", "gpt-4", "llama-3"},
			expected:   1,
		},
		{
			name:       "no gpt-4o but gpt-4-turbo present",
			modelNames: []string{"claude-3", "gpt-4-turbo", "llama-3"},
			expected:   1,
		},
		{
			name:       "no gpt models returns 0",
			modelNames: []string{"claude-3", "llama-3", "phi-3"},
			expected:   0,
		},
		{
			name:       "empty list returns 0",
			modelNames: []string{},
			expected:   0,
		},
		{
			name:       "gpt-4o preferred over gpt-4",
			modelNames: []string{"gpt-4", "gpt-4o", "gpt-4-turbo"},
			expected:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := findDefaultModelIndex(tt.modelNames)
			if result != tt.expected {
				t.Errorf("findDefaultModelIndex(%v) = %d, want %d", tt.modelNames, result, tt.expected)
			}
		})
	}
}

func TestExtractSubscriptionId(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		resourceId string
		expected   string
	}{
		{
			name:       "standard resource id",
			resourceId: "/subscriptions/12345-abcde/resourceGroups/myRg/providers/Microsoft.CognitiveServices/accounts/myAccount",
			expected:   "12345-abcde",
		},
		{
			name:       "project resource id",
			resourceId: "/subscriptions/sub-id-123/resourceGroups/rg/providers/Microsoft.CognitiveServices/accounts/acct/projects/proj",
			expected:   "sub-id-123",
		},
		{
			name:       "case insensitive subscriptions",
			resourceId: "/Subscriptions/CASE-ID/resourceGroups/rg/providers/Microsoft.CognitiveServices/accounts/acct",
			expected:   "CASE-ID",
		},
		{
			name:       "empty string",
			resourceId: "",
			expected:   "",
		},
		{
			name:       "no subscriptions segment",
			resourceId: "/resourceGroups/myRg/providers/Microsoft.CognitiveServices/accounts/myAccount",
			expected:   "",
		},
		{
			name:       "subscriptions at end with no value",
			resourceId: "/subscriptions",
			expected:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := extractSubscriptionId(tt.resourceId)
			if result != tt.expected {
				t.Errorf("extractSubscriptionId(%q) = %q, want %q", tt.resourceId, result, tt.expected)
			}
		})
	}
}

func TestExtractResourceGroup(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		resourceId string
		expected   string
	}{
		{
			name:       "standard resource id",
			resourceId: "/subscriptions/sub-123/resourceGroups/myResourceGroup/providers/Microsoft.CognitiveServices/accounts/myAccount",
			expected:   "myResourceGroup",
		},
		{
			name:       "case insensitive resourceGroups",
			resourceId: "/subscriptions/sub-123/ResourceGroups/MyRG/providers/Microsoft.CognitiveServices/accounts/acct",
			expected:   "MyRG",
		},
		{
			name:       "empty string",
			resourceId: "",
			expected:   "",
		},
		{
			name:       "no resourceGroups segment",
			resourceId: "/subscriptions/sub-123/providers/Microsoft.CognitiveServices/accounts/acct",
			expected:   "",
		},
		{
			name:       "resourceGroups at end with no value",
			resourceId: "/subscriptions/sub-123/resourceGroups",
			expected:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := extractResourceGroup(tt.resourceId)
			if result != tt.expected {
				t.Errorf("extractResourceGroup(%q) = %q, want %q", tt.resourceId, result, tt.expected)
			}
		})
	}
}

func TestWriteAgentIgnoreToSrcDir(t *testing.T) {
	t.Parallel()

	t.Run("writes .agentignore and not agent.yaml", func(t *testing.T) {
		t.Parallel()

		srcDir := filepath.Join(t.TempDir(), "src")

		action := &InitFromCodeAction{}
		if err := action.writeAgentIgnoreToSrcDir(srcDir); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if _, err := os.Stat(filepath.Join(srcDir, ".agentignore")); err != nil {
			t.Fatalf("expected .agentignore to exist: %v", err)
		}
		// The agent definition now lives in azure.yaml; no agent.yaml on disk.
		if _, err := os.Stat(filepath.Join(srcDir, "agent.yaml")); !os.IsNotExist(err) {
			t.Fatalf("agent.yaml should not be written; stat err = %v", err)
		}
	})

	t.Run("creates nested directories", func(t *testing.T) {
		t.Parallel()

		srcDir := filepath.Join(t.TempDir(), "deep", "nested", "path")
		action := &InitFromCodeAction{}
		if err := action.writeAgentIgnoreToSrcDir(srcDir); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, err := os.Stat(filepath.Join(srcDir, ".agentignore")); err != nil {
			t.Fatalf("expected .agentignore to exist: %v", err)
		}
	})
}

func TestInitFromCodeAddToProjectRejectsUnqualifiedImage(t *testing.T) {
	server := &recordingProjectServer{}
	client := newProjectRecorderClient(t, server)
	action := &InitFromCodeAction{
		azdClient: client,
		flags:     &initFlags{noPrompt: true},
	}
	definition := &agent_yaml.ContainerAgent{
		AgentDefinition: agent_yaml.AgentDefinition{
			Kind: agent_yaml.AgentKindHosted,
			Name: "my-agent",
		},
		Image: "agent:v1",
	}

	err := action.addToProject(t.Context(), "src/my-agent", definition, false)
	require.ErrorContains(t, err, "must be in format registry/image[:tag]")

	server.mu.Lock()
	defer server.mu.Unlock()
	require.Empty(t, server.added)
}

func TestCreateDefinitionFromLocalAgent_NoPromptMissingAzureContextDefers(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := os.WriteFile(filepath.Join(dir, "main.py"), []byte("print('hello')\n"), 0600); err != nil {
		t.Fatalf("write source file: %v", err)
	}

	const envName = "agent-dev"
	envServer := &testEnvironmentServiceServer{
		values: map[string]map[string]string{envName: {}},
	}
	azdClient := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})
	action := &InitFromCodeAction{
		azdClient:    azdClient,
		environment:  &azdext.Environment{Name: envName},
		azureContext: nil,
		flags: &initFlags{
			noPrompt: true,
			env:      envName,
			model:    "gpt-4o",
		},
	}

	var definition *agent_yaml.ContainerAgent
	output, err := captureStdout(t, func() error {
		var runErr error
		protocols, err := selectHostedProtocols(t.Context(), action.azdClient, true, nil, io.Discard)
		if err != nil {
			return err
		}
		definition, runErr = action.createDefinitionFromLocalAgent(t.Context(), protocols)
		return runErr
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if definition == nil {
		t.Fatal("expected definition")
	}
	if envServer.values[envName]["USE_EXISTING_AI_PROJECT"] != "false" {
		t.Fatalf("USE_EXISTING_AI_PROJECT = %q, want false", envServer.values[envName]["USE_EXISTING_AI_PROJECT"])
	}
	if got := envServer.values[envName][pendingProvisionEnvVar]; got != pendingReasonProject {
		t.Fatalf("%s = %q, want %q", pendingProvisionEnvVar, got, pendingReasonProject)
	}
	if len(action.deploymentDetails) != 0 {
		t.Fatalf("deploymentDetails length = %d, want 0", len(action.deploymentDetails))
	}
	if !strings.Contains(output, "Model configuration was deferred") {
		t.Fatalf("output missing deferred model warning:\n%s", output)
	}
	if definition.EnvironmentVariables != nil {
		for _, envVar := range *definition.EnvironmentVariables {
			if envVar.Name == "AZURE_AI_MODEL_DEPLOYMENT_NAME" {
				t.Fatalf("deferred model configuration should not add %s", envVar.Name)
			}
		}
	}
}

type sourceInitACRPromptServer struct {
	initACRPromptServer
	locationCalls int
	agentName     string
	nameError     error
	nameCalls     int
}

func (s *sourceInitACRPromptServer) Prompt(
	_ context.Context, req *azdext.PromptRequest,
) (*azdext.PromptResponse, error) {
	if req.GetOptions().GetMessage() != "Enter a name for your agent" {
		return nil, status.Error(codes.FailedPrecondition, "unexpected source init text prompt")
	}
	s.nameCalls++
	if s.nameError != nil {
		return nil, s.nameError
	}
	return &azdext.PromptResponse{Value: s.agentName}, nil
}

func (s *sourceInitACRPromptServer) PromptLocation(
	context.Context, *azdext.PromptLocationRequest,
) (*azdext.PromptLocationResponse, error) {
	s.locationCalls++
	return &azdext.PromptLocationResponse{Location: &azdext.Location{Name: "eastus2"}}, nil
}

func (s *sourceInitACRPromptServer) Select(
	_ context.Context, req *azdext.SelectRequest,
) (*azdext.SelectResponse, error) {
	for i, choice := range req.GetOptions().GetChoices() {
		if choice.GetValue() == "skip" || choice.GetValue() == initModeFromCode {
			return &azdext.SelectResponse{Value: new(int32(i))}, nil
		}
	}
	return nil, status.Error(codes.FailedPrecondition, "unexpected source init selection")
}

type sourceInitACRAccountServer struct {
	azdext.UnimplementedAccountServiceServer
	subscriptions []string
}

func (s *sourceInitACRAccountServer) LookupTenant(
	_ context.Context, req *azdext.LookupTenantRequest,
) (*azdext.LookupTenantResponse, error) {
	s.subscriptions = append(s.subscriptions, req.GetSubscriptionId())
	return &azdext.LookupTenantResponse{TenantId: "user-tenant"}, nil
}

func TestInitFromCodeValidatesACRBeforeSetupWrites(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "true")
	for _, tt := range []struct {
		name                   string
		subscription           string
		promptedSubscription   string
		wantError              string
		freshProject, noPrompt bool
		withoutSelector        bool
		wantPrompts            int
	}{
		{name: "prompted mismatch", promptedSubscription: "other",
			wantError: "same subscription", wantPrompts: 1},
		{name: "fresh prompted mismatch", freshProject: true, promptedSubscription: "other",
			wantError: "same subscription", wantPrompts: 1},
		{name: "configured mismatch", subscription: "other", wantError: "same subscription"},
		{name: "matching prompted choice", promptedSubscription: "SUB", wantPrompts: 1},
		{name: "matching configured choice", subscription: "sub"},
		{name: "headless selector defers", noPrompt: true},
		{name: "ordinary headless init defers", noPrompt: true, withoutSelector: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			source := []byte("print('hello')\n")
			require.NoError(t, os.WriteFile(filepath.Join(root, "main.py"), source, 0o600))
			manifest := []byte("name: test\nservices: {}\n")
			projects := &recordingProjectServer{projectPath: root}
			if tt.freshProject {
				projects.getProjectErr = initTestProjectError(t, codes.Unknown, initScopeNoProject, "PROJECT_NOT_FOUND")
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), manifest, 0o600))
			}
			values := map[string]string{}
			if tt.subscription != "" {
				values["AZURE_SUBSCRIPTION_ID"] = tt.subscription
			}
			before := maps.Clone(values)
			environments := &initACREnvironmentServer{
				testEnvironmentServiceServer: testEnvironmentServiceServer{
					environments: map[string]*azdext.Environment{"test": {Name: "test"}},
					values:       map[string]map[string]string{"test": values},
				},
			}
			prompts := &sourceInitACRPromptServer{initACRPromptServer: initACRPromptServer{
				subscription: &azdext.Subscription{
					Id: tt.promptedSubscription, TenantId: "resource-tenant", UserTenantId: "user-tenant",
				},
			}}
			account := &sourceInitACRAccountServer{}
			workflow := &recordingProjectWorkflowServer{}
			if tt.freshProject {
				workflow.err = errors.New("source init reached project scaffolding")
			}
			server := grpc.NewServer()
			azdext.RegisterProjectServiceServer(server, projects)
			registerInitBetaProject(server, projects)
			azdext.RegisterEnvironmentServiceServer(server, environments)
			azdext.RegisterPromptServiceServer(server, prompts)
			azdext.RegisterAccountServiceServer(server, account)
			azdext.RegisterWorkflowServiceServer(server, workflow)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(func() { server.Stop(); _ = listener.Close() })
			client, err := azdext.NewAzdClient(azdext.WithAddress(listener.Addr().String()))
			require.NoError(t, err)
			t.Cleanup(func() { client.Close() })
			flags := &initFlags{
				src: ".", env: "test", agentName: "test-agent",
				protocols: []string{"responses"}, noPrompt: tt.noPrompt,
				acrResourceIDSet: !tt.withoutSelector,
				projectsAddHelp:  testProjectsACRHelp(workflow),
			}
			if !tt.withoutSelector {
				flags.acrResourceID = testInitACRID
			}
			action := &InitFromCodeAction{azdClient: client, flags: flags}

			err = action.Run(t.Context())
			require.Equal(t, tt.wantPrompts, prompts.calls)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				require.Equal(t, before, values)
				require.Empty(t, environments.setKeys)
				require.Zero(t, prompts.locationCalls)
				require.Empty(t, workflow.requests)
				require.Empty(t, projects.added)
				require.NoFileExists(t, filepath.Join(root, ".agentignore"))
				require.NoDirExists(t, filepath.Join(root, ".azure"))
			} else {
				require.NoError(t, err)
				require.Len(t, projects.added, 1)
				require.Len(t, workflow.requests, 1)
				if tt.noPrompt {
					require.Nil(t, action.credential)
					require.Zero(t, prompts.locationCalls)
					require.Empty(t, values["AZURE_SUBSCRIPTION_ID"])
				} else {
					require.Equal(t, 1, prompts.locationCalls)
					require.NotNil(t, action.credential)
					require.True(t, strings.EqualFold("sub", values["AZURE_SUBSCRIPTION_ID"]))
					require.Equal(t, "user-tenant", values["AZURE_TENANT_ID"])
					require.Equal(t, "user-tenant", action.azureContext.Scope.TenantId)
					require.Equal(t, []string{values["AZURE_SUBSCRIPTION_ID"]}, account.subscriptions)
					require.Equal(t, "eastus2", values["AZURE_LOCATION"])
				}
				if !tt.withoutSelector {
					require.Equal(t, "docker", projects.added[0].Language)
					args := []string{"ai", "project", "add"}
					if tt.noPrompt {
						args = append(args, "--no-prompt")
					}
					args = append(args, "--output", "none", "--new-project", "--acr-resource-id", testInitACRID)
					require.Equal(t, expectedProjectWorkflowArgs(t, root, args...), workflowArgs(t, workflow, 0))
				}
			}
			after, readErr := os.ReadFile(filepath.Join(root, "main.py"))
			require.NoError(t, readErr)
			require.Equal(t, source, after)
			if !tt.freshProject {
				after, readErr = os.ReadFile(filepath.Join(root, "azure.yaml"))
				require.NoError(t, readErr)
				require.Equal(t, manifest, after)
			}
		})
	}
}

func TestInitFromCodePlannedACREnvironmentBeforeScaffolding(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "true")
	for _, tt := range []struct {
		targetDir, envName, agentName string
	}{
		{"", "my-source-dev", ""},
		{".", "my-source-dev", ""},
		{"target-folder", "target-folder-dev", ""},
		{"", "my-source-dev", "chat"},
		{".", "my-source-dev", "chat"},
		{"target-folder", "target-folder-dev", "chat"},
	} {
		t.Run(fmt.Sprintf("target=%s/agent=%s", tt.targetDir, tt.agentName), func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "My Source")
			require.NoError(t, os.Mkdir(root, 0o700))
			t.Chdir(root)
			source := []byte("print('hello')\n")
			require.NoError(t, os.WriteFile("main.py", source, 0o600))
			environments := &testEnvironmentServiceServer{}
			workflow := &recordingProjectWorkflowServer{}
			prompts := &sourceInitACRPromptServer{}
			client := newTestAzdClient(t, environments, workflow, prompts)
			action := &InitFromCodeAction{
				azdClient: client,
				flags: &initFlags{
					src: ".", protocols: []string{"responses"}, noPrompt: true,
					agentName:        tt.agentName,
					acrResourceIDSet: true,
					acrResourceID:    strings.Replace(testInitACRID, "/registry-rg/", "/rg-"+tt.envName+"/", 1),
					projectsAddHelp:  testProjectsACRHelp(workflow),
				},
				projectTargetDir: tt.targetDir,
				sourceValidated:  true,
			}

			require.ErrorContains(t, action.Run(t.Context()), "same resource-group name")
			require.Empty(t, workflow.requests)
			require.Empty(t, environments.setKeys)
			require.Zero(t, prompts.calls)
			require.Zero(t, prompts.locationCalls)
			entries, err := os.ReadDir(root)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			after, err := os.ReadFile("main.py")
			require.NoError(t, err)
			require.Equal(t, source, after)
		})
	}
}

func TestInitFromCodeAgentDerivedEnvironmentBeforeWrites(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "true")
	for _, tt := range []struct {
		name, agentName, promptedName, group, wantError string
		noPrompt, cancelName                            bool
		wantNameCalls                                   int
	}{
		{name: "headless final group", agentName: "chat", group: "rg-chat-dev",
			noPrompt: true, wantError: "resource group"},
		{name: "headless external directory group", agentName: "chat", group: "rg-demo-dev", noPrompt: true},
		{name: "interactive final group", promptedName: "chat", group: "rg-chat-dev",
			wantError: "resource group", wantNameCalls: 1},
		{name: "interactive external directory group", promptedName: "chat", group: "rg-demo-dev", wantNameCalls: 1},
		{name: "cancelled name", group: "registry-rg", cancelName: true,
			wantError: "cancelled", wantNameCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "demo")
			require.NoError(t, os.Mkdir(root, 0o700))
			t.Chdir(root)
			manifest := []byte("name: test\nservices:\n  foundry:\n    host: azure.ai.project\n")
			source := []byte("print('hello')\n")
			require.NoError(t, os.WriteFile("azure.yaml", manifest, 0o600))
			require.NoError(t, os.WriteFile("main.py", source, 0o600))
			environments := &reuseInitACREnvironmentServer{testEnvironmentServiceServer: testEnvironmentServiceServer{
				environments: map[string]*azdext.Environment{},
				values:       map[string]map[string]string{},
				configErr:    errors.New("unexpected binding read before environment creation"),
			}}
			projects := &recordingProjectServer{projectPath: root}
			workflow := &recordingProjectWorkflowServer{}
			workflow.runHook = func(call int) error {
				args := workflow.requests[call-1].GetWorkflow().GetSteps()[0].GetCommand().GetArgs()
				if len(args) == 3 && args[0] == "env" && args[1] == "new" {
					env := &azdext.Environment{Name: args[2]}
					environments.environments[env.Name] = env
					environments.current = env
					environments.values[env.Name] = map[string]string{}
					environments.configErr = nil
				}
				return nil
			}
			prompts := &sourceInitACRPromptServer{
				initACRPromptServer: initACRPromptServer{subscription: &azdext.Subscription{
					Id: "sub", UserTenantId: "user-tenant",
				}},
				agentName: tt.promptedName,
			}
			if tt.cancelName {
				prompts.nameError = status.Error(codes.Canceled, "agent name selection cancelled")
			}
			account := &sourceInitACRAccountServer{}
			registry := strings.Replace(testInitACRID, "/registry-rg/", "/"+tt.group+"/", 1)
			args := []string{"--src", ".", "--protocol", "responses", "--acr-resource-id", registry}
			if tt.agentName != "" {
				args = append(args, "--agent-name", tt.agentName)
			}
			err := executeReuseInitACR(
				t, environments, workflow, prompts, projects, account, tt.noPrompt, "", args...,
			)
			require.Equal(t, tt.wantNameCalls, prompts.nameCalls)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				require.Empty(t, workflow.requests)
				require.Empty(t, projects.added)
				require.Empty(t, projects.configValues)
				require.Empty(t, projects.configSections)
				require.Empty(t, environments.environments)
				require.Empty(t, environments.values)
				require.Empty(t, environments.setKeys)
				require.Zero(t, prompts.calls)
				require.Zero(t, prompts.locationCalls)
				require.Empty(t, account.subscriptions)
				require.NoFileExists(t, ".agentignore")
			} else {
				require.NoError(t, err)
				require.Len(t, workflow.requests, 2)
				require.Equal(t, []string{"env", "new", "chat-dev"}, workflowArgs(t, workflow, 0))
				require.Equal(t, "chat-dev", environments.current.GetName())
				require.Len(t, projects.added, 1)
				require.Equal(t, "docker", projects.added[0].GetLanguage())
			}
			after, err := os.ReadFile("azure.yaml")
			require.NoError(t, err)
			require.Equal(t, manifest, after)
			after, err = os.ReadFile("main.py")
			require.NoError(t, err)
			require.Equal(t, source, after)
			require.NoDirExists(t, ".azure")
		})
	}
}

func TestInitFromCodeMissingEnvironmentACRScopeBeforeWrites(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "true")
	for _, tt := range []struct {
		name, group, rootGroup, foundryGroup string
		layer, existing, fresh, noPrompt     bool
		wantError                            bool
	}{
		{name: "missing root environment", group: "rg-dev", wantError: true},
		{name: "missing layer environment", layer: true, group: "rg-dev-foundry", wantError: true},
		{name: "fresh root project", fresh: true, group: "rg-dev", wantError: true},
		{name: "headless missing root", noPrompt: true, group: "rg-dev", wantError: true},
		{name: "headless missing layer", noPrompt: true, layer: true, group: "rg-dev-foundry", wantError: true},
		{name: "configured root", existing: true, rootGroup: "registry-rg", group: "registry-rg", wantError: true},
		{name: "configured layer", existing: true, layer: true, rootGroup: "application-rg",
			foundryGroup: "registry-rg", group: "registry-rg", wantError: true},
		{name: "external root ignores current scope", group: "registry-rg"},
		{name: "external layer ignores current scope", layer: true, group: "registry-rg"},
		{name: "headless external defers", noPrompt: true, group: "registry-rg"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			source := []byte("print('hello')\n")
			require.NoError(t, os.WriteFile(filepath.Join(root, "main.py"), source, 0o600))
			content := []byte("name: test\nservices: {}\n")
			if tt.layer {
				content = append(content, []byte(
					"infra:\n  layers:\n    - name: foundry\n      provider: microsoft.foundry\n")...)
			}
			projects := &recordingProjectServer{projectPath: root}
			if tt.fresh {
				projects.getProjectErr = initTestProjectError(t, codes.Unknown, initScopeNoProject, "PROJECT_NOT_FOUND")
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), content, 0o600))
			}
			environments := &reuseInitACREnvironmentServer{testEnvironmentServiceServer: testEnvironmentServiceServer{
				environments: map[string]*azdext.Environment{"current": {Name: "current"}},
				current:      &azdext.Environment{Name: "current"},
				values: map[string]map[string]string{"current": {
					"AZURE_SUBSCRIPTION_ID": "other", "AZURE_RESOURCE_GROUP": "registry-rg",
					"AZURE_FOUNDRY_RESOURCE_GROUP": "registry-rg",
				}},
				config: map[string][]byte{"keep": []byte(`"unchanged"`)},
			}}
			if tt.existing {
				environments.environments["dev"] = &azdext.Environment{Name: "dev"}
				environments.values["dev"] = map[string]string{
					"AZURE_SUBSCRIPTION_ID":        "sub",
					"AZURE_RESOURCE_GROUP":         tt.rootGroup,
					"AZURE_FOUNDRY_RESOURCE_GROUP": tt.foundryGroup,
				}
			}
			beforeValues := make(map[string]map[string]string, len(environments.values))
			for name, values := range environments.values {
				beforeValues[name] = maps.Clone(values)
			}
			beforeCurrent := proto.Clone(environments.current)
			beforeConfig := maps.Clone(environments.config)
			beforeEnvironments := maps.Clone(environments.environments)
			prompts := &sourceInitACRPromptServer{initACRPromptServer: initACRPromptServer{
				subscription: &azdext.Subscription{
					Id: "sub", TenantId: "resource-tenant", UserTenantId: "user-tenant",
				},
			}}
			workflow := &recordingProjectWorkflowServer{}
			workflow.runHook = func(call int) error {
				args := workflow.requests[call-1].GetWorkflow().GetSteps()[0].GetCommand().GetArgs()
				if len(args) >= 2 && args[0] == "env" && args[1] == "new" {
					environment := &azdext.Environment{Name: "dev"}
					environments.environments["dev"] = environment
					environments.current = environment
					environments.values["dev"] = map[string]string{}
					return nil
				}
				if tt.wantError {
					return errors.New("registry is in the resource group that azd down deletes")
				}
				return nil
			}
			account := &sourceInitACRAccountServer{}
			registry := strings.Replace(testInitACRID, "/registry-rg/", "/"+tt.group+"/", 1)
			err := executeReuseInitACR(t, environments, workflow, prompts, projects, account, tt.noPrompt, "dev",
				"--src", ".", "--agent-name", "test-agent", "--protocol", "responses", "--acr-resource-id", registry)
			if tt.wantError {
				require.ErrorContains(t, err, "resource group")
				require.Zero(t, prompts.calls)
				require.Zero(t, prompts.locationCalls)
				require.Empty(t, workflow.requests)
				require.Empty(t, projects.added)
				require.Empty(t, projects.configValues)
				require.Empty(t, projects.configSections)
				require.Empty(t, environments.setKeys)
				require.Equal(t, beforeValues, environments.values)
				require.Equal(t, beforeConfig, environments.config)
				require.Equal(t, beforeEnvironments, environments.environments)
				require.True(t, proto.Equal(beforeCurrent, environments.current))
				require.Empty(t, account.subscriptions)
				require.NoFileExists(t, filepath.Join(root, ".agentignore"))
			} else {
				require.NoError(t, err)
				require.Len(t, projects.added, 1)
				require.Len(t, workflow.requests, 2)
				require.Equal(t, beforeValues["current"], environments.values["current"])
				if tt.noPrompt {
					require.Zero(t, prompts.calls)
					require.Zero(t, prompts.locationCalls)
					require.Empty(t, environments.values["dev"]["AZURE_SUBSCRIPTION_ID"])
				} else {
					require.Equal(t, 1, prompts.calls)
					require.Equal(t, 1, prompts.locationCalls)
					require.Equal(t, "sub", environments.values["dev"]["AZURE_SUBSCRIPTION_ID"])
					require.Equal(t, "user-tenant", environments.values["dev"]["AZURE_TENANT_ID"])
				}
			}
			after, readErr := os.ReadFile(filepath.Join(root, "main.py"))
			require.NoError(t, readErr)
			require.Equal(t, source, after)
			require.NoDirExists(t, filepath.Join(root, ".azure"))
			if tt.fresh {
				require.NoFileExists(t, filepath.Join(root, "azure.yaml"))
			} else {
				after, readErr = os.ReadFile(filepath.Join(root, "azure.yaml"))
				require.NoError(t, readErr)
				require.Equal(t, content, after)
			}
		})
	}
}

func TestInitFromCodeEffectiveACRSelection(t *testing.T) {
	for _, canonical := range []bool{false, true} {
		for _, tt := range []struct {
			name, wantError string
			args            []string
			noPrompt        bool
		}{
			{name: "code conflict", noPrompt: true, args: []string{"--deploy-mode", "code"},
				wantError: "--acr-resource-id cannot be combined with --deploy-mode code"},
			{name: "interactive code conflict", args: []string{"--deploy-mode", "code"},
				wantError: "--acr-resource-id cannot be combined with --deploy-mode code"},
			{name: "image conflict", noPrompt: true, args: []string{"--image", "registry.example.com/agent:v1"},
				wantError: "--acr-resource-id cannot be combined with --image"},
			{name: "empty image conflict", noPrompt: true, args: []string{"--image="},
				wantError: "--acr-resource-id cannot be combined with --image"},
			{name: "runtime conflict", noPrompt: true, args: []string{"--runtime", "python_3_13"},
				wantError: "--acr-resource-id cannot be combined with --runtime"},
			{name: "headless source forces container", noPrompt: true},
			{name: "explicit container", noPrompt: true, args: []string{"--deploy-mode", "container"}},
		} {
			t.Run(fmt.Sprintf("canonical=%t/%s", canonical, tt.name), func(t *testing.T) {
				t.Setenv(synthesis.ACRReuseEnvVar, "true")
				root := t.TempDir()
				t.Chdir(root)
				content := []byte("name: test\nservices:\n  foundry:\n    host: azure.ai.project\n")
				source := []byte("print('hello')\n")
				require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), content, 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(root, "main.py"), source, 0o600))
				values := map[string]string{
					"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": testInitACRID,
					"AZD_AGENT_SKIP_ACR":                   "true",
				}
				environments := &reuseInitACREnvironmentServer{testEnvironmentServiceServer: testEnvironmentServiceServer{
					environments: map[string]*azdext.Environment{"test": {Name: "test"}},
					current:      &azdext.Environment{Name: "test"},
					values:       map[string]map[string]string{"test": values},
					config:       map[string][]byte{},
				}}
				if canonical {
					binding, err := json.Marshal(synthesis.ACRBinding{
						Version: 1, Mode: "reuse-connect", RegistryResourceID: testInitACRID,
						ProjectResourceID: "/subscriptions/sub/resourceGroups/foundry-rg/providers/" +
							"Microsoft.CognitiveServices/accounts/account/projects/project",
						PrincipalID: "principal",
					})
					require.NoError(t, err)
					environments.config[synthesis.ACRBindingConfigKey] = binding
					delete(values, "AZURE_CONTAINER_REGISTRY_RESOURCE_ID")
				}
				before := maps.Clone(values)
				beforeConfig := maps.Clone(environments.config)
				projects := &recordingProjectServer{projectPath: root}
				workflow := &recordingProjectWorkflowServer{}
				prompts := &sourceInitACRPromptServer{}
				account := &sourceInitACRAccountServer{}
				args := append([]string{"--src", ".", "--agent-name", "test-agent", "--protocol", "responses"}, tt.args...)
				err := executeReuseInitACR(
					t, environments, workflow, prompts, projects, account, tt.noPrompt, "test", args...,
				)
				if tt.wantError != "" {
					selector := "AZURE_CONTAINER_REGISTRY_RESOURCE_ID"
					if canonical {
						selector = "saved ACR binding"
					}
					require.ErrorContains(t, err, strings.Replace(tt.wantError, "--acr-resource-id", selector, 1))
					localErr, ok := errors.AsType[*azdext.LocalError](err)
					require.True(t, ok)
					require.Equal(t, exterrors.CodeConflictingArguments, localErr.Code)
					require.Equal(t, before, values)
					require.Empty(t, environments.setKeys)
					require.Empty(t, workflow.requests)
					require.Empty(t, projects.added)
					require.Empty(t, projects.configValues)
					require.Empty(t, projects.configSections)
					require.NoFileExists(t, filepath.Join(root, ".agentignore"))
				} else {
					require.NoError(t, err)
					require.Len(t, projects.added, 1)
					require.Equal(t, "docker", projects.added[0].Language)
					require.Empty(t, projects.added[0].Image)
					require.Equal(t, "false", values["AZD_AGENT_SKIP_ACR"])
					require.Len(t, workflow.requests, 1)
					require.Contains(t, workflow.requests[0].Workflow.Steps[0].Command.Args, "--acr-resource-id")
					require.Contains(t, workflow.requests[0].Workflow.Steps[0].Command.Args, testInitACRID)
					require.FileExists(t, filepath.Join(root, ".agentignore"))
				}
				require.Zero(t, prompts.calls)
				require.Zero(t, prompts.locationCalls)
				require.Empty(t, account.subscriptions)
				require.Equal(t, beforeConfig, environments.config)
				require.NoDirExists(t, filepath.Join(root, ".azure"))
				after, err := os.ReadFile(filepath.Join(root, "azure.yaml"))
				require.NoError(t, err)
				require.Equal(t, content, after)
				after, err = os.ReadFile(filepath.Join(root, "main.py"))
				require.NoError(t, err)
				require.Equal(t, source, after)
			})
		}
	}
}

func TestCreateDefinitionFromLocalAgent_NativeA2A(t *testing.T) {
	for _, tt := range []struct {
		name      string
		protocols []string
	}{
		{"native only", []string{"a2a"}},
		{"coexisting", []string{"responses", "invocations", "a2a"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			source := []byte("# Existing agent implementation; init must not generate an A2A server.\n")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "app.py"), source, 0600))
			const envName = "agent-dev"
			envServer := &testEnvironmentServiceServer{values: map[string]map[string]string{envName: {}}}
			action := &InitFromCodeAction{
				azdClient:   newTestAzdClient(t, envServer, &testWorkflowServiceServer{}),
				environment: &azdext.Environment{Name: envName},
				flags: &initFlags{
					noPrompt: true, env: envName, agentName: "native-agent", src: dir,
					protocols: tt.protocols, deployMode: "code", runtime: "python_3_13",
					entryPoint: "app.py", depResolution: "remote",
				},
			}
			t.Setenv(featureflags.A2A.EnvVar, "true")
			protocols, err := selectHostedProtocols(t.Context(), action.azdClient, true, tt.protocols, io.Discard)
			require.NoError(t, err)
			definition, err := action.createDefinitionFromLocalAgent(t.Context(), protocols)
			require.NoError(t, err)
			require.Equal(t, tt.protocols, definition.AgentEndpoint.Protocols)
			require.Contains(t, definition.Protocols, agent_yaml.ProtocolVersionRecord{Protocol: "a2a", Version: "1.0.0"})
			properties, err := project.AgentDefinitionToServiceProperties(*definition, nil)
			require.NoError(t, err)
			endpoint := properties.Fields["agentEndpoint"].GetStructValue()
			require.NotNil(t, endpoint)
			endpointProtocols := endpoint.Fields["protocols"].GetListValue().Values
			require.Len(t, endpointProtocols, len(tt.protocols))
			for i, protocol := range tt.protocols {
				require.Equal(t, protocol, endpointProtocols[i].GetStringValue())
			}
			contents, err := os.ReadFile(filepath.Join(dir, "app.py"))
			require.NoError(t, err)
			require.Equal(t, source, contents)
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, entries, 1, "creating the definition must not generate an agent implementation")
		})
	}
}

func TestCreateDefinitionFromLocalAgent_PreBuiltImageIsDirect(t *testing.T) {
	t.Chdir(t.TempDir())

	const (
		envName = "agent-dev"
		image   = "registry.example.com/team/agent:v1"
	)
	envServer := &testEnvironmentServiceServer{
		values: map[string]map[string]string{envName: {}},
	}
	action := &InitFromCodeAction{
		azdClient:    newTestAzdClient(t, envServer, &testWorkflowServiceServer{}),
		environment:  &azdext.Environment{Name: envName},
		azureContext: nil,
		flags: &initFlags{
			noPrompt:           true,
			env:                envName,
			agentName:          "image-agent",
			image:              image,
			registryConnection: "private-registry",
		},
	}

	protocols, err := selectHostedProtocols(t.Context(), action.azdClient, true, nil, io.Discard)
	require.NoError(t, err)
	definition, err := action.createDefinitionFromLocalAgent(t.Context(), protocols)
	require.NoError(t, err)
	require.Equal(t, image, definition.Image)
	require.Equal(t, "private-registry", definition.RegistryConnectionID)
	require.Nil(t, definition.CodeConfiguration)
	require.Equal(t, agent_yaml.AgentKindHosted, definition.Kind)
	require.NotEmpty(t, definition.Protocols)
}

func TestCreateDefinitionFromLocalAgent_LoadsPersistedProjectBeforeAcrValidation(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.py"), []byte("print('hello')\n"), 0o600))

	const envName = "agent-dev"
	envServer := &testEnvironmentServiceServer{
		values: map[string]map[string]string{
			envName: {"AZURE_AI_PROJECT_ID": "invalid-project-id"},
		},
	}
	action := &InitFromCodeAction{
		azdClient:   newTestAzdClient(t, envServer, &testWorkflowServiceServer{}),
		environment: &azdext.Environment{Name: envName},
		azureContext: &azdext.AzureContext{Scope: &azdext.AzureScope{
			SubscriptionId: "subscription-id",
			Location:       "eastus2",
		}},
		flags: &initFlags{
			noPrompt:      true,
			env:           envName,
			agentName:     "test-agent",
			acrConnection: "registry-connection",
			deployMode:    "container",
		},
	}

	protocols, err := selectHostedProtocols(t.Context(), action.azdClient, true, nil, io.Discard)
	require.NoError(t, err)
	_, err = action.createDefinitionFromLocalAgent(t.Context(), protocols)

	require.ErrorContains(t, err, "invalid --project-id value")
	require.Equal(t, "invalid-project-id", action.flags.projectResourceId)
}

func TestFoundryDeploymentInfo(t *testing.T) {
	t.Parallel()

	t.Run("zero value", func(t *testing.T) {
		info := FoundryDeploymentInfo{}
		if info.Name != "" || info.ModelName != "" || info.SkuCapacity != 0 {
			t.Error("expected zero values for uninitialized struct")
		}
	})

	t.Run("populated values", func(t *testing.T) {
		info := FoundryDeploymentInfo{
			Name:        "my-deployment",
			ModelName:   "gpt-4o",
			ModelFormat: "OpenAI",
			Version:     "2024-05-13",
			SkuName:     "GlobalStandard",
			SkuCapacity: 10,
		}
		if info.Name != "my-deployment" {
			t.Errorf("Name = %q, want %q", info.Name, "my-deployment")
		}
		if info.ModelName != "gpt-4o" {
			t.Errorf("ModelName = %q, want %q", info.ModelName, "gpt-4o")
		}
		if info.SkuCapacity != 10 {
			t.Errorf("SkuCapacity = %d, want %d", info.SkuCapacity, 10)
		}
	})
}

func TestFoundryProjectInfo(t *testing.T) {
	t.Parallel()

	info := FoundryProjectInfo{
		SubscriptionId:    "sub-123",
		ResourceGroupName: "my-rg",
		AccountName:       "my-account",
		ProjectName:       "my-project",
		Location:          "eastus",
		ResourceId:        "/subscriptions/sub-123/resourceGroups/my-rg/providers/Microsoft.CognitiveServices/accounts/my-account/projects/my-project",
	}

	if info.SubscriptionId != "sub-123" {
		t.Errorf("SubscriptionId = %q, want %q", info.SubscriptionId, "sub-123")
	}
	if info.ResourceGroupName != "my-rg" {
		t.Errorf("ResourceGroupName = %q, want %q", info.ResourceGroupName, "my-rg")
	}
	if info.Location != "eastus" {
		t.Errorf("Location = %q, want %q", info.Location, "eastus")
	}
}

// stringSlicesEqual compares two string slices for equality.
func stringSlicesEqual(a, b []string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestNativeA2AInitProtocols(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		noPrompt bool
		flags    []string
		want     []agent_yaml.ProtocolVersionRecord
	}{
		{"explicit", false, []string{"a2a"}, []agent_yaml.ProtocolVersionRecord{{Protocol: "a2a", Version: "1.0.0"}}},
		{"noninteractive", true, []string{"a2a"}, []agent_yaml.ProtocolVersionRecord{{Protocol: "a2a", Version: "1.0.0"}}},
		{"default", true, nil, []agent_yaml.ProtocolVersionRecord{{Protocol: "responses", Version: "2.0.0"}}},
		{"coexisting", true, []string{"responses", "a2a", "a2a"}, []agent_yaml.ProtocolVersionRecord{
			{Protocol: "responses", Version: "2.0.0"}, {Protocol: "a2a", Version: "1.0.0"},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := promptProtocols(t.Context(), nil, tt.noPrompt, tt.flags, true)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestNativeA2AInitInteractive(t *testing.T) {
	t.Parallel()
	for _, nativeOnly := range []bool{true, false} {
		name := "native only"
		if !nativeOnly {
			name = "native and responses"
		}
		t.Run(name, func(t *testing.T) {
			client := &fakePromptClient{multiSelectFn: func(
				_ context.Context, request *azdext.MultiSelectRequest, _ ...grpc.CallOption,
			) (*azdext.MultiSelectResponse, error) {
				require.Equal(t, "Use arrow keys to move, space to toggle, enter to confirm", request.Options.HelpMessage)
				choices := request.Options.Choices
				require.Len(t, choices, 5)
				for i, expected := range []struct{ value, label string }{
					{"responses", "responses"}, {"invocations", "invocations"},
					{"invocations_ws", "invocations_ws"}, {"activity", "activity"},
					{"a2a", "a2a"},
				} {
					require.Equal(t, expected.value, choices[i].Value)
					require.Equal(t, expected.label, choices[i].Label)
					require.Equal(t, expected.value == "responses", choices[i].Selected)
					choices[i].Selected = expected.value == "a2a" || (!nativeOnly && expected.value == "responses")
				}
				return &azdext.MultiSelectResponse{Values: choices}, nil
			}}
			got, err := promptProtocols(t.Context(), client, false, nil, true)
			require.NoError(t, err)
			want := []agent_yaml.ProtocolVersionRecord{{Protocol: "a2a", Version: "1.0.0"}}
			if !nativeOnly {
				want = append([]agent_yaml.ProtocolVersionRecord{{Protocol: "responses", Version: "2.0.0"}}, want...)
			}
			require.Equal(t, want, got)
		})
	}
}

func TestComposeLocalAgentEndpoint(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		protocols []string
		existing  bool
	}{
		{"native only", []string{"a2a"}, false},
		{"coexisting", []string{"responses", "invocations", "invocations_ws", "a2a"}, false},
		{"preserve endpoint", []string{"responses", "a2a"}, true},
		{"preserve activity auth", []string{"activity", "responses", "a2a"}, true},
		{"activity defaults", []string{"activity", "a2a"}, false},
		{"no native", []string{"responses"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			protocols, err := validateExplicitProtocols(tt.protocols)
			require.NoError(t, err)
			definition := &agent_yaml.ContainerAgent{Protocols: protocols}
			selector := &agent_yaml.VersionSelector{
				VersionSelectionRules: []agent_yaml.VersionSelectionRule{
					{Type: "fixed_ratio", AgentVersion: "7", TrafficPercentage: new(int32(100))},
				},
			}
			auth := []agent_yaml.AuthorizationScheme{{
				Type: "AgentUserRbac", IsolationKeySource: &agent_yaml.IsolationKeySource{Kind: "user"},
			}}
			want := slices.Clone(tt.protocols)
			if tt.existing {
				definition.AgentEndpoint = &agent_yaml.AgentEndpoint{
					Protocols: []string{"invocations"}, AuthorizationSchemes: auth, VersionSelector: selector,
				}
				want = append([]string{"invocations"}, want...)
			}
			composeLocalAgentEndpoint(definition)
			if tt.name == "no native" {
				require.Nil(t, definition.AgentEndpoint)
				return
			}
			require.Equal(t, want, definition.AgentEndpoint.Protocols)
			if tt.existing {
				require.Equal(t, auth, definition.AgentEndpoint.AuthorizationSchemes)
				require.Same(t, selector, definition.AgentEndpoint.VersionSelector)
			} else if tt.name == "activity defaults" {
				require.Equal(t, "BotServiceRbac", definition.AgentEndpoint.AuthorizationSchemes[0].Type)
			} else {
				require.Empty(t, definition.AgentEndpoint.AuthorizationSchemes)
			}
			// Composition is idempotent and does not add Responses to native-only init.
			composeLocalAgentEndpoint(definition)
			require.Equal(t, want, definition.AgentEndpoint.Protocols)
			var writer bytes.Buffer
			printNativeA2AGuidance(&writer, definition)
			require.Contains(t, writer.String(),
				"A2A hosted agent (1.0) configured; init does not generate an A2A server.")
			for _, route := range []string{
				"POST /a2a", "POST /invocations/a2a", "GET /invocations/a2a/.well-known/agent-card.json", "GET /readiness",
			} {
				require.Contains(t, writer.String(), route)
			}
		})
	}
	var writer bytes.Buffer
	printNativeA2AGuidance(&writer, &agent_yaml.ContainerAgent{})
	require.Empty(t, writer.String())
}

func TestPromptProtocols_FlagValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		flagProtocols  []string
		wantProtocols  []agent_yaml.ProtocolVersionRecord
		wantErr        bool
		wantErrContain string
	}{
		{
			name:          "responses only",
			flagProtocols: []string{"responses"},
			wantProtocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "responses", Version: "2.0.0"},
			},
		},
		{
			name:          "invocations only",
			flagProtocols: []string{"invocations"},
			wantProtocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "invocations", Version: "2.0.0"},
			},
		},
		{
			name:          "invocations_ws only",
			flagProtocols: []string{"invocations_ws"},
			wantProtocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "invocations_ws", Version: "2.0.0"},
			},
		},
		{
			name:          "both protocols",
			flagProtocols: []string{"responses", "invocations"},
			wantProtocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "responses", Version: "2.0.0"},
				{Protocol: "invocations", Version: "2.0.0"},
			},
		},
		{
			name:           "unknown protocol",
			flagProtocols:  []string{"unknown_proto"},
			wantErr:        true,
			wantErrContain: "unknown protocol",
		},
		{
			name:          "duplicates are removed",
			flagProtocols: []string{"responses", "responses", "invocations"},
			wantProtocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "responses", Version: "2.0.0"},
				{Protocol: "invocations", Version: "2.0.0"},
			},
		},
		{
			name:          "activity only",
			flagProtocols: []string{"activity"},
			wantProtocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "activity", Version: "2.0.0"},
			},
		},
		{
			name:          "activity coexists with other protocols",
			flagProtocols: []string{"activity", "responses"},
			wantProtocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "activity", Version: "2.0.0"},
				{Protocol: "responses", Version: "2.0.0"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := promptProtocols(t.Context(), nil, false, tt.flagProtocols, true)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.wantErrContain != "" && !strings.Contains(err.Error(), tt.wantErrContain) {
					t.Errorf("error = %q, want containing %q", err.Error(), tt.wantErrContain)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(tt.wantProtocols) {
				t.Fatalf("got %d protocols, want %d", len(got), len(tt.wantProtocols))
			}
			for i := range got {
				if got[i].Protocol != tt.wantProtocols[i].Protocol {
					t.Errorf("protocol[%d] = %q, want %q", i, got[i].Protocol, tt.wantProtocols[i].Protocol)
				}
				if got[i].Version != tt.wantProtocols[i].Version {
					t.Errorf("version[%d] = %q, want %q", i, got[i].Version, tt.wantProtocols[i].Version)
				}
			}
		})
	}
}

func TestPromptProtocols_NoPromptDefault(t *testing.T) {
	t.Parallel()

	got, err := promptProtocols(t.Context(), nil, true, nil, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d protocols, want 1", len(got))
	}
	if got[0].Protocol != "responses" {
		t.Errorf("protocol = %q, want %q", got[0].Protocol, "responses")
	}
	if got[0].Version != "2.0.0" {
		t.Errorf("version = %q, want %q", got[0].Version, "2.0.0")
	}
}

func TestValidateExplicitProtocols(t *testing.T) {
	t.Parallel()

	got, err := validateExplicitProtocols([]string{"responses", "activity", "responses"})
	require.NoError(t, err)
	require.Equal(t, []agent_yaml.ProtocolVersionRecord{
		{Protocol: "responses", Version: "2.0.0"},
		{Protocol: "activity", Version: "2.0.0"},
	}, got)

	_, err = validateExplicitProtocols([]string{"unknown"})
	require.ErrorContains(t, err, `unknown protocol "unknown"`)
}

func TestKnownProtocolNames(t *testing.T) {
	t.Parallel()

	result := knownProtocolNames()
	if !strings.Contains(result, "responses") {
		t.Errorf("knownProtocolNames() = %q, want to contain 'responses'", result)
	}
	if !strings.Contains(result, "invocations") {
		t.Errorf("knownProtocolNames() = %q, want to contain 'invocations'", result)
	}
	if !strings.Contains(result, "invocations_ws") {
		t.Errorf("knownProtocolNames() = %q, want to contain 'invocations_ws'", result)
	}
	if !strings.Contains(result, "activity") {
		t.Errorf("knownProtocolNames() = %q, want to contain 'activity'", result)
	}
}

// fakePromptClient is a lightweight test double for azdext.PromptServiceClient.
type fakePromptClient struct {
	azdext.PromptServiceClient
	multiSelectFn func(
		ctx context.Context,
		in *azdext.MultiSelectRequest,
		opts ...grpc.CallOption,
	) (*azdext.MultiSelectResponse, error)
}

func (f *fakePromptClient) MultiSelect(
	ctx context.Context,
	in *azdext.MultiSelectRequest,
	opts ...grpc.CallOption,
) (*azdext.MultiSelectResponse, error) {
	return f.multiSelectFn(ctx, in, opts...)
}

func TestPromptProtocols_Interactive(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		multiSelectFn  func(context.Context, *azdext.MultiSelectRequest, ...grpc.CallOption) (*azdext.MultiSelectResponse, error)
		wantProtocols  []agent_yaml.ProtocolVersionRecord
		wantErr        bool
		wantErrContain string
	}{
		{
			name: "both protocols selected",
			multiSelectFn: func(_ context.Context, _ *azdext.MultiSelectRequest, _ ...grpc.CallOption) (*azdext.MultiSelectResponse, error) {
				return &azdext.MultiSelectResponse{
					Values: []*azdext.MultiSelectChoice{
						{Value: "responses", Label: "responses", Selected: true},
						{Value: "invocations", Label: "invocations", Selected: true},
						{Value: "invocations_ws", Label: "invocations_ws", Selected: false},
					},
				}, nil
			},
			wantProtocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "responses", Version: "2.0.0"},
				{Protocol: "invocations", Version: "2.0.0"},
			},
		},
		{
			name: "single protocol selected",
			multiSelectFn: func(_ context.Context, _ *azdext.MultiSelectRequest, _ ...grpc.CallOption) (*azdext.MultiSelectResponse, error) {
				return &azdext.MultiSelectResponse{
					Values: []*azdext.MultiSelectChoice{
						{Value: "responses", Label: "responses", Selected: true},
						{Value: "invocations", Label: "invocations", Selected: false},
						{Value: "invocations_ws", Label: "invocations_ws", Selected: false},
					},
				}, nil
			},
			wantProtocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "responses", Version: "2.0.0"},
			},
		},
		{
			name: "websocket protocol selected",
			multiSelectFn: func(
				_ context.Context,
				_ *azdext.MultiSelectRequest,
				_ ...grpc.CallOption,
			) (*azdext.MultiSelectResponse, error) {
				return &azdext.MultiSelectResponse{
					Values: []*azdext.MultiSelectChoice{
						{Value: "responses", Label: "responses", Selected: false},
						{Value: "invocations", Label: "invocations", Selected: false},
						{Value: "invocations_ws", Label: "invocations_ws", Selected: true},
					},
				}, nil
			},
			wantProtocols: []agent_yaml.ProtocolVersionRecord{
				{Protocol: "invocations_ws", Version: "2.0.0"},
			},
		},
		{
			name: "user cancellation",
			multiSelectFn: func(_ context.Context, _ *azdext.MultiSelectRequest, _ ...grpc.CallOption) (*azdext.MultiSelectResponse, error) {
				return nil, status.Error(codes.Canceled, "cancelled by user")
			},
			wantErr:        true,
			wantErrContain: "cancelled",
		},
		{
			name: "empty selection returns validation error",
			multiSelectFn: func(_ context.Context, _ *azdext.MultiSelectRequest, _ ...grpc.CallOption) (*azdext.MultiSelectResponse, error) {
				return &azdext.MultiSelectResponse{
					Values: []*azdext.MultiSelectChoice{
						{Value: "responses", Label: "responses", Selected: false},
						{Value: "invocations", Label: "invocations", Selected: false},
						{Value: "invocations_ws", Label: "invocations_ws", Selected: false},
					},
				}, nil
			},
			wantErr:        true,
			wantErrContain: "at least one protocol must be selected",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := &fakePromptClient{multiSelectFn: tt.multiSelectFn}
			got, err := promptProtocols(t.Context(), client, false, nil, true)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.wantErrContain != "" &&
					!strings.Contains(err.Error(), tt.wantErrContain) {
					t.Errorf("error = %q, want containing %q",
						err.Error(), tt.wantErrContain)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(tt.wantProtocols) {
				t.Fatalf("got %d protocols, want %d",
					len(got), len(tt.wantProtocols))
			}
			for i := range got {
				if got[i].Protocol != tt.wantProtocols[i].Protocol {
					t.Errorf("protocol[%d] = %q, want %q",
						i, got[i].Protocol, tt.wantProtocols[i].Protocol)
				}
				if got[i].Version != tt.wantProtocols[i].Version {
					t.Errorf("version[%d] = %q, want %q",
						i, got[i].Version, tt.wantProtocols[i].Version)
				}
			}
		})
	}
}

func TestPromptProtocols_ChoicesIncludeInvocationsWsWithoutChangingDefault(t *testing.T) {
	t.Parallel()

	client := &fakePromptClient{multiSelectFn: func(
		_ context.Context,
		in *azdext.MultiSelectRequest,
		_ ...grpc.CallOption,
	) (*azdext.MultiSelectResponse, error) {
		choices := in.Options.Choices
		require.GreaterOrEqual(t, len(choices), 3)
		require.Equal(t, "responses", choices[0].Value)
		require.True(t, choices[0].Selected)
		require.Equal(t, "invocations", choices[1].Value)
		require.False(t, choices[1].Selected)
		require.Equal(t, "invocations_ws", choices[2].Value)
		require.False(t, choices[2].Selected)

		return &azdext.MultiSelectResponse{Values: choices}, nil
	}}

	got, err := promptProtocols(t.Context(), client, false, nil, true)
	require.NoError(t, err)
	require.Equal(t, []agent_yaml.ProtocolVersionRecord{
		{Protocol: "responses", Version: "2.0.0"},
	}, got)
}

func TestPromptDeployMode_FlagOverride(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		noPrompt             bool
		showCodeDeploy       bool
		flag                 string
		userProvidedTemplate bool
		want                 string
		wantErr              bool
		wantErrContain       string
	}{
		{
			name:           "flag=container returns container",
			noPrompt:       true,
			showCodeDeploy: true,
			flag:           "container",
			want:           "container",
		},
		{
			name:           "flag=code returns code",
			noPrompt:       true,
			showCodeDeploy: true,
			flag:           "code",
			want:           "code",
		},
		{
			name:           "flag=code works even when showCodeDeploy=false",
			noPrompt:       true,
			showCodeDeploy: false,
			flag:           "code",
			want:           "code",
		},
		{
			name:           "invalid flag value returns error",
			noPrompt:       true,
			showCodeDeploy: true,
			flag:           "invalid",
			wantErr:        true,
			wantErrContain: "invalid --deploy-mode value",
		},
		{
			name:           "no flag + noPrompt defaults to code",
			noPrompt:       true,
			showCodeDeploy: true,
			flag:           "",
			want:           "code",
		},
		{
			name:           "no flag + showCodeDeploy=false defaults to container",
			noPrompt:       false,
			showCodeDeploy: false,
			flag:           "",
			want:           "container",
		},
		{
			name:                 "userProvidedTemplate + showCodeDeploy auto-selects code",
			noPrompt:             false,
			showCodeDeploy:       true,
			flag:                 "",
			userProvidedTemplate: true,
			want:                 "code",
		},
		{
			name:                 "showCodeDeploy=false returns container regardless of userProvidedTemplate",
			noPrompt:             false,
			showCodeDeploy:       false,
			flag:                 "",
			userProvidedTemplate: true,
			want:                 "container",
		},
		{
			name:                 "explicit flag overrides userProvidedTemplate",
			noPrompt:             false,
			showCodeDeploy:       true,
			flag:                 "container",
			userProvidedTemplate: true,
			want:                 "container",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := promptDeployMode(t.Context(), nil, tt.noPrompt, tt.showCodeDeploy, tt.flag, tt.userProvidedTemplate)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.wantErrContain != "" && !strings.Contains(err.Error(), tt.wantErrContain) {
					t.Errorf("error = %q, want containing %q", err.Error(), tt.wantErrContain)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("promptDeployMode() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPromptCodeConfig_FlagOverrides(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		files                []string // files to create in temp dir
		noPrompt             bool
		userProvidedTemplate bool
		opts                 codeDeployOptions
		wantRuntime          string
		wantEntry            string
		wantDepRes           string
	}{
		{
			name:        "all opts provided",
			noPrompt:    true,
			opts:        codeDeployOptions{runtime: "python_3_14", entryPoint: "bot.py", depResolution: "bundled"},
			wantRuntime: "python_3_14",
			wantEntry:   "bot.py",
			wantDepRes:  "bundled",
		},
		{
			name:        "noPrompt defaults for python project",
			files:       []string{"requirements.txt", "app.py"},
			noPrompt:    true,
			opts:        codeDeployOptions{},
			wantRuntime: "python_3_13",
			wantEntry:   "app.py",
			wantDepRes:  "remote_build",
		},
		{
			name:        "noPrompt defaults for dotnet project",
			files:       []string{"MyBot.csproj", "Program.cs"},
			noPrompt:    true,
			opts:        codeDeployOptions{},
			wantRuntime: "dotnet_10",
			wantEntry:   "MyBot.dll",
			wantDepRes:  "remote_build",
		},
		{
			name:        "opts override noPrompt defaults",
			files:       []string{"requirements.txt", "app.py"},
			noPrompt:    true,
			opts:        codeDeployOptions{runtime: "python_3_14", entryPoint: "serve.py", depResolution: "bundled"},
			wantRuntime: "python_3_14",
			wantEntry:   "serve.py",
			wantDepRes:  "bundled",
		},
		{
			name:        "partial opts — runtime from flag, rest from defaults",
			files:       []string{"app.py"},
			noPrompt:    true,
			opts:        codeDeployOptions{runtime: "python_3_14"},
			wantRuntime: "python_3_14",
			wantEntry:   "app.py",
			wantDepRes:  "remote_build",
		},
		{
			name:                 "userProvidedTemplate auto-detects python defaults",
			files:                []string{"requirements.txt", "app.py"},
			noPrompt:             false,
			userProvidedTemplate: true,
			opts:                 codeDeployOptions{},
			wantRuntime:          "python_3_13",
			wantEntry:            "app.py",
			wantDepRes:           "remote_build",
		},
		{
			name:                 "userProvidedTemplate auto-detects dotnet defaults",
			files:                []string{"MyAgent.csproj"},
			noPrompt:             false,
			userProvidedTemplate: true,
			opts:                 codeDeployOptions{},
			wantRuntime:          "dotnet_10",
			wantEntry:            "MyAgent.dll",
			wantDepRes:           "remote_build",
		},
		{
			name:                 "opts override userProvidedTemplate defaults",
			files:                []string{"requirements.txt", "app.py"},
			noPrompt:             false,
			userProvidedTemplate: true,
			opts:                 codeDeployOptions{runtime: "python_3_14", entryPoint: "bot.py", depResolution: "bundled"},
			wantRuntime:          "python_3_14",
			wantEntry:            "bot.py",
			wantDepRes:           "bundled",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for _, f := range tt.files {
				if err := os.WriteFile(filepath.Join(dir, f), []byte(""), 0600); err != nil {
					t.Fatal(err)
				}
			}

			got, err := promptCodeConfig(t.Context(), nil, dir, tt.noPrompt, tt.opts, tt.userProvidedTemplate)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.Runtime != tt.wantRuntime {
				t.Errorf("Runtime = %q, want %q", got.Runtime, tt.wantRuntime)
			}
			if got.EntryPoint != tt.wantEntry {
				t.Errorf("EntryPoint = %q, want %q", got.EntryPoint, tt.wantEntry)
			}
			if got.DependencyResolution == nil {
				t.Fatal("DependencyResolution is nil")
			}
			if *got.DependencyResolution != tt.wantDepRes {
				t.Errorf("DependencyResolution = %q, want %q", *got.DependencyResolution, tt.wantDepRes)
			}
		})
	}
}

func TestDetectDefaultEntryPoint(t *testing.T) {
	tests := []struct {
		name    string
		files   []string
		runtime string
		want    string
	}{
		{
			name:    "dotnet with csproj",
			files:   []string{"MyAgent.csproj", "Program.cs"},
			runtime: "dotnet_9",
			want:    "MyAgent.dll",
		},
		{
			name:    "dotnet_8 with csproj",
			files:   []string{"EchoAgent.csproj", "Program.cs", "NuGet.config"},
			runtime: "dotnet_8",
			want:    "EchoAgent.dll",
		},
		{
			name:    "dotnet_10 no csproj fallback",
			files:   []string{"Program.cs"},
			runtime: "dotnet_10",
			want:    "App.dll",
		},
		{
			name:    "python with app.py",
			files:   []string{"app.py", "requirements.txt"},
			runtime: "python_3_12",
			want:    "app.py",
		},
		{
			name:    "python without app.py",
			files:   []string{"requirements.txt"},
			runtime: "python_3_12",
			want:    "main.py",
		},
		{
			name:    "python with main.py",
			files:   []string{"main.py", "requirements.txt"},
			runtime: "python_3_11",
			want:    "main.py",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range tt.files {
				if err := os.WriteFile(filepath.Join(dir, f), []byte(""), 0600); err != nil {
					t.Fatal(err)
				}
			}
			got := detectDefaultEntryPoint(dir, tt.runtime)
			if got != tt.want {
				t.Errorf("detectDefaultEntryPoint() = %q, want %q", got, tt.want)
			}
		})
	}
}
