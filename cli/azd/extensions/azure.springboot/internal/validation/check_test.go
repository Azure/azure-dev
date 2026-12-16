// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package validation

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"azurespringboot/internal/springmodel"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
)

type stubEnvStore struct {
	values map[string]string
	err    error
}

func (s *stubEnvStore) Values(context.Context) (string, map[string]string, error) {
	if s.err != nil {
		return "", nil, s.err
	}
	return "test-env", s.values, nil
}

func (s *stubEnvStore) Set(context.Context, string, string, string) error {
	return nil
}

type fakeCapabilityClient struct {
	providerLocations map[string]map[string]string
	providerErr       map[string]error
	postgresCaps      map[string]*PostgresLocationCapabilities
	postgresErr       map[string]error
	providerCalls     int
	postgresCalls     int
	seenSubscriptions []string
	delay             time.Duration
}

func (f *fakeCapabilityClient) ProviderLocations(
	ctx context.Context,
	subscriptionID string,
	namespace string,
	resourceType string,
) (map[string]string, error) {
	f.providerCalls++
	f.seenSubscriptions = append(f.seenSubscriptions, subscriptionID)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	key := strings.ToLower(namespace + "/" + resourceType)
	if err, ok := f.providerErr[key]; ok {
		return nil, err
	}
	return f.providerLocations[key], nil
}

func (f *fakeCapabilityClient) PostgresCapabilities(
	ctx context.Context,
	subscriptionID string,
	location string,
) (*PostgresLocationCapabilities, error) {
	f.postgresCalls++
	f.seenSubscriptions = append(f.seenSubscriptions, subscriptionID)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	normLoc := NormalizeLocation(location)
	if err, ok := f.postgresErr[normLoc]; ok {
		return nil, err
	}
	return f.postgresCaps[normLoc], nil
}

func newSpringProject() *azdext.ProjectConfig {
	return &azdext.ProjectConfig{
		Name: "petclinic",
		Services: map[string]*azdext.ServiceConfig{
			"web": {Name: "web", Host: springmodel.SpringHost},
		},
	}
}

func newNonSpringProject() *azdext.ProjectConfig {
	return &azdext.ProjectConfig{
		Name: "other-app",
		Services: map[string]*azdext.ServiceConfig{
			"api": {Name: "api", Host: "containerapp"},
		},
	}
}

func newValidationContext(t *testing.T, envLocation string, resources []azdext.PredictedResource) *azdext.ValidationContext {
	t.Helper()
	raw, err := json.Marshal(resources)
	require.NoError(t, err)
	return &azdext.ValidationContext{
		ContextID: "ctx-1",
		CheckType: azdext.ValidationCheckTypeArmProvision,
		Data: map[string][]byte{
			azdext.ValidationContextPredictedResources: raw,
			azdext.ValidationContextEnvLocation:        []byte(envLocation),
		},
	}
}

func newTestChecker(
	project *azdext.ProjectConfig,
	envStore springmodel.EnvironmentStore,
	capClient CapabilityClient,
) *ResourceCompatibilityChecker {
	return &ResourceCompatibilityChecker{
		envStore: envStore,
		projectGetter: func(context.Context) (*azdext.ProjectConfig, error) {
			return project, nil
		},
		newCapabilityClient: func() CapabilityClient {
			return capClient
		},
		lookupTimeout: defaultLookupTimeout,
	}
}

func standardProviderLocations() map[string]map[string]string {
	return map[string]map[string]string{
		"microsoft.dbforpostgresql/flexibleservers": {
			"westus2": "West US 2",
			"eastus2": "East US 2",
		},
		"microsoft.app/managedenvironments": {
			"westus2": "West US 2",
			"eastus2": "East US 2",
		},
		"microsoft.containerregistry/registries": {
			"westus2": "West US 2",
			"eastus2": "East US 2",
		},
	}
}

func makePGCaps(
	location string,
	available bool,
	haModes []string,
	editions map[string]*PostgresEditionCapability,
) *PostgresLocationCapabilities {
	ha := make(map[string]string, len(haModes))
	for _, m := range haModes {
		ha[strings.ToLower(m)] = m
	}
	for _, ed := range editions {
		if ed == nil {
			continue
		}
		if len(ed.Versions) > 0 {
			ed.HasVersions = true
		}
		for _, ver := range ed.Versions {
			if ver != nil && len(ver.SKUs) > 0 {
				ver.HasSKUs = true
			}
		}
	}
	return &PostgresLocationCapabilities{
		Location:            NormalizeLocation(location),
		LocationAvailable:   available,
		HasEditions:         len(editions) > 0,
		HasSupportedHAModes: len(haModes) > 0,
		SupportedHAModes:    ha,
		Editions:            editions,
	}
}

