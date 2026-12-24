// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package provisioning

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeployments"
)

var errAmbiguousFoundryDeployment = errors.New("multiple Foundry deployments match the current environment's project")

func (p *FoundryProvisioningProvider) destroyDeploymentName() string {
	if p.teardownDeployment != "" {
		return p.teardownDeployment
	}
	return p.deploymentName()
}

// findFoundryTeardownDeployment finds the unique deployment that provisioned the
// environment's saved Foundry project, regardless of the checkout path.
func (p *FoundryProvisioningProvider) findFoundryTeardownDeployment(ctx context.Context) (string, error) {
	if strings.TrimSpace(p.synthesisEnv[envKeyProjectID]) == "" {
		return "", nil
	}
	scope := "/subscriptions/" + p.subID + "/providers/Microsoft.Resources/deployments"
	var found string
	for path := scope; path != ""; {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		var page armdeployments.DeploymentListResult
		apiVersion := ""
		if path == scope {
			apiVersion = "2022-09-01"
		}
		if err := p.acrARM(ctx, http.MethodGet, path, apiVersion, &page); err != nil {
			if path == scope && isNotFound(err) {
				return "", nil
			}
			return "", fmt.Errorf("find the previous Foundry deployment: %w", err)
		}
		for _, deployment := range page.Value {
			if deployment == nil || deployment.Name == nil || !p.matchesFoundryDeploymentName(*deployment.Name) {
				continue
			}
			if environment := deployment.Tags["azd-env-name"]; environment != nil && *environment != p.envName {
				continue
			}
			// ARM can omit detailed properties from the list response. Re-read
			// each candidate for ownership evidence from the deployment itself.
			var candidate armdeployments.DeploymentExtended
			err := p.acrARM(ctx, http.MethodGet, scope+"/"+*deployment.Name, "2022-09-01", &candidate)
			if isNotFound(err) {
				continue
			}
			if err != nil {
				return "", fmt.Errorf("read a candidate Foundry deployment: %w", err)
			}
			if !p.matchesRecoveredTeardownDeployment(&candidate, *deployment.Name) {
				continue
			}
			if _, err := p.teardownProjectFromDeployment(candidate.Properties); err != nil {
				continue
			}
			if found != "" && !strings.EqualFold(found, *candidate.Name) {
				return "", errAmbiguousFoundryDeployment
			}
			found = *candidate.Name
		}
		if page.NextLink == nil {
			break
		}
		if *page.NextLink == path {
			return "", errors.New("Foundry deployment history returned a repeated page")
		}
		path = *page.NextLink
	}
	return found, ctx.Err()
}

func (p *FoundryProvisioningProvider) matchesRecoveredTeardownDeployment(
	deployment *armdeployments.DeploymentExtended, name string,
) bool {
	environment := deployment.Tags["azd-env-name"]
	return deployment.Name != nil && strings.EqualFold(*deployment.Name, name) &&
		environment != nil && *environment == p.envName
}

func (p *FoundryProvisioningProvider) matchesFoundryDeploymentName(name string) bool {
	// This compares the environment portion (including the environment hash for
	// long names) and permits only the checkout's eight-digit path hash to differ.
	localName := p.deploymentName()
	prefix := localName[:len(localName)-8]
	suffix, ok := strings.CutPrefix(strings.ToLower(name), strings.ToLower(prefix))
	if !ok || len(suffix) != 8 {
		return false
	}
	_, err := hex.DecodeString(suffix)
	return err == nil
}

func (p *FoundryProvisioningProvider) teardownProjectFromDeployment(
	properties *armdeployments.DeploymentPropertiesExtended,
) (*arm.ResourceID, error) {
	if properties == nil || properties.ProvisioningState == nil ||
		*properties.ProvisioningState != armdeployments.ProvisioningStateSucceeded {
		return nil, errors.New("no successful Foundry deployment to verify project ownership")
	}
	if parameters, ok := properties.Parameters.(map[string]any); ok {
		for key := range parameters {
			if strings.EqualFold(key, "projectResourceId") {
				if id, parsed := armStringParameter(parameters, key); !parsed || strings.TrimSpace(id) != "" {
					return nil, errors.New("the deployment references an existing Foundry project")
				}
			}
		}
	}
	outputs, _ := properties.Outputs.(map[string]any)
	var deployedID string
	for key := range outputs {
		if strings.EqualFold(key, envKeyProjectID) {
			value, ok := armStringParameter(outputs, key)
			if !ok || value == "" || (deployedID != "" && !strings.EqualFold(deployedID, value)) {
				return nil, errors.New("ambiguous Foundry project output in the deployment record")
			}
			deployedID = value
		}
	}
	projectID, err := arm.ParseResourceID(deployedID)
	if err != nil || projectID.Parent == nil || strings.ContainsAny(projectID.Parent.Name+projectID.Name, `/\?#%`) ||
		!strings.EqualFold(projectID.ResourceType.String(), "Microsoft.CognitiveServices/accounts/projects") ||
		!strings.EqualFold(projectID.SubscriptionID, p.subID) || !strings.EqualFold(projectID.ResourceGroupName, p.rgName) {
		return nil, errors.New("no Foundry project output in the target subscription and resource group")
	}
	if saved := strings.TrimSpace(p.synthesisEnv[envKeyProjectID]); saved != "" && !strings.EqualFold(saved, deployedID) {
		return nil, errors.New("the deployed Foundry project does not match the current environment's project")
	}
	// A deployment can output the ID of an existing project. Require ARM to
	// also identify the exact project as a resource provisioned by the deployment.
	if !slices.ContainsFunc(deploymentResources(properties), func(resource *armdeployments.ResourceReference) bool {
		return resource != nil && resource.ID != nil && strings.EqualFold(*resource.ID, projectID.String())
	}) {
		return nil, errors.New("the Foundry project is not listed among the resources provisioned by this deployment")
	}
	return projectID, nil
}
