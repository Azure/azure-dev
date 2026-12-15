// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/inittelemetry"
	"azureaiagent/internal/pkg/azure"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	armcognitiveservices "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cognitiveservices/armcognitiveservices/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources/v4"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestValidateNewFoundryProjectName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		value string
		valid bool
	}{
		{name: "minimum length", value: "abc", valid: true},
		{name: "maximum length", value: strings.Repeat("a", 32), valid: true},
		{name: "uppercase is preserved", value: "My-Project", valid: true},
		{name: "too short", value: "ab"},
		{name: "too long", value: strings.Repeat("a", 33)},
		{name: "leading hyphen", value: "-my-project"},
		{name: "spaces", value: "my project"},
		{name: "underscore", value: "my_project"},
		{name: "dot", value: "my.project"},
		{name: "unicode", value: "my-projéct"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateNewFoundryProjectName(tt.value)
			if tt.valid {
				require.NoError(t, err)
				return
			}

			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			require.Equal(t, exterrors.CodeInvalidParameter, localErr.Code)
		})
	}
}

func TestEnsureNewFoundryProjectName_PromptsAndPersists(t *testing.T) {
	const envName = "agent-dev"
	const projectName = "my-foundry-project"

	envServer := &testEnvironmentServiceServer{
		environments: map[string]*azdext.Environment{
			envName: {Name: envName},
		},
		values: map[string]map[string]string{},
	}
	promptServer := &testPromptServiceServer{
		promptResponses: []string{projectName},
	}
	azdClient := newTestAzdClient(
		t,
		envServer,
		&testWorkflowServiceServer{},
		promptServer,
	)

	require.NoError(t, ensureNewFoundryProjectName(t.Context(), azdClient, envName))
	require.Equal(t, projectName, envServer.values[envName][foundryProjectNameEnvKey])
	require.Len(t, promptServer.promptRequests, 1)
	require.Equal(t, envName, promptServer.promptRequests[0].Options.DefaultValue)
	require.True(t, promptServer.promptRequests[0].Options.Required)
	require.Equal(
		t,
		"Enter a name for the new Foundry project",
		promptServer.promptRequests[0].Options.Message,
	)
}

func TestEnsureNewFoundryProjectName_InvalidEnvironmentNameHasNoDefault(t *testing.T) {
	const envName = "agent_dev"

	envServer := &testEnvironmentServiceServer{
		environments: map[string]*azdext.Environment{
			envName: {Name: envName},
		},
		values: map[string]map[string]string{},
	}
	promptServer := &testPromptServiceServer{
		promptResponses: []string{"my-foundry-project"},
	}
	azdClient := newTestAzdClient(
		t,
		envServer,
		&testWorkflowServiceServer{},
		promptServer,
	)

	require.NoError(t, ensureNewFoundryProjectName(t.Context(), azdClient, envName))
	require.Empty(t, promptServer.promptRequests[0].Options.DefaultValue)
	require.Equal(
		t,
		"my-foundry-project",
		envServer.values[envName][foundryProjectNameEnvKey],
	)
}

func TestEnsureNewFoundryProjectName_UsesConfiguredNameAsDefault(t *testing.T) {
	const envName = "agent-dev"
	const projectName = "configured-project"
	const newProjectName = "new-project"

	envServer := &testEnvironmentServiceServer{
		environments: map[string]*azdext.Environment{
			envName: {Name: envName},
		},
		values: map[string]map[string]string{
			envName: {foundryProjectNameEnvKey: projectName},
		},
	}
	promptServer := &testPromptServiceServer{
		promptResponses: []string{newProjectName},
	}
	azdClient := newTestAzdClient(
		t,
		envServer,
		&testWorkflowServiceServer{},
		promptServer,
	)

	require.NoError(t, ensureNewFoundryProjectName(t.Context(), azdClient, envName))
	require.Len(t, promptServer.promptRequests, 1)
	require.Equal(t, projectName, promptServer.promptRequests[0].Options.DefaultValue)
	require.Equal(t, newProjectName, envServer.values[envName][foundryProjectNameEnvKey])
}

func TestEnsureNewFoundryProjectName_InvalidResponseReprompts(t *testing.T) {
	const envName = "agent-dev"
	const projectName = "my-foundry-project"

	envServer := &testEnvironmentServiceServer{
		environments: map[string]*azdext.Environment{
			envName: {Name: envName},
		},
		values: map[string]map[string]string{},
	}
	promptServer := &testPromptServiceServer{
		promptResponses: []string{"invalid name", projectName},
	}
	azdClient := newTestAzdClient(
		t,
		envServer,
		&testWorkflowServiceServer{},
		promptServer,
	)

	require.NoError(t, ensureNewFoundryProjectName(t.Context(), azdClient, envName))
	require.Equal(t, projectName, envServer.values[envName][foundryProjectNameEnvKey])
	require.Len(t, promptServer.promptRequests, 2)
	require.Equal(
		t,
		"",
		promptServer.promptRequests[1].Options.DefaultValue,
	)
	require.Equal(
		t,
		"Enter a valid name for the new Foundry project",
		promptServer.promptRequests[1].Options.Message,
	)
}

func TestEnsureNewFoundryProjectName_PromptFailure(t *testing.T) {
	const envName = "agent-dev"

	envServer := &testEnvironmentServiceServer{
		environments: map[string]*azdext.Environment{
			envName: {Name: envName},
		},
		values: map[string]map[string]string{},
	}
	azdClient := newTestAzdClient(
		t,
		envServer,
		&testWorkflowServiceServer{},
		&testPromptServiceServer{},
	)

	err := ensureNewFoundryProjectName(t.Context(), azdClient, envName)
	require.Error(t, err)
	require.NotContains(t, envServer.values[envName], foundryProjectNameEnvKey)
}

func TestFoundryProjectInfo_Endpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		info *FoundryProjectInfo
		want string
	}{
		{name: "nil", info: nil, want: ""},
		{name: "missing account", info: &FoundryProjectInfo{ProjectName: "proj"}, want: ""},
		{name: "missing project", info: &FoundryProjectInfo{AccountName: "acct"}, want: ""},
		{
			name: "complete",
			info: &FoundryProjectInfo{AccountName: "acct", ProjectName: "proj"},
			want: "https://acct.services.ai.azure.com/api/projects/proj",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.info.Endpoint())
		})
	}
}