func TestValidate_NonSpringProjectSkipsWithZeroAzureCalls(t *testing.T) {
	fakeCaps := &fakeCapabilityClient{providerLocations: standardProviderLocations()}
	checker := newTestChecker(
		newNonSpringProject(),
		&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-1"}},
		fakeCaps,
	)

	valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
		{
			Type:     ResourceTypePostgresFlexibleServer,
			Name:     "pg-non-spring",
			Location: "westus2",
			SKU:      json.RawMessage(`{"name":"Invalid_SKU","tier":"Burstable"}`),
		},
	})

	resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
	require.NoError(t, err)
	require.Empty(t, resp.GetResults())
	require.Zero(t, fakeCaps.providerCalls)
	require.Zero(t, fakeCaps.postgresCalls)
}

func TestValidate_CompatibleConfigsPassCleanly(t *testing.T) {
	fakeCaps := &fakeCapabilityClient{
		providerLocations: standardProviderLocations(),
		postgresCaps: map[string]*PostgresLocationCapabilities{
			"westus2": makePGCaps(
				"westus2",
				true,
				[]string{"SameZone", "ZoneRedundant"},
				map[string]*PostgresEditionCapability{
					"burstable": {
						Name:      "Burstable",
						Available: true,
						Versions: map[string]*PostgresVersionCapability{
							"16": {
								Name:      "16",
								Available: true,
								SKUs: map[string]*PostgresSKUCapability{
									"standard_b1ms": {Name: "Standard_B1ms", Available: true},
								},
							},
						},
					},
				},
			),
		},
	}

	checker := newTestChecker(
		newSpringProject(),
		&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-1"}},
		fakeCaps,
	)

	valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
		{
			Type:     ResourceTypeManagedEnvironment,
			Name:     "cae-main",
			Location: "westus2",
		},
		{
			Type:     ResourceTypeContainerRegistry,
			Name:     "cr-main",
			Location: "westus2",
			SKU:      json.RawMessage(`{"name":"Basic"}`),
		},
		{
			Type:     ResourceTypePostgresFlexibleServer,
			Name:     "pg-main",
			Location: "West US 2",
			SKU:      json.RawMessage(`{"name":"Standard_B1ms","tier":"Burstable"}`),
			Properties: json.RawMessage(`{
				"version": "16",
				"highAvailability": {"mode": "Disabled"}
			}`),
		},
	})

	resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
	require.NoError(t, err)
	require.Empty(t, resp.GetResults())
}

func TestValidate_IncompatiblePostgresSKUWithSameRegionSuggestions(t *testing.T) {
	fakeCaps := &fakeCapabilityClient{
		providerLocations: standardProviderLocations(),
		postgresCaps: map[string]*PostgresLocationCapabilities{
			"eastus2": makePGCaps("eastus2", true, []string{"SameZone"}, map[string]*PostgresEditionCapability{
				"burstable": {
					Name:      "Burstable",
					Available: true,
					Versions: map[string]*PostgresVersionCapability{
						"16": {
							Name:      "16",
							Available: true,
							SKUs: map[string]*PostgresSKUCapability{
								"standard_b1ms": {Name: "Standard_B1ms", Available: false},
								"standard_b2ms": {Name: "Standard_B2ms", Available: true},
								"standard_b2s":  {Name: "Standard_B2s", Available: true},
							},
						},
					},
				},
			}),
		},
	}

	checker := newTestChecker(
		newSpringProject(),
		&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-1"}},
		fakeCaps,
	)

	valCtx := newValidationContext(t, "eastus2", []azdext.PredictedResource{
		{
			Type:       ResourceTypePostgresFlexibleServer,
			Name:       "pg-east",
			Location:   "eastus2",
			SKU:        json.RawMessage(`{"name":"Standard_B1ms","tier":"Burstable"}`),
			Properties: json.RawMessage(`{"version":"16"}`),
		},
	})

	resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
	require.NoError(t, err)
	require.Len(t, resp.GetResults(), 1)
	res := resp.GetResults()[0]
	require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_ERROR, res.GetSeverity())
	require.Equal(t, DiagnosticPostgresSKUUnsupported, res.GetDiagnosticId())
	require.Contains(t, res.GetMessage(), "Standard_B1ms")
	require.Contains(t, res.GetMessage(), "eastus2")
	require.Contains(t, res.GetSuggestion(), "Standard_B2ms")
	require.Contains(t, res.GetSuggestion(), "Standard_B2s")
	require.Equal(t, 1, fakeCaps.postgresCalls)
}

