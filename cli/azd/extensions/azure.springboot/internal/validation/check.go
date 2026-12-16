// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package validation

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"azurespringboot/internal/exterrors"
	"azurespringboot/internal/springmodel"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

const (
	maxSuggestedItems = 5
	azdEnvironmentEnv = "AZD_ENVIRONMENT"
)

// ResourceCompatibilityChecker validates predicted Spring Boot Azure resources for
// region and SKU compatibility before ARM provisioning starts.
type ResourceCompatibilityChecker struct {
	envStore            springmodel.EnvironmentStore
	envValuesByName     func(ctx context.Context, envName string) (map[string]string, error)
	projectGetter       func(ctx context.Context) (*azdext.ProjectConfig, error)
	newCapabilityClient func() CapabilityClient
	lookupTimeout       time.Duration
}

// NewResourceCompatibilityChecker constructs a ValidationCheckProvider wired to azd's gRPC client.
func NewResourceCompatibilityChecker(
	client *azdext.AzdClient,
	envStore springmodel.EnvironmentStore,
) *ResourceCompatibilityChecker {
	if envStore == nil && client != nil {
		envStore = springmodel.NewGrpcEnvironmentStore(client)
	}
	var byName func(context.Context, string) (map[string]string, error)
	if client != nil {
		byName = func(ctx context.Context, envName string) (map[string]string, error) {
			resp, err := client.Environment().GetValues(ctx, &azdext.GetEnvironmentRequest{Name: envName})
			if err != nil {
				return nil, fmt.Errorf("getting values for azd environment %q: %w", envName, err)
			}
			values := make(map[string]string, len(resp.GetKeyValues())+1)
			for _, pair := range resp.GetKeyValues() {
				if pair != nil {
					values[pair.GetKey()] = pair.GetValue()
				}
			}
			values["AZURE_ENV_NAME"] = envName
			return values, nil
		}
	}
	return &ResourceCompatibilityChecker{
		envStore:        envStore,
		envValuesByName: byName,
		projectGetter: func(ctx context.Context) (*azdext.ProjectConfig, error) {
			if client == nil {
				return nil, fmt.Errorf("azd client is not initialized")
			}
			resp, err := client.Project().Get(ctx, &azdext.EmptyRequest{})
			if err != nil {
				return nil, err
			}
			return resp.GetProject(), nil
		},
		newCapabilityClient: func() CapabilityClient {
			return NewAzureCapabilityClient(client)
		},
		lookupTimeout: defaultLookupTimeout,
	}
}

