// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package provisioning

import (
	"context"
	"errors"
	"net/http"
	"path"
	"strings"
	"testing"

	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/synthesis"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/shared/foundry/agents"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	agentCleanupGroupID   = "/subscriptions/sub/resourceGroups/rg-foundry"
	agentCleanupAccountID = agentCleanupGroupID + "/providers/Microsoft.CognitiveServices/accounts/custom-account"
	agentCleanupProjectID = agentCleanupAccountID + "/projects/custom-project"
	agentCleanupPrefix    = "/api/projects/custom-project/agents"
	agentCleanupHost      = "custom-domain.services.ai.azure.com"
	agentCleanupEndpoint  = "https://" + agentCleanupHost + "/api/projects/custom-project"
	agentCleanupLocks     = "/subscriptions/sub/providers/microsoft.authorization/locks"
	agentCleanupAuth      = "/subscriptions/sub/resourcegroups/rg-foundry/providers/microsoft.authorization/"
)

func newAgentCleanupTestProvider(
	t *testing.T, deploymentProperties map[string]any,
	dataPlane func(*http.Request) (*http.Response, error),
) (*FoundryProvisioningProvider, *bool) {
	t.Helper()
	p := &FoundryProvisioningProvider{
		envName: "test", subID: "sub", rgName: "rg-foundry", rgExplicit: true,
		credential: acrTestCredential{},
	}
	groupDeleted := new(false)
	p.armClientOptions = &arm.ClientOptions{
		Retry: policy.RetryOptions{MaxRetries: -1},
		Transport: acrTestTransport(func(request *http.Request) (*http.Response, error) {
			path := request.URL.Path
			if request.URL.Host != "management.azure.com" {
				require.Equal(t, agentCleanupHost, request.URL.Host)
				require.False(t, *groupDeleted, "agent cleanup must precede resource-group deletion")
				require.NotNil(t, dataPlane, "unexpected Foundry data-plane request")
				return dataPlane(request)
			}

			switch request.Method + " " + strings.ToLower(path) {
			case "GET " + strings.ToLower(agentCleanupGroupID) + "/providers/microsoft.cognitiveservices/accounts":
				return acrTestHTTPReply(t, request, http.StatusOK, map[string]any{
					"value": []map[string]any{{"id": agentCleanupAccountID, "name": "custom-account", "kind": "AIServices"}},
				})
			case "GET " + strings.ToLower(agentCleanupAccountID) + "/deployments":
				return acrTestHTTPReply(t, request, http.StatusOK, map[string]any{"value": []any{}})
			case "GET " + agentCleanupLocks, "GET " + agentCleanupAuth + "denyassignments":
				return acrTestHTTPReply(t, request, http.StatusOK, map[string]any{"value": []any{}})
			case "GET " + agentCleanupAuth + "permissions":
				return acrTestHTTPReply(t, request, http.StatusOK, map[string]any{
					"value": []any{map[string]any{"actions": []string{"*"}, "notActions": []string{}}},
				})
			case "GET /subscriptions/sub/providers/microsoft.resources/deployments/" + p.deploymentName():
				return acrTestHTTPReply(t, request, http.StatusOK, map[string]any{"properties": deploymentProperties})
			case "GET " + strings.ToLower(agentCleanupProjectID):
				return acrTestHTTPReply(t, request, http.StatusOK, map[string]any{
					"id":         agentCleanupProjectID,
					"properties": map[string]any{"endpoints": map[string]string{"AI Foundry API": agentCleanupEndpoint}},
				})
			case "GET " + strings.ToLower(agentCleanupAccountID):
				return acrTestHTTPReply(t, request, http.StatusOK, map[string]any{
					"id": agentCleanupAccountID, "properties": map[string]string{"customSubDomainName": "custom-domain"},
				})
			case "DELETE " + strings.ToLower(agentCleanupGroupID):
				*groupDeleted = true
				return acrTestHTTPReply(t, request, http.StatusOK, nil)
			case "DELETE /subscriptions/sub/providers/microsoft.resources/deployments/" + p.deploymentName():
				require.True(t, *groupDeleted)
				return acrTestHTTPReply(t, request, http.StatusNoContent, nil)
			default:
				t.Fatalf("unexpected ARM request: %s %s", request.Method, path)
				return nil, nil
			}
		}),
	}
	return p, groupDeleted
}

