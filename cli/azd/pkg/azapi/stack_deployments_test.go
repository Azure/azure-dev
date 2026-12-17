// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package azapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"
	"github.com/azure/azure-dev/cli/azd/pkg/azure"
	"github.com/azure/azure-dev/cli/azd/pkg/cloud"
	"github.com/azure/azure-dev/cli/azd/pkg/config"
	"github.com/azure/azure-dev/cli/azd/pkg/convert"
	"github.com/azure/azure-dev/cli/azd/test/mocks"
	"github.com/stretchr/testify/require"
)

func TestStackDeployToSubscriptionPollingRecovery(t *testing.T) {
	tests := []struct {
		name             string
		pollStatus       int
		pollCode         string
		states           []string
		advance          time.Duration
		stale            bool
		missingTimestamp bool
		wantError        string
	}{
		{name: "failed operation status then succeeded", pollStatus: 200, states: []string{"succeeded"}},
		{name: "polling 404 then succeeded", pollStatus: 404, states: []string{"succeeded"}},
		{name: "temporarily missing stack", pollStatus: 404, states: []string{"404", "succeeded"}},
		{name: "deployment still running", pollStatus: 200, states: []string{"deploying", "succeeded"}},
		{name: "stack failed", pollStatus: 200, states: []string{"failed"}, wantError: "InvalidTemplate: Invalid resource"},
		{name: "stack canceled", pollStatus: 200, states: []string{"canceled"}, wantError: "Original polling failure"},
		{name: "stale success", pollStatus: 200, states: []string{"succeeded"},
			stale: true, wantError: "Original polling failure"},
		{name: "missing freshness metadata", pollStatus: 200, states: []string{"succeeded"},
			missingTimestamp: true, wantError: "Original polling failure"},
		{name: "forbidden GET", pollStatus: 200, states: []string{"403"}, wantError: "Original polling failure"},
		{name: "404 grace period expired", pollStatus: 200, states: []string{"404"},
			advance: 2 * time.Minute, wantError: "Original polling failure"},
		{name: "reconciliation time limit", pollStatus: 200, states: []string{"deploying"},
			advance: 10 * time.Minute, wantError: "Original polling failure"},
		{name: "unrelated polling error", pollStatus: 403, pollCode: "AuthorizationFailed",
			wantError: "Original polling failure"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtx := mocks.NewMockContext(t.Context())
			mockCtx.Clock.Set(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
			mockCtx.ArmClientOptions.Retry.MaxRetries = -1
			d := NewStackDeployments(mockCtx.SubscriptionCredentialProvider, mockCtx.ArmClientOptions,
				newStdDeployments(mockCtx), cloud.AzurePublic(), mockCtx.Clock)
			code := tt.pollCode
			if code == "" {
				code = "ResourceNotFound"
			}
			stackBody := func(state string) json.RawMessage {
				modifiedAt := mockCtx.Clock.Now()
				if tt.stale {
					modifiedAt = modifiedAt.Add(-time.Hour)
				}
				body := map[string]any{
					"id":   "/subscriptions/SUB/providers/Microsoft.Resources/deploymentStacks/stack",
					"name": "stack", "type": "Microsoft.Resources/deploymentStacks",
					"properties": map[string]any{
						"provisioningState": state,
						"deploymentId":      "/subscriptions/SUB/providers/Microsoft.Resources/deployments/inner",
						"error": map[string]any{
							"code": "DeploymentFailed", "message": "Stack deployment failed",
							"details": []any{map[string]any{"code": "InvalidTemplate", "message": "Invalid resource"}},
						},
					},
				}
				if !tt.missingTimestamp {
					body["systemData"] = map[string]any{"lastModifiedAt": modifiedAt.Format(time.RFC3339Nano)}
				}
				raw, err := json.Marshal(body)
				require.NoError(t, err)
				return raw
			}
			mockCtx.HttpClient.When(func(req *http.Request) bool {
				return req.Method == http.MethodPost && strings.Contains(req.URL.Path, "calculateTemplateHash")
			}).RespondFn(func(req *http.Request) (*http.Response, error) {
				return mocks.CreateHttpResponseWithBody(req, http.StatusOK, map[string]string{"templateHash": "hash"})
			})
			mockCtx.HttpClient.When(func(req *http.Request) bool {
				return req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/deploymentStacks/")
			}).RespondFn(func(req *http.Request) (*http.Response, error) {
				response, err := mocks.CreateHttpResponseWithBody(req, http.StatusCreated, stackBody("creating"))
				if err == nil {
					response.Header.Set("Azure-AsyncOperation", "https://management.azure.com/operations/stack")
				}
				return response, err
			})
			mockCtx.HttpClient.When(func(req *http.Request) bool {
				return req.URL.Path == "/operations/stack"
			}).RespondFn(func(req *http.Request) (*http.Response, error) {
				return mocks.CreateHttpResponseWithBody(req, tt.pollStatus, map[string]any{
					"status": "Failed",
					"error":  map[string]string{"code": code, "message": "Original polling failure"},
				})
			})
			getCalls := 0
			mockCtx.HttpClient.When(func(req *http.Request) bool {
				return req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/deploymentStacks/")
			}).RespondFn(func(req *http.Request) (*http.Response, error) {
				require.NotEmpty(t, tt.states, "unexpected recovery request")
				state := tt.states[min(getCalls, len(tt.states)-1)]
				getCalls++
				mockCtx.Clock.Add(tt.advance)
				switch state {
				case "404":
					return mocks.CreateHttpResponseWithBody(req, http.StatusNotFound, map[string]any{
						"error": map[string]string{"code": "ResourceNotFound", "message": "Stack not visible"},
					})
				case "403":
					return mocks.CreateHttpResponseWithBody(req, http.StatusForbidden, map[string]any{
						"error": map[string]string{"code": "AuthorizationFailed", "message": "Access denied"},
					})
				default:
					return mocks.CreateHttpResponseWithBody(req, http.StatusOK, stackBody(state))
				}
			})
			deployment, err := d.DeployToSubscription(t.Context(), "SUB", "eastus", "stack",
				azure.RawArmTemplate(json.RawMessage(`{"resources":[]}`)), nil, nil, nil)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				require.Nil(t, deployment)
				require.Equal(t, len(tt.states), getCalls)
			} else {
				require.NoError(t, err)
				require.Equal(t, DeploymentProvisioningStateSucceeded, deployment.ProvisioningState)
				require.Equal(t, "/subscriptions/SUB/providers/Microsoft.Resources/deployments/inner",
					deployment.DeploymentId)
				require.Equal(t, len(tt.states)+1, getCalls, "read the deployment through the existing retrieval path")
			}
		})
	}
}

