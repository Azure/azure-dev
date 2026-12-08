// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package springmodel

import (
	"testing"

	"github.com/stretchr/testify/require"
)

const testSpringClientID = "11111111-2222-3333-4444-555555555555"

func datasourceProperties(t *testing.T, text string) *Configuration {
	t.Helper()
	documents, err := parseSpringProperties(text)
	require.NoError(t, err)
	properties, err := normalizeSpringProperties(springProperties(documents[0]))
	require.NoError(t, err)
	return &Configuration{properties: properties}
}

func TestSpringDatasourceDiscoversCurrentDirectHikariPlugin(t *testing.T) {
	config := datasourceProperties(t, `spring.datasource.url=${POSTGRES_URL:jdbc:postgresql://localhost:5432/petclinic}
spring.datasource.username=petclinic_app
spring.datasource.azure.passwordless-enabled=true
spring.datasource.hikari.data-source-properties[authenticationPluginClassName]=`+AzurePostgreSQLPlugin+`
spring.datasource.hikari.data-source-properties[azure.managedIdentityEnabled]=true
spring.datasource.hikari.data-source-properties[azure.clientId]=${AZURE_CLIENT_ID:}
spring.datasource.hikari.data-source-properties[sslmode]=verify-full
spring.datasource.hikari.data-source-properties[sslrootcert]=/etc/ssl/certs/ca-certificates.crt
`)
	dependencies := Dependencies{PostgreSQL: true, AzureIdentity: true}
	intent, err := InferDatasource(config, dependencies, false)
	require.NoError(t, err)
	require.Equal(t, DatabasePostgreSQL, intent.Engine)
	require.Equal(t, DatabaseAuthenticationManagedIdentity, intent.Authentication)
	require.Equal(t, "petclinic", intent.Name)
	require.Equal(t, "petclinic_app", intent.Username)
	config.environment = map[string]string{
		"POSTGRES_URL":    "jdbc:postgresql://actual.postgres.database.azure.com:5432/petclinic",
		"AZURE_CLIENT_ID": testSpringClientID,
	}
	intent, err = InferDatasource(config, dependencies, true)
	require.NoError(t, err)
	require.True(t, intent.ClientIDConfigured)
	require.Equal(t, testSpringClientID, intent.ClientID)
	require.Equal(t, "actual.postgres.database.azure.com", intent.Host)
	require.Equal(t, 5432, intent.Port)
}

func TestSpringDatasourceUnresolvedSelectorsAreNotSyntheticPostgresOrH2(t *testing.T) {
	for _, selector := range []string{
		"spring.datasource.url=${POSTGRES_URL}",
		"spring.datasource.url=jdbc:postgresql://${HOST}/petclinic?sslmode=verify-full",
		"spring.datasource.url=jdbc:postgresql://actual.example/petclinic?sslmode=verify-full\n" +
			"spring.datasource.azure.passwordless-enabled=${AUTH}",
	} {
		config := datasourceProperties(t, selector+"\nspring.datasource.username=app\n"+
			"spring.datasource.hikari.data-source-properties[authenticationPluginClassName]="+AzurePostgreSQLPlugin+"\n"+
			"spring.datasource.hikari.data-source-properties[azure.managedIdentityEnabled]=true")
		deps := Dependencies{PostgreSQL: true, H2: true, AzureIdentity: true}
		intent, err := InferDatasource(config, deps, false)
		require.NoError(t, err)
		require.True(t, intent.SelectionPending)
		require.Empty(t, intent.Engine)
		require.Empty(t, intent.Authentication)
		require.Empty(t, intent.Host)
		require.Empty(t, intent.Name)
		_, err = InferDatasource(config, deps, true)
		require.Error(t, err)
		config.environment = map[string]string{
			"POSTGRES_URL": "jdbc:postgresql://actual.example/petclinic?sslmode=verify-full",
			"HOST":         "actual.example", "AUTH": "false",
		}
		intent, err = InferDatasource(config, deps, true)
		require.NoError(t, err)
		require.False(t, intent.SelectionPending)
		require.Equal(t, DatabasePostgreSQL, intent.Engine)
	}
}
func TestSpringDatasourceDriverAndHikariOverridePrecedence(t *testing.T) {
	config := datasourceProperties(t, `spring.datasource.url=jdbc:postgresql://unused.example/unused
spring.datasource.username=source_user
spring.datasource.hikari.jdbc-url=jdbc:postgresql://actual.example:5432/actual?\
sslmode=verify-full&user=url_user
spring.datasource.hikari.username=hikari_user
spring.datasource.hikari.data-source-properties[user]=map_user
spring.datasource.hikari.data-source-properties[PGHOST]=ignored.example
spring.datasource.hikari.data-source-properties[PGPORT]=6432
spring.datasource.hikari.data-source-properties[PGDBNAME]=ignored
spring.datasource.hikari.data-source-properties[authenticationPluginClassName]=`+AzurePostgreSQLPlugin+`
spring.datasource.hikari.data-source-properties[azure.managedIdentityEnabled]=true
`)
	intent, err := InferDatasource(config, Dependencies{PostgreSQL: true, AzureIdentity: true}, true)
	require.NoError(t, err)
	require.Equal(t, DatabaseAuthenticationManagedIdentity, intent.Authentication)
	require.Equal(t, "actual", intent.Name)
	require.Equal(t, "actual.example", intent.Host)
	require.Equal(t, 5432, intent.Port)
	require.Equal(t, "url_user", intent.Username)
}