func TestVerifyFoundryProjectConnection(t *testing.T) {
	t.Parallel()

	project := FoundryProjectInfo{
		AccountName: "account", ProjectName: "project",
		ProjectEndpoint: "https://custom-dns.services.ai.azure.com/api/projects/project",
	}
	connections := []azure.Connection{
		{Name: "private-registry", ID: "/connections/private-registry", Type: azure.ConnectionTypeCustomKeys},
	}
	loader := func(
		_ context.Context,
		_ azcore.TokenCredential,
		projectEndpoint string,
	) ([]azure.Connection, error) {
		require.Equal(t, project.Endpoint(), projectEndpoint)
		return connections, nil
	}

	require.NoError(t, verifyFoundryProjectConnection(
		t.Context(), nil, project, "private-registry", loader,
	))
	require.NoError(t, verifyFoundryProjectConnection(
		t.Context(), nil, project, "/connections/private-registry", loader,
	))

	err := verifyFoundryProjectConnection(t.Context(), nil, project, "missing", loader)
	require.ErrorContains(t, err, "was not found")

	loadErr := errors.New("service unavailable")
	err = verifyFoundryProjectConnection(
		t.Context(), nil, project, "private-registry",
		func(context.Context, azcore.TokenCredential, string) ([]azure.Connection, error) {
			return nil, loadErr
		},
	)
	require.ErrorIs(t, err, loadErr)
}

func TestExtractProjectDetails(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		resourceId  string
		wantSub     string
		wantRG      string
		wantAccount string
		wantProject string
		wantErr     bool
	}{
		{
			name: "valid resource ID",
			resourceId: "/subscriptions/00000000-0000-0000-0000-000000000001/resourceGroups/my-rg/" +
				"providers/Microsoft.CognitiveServices/accounts/my-account/projects/my-project",
			wantSub:     "00000000-0000-0000-0000-000000000001",
			wantRG:      "my-rg",
			wantAccount: "my-account",
			wantProject: "my-project",
		},
		{
			name: "resource ID with special characters in names",
			resourceId: "/subscriptions/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee/resourceGroups/rg-with-dashes/" +
				"providers/Microsoft.CognitiveServices/accounts/account_underscore/projects/proj.dots",
			wantSub:     "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
			wantRG:      "rg-with-dashes",
			wantAccount: "account_underscore",
			wantProject: "proj.dots",
		},
		{
			name:       "empty string",
			resourceId: "",
			wantErr:    true,
		},
		{
			name:       "malformed - missing projects segment",
			resourceId: "/subscriptions/sub1/resourceGroups/rg1/providers/Microsoft.CognitiveServices/accounts/acct1",
			wantErr:    true,
		},
		{
			name:       "malformed - wrong provider",
			resourceId: "/subscriptions/sub1/resourceGroups/rg1/providers/Microsoft.Storage/accounts/acct1/projects/proj1",
			wantErr:    true,
		},
		{
			name:       "malformed - extra trailing segment",
			resourceId: "/subscriptions/sub1/resourceGroups/rg1/providers/Microsoft.CognitiveServices/accounts/acct1/projects/proj1/extra",
			wantErr:    true,
		},
		{
			name:       "malformed - random string",
			resourceId: "not-a-resource-id",
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result, err := extractProjectDetails(tt.resourceId)

			if tt.wantErr {
				require.Error(t, err)
				require.Nil(t, result)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, tt.wantSub, result.SubscriptionId)
			require.Equal(t, tt.wantRG, result.ResourceGroupName)
			require.Equal(t, tt.wantAccount, result.AccountName)
			require.Equal(t, tt.wantProject, result.ProjectName)
			require.Equal(t, tt.resourceId, result.ResourceId)
		})
	}
}

func TestFoundryProjectInfoResourceIdConstruction(t *testing.T) {
	t.Parallel()

	// Verify round-trip: parse a resource ID then reconstruct it
	originalId := "/subscriptions/aaaa/resourceGroups/rg-test/providers/Microsoft.CognitiveServices/accounts/acct-1/projects/proj-1"

	info, err := extractProjectDetails(originalId)
	require.NoError(t, err)

	reconstructed := "/subscriptions/" + info.SubscriptionId +
		"/resourceGroups/" + info.ResourceGroupName +
		"/providers/Microsoft.CognitiveServices/accounts/" + info.AccountName +
		"/projects/" + info.ProjectName

	require.Equal(t, originalId, reconstructed)
}

func TestCreateNewEnvironment_ReturnsExistingNamedEnvironment(t *testing.T) {
	t.Parallel()

	envServer := &testEnvironmentServiceServer{
		environments: map[string]*azdext.Environment{
			"agent-dev": {Name: "agent-dev"},
		},
	}
	workflowServer := &testWorkflowServiceServer{}
	azdClient := newTestAzdClient(t, envServer, workflowServer)

	env, err := createNewEnvironment(t.Context(), azdClient, "agent-dev")

	require.NoError(t, err)
	require.Equal(t, "agent-dev", env.Name)
	require.Equal(t, 0, workflowServer.runCalls)
}

func TestCreateNewEnvironment_ReusesExistingEnvironmentAfterAlreadyExistsError(t *testing.T) {
	t.Parallel()

	const envName = "agent-dev"

	envServer := &testEnvironmentServiceServer{
		environments: make(map[string]*azdext.Environment),
	}
	workflowServer := &testWorkflowServiceServer{
		runErr: status.Error(
			codes.AlreadyExists,
			"environment already exists",
		),
		runHook: func() {
			envServer.environments[envName] = &azdext.Environment{Name: envName}
		},
	}
	azdClient := newTestAzdClient(t, envServer, workflowServer)

	env, err := createNewEnvironment(t.Context(), azdClient, envName)

	require.NoError(t, err)
	require.Equal(t, envName, env.Name)
	require.Equal(t, 1, workflowServer.runCalls)
}

type testEnvironmentServiceServer struct {
	azdext.UnimplementedEnvironmentServiceServer
	environments    map[string]*azdext.Environment
	current         *azdext.Environment
	values          map[string]map[string]string // envName -> key -> value
	setKeys         []string
	getCurrentCalls int
	getValuesCalls  int
	config          map[string][]byte
	configErr       error
}

func (s *testEnvironmentServiceServer) GetConfig(
	_ context.Context, req *azdext.GetConfigRequest,
) (*azdext.GetConfigResponse, error) {
	if s.configErr != nil {
		return nil, s.configErr
	}
	value, found := s.config[req.GetPath()]
	return &azdext.GetConfigResponse{Value: value, Found: found}, nil
}

func (s *testEnvironmentServiceServer) List(
	context.Context, *azdext.EmptyRequest,
) (*azdext.EnvironmentListResponse, error) {
	result := &azdext.EnvironmentListResponse{}
	for name := range s.environments {
		result.Environments = append(result.Environments, &azdext.EnvironmentDescription{
			Name: name, Default: name == s.current.GetName(),
		})
	}
	return result, nil
}

