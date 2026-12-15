// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package deploy

import (
	"azurespringboot/internal/exterrors"
	"azurespringboot/internal/springmodel"
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/appcontainers/armappcontainers/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/environment"
)

type DeploymentBinding struct {
	ID                   string
	Resources            map[string]bool
	Values               map[string]string
	Outputs              CurrentDeploymentOutputs
	OutboundIPsOutputKey string
	App                  *armappcontainers.ContainerApp
	Apps                 map[string]*armappcontainers.ContainerApp
}

type DeploymentBindingKey struct{}

func BindServiceContext(ctx context.Context, serviceName string) (context.Context, error) {
	binding, present := ctx.Value(DeploymentBindingKey{}).(*DeploymentBinding)
	if !present || binding.Apps == nil {
		return ctx, nil
	}
	app := binding.Apps[serviceName]
	if app == nil || app.ID == nil {
		return ctx, exterrors.Configuration("the current deployment did not establish this service's application")
	}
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
	return context.WithValue(ctx, DeploymentBindingKey{}, &selected), nil
}

func bindServiceDatabaseOutputs(serviceName string, selected *DeploymentBinding) error {
	prefix := "SERVICE_" + environment.Key(serviceName)
	serverIDKey := prefix + "_DATABASE_SERVER_ID"
	hostKey := prefix + "_DATABASE_HOST"
	outboundKey := prefix + "_DATABASE_OUTBOUND_IPS"

	serverID, hasServerID, err := readServiceBindingOutput(selected, serverIDKey, false)
	if err != nil {
		return err
	}
	host, hasHost, err := readServiceBindingOutput(selected, hostKey, false)
	if err != nil {
		return err
	}
	if hasServerID != hasHost {
		return fmt.Errorf(
			"%s and %s must both be emitted together by the current root deployment",
			serverIDKey,
			hostKey,
		)
	}
	if hasServerID {
		server, parseErr := arm.ParseResourceID(serverID)
		if parseErr != nil {
			return parseErr
		}
		selected.Values[springmodel.PostgresServerIDEnv] = serverID
		selected.Values[springmodel.PostgresHostEnv] = host
		selected.Values[springmodel.PostgresServerNameEnv] = server.Name
		delete(selected.Values, springmodel.PostgresDatabaseEnv)
	}
	if _, hasOutbound, outboundErr := readServiceBindingOutput(selected, outboundKey, true); outboundErr != nil {
		return outboundErr
	} else if hasOutbound {
		selected.OutboundIPsOutputKey = outboundKey
	}
	return nil
}

func readServiceBindingOutput(
	selected *DeploymentBinding,
	key string,
	caseSensitive bool,
) (string, bool, error) {
	if len(selected.Outputs) > 0 {
		output, present, err := FindDeploymentOutput(selected.Outputs, key)
		if err != nil {
			return "", false, err
		}
		if !present {
			return "", false, nil
		}
		val, ok := output.Value.(string)
		matches := strings.EqualFold(val, selected.Values[key])
		if caseSensitive {
			matches = val == selected.Values[key]
		}
		if !ok || !strings.EqualFold(output.Type, "string") || strings.TrimSpace(val) == "" || !matches {
			return "", false, fmt.Errorf("%s was not emitted consistently by the current root deployment", key)
		}
		return val, true, nil
	}
	if val := strings.TrimSpace(selected.Values[key]); val != "" {
		return val, true, nil
	}
	return "", false, nil
}