func TestSpringDatasourceStarterUsesEffectiveManagedIdentitySelection(t *testing.T) {
	config := datasourceProperties(t, `spring.datasource.url=jdbc:postgresql://actual.example/petclinic?sslmode=verify-full
spring.datasource.username=app
spring.datasource.azure.passwordless-enabled=true
spring.cloud.azure.credential.managed-identity-enabled=true
spring.cloud.azure.credential.client-id=aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee
spring.datasource.azure.credential.client-id=`+testSpringClientID)
	intent, err := InferDatasource(config, Dependencies{
		PostgreSQL: true, AzureIdentity: true, AzureJDBC: true,
	}, true)
	require.NoError(t, err)
	require.Equal(t, DatabaseAuthenticationManagedIdentity, intent.Authentication)
	require.True(t, intent.ClientIDConfigured)
	require.Equal(t, testSpringClientID, intent.ClientID)
	config.properties[springPropertyKey("spring.datasource.password")] = "actual-password"
	_, err = InferDatasource(config, Dependencies{
		PostgreSQL: true, AzureIdentity: true, AzureJDBC: true,
	}, true)
	require.ErrorContains(t, err, "Entra managed identity")
}

func TestSpringDatasourceManagedIdentitySelectsSystemAssignedWithoutClientID(t *testing.T) {
	for name, text := range map[string]string{
		"direct plugin": `spring.datasource.url=jdbc:postgresql://actual.example/petclinic?sslmode=verify-full
spring.datasource.username=app
spring.datasource.hikari.data-source-properties[authenticationPluginClassName]=` + AzurePostgreSQLPlugin + `
spring.datasource.hikari.data-source-properties[azure.managedIdentityEnabled]=true`,
		"Spring Azure starter": `spring.datasource.url=jdbc:postgresql://actual.example/petclinic?sslmode=verify-full
spring.datasource.username=app
spring.datasource.azure.passwordless-enabled=true
spring.datasource.azure.credential.managed-identity-enabled=true`,
	} {
		t.Run(name, func(t *testing.T) {
			dependencies := Dependencies{PostgreSQL: true, AzureIdentity: true}
			if name == "Spring Azure starter" {
				dependencies.AzureJDBC = true
			}
			intent, err := InferDatasource(datasourceProperties(t, text), dependencies, true)
			require.NoError(t, err)
			require.Equal(t, DatabaseAuthenticationManagedIdentity, intent.Authentication)
			require.False(t, intent.ClientIDConfigured)
			require.Empty(t, intent.ClientID)
		})
	}
}

func TestSpringDatasourceManagedIdentityRejectsExplicitEmptyClientID(t *testing.T) {
	for _, clientID := range []string{"", "${AZURE_CLIENT_ID:}"} {
		const datasourcePrefix = `spring.datasource.url=` +
			`jdbc:postgresql://actual.example/petclinic?sslmode=verify-full
spring.datasource.username=app
spring.datasource.hikari.data-source-properties[authenticationPluginClassName]=`
		config := datasourceProperties(t, datasourcePrefix+AzurePostgreSQLPlugin+`
spring.datasource.hikari.data-source-properties[azure.managedIdentityEnabled]=true
spring.datasource.hikari.data-source-properties[azure.clientId]=`+clientID)
		_, err := InferDatasource(config, Dependencies{PostgreSQL: true, AzureIdentity: true}, true)
		require.ErrorContains(t, err, "explicitly configured")
	}
}