func TestValidate_CrossLocationIsolationRegression(t *testing.T) {
	// Standard_B1ms is available in westus2, but restricted in eastus2.
	// Validating both servers in one run must keep westus2 and eastus2 capabilities isolated.
	fakeCaps := &fakeCapabilityClient{
		providerLocations: standardProviderLocations(),
		postgresCaps: map[string]*PostgresLocationCapabilities{
			"westus2": makePGCaps("westus2", true, nil, map[string]*PostgresEditionCapability{
				"burstable": {
					Name:      "Burstable",
					Available: true,
					Versions: map[string]*PostgresVersionCapability{
						"16": {
							Name:      "16",
							Available: true,
							SKUs: map[string]*PostgresSKUCapability{
								"standard_b1ms": {Name: "Standard_B1ms", Available: true},
							},
						},
					},
				},
			}),
			"eastus2": makePGCaps("eastus2", true, nil, map[string]*PostgresEditionCapability{
				"burstable": {
					Name:      "Burstable",
					Available: true,
					Versions: map[string]*PostgresVersionCapability{
						"16": {
							Name:      "16",
							Available: true,
							SKUs: map[string]*PostgresSKUCapability{
								"standard_b1ms": {Name: "Standard_B1ms", Available: false},
								"standard_b4ms": {Name: "Standard_B4ms", Available: true},
							},
						},
					},
				},
			}),
		},
	}

	checker := newTestChecker(
		newSpringProject(),
		&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-1"}},
		fakeCaps,
	)

	valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
		{
			Type:       ResourceTypePostgresFlexibleServer,
			Name:       "pg-west",
			Location:   "westus2",
			SKU:        json.RawMessage(`{"name":"Standard_B1ms","tier":"Burstable"}`),
			Properties: json.RawMessage(`{"version":"16"}`),
		},
		{
			Type:       ResourceTypePostgresFlexibleServer,
			Name:       "pg-east",
			Location:   "eastus2",
			SKU:        json.RawMessage(`{"name":"Standard_B1ms","tier":"Burstable"}`),
			Properties: json.RawMessage(`{"version":"16"}`),
		},
	})

	resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
	require.NoError(t, err)
	require.Len(t, resp.GetResults(), 1)
	res := resp.GetResults()[0]
	require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_ERROR, res.GetSeverity())
	require.Equal(t, DiagnosticPostgresSKUUnsupported, res.GetDiagnosticId())
	require.Contains(t, res.GetMessage(), "pg-east")
	require.Contains(t, res.GetMessage(), "eastus2")
	require.Contains(t, res.GetSuggestion(), "Standard_B4ms")
	require.NotContains(t, res.GetSuggestion(), "Standard_B1ms")
}

