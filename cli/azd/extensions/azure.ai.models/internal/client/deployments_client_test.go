// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package client

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cognitiveservices/armcognitiveservices/v4"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cognitiveservices/armcognitiveservices/v4/fake"
)

const (
	testSubscription  = "00000000-0000-0000-0000-000000000000"
	testResourceGroup = "rg-example"
	testAccount       = "example-account"
)

func newFakeDeploymentsClient(t *testing.T, srv *fake.ManagedComputeDeploymentsServer) *DeploymentsClient {
	t.Helper()
	c, err := NewDeploymentsClient(testSubscription, testResourceGroup, testAccount, &azfake.TokenCredential{},
		&arm.ClientOptions{
			Transport: fake.NewManagedComputeDeploymentsServerTransport(srv)})
	if err != nil {
		t.Fatalf("NewDeploymentsClient() error = %v", err)
	}
	c.SetPollInterval(time.Millisecond)
	return c
}

func TestNewDeploymentsClient_RequiresScope(t *testing.T) {
	tests := []struct {
		name                         string
		subscription, group, account string
	}{
		{name: "missing subscription", group: testResourceGroup, account: testAccount},
		{name: "missing resource group", subscription: testSubscription, account: testAccount},
		{name: "missing account", subscription: testSubscription, group: testResourceGroup},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NewDeploymentsClient(tt.subscription, tt.group, tt.account, &azfake.TokenCredential{}, nil); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestDeploymentsClient_CreateDeploymentWaitsForProvisioning(t *testing.T) {
	var gotGroup, gotAccount, gotName string
	var gotBody armcognitiveservices.ManagedComputeDeployment

	srv := &fake.ManagedComputeDeploymentsServer{
		BeginCreateOrUpdate: func(
			_ context.Context, resourceGroupName, accountName, deploymentName string,
			resource armcognitiveservices.ManagedComputeDeployment,
			_ *armcognitiveservices.ManagedComputeDeploymentsClientBeginCreateOrUpdateOptions,
		) (resp azfake.PollerResponder[armcognitiveservices.ManagedComputeDeploymentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
			gotGroup, gotAccount, gotName, gotBody = resourceGroupName, accountName, deploymentName, resource
			resp.AddNonTerminalResponse(http.StatusCreated, nil)
			resp.AddNonTerminalResponse(http.StatusOK, nil)
			result := resource
			result.Name = new(deploymentName)
			result.Properties.ProvisioningState = to.Ptr(armcognitiveservices.ProvisioningStateSucceeded)
			resp.SetTerminalResponse(http.StatusOK,
				armcognitiveservices.ManagedComputeDeploymentsClientCreateOrUpdateResponse{ManagedComputeDeployment: result}, nil)
			return
		},
	}

	c := newFakeDeploymentsClient(t, srv)
	body := armcognitiveservices.ManagedComputeDeployment{
		SKU: &armcognitiveservices.SKU{Name: new("GlobalManagedCompute"), Capacity: to.Ptr[int32](1)},
		Properties: &armcognitiveservices.ManagedComputeDeploymentProperties{
			Model:              new("azureml://registries/example/models/my-model/versions/1"),
			DeploymentTemplate: new("azureml://registries/example/deploymenttemplates/example-template/labels/latest"),
			AcceleratorType:    new("A100_80GB"),
		},
	}

	got, err := c.CreateDeployment(t.Context(), "my-deployment", body)
	if err != nil {
		t.Fatalf("CreateDeployment() error = %v", err)
	}
	if gotGroup != testResourceGroup || gotAccount != testAccount || gotName != "my-deployment" {
		t.Errorf("request scope = (%s, %s, %s)", gotGroup, gotAccount, gotName)
	}
	if *gotBody.Properties.DeploymentTemplate != *body.Properties.DeploymentTemplate ||
		*gotBody.Properties.AcceleratorType != "A100_80GB" || *gotBody.SKU.Capacity != 1 {
		t.Errorf("request body was not sent as built: %+v", gotBody.Properties)
	}
	if got.Properties == nil || got.Properties.ProvisioningState == nil ||
		*got.Properties.ProvisioningState != armcognitiveservices.ProvisioningStateSucceeded {
		t.Errorf("CreateDeployment() did not return the provisioned deployment: %+v", got)
	}
}

func TestDeploymentsClient_CreateDeploymentFailure(t *testing.T) {
	srv := &fake.ManagedComputeDeploymentsServer{
		BeginCreateOrUpdate: func(
			_ context.Context, _, _, _ string, _ armcognitiveservices.ManagedComputeDeployment,
			_ *armcognitiveservices.ManagedComputeDeploymentsClientBeginCreateOrUpdateOptions,
		) (resp azfake.PollerResponder[armcognitiveservices.ManagedComputeDeploymentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
			resp.AddNonTerminalResponse(http.StatusCreated, nil)
			resp.SetTerminalError(http.StatusConflict, "InsufficientQuota")
			return
		},
	}

	c := newFakeDeploymentsClient(t, srv)
	_, err := c.CreateDeployment(t.Context(), "my-deployment", armcognitiveservices.ManagedComputeDeployment{
		Properties: &armcognitiveservices.ManagedComputeDeploymentProperties{Model: new("m")},
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	var respErr *azcore.ResponseError
	if !errors.As(err, &respErr) || respErr.ErrorCode != "InsufficientQuota" {
		t.Errorf("error does not carry the service error code: %v", err)
	}
}

func TestDeploymentsClient_GetDeploymentNotFound(t *testing.T) {
	srv := &fake.ManagedComputeDeploymentsServer{
		Get: func(
			_ context.Context, _, _, _ string, _ *armcognitiveservices.ManagedComputeDeploymentsClientGetOptions,
		) (resp azfake.Responder[armcognitiveservices.ManagedComputeDeploymentsClientGetResponse], errResp azfake.ErrorResponder) {
			errResp.SetResponseError(http.StatusNotFound, "NotFound")
			return
		},
	}

	_, err := newFakeDeploymentsClient(t, srv).GetDeployment(t.Context(), "missing")
	if !errors.Is(err, ErrDeploymentNotFound) {
		t.Errorf("GetDeployment() error = %v, want ErrDeploymentNotFound", err)
	}
}

func TestDeploymentsClient_GetDeploymentOtherError(t *testing.T) {
	srv := &fake.ManagedComputeDeploymentsServer{
		Get: func(
			_ context.Context, _, _, _ string, _ *armcognitiveservices.ManagedComputeDeploymentsClientGetOptions,
		) (resp azfake.Responder[armcognitiveservices.ManagedComputeDeploymentsClientGetResponse], errResp azfake.ErrorResponder) {
			errResp.SetResponseError(http.StatusForbidden, "AuthorizationFailed")
			return
		},
	}

	_, err := newFakeDeploymentsClient(t, srv).GetDeployment(t.Context(), "d")
	if err == nil || errors.Is(err, ErrDeploymentNotFound) {
		t.Errorf("GetDeployment() error = %v, want a non-404 error", err)
	}
}

func TestDeploymentsClient_ListDeploymentsFollowsPages(t *testing.T) {
	srv := &fake.ManagedComputeDeploymentsServer{
		NewListPager: func(
			_, _ string, _ *armcognitiveservices.ManagedComputeDeploymentsClientListOptions,
		) (resp azfake.PagerResponder[armcognitiveservices.ManagedComputeDeploymentsClientListResponse]) {
			resp.AddPage(http.StatusOK, armcognitiveservices.ManagedComputeDeploymentsClientListResponse{
				Value: []*armcognitiveservices.ManagedComputeDeployment{{Name: new("a")}, nil},
			}, nil)
			resp.AddPage(http.StatusOK, armcognitiveservices.ManagedComputeDeploymentsClientListResponse{
				Value: []*armcognitiveservices.ManagedComputeDeployment{{Name: new("b")}},
			}, nil)
			return
		},
	}

	got, err := newFakeDeploymentsClient(t, srv).ListDeployments(t.Context())
	if err != nil {
		t.Fatalf("ListDeployments() error = %v", err)
	}
	if len(got) != 2 || *got[0].Name != "a" || *got[1].Name != "b" {
		t.Errorf("ListDeployments() = %v, want deployments a and b", got)
	}
}

func TestDeploymentsClient_DeleteDeployment(t *testing.T) {
	var gotName string
	srv := &fake.ManagedComputeDeploymentsServer{
		BeginDelete: func(
			_ context.Context, _, _, deploymentName string, _ *armcognitiveservices.ManagedComputeDeploymentsClientBeginDeleteOptions,
		) (resp azfake.PollerResponder[armcognitiveservices.ManagedComputeDeploymentsClientDeleteResponse], errResp azfake.ErrorResponder) {
			gotName = deploymentName
			resp.AddNonTerminalResponse(http.StatusAccepted, nil)
			resp.SetTerminalResponse(http.StatusNoContent, armcognitiveservices.ManagedComputeDeploymentsClientDeleteResponse{}, nil)
			return
		},
	}

	if err := newFakeDeploymentsClient(t, srv).DeleteDeployment(t.Context(), "my-deployment"); err != nil {
		t.Fatalf("DeleteDeployment() error = %v", err)
	}
	if gotName != "my-deployment" {
		t.Errorf("deleted %q, want my-deployment", gotName)
	}
}

func TestDeploymentsClient_DeleteDeploymentNotFound(t *testing.T) {
	srv := &fake.ManagedComputeDeploymentsServer{
		BeginDelete: func(
			_ context.Context, _, _, _ string, _ *armcognitiveservices.ManagedComputeDeploymentsClientBeginDeleteOptions,
		) (resp azfake.PollerResponder[armcognitiveservices.ManagedComputeDeploymentsClientDeleteResponse], errResp azfake.ErrorResponder) {
			errResp.SetResponseError(http.StatusNotFound, "NotFound")
			return
		},
	}

	err := newFakeDeploymentsClient(t, srv).DeleteDeployment(t.Context(), "missing")
	if !errors.Is(err, ErrDeploymentNotFound) {
		t.Errorf("DeleteDeployment() error = %v, want ErrDeploymentNotFound", err)
	}
}