func agentCleanupDeployment(projectOutput, deployedProject string) map[string]any {
	return map[string]any{
		"provisioningState": "Succeeded",
		"outputs": map[string]any{
			"azurE_AI_PROJECT_ID": map[string]string{"type": "String", "value": projectOutput},
		},
		"outputResources": []map[string]string{{"id": deployedProject}},
	}
}

func TestDestroyCleansEligibleAgentsBeforeDeletingInfrastructure(t *testing.T) {
	prompt := &destroyConfirmStubPromptServer{confirmValue: true}
	t.Setenv("AZD_NO_PROMPT", "false")

	const instanceID = "8762665d-917d-4ce0-8253-75e8813982dc"
	const ownedBlueprintID = "769638d7-1606-4e07-9c00-7e219414a4ef"
	const sharedBlueprintID = "4f78ec0e-b5da-4fc0-ba6d-8f90fcc384d3"
	hosted := agents.Agent{Name: "hosted", ID: "id-hosted", Kind: agents.KindHosted}
	promptAgent := agents.Agent{Name: "standard-prompt", ID: "id-standard-prompt", Kind: agents.KindPrompt}
	workflow := agents.Agent{Name: "workflow", ID: "id-workflow", Kind: agents.KindWorkflow}
	voice := agents.Agent{Name: "voice", ID: "id-voice", Kind: agents.KindVoice}
	worker := agents.Agent{Name: "worker", ID: "id-worker", Kind: agents.KindHosted}
	custom := agents.Agent{Name: "custom", ID: "id-custom", Kind: agents.KindPrompt}
	shared := agents.Agent{Name: "shared", ID: "id-shared", Kind: agents.KindPrompt}
	missing := agents.Agent{Name: "missing", ID: "id-missing", Kind: agents.KindPrompt}
	legacy := agents.Agent{Name: "legacy", ID: "id-legacy", Kind: agents.KindPrompt}
	changed := agents.Agent{Name: "changed", ID: "id-changed", Kind: agents.KindHosted}
	sharedRef := agents.Agent{Name: "shared-ref", ID: "id-shared-ref", Kind: agents.KindPrompt}
	firstPage := []agents.Agent{hosted, promptAgent, worker, shared, sharedRef}
	lastPage := []agents.Agent{workflow, custom, voice, missing, legacy, changed}
	hosted.Versions.Latest.InstanceIdentity = &agents.Identity{ClientID: instanceID, PrincipalID: instanceID}
	hosted.Versions.Latest.Blueprint = &agents.Identity{ClientID: ownedBlueprintID, PrincipalID: ownedBlueprintID}
	hosted.Versions.Latest.BlueprintReference = &agents.BlueprintReference{
		Type: "ManagedAgentIdentityBlueprint", BlueprintID: "hosted-59910",
	}
	promptAgent.Versions.Latest.InstanceIdentity = &agents.Identity{ClientID: instanceID, PrincipalID: instanceID}
	promptAgent.Versions.Latest.Blueprint = &agents.Identity{ClientID: "b95110b4-8a80-42a7-9b11-ff17212446ab",
		PrincipalID: "45d5404b-d875-42cb-9ddb-f83daa356fbb"}
	promptAgent.BlueprintReference = &agents.BlueprintReference{
		Type: "ManagedAgentIdentityBlueprint", BlueprintID: "standard-prompt-e69a2",
	}
	firstPage[1].BlueprintReference = promptAgent.BlueprintReference
	promptAgent.BlueprintReference = nil
	changed.ID = "id-replaced"
	workflow.Versions.Latest.InstanceIdentity = &agents.Identity{PrincipalID: instanceID}
	worker.Versions.Latest.DigitalWorkerType = agents.DigitalWorkerTypeM365
	custom.Versions.Latest.BlueprintReference = &agents.BlueprintReference{
		Type: "ManagedAgentIdentityBlueprint", BlueprintID: "custom-blueprint",
	}
	custom.Versions.Latest.InstanceIdentity = hosted.Versions.Latest.InstanceIdentity
	custom.Versions.Latest.Blueprint = &agents.Identity{ClientID: "080737bf-323e-42ff-b49d-85f742b781c5",
		PrincipalID: "5f387763-128b-4863-9607-f897e9797020"}
	shared.Blueprint = &agents.Identity{ClientID: strings.ToUpper(sharedBlueprintID)}
	sharedRef.Versions.Latest = hosted.Versions.Latest
	sharedRef.Versions.Latest.Blueprint = &agents.Identity{ClientID: sharedBlueprintID, PrincipalID: sharedBlueprintID}
	sharedRef.Versions.Latest.BlueprintReference = &agents.BlueprintReference{
		Type: "ManagedAgentIdentityBlueprint", BlueprintID: "shared-ref-3fb15",
	}
	details := map[string]agents.Agent{
		hosted.Name: hosted, workflow.Name: workflow, voice.Name: voice, worker.Name: worker,
		custom.Name: custom, shared.Name: shared, missing.Name: missing, changed.Name: changed, legacy.Name: legacy,
		promptAgent.Name: promptAgent, sharedRef.Name: sharedRef,
	}
	agentGUIDs := map[string]string{
		hosted.Name: "59910f41-350b-4b62-98b3-a482f3c8f05a", promptAgent.Name: "e69a2edb-2888-4c1b-a374-011efa3bce67",
		sharedRef.Name: "3fb15fbf-236b-46fd-ac83-24aaf5464eb0",
		custom.Name:    "9f21c6cf-f7db-494c-9e3f-175279ed40a5",
	}

	var deletes []string
	var reads int
	p, groupDeleted := newAgentCleanupTestProvider(t, agentCleanupDeployment(agentCleanupProjectID, agentCleanupProjectID),
		func(request *http.Request) (*http.Response, error) {
			assert.Equal(t, 1, prompt.confirmN, "all agent operations must follow confirmation")
			assert.Equal(t, "v1", request.URL.Query().Get("api-version"))
			path := request.URL.Path
			if path == agentCleanupPrefix {
				require.Equal(t, http.MethodGet, request.Method)
				if request.URL.Query().Get("after") == "" {
					return acrTestHTTPReply(t, request, http.StatusOK, map[string]any{
						"data": firstPage, "has_more": true, "last_id": "opaque cursor",
					})
				}
				assert.Equal(t, "opaque cursor", request.URL.Query().Get("after"))
				return acrTestHTTPReply(t, request, http.StatusOK, map[string]any{
					"data": lastPage, "has_more": false,
				})
			}
			name, found := strings.CutPrefix(path, agentCleanupPrefix+"/")
			require.True(t, found, "unexpected request to another project or route")
			agent, found := details[name]
			require.True(t, found)
			if request.Method == http.MethodGet {
				assert.Empty(t, deletes, "classify the inventory before deleting any agents")
				assert.Equal(t, agents.DigitalWorkerPreviewFeature, request.Header.Get("Foundry-Features"))
				reads++
				if guid := agentGUIDs[name]; guid != "" {
					// The shared library's Agent drops the service's agent_guid. Add it
					// to the wire response so the test exercises captured response decoding.
					reply := struct {
						agents.Agent
						Versions map[string]any `json:"versions"`
					}{Agent: agent, Versions: map[string]any{"latest": struct {
						agents.Version
						AgentGUID string `json:"agent_guid"`
					}{Version: agent.Versions.Latest, AgentGUID: guid}}}
					return acrTestHTTPReply(t, request, http.StatusOK, reply)
				}
				return acrTestHTTPReply(t, request, http.StatusOK, agent)
			}
			require.Equal(t, http.MethodDelete, request.Method)
			assert.Equal(t, "true", request.URL.Query().Get("force"))
			deletes = append(deletes, name)
			switch name {
			case workflow.Name:
				return acrTestHTTPReply(t, request, http.StatusForbidden, map[string]any{
					"error": map[string]string{"code": "Forbidden", "message": "private service response"},
				})
			case missing.Name:
				return acrTestHTTPReply(t, request, http.StatusNotFound, nil)
			default:
				return acrTestHTTPReply(t, request, http.StatusNoContent, nil)
			}
		})
	p.azdClient = newDestroyConfirmTestClient(t, prompt)
	var messages []string
	result, err := p.Destroy(t.Context(), &azdext.ProvisioningDestroyOptions{}, func(message string) {
		messages = append(messages, message)
	})
	require.NoError(t, err)
	assert.NotNil(t, result)
	assert.True(t, *groupDeleted, "an agent deletion failure must not prevent resource deletion")
	assert.Equal(t, 1, prompt.confirmN)
	assert.Equal(t, len(details), reads)
	assert.Equal(t, []string{"voice", "hosted", "standard-prompt", "workflow", "missing", "legacy"}, deletes)
	text := strings.Join(messages, "\n")
	assert.Contains(t, text, `Skipped agent "worker": it is a Digital Worker`)
	assert.Contains(t, text, `Skipped agent "custom": its identity blueprint could not be verified as agent-specific`)
	assert.Contains(t, text, `Skipped agent "shared"`)
	assert.Contains(t, text, `Skipped agent "shared-ref": it uses a shared identity blueprint`)
	assert.Contains(t, text, `Could not verify agent "changed" for deletion`)
	assert.Contains(t, text, `Could not delete agent "workflow" (HTTP 403)`)
	assert.Contains(t, text, instanceID)
	assert.Contains(t, text, entraCleanupGuide)
	assert.Contains(t, text, voiceCleanupGuide)
	assert.NotContains(t, text, `Could not delete agent "missing"`)
	assert.NotContains(t, text, "private service response")
}