// Validate checks predicted PostgreSQL Flexible Server, Container Apps Managed Environment,
// and Container Registry resources for Spring Boot projects.
func (c *ResourceCompatibilityChecker) Validate(
	ctx context.Context,
	valCtx *azdext.ValidationContext,
	_ *azdext.ValidationCheckRequest,
) (*azdext.ValidationCheckResponse, error) {
	project, err := c.projectGetter(ctx)
	if err != nil {
		return &azdext.ValidationCheckResponse{
			Results: []*azdext.ValidationCheckResult{
				warningResult(
					DiagnosticLookupIncomplete,
					fmt.Sprintf(
						"Could not load project configuration to verify Spring Boot resource compatibility: %v",
						exterrors.NonDisclosureError(err),
					),
					"Verify your azure.yaml configuration or rerun provisioning.",
				),
			},
		}, nil
	}

	// Eligibility gate: only run for projects with at least one host: springbootapp service.
	if len(springmodel.SpringServices(project)) == 0 {
		return &azdext.ValidationCheckResponse{}, nil
	}

	if valCtx == nil {
		return &azdext.ValidationCheckResponse{
			Results: []*azdext.ValidationCheckResult{
				warningResult(
					DiagnosticPredictedResourcesUnreadable,
					"Provisioning validation context was empty; "+
						"Azure resource SKU and location compatibility could not be verified.",
					"Proceeding without pre-provision compatibility verification.",
				),
			},
		}, nil
	}

	envLocation, _ := valCtx.EnvLocation()
	var targets []TargetResource
	if rawPredicted, ok := valCtx.PredictedResources(); ok {
		parsedTargets, err := extractTargetResourcesFromRawPredicted(rawPredicted, envLocation)
		if err != nil {
			return &azdext.ValidationCheckResponse{
				Results: []*azdext.ValidationCheckResult{
					warningResult(
						DiagnosticPredictedResourcesUnreadable,
						fmt.Sprintf(
							"Could not parse predicted ARM resources to verify SKU and location compatibility: %v",
							exterrors.NonDisclosureError(err),
						),
						"Verify your Bicep templates compile cleanly before provisioning.",
					),
				},
			}, nil
		}
		targets = parsedTargets
	}

	subscriptionID, rootResourceGroup, subWarning := c.resolveEnvironmentScope(ctx, valCtx)

	if armTemplate, ok := valCtx.ARMTemplate(); ok && len(armTemplate) > 0 {
		armParams, _ := valCtx.ARMParameters()
		rawSnapshot, _ := valCtx.ResourcesSnapshot()
		fallback := extractResourcesFromARMTemplateForSnapshot(
			armTemplate,
			armParams,
			envLocation,
			rawSnapshot,
			subscriptionID,
			rootResourceGroup,
		)
		targets = mergeFallbackTargets(targets, fallback, subscriptionID)
	}
	if len(targets) == 0 {
		return &azdext.ValidationCheckResponse{}, nil
	}

	timeout := c.lookupTimeout
	if timeout <= 0 {
		timeout = defaultLookupTimeout
	}
	lookupCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	capClient := c.newCapabilityClient()
	var results []*azdext.ValidationCheckResult
	if subWarning != nil {
		results = append(results, subWarning)
	}

	for _, target := range targets {
		results = append(results, c.validateTarget(lookupCtx, capClient, subscriptionID, target)...)
	}

	return &azdext.ValidationCheckResponse{Results: results}, nil
}

func (c *ResourceCompatibilityChecker) resolveEnvironmentScope(
	ctx context.Context,
	valCtx *azdext.ValidationContext,
) (subscriptionID string, resourceGroup string, warning *azdext.ValidationCheckResult) {
	if valCtx != nil {
		if rg, ok := valCtx.ResourceGroup(); ok && strings.TrimSpace(rg) != "" {
			resourceGroup = strings.TrimSpace(rg)
		}
		if subID, ok := valCtx.SubscriptionID(); ok && strings.TrimSpace(subID) != "" {
			subscriptionID = strings.TrimSpace(subID)
		}
	}

	var values map[string]string
	var err error
	selectedEnv := ""
	if valCtx != nil {
		if name, ok := valCtx.EnvName(); ok {
			selectedEnv = strings.TrimSpace(name)
		}
	}
	if selectedEnv == "" {
		selectedEnv = strings.TrimSpace(os.Getenv(azdEnvironmentEnv))
	}

	switch {
	case selectedEnv != "" && c.envValuesByName != nil:
		values, err = c.envValuesByName(ctx, selectedEnv)
	case c.envStore != nil:
		_, values, err = c.envStore.Values(ctx)
	default:
		if subscriptionID == "" {
			if envSub, ok := springmodel.EnvironmentLookup(nil)(springmodel.AzureSubscriptionIDEnv); ok {
				subscriptionID = strings.TrimSpace(envSub)
			}
		}
		if resourceGroup == "" {
			if envRG, ok := springmodel.EnvironmentLookup(nil)(springmodel.AzureResourceGroupEnv); ok {
				resourceGroup = strings.TrimSpace(envRG)
			}
		}
		if subscriptionID == "" {
			return "", resourceGroup, warningResult(
				DiagnosticSubscriptionMissing,
				"AZURE_SUBSCRIPTION_ID is unavailable; "+
					"Azure region and SKU compatibility could not be verified before provisioning.",
				"Select an Azure subscription (azd env set AZURE_SUBSCRIPTION_ID <id>) to enable compatibility checks.",
			)
		}
		return subscriptionID, resourceGroup, nil
	}

	if err != nil {
		if subscriptionID != "" {
			return subscriptionID, resourceGroup, nil
		}
		return "", resourceGroup, warningResult(
			DiagnosticLookupIncomplete,
			fmt.Sprintf(
				"Could not read azd environment values to resolve AZURE_SUBSCRIPTION_ID: %v",
				exterrors.NonDisclosureError(err),
			),
			"Ensure an azd environment is selected and AZURE_SUBSCRIPTION_ID is set.",
		)
	}

	lookup := springmodel.EnvironmentLookup(values)
	if resourceGroup == "" {
		if rawRG, ok := lookup(springmodel.AzureResourceGroupEnv); ok {
			resourceGroup = strings.TrimSpace(rawRG)
		}
	}
	if subscriptionID == "" {
		if rawSub, ok := lookup(springmodel.AzureSubscriptionIDEnv); ok {
			subscriptionID = strings.TrimSpace(rawSub)
		}
	}
	if subscriptionID == "" {
		return "", resourceGroup, warningResult(
			DiagnosticSubscriptionMissing,
			"AZURE_SUBSCRIPTION_ID is not set in the current azd environment; "+
				"Azure region and SKU compatibility could not be verified before provisioning.",
			"Set AZURE_SUBSCRIPTION_ID in your azd environment to enable pre-provision compatibility checks.",
		)
	}

	return subscriptionID, resourceGroup, nil
}