func bindServiceIdentityOutputs(
	serviceName string, app *armappcontainers.ContainerApp, selected *DeploymentBinding,
) error {
	prefix := "SERVICE_" + environment.Key(serviceName)
	for _, candidate := range []struct {
		authored []string
		internal string
	}{
		{[]string{prefix + "_IDENTITY_ID"}, springmodel.ServiceIdentityIDEnv},
		{[]string{prefix + "_IDENTITY_CLIENT_ID"}, springmodel.ServiceIdentityClientIDEnv},
		{[]string{prefix + "_IDENTITY_PRINCIPAL_ID", prefix + "_PRINCIPAL_ID"}, springmodel.ServiceIdentityPrincipalIDEnv},
	} {
		for _, authored := range candidate.authored {
			if len(selected.Outputs) > 0 {
				output, present, err := FindDeploymentOutput(selected.Outputs, authored)
				if err != nil {
					return err
				}
				if !present {
					continue
				}
				val, ok := output.Value.(string)
				if !ok || !strings.EqualFold(output.Type, "string") ||
					strings.TrimSpace(val) == "" || !strings.EqualFold(val, selected.Values[authored]) {
					return fmt.Errorf("%s was not emitted consistently by the current root deployment", authored)
				}
				selected.Values[candidate.internal] = val
				break
			}
			if val := strings.TrimSpace(selected.Values[authored]); val != "" {
				selected.Values[candidate.internal] = val
				break
			}
		}
	}
	if len(selected.Apps) > 1 && strings.TrimSpace(selected.Values[springmodel.ServiceIdentityPrincipalIDEnv]) == "" &&
		HasSystemAssignedIdentity(app.Identity) && app.Identity.PrincipalID != nil {
		if principalID := strings.TrimSpace(*app.Identity.PrincipalID); principalID != "" {
			selected.Values[springmodel.ServiceIdentityPrincipalIDEnv] = principalID
		}
	}
	return nil
}

func (b *DeploymentBinding) RequireResource(resourceID string) error {
	if !b.Resources[strings.ToLower(resourceID)] {
		return exterrors.Validation(
			"resource_deployment_unverified",
			"the selected resource is not a member of the current root deployment",
			"restore the current deployment outputs or reprovision the selected environment",
		)
	}
	return nil
}

func CheckResourceOwnership(
	ctx context.Context,
	client *azdext.AzdClient,
	envName string,
	values map[string]string,
	resourceID string,
	tags map[string]*string,
) error {
	for key, value := range tags {
		if strings.EqualFold(key, AzdEnvironmentTag) &&
			(value == nil || !strings.EqualFold(*value, envName)) {
			return exterrors.Validation(
				"resource_environment_conflict",
				"the selected resource belongs to another azd environment",
				"select the original environment; conflicting ownership tags cannot be overridden",
			)
		}
	}
	if binding, ok := ctx.Value(DeploymentBindingKey{}).(*DeploymentBinding); ok {
		return binding.RequireResource(resourceID)
	}
	if client == nil {
		return errors.New("deployment ownership verification is unavailable")
	}
	binding, err := readDeploymentBinding(ctx, client, envName, values)
	if err != nil {
		return err
	}
	return binding.RequireResource(resourceID)
}