func TestDestroyDoesNotCleanAgentsWithoutConsent(t *testing.T) {
	for _, tt := range []struct {
		name        string
		noPrompt    string
		wantCode    string
		wantPrompts int
	}{
		{"declined with purge", "false", exterrors.CodeCancelled, 1},
		{"non-interactive with purge", "true", exterrors.CodeDestroyRequiresForce, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AZD_NO_PROMPT", tt.noPrompt)
			prompt := &destroyConfirmStubPromptServer{confirmValue: false}
			deployment := agentCleanupDeployment(agentCleanupProjectID, agentCleanupProjectID)
			p, groupDeleted := newAgentCleanupTestProvider(t, deployment, nil)
			p.azdClient = newDestroyConfirmTestClient(t, prompt)

			_, err := p.Destroy(t.Context(), &azdext.ProvisioningDestroyOptions{Purge: true}, func(string) {})

			local, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected a local teardown error, got %v", err)
			assert.Equal(t, tt.wantCode, local.Code)
			assert.Equal(t, tt.wantPrompts, prompt.confirmN)
			assert.False(t, *groupDeleted)
		})
	}
}

func TestDestroySkipsAgentDeletionWhenARMPreflightFails(t *testing.T) {
	t.Parallel()
	lock := func(scope, level string) map[string]any {
		return map[string]any{
			"id":         scope + "/providers/Microsoft.Authorization/locks/protection",
			"properties": map[string]string{"level": level},
		}
	}
	for _, tt := range []struct {
		name, path   string
		status       int
		body         map[string]any
		deleteStatus int
		warning      string
	}{
		{name: "resource lock on a later page", path: agentCleanupLocks, status: http.StatusOK,
			body:         map[string]any{"value": []any{lock(agentCleanupProjectID, "CanNotDelete")}},
			deleteStatus: http.StatusConflict, warning: "management lock protects the target resource group"},
		{name: "inherited subscription lock", path: agentCleanupLocks, status: http.StatusOK,
			body:         map[string]any{"value": []any{lock("/subscriptions/sub", "ReadOnly")}},
			deleteStatus: http.StatusConflict, warning: "management lock protects the target resource group"},
		{name: "lock inventory could not be read", path: agentCleanupLocks, status: http.StatusForbidden,
			deleteStatus: http.StatusOK, warning: "could not read Azure management locks (HTTP 403)"},
		{name: "group deletion excluded from a wildcard grant", path: agentCleanupAuth + "permissions", status: http.StatusOK,
			body: map[string]any{"value": []any{map[string]any{
				"actions": []string{"*"}, "notActions": []string{"microsoft.resources/*/DELETE"},
			}}}, deleteStatus: http.StatusForbidden, warning: "resource-group permissions do not grant"},
		{name: "permissions could not be read", path: agentCleanupAuth + "permissions", status: http.StatusForbidden,
			deleteStatus: http.StatusOK, warning: "could not read Azure deletion permissions (HTTP 403)"},
		{name: "deny assignment can block the project", path: agentCleanupAuth + "denyassignments", status: http.StatusOK,
			body: map[string]any{"value": []any{map[string]any{"properties": map[string]any{
				"permissions": []any{map[string]any{"actions": []string{"Microsoft.CognitiveServices/*/delete"}}},
			}}}}, deleteStatus: http.StatusForbidden, warning: "an Azure deny assignment may block"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var agentDeletes int
			p, groupDeleted := newAgentCleanupTestProvider(t, agentCleanupDeployment(agentCleanupProjectID, agentCleanupProjectID),
				func(req *http.Request) (*http.Response, error) {
					agent := agents.Agent{Name: "active-agent", ID: "active-id", Kind: agents.KindHosted}
					switch req.Method + " " + req.URL.Path {
					case "GET " + agentCleanupPrefix:
						return acrTestHTTPReply(t, req, http.StatusOK, map[string]any{
							"data": []agents.Agent{agent}, "has_more": false,
						})
					case "GET " + agentCleanupPrefix + "/active-agent":
						return acrTestHTTPReply(t, req, http.StatusOK, agent)
					case "DELETE " + agentCleanupPrefix + "/active-agent":
						agentDeletes++
						return acrTestHTTPReply(t, req, http.StatusNoContent, nil)
					default:
						t.Fatalf("unexpected data-plane request: %s %s", req.Method, req.URL.Path)
						return nil, nil
					}
				})
			transport := p.armClientOptions.Transport
			var groupDeleteAttempted bool
			p.armClientOptions.Transport = acrTestTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "management.azure.com" && req.Method == http.MethodGet && strings.EqualFold(req.URL.Path, tt.path) {
					if tt.name == "resource lock on a later page" && req.URL.Query().Get("$skiptoken") == "" {
						return acrTestHTTPReply(t, req, http.StatusOK, map[string]any{
							"value":    []any{lock("/subscriptions/sub/resourceGroups/other", "ReadOnly")},
							"nextLink": "https://management.azure.com" + agentCleanupLocks + "?api-version=2020-05-01&$skiptoken=next",
						})
					}
					return acrTestHTTPReply(t, req, tt.status, tt.body)
				}
				if req.URL.Host == "management.azure.com" && req.Method == http.MethodDelete &&
					strings.EqualFold(req.URL.Path, agentCleanupGroupID) {
					groupDeleteAttempted = true
					if tt.deleteStatus != http.StatusOK {
						return acrTestHTTPReply(t, req, tt.deleteStatus, map[string]any{
							"error": map[string]string{"code": "DeletionBlocked", "message": "ARM refused infrastructure deletion"},
						})
					}
				}
				return transport.Do(req)
			})
			var messages []string
			_, err := p.Destroy(t.Context(), &azdext.ProvisioningDestroyOptions{Force: true}, func(message string) {
				messages = append(messages, message)
			})
			if tt.deleteStatus == http.StatusOK {
				require.NoError(t, err)
				assert.True(t, *groupDeleted)
			} else {
				require.ErrorContains(t, err, "ARM refused infrastructure deletion")
				assert.False(t, *groupDeleted)
			}
			assert.True(t, groupDeleteAttempted, "agent preflight must not change the existing infrastructure teardown")
			assert.Zero(t, agentDeletes, "the ARM preflight must prevent all irreversible agent deletes")
			assert.Contains(t, strings.Join(messages, "\n"), "Skipping automatic agent deletion:")
			assert.Contains(t, strings.Join(messages, "\n"), tt.warning)
		})
	}
}

