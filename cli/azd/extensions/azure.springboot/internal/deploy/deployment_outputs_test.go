// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package deploy

import (
	"azurespringboot/internal/springmodel"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeploymentOutputsDecodeAndRejectAmbiguousNameCasing(t *testing.T) {
	serverID := "/subscriptions/sub/resourceGroups/rg/providers/" +
		"Microsoft.DBforPostgreSQL/flexibleServers/pg"
	rawOutputs := map[string]any{
		"DATABASE_SERVER_ID": map[string]any{"type": "String", "value": serverID},
		"UNRELATED_NUMBER":   map[string]any{"type": "Int", "value": 42},
	}
	outputs, err := decodeDeploymentOutputs(rawOutputs)
	require.NoError(t, err)
	out, found, err := FindDeploymentOutput(outputs, "database_server_id")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "String", out.Type)

	outputs["database_server_id"] = CurrentDeploymentOutput{Type: "String", Value: "conflict"}
	_, _, err = FindDeploymentOutput(outputs, "DATABASE_SERVER_ID")
	require.ErrorContains(t, err, "multiple outputs matching DATABASE_SERVER_ID")
}

func TestValidateProvisionedBindingsEnforcesServerDatabaseAndIdentity(t *testing.T) {
	database, values := managedIdentityDeploymentOutputFixture()
	require.NoError(t, ValidateProvisionedBindings(database, values))

	// System-assigned identity succeeds without user-assigned identity resource output.
	sysDB := database
	sysDB.AppIdentity = &springmodel.DatabaseAppIdentity{
		Type:       springmodel.DatabaseAppIdentityTypeSystemAssigned,
		ResourceID: values[springmodel.ContainerAppIDEnv],
	}
	require.NoError(t, ValidateProvisionedBindings(sysDB, values))

	// Mismatched server resource ID fails.
	badServer := database
	badServer.ServerResourceID += "-different"
	require.ErrorContains(t, ValidateProvisionedBindings(badServer, values), "server")

	// Mismatched UAMI resource ID fails.
	badIdentity := database
	badIdentity.AppIdentity = &springmodel.DatabaseAppIdentity{
		Type:       springmodel.DatabaseAppIdentityTypeUserAssigned,
		ResourceID: database.AppIdentity.ResourceID + "-different",
	}
	require.ErrorContains(t, ValidateProvisionedBindings(badIdentity, values), "identity")
}

func managedIdentityDeploymentOutputFixture() (springmodel.ResolvedDatabase, map[string]string) {
	serverID := "/subscriptions/sub/resourceGroups/rg/providers/" +
		"Microsoft.DBforPostgreSQL/flexibleServers/pg"
	identityID := "/subscriptions/sub/resourceGroups/rg/providers/" +
		"Microsoft.ManagedIdentity/userAssignedIdentities/app"
	return springmodel.ResolvedDatabase{
			Type:             springmodel.DatabasePostgreSQL,
			ServerResourceID: serverID,
			Name:             "PetClinic",
			Authentication:   springmodel.DatabaseAuthenticationManagedIdentity,
			Username:         "PetClinic_App",
			AppIdentity: &springmodel.DatabaseAppIdentity{
				Type:       springmodel.DatabaseAppIdentityTypeUserAssigned,
				ResourceID: identityID,
			},
		}, map[string]string{
			springmodel.PostgresServerIDEnv:      serverID,
			springmodel.PostgresServerNameEnv:    "pg",
			springmodel.PostgresHostEnv:          "pg.postgres.database.azure.com",
			springmodel.PostgresDatabaseEnv:      "PetClinic",
			springmodel.PostgresAdministratorEnv: "Developer@contoso.com",
			springmodel.ContainerAppIDEnv: "/subscriptions/sub/resourceGroups/rg/providers/" +
				"Microsoft.App/containerApps/app",
			springmodel.ServiceIdentityIDEnv:          identityID,
			springmodel.ServiceIdentityClientIDEnv:    "11111111-1111-1111-1111-111111111111",
			springmodel.ServiceIdentityPrincipalIDEnv: "22222222-2222-2222-2222-222222222222",
		}
}

func deploymentOutputsFromValues(values map[string]string) CurrentDeploymentOutputs {
	outputs := make(CurrentDeploymentOutputs, len(values))
	for name, value := range values {
		outputs[name] = CurrentDeploymentOutput{Type: "string", Value: value}
	}
	return outputs
}
