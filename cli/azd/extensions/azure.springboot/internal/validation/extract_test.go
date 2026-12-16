// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package validation

import (
	"encoding/json"
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
)

func TestExtractTargetResources_NormalizationDedupAndSorting(t *testing.T) {
	resources := []azdext.PredictedResource{
		{
			Type:     "Microsoft.Storage/storageAccounts",
			Name:     "ignored-storage",
			Location: "westus2",
		},
		{
			Type:     "microsoft.containerregistry/registries",
			Name:     "cr-z",
			Location: "",
			SKU:      json.RawMessage(`{"name":"Basic"}`),
		},
		{
			Type:     "MICROSOFT.DBFORPOSTGRESQL/FLEXIBLESERVERS",
			Name:     "pg-b",
			Location: "East US 2",
			SKU:      json.RawMessage(`{"name":"Standard_B1ms","tier":"Burstable"}`),
			Properties: json.RawMessage(`{
				"version": 16,
				"highAvailability": {"mode": "ZoneRedundant"}
			}`),
		},
		// Exact duplicate with different casing on type should be deduplicated.
		{
			Type:     "Microsoft.DBforPostgreSQL/flexibleServers",
			Name:     "pg-b",
			Location: "East US 2",
			SKU:      json.RawMessage(`{"name":"Standard_B1ms","tier":"Burstable"}`),
			Properties: json.RawMessage(`{
				"version": "16",
				"highAvailability": {"mode": "ZoneRedundant"}
			}`),
		},
		{
			Type:     "microsoft.app/managedenvironments",
			Name:     "cae-a",
			Location: "westus2",
		},
		{
			Type:     "Microsoft.DBforPostgreSQL/flexibleServers",
			Name:     "pg-a",
			Location: "westus2",
			SKU:      json.RawMessage(`{"name":"Standard_D2s_v3","tier":"GeneralPurpose"}`),
			Properties: json.RawMessage(`{
				"version": "16",
				"highAvailability": {"mode": "Disabled"}
			}`),
		},
	}

	got := ExtractTargetResources(resources, "westus2")
	require.Len(t, got, 4)

	// Sorted deterministically by (ResourceType, normalized Location, Name).
	require.Equal(t, ResourceTypeManagedEnvironment, got[0].ResourceType)
	require.Equal(t, "cae-a", got[0].Name)
	require.Equal(t, "westus2", got[0].Location)
	require.True(t, got[0].LocationExplicit)

	require.Equal(t, ResourceTypeContainerRegistry, got[1].ResourceType)
	require.Equal(t, "cr-z", got[1].Name)
	require.Equal(t, "westus2", got[1].Location)
	require.False(t, got[1].LocationExplicit)
	require.Equal(t, "Basic", got[1].SKUName)

	require.Equal(t, ResourceTypePostgresFlexibleServer, got[2].ResourceType)
	require.Equal(t, "pg-b", got[2].Name)
	require.Equal(t, "East US 2", got[2].Location)
	require.True(t, got[2].LocationExplicit)
	require.Equal(t, "Standard_B1ms", got[2].SKUName)
	require.Equal(t, "Burstable", got[2].SKUTier)
	require.Equal(t, "16", got[2].PostgresVersion)
	require.Equal(t, "ZoneRedundant", got[2].PostgresHAMode)

	require.Equal(t, ResourceTypePostgresFlexibleServer, got[3].ResourceType)
	require.Equal(t, "pg-a", got[3].Name)
	require.Equal(t, "westus2", got[3].Location)
}