func TestDestroyModelDeletionFailureLeavesAgentsUntouched(t *testing.T) {
	t.Parallel()
	p, groupDeleted := newAgentCleanupTestProvider(t, agentCleanupDeployment(agentCleanupProjectID, agentCleanupProjectID), nil)
	transport := p.armClientOptions.Transport
	p.armClientOptions.Transport = acrTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "management.azure.com" {
			switch req.Method + " " + strings.ToLower(req.URL.Path) {
			case "GET " + strings.ToLower(agentCleanupAccountID) + "/deployments":
				return acrTestHTTPReply(t, req, http.StatusOK, map[string]any{
					"value": []any{map[string]string{"name": "model"}},
				})
			case "DELETE " + strings.ToLower(agentCleanupAccountID) + "/deployments/model":
				return acrTestHTTPReply(t, req, http.StatusForbidden, map[string]any{
					"error": map[string]string{"code": "AuthorizationFailed", "message": "Cannot delete the model"},
				})
			}
		}
		return transport.Do(req)
	})
	_, err := p.Destroy(t.Context(), &azdext.ProvisioningDestroyOptions{Force: true}, func(string) {})
	require.ErrorContains(t, err, "Cannot delete the model")
	assert.False(t, *groupDeleted)
}

func TestDestroyDoesNotCleanAgentsWithoutMatchingDeployment(t *testing.T) {
	t.Parallel()
	otherProject := agentCleanupAccountID + "/projects/another-project"
	for _, tt := range []struct {
		name                 string
		outputID             string
		deployedID           string
		savedID              string
		existingProjectParam string
	}{
		{name: "existing project referenced only", outputID: agentCleanupProjectID, deployedID: otherProject},
		{name: "deployment used the existing-project template", outputID: agentCleanupProjectID,
			deployedID: agentCleanupProjectID, existingProjectParam: agentCleanupProjectID},
		{name: "environment selects another project", outputID: agentCleanupProjectID,
			deployedID: agentCleanupProjectID, savedID: otherProject},
		{name: "deployment selects project in another group",
			outputID: strings.Replace(agentCleanupProjectID, "rg-foundry", "rg-other", 1), deployedID: agentCleanupProjectID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			deployment := agentCleanupDeployment(tt.outputID, tt.deployedID)
			if tt.existingProjectParam != "" {
				deployment["parameters"] = map[string]any{
					"ProjectResourceId": map[string]string{"type": "String", "value": tt.existingProjectParam},
				}
			}
			p, groupDeleted := newAgentCleanupTestProvider(t, deployment, nil)
			p.synthesisEnv = map[string]string{"AZURE_AI_PROJECT_ID": tt.savedID}
			var messages []string
			_, err := p.Destroy(t.Context(), &azdext.ProvisioningDestroyOptions{Force: true}, func(message string) {
				messages = append(messages, message)
			})
			require.NoError(t, err)
			assert.True(t, *groupDeleted)
			assert.Contains(t, strings.Join(messages, "\n"), "Warning: Could not verify which Foundry project")
		})
	}
}