func TestSpringDatasourceDoesNotDefaultFailuresToH2(t *testing.T) {
	for name, text := range map[string]string{
		"missing":      "",
		"unknown":      "spring.datasource.url=jdbc:mysql://actual.example/petclinic",
		"test only H2": "spring.datasource.url=jdbc:h2:mem:petclinic",
		"no integration": "spring.datasource.url=jdbc:postgresql://actual.example/petclinic?sslmode=verify-full\n" +
			"spring.datasource.username=app\nspring.datasource.azure.passwordless-enabled=true",
		"multiple hosts": "spring.datasource.url=jdbc:postgresql://one.example,two.example/petclinic?sslmode=verify-full",
		"no password": "spring.datasource.url=jdbc:postgresql://actual.example/petclinic?sslmode=verify-full\n" +
			"spring.datasource.username=app",
		"insecure TLS": "spring.datasource.url=jdbc:postgresql://actual.example/petclinic?sslmode=require\n" +
			"spring.datasource.username=app\nspring.datasource.password=private-password",
		"URL userinfo": "spring.datasource.url=jdbc:postgresql://private-user:private-password@actual.example/petclinic",
		"repeated":     "spring.datasource.url=jdbc:postgresql://actual.example/petclinic?user=private-user&user=other",
		"external service": "spring.datasource.url=jdbc:postgresql://actual.example/petclinic" +
			"?service=private-service&sslmode=verify-full",
		"custom datasource": "spring.datasource.url=jdbc:postgresql://actual.example/petclinic\n" +
			"spring.datasource.hikari.data-source-class-name=custom.DataSource",
	} {
		t.Run(name, func(t *testing.T) {
			intent, err := InferDatasource(datasourceProperties(t, text), Dependencies{PostgreSQL: true}, true)
			require.Error(t, err)
			require.Nil(t, intent)
			for _, secret := range []string{"private-password", "private-user", "private-service"} {
				require.NotContains(t, err.Error(), secret)
			}
		})
	}
	intent, err := InferDatasource(datasourceProperties(t, "spring.datasource.url=jdbc:h2:mem:petclinic"),
		Dependencies{H2: true}, true)
	require.NoError(t, err)
	require.Equal(t, DatabaseH2, intent.Engine)
	require.False(t, intent.SelectionPending)

	// Pure H2 without PostgreSQL+Azure Entra runtime dependencies stays non-pending during preprovision.
	for _, deps := range []Dependencies{
		{H2: true},
		{H2: true, PostgreSQL: true},
	} {
		pureH2, err := InferDatasource(datasourceProperties(t, "spring.datasource.url=jdbc:h2:mem:petclinic"), deps, false)
		require.NoError(t, err)
		require.Equal(t, DatabaseH2, pureH2.Engine)
		require.False(t, pureH2.SelectionPending)
	}

	// H2 local default with PostgreSQL + Azure Entra dependencies (azure-identity-extensions or
	// spring-cloud-azure-starter-jdbc-postgresql) marks selection pending until deployment.
	for _, deps := range []Dependencies{
		{H2: true, PostgreSQL: true, AzureIdentity: true},
		{H2: true, PostgreSQL: true, AzureJDBC: true},
	} {
		multiDriverH2, err := InferDatasource(
			datasourceProperties(t, "spring.datasource.url=jdbc:h2:mem:petclinic"), deps, false,
		)
		require.NoError(t, err)
		require.Equal(t, DatabaseH2, multiDriverH2.Engine)
		require.True(t, multiDriverH2.SelectionPending)

		// Final verification with an H2 runtime config stays definitively H2.
		finalH2, err := InferDatasource(
			datasourceProperties(t, "spring.datasource.url=jdbc:h2:mem:petclinic"), deps, true,
		)
		require.NoError(t, err)
		require.Equal(t, DatabaseH2, finalH2.Engine)
		require.False(t, finalH2.SelectionPending)
	}
}

func TestSpringDatasourcePositivelyIdentifiesDatabaseFreeApplications(t *testing.T) {
	for _, final := range []bool{false, true} {
		intent, err := InferDatasource(datasourceProperties(t, "server.port=8080"),
			springDependenciesFromCoordinates([]string{"org.springframework.boot:spring-boot-starter-web"}), final)
		require.NoError(t, err)
		require.Equal(t, DatabaseNone, intent.Engine)
		require.Empty(t, intent.Authentication)
	}
	for _, configuration := range []string{
		"spring.datasource.username=",
		"spring.datasource.url=jdbc:postgresql://invalid",
		"spring.jpa.hibernate.ddl-auto=update",
		"spring.r2dbc.url=r2dbc:postgresql://invalid",
		"spring.data.mongodb.uri=mongodb://invalid",
	} {
		_, err := InferDatasource(datasourceProperties(t, configuration), Dependencies{}, true)
		require.Error(t, err, "database configuration must not become a database-free selection")
	}
	for _, coordinate := range []string{
		"org.springframework.boot:spring-boot-starter-jdbc",
		"org.springframework.boot:spring-boot-starter-data-jpa",
		"org.springframework:spring-jdbc",
		"com.zaxxer:HikariCP",
		"com.mysql:mysql-connector-j",
		"io.r2dbc:r2dbc-postgresql",
		"org.springframework.boot:spring-boot-starter-jooq",
		"org.jooq:jooq",
		"org.flywaydb:flyway-core",
		"org.liquibase:liquibase-core",
	} {
		dependencies := springDependenciesFromCoordinates([]string{coordinate})
		_, err := InferDatasource(datasourceProperties(t, ""), dependencies, true)
		require.Error(t, err, "missing or unsupported drivers must not become a database-free selection")
	}
	config := datasourceProperties(t, "")
	config.selectionPending = true
	intent, err := InferDatasource(config, Dependencies{}, false)
	require.NoError(t, err)
	require.True(t, intent.SelectionPending)
	require.Empty(t, intent.Engine)
	_, err = InferDatasource(config, Dependencies{}, true)
	require.Error(t, err)
}