func TestReconcileSubscriptionStackCancellation(t *testing.T) {
	mockCtx := mocks.NewMockContext(t.Context())
	d := NewStackDeployments(mockCtx.SubscriptionCredentialProvider, mockCtx.ArmClientOptions,
		nil, cloud.AzurePublic(), mockCtx.Clock)
	client, err := d.createClient(t.Context(), "SUB")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	mockCtx.HttpClient.When(func(req *http.Request) bool {
		return req.Method == http.MethodGet
	}).RespondFn(func(req *http.Request) (*http.Response, error) {
		cancel()
		return mocks.CreateHttpResponseWithBody(req, http.StatusOK, json.RawMessage(
			`{"properties":{"provisioningState":"deploying"},"systemData":{"lastModifiedAt":"2026-12-01T00:00:00Z"}}`))
	})
	err = d.reconcileSubscriptionStack(ctx, client, "stack", mockCtx.Clock.Now(),
		&azcore.ResponseError{ErrorCode: "ResourceNotFound", StatusCode: http.StatusNotFound})
	require.ErrorIs(t, err, context.Canceled)

	originalErr := errors.New("connection failed")
	require.ErrorIs(t, d.reconcileSubscriptionStack(t.Context(), client, "stack", mockCtx.Clock.Now(),
		originalErr), originalErr)
}