func TestValidate_IncompatibleTierVersionHAAndDisabledRegion(t *testing.T) {
	fakeCaps := &fakeCapabilityClient{
		providerLocations: standardProviderLocations(),
		postgresCaps: map[string]*PostgresLocationCapabilities{
			"westus2": makePGCaps("westus2", true, []string{"SameZone"}, map[string]*PostgresEditionCapability{
				"burstable": {
					Name:      "Burstable",
					Available: true,
					Versions: map[string]*PostgresVersionCapability{
						"15": {
							Name:      "15",
							Available: true,
							SKUs: map[string]*PostgresSKUCapability{
								"standard_b1ms": {Name: "Standard_B1ms", Available: true},
							},
						},
					},
				},
			}),
			"eastus2": makePGCaps("eastus2", false, nil, nil),
		},
	}

	checker := newTestChecker(
		newSpringProject(),
		&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-1"}},
		fakeCaps,
	)

	valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
		{
			Type:       ResourceTypePostgresFlexibleServer,
			Name:       "pg-bad-tier",
			Location:   "westus2",
			SKU:        json.RawMessage(`{"name":"Standard_E2s_v3","tier":"MemoryOptimized"}`),
			Properties: json.RawMessage(`{"version":"15"}`),
		},
		{
			Type:       ResourceTypePostgresFlexibleServer,
			Name:       "pg-bad-ver-and-ha",
			Location:   "westus2",
			SKU:        json.RawMessage(`{"name":"Standard_B1ms","tier":"Burstable"}`),
			Properties: json.RawMessage(`{"version":"17","highAvailability":{"mode":"ZoneRedundant"}}`),
		},
		{
			Type:     ResourceTypePostgresFlexibleServer,
			Name:     "pg-disabled-region",
			Location: "eastus2",
			SKU:      json.RawMessage(`{"name":"Standard_B1ms","tier":"Burstable"}`),
		},
	})

	resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
	require.NoError(t, err)
	require.Len(t, resp.GetResults(), 4)

	// Deterministic order: eastus2 first, then westus2 sorted by name.
	require.Equal(t, DiagnosticPostgresLocationDisabled, resp.GetResults()[0].GetDiagnosticId())
	require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_ERROR, resp.GetResults()[0].GetSeverity())

	require.Equal(t, DiagnosticPostgresTierUnsupported, resp.GetResults()[1].GetDiagnosticId())
	require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_ERROR, resp.GetResults()[1].GetSeverity())

	require.Equal(t, DiagnosticPostgresVersionUnsupported, resp.GetResults()[2].GetDiagnosticId())
	require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_ERROR, resp.GetResults()[2].GetSeverity())

	require.Equal(t, DiagnosticPostgresHAUnsupported, resp.GetResults()[3].GetDiagnosticId())
	require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_ERROR, resp.GetResults()[3].GetSeverity())
}

func TestValidate_UnsupportedRegionsAndInvalidACRSKU(t *testing.T) {
	fakeCaps := &fakeCapabilityClient{
		providerLocations: standardProviderLocations(),
	}
	checker := newTestChecker(
		newSpringProject(),
		&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-1"}},
		fakeCaps,
	)

	valCtx := newValidationContext(t, "unsupported-region", []azdext.PredictedResource{
		{
			Type: ResourceTypePostgresFlexibleServer,
			Name: "pg-1",
		},
		{
			Type: ResourceTypeManagedEnvironment,
			Name: "cae-1",
		},
		{
			Type: ResourceTypeContainerRegistry,
			Name: "cr-1",
			SKU:  json.RawMessage(`{"name":"Enterprise"}`),
		},
	})

	resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
	require.NoError(t, err)
	require.Len(t, resp.GetResults(), 4)

	ids := make([]string, 0, len(resp.GetResults()))
	for _, r := range resp.GetResults() {
		require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_ERROR, r.GetSeverity())
		ids = append(ids, r.GetDiagnosticId())
	}
	require.Equal(t, []string{
		DiagnosticLocationUnsupported,
		DiagnosticACRSKUInvalid,
		DiagnosticLocationUnsupported,
		DiagnosticLocationUnsupported,
	}, ids)
	// PG location failed at provider level, so LocationBasedCapabilities should not be queried.
	require.Zero(t, fakeCaps.postgresCalls)
}