func readDeploymentBinding(
	ctx context.Context,
	client *azdext.AzdClient,
	envName string,
	values map[string]string,
) (*DeploymentBinding, error) {
	response, err := client.Deployment().GetDeployment(ctx, &azdext.EmptyRequest{})
	if err != nil {
		return nil, fmt.Errorf("reading the selected root deployment: %w", exterrors.NonDisclosureError(err))
	}
	selected := response.GetDeployment()
	if selected == nil || selected.GetId() == "" {
		return nil, errors.New("the selected root deployment is unavailable")
	}
	identity, err := arm.ParseResourceID(selected.GetId())
	if err != nil || !strings.EqualFold(identity.ResourceType.String(), "Microsoft.Resources/deployments") ||
		!strings.EqualFold(identity.SubscriptionID, values[springmodel.AzureSubscriptionIDEnv]) {
		return nil, errors.New("the selected root deployment has an invalid subscription or resource identity")
	}
	project, err := client.Project().Get(ctx, &azdext.EmptyRequest{})
	if err != nil {
		return nil, fmt.Errorf("reading the selected project: %w", err)
	}
	if project.GetProject() == nil || project.GetProject().GetName() == "" || envName == "" {
		return nil, errors.New("the selected project or environment identity is unavailable")
	}
	credential, err := CredentialForSubscription(ctx, client, identity.SubscriptionID)
	if err != nil {
		return nil, err
	}
	deployments, err := armresources.NewDeploymentsClient(identity.SubscriptionID, credential, nil)
	if err != nil {
		return nil, fmt.Errorf("creating deployment reader: %w", err)
	}
	var record armresources.DeploymentExtended
	if identity.ResourceGroupName == "" {
		result, readErr := deployments.GetAtSubscriptionScope(ctx, identity.Name, nil)
		if readErr != nil {
			return nil, fmt.Errorf("reading root subscription deployment: %w", exterrors.NonDisclosureError(readErr))
		}
		record = result.DeploymentExtended
	} else {
		result, readErr := deployments.Get(ctx, identity.ResourceGroupName, identity.Name, nil)
		if readErr != nil {
			return nil, fmt.Errorf("reading root resource-group deployment: %w", exterrors.NonDisclosureError(readErr))
		}
		record = result.DeploymentExtended
	}
	if record.ID == nil || !strings.EqualFold(*record.ID, selected.GetId()) ||
		record.Properties == nil || record.Properties.ProvisioningState == nil ||
		*record.Properties.ProvisioningState != armresources.ProvisioningStateSucceeded ||
		!tagEqualsPointers(record.Tags, "azd-env-name", envName) ||
		!tagEqualsPointers(record.Tags, "azd-project-name", project.GetProject().GetName()) {
		return nil, errors.New("the current root deployment is not successful and owned by this project and environment")
	}
	outputs, err := decodeDeploymentOutputs(record.Properties.Outputs)
	if err != nil {
		return nil, err
	}
	normalized, err := boundDeploymentValues(values, outputs)
	if err != nil {
		return nil, err
	}
	binding := &DeploymentBinding{
		ID: selected.GetId(), Values: normalized, Outputs: outputs, Resources: map[string]bool{},
	}
	if err := collectDeploymentResources(
		ctx, credential, identity, normalized[springmodel.AzureResourceGroupEnv], binding.Resources,
	); err != nil {
		return nil, err
	}
	if err := bindApplication(ctx, credential, project.GetProject(), binding); err != nil {
		return nil, err
	}
	return binding, nil
}

func hasAnyServiceDatabaseOutput(outputs CurrentDeploymentOutputs) bool {
	for key := range outputs {
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "SERVICE_") && strings.HasSuffix(upper, "_DATABASE_SERVER_ID") {
			return true
		}
	}
	return false
}

