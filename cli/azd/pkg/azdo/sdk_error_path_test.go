// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package azdo

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/microsoft/azure-devops-go-api/azuredevops/v7"
	"github.com/microsoft/azure-devops-go-api/azuredevops/v7/build"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azure/azure-dev/cli/azd/pkg/entraid"
	"github.com/azure/azure-dev/cli/azd/pkg/environment"
	"github.com/azure/azure-dev/cli/azd/pkg/infra/provisioning"
	"github.com/azure/azure-dev/cli/azd/test/mocks/mockinput"
)

var _ = provisioning.Bicep // keep import even if unused later

// newFailingConnection builds an azuredevops.Connection pointed at an httptest
// server that responds with HTTP 500 to every request. This forces the
// SDK-level client constructors (which eagerly call GetResourceAreas during
// NewClient) to return an error — which lets us cover the error branches of
// our SDK-wrapper functions without reimplementing the full REST surface.
func newFailingConnection(t *testing.T) *azuredevops.Connection {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forced failure", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	return azuredevops.NewPatConnection(server.URL+"/org", "pat")
}

// newHalfWorkingConnection returns an azuredevops.Connection that allows the
// SDK's initial ResourceAreas/OPTIONS discovery to succeed (with an empty
// response, so the SDK falls back to BaseUrl), but fails any subsequent
// location-specific call with HTTP 500. This lets us exercise the code paths
// *after* a successful NewClient() call in the wrappers without needing to
// implement every REST endpoint the Azure DevOps SDK hits.
//
// Each call gets a fresh base URL (via a sub-path) so the SDK's global
// per-baseUrl location cache does not interfere between tests.
func newHalfWorkingConnection(t *testing.T, subPath string) *azuredevops.Connection {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Empty JSON collection for OPTIONS / ResourceAreas discovery.
		path := r.URL.Path
		if r.Method == http.MethodOptions || (r.Method == http.MethodGet &&
			(endsWith(path, "/_apis/ResourceAreas") || endsWith(path, "/_apis/resourceareas"))) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"count":0,"value":[]}`))
			return
		}
		http.Error(w, "forced failure", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	return azuredevops.NewPatConnection(server.URL+"/"+subPath, "pat")
}

func endsWith(s, suffix string) bool {
	if len(s) < len(suffix) {
		return false
	}
	return s[len(s)-len(suffix):] == suffix
}

func TestServiceConnection_NewClientErrorPath(t *testing.T) {
	conn := newFailingConnection(t)
	ep, err := ServiceConnection(t.Context(), conn, "proj", &ServiceConnectionName)
	require.Error(t, err)
	assert.Nil(t, ep)
}

func TestListTypes_NewClientErrorPath(t *testing.T) {
	conn := newFailingConnection(t)
	types, err := ListTypes(t.Context(), conn, "proj")
	require.Error(t, err)
	assert.Nil(t, types)
}

func TestCreateServiceConnection_NewClientErrorPath(t *testing.T) {
	conn := newFailingConnection(t)
	env := environment.NewWithValues("env", map[string]string{})
	mockConsole := mockinput.NewMockConsole()
	creds := &entraid.AzureCredentials{
		SubscriptionId: "sub",
		TenantId:       "tenant",
		ClientId:       "client",
	}
	ep, err := CreateServiceConnection(t.Context(), conn, "proj-id", "proj-name", env, creds, mockConsole)
	require.Error(t, err)
	assert.Nil(t, ep)
}

func TestGetProjectByName_NewClientErrorPath(t *testing.T) {
	conn := newFailingConnection(t)
	project, err := GetProjectByName(t.Context(), conn, "some-project")
	require.Error(t, err)
	assert.Nil(t, project)
}

func TestGetProjectFromExisting_NewClientErrorPath(t *testing.T) {
	conn := newFailingConnection(t)
	mockConsole := mockinput.NewMockConsole()
	name, id, err := GetProjectFromExisting(t.Context(), conn, mockConsole)
	require.Error(t, err)
	assert.Empty(t, name)
	assert.Empty(t, id)
}

func TestCreateRepository_NewClientErrorPath(t *testing.T) {
	conn := newFailingConnection(t)
	repo, err := CreateRepository(t.Context(), "proj", "repo", conn)
	require.Error(t, err)
	assert.Nil(t, repo)
}

func TestGetDefaultGitRepositoriesInProject_NewClientErrorPath(t *testing.T) {
	conn := newFailingConnection(t)
	repo, err := GetDefaultGitRepositoriesInProject(t.Context(), "proj", conn)
	require.Error(t, err)
	assert.Nil(t, repo)
}

func TestGetGitRepositoriesInProject_NewClientErrorPath(t *testing.T) {
	conn := newFailingConnection(t)
	mockConsole := mockinput.NewMockConsole()
	repo, err := GetGitRepositoriesInProject(t.Context(), "proj", "org", conn, mockConsole)
	require.Error(t, err)
	assert.Nil(t, repo)
}

func TestGetGitRepository_NewClientErrorPath(t *testing.T) {
	conn := newFailingConnection(t)
	repo, err := GetGitRepository(t.Context(), "proj", "repo", conn)
	require.Error(t, err)
	assert.Nil(t, repo)
}

func TestQueueBuild_NewClientErrorPath(t *testing.T) {
	conn := newFailingConnection(t)
	id := 1
	def := &build.BuildDefinition{Id: &id}
	err := QueueBuild(t.Context(), conn, "proj", def, "main")
	require.Error(t, err)
}

func TestCreatePipeline_NewClientErrorPath(t *testing.T) {
	conn := newFailingConnection(t)
	env := environment.NewWithValues("env", map[string]string{})
	mockConsole := mockinput.NewMockConsole()
	def, err := CreatePipeline(
		t.Context(), "proj", "name", "repo",
		conn, nil, env, mockConsole,
		provisioning.Options{}, nil, nil,
	)
	require.Error(t, err)
	assert.Nil(t, def)
}

func TestCreateBuildPolicy_NewClientErrorPath(t *testing.T) {
	conn := newFailingConnection(t)
	env := environment.NewWithValues("env", map[string]string{})
	id := 1
	def := &build.BuildDefinition{Id: &id}
	err := CreateBuildPolicy(t.Context(), conn, "proj", "repo", def, env)
	require.Error(t, err)
}

// The half-working connection lets NewClient() succeed and then fails the
// subsequent API call — exercising more of the wrapper function body.

func TestQueueBuild_SdkCallErrorPath(t *testing.T) {
	conn := newHalfWorkingConnection(t, "queue-build")
	id := 1
	def := &build.BuildDefinition{Id: &id}
	err := QueueBuild(t.Context(), conn, "proj", def, "main")
	require.Error(t, err)
}

func TestCreateRepository_SdkCallErrorPath(t *testing.T) {
	conn := newHalfWorkingConnection(t, "create-repo")
	repo, err := CreateRepository(t.Context(), "proj", "repo", conn)
	require.Error(t, err)
	assert.Nil(t, repo)
}

func TestGetDefaultGitRepositoriesInProject_SdkCallErrorPath(t *testing.T) {
	conn := newHalfWorkingConnection(t, "default-repos")
	repo, err := GetDefaultGitRepositoriesInProject(t.Context(), "proj", conn)
	require.Error(t, err)
	assert.Nil(t, repo)
}

func TestGetGitRepositoriesInProject_SdkCallErrorPath(t *testing.T) {
	conn := newHalfWorkingConnection(t, "get-repos")
	mockConsole := mockinput.NewMockConsole()
	repo, err := GetGitRepositoriesInProject(t.Context(), "proj", "org", conn, mockConsole)
	require.Error(t, err)
	assert.Nil(t, repo)
}

func TestGetGitRepository_SdkCallErrorPath(t *testing.T) {
	conn := newHalfWorkingConnection(t, "get-repo")
	repo, err := GetGitRepository(t.Context(), "proj", "repo", conn)
	require.Error(t, err)
	assert.Nil(t, repo)
}

func TestGetProjectByName_SdkCallErrorPath(t *testing.T) {
	conn := newHalfWorkingConnection(t, "project-by-name")
	project, err := GetProjectByName(t.Context(), conn, "name")
	require.Error(t, err)
	assert.Nil(t, project)
}

func TestGetProjectFromExisting_SdkCallErrorPath(t *testing.T) {
	conn := newHalfWorkingConnection(t, "project-from-existing")
	mockConsole := mockinput.NewMockConsole()
	name, id, err := GetProjectFromExisting(t.Context(), conn, mockConsole)
	require.Error(t, err)
	assert.Empty(t, name)
	assert.Empty(t, id)
}

func TestServiceConnection_SdkCallErrorPath(t *testing.T) {
	conn := newHalfWorkingConnection(t, "svc-conn-get")
	ep, err := ServiceConnection(t.Context(), conn, "proj", &ServiceConnectionName)
	require.Error(t, err)
	assert.Nil(t, ep)
}

func TestListTypes_SdkCallErrorPath(t *testing.T) {
	conn := newHalfWorkingConnection(t, "list-types")
	types, err := ListTypes(t.Context(), conn, "proj")
	require.Error(t, err)
	assert.Nil(t, types)
}

func TestCreatePipeline_SdkCallErrorPath(t *testing.T) {
	conn := newHalfWorkingConnection(t, "create-pipeline")
	env := environment.NewWithValues("env", map[string]string{
		"AZURE_LOCATION": "eastus",
	})
	mockConsole := mockinput.NewMockConsole()
	def, err := CreatePipeline(
		t.Context(), "proj", "name", "repo",
		conn, nil, env, mockConsole,
		provisioning.Options{}, nil, nil,
	)
	require.Error(t, err)
	assert.Nil(t, def)
}

func TestCreateBuildPolicy_SdkCallErrorPath(t *testing.T) {
	conn := newHalfWorkingConnection(t, "create-build-policy")
	env := environment.NewWithValues("env", map[string]string{})
	id := 1
	def := &build.BuildDefinition{Id: &id}
	err := CreateBuildPolicy(t.Context(), conn, "proj", "repo", def, env)
	require.Error(t, err)
}

func TestCreateServiceConnection_SdkCallErrorPath(t *testing.T) {
	conn := newHalfWorkingConnection(t, "create-svc-conn")
	env := environment.NewWithValues("env", map[string]string{})
	mockConsole := mockinput.NewMockConsole()
	creds := &entraid.AzureCredentials{
		SubscriptionId: "sub",
		TenantId:       "tenant",
		ClientId:       "client",
	}
	ep, err := CreateServiceConnection(t.Context(), conn, "proj-id", "proj-name", env, creds, mockConsole)
	require.Error(t, err)
	assert.Nil(t, ep)
}

// Azure DevOps rejects a queue request with the generic message below and puts the reason in customProperties.
func TestQueueBuild_IncludesValidationResults(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantContain []string
		wantMissing []string
	}{
		{
			name: "validation results are appended",
			body: `{"$id":"1","message":"Could not queue the build because there were validation errors or warnings.",` +
				`"typeKey":"BuildRequestValidationFailedException","customProperties":{"ValidationResults":[` +
				`{"result":"error","message":"/azure-dev.yml (Line: 40, Col: 7): A task is missing. ` +
				`The pipeline references a task called 'setup-azd'."}]}}`,
			wantContain: []string{"Could not queue the build", "task called 'setup-azd'"},
		},
		{
			name: "no details keeps the original error",
			body: `{"$id":"1","message":"Could not queue the build because there were ` +
				`validation errors or warnings."}`,
			wantContain: []string{"Could not queue the build"},
			wantMissing: []string{": "},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodOptions {
					// Register the "queue build" location so the SDK sends the POST.
					_, _ = w.Write([]byte(`{"count":2,"value":[{"id":"e81700f7-3be2-46de-8624-2eb35882fcaa",` +
						`"area":"Location",` +
						`"resourceName":"ResourceAreas","routeTemplate":"_apis/{resource}/{areaId}",` +
						`"resourceVersion":1,"minVersion":"1.0","maxVersion":"7.1","releasedVersion":"7.1"},` +
						`{"id":"0cd358e1-9217-4d94-8269-1c1ee6f93dcf",` +
						`"area":"build","resourceName":"builds",` +
						`"routeTemplate":"{project}/_apis/{area}/{resource}/{buildId}",` +
						`"resourceVersion":7,"minVersion":"1.0","maxVersion":"7.1","releasedVersion":"7.1"}]}`))
					return
				}
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(`{"count":0,"value":[]}`))
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(tt.body))
			}))
			t.Cleanup(server.Close)
			conn := azuredevops.NewPatConnection(
				server.URL+"/queue-validation-"+strings.ReplaceAll(tt.name, " ", "-"), "pat")

			id := 1
			err := QueueBuild(t.Context(), conn, "proj", &build.BuildDefinition{Id: &id}, "main")

			require.Error(t, err)
			for _, want := range tt.wantContain {
				assert.Contains(t, err.Error(), want)
			}
			for _, missing := range tt.wantMissing {
				assert.NotContains(t, err.Error(), missing)
			}
		})
	}
}