func TestExtractTargetResources_DynamicARMExpressions(t *testing.T) {
	resources := []azdext.PredictedResource{
		{
			Type:     ResourceTypePostgresFlexibleServer,
			Name:     "pg-dynamic",
			Location: "[parameters('pgLocation')]",
			SKU:      json.RawMessage(`{"name":"[parameters('skuName')]","tier":"[parameters('skuTier')]"}`),
			Properties: json.RawMessage(`{
				"version": "[parameters('pgVersion')]",
				"highAvailability": {"mode": "[parameters('haMode')]"}
			}`),
		},
		{
			Type:     ResourceTypeContainerRegistry,
			Name:     "cr-dynamic-sku",
			Location: "",
			SKU:      json.RawMessage(`"[parameters('acrSku')]"`),
		},
	}

	got := ExtractTargetResources(resources, "")
	require.Len(t, got, 2)

	require.Equal(t, ResourceTypeContainerRegistry, got[0].ResourceType)
	require.True(t, got[0].LocationDynamic)
	require.True(t, got[0].SKUNameDynamic)

	require.Equal(t, ResourceTypePostgresFlexibleServer, got[1].ResourceType)
	require.True(t, got[1].LocationDynamic)
	require.True(t, got[1].SKUNameDynamic)
	require.True(t, got[1].SKUTierDynamic)
	require.True(t, got[1].PostgresVersionDynamic)
	require.True(t, got[1].PostgresHAModeDynamic)
}

func TestIsARMExpression(t *testing.T) {
	require.True(t, isARMExpression("[parameters('location')]"))
	require.True(t, isARMExpression(" [resourceGroup().location] "))
	require.False(t, isARMExpression("westus2"))
	require.False(t, isARMExpression("[[escaped]]"))
	require.False(t, isARMExpression(""))
}

func TestExtractResourcesFromARMTemplate_ShortCircuitedNestedDeployment(t *testing.T) {
	armTemplate := []byte(`{
		"parameters": {
			"location": {"type": "string"},
			"databaseSize": {"type": "string", "defaultValue": "small"}
		},
		"resources": [
			{
				"type": "Microsoft.Resources/deployments",
				"name": "database",
				"properties": {
					"expressionEvaluationOptions": {"scope": "inner"},
					"parameters": {
						"location": {"value": "[parameters('location')]"},
						"size": {"value": "[parameters('databaseSize')]"}
					},
					"template": {
						"parameters": {
							"location": {"type": "string"},
							"size": {"type": "string"}
						},
						"variables": {
							"skuName": "[if(equals(parameters('size'), 'small'), 'Standard_B1ms', 'Standard_B2s')]"
						},
						"resources": [
							{
								"type": "Microsoft.DBforPostgreSQL/flexibleServers",
								"name": "[format('pg-{0}', uniqueString(resourceGroup().id))]",
								"location": "[parameters('location')]",
								"sku": {"name": "[variables('skuName')]", "tier": "Burstable"},
								"properties": {
									"version": "16",
									"highAvailability": {"mode": "Disabled"}
								}
							}
						]
					}
				}
			}
		]
	}`)
	armParams := []byte(`{
		"parameters": {
			"location": {"value": "eastus2"},
			"databaseSize": {"value": "larger"}
		}
	}`)

	targets := extractResourcesFromARMTemplate(armTemplate, armParams, "westus2")
	require.Len(t, targets, 1)
	require.Equal(t, ResourceTypePostgresFlexibleServer, targets[0].ResourceType)
	require.Equal(t, "eastus2", targets[0].Location)
	require.False(t, targets[0].LocationDynamic)
	require.Equal(t, "Standard_B2s", targets[0].SKUName)
	require.False(t, targets[0].SKUNameDynamic)
	require.Equal(t, "Burstable", targets[0].SKUTier)
	require.Equal(t, "16", targets[0].PostgresVersion)
	require.Equal(t, "Disabled", targets[0].PostgresHAMode)
}

func TestExtractResourcesFromARMTemplate_ObjectFormAndExistingSkipped(t *testing.T) {
	armTemplate := []byte(`{
		"languageVersion": "2.0",
		"parameters": {"location": {"type": "string"}},
		"resources": {
			"dbMod": {
				"type": "Microsoft.Resources/deployments",
				"name": "database",
				"properties": {
					"parameters": {"location": {"value": "[parameters('location')]"}},
					"template": {
						"languageVersion": "2.0",
						"parameters": {"location": {"type": "string"}},
						"resources": {
							"existingServer": {
								"existing": true,
								"type": "Microsoft.DBforPostgreSQL/flexibleServers",
								"name": "pg-existing",
								"location": "[parameters('location')]",
								"sku": {"name": "Standard_B99ms", "tier": "Burstable"}
							},
							"newServer": {
								"type": "Microsoft.DBforPostgreSQL/flexibleServers",
								"name": "pg-new",
								"location": "[parameters('location')]",
								"sku": {"name": "Standard_B1ms", "tier": "Burstable"},
								"properties": {"version": "16"}
							}
						}
					}
				}
			}
		}
	}`)
	armParams := []byte(`{"parameters":{"location":{"value":"westus2"}}}`)

	targets := extractResourcesFromARMTemplate(armTemplate, armParams, "westus2")
	require.Len(t, targets, 1)
	require.Equal(t, "pg-new", targets[0].Name)
	require.Equal(t, "Standard_B1ms", targets[0].SKUName)
}

