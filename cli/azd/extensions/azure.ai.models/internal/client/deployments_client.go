// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cognitiveservices/armcognitiveservices/v4"
)

// DefaultDeploymentPollInterval is how often a long-running deployment operation is polled.
const DefaultDeploymentPollInterval = 15 * time.Second

// ErrDeploymentNotFound is returned when a managed compute deployment does not exist.
var ErrDeploymentNotFound = errors.New("deployment not found")

// DeploymentsClient manages managed compute deployments of a single Foundry account through
// the Microsoft.CognitiveServices/accounts/managedComputeDeployments ARM resource.
type DeploymentsClient struct {
	client        *armcognitiveservices.ManagedComputeDeploymentsClient
	resourceGroup string
	accountName   string
	pollInterval  time.Duration
}

// NewDeploymentsClient creates a client bound to one Foundry account.
// options may be nil; tests use it to inject a fake transport.
func NewDeploymentsClient(
	subscriptionID, resourceGroup, accountName string,
	credential azcore.TokenCredential,
	options *arm.ClientOptions,
) (*DeploymentsClient, error) {
	if subscriptionID == "" || resourceGroup == "" || accountName == "" {
		return nil, errors.New("subscription, resource group and account name are required to manage deployments")
	}

	c, err := armcognitiveservices.NewManagedComputeDeploymentsClient(subscriptionID, credential, options)
	if err != nil {
		return nil, fmt.Errorf("failed to create managed compute deployments client: %w", err)
	}

	return &DeploymentsClient{
		client:        c,
		resourceGroup: resourceGroup,
		accountName:   accountName,
		pollInterval:  DefaultDeploymentPollInterval,
	}, nil
}

// SetPollInterval overrides how often long-running operations are polled.
func (c *DeploymentsClient) SetPollInterval(d time.Duration) {
	c.pollInterval = d
}

// CreateDeployment creates a managed compute deployment and waits until provisioning finishes.
func (c *DeploymentsClient) CreateDeployment(
	ctx context.Context, name string, deployment armcognitiveservices.ManagedComputeDeployment,
) (*armcognitiveservices.ManagedComputeDeployment, error) {
	poller, err := c.client.BeginCreateOrUpdate(ctx, c.resourceGroup, c.accountName, name, deployment, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to start deployment '%s': %w", name, err)
	}

	resp, err := poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: c.pollInterval})
	if err != nil {
		return nil, fmt.Errorf("deployment '%s' did not finish provisioning: %w", name, err)
	}

	return &resp.ManagedComputeDeployment, nil
}

// GetDeployment returns a managed compute deployment, or ErrDeploymentNotFound.
func (c *DeploymentsClient) GetDeployment(ctx context.Context, name string) (*armcognitiveservices.ManagedComputeDeployment, error) {
	resp, err := c.client.Get(ctx, c.resourceGroup, c.accountName, name, nil)
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("%w: '%s'", ErrDeploymentNotFound, name)
		}
		return nil, fmt.Errorf("failed to get deployment '%s': %w", name, err)
	}

	return &resp.ManagedComputeDeployment, nil
}

// ListDeployments returns every managed compute deployment in the account.
func (c *DeploymentsClient) ListDeployments(ctx context.Context) ([]*armcognitiveservices.ManagedComputeDeployment, error) {
	var result []*armcognitiveservices.ManagedComputeDeployment

	pager := c.client.NewListPager(c.resourceGroup, c.accountName, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list deployments: %w", err)
		}
		for _, d := range page.Value {
			if d != nil {
				result = append(result, d)
			}
		}
	}

	return result, nil
}

// DeleteDeployment deletes a managed compute deployment and waits for the deletion to finish.
// It returns ErrDeploymentNotFound when the deployment does not exist.
func (c *DeploymentsClient) DeleteDeployment(ctx context.Context, name string) error {
	poller, err := c.client.BeginDelete(ctx, c.resourceGroup, c.accountName, name, nil)
	if err != nil {
		if isNotFound(err) {
			return fmt.Errorf("%w: '%s'", ErrDeploymentNotFound, name)
		}
		return fmt.Errorf("failed to start deleting deployment '%s': %w", name, err)
	}

	if _, err := poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: c.pollInterval}); err != nil {
		return fmt.Errorf("failed to delete deployment '%s': %w", name, err)
	}

	return nil
}

func isNotFound(err error) bool {
	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound
}