func boundDeploymentValues(
	values map[string]string,
	outputs CurrentDeploymentOutputs,
) (map[string]string, error) {
	result := make(map[string]string, len(values)+8)
	maps.Copy(result, values)
	_, hasGlobalDatabase, err := FindDeploymentOutput(outputs, "DATABASE_SERVER_ID")
	if err != nil {
		return nil, err
	}
	hasDatabase := hasGlobalDatabase || hasAnyServiceDatabaseOutput(outputs)
	for _, binding := range []struct{ authored, internal string }{
		{"AZURE_RESOURCE_GROUP", springmodel.AzureResourceGroupEnv},
		{"CONTAINER_APP_ENVIRONMENT_ID", "CONTAINER_APP_ENVIRONMENT_ID"},
		{"AZURE_CONTAINER_REGISTRY_ENDPOINT", "AZURE_CONTAINER_REGISTRY_ENDPOINT"},
	} {
		output, present, err := FindDeploymentOutput(outputs, binding.authored)
		if err != nil {
			return nil, err
		}
		if !present && !hasDatabase {
			continue
		}
		value, stringValue := output.Value.(string)
		if !present || !stringValue || !strings.EqualFold(output.Type, "string") ||
			strings.TrimSpace(value) == "" || !strings.EqualFold(value, values[binding.authored]) {
			return nil, fmt.Errorf("%s was not emitted consistently by the current root deployment", binding.authored)
		}
		if existing := values[binding.internal]; existing != "" && !strings.EqualFold(existing, value) {
			return nil, fmt.Errorf("%s conflicts with the selected root deployment", binding.internal)
		}
		result[binding.internal] = value
	}
	if !hasGlobalDatabase {
		return result, nil
	}
	for _, binding := range []struct{ authored, internal string }{
		{"DATABASE_SERVER_ID", springmodel.PostgresServerIDEnv},
		{"DATABASE_HOST", springmodel.PostgresHostEnv},
	} {
		output, present, err := FindDeploymentOutput(outputs, binding.authored)
		if err != nil {
			return nil, err
		}
		value, stringValue := output.Value.(string)
		if !present || !stringValue || !strings.EqualFold(output.Type, "string") ||
			strings.TrimSpace(value) == "" || !strings.EqualFold(value, values[binding.authored]) {
			return nil, fmt.Errorf("%s was not emitted consistently by the current root deployment", binding.authored)
		}
		if existing := values[binding.internal]; existing != "" && !strings.EqualFold(existing, value) {
			return nil, fmt.Errorf("%s conflicts with the selected root deployment", binding.internal)
		}
		result[binding.internal] = value
	}
	for _, binding := range []struct{ authored, internal string }{
		{"APPLICATION_IDENTITY_ID", springmodel.ServiceIdentityIDEnv},
		{"APPLICATION_IDENTITY_CLIENT_ID", springmodel.ServiceIdentityClientIDEnv},
		{"APPLICATION_PRINCIPAL_ID", springmodel.ServiceIdentityPrincipalIDEnv},
	} {
		output, present, err := FindDeploymentOutput(outputs, binding.authored)
		if err != nil {
			return nil, err
		}
		if !present {
			delete(result, binding.internal)
			delete(result, binding.authored)
			continue
		}
		value, stringValue := output.Value.(string)
		if !stringValue || !strings.EqualFold(output.Type, "string") ||
			strings.TrimSpace(value) == "" || !strings.EqualFold(value, values[binding.authored]) {
			return nil, fmt.Errorf("%s was not emitted consistently by the current root deployment", binding.authored)
		}
		result[binding.internal] = value
	}
	server, err := arm.ParseResourceID(result[springmodel.PostgresServerIDEnv])
	if err != nil {
		return nil, err
	}
	result[springmodel.PostgresServerNameEnv] = server.Name
	delete(result, springmodel.PostgresDatabaseEnv)
	return result, nil
}

func collectDeploymentResources(
	ctx context.Context,
	credential azcore.TokenCredential,
	root *arm.ResourceID,
	resourceGroup string,
	resources map[string]bool,
) error {
	client, err := armresources.NewDeploymentOperationsClient(root.SubscriptionID, credential, nil)
	if err != nil {
		return err
	}
	return collectDeploymentResourcesWithClient(ctx, client, root, resourceGroup, resources)
}

