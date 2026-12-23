// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package provisioning

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"azure.ai.projects/internal/exterrors"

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
	hosted := agents.Agent{Name: "hosted", ID: "id-hosted", Kind: agents.KindHosted}
	workflow := agents.Agent{Name: "workflow", ID: "id-workflow", Kind: agents.KindWorkflow}
	voice := agents.Agent{Name: "voice", ID: "id-voice", Kind: agents.KindVoice}
	worker := agents.Agent{Name: "worker", ID: "id-worker", Kind: agents.KindHosted}
	custom := agents.Agent{Name: "custom", ID: "id-custom", Kind: agents.KindPrompt}
	shared := agents.Agent{Name: "shared", ID: "id-shared", Kind: agents.KindPrompt}
	missing := agents.Agent{Name: "missing", ID: "id-missing", Kind: agents.KindPrompt}
	legacy := agents.Agent{Name: "legacy", ID: "id-legacy", Kind: agents.KindPrompt}
	changed := agents.Agent{Name: "changed", ID: "id-changed", Kind: agents.KindHosted}
	firstPage := []agents.Agent{hosted, worker, shared}
	lastPage := []agents.Agent{workflow, custom, voice, missing, legacy, changed}
	hosted.Blueprint = &agents.Identity{ClientID: "unique-blueprint"}
	changed.ID = "id-replaced"
	workflow.Versions.Latest.InstanceIdentity = &agents.Identity{PrincipalID: instanceID}
	worker.Versions.Latest.DigitalWorkerType = agents.DigitalWorkerTypeM365
	custom.Versions.Latest.BlueprintReference = &agents.BlueprintReference{
		Type: "ManagedAgentIdentityBlueprint", BlueprintID: "shared-blueprint",
	}
	shared.Blueprint = &agents.Identity{ClientID: "SHARED-BLUEPRINT"}
	details := map[string]agents.Agent{
		hosted.Name: hosted, workflow.Name: workflow, voice.Name: voice, worker.Name: worker,
		custom.Name: custom, shared.Name: shared, missing.Name: missing, changed.Name: changed, legacy.Name: legacy,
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
	assert.Equal(t, []string{"voice", "hosted", "workflow", "missing", "legacy"}, deletes)
	text := strings.Join(messages, "\n")
	assert.Contains(t, text, `Skipped agent "worker": it is a Digital Worker`)
	assert.Contains(t, text, `Skipped agent "custom"`)
	assert.Contains(t, text, `Skipped agent "shared"`)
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

func TestDestroyReusedProjectKeepsAgentsAndPrintsManualCleanup(t *testing.T) {
	t.Parallel()
	p := &FoundryProvisioningProvider{brownfieldEndpoint: agentCleanupEndpoint, existingProjectReuseOnly: true}
	var messages []string
	_, err := p.Destroy(t.Context(), &azdext.ProvisioningDestroyOptions{Force: true}, func(message string) {
		messages = append(messages, message)
	})
	require.NoError(t, err)
	assert.Contains(t, strings.Join(messages, "\n"), `azd ai agent delete "<name>" --force`)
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