func (c *ResourceCompatibilityChecker) validateTarget(
	ctx context.Context,
	capClient CapabilityClient,
	rootSubscriptionID string,
	target TargetResource,
) []*azdext.ValidationCheckResult {
	var results []*azdext.ValidationCheckResult

	if target.EligibilityDynamic {
		return []*azdext.ValidationCheckResult{
			warningResult(
				DiagnosticResourceUncertain,
				fmt.Sprintf(
					"Could not verify deployment eligibility for %s %q because its condition or "+
						"copy count is unresolved before deployment.",
					target.ResourceType,
					displayResourceName(target.Name),
				),
				"Use concrete condition and copy count values for deterministic pre-provision validation.",
			),
		}
	}

	if target.DeploymentNameDynamic {
		return []*azdext.ValidationCheckResult{
			warningResult(
				DiagnosticResourceUncertain,
				fmt.Sprintf(
					"Could not verify whether %s %q belongs to a short-circuited nested deployment "+
						"because its parent deployment name or scope is unresolved before deployment.",
					target.ResourceType,
					displayResourceName(target.Name),
				),
				"Use concrete nested deployment name, subscription, and resource group values "+
					"for deterministic pre-provision validation.",
			),
		}
	}

	// Always validate static ACR SKU values even if location is dynamic or subscription is unavailable.
	if target.ResourceType == ResourceTypeContainerRegistry {
		results = append(results, validateACRSKU(target)...)
	}

	if target.LocationDynamic {
		results = append(results, warningResult(
			DiagnosticResourceUncertain,
			fmt.Sprintf(
				"Could not verify region compatibility for %s %q because its location (%q) "+
					"is unresolved before deployment.",
				target.ResourceType,
				displayResourceName(target.Name),
				target.Location,
			),
			"Specify a concrete Azure region or verify resource availability in the target region.",
		))
		return results
	}

	if target.SubscriptionDynamic {
		results = append(results, warningResult(
			DiagnosticResourceUncertain,
			fmt.Sprintf(
				"Could not verify subscription-scoped compatibility for %s %q because its target "+
					"subscription is unresolved before deployment.",
				target.ResourceType,
				displayResourceName(target.Name),
			),
			"Use a concrete subscription ID or verify resource availability in the target subscription.",
		))
		return results
	}

	subscriptionID := rootSubscriptionID
	if target.SubscriptionID != "" {
		subscriptionID = target.SubscriptionID
	}
	if subscriptionID == "" {
		return results
	}

	namespace, resourceType := providerCoordinates(target.ResourceType)
	locations, err := capClient.ProviderLocations(ctx, subscriptionID, namespace, resourceType)
	if err != nil {
		results = append(results, warningResult(
			DiagnosticLookupIncomplete,
			fmt.Sprintf(
				"Could not verify whether %s is supported in %q for %q (lookup incomplete): %v",
				target.ResourceType,
				target.Location,
				displayResourceName(target.Name),
				exterrors.NonDisclosureError(err),
			),
			"Check your Azure authentication and network connectivity, or rerun provisioning.",
		))
		return results
	}

	normLoc := NormalizeLocation(target.Location)
	if len(locations) > 0 {
		if _, supported := locations[normLoc]; !supported {
			results = append(results, errorResult(
				DiagnosticLocationUnsupported,
				fmt.Sprintf(
					"%s %q cannot be provisioned in region %q because the resource type "+
						"is not supported in that region for this subscription.",
					target.ResourceType,
					displayResourceName(target.Name),
					target.Location,
				),
				suggestSupportedRegion(target.LocationExplicit, locations),
			))
			return results
		}
	}

	if target.ResourceType == ResourceTypePostgresFlexibleServer {
		results = append(results, c.validatePostgresCapabilities(ctx, capClient, subscriptionID, target)...)
	}

	return results
}