func TestValidate_IncompleteLookupsTimeoutMissingSubAndDynamicExpressionsReturnWarnings(t *testing.T) {
	t.Run("lookup failure redacts URL credentials and returns warning", func(t *testing.T) {
		fakeCaps := &fakeCapabilityClient{
			providerErr: map[string]error{
				"microsoft.app/managedenvironments": errors.New(
					"GET https://user:secret-value@management.azure.com/subscriptions/sub?sig=leaked#frag failed",
				),
			},
		}
		checker := newTestChecker(
			newSpringProject(),
			&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-1"}},
			fakeCaps,
		)
		valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
			{Type: ResourceTypeManagedEnvironment, Name: "cae-1"},
		})

		resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), 1)
		res := resp.GetResults()[0]
		require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_WARNING, res.GetSeverity())
		require.Equal(t, DiagnosticLookupIncomplete, res.GetDiagnosticId())
		require.NotContains(t, res.GetMessage(), "secret-value")
		require.NotContains(t, res.GetMessage(), "leaked")
		require.NotContains(t, res.GetMessage(), "frag")
	})

	t.Run("lookup timeout returns warning instead of raw error", func(t *testing.T) {
		fakeCaps := &fakeCapabilityClient{
			providerLocations: standardProviderLocations(),
			delay:             100 * time.Millisecond,
		}
		checker := newTestChecker(
			newSpringProject(),
			&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-1"}},
			fakeCaps,
		)
		checker.lookupTimeout = 15 * time.Millisecond

		valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
			{Type: ResourceTypeManagedEnvironment, Name: "cae-slow"},
		})

		resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), 1)
		res := resp.GetResults()[0]
		require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_WARNING, res.GetSeverity())
		require.Equal(t, DiagnosticLookupIncomplete, res.GetDiagnosticId())
	})

	t.Run("missing subscription returns warning", func(t *testing.T) {
		t.Setenv(springmodel.AzureSubscriptionIDEnv, "")
		fakeCaps := &fakeCapabilityClient{providerLocations: standardProviderLocations()}
		checker := newTestChecker(
			newSpringProject(),
			&stubEnvStore{values: map[string]string{}},
			fakeCaps,
		)
		valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
			{Type: ResourceTypeManagedEnvironment, Name: "cae-no-sub"},
		})

		resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), 1)
		res := resp.GetResults()[0]
		require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_WARNING, res.GetSeverity())
		require.Equal(t, DiagnosticSubscriptionMissing, res.GetDiagnosticId())
		require.Zero(t, fakeCaps.providerCalls)
	})

	t.Run("unresolved ARM expressions return warnings without false errors", func(t *testing.T) {
		fakeCaps := &fakeCapabilityClient{
			providerLocations: standardProviderLocations(),
			postgresCaps: map[string]*PostgresLocationCapabilities{
				"westus2": makePGCaps("westus2", true, nil, nil),
			},
		}
		checker := newTestChecker(
			newSpringProject(),
			&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-1"}},
			fakeCaps,
		)
		valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
			{
				Type:     ResourceTypeManagedEnvironment,
				Name:     "cae-dyn",
				Location: "[parameters('loc')]",
			},
			{
				Type:       ResourceTypePostgresFlexibleServer,
				Name:       "pg-dyn",
				Location:   "westus2",
				SKU:        json.RawMessage(`{"name":"[parameters('sku')]","tier":"[parameters('tier')]"}`),
				Properties: json.RawMessage(`{"version":"[parameters('ver')]"}`),
			},
		})

		resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), 2)
		for _, r := range resp.GetResults() {
			require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_WARNING, r.GetSeverity())
			require.Equal(t, DiagnosticResourceUncertain, r.GetDiagnosticId())
		}
	})
}

func TestValidate_DisabledNestedModuleAndCrossSubscriptionScope(t *testing.T) {
	fakeCaps := &fakeCapabilityClient{
		providerLocations: standardProviderLocations(),
		postgresCaps: map[string]*PostgresLocationCapabilities{
			"westus2": makePGCaps("westus2", true, nil, map[string]*PostgresEditionCapability{
				"burstable": {
					Name:      "Burstable",
					Available: true,
					Versions: map[string]*PostgresVersionCapability{
						"16": {
							Name:      "16",
							Available: true,
							SKUs: map[string]*PostgresSKUCapability{
								"standard_b1ms": {Name: "Standard_B1ms", Available: true},
							},
						},
					},
				},
			}),
		},
	}

	armTemplate := []byte(`{
		"resources": [
			{
				"condition": false,
				"type": "Microsoft.Resources/deployments",
				"name": "disabled-db",
				"properties": {
					"template": {
						"resources": [
							{
								"type": "Microsoft.DBforPostgreSQL/flexibleServers",
								"name": "pg-disabled",
								"location": "unsupported-region",
								"sku": {"name": "Standard_B99ms", "tier": "Burstable"}
							}
						]
					}
				}
			},
			{
				"type": "Microsoft.Resources/deployments",
				"name": "cross-sub-db",
				"subscriptionId": "sub-target-2",
				"properties": {
					"template": {
						"resources": [
							{
								"type": "Microsoft.DBforPostgreSQL/flexibleServers",
								"name": "pg-sub2",
								"location": "westus2",
								"sku": {"name": "Standard_B1ms", "tier": "Burstable"},
								"properties": {"version": "16"}
							}
						]
					}
				}
			},
			{
				"type": "Microsoft.Resources/deployments",
				"name": "dyn-sub-db",
				"subscriptionId": "[reference('cfg').subId]",
				"properties": {
					"template": {
						"resources": [
							{
								"type": "Microsoft.DBforPostgreSQL/flexibleServers",
								"name": "pg-dyn-sub",
								"location": "westus2",
								"sku": {"name": "Standard_B1ms", "tier": "Burstable"}
							}
						]
					}
				}
			}
		]
	}`)

	valCtx := &azdext.ValidationContext{
		ContextID: "ctx-nested",
		CheckType: azdext.ValidationCheckTypeArmProvision,
		Data: map[string][]byte{
			azdext.ValidationContextPredictedResources: []byte(`[]`),
			azdext.ValidationContextARMTemplate:        armTemplate,
			azdext.ValidationContextEnvLocation:        []byte("westus2"),
		},
	}

	checker := newTestChecker(
		newSpringProject(),
		&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-root-1"}},
		fakeCaps,
	)

	resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
	require.NoError(t, err)
	// Disabled module produces 0 findings; pg-sub2 passes on sub-target-2; pg-dyn-sub emits WARNING.
	require.Len(t, resp.GetResults(), 1)
	require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_WARNING, resp.GetResults()[0].GetSeverity())
	require.Equal(t, DiagnosticResourceUncertain, resp.GetResults()[0].GetDiagnosticId())
	require.Contains(t, fakeCaps.seenSubscriptions, "sub-target-2")
	require.NotContains(t, fakeCaps.seenSubscriptions, "sub-root-1")
}