func TestExtractResourcesFromARMTemplate_EligibilityCompositeCaseSensitiveAndUnresolved(t *testing.T) {
	armTemplate := []byte(`{
		"parameters": {
			"size": {"type": "string"},
			"objA": {"type": "object"},
			"objB": {"type": "object"},
			"arrA": {"type": "array"},
			"dynFlag": {"type": "bool"}
		},
		"variables": {
			"caseSensitiveSku": "[if(equals(parameters('size'), 'small'), 'Standard_B1ms', 'Standard_B2s')]",
			"compositeCheck": "[if(equals(parameters('objA'), parameters('objB')), 'Standard_B1ms', 'Standard_B2s')]",
			"arrayCheck": "[if(equals(parameters('arrA'), parameters('arrA')), 'Basic', 'Premium')]",
			"unresolvedVar": "[reference('missing').sku]",
			"unresolvedBranch": "[if(equals(variables('unresolvedVar'), 'small'), 'Standard_B1ms', 'Standard_B99ms')]"
		},
		"resources": [
			{
				"condition": false,
				"type": "Microsoft.DBforPostgreSQL/flexibleServers",
				"name": "pg-disabled-cond",
				"location": "unsupported-region",
				"sku": {"name": "Standard_B99ms", "tier": "Burstable"}
			},
			{
				"copy": {"name": "zeroCopy", "count": 0},
				"type": "Microsoft.DBforPostgreSQL/flexibleServers",
				"name": "pg-zero-copy",
				"location": "unsupported-region",
				"sku": {"name": "Standard_B99ms", "tier": "Burstable"}
			},
			{
				"condition": "[parameters('dynFlag')]",
				"type": "Microsoft.DBforPostgreSQL/flexibleServers",
				"name": "pg-dyn-cond",
				"location": "westus2",
				"sku": {"name": "Standard_B99ms", "tier": "Burstable"}
			},
			{
				"type": "Microsoft.DBforPostgreSQL/flexibleServers",
				"name": "pg-case-and-composite",
				"location": "westus2",
				"sku": {"name": "[variables('caseSensitiveSku')]", "tier": "Burstable"},
				"properties": {"version": "16"}
			},
			{
				"type": "Microsoft.DBforPostgreSQL/flexibleServers",
				"name": "pg-composite",
				"location": "westus2",
				"sku": {"name": "[variables('compositeCheck')]", "tier": "Burstable"}
			},
			{
				"type": "Microsoft.ContainerRegistry/registries",
				"name": "cr-array",
				"location": "westus2",
				"sku": {"name": "[variables('arrayCheck')]"}
			},
			{
				"type": "Microsoft.DBforPostgreSQL/flexibleServers",
				"name": "pg-unresolved-branch",
				"location": "westus2",
				"sku": {"name": "[variables('unresolvedBranch')]", "tier": "Burstable"}
			}
		]
	}`)
	armParams := []byte(`{
		"parameters": {
			"size": {"value": "Small"},
			"objA": {"value": {"k": [1, 2]}},
			"objB": {"value": {"k": [1, 2]}},
			"arrA": {"value": ["a", "b"]},
			"dynFlag": {"value": "[reference('runtime').enabled]"}
		}
	}`)

	targets := extractResourcesFromARMTemplate(armTemplate, armParams, "westus2")
	byName := make(map[string]TargetResource, len(targets))
	for _, tgt := range targets {
		byName[tgt.Name] = tgt
	}

	require.NotContains(t, byName, "pg-disabled-cond")
	require.NotContains(t, byName, "pg-zero-copy")
	require.True(t, byName["pg-dyn-cond"].EligibilityDynamic)
	// Case-sensitive equals('Small', 'small') is false -> selects Standard_B2s.
	require.Equal(t, "Standard_B2s", byName["pg-case-and-composite"].SKUName)
	// Composite object & array equality succeeds without panicking.
	require.Equal(t, "Standard_B1ms", byName["pg-composite"].SKUName)
	require.Equal(t, "Basic", byName["cr-array"].SKUName)
	// Unresolved variable inside if(equals(...)) remains dynamic instead of selecting Standard_B99ms.
	require.True(t, byName["pg-unresolved-branch"].SKUNameDynamic)
}