func (c *ResourceCompatibilityChecker) validatePostgresCapabilities(
	ctx context.Context,
	capClient CapabilityClient,
	subscriptionID string,
	target TargetResource,
) []*azdext.ValidationCheckResult {
	caps, err := capClient.PostgresCapabilities(ctx, subscriptionID, target.Location)
	if err != nil {
		return []*azdext.ValidationCheckResult{
			warningResult(
				DiagnosticLookupIncomplete,
				fmt.Sprintf(
					"Could not verify PostgreSQL Flexible Server capabilities in %q for %q (lookup incomplete): %v",
					target.Location,
					displayResourceName(target.Name),
					exterrors.NonDisclosureError(err),
				),
				"Check your Azure authentication and network connectivity, or rerun provisioning.",
			),
		}
	}

	if caps == nil || !caps.LocationAvailable {
		return []*azdext.ValidationCheckResult{
			errorResult(
				DiagnosticPostgresLocationDisabled,
				fmt.Sprintf(
					"PostgreSQL Flexible Server %q cannot be provisioned in region %q "+
						"because PostgreSQL Flexible Server provisioning is restricted or disabled "+
						"in this region for the selected subscription.",
					displayResourceName(target.Name),
					target.Location,
				),
				"Choose a different Azure region (update AZURE_LOCATION or the server's location property) "+
					"or request regional quota access for this subscription.",
			),
		}
	}

	var results []*azdext.ValidationCheckResult

	var dynamicFields []string
	if target.SKUTierDynamic {
		dynamicFields = append(dynamicFields, "sku.tier")
	}
	if target.SKUNameDynamic {
		dynamicFields = append(dynamicFields, "sku.name")
	}
	if target.PostgresVersionDynamic {
		dynamicFields = append(dynamicFields, "properties.version")
	}
	if target.PostgresHAModeDynamic {
		dynamicFields = append(dynamicFields, "properties.highAvailability.mode")
	}
	if len(dynamicFields) > 0 {
		results = append(results, warningResult(
			DiagnosticResourceUncertain,
			fmt.Sprintf(
				"Could not verify %s for PostgreSQL Flexible Server %q in %q "+
					"because the template uses unresolved ARM expressions.",
				strings.Join(dynamicFields, ", "),
				displayResourceName(target.Name),
				target.Location,
			),
			"Use concrete parameter values if you want azd to verify PostgreSQL SKU and version compatibility locally.",
		))
	}

	// Validate edition/tier, version, and compute SKU when edition metadata is present.
	var matchedEdition *PostgresEditionCapability
	tierCheckedAndFailed := false
	versionCheckedAndFailed := false

	needsEditionData := (target.SKUTier != "" && !target.SKUTierDynamic) ||
		(target.PostgresVersion != "" && !target.PostgresVersionDynamic) ||
		(target.SKUName != "" && !target.SKUNameDynamic)
	if needsEditionData && !caps.HasEditions {
		results = append(results, warningResult(
			DiagnosticLookupIncomplete,
			fmt.Sprintf(
				"Azure capability response for %q did not include PostgreSQL tier/SKU metadata for %q "+
					"(verification incomplete).",
				target.Location,
				displayResourceName(target.Name),
			),
			"Verify the requested PostgreSQL tier, version, and SKU in Azure or rerun provisioning.",
		))
	} else {
		if target.SKUTier != "" && !target.SKUTierDynamic {
			ed, ok := caps.Editions[strings.ToLower(target.SKUTier)]
			if !ok || !ed.Available {
				tierCheckedAndFailed = true
				if caps.EditionsIncomplete {
					results = append(results, warningResult(
						DiagnosticLookupIncomplete,
						fmt.Sprintf(
							"Azure capability response for %q had incomplete PostgreSQL tier metadata "+
								"for %q (verification incomplete).",
							target.Location,
							displayResourceName(target.Name),
						),
						"Verify the requested PostgreSQL tier in Azure or rerun provisioning.",
					))
				} else {
					availableTiers := availableEditionNames(caps)
					suggestion := "Choose a supported tier or a different Azure region."
					if len(availableTiers) > 0 {
						suggestion = fmt.Sprintf(
							"Use an available tier in %s (%s) or choose another Azure region.",
							target.Location,
							strings.Join(availableTiers, ", "),
						)
					}
					results = append(results, errorResult(
						DiagnosticPostgresTierUnsupported,
						fmt.Sprintf(
							"PostgreSQL Flexible Server %q requests tier %q, which is not available in %q "+
								"for this subscription.",
							displayResourceName(target.Name),
							target.SKUTier,
							target.Location,
						),
						suggestion,
					))
				}
			} else {
				matchedEdition = ed
			}
		}

		// Validate PostgreSQL major version if explicitly set.
		if target.PostgresVersion != "" && !target.PostgresVersionDynamic && !tierCheckedAndFailed {
			if !isVersionAvailable(caps, matchedEdition, target.PostgresVersion) {
				versionCheckedAndFailed = true
				if !hasCompleteVersionData(caps, matchedEdition) {
					results = append(results, warningResult(
						DiagnosticLookupIncomplete,
						fmt.Sprintf(
							"Azure capability response for %q did not include complete PostgreSQL version "+
								"metadata for %q (verification incomplete).",
							target.Location,
							displayResourceName(target.Name),
						),
						"Verify the requested PostgreSQL major version in Azure or rerun provisioning.",
					))
				} else {
					availableVersions := availableVersionNames(caps, matchedEdition)
					suggestion := "Choose a supported PostgreSQL major version or another Azure region."
					if len(availableVersions) > 0 {
						suggestion = fmt.Sprintf(
							"Use an available PostgreSQL version in %s (%s) or choose another Azure region.",
							target.Location,
							strings.Join(availableVersions, ", "),
						)
					}
					results = append(results, errorResult(
						DiagnosticPostgresVersionUnsupported,
						fmt.Sprintf(
							"PostgreSQL Flexible Server %q requests version %q, which is not available in %q%s "+
								"for this subscription.",
							displayResourceName(target.Name),
							target.PostgresVersion,
							target.Location,
							formatTierContext(matchedEdition),
						),
						suggestion,
					))
				}
			}
		}

		// Validate compute SKU if explicitly set.
		if target.SKUName != "" && !target.SKUNameDynamic && !tierCheckedAndFailed && !versionCheckedAndFailed {
			versionFilter := ""
			if !target.PostgresVersionDynamic {
				versionFilter = target.PostgresVersion
			}
			if !isSKUAvailable(caps, matchedEdition, versionFilter, target.SKUName) {
				if !hasCompleteSKUData(caps, matchedEdition, versionFilter) {
					results = append(results, warningResult(
						DiagnosticLookupIncomplete,
						fmt.Sprintf(
							"Azure capability response for %q did not include complete PostgreSQL SKU "+
								"metadata for %q (verification incomplete).",
							target.Location,
							displayResourceName(target.Name),
						),
						"Verify the requested PostgreSQL SKU in Azure or rerun provisioning.",
					))
				} else {
					suggestions := suggestSameRegionSKUs(caps, matchedEdition, versionFilter)
					suggestion := fmt.Sprintf(
						"Choose a different Azure region where %s is available, or select a supported SKU in %s.",
						target.SKUName,
						target.Location,
					)
					if len(suggestions) > 0 {
						suggestion = fmt.Sprintf(
							"Use a compatible SKU available in %s (for example: %s), or choose a different Azure region.",
							target.Location,
							strings.Join(suggestions, ", "),
						)
					}
					results = append(results, errorResult(
						DiagnosticPostgresSKUUnsupported,
						fmt.Sprintf(
							"PostgreSQL Flexible Server %q requests SKU %q%s, which is not available in %q "+
								"for this subscription.",
							displayResourceName(target.Name),
							target.SKUName,
							formatTierAndVersionContext(matchedEdition, versionFilter),
							target.Location,
						),
						suggestion,
					))
				}
			}
		}
	}

	// Validate High Availability mode if explicitly set and not Disabled.
	if target.PostgresHAMode != "" && !target.PostgresHAModeDynamic &&
		!strings.EqualFold(target.PostgresHAMode, "Disabled") {
		if strings.EqualFold(target.SKUTier, "Burstable") ||
			(matchedEdition != nil && strings.EqualFold(matchedEdition.Name, "Burstable")) {
			results = append(results, errorResult(
				DiagnosticPostgresHAUnsupported,
				fmt.Sprintf(
					"PostgreSQL Flexible Server %q requests highAvailability.mode %q on the Burstable tier, "+
						"which does not support High Availability in Azure.",
					displayResourceName(target.Name),
					target.PostgresHAMode,
				),
				"Set highAvailability.mode to Disabled for the Burstable tier, "+
					"or switch to a GeneralPurpose or MemoryOptimized tier.",
			))
		} else if !isHAModeSupported(caps, target.PostgresHAMode) {
			if !hasHAModeEvidence(caps, target.PostgresHAMode) {
				results = append(results, warningResult(
					DiagnosticLookupIncomplete,
					fmt.Sprintf(
						"Azure capability response for %q did not include complete High Availability metadata "+
							"for mode %q on %q (verification incomplete).",
						target.Location,
						target.PostgresHAMode,
						displayResourceName(target.Name),
					),
					"Verify High Availability support for this region in Azure or rerun provisioning.",
				))
			} else {
				supported := supportedHAModeNames(caps)
				suggestion := fmt.Sprintf(
					"Set highAvailability.mode to Disabled in %s, or choose a region that supports %s.",
					target.Location,
					target.PostgresHAMode,
				)
				if len(supported) > 0 {
					suggestion = fmt.Sprintf(
						"Use a supported highAvailability.mode in %s (%s, or Disabled), "+
							"or choose a region that supports %s.",
						target.Location,
						strings.Join(supported, ", "),
						target.PostgresHAMode,
					)
				}
				results = append(results, errorResult(
					DiagnosticPostgresHAUnsupported,
					fmt.Sprintf(
						"PostgreSQL Flexible Server %q requests highAvailability.mode %q, "+
							"which is not supported in %q for this subscription.",
						displayResourceName(target.Name),
						target.PostgresHAMode,
						target.Location,
					),
					suggestion,
				))
			}
		}
	}

	return results
}