func TestDestroyRecoversFoundryDeploymentFromAnotherCheckout(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "false")
	const deploymentsPath = "/subscriptions/sub/providers/Microsoft.Resources/deployments"
	const original = "azd-foundry-test-12345678"
	const existing = "azd-foundry-test-87654321"
	const duplicate = "azd-foundry-test-abcdef01"
	const nextPage = "https://management.azure.com" + deploymentsPath + "?api-version=2022-09-01&$skiptoken=next"
	const registryID = agentCleanupGroupID +
		"/providers/Microsoft.ContainerRegistry/registries/testregistry"
	for _, tt := range []struct {
		name           string
		managedACR     bool
		ambiguous      bool
		wantAgentClean bool
	}{
		{name: "no registry", wantAgentClean: true},
		{name: "legacy managed registry", managedACR: true, wantAgentClean: true},
		{name: "multiple matching deployments", ambiguous: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			project := agentCleanupDeployment(agentCleanupProjectID, agentCleanupProjectID)
			if tt.managedACR {
				outputs, ok := project["outputs"].(map[string]any)
				require.True(t, ok, "fixture must include the deployment outputs")
				outputs["AZURE_CONTAINER_REGISTRY_RESOURCE_ID"] = map[string]string{
					"type": "String", "value": registryID,
				}
			}
			referenceOnly := agentCleanupDeployment(agentCleanupProjectID, agentCleanupAccountID+"/projects/existing")
			deployment := func(name, environment string, properties map[string]any) map[string]any {
				return map[string]any{
					"name": name, "id": deploymentsPath + "/" + name, "properties": properties,
					"tags": map[string]string{"azd-env-name": environment},
				}
			}
			var agentDeleted, originalRecordDeleted bool
			p, groupDeleted := newAgentCleanupTestProvider(t, nil, func(req *http.Request) (*http.Response, error) {
				require.True(t, tt.wantAgentClean, "an ambiguous deployment must not authorize data-plane calls")
				agent := agents.Agent{Name: "hosted", ID: "id-hosted", Kind: agents.KindHosted}
				switch req.Method + " " + req.URL.Path {
				case "GET " + agentCleanupPrefix:
					return acrTestHTTPReply(t, req, http.StatusOK, map[string]any{
						"data": []agents.Agent{agent}, "has_more": false,
					})
				case "GET " + agentCleanupPrefix + "/hosted":
					return acrTestHTTPReply(t, req, http.StatusOK, agent)
				case "DELETE " + agentCleanupPrefix + "/hosted":
					agentDeleted = true
					return acrTestHTTPReply(t, req, http.StatusNoContent, nil)
				default:
					t.Fatalf("unexpected data-plane request: %s %s", req.Method, req.URL.Path)
					return nil, nil
				}
			})
			p.projectPath = t.TempDir()
			require.NotEqual(t, original, p.deploymentName())
			p.synthesisEnv = map[string]string{"AZURE_AI_PROJECT_ID": agentCleanupProjectID}
			if tt.managedACR {
				p.synthesisEnv["AZURE_SUBSCRIPTION_ID"] = "sub"
				p.synthesisEnv["AZURE_CONTAINER_REGISTRY_RESOURCE_ID"] = registryID
				p.synthesisEnv["AZURE_CONTAINER_REGISTRY_ENDPOINT"] = "https://testregistry.azurecr.io"
			}
			localDeploymentPath := deploymentsPath + "/" + p.deploymentName()
			transport := p.armClientOptions.Transport
			p.armClientOptions.Transport = acrTestTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "management.azure.com" {
					return transport.Do(req)
				}
				switch req.Method + " " + req.URL.Path {
				case "GET " + localDeploymentPath, "DELETE " + localDeploymentPath:
					return acrTestHTTPReply(t, req, http.StatusNotFound, nil)
				case "GET " + deploymentsPath, "GET " + deploymentsPath + "/":
					if req.URL.Query().Get("$skiptoken") == "next" {
						return acrTestHTTPReply(t, req, http.StatusOK, map[string]any{
							"value": []any{deployment(original, "test", nil)},
						})
					}
					firstPage := []any{
						deployment("azd-foundry-test-87654320", "another", nil),
						deployment(existing, "test", nil),
					}
					if tt.ambiguous {
						firstPage = append(firstPage, deployment(duplicate, "test", nil))
					}
					return acrTestHTTPReply(t, req, http.StatusOK, map[string]any{
						"value":    firstPage,
						"nextLink": nextPage,
					})
				case "GET " + deploymentsPath + "/" + original, "GET " + deploymentsPath + "/" + duplicate:
					return acrTestHTTPReply(t, req, http.StatusOK, deployment(path.Base(req.URL.Path), "test", project))
				case "GET " + deploymentsPath + "/" + existing:
					return acrTestHTTPReply(t, req, http.StatusOK, deployment(existing, "test", referenceOnly))
				case "GET " + deploymentsPath + "/" + original + "/operations":
					require.True(t, tt.managedACR)
					return acrTestHTTPReply(t, req, http.StatusOK, map[string]any{"value": []any{map[string]any{
						"properties": map[string]any{
							"provisioningOperation": "Create", "provisioningState": "Succeeded",
							"targetResource": map[string]string{
								"id": registryID, "resourceType": "Microsoft.ContainerRegistry/registries",
							},
						},
					}}})
				case "GET " + agentCleanupProjectID:
					return acrTestHTTPReply(t, req, http.StatusOK, map[string]any{
						"id": agentCleanupProjectID, "identity": map[string]string{"principalId": "project-principal"},
						"properties": map[string]any{"endpoints": map[string]string{"AI Foundry API": agentCleanupEndpoint}},
					})
				case "DELETE " + deploymentsPath + "/" + original:
					require.True(t, *groupDeleted, "keep the deployment record until infrastructure is gone")
					originalRecordDeleted = true
					return acrTestHTTPReply(t, req, http.StatusNoContent, nil)
				default:
					return transport.Do(req)
				}
			})

			var messages []string
			_, err := p.Destroy(t.Context(), &azdext.ProvisioningDestroyOptions{Force: true}, func(message string) {
				messages = append(messages, message)
			})
			require.NoError(t, err)
			assert.True(t, *groupDeleted)
			assert.Equal(t, tt.wantAgentClean, agentDeleted)
			assert.Equal(t, tt.wantAgentClean, originalRecordDeleted)
			if tt.ambiguous {
				assert.Contains(t, strings.Join(messages, "\n"), "multiple Foundry deployments match")
			}
		})
	}
}

