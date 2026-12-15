// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package deploy

import (
	"azurespringboot/internal/exterrors"
	"azurespringboot/internal/springmodel"
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

type DeveloperIdentity struct {
	ObjectID           string
	UserAccessTenantID string
}

type DeveloperIdentityResolver interface {
	Resolve(context.Context, string) (*DeveloperIdentity, error)
}

type azureDeveloperIdentityResolver struct {
	client *azdext.AzdClient
}

func NewDeveloperIdentityResolver(client *azdext.AzdClient) DeveloperIdentityResolver {
	return &azureDeveloperIdentityResolver{client: client}
}

func (r *azureDeveloperIdentityResolver) Resolve(
	ctx context.Context,
	subscriptionID string,
) (*DeveloperIdentity, error) {
	principal, err := r.client.Account().GetCurrentPrincipal(ctx, &azdext.GetCurrentPrincipalRequest{
		SubscriptionId: subscriptionID,
	})
	if err != nil {
		return nil, fmt.Errorf("resolving the current developer principal: %w", exterrors.NonDisclosureError(err))
	}
	if principal.GetPrincipalType() != azdext.PrincipalType_PRINCIPAL_TYPE_USER {
		return nil, exterrors.Validation(
			"managed_identity_requires_developer_user",
			"managedidentity database setup requires the current azd principal to be a user",
			"run azd auth login with a User account that can provision the selected subscription",
		)
	}
	objectID := strings.TrimSpace(principal.GetObjectId())
	if !ValidAdministratorObjectID(objectID) {
		return nil, exterrors.Validation(
			"missing_developer_object_id",
			"azd did not return the current developer object ID in the subscription tenant",
			"run azd auth login again and verify access to the selected subscription",
		)
	}

	userTenantID, err := lookupUserAccessTenant(ctx, r.client, subscriptionID)
	if err != nil {
		return nil, err
	}

	return &DeveloperIdentity{
		ObjectID:           objectID,
		UserAccessTenantID: userTenantID,
	}, nil
}

func ValidAdministratorObjectID(value string) bool {
	return springmodel.DatabasePrincipalIDPattern.MatchString(value) && value != "00000000-0000-0000-0000-000000000000"
}

func ValidAdministratorName(value string) bool {
	if strings.TrimSpace(value) == "" || len(value) > 256 {
		return false
	}
	return !strings.ContainsFunc(value, func(char rune) bool {
		return char == 0 || unicode.IsControl(char)
	})
}