func validateACRSKU(target TargetResource) []*azdext.ValidationCheckResult {
	if target.SKUNameDynamic {
		return []*azdext.ValidationCheckResult{
			warningResult(
				DiagnosticResourceUncertain,
				fmt.Sprintf(
					"Could not verify SKU for %s %q because sku.name (%q) is unresolved before deployment.",
					target.ResourceType,
					displayResourceName(target.Name),
					target.SKUName,
				),
				"Use a concrete Container Registry SKU (Basic, Standard, or Premium) for local verification.",
			),
		}
	}
	if target.SKUName == "" {
		return nil
	}
	switch strings.ToLower(target.SKUName) {
	case "basic", "standard", "premium":
		return nil
	default:
		return []*azdext.ValidationCheckResult{
			errorResult(
				DiagnosticACRSKUInvalid,
				fmt.Sprintf(
					"%s %q specifies unsupported SKU %q.",
					target.ResourceType,
					displayResourceName(target.Name),
					target.SKUName,
				),
				"Set the Container Registry SKU to Basic, Standard, or Premium.",
			),
		}
	}
}

func providerCoordinates(resourceType string) (string, string) {
	switch resourceType {
	case ResourceTypePostgresFlexibleServer:
		return providerNamespacePostgres, providerResourcePostgres
	case ResourceTypeManagedEnvironment:
		return providerNamespaceApp, providerResourceAppEnv
	case ResourceTypeContainerRegistry:
		return providerNamespaceACR, providerResourceACR
	default:
		return "", ""
	}
}

