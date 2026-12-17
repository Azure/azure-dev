// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package validation

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"azurespringboot/internal/deploy"
	"azurespringboot/internal/exterrors"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/postgresql/armpostgresqlflexibleservers"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

type credentialFactory func(ctx context.Context, subscriptionID string) (azcore.TokenCredential, error)

type providerCacheKey struct {
	subscriptionID string
	namespace      string
	resourceType   string
}

type providerCacheEntry struct {
	locations map[string]string
	err       error
}

type postgresCacheKey struct {
	subscriptionID string
	location       string
}

type postgresCacheEntry struct {
	capabilities *PostgresLocationCapabilities
	err          error
}

// AzureCapabilityClient queries Azure resource provider locations and PostgreSQL location
// capabilities with per-instance memoization strictly keyed by subscription and normalized location.
type AzureCapabilityClient struct {
	newCredential credentialFactory
	clientOptions *arm.ClientOptions

	mu            sync.Mutex
	credentials   map[string]azcore.TokenCredential
	providerCache map[providerCacheKey]providerCacheEntry
	postgresCache map[postgresCacheKey]postgresCacheEntry
}

// NewAzureCapabilityClient creates a live Azure capability client using azd's user-access tenant credential.
func NewAzureCapabilityClient(client *azdext.AzdClient) *AzureCapabilityClient {
	return newAzureCapabilityClientWithOptions(
		func(ctx context.Context, subscriptionID string) (azcore.TokenCredential, error) {
			return deploy.CredentialForSubscription(ctx, client, subscriptionID)
		},
		nil,
	)
}

func newAzureCapabilityClientWithOptions(
	factory credentialFactory,
	options *arm.ClientOptions,
) *AzureCapabilityClient {
	// Always disable automatic RP registration so read-only validation never mutates subscription state
	// on 409 MissingSubscriptionRegistration responses.
	var effectiveOpts arm.ClientOptions
	if options != nil {
		effectiveOpts = *options
	}
	effectiveOpts.DisableRPRegistration = true

	return &AzureCapabilityClient{
		newCredential: factory,
		clientOptions: &effectiveOpts,
		credentials:   make(map[string]azcore.TokenCredential),
		providerCache: make(map[providerCacheKey]providerCacheEntry),
		postgresCache: make(map[postgresCacheKey]postgresCacheEntry),
	}
}

func (c *AzureCapabilityClient) credentialFor(
	ctx context.Context,
	subscriptionID string,
) (azcore.TokenCredential, error) {
	subKey := strings.ToLower(strings.TrimSpace(subscriptionID))
	c.mu.Lock()
	cred, ok := c.credentials[subKey]
	c.mu.Unlock()
	if ok {
		return cred, nil
	}

	cred, err := c.newCredential(ctx, subscriptionID)
	if err != nil {
		return nil, exterrors.NonDisclosureError(err)
	}

	c.mu.Lock()
	c.credentials[subKey] = cred
	c.mu.Unlock()
	return cred, nil
}

// ProviderLocations returns the normalized-to-display location map for a provider resource type.
func (c *AzureCapabilityClient) ProviderLocations(
	ctx context.Context,
	subscriptionID string,
	namespace string,
	resourceType string,
) (map[string]string, error) {
	key := providerCacheKey{
		subscriptionID: strings.ToLower(strings.TrimSpace(subscriptionID)),
		namespace:      strings.ToLower(strings.TrimSpace(namespace)),
		resourceType:   strings.ToLower(strings.TrimSpace(resourceType)),
	}

	c.mu.Lock()
	if cached, ok := c.providerCache[key]; ok {
		c.mu.Unlock()
		return cached.locations, cached.err
	}
	c.mu.Unlock()

	cred, err := c.credentialFor(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}

	providersClient, err := armresources.NewProvidersClient(subscriptionID, cred, c.clientOptions)
	if err != nil {
		return nil, fmt.Errorf(
			"creating Azure resource providers client for %s: %w",
			namespace,
			exterrors.NonDisclosureError(err),
		)
	}

	resp, err := providersClient.Get(ctx, namespace, nil)
	if err != nil {
		wrapped := fmt.Errorf(
			"querying supported regions for %s/%s: %w",
			namespace,
			resourceType,
			exterrors.NonDisclosureError(err),
		)
		c.mu.Lock()
		c.providerCache[key] = providerCacheEntry{err: wrapped}
		c.mu.Unlock()
		return nil, wrapped
	}

	locations := make(map[string]string)
	for _, rt := range resp.ResourceTypes {
		if rt == nil || rt.ResourceType == nil {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(*rt.ResourceType), resourceType) {
			continue
		}
		for _, loc := range rt.Locations {
			if loc == nil {
				continue
			}
			display := strings.TrimSpace(*loc)
			norm := NormalizeLocation(display)
			if norm != "" {
				locations[norm] = display
			}
		}
	}

	if len(locations) == 0 {
		wrapped := fmt.Errorf(
			"provider %s did not return any supported locations for resource type %s",
			namespace,
			resourceType,
		)
		c.mu.Lock()
		c.providerCache[key] = providerCacheEntry{err: wrapped}
		c.mu.Unlock()
		return nil, wrapped
	}

	c.mu.Lock()
	c.providerCache[key] = providerCacheEntry{locations: locations}
	c.mu.Unlock()
	return locations, nil
}