func (s *testEnvironmentServiceServer) GetCurrent(context.Context, *azdext.EmptyRequest) (*azdext.EnvironmentResponse, error) {
	s.getCurrentCalls++
	if s.current == nil {
		return nil, status.Error(codes.NotFound, "current environment not found")
	}

	return &azdext.EnvironmentResponse{Environment: s.current}, nil
}

func (s *testEnvironmentServiceServer) Get(
	_ context.Context, req *azdext.GetEnvironmentRequest,
) (*azdext.EnvironmentResponse, error) {
	env, ok := s.environments[req.Name]
	if !ok {
		return nil, status.Error(codes.NotFound, "environment not found")
	}

	return &azdext.EnvironmentResponse{Environment: env}, nil
}

func (s *testEnvironmentServiceServer) SetValue(
	_ context.Context, req *azdext.SetEnvRequest,
) (*azdext.EmptyResponse, error) {
	if s.values == nil {
		s.values = make(map[string]map[string]string)
	}
	if s.values[req.EnvName] == nil {
		s.values[req.EnvName] = make(map[string]string)
	}
	s.values[req.EnvName][req.Key] = req.Value
	s.setKeys = append(s.setKeys, req.Key)
	return &azdext.EmptyResponse{}, nil
}

func (s *testEnvironmentServiceServer) GetValue(
	_ context.Context, req *azdext.GetEnvRequest,
) (*azdext.KeyValueResponse, error) {
	if s.values != nil {
		if envVals, ok := s.values[req.EnvName]; ok {
			if val, ok := envVals[req.Key]; ok {
				return &azdext.KeyValueResponse{Value: val}, nil
			}
		}
	}
	return &azdext.KeyValueResponse{}, nil
}

func (s *testEnvironmentServiceServer) GetValues(
	_ context.Context, req *azdext.GetEnvironmentRequest,
) (*azdext.KeyValueListResponse, error) {
	s.getValuesCalls++
	values := s.values[req.Name]
	keyValues := make([]*azdext.KeyValue, 0, len(values))
	for key, value := range values {
		keyValues = append(keyValues, &azdext.KeyValue{Key: key, Value: value})
	}

	return &azdext.KeyValueListResponse{KeyValues: keyValues}, nil
}

type testWorkflowServiceServer struct {
	azdext.UnimplementedWorkflowServiceServer
	runCalls int
	runErr   error
	runHook  func()
	request  *azdext.RunWorkflowRequest
}

func (s *testWorkflowServiceServer) Run(
	_ context.Context,
	request *azdext.RunWorkflowRequest,
) (*azdext.EmptyResponse, error) {
	s.runCalls++
	s.request = request
	if s.runHook != nil {
		s.runHook()
	}
	if s.runErr != nil {
		return nil, s.runErr
	}

	return &azdext.EmptyResponse{}, nil
}

func newTestAzdClient(
	t *testing.T,
	envServer azdext.EnvironmentServiceServer,
	workflowServer azdext.WorkflowServiceServer,
	promptServers ...azdext.PromptServiceServer,
) *azdext.AzdClient {
	t.Helper()

	address := newTestAzdServer(t, envServer, workflowServer, promptServers...)
	azdClient, err := azdext.NewAzdClient(azdext.WithAddress(address))
	require.NoError(t, err)

	t.Cleanup(func() {
		azdClient.Close()
	})

	return azdClient
}

func newTestAzdServer(
	t *testing.T,
	envServer azdext.EnvironmentServiceServer,
	workflowServer azdext.WorkflowServiceServer,
	promptServers ...azdext.PromptServiceServer,
) string {
	t.Helper()

	grpcServer := grpc.NewServer()
	azdext.RegisterEnvironmentServiceServer(grpcServer, envServer)
	if workflowServer == nil {
		workflowServer = &testWorkflowServiceServer{}
	}
	azdext.RegisterWorkflowServiceServer(grpcServer, workflowServer)
	if len(promptServers) > 0 {
		azdext.RegisterPromptServiceServer(grpcServer, promptServers[0])
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	serveErr := make(chan error, 1)
	go func() {
		if err := grpcServer.Serve(listener); err != nil {
			serveErr <- err
		}
	}()

	t.Cleanup(func() {
		grpcServer.Stop()
		_ = listener.Close()
		select {
		case err := <-serveErr:
			require.ErrorIs(t, err, grpc.ErrServerStopped)
		default:
		}
	})

	return listener.Addr().String()
}

func TestFoundryProjectInfoFromResource(t *testing.T) {
	t.Parallel()

	resourceId := "/subscriptions/sub-id/resourceGroups/my-rg/providers/Microsoft.CognitiveServices/accounts/my-account/projects/my-project"

	tests := []struct {
		name     string
		resource *armresources.GenericResourceExpanded
		want     *FoundryProjectInfo
	}{
		{
			name: "maps filtered subscription resource",
			resource: &armresources.GenericResourceExpanded{
				ID:       new(resourceId),
				Location: new("eastus"),
			},
			want: &FoundryProjectInfo{
				SubscriptionId:    "sub-id",
				ResourceGroupName: "my-rg",
				AccountName:       "my-account",
				ProjectName:       "my-project",
				Location:          "eastus",
				ResourceId:        resourceId,
			},
		},
		{
			name:     "skips resource without id",
			resource: &armresources.GenericResourceExpanded{},
		},
		{
			name: "skips malformed project resource id",
			resource: &armresources.GenericResourceExpanded{
				ID: new("/subscriptions/sub-id/resourceGroups/my-rg/providers/Microsoft.CognitiveServices/accounts/my-account"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, ok := foundryProjectInfoFromResource(tt.resource)
			if tt.want == nil {
				require.False(t, ok)
				require.Nil(t, got)
				return
			}

			require.True(t, ok)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestAgentModelFilter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		locations         []string
		excludeModelNames []string
		wantLocations     []string
		wantExclude       []string
	}{
		{
			name:              "AllPopulated",
			locations:         []string{"eastus2"},
			excludeModelNames: []string{"gpt-4.1-mini"},
			wantLocations:     []string{"eastus2"},
			wantExclude:       []string{"gpt-4.1-mini"},
		},
		{
			name:              "BothNil",
			locations:         nil,
			excludeModelNames: nil,
			wantLocations:     nil,
			wantExclude:       nil,
		},
		{
			name:              "EmptySlices",
			locations:         []string{},
			excludeModelNames: []string{},
			wantLocations:     nil,
			wantExclude:       nil,
		},
		{
			name:              "OnlyLocations",
			locations:         []string{"westus", "eastus"},
			excludeModelNames: nil,
			wantLocations:     []string{"westus", "eastus"},
			wantExclude:       nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			filter := agentModelFilter(tt.locations, tt.excludeModelNames)

			require.Equal(t, []string{agentsV2ModelCapability}, filter.Capabilities)
			require.Equal(t, tt.wantLocations, filter.Locations)
			require.Equal(t, tt.wantExclude, filter.ExcludeModelNames)
		})
	}
}

type recordingPromptAiModelServer struct {
	azdext.UnimplementedPromptServiceServer
	requests []*azdext.PromptAiModelRequest
}

func (s *recordingPromptAiModelServer) PromptAiModel(
	_ context.Context,
	req *azdext.PromptAiModelRequest,
) (*azdext.PromptAiModelResponse, error) {
	s.requests = append(s.requests, req)
	return &azdext.PromptAiModelResponse{
		Model: &azdext.AiModel{Name: "selected-model"},
	}, nil
}

func TestSelectNewModel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		modelFlag   string
		wantDefault string
	}{
		{
			name:        "uses default agent model",
			wantDefault: defaultAgentModel,
		},
		{
			name:        "explicit model wins",
			modelFlag:   "gpt-5",
			wantDefault: "gpt-5",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			promptServer := &recordingPromptAiModelServer{}
			azdClient := newTestAzdClient(
				t,
				&testEnvironmentServiceServer{},
				&testWorkflowServiceServer{},
				promptServer,
			)
			azureContext := &azdext.AzureContext{
				Scope: &azdext.AzureScope{Location: "eastus"},
			}

			model, err := selectNewModel(
				t.Context(),
				azdClient,
				azureContext,
				tt.modelFlag,
			)

			require.NoError(t, err)
			require.Equal(t, "selected-model", model.Name)
			require.Len(t, promptServer.requests, 1)

			req := promptServer.requests[0]
			require.Equal(t, tt.wantDefault, req.DefaultValue)
			require.NotNil(t, req.Filter)
			require.Equal(t, []string{"eastus"}, req.Filter.Locations)
			require.Equal(
				t,
				[]string{agentsV2ModelCapability},
				req.Filter.Capabilities,
			)
		})
	}
}

