// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package deploy

import (
	"azurespringboot/internal/exterrors"
	"azurespringboot/internal/springmodel"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/appcontainers/armappcontainers/v3"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

type DeploymentOutputVerifier interface {
	Read(context.Context, map[string]string) (*DeploymentBinding, error)
	Verify(context.Context, springmodel.ResolvedDatabase, map[string]string) (*DeploymentBinding, error)
}

type azureDeploymentOutputVerifier struct {
	client *azdext.AzdClient
}

type CurrentDeploymentOutput struct {
	Type  string `json:"type"`
	Value any    `json:"value"`
}

type CurrentDeploymentOutputs map[string]CurrentDeploymentOutput

func NewDeploymentOutputVerifier(client *azdext.AzdClient) DeploymentOutputVerifier {
	return &azureDeploymentOutputVerifier{client: client}
}

func (v *azureDeploymentOutputVerifier) Read(
	ctx context.Context, values map[string]string,
) (*DeploymentBinding, error) {
	return readDeploymentBinding(ctx, v.client, values["AZURE_ENV_NAME"], values)
}

func (v *azureDeploymentOutputVerifier) Verify(
	ctx context.Context,
	database springmodel.ResolvedDatabase,
	values map[string]string,
) (*DeploymentBinding, error) {
	binding, present := ctx.Value(DeploymentBindingKey{}).(*DeploymentBinding)
	if !present {
		var err error
		binding, err = v.Read(ctx, values)
		if err != nil {
			return nil, err
		}
	}
	if binding != nil && binding.Values[springmodel.ContainerAppIDEnv] == "" &&
		database.AppIdentity != nil && database.AppIdentity.Type == springmodel.DatabaseAppIdentityTypeSystemAssigned {
		for serviceName, app := range binding.Apps {
			if app != nil && app.ID != nil && strings.EqualFold(*app.ID, database.AppIdentity.ResourceID) {
				selected := *binding
				selected.App = app
				selected.Values = maps.Clone(binding.Values)
				selected.Values[springmodel.ContainerAppIDEnv] = *app.ID
				if err := bindServiceDatabaseOutputs(serviceName, &selected); err != nil {
					return nil, err
				}
				if err := bindServiceIdentityOutputs(serviceName, app, &selected); err != nil {
					return nil, err
				}
				binding = &selected
				break
			}
		}
	}
	if err := ValidateProvisionedBindings(database, binding.Values); err != nil {
		return nil, err
	}
	required := []string{
		database.ServerResourceID,
		database.ServerResourceID + "/databases/" + database.Name,
		binding.Values[springmodel.ContainerAppIDEnv],
	}
	if database.AppIdentity != nil {
		if database.AppIdentity.Type == springmodel.DatabaseAppIdentityTypeUserAssigned {
			required = append(required, database.AppIdentity.ResourceID)
		}
	}
	if envID := strings.TrimSpace(binding.Values["CONTAINER_APP_ENVIRONMENT_ID"]); envID != "" {
		required = append(required, envID)
	}
	for _, resourceID := range required {
		if err := binding.RequireResource(resourceID); err != nil {
			return nil, err
		}
	}
	return binding, nil
}

func decodeDeploymentOutputs(raw any) (CurrentDeploymentOutputs, error) {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("encoding current root deployment outputs: %w", err)
	}
	var document CurrentDeploymentOutputs
	if err := json.Unmarshal(encoded, &document); err != nil {
		return nil, fmt.Errorf("decoding current root deployment outputs: %w", err)
	}
	return document, nil
}

func FindDeploymentOutput(
	outputs CurrentDeploymentOutputs,
	expectedName string,
) (CurrentDeploymentOutput, bool, error) {
	var matched CurrentDeploymentOutput
	found := false
	for name, output := range outputs {
		if !strings.EqualFold(name, expectedName) {
			continue
		}
		if found {
			return CurrentDeploymentOutput{}, false, exterrors.Validation(
				"ambiguous_current_deployment_output",
				fmt.Sprintf("current root deployment emitted multiple outputs matching %s", expectedName),
				"restore the authored root Bicep output contract and rerun azd provision",
			)
		}
		matched = output
		found = true
	}
	return matched, found, nil
}

// HasSystemAssignedIdentity reports whether identity enables system-assigned managed identity.
func HasSystemAssignedIdentity(identity *armappcontainers.ManagedServiceIdentity) bool {
	if identity == nil || identity.Type == nil {
		return false
	}
	return *identity.Type == armappcontainers.ManagedServiceIdentityTypeSystemAssigned ||
		*identity.Type == armappcontainers.ManagedServiceIdentityTypeSystemAssignedUserAssigned
}

// ValidateProvisionedBindings verifies persisted/bound server, database, and identity outputs.
func ValidateProvisionedBindings(database springmodel.ResolvedDatabase, values map[string]string) error {
	serverID := strings.TrimSpace(values[springmodel.PostgresServerIDEnv])
	if serverID == "" || !strings.EqualFold(serverID, database.ServerResourceID) {
		return exterrors.Validation(
			"mismatched_postgres_binding",
			"database.serverResourceId does not match the current PostgreSQL root deployment output",
			"restore the current root server output and use the selected serverResourceId expression",
		)
	}
	if output := strings.TrimSpace(values[springmodel.PostgresDatabaseEnv]); output != "" &&
		output != database.Name {
		return exterrors.Validation(
			"mismatched_database_name",
			"database.databaseName does not match the current PostgreSQL root deployment output",
			"restore the authored database selection from the current deployment",
		)
	}
	if database.Authentication == springmodel.DatabaseAuthenticationManagedIdentity {
		if database.AppIdentity == nil {
			return exterrors.Validation(
				"mismatched_database_app_identity",
				"the discovered Spring application identity is unavailable",
				"restore the current application identity and deployment outputs",
			)
		}
		switch database.AppIdentity.Type {
		case springmodel.DatabaseAppIdentityTypeSystemAssigned:
			if principalID := strings.TrimSpace(values[springmodel.ServiceIdentityPrincipalIDEnv]); principalID == "" ||
				!strings.EqualFold(database.AppIdentity.ResourceID, values[springmodel.ContainerAppIDEnv]) {
				return exterrors.Validation(
					"mismatched_database_app_identity",
					"the discovered system-assigned identity does not match the selected service application",
					"restore the current Container App and application principal outputs",
				)
			}
		case springmodel.DatabaseAppIdentityTypeUserAssigned:
			identityID := strings.TrimSpace(values[springmodel.ServiceIdentityIDEnv])
			if identityID == "" || !strings.EqualFold(identityID, database.AppIdentity.ResourceID) {
				return exterrors.Validation(
					"mismatched_database_app_identity",
					"the discovered Spring application identity does not match the selected service identity output",
					"restore the current service identity output and use the selected UAMI resourceId expression",
				)
			}
		default:
			return exterrors.Validation(
				"unsupported_database_app_identity",
				"the discovered Spring application identity type is unsupported",
				"select the Container App system identity or one attached user-assigned identity",
			)
		}
	}
	return nil
}