func TestValidate_ProcessEnvSubscriptionFallbackAndDotEnvPrecedence(t *testing.T) {
	t.Setenv(springmodel.AzureSubscriptionIDEnv, "sub-from-process")

	t.Run("uses process env when .env omits subscription", func(t *testing.T) {
		fakeCaps := &fakeCapabilityClient{providerLocations: standardProviderLocations()}
		checker := newTestChecker(
			newSpringProject(),
			&stubEnvStore{values: map[string]string{}},
			fakeCaps,
		)
		valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
			{Type: ResourceTypeManagedEnvironment, Name: "cae-proc"},
		})

		resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
		require.NoError(t, err)
		require.Empty(t, resp.GetResults())
		require.Equal(t, []string{"sub-from-process"}, fakeCaps.seenSubscriptions)
	})

	t.Run("prefers .env over process env", func(t *testing.T) {
		fakeCaps := &fakeCapabilityClient{providerLocations: standardProviderLocations()}
		checker := newTestChecker(
			newSpringProject(),
			&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-from-dotenv"}},
			fakeCaps,
		)
		valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
			{Type: ResourceTypeManagedEnvironment, Name: "cae-dotenv"},
		})

		resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
		require.NoError(t, err)
		require.Empty(t, resp.GetResults())
		require.Equal(t, []string{"sub-from-dotenv"}, fakeCaps.seenSubscriptions)
	})

	t.Run("honors AZD_ENVIRONMENT over default environment", func(t *testing.T) {
		t.Setenv(azdEnvironmentEnv, "env-selected")
		fakeCaps := &fakeCapabilityClient{providerLocations: standardProviderLocations()}
		checker := newTestChecker(
			newSpringProject(),
			&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-default"}},
			fakeCaps,
		)
		checker.envValuesByName = func(_ context.Context, envName string) (map[string]string, error) {
			require.Equal(t, "env-selected", envName)
			return map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-selected"}, nil
		}
		valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
			{Type: ResourceTypeManagedEnvironment, Name: "cae-selected"},
		})

		resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
		require.NoError(t, err)
		require.Empty(t, resp.GetResults())
		require.Equal(t, []string{"sub-selected"}, fakeCaps.seenSubscriptions)
	})

	t.Run("env store read error warns instead of falling back to process env", func(t *testing.T) {
		fakeCaps := &fakeCapabilityClient{providerLocations: standardProviderLocations()}
		checker := newTestChecker(
			newSpringProject(),
			&stubEnvStore{err: errors.New("env store unavailable")},
			fakeCaps,
		)
		valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
			{Type: ResourceTypeManagedEnvironment, Name: "cae-env-err"},
		})

		resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), 1)
		res := resp.GetResults()[0]
		require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_WARNING, res.GetSeverity())
		require.Equal(t, DiagnosticLookupIncomplete, res.GetDiagnosticId())
		require.Zero(t, fakeCaps.providerCalls)
	})
}