func availableEditionNames(caps *PostgresLocationCapabilities) []string {
	var names []string
	for _, ed := range caps.Editions {
		if ed != nil && ed.Available {
			names = append(names, ed.Name)
		}
	}
	slices.Sort(names)
	return names
}

func isVersionAvailable(
	caps *PostgresLocationCapabilities,
	edition *PostgresEditionCapability,
	version string,
) bool {
	verKey := strings.ToLower(version)
	if edition != nil {
		ver, ok := edition.Versions[verKey]
		return ok && ver.Available
	}
	for _, ed := range caps.Editions {
		if ed == nil || !ed.Available {
			continue
		}
		if ver, ok := ed.Versions[verKey]; ok && ver.Available {
			return true
		}
	}
	return false
}

func availableVersionNames(
	caps *PostgresLocationCapabilities,
	edition *PostgresEditionCapability,
) []string {
	seen := make(map[string]string)
	collect := func(ed *PostgresEditionCapability) {
		if ed == nil || !ed.Available {
			return
		}
		for k, ver := range ed.Versions {
			if ver != nil && ver.Available {
				seen[k] = ver.Name
			}
		}
	}
	if edition != nil {
		collect(edition)
	} else {
		for _, ed := range caps.Editions {
			collect(ed)
		}
	}
	names := make([]string, 0, len(seen))
	for _, v := range seen {
		names = append(names, v)
	}
	slices.Sort(names)
	return names
}

