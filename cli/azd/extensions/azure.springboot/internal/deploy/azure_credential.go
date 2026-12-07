// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package deploy

import (
	"azurespringboot/internal/exterrors"
	"context"
	"fmt"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

func lookupUserAccessTenant(
	ctx context.Context,
	client *azdext.AzdClient,
	subscriptionID string,
) (string, error) {
	tenant, err := client.Account().LookupTenant(ctx, &azdext.LookupTenantRequest{
		SubscriptionId: subscriptionID,
	})
	if err != nil {
		return "", fmt.Errorf(
			"looking up the user access tenant for the selected subscription: %w", exterrors.NonDisclosureError(err),
		)
	}
	userTenantID := strings.TrimSpace(tenant.GetTenantId())
	if userTenantID == "" {
		return "", exterrors.Validation(
			"missing_user_access_tenant",
			"azd did not return a user access tenant for the selected subscription",
			"run azd auth login for an account that can access the subscription",
		)
	}
	return userTenantID, nil
}

func CredentialForSubscription(
	ctx context.Context,
	client *azdext.AzdClient,
	subscriptionID string,
) (azcore.TokenCredential, error) {
	userTenantID, err := lookupUserAccessTenant(ctx, client, subscriptionID)
	if err != nil {
		return nil, err
	}
	credential, err := azidentity.NewAzureDeveloperCLICredential(
		&azidentity.AzureDeveloperCLICredentialOptions{
			TenantID:                   userTenantID,
			AdditionallyAllowedTenants: []string{"*"},
		},
	)
	if err != nil {
		return nil, fmt.Errorf("creating the azd Azure credential: %w", exterrors.NonDisclosureError(err))
	}
	return credential, nil
}