func TestMergeFallbackTargets_MixedSnapshotPreservesMissingInstances(t *testing.T) {
	primary := []TargetResource{
		{
			ResourceType: ResourceTypePostgresFlexibleServer,
			Name:         "pg-a",
			Location:     "westus2",
			SKUName:      "Standard_B1ms",
		},
	}
	fallback := []TargetResource{
		{
			ResourceType: ResourceTypePostgresFlexibleServer,
			Name:         "pg-a",
			Location:     "westus2",
			SKUName:      "Standard_B1ms",
		},
		{
			ResourceType: ResourceTypePostgresFlexibleServer,
			Name:         "pg-b",
			Location:     "eastus2",
			SKUName:      "Standard_B99ms",
		},
	}

	merged := mergeFallbackTargets(primary, fallback, "sub-1")
	require.Len(t, merged, 2)
	require.Equal(t, "pg-b", merged[0].Name)
	require.Equal(t, "pg-a", merged[1].Name)
}

func TestExtractResourcesFromARMTemplate_KeyVaultNullParamsAndOuterScope(t *testing.T) {
	armTemplate := []byte(`{
		"parameters": {
			"location": {"type": "string"},
			"kvSecretSize": {"type": "string"},
			"outerSku": {"type": "string"}
		},
		"variables": {
			"kvBranch": "[if(equals(parameters('kvSecretSize'), 'small'), 'Standard_B1ms', 'Standard_B99ms')]"
		},
		"resources": [
			{
				"type": "Microsoft.DBforPostgreSQL/flexibleServers",
				"name": "pg-kv",
				"location": "[parameters('location')]",
				"sku": {"name": "[variables('kvBranch')]", "tier": "Burstable"}
			},
			{
				"type": "Microsoft.Resources/deployments",
				"name": "outer-mod",
				"resourceGroup": "rg-outer",
				"properties": {
					"expressionEvaluationOptions": {"scope": "outer"},
					"template": {
						"resources": [
							{
								"type": "Microsoft.DBforPostgreSQL/flexibleServers",
								"name": "pg-outer",
								"location": "[parameters('location')]",
								"sku": {"name": "[parameters('outerSku')]", "tier": "Burstable"}
							}
						]
					}
				}
			}
		]
	}`)

	// Production-shaped flat ARM parameters with ordinary values, Key Vault null value, and unresolved expression.
	flatParams := []byte(`{
		"location": {"value": "westus2"},
		"kvSecretSize": {
			"reference": {"keyVault": {"id": "/subscriptions/sub/vaults/kv"}, "secretName": "size"},
			"value": null
		},
		"outerSku": {"value": "Standard_B2s"}
	}`)

	targets := extractResourcesFromARMTemplate(armTemplate, flatParams, "westus2")
	byName := make(map[string]TargetResource, len(targets))
	for _, tgt := range targets {
		byName[tgt.Name] = tgt
	}

	require.True(t, byName["pg-kv"].SKUNameDynamic)
	require.Equal(t, "Standard_B2s", byName["pg-outer"].SKUName)
	require.Equal(t, "rg-outer", byName["pg-outer"].ResourceGroup)
}

