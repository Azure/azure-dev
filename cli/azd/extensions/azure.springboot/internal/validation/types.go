// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package validation

import (
	"context"
	"strings"
	"time"
)

const (
	// ResourceCompatibilityRuleID is the stable rule identifier registered with azd core.
	ResourceCompatibilityRuleID = "springboot_resource_compatibility"

	// Target ARM resource types checked prior to provisioning.
	ResourceTypePostgresFlexibleServer = "Microsoft.DBforPostgreSQL/flexibleServers"
	ResourceTypeManagedEnvironment     = "Microsoft.App/managedEnvironments"
	ResourceTypeContainerRegistry      = "Microsoft.ContainerRegistry/registries"

	// Azure resource provider namespaces and resource type names.
	providerNamespacePostgres = "Microsoft.DBforPostgreSQL"
	providerResourcePostgres  = "flexibleServers"
	providerNamespaceApp      = "Microsoft.App"
	providerResourceAppEnv    = "managedEnvironments"
	providerNamespaceACR      = "Microsoft.ContainerRegistry"
	providerResourceACR       = "registries"

	// Stable diagnostic identifiers returned in ValidationCheckResult.DiagnosticId.
	DiagnosticLocationUnsupported          = "springboot_resource_location_unsupported"
	DiagnosticPostgresLocationDisabled     = "springboot_postgres_location_disabled"
	DiagnosticPostgresTierUnsupported      = "springboot_postgres_tier_unsupported"
	DiagnosticPostgresVersionUnsupported   = "springboot_postgres_version_unsupported"
	DiagnosticPostgresSKUUnsupported       = "springboot_postgres_sku_unsupported"
	DiagnosticPostgresHAUnsupported        = "springboot_postgres_ha_unsupported"
	DiagnosticACRSKUInvalid                = "springboot_acr_sku_invalid"
	DiagnosticResourceUncertain            = "springboot_resource_config_uncertain"
	DiagnosticLookupIncomplete             = "springboot_capability_lookup_incomplete"
	DiagnosticSubscriptionMissing          = "springboot_subscription_missing"
	DiagnosticPredictedResourcesUnreadable = "springboot_predicted_resources_unreadable"

	// defaultLookupTimeout bounds live Azure capability queries inside core's 60s validation timeout.
	defaultLookupTimeout = 25 * time.Second
)

// TargetResource represents a predicted Azure resource relevant to Spring Boot provisioning.
type TargetResource struct {
	ResourceType           string
	Name                   string
	SubscriptionID         string
	SubscriptionDynamic    bool
	ResourceGroup          string
	ResourceGroupDynamic   bool
	EligibilityDynamic     bool
	DeploymentNameDynamic  bool
	Location               string
	LocationExplicit       bool
	LocationDynamic        bool
	SKUName                string
	SKUNameDynamic         bool
	SKUTier                string
	SKUTierDynamic         bool
	PostgresVersion        string
	PostgresVersionDynamic bool
	PostgresHAMode         string
	PostgresHAModeDynamic  bool
	fromShortCircuited     bool
}

// PostgresLocationCapabilities captures PostgreSQL Flexible Server capabilities for a single region.
type PostgresLocationCapabilities struct {
	Location                      string
	LocationAvailable             bool
	HasEditions                   bool
	EditionsIncomplete            bool
	HasSupportedHAModes           bool
	SupportedHAModesIncomplete    bool
	HasZoneRedundantHAFlag        bool
	ZoneRedundantHAFlagIncomplete bool
	ZoneRedundantHASupported      bool
	SupportedHAModes              map[string]string
	Editions                      map[string]*PostgresEditionCapability
}

// PostgresEditionCapability describes a server edition (tier) in a region.
type PostgresEditionCapability struct {
	Name               string
	Available          bool
	HasVersions        bool
	VersionsIncomplete bool
	Versions           map[string]*PostgresVersionCapability
}

// PostgresVersionCapability describes a PostgreSQL major version under an edition in a region.
type PostgresVersionCapability struct {
	Name           string
	Available      bool
	HasSKUs        bool
	SKUsIncomplete bool
	SKUs           map[string]*PostgresSKUCapability
}

// PostgresSKUCapability describes a compute SKU under an edition and version in a region.
type PostgresSKUCapability struct {
	Name      string
	Available bool
}

// CapabilityClient retrieves Azure resource provider locations and PostgreSQL capabilities.
type CapabilityClient interface {
	ProviderLocations(
		ctx context.Context,
		subscriptionID string,
		namespace string,
		resourceType string,
	) (map[string]string, error)
	PostgresCapabilities(
		ctx context.Context,
		subscriptionID string,
		location string,
	) (*PostgresLocationCapabilities, error)
}

// NormalizeLocation normalizes an Azure region string for case- and space-insensitive matching.
func NormalizeLocation(raw string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), " ", ""))
}