func TestLogStackPollingError(t *testing.T) {
	var logs bytes.Buffer
	writer := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(writer) })
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		"https://username:password@management.azure.com/operations/stack?secret=hidden", nil)
	require.NoError(t, err)
	logStackPollingError(&azcore.ResponseError{
		ErrorCode: "ResourceNotFound", StatusCode: http.StatusNotFound,
		RawResponse: &http.Response{
			Request: request,
			Header:  http.Header{"X-Ms-Correlation-Request-Id": []string{"correlation-id"}},
		},
	})
	require.Contains(t, logs.String(), `method="GET" url="https://management.azure.com/operations/stack"`)
	require.Contains(t, logs.String(), `status=404 code="ResourceNotFound" correlationId="correlation-id"`)
	for _, secret := range []string{"username", "password", "secret", "hidden"} {
		require.NotContains(t, logs.String(), secret)
	}
	logStackPollingError(&azcore.ResponseError{ErrorCode: "ResourceNotFound"})
	logStackPollingError(errors.New("not a response error"))
}

func TestDeploymentStackDefaultActions(t *testing.T) {
	encoded, err := json.Marshal(defaultDeploymentStackOptions.ActionOnUnmanage)
	require.NoError(t, err)
	require.JSONEq(t, `{"managementGroups":"delete","resourceGroups":"delete","resources":"delete"}`, string(encoded))
}