func TestMergeFallbackTargets_SameNameDifferentResourceGroupAndShortCircuitedProvenance(t *testing.T) {
	primary := []TargetResource{
		{
			ResourceType:   ResourceTypeManagedEnvironment,
			Name:           "cae-main",
			SubscriptionID: "sub-1",
			ResourceGroup:  "rg-a",
			Location:       "westus2",
		},
	}
	fallback := []TargetResource{
		{
			ResourceType:   ResourceTypeManagedEnvironment,
			Name:           "cae-main",
			SubscriptionID: "sub-1",
			ResourceGroup:  "rg-a",
			Location:       "westus2",
		},
		{
			ResourceType:   ResourceTypeManagedEnvironment,
			Name:           "cae-main",
			SubscriptionID: "sub-1",
			ResourceGroup:  "rg-b",
			Location:       "unsupported-region",
		},
	}

	merged := mergeFallbackTargets(primary, fallback, "sub-1")
	require.Len(t, merged, 2)
	require.Equal(t, "rg-a", merged[0].ResourceGroup)
	require.Equal(t, "rg-b", merged[1].ResourceGroup)

	// Verify NestedDeploymentShortCircuited provenance extracts ONLY the short-circuited deployment.
	armTemplate := []byte(`{
		"resources": [
			{
				"type": "Microsoft.Resources/deployments",
				"name": "expanded-mod",
				"resourceGroup": "rg-a",
				"properties": {
					"expressionEvaluationOptions": {"scope": "inner"},
					"template": {
						"resources": [
							{
								"type": "Microsoft.DBforPostgreSQL/flexibleServers",
								"name": "[format('pg-expanded-{0}', uniqueString(resourceGroup().id))]",
								"location": "westus2",
								"sku": {"name": "Standard_B1ms", "tier": "Burstable"}
							}
						]
					}
				}
			},
			{
				"type": "Microsoft.Resources/deployments",
				"name": "database",
				"resourceGroup": "rg-a",
				"properties": {
					"expressionEvaluationOptions": {"scope": "inner"},
					"template": {
						"resources": [
							{
								"type": "Microsoft.DBforPostgreSQL/flexibleServers",
								"name": "[format('pg-short-{0}', uniqueString(resourceGroup().id))]",
								"location": "westus2",
								"sku": {"name": "Standard_B99ms", "tier": "Burstable"}
							}
						]
					}
				}
			}
		]
	}`)
	expandedID := "/subscriptions/sub-1/resourceGroups/rg-a/" +
		"providers/Microsoft.DBforPostgreSQL/flexibleServers/pg-expanded-abc"
	shortMsg := "The nested deployment '/subscriptions/sub-1/resourceGroups/rg-a/" +
		"providers/Microsoft.Resources/deployments/database' could not be expanded"
	rawSnapshot := []byte(`{
		"predictedResources": [
			{"id": "` + expandedID + `"}
		],
		"diagnostics": [
			{
				"code": "NestedDeploymentShortCircuited",
				"message": "` + shortMsg + `"
			}
		]
	}`)

	fb := extractResourcesFromARMTemplateForSnapshot(armTemplate, nil, "westus2", rawSnapshot, "sub-1", "")
	require.Len(t, fb, 1)
	require.Equal(t, "Standard_B99ms", fb[0].SKUName)
	require.True(t, fb[0].fromShortCircuited)

	// Verify real Bicep v0.49.2 string-format diagnostics work identically.
	stringDiagSnapshot := []byte(`{
		"predictedResources": [
			{"id": "` + expandedID + `"}
		],
		"diagnostics": [
			"Warning NestedDeploymentShortCircuited: ` + shortMsg + `"
		]
	}`)
	fbStr := extractResourcesFromARMTemplateForSnapshot(armTemplate, nil, "westus2", stringDiagSnapshot, "sub-1", "")
	require.Len(t, fbStr, 1)
	require.Equal(t, "Standard_B99ms", fbStr[0].SKUName)
	require.True(t, fbStr[0].fromShortCircuited)

	// Snapshot-expanded computed-name module must be deduplicated cleanly against primary snapshot resources.
	computedModTemplate := []byte(`{
		"resources": [
			{
				"type": "Microsoft.Resources/deployments",
				"name": "[format('hosting-{0}', uniqueString(resourceGroup().id))]",
				"resourceGroup": "rg-a",
				"properties": {
					"expressionEvaluationOptions": {"scope": "inner"},
					"template": {
						"resources": [
							{
								"type": "Microsoft.App/managedEnvironments",
								"name": "cae-main",
								"location": "westus2"
							}
						]
					}
				}
			}
		]
	}`)
	fbComputed := extractResourcesFromARMTemplateForSnapshot(
		computedModTemplate, nil, "westus2", stringDiagSnapshot, "sub-1", "",
	)
	require.Len(t, fbComputed, 1)
	require.True(t, fbComputed[0].DeploymentNameDynamic)
	require.False(t, fbComputed[0].EligibilityDynamic)
	// Merging against primary (which already has rg-a/cae-main) drops the duplicate cleanly.
	deduped := mergeFallbackTargets(primary, fbComputed, "sub-1")
	require.Len(t, deduped, 1)
	require.False(t, deduped[0].DeploymentNameDynamic)

	// Computed-name parent containing a literal short-circuited child clears inherited DeploymentNameDynamic.
	computedParentTemplate := []byte(`{
		"resources": [
			{
				"type": "Microsoft.Resources/deployments",
				"name": "[format('wrapper-{0}', uniqueString(resourceGroup().id))]",
				"resourceGroup": "rg-a",
				"properties": {
					"expressionEvaluationOptions": {"scope": "inner"},
					"template": {
						"resources": [
							{
								"type": "Microsoft.Resources/deployments",
								"name": "database",
								"resourceGroup": "rg-a",
								"properties": {
									"expressionEvaluationOptions": {"scope": "inner"},
									"template": {
										"resources": [
											{
												"type": "Microsoft.DBforPostgreSQL/flexibleServers",
												"name": "pg-literal-child",
												"location": "westus2",
												"sku": {"name": "Standard_B99ms", "tier": "Burstable"}
											}
										]
									}
								}
							}
						]
					}
				}
			}
		]
	}`)
	fbNested := extractResourcesFromARMTemplateForSnapshot(
		computedParentTemplate, nil, "westus2", stringDiagSnapshot, "sub-1", "",
	)
	require.Len(t, fbNested, 1)
	require.Equal(t, "pg-literal-child", fbNested[0].Name)
	require.True(t, fbNested[0].fromShortCircuited)
	require.False(t, fbNested[0].DeploymentNameDynamic)

	// Same-named deployments in different resource groups: rg-b/database short-circuits while rg-a/database does not.
	sameNameDiffRGTemplate := []byte(`{
		"resources": [
			{
				"type": "Microsoft.Resources/deployments",
				"name": "database",
				"resourceGroup": "rg-a",
				"properties": {
					"expressionEvaluationOptions": {"scope": "inner"},
					"template": {
						"resources": [
							{
								"type": "Microsoft.DBforPostgreSQL/flexibleServers",
								"name": "[format('pg-a-{0}', uniqueString(resourceGroup().id))]",
								"location": "westus2",
								"sku": {"name": "Standard_B1ms", "tier": "Burstable"}
							}
						]
					}
				}
			},
			{
				"type": "Microsoft.Resources/deployments",
				"name": "database",
				"resourceGroup": "rg-b",
				"properties": {
					"expressionEvaluationOptions": {"scope": "inner"},
					"template": {
						"resources": [
							{
								"type": "Microsoft.DBforPostgreSQL/flexibleServers",
								"name": "[format('pg-b-{0}', uniqueString(resourceGroup().id))]",
								"location": "westus2",
								"sku": {"name": "Standard_B99ms", "tier": "Burstable"}
							}
						]
					}
				}
			}
		]
	}`)
	rgBShortMsg := "The nested deployment '/subscriptions/sub-1/resourceGroups/rg-b/" +
		"providers/Microsoft.Resources/deployments/database' could not be expanded"
	rgBSnapshot := []byte(`{
		"predictedResources": [{"id": "` + expandedID + `"}],
		"diagnostics": ["Warning NestedDeploymentShortCircuited: ` + rgBShortMsg + `"]
	}`)
	fbDiffRG := extractResourcesFromARMTemplateForSnapshot(
		sameNameDiffRGTemplate, nil, "westus2", rgBSnapshot, "sub-1", "",
	)
	require.Len(t, fbDiffRG, 1)
	require.Equal(t, "rg-b", fbDiffRG[0].ResourceGroup)
	require.Equal(t, "Standard_B99ms", fbDiffRG[0].SKUName)

	// Inherited root RG for RG-scoped root template + Unicode RG parsing + unresolved module subscription.
	inheritedRGTemplate := []byte(`{
		"resources": [
			{
				"type": "Microsoft.Resources/deployments",
				"name": "database",
				"properties": {
					"expressionEvaluationOptions": {"scope": "inner"},
					"template": {
						"resources": [
							{
								"type": "Microsoft.DBforPostgreSQL/flexibleServers",
								"name": "pg-inherited-rg",
								"location": "westus2",
								"sku": {"name": "Standard_B99ms", "tier": "Burstable"}
							}
						]
					}
				}
			}
		]
	}`)
	unicodeMsg := "The nested deployment '/subscriptions/sub-1/resourceGroups/rg-\u0130-test/" +
		"providers/Microsoft.Resources/deployments/database' could not be expanded"
	unicodeSnapshot := []byte(`{
		"predictedResources": [{"id": "` + expandedID + `"}],
		"diagnostics": ["Warning NestedDeploymentShortCircuited: ` + unicodeMsg + `"]
	}`)
	fbInherited := extractResourcesFromARMTemplateForSnapshot(
		inheritedRGTemplate, nil, "westus2", unicodeSnapshot, "sub-1", "rg-\u0130-test",
	)
	require.Len(t, fbInherited, 1)
	require.Equal(t, "pg-inherited-rg", fbInherited[0].Name)
	require.True(t, fbInherited[0].fromShortCircuited)
	require.False(t, fbInherited[0].DeploymentNameDynamic)

	exact, uncertain := matchesShortCircuitedDeployment(
		[]shortCircuitedDeployment{{subscriptionID: "sub-other", resourceGroup: "rg-a", name: "database"}},
		"", true, "sub-1", "rg-a", false, "database",
	)
	require.False(t, exact)
	require.True(t, uncertain)

	// Dynamically-named target from an unmatched computed-name deployment is preserved even when
	// an unrelated resource of the same type exists in the same resource group.
	unrelatedPrimary := []TargetResource{
		{
			ResourceType:   ResourceTypePostgresFlexibleServer,
			Name:           "pg-unrelated",
			SubscriptionID: "sub-1",
			ResourceGroup:  "rg-a",
			Location:       "westus2",
		},
	}
	dynComputedFallback := []TargetResource{
		{
			ResourceType:          ResourceTypePostgresFlexibleServer,
			Name:                  "[format('pg-missing-{0}', uniqueString(resourceGroup().id))]",
			ResourceGroup:         "rg-a",
			Location:              "westus2",
			DeploymentNameDynamic: true,
		},
	}
	preserved := mergeFallbackTargets(unrelatedPrimary, dynComputedFallback, "sub-1")
	require.Len(t, preserved, 2)

	// Computed-name module without a literal resourceGroup (or with format('rg-{0}', ...))
	// deduplicates cleanly against snapshot primary targets without emitting duplicate warnings.
	noLiteralRGTemplate := []byte(`{
		"parameters": {"env": {"type": "string", "defaultValue": "a"}},
		"resources": [
			{
				"type": "Microsoft.Resources/deployments",
				"name": "[format('hosting-fmt-{0}', uniqueString(resourceGroup().id))]",
				"resourceGroup": "[format('rg-{0}', parameters('env'))]",
				"properties": {
					"expressionEvaluationOptions": {"scope": "inner"},
					"template": {
						"resources": [
							{
								"type": "Microsoft.App/managedEnvironments",
								"name": "cae-main",
								"location": "westus2"
							}
						]
					}
				}
			},
			{
				"type": "Microsoft.Resources/deployments",
				"name": "[format('hosting-inherited-{0}', uniqueString(resourceGroup().id))]",
				"properties": {
					"expressionEvaluationOptions": {"scope": "inner"},
					"template": {
						"resources": [
							{
								"type": "Microsoft.App/managedEnvironments",
								"name": "cae-main",
								"location": "westus2"
							}
						]
					}
				}
			}
		]
	}`)
	fbNoLiteralRG := extractResourcesFromARMTemplateForSnapshot(
		noLiteralRGTemplate, nil, "westus2", stringDiagSnapshot, "sub-1", "",
	)
	require.Len(t, fbNoLiteralRG, 2)
	dedupedNoLiteral := mergeFallbackTargets(primary, fbNoLiteralRG, "sub-1")
	require.Len(t, dedupedNoLiteral, 1)
	require.False(t, dedupedNoLiteral[0].DeploymentNameDynamic)

	// Composite format specifiers such as {0:D1} stay unresolved instead of producing a bogus literal SKU.
	compositeFormatTemplate := []byte(`{
		"parameters": {"cores": {"type": "int", "defaultValue": 1}},
		"resources": [
			{
				"type": "Microsoft.DBforPostgreSQL/flexibleServers",
				"name": "pg-composite-fmt",
				"location": "westus2",
				"sku": {"name": "[format('Standard_B{0:D1}ms', parameters('cores'))]", "tier": "Burstable"}
			}
		]
	}`)
	fbFmt := extractResourcesFromARMTemplate(compositeFormatTemplate, nil, "westus2")
	require.Len(t, fbFmt, 1)
	require.True(t, fbFmt[0].SKUNameDynamic)

	// Overflowing placeholder index must return unresolved without panicking.
	_, ok := evalARMFormat("Standard_B{9999999999999999999}ms", []any{1})
	require.False(t, ok)

	// Confirmed short-circuited target is retained even if an earlier expanded deployment had the same ID.
	shortSameID := []TargetResource{
		{
			ResourceType:       ResourceTypeManagedEnvironment,
			Name:               "cae-main",
			SubscriptionID:     "sub-1",
			ResourceGroup:      "rg-a",
			Location:           "unsupported-region",
			fromShortCircuited: true,
		},
	}
	retained := mergeFallbackTargets(primary, shortSameID, "sub-1")
	require.Len(t, retained, 2)
}

