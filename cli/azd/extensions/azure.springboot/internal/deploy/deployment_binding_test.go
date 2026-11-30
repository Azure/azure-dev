// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package deploy

import (
	"azurespringboot/internal/springmodel"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/appcontainers/armappcontainers/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
)

func TestOwnershipRequiresMembershipEvenWithMatchingEnvironmentTag(t *testing.T) {
	resourceID := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.App/containerApps/app"
	for _, test := range []struct {
		name    string
		member  bool
		tag     string
		wantErr string
	}{
		{name: "untagged deployment member", member: true},
		{name: "tagged deployment member", member: true, tag: "test"},
		{name: "tag alone is not proof", tag: "test", wantErr: "not a member"},
		{name: "conflicting tag", member: true, tag: "other", wantErr: "another azd environment"},
	} {
		t.Run(test.name, func(t *testing.T) {
			binding := &DeploymentBinding{Resources: map[string]bool{
				strings.ToLower(resourceID): test.member,
			}}
			ctx := context.WithValue(t.Context(), DeploymentBindingKey{}, binding)
			tags := map[string]*string{}
			if test.tag != "" {
				tags[AzdEnvironmentTag] = new(test.tag)
			}
			err := CheckResourceOwnership(ctx, nil, "test", nil, resourceID, tags)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestOriginalOutputBindingsAreOperationLocal(t *testing.T) {
	values := map[string]string{
		"AZURE_RESOURCE_GROUP": "rg",
		"DATABASE_SERVER_ID": "/subscriptions/sub/resourceGroups/rg/providers/" +
			"Microsoft.DBforPostgreSQL/flexibleServers/pg",
		"DATABASE_HOST": "pg.postgres.database.azure.com",
		"APPLICATION_IDENTITY_ID": "/subscriptions/sub/resourceGroups/rg/providers/" +
			"Microsoft.ManagedIdentity/userAssignedIdentities/app",
		"APPLICATION_IDENTITY_CLIENT_ID": "11111111-1111-1111-1111-111111111111",
		"APPLICATION_PRINCIPAL_ID":       "22222222-2222-2222-2222-222222222222",
		"CONTAINER_APP_ENVIRONMENT_ID": "/subscriptions/sub/resourceGroups/rg/providers/" +
			"Microsoft.App/managedEnvironments/env",
		"AZURE_CONTAINER_REGISTRY_ENDPOINT": "registry.azurecr.io",
		springmodel.PostgresDatabaseEnv:     "petclinic",
	}
	outputs := deploymentOutputsFromValues(values)
	bound, err := boundDeploymentValues(values, outputs)
	require.NoError(t, err)
	require.Equal(t, "pg", bound[springmodel.PostgresServerNameEnv])
	require.NotContains(t, bound, springmodel.PostgresDatabaseEnv)
	require.Equal(t, values["APPLICATION_IDENTITY_ID"], bound[springmodel.ServiceIdentityIDEnv])
	require.NotContains(t, values, springmodel.PostgresHostEnv)

	outputs["DATABASE_HOST"] = CurrentDeploymentOutput{Type: "string", Value: "stale.postgres.database.azure.com"}
	_, err = boundDeploymentValues(values, outputs)
	require.ErrorContains(t, err, "DATABASE_HOST was not emitted consistently")
	outputs = deploymentOutputsFromValues(values)
	values[springmodel.PostgresHostEnv] = "foreign.postgres.database.azure.com"
	_, err = boundDeploymentValues(values, outputs)
	require.ErrorContains(t, err, "conflicts")
}

func TestOriginalOutputBindingsAcceptSystemAssignedPrincipalOnly(t *testing.T) {
	values := map[string]string{
		"AZURE_RESOURCE_GROUP": "rg",
		"DATABASE_SERVER_ID": "/subscriptions/sub/resourceGroups/rg/providers/" +
			"Microsoft.DBforPostgreSQL/flexibleServers/pg",
		"DATABASE_HOST":            "pg.postgres.database.azure.com",
		"APPLICATION_PRINCIPAL_ID": "22222222-2222-2222-2222-222222222222",
		"CONTAINER_APP_ENVIRONMENT_ID": "/subscriptions/sub/resourceGroups/rg/providers/" +
			"Microsoft.App/managedEnvironments/env",
		"AZURE_CONTAINER_REGISTRY_ENDPOINT": "registry.azurecr.io",
	}

	bound, err := boundDeploymentValues(values, deploymentOutputsFromValues(values))
	require.NoError(t, err)
	require.Equal(t, values["APPLICATION_PRINCIPAL_ID"], bound[springmodel.ServiceIdentityPrincipalIDEnv])
	require.NotContains(t, bound, springmodel.ServiceIdentityIDEnv)
	require.NotContains(t, bound, springmodel.ServiceIdentityClientIDEnv)
}

func TestGenericDeploymentBindingsDoNotRequirePostgresOutputs(t *testing.T) {
	values := map[string]string{
		springmodel.AzureResourceGroupEnv: "rg", "CONTAINER_APP_ENVIRONMENT_ID": "environment",
		"AZURE_CONTAINER_REGISTRY_ENDPOINT": "registry.azurecr.io",
	}
	outputs := deploymentOutputsFromValues(values)
	bound, err := boundDeploymentValues(values, outputs)
	require.NoError(t, err)
	require.Equal(t, values, bound)
	require.NotContains(t, bound, springmodel.PostgresServerIDEnv)
	outputs["CONTAINER_APP_ENVIRONMENT_ID"] = CurrentDeploymentOutput{Type: "string", Value: "foreign"}
	_, err = boundDeploymentValues(values, outputs)
	require.ErrorContains(t, err, "CONTAINER_APP_ENVIRONMENT_ID was not emitted consistently")
}

func TestDeploymentBindsEachSpringServiceToItsOwnApplication(t *testing.T) {
	project := &azdext.ProjectConfig{Services: map[string]*azdext.ServiceConfig{
		"web": {Name: "web", Host: springmodel.SpringHost}, "database": {Name: "database", Host: springmodel.SpringHost},
	}}
	binding := &DeploymentBinding{
		Values:    map[string]string{"AZURE_ENV_NAME": "test", "CONTAINER_APP_ENVIRONMENT_ID": "environment"},
		Resources: map[string]bool{},
	}
	for _, name := range []string{"web", "database"} {
		id := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.App/containerApps/" + name
		binding.Resources[strings.ToLower(id)] = true
	}
	client, err := armappcontainers.NewContainerAppsClient("sub", bindingTestCredential{}, &arm.ClientOptions{
		ClientOptions: azcore.ClientOptions{Transport: bindingTestTransport(func(
			request *http.Request,
		) (*http.Response, error) {
			parts := strings.Split(request.URL.Path, "/")
			name := parts[len(parts)-1]
			return bindingTestResponse(t, map[string]any{
				"id": request.URL.Path, "tags": map[string]string{AzdServiceNameTag: name, AzdEnvironmentTag: "test"},
				"properties": map[string]any{"environmentId": "environment"},
			}), nil
		})},
	})
	require.NoError(t, err)
	require.NoError(t, bindApplicationsWithClient(t.Context(), client, project, binding))
	require.Nil(t, binding.App, "a project-wide binding must not select an arbitrary service")
	for _, name := range []string{"web", "database"} {
		ctx, err := BindServiceContext(context.WithValue(t.Context(), DeploymentBindingKey{}, binding), name)
		require.NoError(t, err)
		selected := ctx.Value(DeploymentBindingKey{}).(*DeploymentBinding)
		require.True(t, strings.HasSuffix(selected.Values[springmodel.ContainerAppIDEnv], "/"+name))
		require.Equal(t, selected.Values[springmodel.ContainerAppIDEnv], *selected.App.ID)
	}
	require.NotContains(t, binding.Values, springmodel.ContainerAppIDEnv, "service selection must remain operation-local")
	_, err = BindServiceContext(context.WithValue(t.Context(), DeploymentBindingKey{}, binding), "missing")
	require.Error(t, err)
}

func TestBindServiceContextSupportsPerServiceDatabaseOutputs(t *testing.T) {
	ordersServer := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.DBforPostgreSQL/flexibleServers/pg-orders"
	billingServer := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.DBforPostgreSQL/flexibleServers/pg-billing"
	values := map[string]string{
		"AZURE_RESOURCE_GROUP": "rg",
		"CONTAINER_APP_ENVIRONMENT_ID": "/subscriptions/sub/resourceGroups/rg/providers/" +
			"Microsoft.App/managedEnvironments/env",
		"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "registry.azurecr.io",
		"SERVICE_ORDERS_DATABASE_SERVER_ID":    ordersServer,
		"SERVICE_ORDERS_DATABASE_HOST":         "pg-orders.postgres.database.azure.com",
		"SERVICE_ORDERS_DATABASE_OUTBOUND_IPS": `["1.2.3.4"]`,
		"SERVICE_BILLING_DATABASE_SERVER_ID":   billingServer,
		"SERVICE_BILLING_DATABASE_HOST":        "pg-billing.postgres.database.azure.com",
	}
	outputs := deploymentOutputsFromValues(values)
	bound, err := boundDeploymentValues(values, outputs)
	require.NoError(t, err)
	require.NotContains(t, bound, springmodel.PostgresServerIDEnv)

	binding := &DeploymentBinding{
		Values:  bound,
		Outputs: outputs,
		Apps: map[string]*armappcontainers.ContainerApp{
			"orders": {
				ID: new("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.App/containerApps/orders"),
			},
			"billing": {
				ID: new("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.App/containerApps/billing"),
			},
		},
	}
	baseCtx := context.WithValue(t.Context(), DeploymentBindingKey{}, binding)

	ordersCtx, err := BindServiceContext(baseCtx, "orders")
	require.NoError(t, err)
	ordersBound := ordersCtx.Value(DeploymentBindingKey{}).(*DeploymentBinding)
	require.Equal(t, ordersServer, ordersBound.Values[springmodel.PostgresServerIDEnv])
	require.Equal(t, "pg-orders.postgres.database.azure.com", ordersBound.Values[springmodel.PostgresHostEnv])
	require.Equal(t, "pg-orders", ordersBound.Values[springmodel.PostgresServerNameEnv])
	require.Equal(t, "SERVICE_ORDERS_DATABASE_OUTBOUND_IPS", ordersBound.OutboundIPsOutputKey)

	billingCtx, err := BindServiceContext(baseCtx, "billing")
	require.NoError(t, err)
	billingBound := billingCtx.Value(DeploymentBindingKey{}).(*DeploymentBinding)
	require.Equal(t, billingServer, billingBound.Values[springmodel.PostgresServerIDEnv])
	require.Equal(t, "pg-billing.postgres.database.azure.com", billingBound.Values[springmodel.PostgresHostEnv])
	require.Equal(t, "pg-billing", billingBound.Values[springmodel.PostgresServerNameEnv])
	require.Empty(t, billingBound.OutboundIPsOutputKey)

	// Partial per-service database output (server ID without host) must fail closed.
	delete(binding.Outputs, "SERVICE_BILLING_DATABASE_HOST")
	_, err = BindServiceContext(baseCtx, "billing")
	require.ErrorContains(t, err, "must both be emitted together")
}

type bindingTestCredential struct{}

func (bindingTestCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "test-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

type bindingTestTransport func(*http.Request) (*http.Response, error)

func (transport bindingTestTransport) Do(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func bindingTestResponse(t *testing.T, document any) *http.Response {
	t.Helper()
	data, err := json.Marshal(document)
	require.NoError(t, err)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(string(data))),
	}
}

func TestDeploymentMembershipTraversesNestedOperationsAndRejectsForeignScope(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(map[bool]string{false: "nested and paginated", true: "foreign scope"}[foreign], func(t *testing.T) {
			nested := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Resources/deployments/database"
			server := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.DBforPostgreSQL/flexibleServers/pg"
			if foreign {
				server = strings.Replace(server, "/rg/", "/foreign/", 1)
			}
			operation := func(resourceID string) map[string]any {
				return map[string]any{"properties": map[string]any{
					"provisioningOperation": "Create",
					"targetResource":        map[string]any{"id": resourceID},
				}}
			}
			requests := 0
			transport := bindingTestTransport(func(request *http.Request) (*http.Response, error) {
				requests++
				if strings.Contains(request.URL.Path, "/deployments/root/") {
					return bindingTestResponse(t, map[string]any{"value": []any{operation(nested)}}), nil
				}
				if request.URL.Query().Get("page") == "2" {
					return bindingTestResponse(t, map[string]any{
						"value": []any{operation(server + "/databases/petclinic")},
					}), nil
				}
				return bindingTestResponse(t, map[string]any{
					"value":    []any{operation(server)},
					"nextLink": "https://management.azure.com" + request.URL.Path + "?page=2",
				}), nil
			})
			client, err := armresources.NewDeploymentOperationsClient("sub", bindingTestCredential{}, &arm.ClientOptions{
				ClientOptions: azcore.ClientOptions{Transport: transport},
			})
			require.NoError(t, err)
			root, err := arm.ParseResourceID("/subscriptions/sub/providers/Microsoft.Resources/deployments/root")
			require.NoError(t, err)
			resources := map[string]bool{}
			err = collectDeploymentResourcesWithClient(t.Context(), client, root, "rg", resources)
			if foreign {
				require.ErrorContains(t, err, "outside the verified resource scope")
				return
			}
			require.NoError(t, err)
			require.Equal(t, 3, requests)
			require.True(t, resources[strings.ToLower(server)])
			require.True(t, resources[strings.ToLower(server+"/databases/petclinic")])
		})
	}
}

func TestContainerAppEnvironmentUsesCurrentSDKFieldAndRejectsConflictingLegacyField(t *testing.T) {
	for _, test := range []struct {
		name            string
		current, legacy *string
		want            bool
	}{
		{name: "current field", current: new("env"), want: true},
		{name: "legacy field", legacy: new("env"), want: true},
		{name: "both agree", current: new("env"), legacy: new("env"), want: true},
		{name: "conflicting fields", current: new("env"), legacy: new("foreign")},
		{name: "foreign current field", current: new("foreign")},
		{name: "no fields"},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, matchesContainerAppEnvironment(&armappcontainers.ContainerAppProperties{
				EnvironmentID: test.current, ManagedEnvironmentID: test.legacy,
			}, "env"))
		})
	}
	require.False(t, matchesContainerAppEnvironment(nil, "env"))
}