func Test_ParseDeploymentStackOptions(t *testing.T) {
	t.Run("nil", func(t *testing.T) {
		actual, err := parseDeploymentStackOptions(nil)

		require.NoError(t, err)
		require.Equal(t, defaultDeploymentStackOptions, actual)
	})

	t.Run("empty deployment stack options", func(t *testing.T) {
		// Options does not contain a 'deploymentStacks' key.
		infraOptions := map[string]any{}
		actual, err := parseDeploymentStackOptions(infraOptions)

		require.NoError(t, err)
		require.Equal(t, defaultDeploymentStackOptions, actual)
	})

	t.Run("invalid deployment stack options", func(t *testing.T) {
		config := config.NewConfig(nil)
		err := config.Set(deploymentStacksConfigKey, "invalid")
		require.NoError(t, err)

		actual, err := parseDeploymentStackOptions(config.Raw())
		require.Error(t, err)
		require.Nil(t, actual)
	})

	t.Run("override action on unmanage", func(t *testing.T) {
		customOptions := &deploymentStackOptions{
			ActionOnUnmanage: &armdeploymentstacks.ActionOnUnmanage{
				ManagementGroups: new(armdeploymentstacks.UnmanageActionManagementGroupModeDetach),
				ResourceGroups:   new(armdeploymentstacks.UnmanageActionResourceGroupModeDetach),
				Resources:        new(armdeploymentstacks.UnmanageActionResourceModeDetach),
			},
		}

		deploymentStacksMap, err := convert.ToMap(customOptions)
		require.NoError(t, err)

		config := config.NewConfig(nil)
		err = config.Set(deploymentStacksConfigKey, deploymentStacksMap)
		require.NoError(t, err)

		actual, err := parseDeploymentStackOptions(config.Raw())
		require.NoError(t, err)
		require.Equal(t, defaultDeploymentStackOptions.BypassStackOutOfSyncError, actual.BypassStackOutOfSyncError)
		require.Equal(t, customOptions.ActionOnUnmanage, actual.ActionOnUnmanage)
		require.Equal(t, defaultDeploymentStackOptions.DenySettings, actual.DenySettings)
	})

	t.Run("override deny settings", func(t *testing.T) {
		customOptions := &deploymentStackOptions{
			DenySettings: &armdeploymentstacks.DenySettings{
				Mode:               to.Ptr(armdeploymentstacks.DenySettingsModeDenyDelete),
				ApplyToChildScopes: new(true),
				ExcludedPrincipals: []*string{
					new("principal1"),
					new("principal2"),
				},
			},
		}

		deploymentStacksMap, err := convert.ToMap(customOptions)
		require.NoError(t, err)

		config := config.NewConfig(nil)
		err = config.Set(deploymentStacksConfigKey, deploymentStacksMap)
		require.NoError(t, err)

		actual, err := parseDeploymentStackOptions(config.Raw())
		require.NoError(t, err)
		require.Equal(t, defaultDeploymentStackOptions.BypassStackOutOfSyncError, actual.BypassStackOutOfSyncError)
		require.Equal(t, defaultDeploymentStackOptions.ActionOnUnmanage, actual.ActionOnUnmanage)
		require.Equal(t, customOptions.DenySettings, actual.DenySettings)
	})

	t.Run("override all settings", func(t *testing.T) {
		customOptions := &deploymentStackOptions{
			BypassStackOutOfSyncError: new(true),
			ActionOnUnmanage: &armdeploymentstacks.ActionOnUnmanage{
				ManagementGroups: new(armdeploymentstacks.UnmanageActionManagementGroupModeDetach),
				ResourceGroups:   new(armdeploymentstacks.UnmanageActionResourceGroupModeDetach),
				Resources:        new(armdeploymentstacks.UnmanageActionResourceModeDetach),
			},
			DenySettings: &armdeploymentstacks.DenySettings{
				Mode:               to.Ptr(armdeploymentstacks.DenySettingsModeDenyDelete),
				ApplyToChildScopes: new(true),
				ExcludedPrincipals: []*string{
					new("principal1"),
					new("principal2"),
				},
			},
		}

		deploymentStacksMap, err := convert.ToMap(customOptions)
		require.NoError(t, err)

		config := config.NewConfig(nil)
		err = config.Set(deploymentStacksConfigKey, deploymentStacksMap)
		require.NoError(t, err)

		actual, err := parseDeploymentStackOptions(config.Raw())
		require.NoError(t, err)
		require.Equal(t, customOptions.BypassStackOutOfSyncError, actual.BypassStackOutOfSyncError)
		require.Equal(t, customOptions.ActionOnUnmanage, actual.ActionOnUnmanage)
		require.Equal(t, customOptions.DenySettings, actual.DenySettings)
	})

	t.Run("override bypass stack out of sync error from OS env var", func(t *testing.T) {
		t.Run("valid", func(t *testing.T) {
			err := os.Setenv(bypassOutOfSyncErrorEnvVarName, "true")
			require.NoError(t, err)

			config := config.NewConfig(nil)
			actual, err := parseDeploymentStackOptions(config.Raw())
			require.NoError(t, err)
			require.True(t, *actual.BypassStackOutOfSyncError)
			require.Equal(t, defaultDeploymentStackOptions.ActionOnUnmanage, actual.ActionOnUnmanage)
			require.Equal(t, defaultDeploymentStackOptions.DenySettings, actual.DenySettings)
		})
		t.Run("invalid", func(t *testing.T) {
			err := os.Setenv(bypassOutOfSyncErrorEnvVarName, "invalid")
			require.NoError(t, err)

			config := config.NewConfig(nil)
			actual, err := parseDeploymentStackOptions(config.Raw())
			require.NoError(t, err)
			require.Equal(t, defaultDeploymentStackOptions.BypassStackOutOfSyncError, actual.BypassStackOutOfSyncError)
			require.Equal(t, defaultDeploymentStackOptions.ActionOnUnmanage, actual.ActionOnUnmanage)
			require.Equal(t, defaultDeploymentStackOptions.DenySettings, actual.DenySettings)
		})
	})
}