func TestValidate_BurstableHARejectedAndCrossSubSnapshotIDHonored(t *testing.T) {
	fakeCaps := &fakeCapabilityClient{
		providerLocations: standardProviderLocations(),
		postgresCaps: map[string]*PostgresLocationCapabilities{
			"westus2": makePGCaps(
				"westus2",
				true,
				[]string{"SameZone", "ZoneRedundant"},
				map[string]*PostgresEditionCapability{
					"burstable": {
						Name:      "Burstable",
						Available: true,
						Versions: map[string]*PostgresVersionCapability{
							"16": {
								Name:      "16",
								Available: true,
								SKUs: map[string]*PostgresSKUCapability{
									"standard_b1ms": {Name: "Standard_B1ms", Available: true},
								},
							},
						},
					},
				},
			),
		},
	}

	serverID := "/subscriptions/sub-target-2/resourceGroups/rg-b/" +
		"providers/Microsoft.DBforPostgreSQL/flexibleServers/pg-burstable-ha"
	rawPredicted := []byte(`[
		{
			"id": "` + serverID + `",
			"type": "Microsoft.DBforPostgreSQL/flexibleServers",
			"name": "pg-burstable-ha",
			"location": "westus2",
			"sku": {"name": "Standard_B1ms", "tier": "Burstable"},
			"properties": {"version": "16", "highAvailability": {"mode": "SameZone"}}
		}
	]`)
	valCtx := &azdext.ValidationContext{
		ContextID: "ctx-burstable-ha",
		CheckType: azdext.ValidationCheckTypeArmProvision,
		Data: map[string][]byte{
			azdext.ValidationContextPredictedResources: rawPredicted,
			azdext.ValidationContextEnvLocation:        []byte("westus2"),
		},
	}

	checker := newTestChecker(
		newSpringProject(),
		&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-root-1"}},
		fakeCaps,
	)

	resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
	require.NoError(t, err)
	require.Len(t, resp.GetResults(), 1)
	res := resp.GetResults()[0]
	require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_ERROR, res.GetSeverity())
	require.Equal(t, DiagnosticPostgresHAUnsupported, res.GetDiagnosticId())
	require.Contains(t, res.GetMessage(), "Burstable")
	require.Equal(t, []string{"sub-target-2", "sub-target-2"}, fakeCaps.seenSubscriptions)
}