func collectDeploymentResourcesWithClient(
	ctx context.Context,
	client *armresources.DeploymentOperationsClient,
	root *arm.ResourceID,
	resourceGroup string,
	resources map[string]bool,
) error {
	queue := []*arm.ResourceID{root}
	visited := map[string]bool{}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if visited[strings.ToLower(current.String())] {
			continue
		}
		if len(visited) >= 128 {
			return errors.New("deployment resource traversal exceeded its bounded nested-deployment limit")
		}
		visited[strings.ToLower(current.String())] = true
		consume := func(operations []*armresources.DeploymentOperation) error {
			for _, operation := range operations {
				if operation == nil || operation.Properties == nil || operation.Properties.TargetResource == nil ||
					operation.Properties.TargetResource.ID == nil {
					continue
				}
				target, parseErr := arm.ParseResourceID(*operation.Properties.TargetResource.ID)
				if parseErr != nil || !strings.EqualFold(target.SubscriptionID, root.SubscriptionID) ||
					!strings.EqualFold(target.ResourceGroupName, resourceGroup) {
					return errors.New("a nested deployment resource falls outside the verified resource scope")
				}
				if strings.EqualFold(target.ResourceType.String(), "Microsoft.Resources/deployments") {
					queue = append(queue, target)
				} else if operation.Properties.ProvisioningOperation != nil &&
					*operation.Properties.ProvisioningOperation == armresources.ProvisioningOperationCreate {
					key := strings.ToLower(target.String())
					if !resources[key] && len(resources) >= 10000 {
						return errors.New("deployment resource traversal exceeded its resource limit")
					}
					resources[key] = true
				}
			}
			return nil
		}
		if current.ResourceGroupName == "" {
			pager := client.NewListAtSubscriptionScopePager(current.Name, nil)
			for pager.More() {
				page, pageErr := pager.NextPage(ctx)
				if pageErr != nil {
					return fmt.Errorf("reading root deployment resources: %w", exterrors.NonDisclosureError(pageErr))
				}
				if err := consume(page.Value); err != nil {
					return err
				}
			}
		} else {
			pager := client.NewListPager(current.ResourceGroupName, current.Name, nil)
			for pager.More() {
				page, pageErr := pager.NextPage(ctx)
				if pageErr != nil {
					return fmt.Errorf("reading nested deployment resources: %w", exterrors.NonDisclosureError(pageErr))
				}
				if err := consume(page.Value); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func bindApplication(
	ctx context.Context,
	credential azcore.TokenCredential,
	project *azdext.ProjectConfig,
	binding *DeploymentBinding,
) error {
	apps, err := armappcontainers.NewContainerAppsClient(binding.Values[springmodel.AzureSubscriptionIDEnv], credential, nil)
	if err != nil {
		return err
	}
	return bindApplicationsWithClient(ctx, apps, project, binding)
}

func bindApplicationsWithClient(
	ctx context.Context,
	apps *armappcontainers.ContainerAppsClient,
	project *azdext.ProjectConfig,
	binding *DeploymentBinding,
) error {
	applications := map[string]*armappcontainers.ContainerApp{}
	for resourceID := range binding.Resources {
		identity, err := arm.ParseResourceID(resourceID)
		if err != nil || !strings.EqualFold(identity.ResourceType.String(), containerAppType) {
			continue
		}
		app, err := apps.Get(ctx, identity.ResourceGroupName, identity.Name, nil)
		if err != nil {
			return fmt.Errorf("reading deployment application: %w", exterrors.NonDisclosureError(err))
		}
		for _, service := range springmodel.SpringServices(project) {
			if tagEqualsPointers(app.Tags, AzdServiceNameTag, service.GetName()) {
				if expected := binding.Values["CONTAINER_APP_ENVIRONMENT_ID"]; expected != "" &&
					!matchesContainerAppEnvironment(app.Properties, expected) {
					return errors.New("the service application belongs to a different managed environment")
				}
				if app.ID == nil || !strings.EqualFold(*app.ID, resourceID) || app.Properties == nil {
					return errors.New("the current service application returned an inconsistent resource identity")
				}
				if err := CheckResourceOwnership(
					context.WithValue(ctx, DeploymentBindingKey{}, binding), nil,
					binding.Values["AZURE_ENV_NAME"], binding.Values, resourceID, app.Tags,
				); err != nil {
					return err
				}
				if applications[service.GetName()] != nil {
					return errors.New("the current deployment identifies multiple applications for one Spring service")
				}
				applications[service.GetName()] = &app.ContainerApp
			}
		}
	}
	if len(applications) == 0 || len(applications) != len(springmodel.SpringServices(project)) {
		return errors.New("the current deployment must identify exactly one matching application per Spring service")
	}
	if persisted := binding.Values[springmodel.ContainerAppIDEnv]; persisted != "" {
		matches := false
		for _, app := range applications {
			matches = matches || strings.EqualFold(persisted, *app.ID)
		}
		if !matches {
			return errors.New("the saved Container App identity conflicts with the current deployment")
		}
	}
	binding.Apps = applications
	delete(binding.Values, springmodel.ContainerAppIDEnv)
	if len(applications) == 1 {
		for _, app := range applications {
			binding.App = app
			binding.Values[springmodel.ContainerAppIDEnv] = *app.ID
		}
	}
	return nil
}

func matchesContainerAppEnvironment(properties *armappcontainers.ContainerAppProperties, expected string) bool {
	if properties == nil || expected == "" {
		return false
	}
	actual := properties.EnvironmentID
	if actual == nil {
		actual = properties.ManagedEnvironmentID
	}
	if actual == nil || !strings.EqualFold(*actual, expected) {
		return false
	}
	return properties.ManagedEnvironmentID == nil || strings.EqualFold(*properties.ManagedEnvironmentID, expected)
}