func TestLocationAllowed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		location         string
		allowedLocations []string
		want             bool
	}{
		{
			name:             "EmptyAllowedMeansAllowAll",
			location:         "anyregion",
			allowedLocations: nil,
			want:             true,
		},
		{
			name:             "EmptySliceAllowsAll",
			location:         "anyregion",
			allowedLocations: []string{},
			want:             true,
		},
		{
			name:             "ExactMatch",
			location:         "eastus",
			allowedLocations: []string{"eastus", "westus"},
			want:             true,
		},
		{
			name:             "CaseInsensitiveMatch",
			location:         "EastUS",
			allowedLocations: []string{"eastus", "westus"},
			want:             true,
		},
		{
			name:             "WhitespaceHandled",
			location:         "  eastus  ",
			allowedLocations: []string{"eastus"},
			want:             true,
		},
		{
			name:             "NotInList",
			location:         "northeurope",
			allowedLocations: []string{"eastus", "westus"},
			want:             false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, locationAllowed(tt.location, tt.allowedLocations))
		})
	}
}

func TestNormalizeLocationName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  string
	}{
		{"EastUS", "eastus"},
		{"  westus  ", "westus"},
		{"NORTHEUROPE", "northeurope"},
		{"eastus2", "eastus2"},
		{"", ""},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, normalizeLocationName(tt.input))
		})
	}
}

func TestUpdateFoundryProjectInfo(t *testing.T) {
	t.Parallel()

	project := &FoundryProjectInfo{
		SubscriptionId:    "sub-id",
		ResourceGroupName: "my-rg",
		AccountName:       "my-account",
		ProjectName:       "my-project",
		ResourceId:        "/subscriptions/sub-id/resourceGroups/my-rg/providers/Microsoft.CognitiveServices/accounts/my-account/projects/my-project",
	}

	updateFoundryProjectInfo(project, &armcognitiveservices.Project{
		ID:       new("/subscriptions/sub-id/resourceGroups/my-rg/providers/Microsoft.CognitiveServices/accounts/my-account/projects/my-project"),
		Name:     new("my-account/updated-project"),
		Location: new("westus"),
	})

	require.Equal(t, "updated-project", project.ProjectName)
	require.Equal(t, "westus", project.Location)
	require.Equal(
		t,
		"/subscriptions/sub-id/resourceGroups/my-rg/providers/Microsoft.CognitiveServices/accounts/my-account/projects/my-project",
		project.ResourceId,
	)
}

func TestGetFoundryProject_SubscriptionMismatch(t *testing.T) {
	t.Parallel()

	_, err := getFoundryProject(
		t.Context(),
		nil,
		"selected-subscription",
		"/subscriptions/other-subscription/resourceGroups/my-rg/providers/Microsoft.CognitiveServices/accounts/my-account/projects/my-project",
	)

	require.Error(t, err)
	require.Contains(t, err.Error(), "does not match the selected subscription")
}

func TestNormalizeLoginServer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  string
	}{
		{"myregistry.azurecr.io", "myregistry.azurecr.io"},
		{"https://myregistry.azurecr.io", "myregistry.azurecr.io"},
		{"http://myregistry.azurecr.io", "myregistry.azurecr.io"},
		{"https://myregistry.azurecr.io/", "myregistry.azurecr.io"},
		{"HTTPS://MYREGISTRY.AZURECR.IO/", "myregistry.azurecr.io"},
		{"https://crdyt765he4tmsy.azurecr.io", "crdyt765he4tmsy.azurecr.io"},
		{"", ""},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, normalizeLoginServer(tt.input))
		})
	}
}

func TestSetEnvValue_PersistsKeyValue(t *testing.T) {
	t.Parallel()

	envServer := &testEnvironmentServiceServer{
		environments: map[string]*azdext.Environment{
			"test-env": {Name: "test-env"},
		},
	}
	workflowServer := &testWorkflowServiceServer{}
	azdClient := newTestAzdClient(t, envServer, workflowServer)

	const envName = "test-env"

	// Set a value
	err := setEnvValue(
		t.Context(), azdClient, envName, "USE_EXISTING_AI_PROJECT", "true",
	)
	require.NoError(t, err)

	// Verify it was stored
	require.Equal(t, "true", envServer.values[envName]["USE_EXISTING_AI_PROJECT"])

	// Overwrite with "false" (simulating re-init choosing "create new")
	err = setEnvValue(
		t.Context(), azdClient, envName, "USE_EXISTING_AI_PROJECT", "false",
	)
	require.NoError(t, err)

	// Verify the value was updated
	require.Equal(t, "false", envServer.values[envName]["USE_EXISTING_AI_PROJECT"])
}

func TestMissingInitAzureContextValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		azureContext *azdext.AzureContext
		want         []string
	}{
		{
			name: "nil context",
			want: []string{"AZURE_SUBSCRIPTION_ID", "AZURE_LOCATION"},
		},
		{
			name:         "nil scope",
			azureContext: &azdext.AzureContext{},
			want:         []string{"AZURE_SUBSCRIPTION_ID", "AZURE_LOCATION"},
		},
		{
			name: "missing both",
			azureContext: &azdext.AzureContext{
				Scope: &azdext.AzureScope{},
			},
			want: []string{"AZURE_SUBSCRIPTION_ID", "AZURE_LOCATION"},
		},
		{
			name: "missing subscription",
			azureContext: &azdext.AzureContext{
				Scope: &azdext.AzureScope{Location: "eastus"},
			},
			want: []string{"AZURE_SUBSCRIPTION_ID"},
		},
		{
			name: "missing location",
			azureContext: &azdext.AzureContext{
				Scope: &azdext.AzureScope{SubscriptionId: "sub-id"},
			},
			want: []string{"AZURE_LOCATION"},
		},
		{
			name: "complete",
			azureContext: &azdext.AzureContext{
				Scope: &azdext.AzureScope{SubscriptionId: "sub-id", Location: "eastus"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.want, missingInitAzureContextValues(tt.azureContext))
		})
	}
}

func TestShouldDeferInitAzureContext(t *testing.T) {
	t.Parallel()

	require.False(t, shouldDeferInitAzureContext(false, &azdext.AzureContext{}))
	require.True(t, shouldDeferInitAzureContext(true, &azdext.AzureContext{}))
	require.False(t, shouldDeferInitAzureContext(true, &azdext.AzureContext{
		Scope: &azdext.AzureScope{SubscriptionId: "sub-id", Location: "eastus"},
	}))
}

func TestConfigureDeferredInitAzureContext_PersistsProjectSignalOnly(t *testing.T) {
	const envName = "test-env"

	envServer := &testEnvironmentServiceServer{
		values: map[string]map[string]string{envName: {}},
	}
	azdClient := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})
	azureContext := &azdext.AzureContext{
		Scope: &azdext.AzureScope{SubscriptionId: "sub-id"},
	}

	output, err := captureStdout(t, func() error {
		return configureDeferredInitAzureContext(
			t.Context(), azdClient, envName, azureContext, true, false,
		)
	})

	require.NoError(t, err)
	require.Equal(t, "false", envServer.values[envName]["USE_EXISTING_AI_PROJECT"])
	require.Equal(t, pendingReasonProject, envServer.values[envName][pendingProvisionEnvVar])
	require.Contains(t, output, "Missing Azure environment values: AZURE_LOCATION")
	require.Contains(t, output, "azd env set AZURE_LOCATION <region>")
	require.NotContains(t, output, "azd env set AZURE_SUBSCRIPTION_ID")
	require.Contains(t, output, "Model resource configuration was deferred")
	require.Contains(t, output, "azure.ai.project service in azure.yaml")
	require.Contains(t, output, "deployments:")
	require.Contains(t, output, "format: OpenAI")
}

func TestTracingDisclaimer(t *testing.T) {
	t.Parallel()

	got := tracingDisclaimer()

	// String-contains assertions are safe against any surrounding ANSI color or
	// OSC-8 hyperlink escape sequences, since the phrases/URL appear contiguously.
	require.Contains(t, got, "When using Hosted Agents apply appropriate safeguards")
	require.Contains(t, got, "You are responsible for managing all data that may flow outside")
	require.Contains(t, got, "your organization's compliance and geographic boundaries")
	require.Contains(t, got, "Use third-party systems at your own risk")
	require.Contains(t, got, "When AppInsights is enabled, this project logs traces")
	require.Contains(t, got, "Certain project members may be able to view user data")
	require.Contains(t, got, tracingOverviewURL)
	require.Contains(t, got, disableTracingURL)
	require.Equal(t, "https://aka.ms/tracing-overview", tracingOverviewURL)
	require.Equal(t, "https://aka.ms/disable-tracing", disableTracingURL)
}

// TestConfigureFoundryProjectEnv_BicepLessShortCircuits verifies that for a
// code-deploy agent (skipACR=true), bicepless=true seeds identity env vars and
// returns before any Foundry data-plane call. The nil credential turns a
// regression that re-enables connection discovery into a nil-pointer panic.
//
// Note: when skipACR is false (a hosted container agent), bicepless deliberately
// does NOT short-circuit — it configures ACR so the agent has a registry to push
// to even on an existing (brownfield) project. That path issues a Foundry
// connections call and is covered by manual/integration testing rather than here,
// since it needs a real Foundry projects client.
func TestConfigureFoundryProjectEnv_BicepLessShortCircuits(t *testing.T) {
	t.Parallel()

	const envName = "test-env"
	envServer := &testEnvironmentServiceServer{
		environments: map[string]*azdext.Environment{envName: {Name: envName}},
	}
	azdClient := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})

	project := FoundryProjectInfo{
		SubscriptionId:    "00000000-0000-0000-0000-000000000000",
		ResourceGroupName: "rg-test",
		AccountName:       "acct-test",
		ProjectName:       "proj-test",
		Location:          "eastus2",
	}

	err := configureFoundryProjectEnv(
		t.Context(), azdClient, nil, envName,
		project, project.SubscriptionId,
		"",
		true, // skipACR (code deploy)
		true, // bicepless
	)
	require.NoError(t, err)

	written := envServer.values[envName]

	for _, key := range []string{
		"AZURE_AI_PROJECT_ID",
		"AZURE_RESOURCE_GROUP",
		"AZURE_AI_ACCOUNT_NAME",
		"AZURE_AI_PROJECT_NAME",
		"FOUNDRY_PROJECT_ENDPOINT",
		"AZURE_OPENAI_ENDPOINT",
	} {
		require.NotEmpty(t, written[key], "expected basic project env var %q to be set", key)
	}

	for _, key := range []string{
		"AZURE_CONTAINER_REGISTRY_ENDPOINT",
		"AZURE_CONTAINER_REGISTRY_RESOURCE_ID",
		"AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
		"APPLICATIONINSIGHTS_CONNECTION_STRING",
		"APPLICATIONINSIGHTS_RESOURCE_ID",
		"APPLICATIONINSIGHTS_CONNECTION_NAME",
	} {
		require.Empty(t, written[key], "must not write %q when bicepless+skipACR", key)
	}
}