func TestExtractResourcesFromARMTemplate_ContainingLanguageVersionScopeDefault(t *testing.T) {
	// ARM 1.0 parent omits expressionEvaluationOptions.scope -> defaults to outer (uses parent's sku = Standard_B1ms).
	arm10 := []byte(`{
		"parameters": {"sku": {"type": "string", "defaultValue": "Standard_B1ms"}},
		"resources": [
			{
				"type": "Microsoft.Resources/deployments",
				"name": "nested",
				"properties": {
					"parameters": {"sku": {"value": "Standard_B99ms"}},
					"template": {
						"languageVersion": "2.0",
						"parameters": {"sku": {"type": "string", "defaultValue": "Standard_B99ms"}},
						"resources": {
							"srv": {
								"type": "Microsoft.DBforPostgreSQL/flexibleServers",
								"name": "pg-v1-parent",
								"location": "westus2",
								"sku": {"name": "[parameters('sku')]", "tier": "Burstable"}
							}
						}
					}
				}
			}
		]
	}`)
	targets10 := extractResourcesFromARMTemplate(arm10, nil, "westus2")
	require.Len(t, targets10, 1)
	require.Equal(t, "Standard_B1ms", targets10[0].SKUName)

	// ARM 2.0 parent omits expressionEvaluationOptions.scope -> defaults to inner (uses child param Standard_B2s).
	arm20 := []byte(`{
		"languageVersion": "2.0",
		"parameters": {"sku": {"type": "string", "defaultValue": "Standard_B99ms"}},
		"resources": {
			"nested": {
				"type": "Microsoft.Resources/deployments",
				"name": "nested",
				"properties": {
					"parameters": {"sku": {"value": "Standard_B2s"}},
					"template": {
						"parameters": {"sku": {"type": "string"}},
						"resources": [
							{
								"type": "Microsoft.DBforPostgreSQL/flexibleServers",
								"name": "pg-v2-parent",
								"location": "westus2",
								"sku": {"name": "[parameters('sku')]", "tier": "Burstable"}
							}
						]
					}
				}
			}
		}
	}`)
	targets20 := extractResourcesFromARMTemplate(arm20, nil, "westus2")
	require.Len(t, targets20, 1)
	require.Equal(t, "Standard_B2s", targets20[0].SKUName)
}
