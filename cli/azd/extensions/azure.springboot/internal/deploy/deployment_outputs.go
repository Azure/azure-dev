// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package deploy

import (
	"azurespringboot/internal/springmodel"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

type deploymentOutputVerifier interface {
	Read(context.Context, map[string]string) (*deploymentBinding, error)
	Verify(context.Context, springmodel.ResolvedDatabase, map[string]string) (*deploymentBinding, error)
}

type azureDeploymentOutputVerifier struct {
	client *azdext.AzdClient
}

type currentDeploymentOutput struct {
	Type  string `json:"type"`
	Value any    `json:"value"`
}

type currentDeploymentOutputs map[string]currentDeploymentOutput

func newDeploymentOutputVerifier(client *azdext.AzdClient) deploymentOutputVerifier {
	return &azureDeploymentOutputVerifier{client: client}
}

func (v *azureDeploymentOutputVerifier) Read(
	ctx context.Context, values map[string]string,
) (*deploymentBinding, error) {
	return readDeploymentBinding(ctx, v.client, values["AZURE_ENV_NAME"], values)
}

func (v *azureDeploymentOutputVerifier) Verify(
	ctx context.Context,
	database springmodel.ResolvedDatabase,
	values map[string]string,
) (*deploymentBinding, error) {
	binding, present := ctx.Value(deploymentBindingKey{}).(*deploymentBinding)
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
				if err := bindServiceIdentityOutputs(serviceName, app, &selected); err != nil {
					return nil, err
				}
				binding = &selected
				break
			}
		}
	}
	if err := validateProvisionedBindings(database, binding.Values); err != nil {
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
		if err := binding.requireResource(resourceID); err != nil {
			return nil, err
		}
	}
	return binding, nil
}

func decodeDeploymentOutputs(raw any) (currentDeploymentOutputs, error) {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("encoding current root deployment outputs: %w", err)
	}
	var document currentDeploymentOutputs
	if err := json.Unmarshal(encoded, &document); err != nil {
		return nil, fmt.Errorf("decoding current root deployment outputs: %w", err)
	}
	return document, nil
}

func findDeploymentOutput(
	outputs currentDeploymentOutputs,
	expectedName string,
) (currentDeploymentOutput, bool, error) {
	var matched currentDeploymentOutput
	found := false
	for name, output := range outputs {
		if !strings.EqualFold(name, expectedName) {
			continue
		}
		if found {
			return currentDeploymentOutput{}, false, validationError(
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