func TestConfigureAcrConnection_ValidatesDiscoveredConnections(t *testing.T) {
	const (
		envName    = "test-env"
		resourceId = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/valid"
	)

	tests := []struct {
		name        string
		connections []azure.Connection
		registries  map[string]string
		loadErr     error
		prompts     []string
		initial     map[string]string
		selector    string
		noPrompt    bool
		wantErr     string
		wantValues  map[string]string
	}{
		{
			name: "valid sole connection is selected with resource id",
			connections: []azure.Connection{{
				Name: "valid-conn", Target: "https://valid.azurecr.io/",
			}},
			registries: map[string]string{"valid.azurecr.io": resourceId},
			wantValues: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "valid-conn",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "valid.azurecr.io",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceId,
			},
		},
		{
			name: "re-init preserves create mode for the owned registry connection",
			connections: []azure.Connection{{
				Name: "valid-conn", Target: "valid.azurecr.io",
			}},
			registries: map[string]string{"valid.azurecr.io": resourceId},
			initial: map[string]string{
				"AZD_FOUNDRY_ACR_MODE":                 "create",
				"AZD_FOUNDRY_RESOURCE_GROUP_ID":        "/subscriptions/sub/resourceGroups/rg",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceId,
			},
			wantValues: map[string]string{
				"AZD_FOUNDRY_ACR_MODE":                 "create",
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "valid-conn",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceId,
			},
		},
		{
			name: "stale sole connection falls back to create on provision and clears stale values",
			connections: []azure.Connection{{
				Name: "stale-conn", Target: "stale.azurecr.io",
			}},
			prompts: []string{""},
			initial: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "old-conn",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "old.azurecr.io",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "old-id",
			},
			wantValues: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "",
				"AI_AGENT_PENDING_PROVISION":           "acr",
			},
		},
		{
			name: "mixed connections skip stale and select valid",
			connections: []azure.Connection{
				{Name: "stale-conn", Target: "stale.azurecr.io"},
				{Name: "valid-conn", Target: "valid.azurecr.io"},
			},
			registries: map[string]string{"valid.azurecr.io": resourceId},
			wantValues: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "valid-conn",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "valid.azurecr.io",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceId,
			},
		},
		{
			name: "lookup service error stops init",
			connections: []azure.Connection{{
				Name: "unknown-conn", Target: "unknown.azurecr.io",
			}},
			loadErr: errors.New("authorization failed"),
			wantErr: "listing container registries for connection validation: authorization failed",
		},
		{
			name: "mismatched host suffix is stale",
			connections: []azure.Connection{{
				Name: "invalid-host-conn", Target: "valid.azurecr.io.invalid.example",
			}},
			registries: map[string]string{"valid.azurecr.io": resourceId},
			prompts:    []string{""},
			wantValues: map[string]string{
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "",
				"AI_AGENT_PENDING_PROVISION":           "acr",
			},
		},
		{
			name: "manual fallback writes resource id and clears connection name",
			connections: []azure.Connection{{
				Name: "stale-conn", Target: "stale.azurecr.io",
			}},
			registries: map[string]string{"valid.azurecr.io": resourceId},
			prompts:    []string{"valid.azurecr.io"},
			initial: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "stale-conn",
			},
			wantValues: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "valid.azurecr.io",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceId,
			},
		},
		{
			name: "explicit selector wins for multiple connections",
			connections: []azure.Connection{
				{Name: "alpha", Target: "alpha.azurecr.io"},
				{Name: "beta", Target: "beta.azurecr.io"},
			},
			registries: map[string]string{
				"alpha.azurecr.io": resourceId + "-alpha",
				"beta.azurecr.io":  resourceId + "-beta",
			},
			selector: "beta",
			wantValues: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "beta",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "beta.azurecr.io",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceId + "-beta",
			},
		},
		{
			name: "persisted connection wins for multiple connections",
			connections: []azure.Connection{
				{Name: "alpha", Target: "alpha.azurecr.io"},
				{Name: "beta", Target: "beta.azurecr.io"},
			},
			registries: map[string]string{
				"alpha.azurecr.io": resourceId + "-alpha",
				"beta.azurecr.io":  resourceId + "-beta",
			},
			initial: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "beta",
			},
			wantValues: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "beta",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "beta.azurecr.io",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceId + "-beta",
			},
		},
		{
			name: "persisted manual registry is preserved",
			registries: map[string]string{
				"manual.azurecr.io": resourceId + "-manual",
			},
			initial: map[string]string{
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "manual.azurecr.io",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "stale-id",
				"AZD_FOUNDRY_ACR_MODE":                 "already-connected",
				"AZD_FOUNDRY_ACR_PULL_ASSIGNED":        "true",
			},
			wantValues: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "manual.azurecr.io",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceId + "-manual",
				"AZD_FOUNDRY_ACR_MODE":                 "reuse-connect",
				"AZD_FOUNDRY_ACR_PULL_ASSIGNED":        "false",
			},
		},
		{
			name: "persisted owned registry preserves create mode after connection disappears",
			registries: map[string]string{
				"valid.azurecr.io": resourceId,
			},
			initial: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "valid-conn",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "valid.azurecr.io",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceId,
				"AZD_FOUNDRY_ACR_MODE":                 "create",
				"AZD_FOUNDRY_RESOURCE_GROUP_ID":        "/subscriptions/sub/resourceGroups/rg",
				"AZD_FOUNDRY_ACR_PULL_ASSIGNED":        "true",
			},
			wantValues: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "",
				"AZD_FOUNDRY_ACR_MODE":                 "create",
				"AZD_FOUNDRY_ACR_PULL_ASSIGNED":        "false",
			},
		},
		{
			name: "persisted resource id recovers from stale endpoint",
			registries: map[string]string{
				"manual.azurecr.io": resourceId + "-manual",
			},
			initial: map[string]string{
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "stale.azurecr.io",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceId + "-manual",
			},
			wantValues: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "manual.azurecr.io",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceId + "-manual",
			},
		},
		{
			name:       "no prompt create clears stale mode and pull assignment",
			noPrompt:   true,
			registries: map[string]string{},
			initial: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "missing-conn",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "missing.azurecr.io",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "missing-id",
				"AZD_FOUNDRY_ACR_MODE":                 "already-connected",
				"AZD_FOUNDRY_ACR_PULL_ASSIGNED":        "true",
			},
			wantValues: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "",
				"AZD_FOUNDRY_ACR_MODE":                 "create",
				"AZD_FOUNDRY_ACR_PULL_ASSIGNED":        "false",
				"AI_AGENT_PENDING_PROVISION":           "acr",
			},
		},
		{
			name: "no prompt selects first connection alphabetically",
			connections: []azure.Connection{
				{Name: "zeta", Target: "zeta.azurecr.io"},
				{Name: "alpha", Target: "alpha.azurecr.io"},
			},
			registries: map[string]string{
				"zeta.azurecr.io":  resourceId + "-zeta",
				"alpha.azurecr.io": resourceId + "-alpha",
			},
			noPrompt: true,
			wantValues: map[string]string{
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "alpha",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "alpha.azurecr.io",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceId + "-alpha",
			},
		},
		{
			name: "invalid explicit selector fails",
			connections: []azure.Connection{{
				Name: "valid", Target: "valid.azurecr.io",
			}},
			registries: map[string]string{"valid.azurecr.io": resourceId},
			selector:   "missing",
			wantErr:    "container registry connection \"missing\" was not found or is not valid",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AZD_NO_PROMPT", strconv.FormatBool(tt.noPrompt))
			envServer := &testEnvironmentServiceServer{
				environments: map[string]*azdext.Environment{envName: {Name: envName}},
				values:       map[string]map[string]string{envName: tt.initial},
			}
			prompts := &testPromptServiceServer{promptResponses: tt.prompts}
			azdClient := newTestAzdClient(t, envServer, &testWorkflowServiceServer{}, prompts)

			loadCalls := 0
			loader := func(context.Context, azcore.TokenCredential, string) (map[string]string, error) {
				loadCalls++
				return tt.registries, tt.loadErr
			}
			err := configureAcrConnectionWithRegistryLoader(
				t.Context(), azdClient, nil, envName, "sub", tt.connections, tt.selector, loader,
			)
			require.Equal(t, 1, loadCalls)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			for key, want := range tt.wantValues {
				require.Equal(t, want, envServer.values[envName][key], "environment value %s", key)
			}
		})
	}
}

