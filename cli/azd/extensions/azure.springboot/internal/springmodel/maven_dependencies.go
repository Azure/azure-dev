// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package springmodel

import (
	"cmp"
	"slices"
	"strings"
)

type resourceRule struct {
	kind           string
	groupID        string // optional exact groupId match; empty matches any groupId
	artifactExact  string // optional exact artifactId match
	artifactPrefix string // optional artifactId prefix match
}

// resourceClassificationRules maps Maven runtime/compile dependencies strictly to the initial
// 4 supported Azure resource kinds. All other runtime/compile dependencies are preserved in
// OtherDependencies.
var resourceClassificationRules = []resourceRule{
	// PostgreSQL
	{kind: ResourceKindPostgreSQL, groupID: "org.postgresql", artifactExact: "postgresql"},
	{kind: ResourceKindPostgreSQL, artifactExact: "spring-cloud-azure-starter-jdbc-postgresql"},
	{kind: ResourceKindPostgreSQL, artifactExact: "r2dbc-postgresql"},

	// Azure Storage
	{kind: ResourceKindAzureStorage, artifactPrefix: "spring-cloud-azure-starter-storage"},
	{kind: ResourceKindAzureStorage, artifactExact: "azure-spring-boot-starter-storage"},
	{kind: ResourceKindAzureStorage, artifactExact: "azure-storage-blob"},
	{kind: ResourceKindAzureStorage, artifactExact: "azure-storage-queue"},
	{kind: ResourceKindAzureStorage, artifactExact: "azure-storage-file-share"},

	// Azure Service Bus
	{kind: ResourceKindAzureServiceBus, artifactPrefix: "spring-cloud-azure-starter-servicebus"},
	{kind: ResourceKindAzureServiceBus, artifactPrefix: "azure-spring-boot-starter-servicebus"},
	{kind: ResourceKindAzureServiceBus, artifactExact: "azure-messaging-servicebus"},

	// Azure Key Vault
	{kind: ResourceKindAzureKeyVault, artifactPrefix: "spring-cloud-azure-starter-keyvault"},
	{kind: ResourceKindAzureKeyVault, artifactPrefix: "azure-spring-boot-starter-keyvault"},
	{kind: ResourceKindAzureKeyVault, artifactPrefix: "azure-security-keyvault-"},
}

func matchResourceKind(groupID, artifactID string) (string, bool) {
	groupLower := strings.ToLower(strings.TrimSpace(groupID))
	artifactLower := strings.ToLower(strings.TrimSpace(artifactID))
	for _, rule := range resourceClassificationRules {
		if rule.groupID != "" && groupLower != rule.groupID {
			continue
		}
		if rule.artifactExact != "" && artifactLower == rule.artifactExact {
			return rule.kind, true
		}
		if rule.artifactPrefix != "" && strings.HasPrefix(artifactLower, rule.artifactPrefix) {
			return rule.kind, true
		}
	}
	return "", false
}

// classifyMavenDependencies splits effective Maven dependencies into recognized Azure resources
// and other runtime/compile dependencies, excluding test and system scopes.
func classifyMavenDependencies(deps []MavenDependency) ([]DetectedResource, []MavenDependency) {
	var resources []DetectedResource
	var other []MavenDependency

	for _, dep := range deps {
		scope := strings.ToLower(strings.TrimSpace(dep.Scope))
		if scope == "test" || scope == "system" {
			continue
		}
		if kind, ok := matchResourceKind(dep.GroupID, dep.ArtifactID); ok {
			resources = append(resources, DetectedResource{
				Kind:       kind,
				GroupID:    dep.GroupID,
				ArtifactID: dep.ArtifactID,
				Version:    dep.Version,
				Scope:      dep.Scope,
				Provenance: dep.Provenance,
			})
			continue
		}
		other = append(other, dep)
	}

	sortDetectedResources(resources)
	sortMavenDependencies(other)
	return resources, other
}

func sortDetectedResources(resources []DetectedResource) {
	slices.SortFunc(resources, func(a, b DetectedResource) int {
		if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		if c := cmp.Compare(a.GroupID, b.GroupID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ArtifactID, b.ArtifactID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Version, b.Version); c != 0 {
			return c
		}
		return cmp.Compare(a.Scope, b.Scope)
	})
}

func sortMavenDependencies(deps []MavenDependency) {
	slices.SortFunc(deps, func(a, b MavenDependency) int {
		if c := cmp.Compare(a.GroupID, b.GroupID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ArtifactID, b.ArtifactID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Version, b.Version); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Scope, b.Scope); c != 0 {
			return c
		}
		return cmp.Compare(a.Type, b.Type)
	})
}