func TestValidate_MissingCapabilitySectionsWarnAndRegionSuggestionMentionsAzureLocation(t *testing.T) {
	t.Run("missing editions and HA metadata emit warnings instead of errors", func(t *testing.T) {
		fakeCaps := &fakeCapabilityClient{
			providerLocations: standardProviderLocations(),
			postgresCaps: map[string]*PostgresLocationCapabilities{
				"westus2": {
					Location:            "westus2",
					LocationAvailable:   true,
					HasEditions:         false,
					HasSupportedHAModes: false,
					SupportedHAModes:    map[string]string{},
					Editions:            map[string]*PostgresEditionCapability{},
				},
			},
		}
		checker := newTestChecker(
			newSpringProject(),
			&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-1"}},
			fakeCaps,
		)
		valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
			{
				Type:       ResourceTypePostgresFlexibleServer,
				Name:       "pg-missing-meta",
				Location:   "westus2",
				SKU:        json.RawMessage(`{"name":"Standard_D2s_v3","tier":"GeneralPurpose"}`),
				Properties: json.RawMessage(`{"version":"16","highAvailability":{"mode":"ZoneRedundant"}}`),
			},
		})

		resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), 2)
		for _, r := range resp.GetResults() {
			require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_WARNING, r.GetSeverity())
			require.Equal(t, DiagnosticLookupIncomplete, r.GetDiagnosticId())
		}
	})

	t.Run("unsupported region suggestion mentions AZURE_LOCATION even when resource has location", func(t *testing.T) {
		fakeCaps := &fakeCapabilityClient{providerLocations: standardProviderLocations()}
		checker := newTestChecker(
			newSpringProject(),
			&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-1"}},
			fakeCaps,
		)
		valCtx := newValidationContext(t, "unsupported-region", []azdext.PredictedResource{
			{Type: ResourceTypeManagedEnvironment, Name: "cae-1", Location: "unsupported-region"},
		})

		resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), 1)
		require.Contains(t, resp.GetResults()[0].GetSuggestion(), "AZURE_LOCATION")
		require.Contains(t, resp.GetResults()[0].GetSuggestion(), "location property")
	})

	t.Run("boolean-only zoneRedundantHaSupported warns on SameZone instead of blocking", func(t *testing.T) {
		fakeCaps := &fakeCapabilityClient{
			providerLocations: standardProviderLocations(),
			postgresCaps: map[string]*PostgresLocationCapabilities{
				"westus2": {
					Location:                 "westus2",
					LocationAvailable:        true,
					HasEditions:              true,
					HasZoneRedundantHAFlag:   true,
					ZoneRedundantHASupported: true,
					HasSupportedHAModes:      false,
					SupportedHAModes:         map[string]string{"zoneredundant": "ZoneRedundant"},
					Editions: map[string]*PostgresEditionCapability{
						strings.ToLower("GeneralPurpose"): {
							Name:        "GeneralPurpose",
							Available:   true,
							HasVersions: true,
							Versions: map[string]*PostgresVersionCapability{
								"16": {
									Name:      "16",
									Available: true,
									HasSKUs:   true,
									SKUs: map[string]*PostgresSKUCapability{
										"standard_d2s_v3": {Name: "Standard_D2s_v3", Available: true},
									},
								},
							},
						},
					},
				},
			},
		}
		checker := newTestChecker(
			newSpringProject(),
			&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-1"}},
			fakeCaps,
		)
		valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
			{
				Type:       ResourceTypePostgresFlexibleServer,
				Name:       "pg-gp-ha",
				Location:   "westus2",
				SKU:        json.RawMessage(`{"name":"Standard_D2s_v3","tier":"GeneralPurpose"}`),
				Properties: json.RawMessage(`{"version":"16","highAvailability":{"mode":"SameZone"}}`),
			},
		})

		resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), 1)
		res := resp.GetResults()[0]
		require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_WARNING, res.GetSeverity())
		require.Equal(t, DiagnosticLookupIncomplete, res.GetDiagnosticId())
	})

	t.Run("unresolved tier with partial edition metadata warns instead of false error", func(t *testing.T) {
		fakeCaps := &fakeCapabilityClient{
			providerLocations: standardProviderLocations(),
			postgresCaps: map[string]*PostgresLocationCapabilities{
				"westus2": {
					Location:          "westus2",
					LocationAvailable: true,
					HasEditions:       true,
					Editions: map[string]*PostgresEditionCapability{
						"burstable": {
							Name:        "Burstable",
							Available:   true,
							HasVersions: true,
							Versions: map[string]*PostgresVersionCapability{
								"15": {
									Name:      "15",
									Available: true,
									HasSKUs:   true,
									SKUs: map[string]*PostgresSKUCapability{
										"standard_b1ms": {Name: "Standard_B1ms", Available: true},
									},
								},
							},
						},
						strings.ToLower("GeneralPurpose"): {
							Name:        "GeneralPurpose",
							Available:   true,
							HasVersions: false,
							Versions:    map[string]*PostgresVersionCapability{},
						},
					},
				},
			},
		}
		checker := newTestChecker(
			newSpringProject(),
			&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-1"}},
			fakeCaps,
		)
		valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
			{
				Type:       ResourceTypePostgresFlexibleServer,
				Name:       "pg-partial-editions",
				Location:   "westus2",
				SKU:        json.RawMessage(`{"name":"Standard_D2s_v3"}`),
				Properties: json.RawMessage(`{"version":"16"}`),
			},
		})

		resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), 1)
		res := resp.GetResults()[0]
		require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_WARNING, res.GetSeverity())
		require.Equal(t, DiagnosticLookupIncomplete, res.GetDiagnosticId())
	})

	t.Run("incomplete cross-entry editions warns on unmatched tier instead of blocking", func(t *testing.T) {
		fakeCaps := &fakeCapabilityClient{
			providerLocations: standardProviderLocations(),
			postgresCaps: map[string]*PostgresLocationCapabilities{
				"westus2": {
					Location:           "westus2",
					LocationAvailable:  true,
					HasEditions:        true,
					EditionsIncomplete: true,
					Editions: map[string]*PostgresEditionCapability{
						"burstable": {Name: "Burstable", Available: true, HasVersions: true},
					},
				},
			},
		}
		checker := newTestChecker(
			newSpringProject(),
			&stubEnvStore{values: map[string]string{springmodel.AzureSubscriptionIDEnv: "sub-1"}},
			fakeCaps,
		)
		valCtx := newValidationContext(t, "westus2", []azdext.PredictedResource{
			{
				Type:     ResourceTypePostgresFlexibleServer,
				Name:     "pg-gp-incomplete",
				Location: "westus2",
				SKU:      json.RawMessage(`{"name":"Standard_D2s_v3","tier":"GeneralPurpose"}`),
			},
		})

		resp, err := checker.Validate(context.Background(), valCtx, &azdext.ValidationCheckRequest{})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), 1)
		res := resp.GetResults()[0]
		require.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_WARNING, res.GetSeverity())
		require.Equal(t, DiagnosticLookupIncomplete, res.GetDiagnosticId())
	})
}