// PostgresCapabilities returns PostgreSQL Flexible Server capabilities strictly for the given region.
func (c *AzureCapabilityClient) PostgresCapabilities(
	ctx context.Context,
	subscriptionID string,
	location string,
) (*PostgresLocationCapabilities, error) {
	normLoc := NormalizeLocation(location)
	key := postgresCacheKey{
		subscriptionID: strings.ToLower(strings.TrimSpace(subscriptionID)),
		location:       normLoc,
	}

	c.mu.Lock()
	if cached, ok := c.postgresCache[key]; ok {
		c.mu.Unlock()
		return cached.capabilities, cached.err
	}
	c.mu.Unlock()

	cred, err := c.credentialFor(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}

	pgClient, err := armpostgresqlflexibleservers.NewLocationBasedCapabilitiesClient(
		subscriptionID,
		cred,
		c.clientOptions,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"creating Azure PostgreSQL capabilities client for %s: %w",
			normLoc,
			exterrors.NonDisclosureError(err),
		)
	}

	caps := &PostgresLocationCapabilities{
		Location:         normLoc,
		SupportedHAModes: make(map[string]string),
		Editions:         make(map[string]*PostgresEditionCapability),
	}

	itemCount := 0
	pager := pgClient.NewExecutePager(normLoc, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			wrapped := fmt.Errorf(
				"querying PostgreSQL Flexible Server capabilities in %s: %w",
				normLoc,
				exterrors.NonDisclosureError(err),
			)
			c.mu.Lock()
			c.postgresCache[key] = postgresCacheEntry{err: wrapped}
			c.mu.Unlock()
			return nil, wrapped
		}
		itemCount += mergePostgresCapabilitiesPage(caps, page.Value)
	}

	if itemCount == 0 {
		wrapped := fmt.Errorf(
			"Azure returned no PostgreSQL Flexible Server capability entries for region %s",
			normLoc,
		)
		c.mu.Lock()
		c.postgresCache[key] = postgresCacheEntry{err: wrapped}
		c.mu.Unlock()
		return nil, wrapped
	}

	c.mu.Lock()
	c.postgresCache[key] = postgresCacheEntry{capabilities: caps}
	c.mu.Unlock()
	return caps, nil
}

func mergePostgresCapabilitiesPage(
	caps *PostgresLocationCapabilities,
	items []*armpostgresqlflexibleservers.CapabilityProperties,
) int {
	count := 0
	for _, item := range items {
		if item == nil {
			continue
		}
		count++

		itemAvailable := isCapabilityStatusAvailable(item.Status)
		if itemAvailable {
			caps.LocationAvailable = true

			if item.ZoneRedundantHaSupported != nil {
				caps.HasZoneRedundantHAFlag = true
				if *item.ZoneRedundantHaSupported {
					caps.ZoneRedundantHASupported = true
					caps.SupportedHAModes["zoneredundant"] = "ZoneRedundant"
				}
			} else {
				caps.ZoneRedundantHAFlagIncomplete = true
			}

			if len(item.SupportedHAMode) > 0 {
				caps.HasSupportedHAModes = true
			} else {
				caps.SupportedHAModesIncomplete = true
			}
			for _, mode := range item.SupportedHAMode {
				if mode == nil {
					continue
				}
				display := strings.TrimSpace(*mode)
				if display != "" {
					caps.SupportedHAModes[strings.ToLower(display)] = display
				}
			}

			if len(item.SupportedFlexibleServerEditions) > 0 {
				caps.HasEditions = true
			} else {
				caps.EditionsIncomplete = true
			}
		}

		for _, edition := range item.SupportedFlexibleServerEditions {
			if edition == nil || edition.Name == nil {
				continue
			}
			editionName := strings.TrimSpace(*edition.Name)
			if editionName == "" {
				continue
			}
			editionKey := strings.ToLower(editionName)
			editionAvail := itemAvailable && isCapabilityStatusAvailable(edition.Status)

			edCap, exists := caps.Editions[editionKey]
			if !exists {
				edCap = &PostgresEditionCapability{
					Name:     editionName,
					Versions: make(map[string]*PostgresVersionCapability),
				}
				caps.Editions[editionKey] = edCap
			}
			if editionAvail {
				edCap.Available = true
				if len(edition.SupportedServerVersions) > 0 {
					edCap.HasVersions = true
				} else {
					edCap.VersionsIncomplete = true
				}
			}

			for _, version := range edition.SupportedServerVersions {
				if version == nil || version.Name == nil {
					continue
				}
				verName := strings.TrimSpace(*version.Name)
				if verName == "" {
					continue
				}
				verKey := strings.ToLower(verName)
				verAvail := editionAvail && isCapabilityStatusAvailable(version.Status)

				verCap, exists := edCap.Versions[verKey]
				if !exists {
					verCap = &PostgresVersionCapability{
						Name: verName,
						SKUs: make(map[string]*PostgresSKUCapability),
					}
					edCap.Versions[verKey] = verCap
				}
				if verAvail {
					verCap.Available = true
					if len(version.SupportedVcores) > 0 {
						verCap.HasSKUs = true
					} else {
						verCap.SKUsIncomplete = true
					}
				}

				for _, vcore := range version.SupportedVcores {
					if vcore == nil || vcore.Name == nil {
						continue
					}
					skuName := strings.TrimSpace(*vcore.Name)
					if skuName == "" {
						continue
					}
					skuKey := strings.ToLower(skuName)
					skuAvail := verAvail && isCapabilityStatusAvailable(vcore.Status)

					skuCap, exists := verCap.SKUs[skuKey]
					if !exists {
						skuCap = &PostgresSKUCapability{Name: skuName}
						verCap.SKUs[skuKey] = skuCap
					}
					if skuAvail {
						skuCap.Available = true
					}
				}
			}
		}
	}
	return count
}

func isCapabilityStatusAvailable(status *string) bool {
	if status == nil {
		return true
	}
	trimmed := strings.TrimSpace(*status)
	if trimmed == "" {
		return true
	}
	return !strings.EqualFold(trimmed, "Disabled")
}