func isSKUAvailable(
	caps *PostgresLocationCapabilities,
	edition *PostgresEditionCapability,
	version string,
	skuName string,
) bool {
	skuKey := strings.ToLower(skuName)
	verKey := strings.ToLower(version)

	checkEdition := func(ed *PostgresEditionCapability) bool {
		if ed == nil || !ed.Available {
			return false
		}
		if verKey != "" {
			ver, ok := ed.Versions[verKey]
			if !ok || !ver.Available {
				return false
			}
			sku, ok := ver.SKUs[skuKey]
			return ok && sku.Available
		}
		for _, ver := range ed.Versions {
			if ver == nil || !ver.Available {
				continue
			}
			if sku, ok := ver.SKUs[skuKey]; ok && sku.Available {
				return true
			}
		}
		return false
	}

	if edition != nil {
		return checkEdition(edition)
	}
	for _, ed := range caps.Editions {
		if checkEdition(ed) {
			return true
		}
	}
	return false
}

func suggestSameRegionSKUs(
	caps *PostgresLocationCapabilities,
	edition *PostgresEditionCapability,
	version string,
) []string {
	verKey := strings.ToLower(version)
	collectForEdition := func(ed *PostgresEditionCapability) []string {
		if ed == nil || !ed.Available {
			return nil
		}
		seen := make(map[string]string)
		if verKey != "" {
			if ver, ok := ed.Versions[verKey]; ok && ver.Available {
				for k, sku := range ver.SKUs {
					if sku != nil && sku.Available {
						seen[k] = sku.Name
					}
				}
			}
		} else {
			for _, ver := range ed.Versions {
				if ver == nil || !ver.Available {
					continue
				}
				for k, sku := range ver.SKUs {
					if sku != nil && sku.Available {
						seen[k] = sku.Name
					}
				}
			}
		}
		names := make([]string, 0, len(seen))
		for _, name := range seen {
			names = append(names, name)
		}
		slices.Sort(names)
		return names
	}

	if edition != nil {
		sameTier := collectForEdition(edition)
		if len(sameTier) > 0 {
			if len(sameTier) > maxSuggestedItems {
				return sameTier[:maxSuggestedItems]
			}
			return sameTier
		}
	}

	// Fall back to compatible SKUs across other available editions in the same region.
	editionNames := availableEditionNames(caps)
	var fallback []string
	for _, edName := range editionNames {
		ed := caps.Editions[strings.ToLower(edName)]
		for _, sku := range collectForEdition(ed) {
			fallback = append(fallback, fmt.Sprintf("%s (%s)", sku, ed.Name))
			if len(fallback) >= maxSuggestedItems {
				return fallback
			}
		}
	}
	return fallback
}

func isHAModeSupported(caps *PostgresLocationCapabilities, mode string) bool {
	key := strings.ToLower(strings.TrimSpace(mode))
	if _, ok := caps.SupportedHAModes[key]; ok {
		return true
	}
	if key == "zoneredundant" && caps.ZoneRedundantHASupported {
		return true
	}
	return false
}