func TestConfigureExistingProjectAcrPreservesConnectionDiscoveryError(t *testing.T) {
	discoveryErr := errors.New("connection discovery failed")
	loadConnections := func(
		context.Context,
		azcore.TokenCredential,
		string,
	) ([]azure.Connection, error) {
		return nil, discoveryErr
	}

	err := configureExistingProjectAcrWithConnectionsLoader(
		t.Context(),
		nil,
		nil,
		"",
		FoundryProjectInfo{ProjectName: "project"},
		"",
		"",
		loadConnections,
	)

	require.ErrorIs(t, err, discoveryErr)
}

type staticErrorTokenCredential struct {
	err error
}

func (s staticErrorTokenCredential) GetToken(
	_ context.Context,
	_ policy.TokenRequestOptions,
) (azcore.AccessToken, error) {
	return azcore.AccessToken{}, s.err
}

func TestFoundryProjectConnectionCallersRedactAzureErrors(t *testing.T) {
	t.Parallel()

	project := FoundryProjectInfo{
		AccountName: "acct-test",
		ProjectName: "proj-test",
	}

	//nolint:gosec // Synthetic test credentials.
	cred := staticErrorTokenCredential{
		err: &azcore.ResponseError{
			StatusCode: http.StatusBadGateway,
			RawResponse: &http.Response{
				StatusCode: http.StatusBadGateway,
				Status:     "502 Bad Gateway",
				Body: io.NopCloser(strings.NewReader(
					"<html>proxy failure with leaked-conn-secret</html>",
				)),
				Request: &http.Request{
					Method: http.MethodGet,
					URL: &url.URL{
						Scheme:   "https",
						Host:     "acct-test.services.ai.azure.com",
						Path:     "/api/projects/proj-test/connections",
						RawQuery: "skip_token=leaked-skip-token",
					},
				},
			},
		},
	}

	_, listErr := listFoundryProjectConnections(t.Context(), cred, project.Endpoint())
	require.Error(t, listErr)
	listSvcErr, ok := errors.AsType[*azdext.ServiceError](listErr)
	require.True(t, ok, "expected *azdext.ServiceError, got %T", listErr)
	require.Equal(t, exterrors.OpListFoundryConnections+".502", listSvcErr.ErrorCode)
	listMsg := azdext.ErrorMessage(listErr)
	require.Contains(t, listMsg, "Response body omitted (non-JSON)")
	require.NotContains(t, listMsg, "leaked-conn-secret")
	require.NotContains(t, listMsg, "leaked-skip-token")

	verifyErr := verifyRegistryConnectionOnProject(t.Context(), cred, project, "my-acr")
	require.Error(t, verifyErr)
	verifySvcErr, ok := errors.AsType[*azdext.ServiceError](verifyErr)
	require.True(t, ok, "expected *azdext.ServiceError, got %T", verifyErr)
	require.Equal(t, exterrors.OpListFoundryConnections+".502", verifySvcErr.ErrorCode)
	verifyMsg := azdext.ErrorMessage(verifyErr)
	require.Contains(t, verifyMsg, "Response body omitted (non-JSON)")
	require.NotContains(t, verifyMsg, "leaked-conn-secret")
	require.NotContains(t, verifyMsg, "leaked-skip-token")

	t.Run("preserves auth and timeout classifications", func(t *testing.T) {
		authCred := staticErrorTokenCredential{
			err: &azidentity.AuthenticationFailedError{},
		}
		authErr := verifyRegistryConnectionOnProject(t.Context(), authCred, project, "my-acr")
		localAuth, ok := errors.AsType[*azdext.LocalError](authErr)
		require.True(t, ok)
		require.Equal(t, azdext.LocalErrorCategoryAuth, localAuth.Category)
		require.Equal(t, exterrors.CodeAuthFailed, localAuth.Code)

		timeoutCred := staticErrorTokenCredential{
			err: context.DeadlineExceeded,
		}
		timeoutErr := verifyRegistryConnectionOnProject(t.Context(), timeoutCred, project, "my-acr")
		localTimeout, ok := errors.AsType[*azdext.LocalError](timeoutErr)
		require.True(t, ok)
		require.Equal(t, azdext.LocalErrorCategoryInternal, localTimeout.Category)
		require.Equal(t, exterrors.CodeDeadlineExceeded, localTimeout.Code)
		require.ErrorIs(t, timeoutErr, context.DeadlineExceeded)
	})
}

func TestFormatFoundryDeploymentLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		info FoundryDeploymentInfo
		want string
	}{
		{
			name: "all fields present",
			info: FoundryDeploymentInfo{
				Name:      "gpt-4o",
				ModelName: "gpt-4o",
				Version:   "2024-08-06",
				SkuName:   "GlobalStandard",
			},
			want: "gpt-4o (gpt-4o v2024-08-06, GlobalStandard)",
		},
		{
			name: "missing sku",
			info: FoundryDeploymentInfo{
				Name:      "gpt-4o",
				ModelName: "gpt-4o",
				Version:   "2024-08-06",
			},
			want: "gpt-4o (gpt-4o v2024-08-06)",
		},
		{
			name: "missing version",
			info: FoundryDeploymentInfo{
				Name:      "gpt-4o",
				ModelName: "gpt-4o",
				SkuName:   "GlobalStandard",
			},
			want: "gpt-4o (gpt-4o, GlobalStandard)",
		},
		{
			name: "model name only",
			info: FoundryDeploymentInfo{
				Name:      "my-chat",
				ModelName: "gpt-5.4-mini",
			},
			want: "my-chat (gpt-5.4-mini)",
		},
		{
			name: "sku only",
			info: FoundryDeploymentInfo{
				Name:    "my-chat",
				SkuName: "Standard",
			},
			want: "my-chat (Standard)",
		},
		{
			name: "deployment name only",
			info: FoundryDeploymentInfo{Name: "my-chat"},
			want: "my-chat",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, formatFoundryDeploymentLabel(tt.info))
		})
	}
}

type recordingSelectServer struct {
	azdext.UnimplementedPromptServiceServer
	requests []*azdext.SelectRequest
	response int32
}

func (s *recordingSelectServer) Select(
	_ context.Context,
	req *azdext.SelectRequest,
) (*azdext.SelectResponse, error) {
	s.requests = append(s.requests, req)
	return &azdext.SelectResponse{Value: new(s.response)}, nil
}

func TestSelectModelDeployment(t *testing.T) {
	t.Parallel()

	sampleProject := FoundryProjectInfo{
		SubscriptionId:    "sub",
		ResourceGroupName: "rg",
		AccountName:       "acct",
		ProjectName:       "proj",
	}
	sampleDeployments := []FoundryDeploymentInfo{
		{
			Name:      "existing-mini",
			ModelName: "gpt-5.4-mini",
			Version:   "2026-01-01",
			SkuName:   "GlobalStandard",
		},
	}

	tests := []struct {
		name            string
		deployments     []FoundryDeploymentInfo
		flag            string
		allowSkip       bool
		selectIndex     int32
		wantAction      modelDeploymentSelectionAction
		wantName        string
		wantErrCode     string
		wantErrContains string
		wantSelectCalls int
		wantLabels      []string
	}{
		{
			name:        "explicit flag on empty project fails with CodeModelDeploymentNotFound",
			deployments: nil,
			flag:        "nonexistent",
			wantErrCode: exterrors.CodeModelDeploymentNotFound,
		},
		{
			name:            "explicit flag missing on populated project lists available names",
			deployments:     sampleDeployments,
			flag:            "nonexistent",
			wantErrCode:     exterrors.CodeModelDeploymentNotFound,
			wantErrContains: "existing-mini",
		},
		{
			name:        "explicit flag matches case-insensitively without prompting",
			deployments: sampleDeployments,
			flag:        "EXISTING-MINI",
			wantAction:  modelDeploymentSelected,
			wantName:    "existing-mini",
		},
		{
			name:        "empty deployments without flag returns empty action without prompting",
			deployments: nil,
			allowSkip:   true,
			wantAction:  modelDeploymentEmpty,
		},
		{
			name:            "interactive prompt without allowSkip omits skip choice",
			deployments:     sampleDeployments,
			allowSkip:       false,
			selectIndex:     0,
			wantAction:      modelDeploymentSelected,
			wantName:        "existing-mini",
			wantSelectCalls: 1,
			wantLabels: []string{
				"existing-mini (gpt-5.4-mini v2026-01-01, GlobalStandard)",
				"Deploy a new model from the catalog",
			},
		},
		{
			name:            "interactive prompt with allowSkip includes skip choice and handles new selection",
			deployments:     sampleDeployments,
			allowSkip:       true,
			selectIndex:     1,
			wantAction:      modelDeploymentCreateNew,
			wantSelectCalls: 1,
			wantLabels: []string{
				"existing-mini (gpt-5.4-mini v2026-01-01, GlobalStandard)",
				"Deploy a new model from the catalog",
				"Skip model configuration",
			},
		},
		{
			name:            "interactive prompt with allowSkip handles skip selection",
			deployments:     sampleDeployments,
			allowSkip:       true,
			selectIndex:     2,
			wantAction:      modelDeploymentSkipped,
			wantSelectCalls: 1,
			wantLabels: []string{
				"existing-mini (gpt-5.4-mini v2026-01-01, GlobalStandard)",
				"Deploy a new model from the catalog",
				"Skip model configuration",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			selectSrv := &recordingSelectServer{response: tt.selectIndex}
			azdClient := newTestAzdClient(
				t,
				&testEnvironmentServiceServer{},
				&testWorkflowServiceServer{},
				selectSrv,
			)
			loader := func(
				context.Context, azcore.TokenCredential, string, string, string,
			) ([]FoundryDeploymentInfo, error) {
				return tt.deployments, nil
			}

			ctx, timing := inittelemetry.NewContext(t.Context())
			got, action, err := selectModelDeployment(
				ctx,
				azdClient,
				nil,
				sampleProject,
				tt.flag,
				"",
				tt.allowSkip,
				loader,
			)

			recorder := &initTimingRecorder{}
			timing.Flush(ctx, recorder)
			require.Len(t, recordedStepDurations(t, recorder, inittelemetry.ModelDeploymentSelection), 1)

			if tt.wantErrCode != "" {
				localErr, ok := errors.AsType[*azdext.LocalError](err)
				require.True(t, ok)
				require.Equal(t, tt.wantErrCode, localErr.Code)
				if tt.wantErrContains != "" {
					require.Contains(t, localErr.Suggestion, tt.wantErrContains)
				}
				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.wantAction, action)
			require.Len(t, selectSrv.requests, tt.wantSelectCalls)
			if tt.wantSelectCalls > 0 {
				req := selectSrv.requests[0]
				require.Equal(t, "Select a model deployment", req.GetOptions().GetMessage())
				require.Equal(t, int32(0), req.GetOptions().GetSelectedIndex())
				gotLabels := make([]string, len(req.GetOptions().GetChoices()))
				for i, c := range req.GetOptions().GetChoices() {
					gotLabels[i] = c.GetLabel()
				}
				require.Equal(t, tt.wantLabels, gotLabels)
			}
			if tt.wantName != "" {
				require.NotNil(t, got)
				require.Equal(t, tt.wantName, got.Name)
			} else {
				require.Nil(t, got)
			}
		})
	}
}
