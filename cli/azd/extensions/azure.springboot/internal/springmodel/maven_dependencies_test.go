// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package springmodel

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClassifyMavenDependenciesInitialFourResources(t *testing.T) {
	prov := Provenance{SourceFile: "pom.xml", Kind: ProvenancePOMDependency}
	mkDep := func(group, artifact, scope string) MavenDependency {
		return MavenDependency{GroupID: group, ArtifactID: artifact, Scope: scope, Provenance: prov}
	}
	deps := []MavenDependency{
		// Initial 4 Azure resource kinds
		mkDep("org.postgresql", "postgresql", "runtime"),
		mkDep("com.azure.spring", "spring-cloud-azure-starter-jdbc-postgresql", "compile"),
		mkDep("org.postgresql", "r2dbc-postgresql", "runtime"),
		mkDep("com.azure.spring", "spring-cloud-azure-starter-storage-blob", "compile"),
		mkDep("com.azure", "azure-storage-queue", "compile"),
		mkDep("com.azure.spring", "spring-cloud-azure-starter-servicebus", "compile"),
		mkDep("com.azure", "azure-messaging-servicebus", "compile"),
		mkDep("com.azure.spring", "spring-cloud-azure-starter-keyvault-secrets", "compile"),
		mkDep("com.azure", "azure-security-keyvault-keys", "compile"),

		// Excluded scopes (must be omitted from both Resources and OtherDependencies)
		mkDep("org.postgresql", "postgresql", "test"),
		mkDep("com.azure", "azure-storage-blob", "system"),
		mkDep("org.springframework.boot", "spring-boot-starter-test", "test"),

		// Other runtime/compile dependencies (must all be preserved deterministically)
		mkDep("com.mysql", "mysql-connector-j", "runtime"),
		mkDep("org.springframework.boot", "spring-boot-starter-data-redis", "compile"),
		mkDep("org.springframework.boot", "spring-boot-starter-data-mongodb", "compile"),
		mkDep("com.azure.spring", "spring-cloud-azure-starter-cosmos", "compile"),
		mkDep("com.azure.spring", "spring-cloud-azure-starter-eventhubs", "compile"),
		mkDep("org.springframework.cloud", "spring-cloud-config-server", "compile"),
		mkDep("org.springframework.cloud", "spring-cloud-starter-netflix-eureka-server", "compile"),
		mkDep("org.springframework.ai", "spring-ai-azure-openai-spring-boot-starter", "compile"),
		mkDep("org.springframework.cloud", "spring-cloud-starter-gateway", "compile"),
		mkDep("de.codecentric", "spring-boot-admin-server", "compile"),
		{
			GroupID: "org.springframework.boot", ArtifactID: "spring-boot-starter-webmvc",
			Version: "5.0.0", Scope: "compile", Provenance: prov,
		},
	}

	resources, other := classifyMavenDependencies(deps)

	require.Len(t, resources, 9)
	kinds := map[string]int{}
	for _, r := range resources {
		kinds[r.Kind]++
		require.NotEqual(t, "test", r.Scope)
		require.NotEqual(t, "system", r.Scope)
	}
	require.Equal(t, 3, kinds[ResourceKindPostgreSQL])
	require.Equal(t, 2, kinds[ResourceKindAzureStorage])
	require.Equal(t, 2, kinds[ResourceKindAzureServiceBus])
	require.Equal(t, 2, kinds[ResourceKindAzureKeyVault])

	require.Len(t, other, 11)
	otherArtifacts := make([]string, len(other))
	for i, dep := range other {
		otherArtifacts[i] = dep.ArtifactID
		require.Equal(t, "pom.xml", dep.Provenance.SourceFile)
	}
	require.Contains(t, otherArtifacts, "mysql-connector-j")
	require.Contains(t, otherArtifacts, "spring-boot-starter-data-redis")
	require.Contains(t, otherArtifacts, "spring-boot-starter-data-mongodb")
	require.Contains(t, otherArtifacts, "spring-cloud-azure-starter-cosmos")
	require.Contains(t, otherArtifacts, "spring-cloud-azure-starter-eventhubs")
	require.Contains(t, otherArtifacts, "spring-cloud-config-server")
	require.Contains(t, otherArtifacts, "spring-cloud-starter-netflix-eureka-server")
	require.Contains(t, otherArtifacts, "spring-ai-azure-openai-spring-boot-starter")
	require.Contains(t, otherArtifacts, "spring-cloud-starter-gateway")
	require.Contains(t, otherArtifacts, "spring-boot-admin-server")
	require.Contains(t, otherArtifacts, "spring-boot-starter-webmvc")
}