func TestDestroyReusedProjectKeepsAgentsAndPrintsManualCleanup(t *testing.T) {
	t.Parallel()
	p := &FoundryProvisioningProvider{brownfieldEndpoint: agentCleanupEndpoint, existingProjectReuseOnly: true}
	var messages []string
	_, err := p.Destroy(t.Context(), &azdext.ProvisioningDestroyOptions{Force: true}, func(message string) {
		messages = append(messages, message)
	})
	require.NoError(t, err)
	assert.Contains(t, strings.Join(messages, "\n"), `azd ai agent delete "<service-name>" --force`)
	assert.Contains(t, strings.Join(messages, "\n"), "Foundry portal")
}

func TestDestroyAgentInventoryFailurePrintsOnlyMatchingSavedIdentityIDs(t *testing.T) {
	t.Parallel()
	const matchingID = "7bdfb9d0-1128-41b1-9717-f143302316ac"
	const otherID = "c438019b-0d61-43f5-9fc1-8b1bcd30915c"
	p, groupDeleted := newAgentCleanupTestProvider(t, agentCleanupDeployment(agentCleanupProjectID, agentCleanupProjectID),
		func(request *http.Request) (*http.Response, error) {
			assert.Equal(t, http.MethodGet, request.Method)
			assert.Equal(t, agentCleanupPrefix, request.URL.Path)
			if request.URL.Query().Get("after") == "" {
				return acrTestHTTPReply(t, request, http.StatusOK, map[string]any{
					"data":     []agents.Agent{{Name: "first-agent", ID: "first-id", Kind: agents.KindHosted}},
					"has_more": true, "last_id": "page-two",
				})
			}
			return acrTestHTTPReply(t, request, http.StatusForbidden, nil)
		})
	p.synthesisEnv = map[string]string{
		"AGENT_FIRST_PROJECT_ENDPOINT":               agentCleanupEndpoint,
		"AGENT_FIRST_INSTANCE_IDENTITY_PRINCIPAL_ID": matchingID,
		"AGENT_FIRST_INSTANCE_IDENTITY_CLIENT_ID":    "unexpected saved value",
		"AGENT_OTHER_PROJECT_ENDPOINT":               "https://custom-domain.services.ai.azure.com/api/projects/other",
		"AGENT_OTHER_INSTANCE_IDENTITY_PRINCIPAL_ID": otherID,
	}
	var messages []string
	_, err := p.Destroy(t.Context(), &azdext.ProvisioningDestroyOptions{Force: true}, func(message string) {
		messages = append(messages, message)
	})
	require.NoError(t, err)
	assert.True(t, *groupDeleted)
	text := strings.Join(messages, "\n")
	assert.Contains(t, text, "Could not complete Foundry agent cleanup (HTTP 403)")
	assert.Contains(t, text, matchingID)
	assert.NotContains(t, text, otherID)
	assert.NotContains(t, text, "unexpected saved value")
}

func TestDestroyCancellationDuringAgentCleanupStopsTeardown(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p, groupDeleted := newAgentCleanupTestProvider(t, agentCleanupDeployment(agentCleanupProjectID, agentCleanupProjectID),
		func(request *http.Request) (*http.Response, error) {
			assert.Equal(t, http.MethodGet, request.Method)
			assert.Equal(t, agentCleanupPrefix, request.URL.Path)
			cancel()
			return nil, request.Context().Err()
		})
	_, err := p.Destroy(ctx, &azdext.ProvisioningDestroyOptions{Force: true}, func(string) {})
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, *groupDeleted)
}