func supportedHAModeNames(caps *PostgresLocationCapabilities) []string {
	names := make([]string, 0, len(caps.SupportedHAModes))
	for _, v := range caps.SupportedHAModes {
		names = append(names, v)
	}
	slices.Sort(names)
	return names
}

func hasHAModeEvidence(caps *PostgresLocationCapabilities, mode string) bool {
	if caps.HasSupportedHAModes && !caps.SupportedHAModesIncomplete {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(mode), "ZoneRedundant") &&
		caps.HasZoneRedundantHAFlag && !caps.ZoneRedundantHAFlagIncomplete
}

func hasCompleteVersionData(
	caps *PostgresLocationCapabilities,
	edition *PostgresEditionCapability,
) bool {
	if edition != nil {
		return edition.HasVersions && !edition.VersionsIncomplete
	}
	if caps.EditionsIncomplete {
		return false
	}
	found := false
	for _, ed := range caps.Editions {
		if ed == nil || !ed.Available {
			continue
		}
		found = true
		if !ed.HasVersions || ed.VersionsIncomplete {
			return false
		}
	}
	return found
}

func hasCompleteSKUData(
	caps *PostgresLocationCapabilities,
	edition *PostgresEditionCapability,
	version string,
) bool {
	verKey := strings.ToLower(version)
	editionComplete := func(ed *PostgresEditionCapability) bool {
		if !ed.HasVersions || ed.VersionsIncomplete {
			return false
		}
		if verKey != "" {
			ver, ok := ed.Versions[verKey]
			if !ok || !ver.Available {
				return true
			}
			return ver.HasSKUs && !ver.SKUsIncomplete
		}
		foundVer := false
		for _, ver := range ed.Versions {
			if ver == nil || !ver.Available {
				continue
			}
			foundVer = true
			if !ver.HasSKUs || ver.SKUsIncomplete {
				return false
			}
		}
		return foundVer
	}

	if edition != nil {
		return edition.Available && editionComplete(edition)
	}
	if caps.EditionsIncomplete {
		return false
	}
	foundEdition := false
	for _, ed := range caps.Editions {
		if ed == nil || !ed.Available {
			continue
		}
		foundEdition = true
		if !editionComplete(ed) {
			return false
		}
	}
	return foundEdition
}

func suggestSupportedRegion(_ bool, locations map[string]string) string {
	sample := make([]string, 0, len(locations))
	for norm := range locations {
		sample = append(sample, norm)
	}
	slices.Sort(sample)
	if len(sample) > maxSuggestedItems {
		sample = sample[:maxSuggestedItems]
	}

	const targetHint = "update AZURE_LOCATION or the resource's location property"
	if len(sample) == 0 {
		return fmt.Sprintf("Choose a supported Azure region (%s).", targetHint)
	}
	return fmt.Sprintf(
		"Choose a supported Azure region (%s), for example: %s.",
		targetHint,
		strings.Join(sample, ", "),
	)
}

func formatTierContext(edition *PostgresEditionCapability) string {
	if edition == nil {
		return ""
	}
	return fmt.Sprintf(" for tier %q", edition.Name)
}

func formatTierAndVersionContext(edition *PostgresEditionCapability, version string) string {
	var parts []string
	if edition != nil {
		parts = append(parts, fmt.Sprintf("tier %q", edition.Name))
	}
	if version != "" {
		parts = append(parts, fmt.Sprintf("version %q", version))
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

func displayResourceName(name string) string {
	if strings.TrimSpace(name) == "" {
		return "<unnamed>"
	}
	return name
}

func errorResult(diagnosticID, message, suggestion string) *azdext.ValidationCheckResult {
	return &azdext.ValidationCheckResult{
		Severity:     azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_ERROR,
		DiagnosticId: diagnosticID,
		Message:      message,
		Suggestion:   suggestion,
	}
}

func warningResult(diagnosticID, message, suggestion string) *azdext.ValidationCheckResult {
	return &azdext.ValidationCheckResult{
		Severity:     azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_WARNING,
		DiagnosticId: diagnosticID,
		Message:      message,
		Suggestion:   suggestion,
	}
}
