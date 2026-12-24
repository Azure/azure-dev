// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package provisioning

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/synthesis"
	"azure.ai.projects/synthesis/testutil"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/bicep"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBYONonBooleanIncludeAcrReachesARM(t *testing.T) {
	for _, preview := range []bool{false, true} {
		for _, value := range []any{"true", "false", "[equals(1, 1)]", 1.0, nil} {
			t.Run(fmt.Sprintf("preview=%t/value=%v", preview, value), func(t *testing.T) {
				p, fake := offlineBYOProvider(t)
				p.onDiskSource = &templateSource{
					mode: templateModeBicep, armTemplate: p.armTemplate,
					parameters: map[string]any{
						"includeAcr":     map[string]any{"value": value},
						"monitoringMode": map[string]any{"value": "none"},
					},
				}
				var err error
				if preview {
					_, err = p.Preview(t.Context(), func(string) {})
				} else {
					_, err = p.Deploy(t.Context(), func(string) {})
				}
				require.ErrorContains(t, err, "InvalidTemplate")
				require.ErrorContains(t, err, "offline ARM includeAcr type validation")
				assert.Equal(t, map[string]any{"value": value}, fake.parameters["includeAcr"])
				assert.NotContains(t, fake.parameters, "kubeletObjectId")
				assert.Contains(t, fake.requests, "GET "+offlineClusterID)
				assert.Zero(t, fake.writes)
				assert.Zero(t, fake.previews)
			})
		}
	}
}

func TestBYOPrepareValidatesSuppliedKubeletForACR(t *testing.T) {
	for _, includeAcr := range []bool{false, true} {
		for _, test := range []struct {
			name      string
			parameter any
			duplicate bool
			valid     bool
		}{
			{"empty", map[string]any{"value": ""}, false, false},
			{"whitespace", map[string]any{"value": " "}, false, false},
			{"non-string", map[string]any{"value": 1}, false, false},
			{"invalid GUID", map[string]any{"value": "not-a-guid"}, false, false},
			{"null", map[string]any{"value": nil}, false, false},
			{"reference", map[string]any{"reference": map[string]any{"secretName": "kubelet"}}, false, false},
			{"extra envelope field", map[string]any{"value": offlineKubeletObjectID, "extra": true}, false, false},
			{"duplicate", map[string]any{"value": offlineKubeletObjectID}, true, false},
			{"different", map[string]any{"value": suppliedHostingPrincipal}, false, false},
			{"matching", map[string]any{"value": strings.ToUpper(offlineKubeletObjectID)}, false, true},
		} {
			t.Run(fmt.Sprintf("includeAcr=%t/%s", includeAcr, test.name), func(t *testing.T) {
				p, fake := offlineBYOProvider(t)
				source, err := p.resolveTemplate(t.Context(), func(string) {})
				require.NoError(t, err)
				delete(source.parameters, "includeAcr")
				source.parameters["INCLUDEACR"] = map[string]any{"value": includeAcr}
				source.parameters["KUBELETOBJECTID"] = test.parameter
				if test.duplicate {
					source.parameters["kubeletObjectId"] = test.parameter
				}
				err = p.prepareBYO(t.Context(), source, func(string) {})
				if includeAcr && !test.valid {
					require.ErrorContains(t, err, "kubeletObjectId")
					if test.name == "different" {
						require.ErrorContains(t, err, suppliedHostingPrincipal)
						require.ErrorContains(t, err, offlineKubeletObjectID)
						require.ErrorContains(t, err, offlineClusterID)
						assert.Contains(t, fake.requests, "GET "+offlineClusterID)
					} else {
						assert.Empty(t, fake.requests, "invalid local inputs must fail before Azure reads")
					}
				} else {
					require.NoError(t, err)
					assert.Contains(t, fake.requests, "GET "+offlineClusterID)
				}
				assert.Equal(t, test.parameter, source.parameters["KUBELETOBJECTID"])
				if test.duplicate {
					assert.Equal(t, test.parameter, source.parameters["kubeletObjectId"])
				}
				assert.Equal(t, map[string]any{"value": includeAcr}, source.parameters["INCLUDEACR"])
			})
		}
	}
}

func TestBYOKubeletBindingFailureBeforeRegistryWrites(t *testing.T) {
	for _, preview := range []bool{false, true} {
		for _, external := range []bool{false, true} {
			for _, failure := range []string{"mismatch", "invalid GUID", "missing actual identity"} {
				t.Run(fmt.Sprintf("preview=%t/external=%t/%s", preview, external, failure), func(t *testing.T) {
					t.Setenv(synthesis.ACRReuseEnvVar, "true")
					p, fake := offlineBYOProvider(t)
					env := &resolveEnvStubEnvServer{envName: "test"}
					p.azdClient = newResolveEnvTestClient(t, env, &resolveEnvStubPromptServer{})
					p.acrPromptedEnv = map[string]string{envKeySubscriptionID: p.subID, envKeyLocation: p.location}
					source, err := p.resolveTemplate(t.Context(), func(string) {})
					require.NoError(t, err)
					source.parameters["includeAcr"] = map[string]any{"value": true}
					principal := suppliedHostingPrincipal
					expectedError := "does not match"
					switch failure {
					case "invalid GUID":
						principal = "not-a-guid"
						expectedError = "literal principal object ID GUID"
					case "missing actual identity":
						principal = offlineKubeletObjectID
						fake.kubeletID = ""
						expectedError = "Kubelet identity principal could not be verified"
					}
					source.parameters["kubeletObjectId"] = map[string]any{"value": principal}
					if external {
						source.parameters["existingAcrResourceId"] = map[string]any{
							"value": "/subscriptions/target-sub/resourceGroups/shared/providers/" +
								"Microsoft.ContainerRegistry/registries/registry",
						}
					}
					original := maps.Clone(source.parameters)
					p.onDiskSource = source
					p.acrRequest = func(_ context.Context, method, path, _ string, _ any) error {
						t.Errorf("registry access must not start after invalid kubelet binding: %s %s", method, path)
						return fmt.Errorf("unexpected registry request")
					}
					if preview {
						_, err = p.Preview(t.Context(), func(string) {})
					} else {
						_, err = p.Deploy(t.Context(), func(string) {})
					}
					require.ErrorContains(t, err, expectedError)
					assert.Equal(t, original, source.parameters)
					assert.Zero(t, fake.writes)
					assert.Zero(t, fake.previews)
					assert.Empty(t, env.set)
					assert.Empty(t, env.config)
					assert.Nil(t, p.acrPending)
					assert.Len(t, p.acrPromptedEnv, 2)
				})
			}
		}
	}
}

func TestBYOSuppliedBindingsPreserveExplicitValues(t *testing.T) {
	for _, binding := range []string{"hostingPrincipalId", "workloadPrincipalId", "federatedIdentityRoleDefinitionId"} {
		for _, declared := range []bool{false, true} {
			for _, preview := range []bool{false, true} {
				for _, parameter := range []any{
					map[string]any{"value": "explicit-" + binding},
					map[string]any{"value": ""},
					map[string]any{"reference": map[string]any{"secretName": binding}},
				} {
					t.Run(fmt.Sprintf("%s/declared=%t/preview=%t/%v", binding, declared, preview, parameter),
						func(t *testing.T) {
							p, fake, _ := suppliedProvider(t, 7)
							source, err := p.resolveTemplate(t.Context(), func(string) {})
							require.NoError(t, err)
							parameterName := strings.ToUpper(binding)
							source.parameters[parameterName] = parameter
							if !declared {
								definitions, ok := source.armTemplate["parameters"].(map[string]any)
								require.True(t, ok)
								delete(definitions, binding)
							}
							p.onDiskSource = source
							if preview {
								_, err = p.Preview(t.Context(), func(string) {})
							} else {
								_, err = p.Deploy(t.Context(), func(string) {})
							}
							if declared {
								require.NoError(t, err)
							} else {
								require.ErrorContains(t, err, "InvalidTemplate")
								require.ErrorContains(t, err, "offline ARM undeclared parameter: "+parameterName)
								assert.Zero(t, fake.base.writes)
								assert.Zero(t, fake.base.previews)
							}
							assert.Equal(t, parameter, fake.base.parameters[parameterName])
							assert.NotContains(t, fake.base.parameters, binding)
							assert.Contains(t, fake.requests, "GET "+offlineClusterID)
						})
				}
			}
		}
	}
}

func TestBYOFederationRoleBindingFollowsCompiledPlan(t *testing.T) {
	const rolePath = "/subscriptions/target-sub/providers/Microsoft.Authorization/roleDefinitions"
	const roleID = rolePath + "/aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	for _, tt := range []struct {
		name             string
		hasGrant         bool
		conditionalGrant bool
		hasDiagnostics   bool
		roleDefinition   map[string]any
		explicit         bool
		embedded         bool
		deduplication    bool
		lookupSucceeds   bool
		wantLookup       bool
	}{
		{name: "built-in inactive grants", embedded: true},
		{name: "custom inactive grant"},
		{name: "active grant", hasGrant: true, wantLookup: true, lookupSucceeds: true},
		{name: "conditional grant in snapshot", conditionalGrant: true, wantLookup: true, lookupSucceeds: true},
		{name: "active lookup failure", hasGrant: true, wantLookup: true},
		{name: "snapshot diagnostics present", hasDiagnostics: true, wantLookup: true, lookupSucceeds: true},
		{name: "required root parameter",
			roleDefinition: map[string]any{"type": "string"}, wantLookup: true, lookupSucceeds: true},
		{name: "required default length",
			roleDefinition: map[string]any{"type": "string", "defaultValue": "", "minLength": 1.0},
			wantLookup:     true, lookupSucceeds: true},
		{name: "explicit binding", hasGrant: true, explicit: true},
		{name: "deduplication still needs role", deduplication: true, wantLookup: true, lookupSucceeds: true},
	} {
		for _, preview := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/preview=%t", tt.name, preview), func(t *testing.T) {
				p, fake, compiler := suppliedProvider(t, 7)
				if !tt.embedded {
					template := multiAccountBYOTemplate(map[string]any{"allowProjectManagement": true}, nil, "account-a")
					if tt.roleDefinition != nil {
						definitions, ok := template["parameters"].(map[string]any)
						require.True(t, ok)
						definitions["federatedIdentityRoleDefinitionId"] = tt.roleDefinition
					}
					predicted := []map[string]any{
						{
							"id":   suppliedGroupID + "/providers/Microsoft.CognitiveServices/accounts/account-a",
							"type": "Microsoft.CognitiveServices/accounts",
							"name": "account-a",
							"properties": map[string]any{
								"agentHostingConfigurations": []any{map[string]any{
									"hostingType":                         "ManagedCluster",
									"clusterResourceId":                   offlineClusterID,
									"storageAccountResourceId":            suppliedStorageID,
									"hostingManagementIdentityResourceId": suppliedHostingID,
									"workloadIdentityResourceId":          suppliedWorkloadID,
								}},
							},
						},
					}
					if tt.hasGrant || tt.conditionalGrant {
						grant := map[string]any{
							"id":   suppliedGroupID + "/providers/Microsoft.Authorization/roleAssignments/federation",
							"type": "Microsoft.Authorization/roleAssignments",
							"name": "federation",
						}
						if tt.conditionalGrant {
							grant["condition"] = "[parameters('runtimeCondition')]"
						}
						predicted = append(predicted, grant)
					}
					if tt.deduplication {
						predicted = append(predicted, map[string]any{
							"id":   suppliedStorageID,
							"type": "Microsoft.Storage/storageAccounts",
							"name": "customer",
						})
					}
					diagnostics := []any{}
					if tt.hasDiagnostics {
						diagnostics = []any{map[string]any{"code": "BCP081", "message": "diagnostic"}}
					}
					snapRaw, marshalErr := json.Marshal(map[string]any{
						"predictedResources": predicted,
						"diagnostics":        diagnostics,
						"outputs":            map[string]any{"AZURE_AI_ACCOUNT_NAME": "account-a"},
					})
					require.NoError(t, marshalErr)
					compiler.snapshotResult = snapRaw

					params := map[string]any{"monitoringMode": map[string]any{"value": "none"}}
					if tt.explicit {
						params["FEDERATEDIDENTITYROLEDEFINITIONID"] = map[string]any{"value": roleID}
					}
					p.armTemplate = template
					p.onDiskSource = &templateSource{mode: templateModeBicep, armTemplate: template, parameters: params}
				}
				if !tt.lookupSucceeds {
					fake.overrides[strings.ToLower(rolePath)] = suppliedReply{403,
						map[string]any{"error": map[string]string{"code": "AuthorizationFailed"}}}
				}
				var err error
				if preview {
					_, err = p.Preview(t.Context(), func(string) {})
				} else {
					_, err = p.Deploy(t.Context(), func(string) {})
				}
				if tt.wantLookup && !tt.lookupSucceeds {
					require.ErrorContains(t, err, "resolve built-in federation role")
					assert.Zero(t, fake.base.writes)
					assert.Zero(t, fake.base.previews)
				} else {
					require.NoError(t, err)
					if preview {
						assert.Equal(t, 1, fake.base.previews)
						assert.Zero(t, fake.base.writes)
					} else {
						assert.Equal(t, 1, fake.base.writes)
						assert.Zero(t, fake.base.previews)
					}
					if tt.explicit {
						assert.Equal(t, map[string]any{"value": roleID},
							fake.base.parameters["FEDERATEDIDENTITYROLEDEFINITIONID"])
						assert.NotContains(t, fake.base.parameters, "federatedIdentityRoleDefinitionId")
					} else if tt.wantLookup {
						assert.Equal(t, map[string]any{"value": roleID},
							fake.base.parameters["federatedIdentityRoleDefinitionId"])
					} else {
						assert.NotContains(t, fake.base.parameters, "federatedIdentityRoleDefinitionId")
					}
				}
				if tt.wantLookup {
					assert.Contains(t, fake.reads, rolePath)
				} else {
					assert.NotContains(t, fake.reads, rolePath)
					assert.Contains(t, fake.requests, "GET "+suppliedHostingID)
					assert.Contains(t, fake.requests, "GET "+suppliedWorkloadID)
					if !tt.deduplication {
						assert.Contains(t, fake.requests, "GET "+suppliedStorageID)
					}
					assert.Contains(t, fake.requests, "GET "+suppliedWorkloadID+
						"/providers/Microsoft.Authorization/roleAssignments")
				}
			})
		}
	}
}

func TestBYOSuppliedUsesEffectiveDeploymentInputs(t *testing.T) {
	for _, name := range []string{"parameters", "template default", "without YAML", "disabled", "undeclared"} {
		t.Run(name, func(t *testing.T) {
			p, fake, compiler := suppliedProvider(t, 7)
			clusterID := offlineClusterID + "-effective"
			fake.base.clusterID = clusterID
			compiler.snapshotResult = suppliedSnapshotJSON(t, 7, clusterID)
			p.onDiskSource = &templateSource{
				mode:        templateModeBicep,
				armTemplate: p.armTemplate,
				parameters:  map[string]any{"monitoringMode": map[string]any{"value": "none"}},
			}
			source, err := p.resolveTemplate(t.Context(), func(string) {})
			require.NoError(t, err)
			hosting := map[string]any{
				"enabled": true, "hostingType": "ManagedCluster", "name": "custom",
				"clusterResourceId": clusterID, "storageAccountResourceId": suppliedStorageID,
				"hostingManagementIdentityResourceId": suppliedHostingID,
				"workloadIdentityResourceId":          suppliedWorkloadID,
				"customSetting":                       true,
			}
			delete(source.parameters, "agentHosting")
			source.parameters["AGENTHOSTING"] = map[string]any{"value": hosting}
			definitions, ok := source.armTemplate["parameters"].(map[string]any)
			require.True(t, ok)
			switch name {
			case "template default", "without YAML":
				result, err := synthesis.Synthesize(synthesis.Input{ServiceName: "project",
					RawAzureYAML: []byte("services:\n  project:\n    host: azure.ai.project\n")})
				require.NoError(t, err)
				p.synthResult = result
				if name == "template default" {
					delete(source.parameters, "AGENTHOSTING")
					definition, ok := definitions["agentHosting"].(map[string]any)
					require.True(t, ok)
					definition["defaultValue"] = hosting
				}
			case "disabled":
				hosting["enabled"], hosting["clusterResourceId"] = false, 42
				compiler.snapshotResult = []byte(`{"predictedResources":[],"diagnostics":[],"outputs":{}}`)
			case "undeclared":
				delete(definitions, "agentHosting")
				source.armTemplate["resources"] = map[string]any{"account": map[string]any{
					"type": "Microsoft.CognitiveServices/accounts", "name": "cog-native",
					"properties": map[string]any{"allowProjectManagement": true},
				}}
				source.parameters["AGENTHOSTING"] = map[string]any{"value": "leave undeclared parameters to ARM"}
			}
			var progress []string
			require.NoError(t, p.prepareBYO(t.Context(), source, func(message string) {
				progress = append(progress, message)
			}))
			assert.NotContains(t, source.parameters, "agentHosting")
			if name == "disabled" || name == "undeclared" {
				assert.Empty(t, fake.requests)
				assert.NotContains(t, source.parameters, "federatedIdentityRoleDefinitionId")
				assert.Empty(t, progress)
				if name == "undeclared" {
					assert.Empty(t, compiler.snapshotCalls, "non-BYO template must fast-skip snapshot")
				}
			} else {
				assert.Equal(t, []string{
					"Checking AKS and supporting resources...",
					"Checking required permissions...",
					"Resolving deployment identity and role bindings...",
				}, byoPreparationStages(progress))
				assert.Contains(t, fake.requests, "GET "+clusterID)
				assert.NotContains(t, fake.requests, "GET "+offlineClusterID)
				assert.Equal(t, map[string]any{"value": suppliedHostingPrincipal}, source.parameters["hostingPrincipalId"])
				assert.Equal(t, map[string]any{"value": suppliedWorkloadPrincipal}, source.parameters["workloadPrincipalId"])
				if name == "template default" {
					assert.NotContains(t, source.parameters, "AGENTHOSTING")
				} else {
					assert.Equal(t, map[string]any{"value": hosting}, source.parameters["AGENTHOSTING"])
				}
			}
		})
	}
}

func TestBYOPlanOptionalSupportingSelections(t *testing.T) {
	for _, value := range []any{nil, "", suppliedStorageID} {
		t.Run(fmt.Sprint(value), func(t *testing.T) {
			p, _ := offlineBYOProvider(t)
			source, err := p.resolveTemplate(t.Context(), func(string) {})
			require.NoError(t, err)
			source.parameters["agentHosting"] = map[string]any{"value": map[string]any{
				"enabled":                  true,
				"clusterResourceId":        offlineClusterID,
				"storageAccountResourceId": value,
			}}
			plan, err := p.identifyBYOTemplatePlan(t.Context(), source)
			require.NoError(t, err)
			if value == suppliedStorageID {
				assert.Equal(t, suppliedStorageID, plan.Storage.ID)
				assert.True(t, plan.Storage.Supplied)
				assert.Empty(t, plan.Storage.Missing)
			} else {
				assert.Empty(t, plan.Storage.ID)
				assert.False(t, plan.Storage.Supplied)
				assert.Equal(t, "/subscriptions/target-sub/resourceGroups/target-rg", plan.Storage.Parent)
				assert.Equal(t, "created by embedded template", plan.Storage.Missing)
			}
		})
	}
}

func TestBYOSuppliedAllowsIdenticalIdentities(t *testing.T) {
	p, fake, _ := suppliedProvider(t, 7)
	result, err := synthesis.Synthesize(synthesis.Input{ServiceName: "project",
		RawAzureYAML: []byte(strings.Replace(suppliedYAML(7), suppliedWorkloadID, suppliedHostingID, 1))})
	require.NoError(t, err)
	p.synthResult = result
	_, err = p.Deploy(t.Context(), func(string) {})
	require.NoError(t, err)
	assert.Equal(t, 1, fake.base.writes)
	for _, binding := range []string{"hostingPrincipalId", "workloadPrincipalId"} {
		assert.Equal(t, map[string]any{"value": suppliedHostingPrincipal}, fake.base.parameters[binding])
	}
}

func TestBYOSuppliedPreflightUsesCustomizedCompiledPlan(t *testing.T) {
	p, fake, compiler := suppliedProvider(t, 7)
	snapRaw, err := json.Marshal(map[string]any{
		"predictedResources": []map[string]any{{
			"id":   "/subscriptions/target-sub/resourceGroups/custom-rg/providers/Microsoft.CognitiveServices/accounts/custom-account",
			"type": "Microsoft.CognitiveServices/accounts",
			"name": "custom-account",
			"properties": map[string]any{"agentHostingConfigurations": []any{map[string]any{
				"hostingType":                         "ManagedCluster",
				"clusterResourceId":                   offlineClusterID,
				"storageAccountResourceId":            suppliedStorageID,
				"hostingManagementIdentityResourceId": suppliedHostingID,
				"workloadIdentityResourceId":          suppliedWorkloadID,
			}}},
		}},
		"diagnostics": []any{},
		"outputs":     map[string]any{},
	})
	require.NoError(t, err)
	compiler.snapshotResult = snapRaw
	p.onDiskSource = &templateSource{
		mode: templateModeBicep, armTemplate: p.armTemplate,
		parameters: map[string]any{
			"includeAcr":     map[string]any{"value": true},
			"monitoringMode": map[string]any{"value": "none"},
		},
	}
	source, err := p.resolveTemplate(t.Context(), func(string) {})
	require.NoError(t, err)
	plan, err := p.identifyBYOTemplatePlan(t.Context(), source)
	require.NoError(t, err)
	assert.Equal(t, suppliedStorageID, plan.Storage.ID)
	assert.True(t, plan.Storage.Supplied)
	var progress strings.Builder
	_, err = p.Deploy(t.Context(), func(message string) { progress.WriteString(message) })
	require.NoError(t, err, progress.String())
	assert.Equal(t, 1, fake.base.writes)
	assert.Equal(t, p.armTemplate, fake.base.template)
	assert.Empty(t, compiler.buildParamCalls)
	assert.Equal(t, map[string]any{"value": offlineKubeletObjectID}, fake.base.parameters["kubeletObjectId"])
}

func TestBYOSuppliedIdentityRequiresRealPrincipalBinding(t *testing.T) {
	for _, body := range []map[string]any{
		{"id": suppliedHostingID},
		{"id": suppliedHostingID, "properties": map[string]any{"principalId": "invalid"}},
		{"id": suppliedWorkloadID, "properties": map[string]any{"principalId": suppliedHostingPrincipal}},
	} {
		p, fake, _ := suppliedProvider(t, 2)
		fake.overrides[strings.ToLower(suppliedHostingID)] = suppliedReply{status: 200, body: body}
		_, err := p.Deploy(t.Context(), func(string) {})
		require.Error(t, err)
		assert.Zero(t, fake.base.writes)
		assert.Zero(t, fake.base.previews)
	}
}

func customBYOProperties(clusterExpr any) map[string]any {
	return map[string]any{"agentHostingConfigurations": []any{map[string]any{
		"hostingType":                         "ManagedCluster",
		"clusterResourceId":                   clusterExpr,
		"storageAccountResourceId":            suppliedStorageID,
		"hostingManagementIdentityResourceId": suppliedHostingID,
		"workloadIdentityResourceId":          suppliedWorkloadID,
	}}}
}

func snapshotJSONForResources(t *testing.T, resources []map[string]any, outputs map[string]any) []byte {
	t.Helper()
	if outputs == nil {
		outputs = map[string]any{}
	}
	raw, err := json.Marshal(map[string]any{
		"predictedResources": resources,
		"diagnostics":        []any{},
		"outputs":            outputs,
	})
	require.NoError(t, err)
	return raw
}

func customTemplateWithoutAgentHosting(
	t *testing.T, mask int, accountProps any,
) (*FoundryProvisioningProvider, *suppliedARMFake, *templateSource) {
	t.Helper()
	p, fake, compiler := suppliedProvider(t, mask)
	result, err := synthesis.Synthesize(synthesis.Input{
		ServiceName:  "project",
		RawAzureYAML: []byte("services:\n  project:\n    host: azure.ai.project\n    monitoring: {enabled: false}\n"),
	})
	require.NoError(t, err)
	p.synthResult = result
	definitions, ok := p.armTemplate["parameters"].(map[string]any)
	require.True(t, ok)
	delete(definitions, "agentHosting")
	delete(definitions, "kubeletObjectId")
	definitions["aksClusterId"] = map[string]any{"type": "string", "defaultValue": offlineClusterID}
	p.armTemplate["resources"] = map[string]any{"customAccount": map[string]any{
		"type": "Microsoft.CognitiveServices/accounts", "name": "custom-account", "properties": accountProps,
	}}
	if accountProps != nil {
		compiler.snapshotResult = snapshotJSONForResources(t, []map[string]any{{
			"id":         suppliedGroupID + "/providers/Microsoft.CognitiveServices/accounts/custom-account",
			"type":       "Microsoft.CognitiveServices/accounts",
			"name":       "custom-account",
			"properties": accountProps,
		}}, nil)
	} else {
		compiler.snapshotResult = snapshotJSONForResources(t, []map[string]any{}, nil)
	}
	source := &templateSource{
		mode: templateModeBicep, armTemplate: p.armTemplate,
		parameters: map[string]any{
			"includeAcr":     map[string]any{"value": false},
			"monitoringMode": map[string]any{"value": "none"},
		},
	}
	p.onDiskSource = source
	return p, fake, source
}

func TestBYOCustomTemplateWithoutAgentHosting(t *testing.T) {
	tool := testutil.LookupBicep(t)
	t.Setenv("AZD_BICEP_TOOL_PATH", tool)
	customClusterID := offlineClusterID + "-custom"
	for _, preview := range []bool{false, true} {
		for _, scenario := range []string{
			"renamed parameter", "resource loop", "spread properties",
			"disabled agentHosting parameter", "preflight failure",
		} {
			t.Run(fmt.Sprintf("preview=%t/%s", preview, scenario), func(t *testing.T) {
				p, fake, _ := customTemplateWithoutAgentHosting(t, 7, nil)
				p.subID = "00000000-0000-0000-0000-000000000010"
				p.tenantID = "00000000-0000-0000-0000-000000000099"
				fake.base.clusterID = customClusterID
				if scenario == "preflight failure" {
					fake.base.clusterVersion = "1.30.0"
				}

				dir := t.TempDir()
				var bicepSrc strings.Builder
				bicepSrc.WriteString("targetScope = 'resourceGroup'\n")
				bicepSrc.WriteString("param location string = 'westus'\n")
				bicepSrc.WriteString("param includeAcr bool = false\n")
				bicepSrc.WriteString("param monitoringMode string = 'none'\n")
				bicepSrc.WriteString("param federatedIdentityRoleDefinitionId string = ''\n")
				bicepSrc.WriteString("param hostingPrincipalId string = ''\n")
				bicepSrc.WriteString("param workloadPrincipalId string = ''\n")
				bicepSrc.WriteString("param byoAksExistingRoleAssignmentKeys array = []\n")
				bicepSrc.WriteString("param aksClusterId string = '" + offlineClusterID + "'\n")
				if scenario == "disabled agentHosting parameter" {
					bicepSrc.WriteString("param agentHosting object = { enabled: false }\n")
				}
				bicepSrc.WriteString("var baseProps = { allowProjectManagement: true }\n")
				bicepSrc.WriteString("var aksCfg = [{\n" +
					"  hostingType: 'ManagedCluster'\n" +
					"  name: 'default'\n" +
					"  clusterResourceId: aksClusterId\n" +
					"  storageAccountResourceId: '" + suppliedStorageID + "'\n" +
					"  hostingManagementIdentityResourceId: '" + suppliedHostingID + "'\n" +
					"  workloadIdentityResourceId: '" + suppliedWorkloadID + "'\n" +
					"}]\n")
				switch scenario {
				case "resource loop":
					bicepSrc.WriteString("var clusters = ['unused', aksClusterId]\n")
					bicepSrc.WriteString("resource customAccounts 'Microsoft.CognitiveServices/accounts@2026-07-15-preview' = " +
						"[for i in range(0, 2): if (i == 1) {\n" +
						"  name: 'custom-account-${i}'\n" +
						"  location: location\n" +
						"  kind: 'AIServices'\n" +
						"  sku: { name: 'S0' }\n" +
						"  properties: {\n" +
						"    agentHostingConfigurations: [{\n" +
						"      hostingType: 'ManagedCluster'\n" +
						"      name: 'default'\n" +
						"      clusterResourceId: clusters[i]\n" +
						"      storageAccountResourceId: '" + suppliedStorageID + "'\n" +
						"      hostingManagementIdentityResourceId: '" + suppliedHostingID + "'\n" +
						"      workloadIdentityResourceId: '" + suppliedWorkloadID + "'\n" +
						"    }]\n" +
						"  }\n" +
						"}]\n")
				case "spread properties":
					bicepSrc.WriteString("var aksProps = { agentHostingConfigurations: aksCfg }\n")
					bicepSrc.WriteString("resource customAccount 'Microsoft.CognitiveServices/accounts@2026-07-15-preview' = {\n" +
						"  name: 'custom-account'\n" +
						"  location: location\n" +
						"  kind: 'AIServices'\n" +
						"  sku: { name: 'S0' }\n" +
						"  properties: { ...baseProps, ...aksProps }\n" +
						"}\n")
				default:
					bicepSrc.WriteString("resource customAccount 'Microsoft.CognitiveServices/accounts@2026-07-15-preview' = {\n" +
						"  name: 'custom-account'\n" +
						"  location: location\n" +
						"  kind: 'AIServices'\n" +
						"  sku: { name: 'S0' }\n" +
						"  properties: { agentHostingConfigurations: aksCfg }\n" +
						"}\n")
				}
				bicepSrc.WriteString("output suppressUnused string = '${includeAcr}${monitoringMode}" +
					"${federatedIdentityRoleDefinitionId}${hostingPrincipalId}${workloadPrincipalId}" +
					"${length(byoAksExistingRoleAssignmentKeys)}${baseProps.allowProjectManagement}'\n")
				if scenario == "disabled agentHosting parameter" {
					bicepSrc.WriteString("output suppressHosting bool = bool(agentHosting.enabled)\n")
				}

				bicepPath := filepath.Join(dir, "main.bicep")
				require.NoError(t, os.WriteFile(bicepPath, []byte(bicepSrc.String()), 0o600))
				realCli := newProvisioningBicepCompiler()
				built, buildErr := realCli.Build(t.Context(), bicepPath)
				require.NoError(t, buildErr)
				compiledTmpl, parseErr := unmarshalARMTemplate(built.Compiled, bicepPath)
				require.NoError(t, parseErr)

				params := map[string]any{
					"aksClusterId":   map[string]any{"value": customClusterID},
					"includeAcr":     map[string]any{"value": false},
					"monitoringMode": map[string]any{"value": "none"},
				}
				if scenario == "disabled agentHosting parameter" {
					params["agentHosting"] = map[string]any{"value": map[string]any{
						"enabled": false, "clusterResourceId": 42,
					}}
				}
				p.bicepCliInstance = realCli
				p.onDiskSource = &templateSource{
					mode:        templateModeBicep,
					sourcePath:  bicepPath,
					armTemplate: compiledTmpl,
					parameters:  params,
				}

				var err error
				if preview {
					_, err = p.Preview(t.Context(), func(string) {})
				} else {
					_, err = p.Deploy(t.Context(), func(string) {})
				}

				assert.Contains(t, fake.requests, "GET "+customClusterID)
				if scenario == "preflight failure" {
					require.ErrorContains(t, err, "The running Kubernetes version is below the required minimum")
					assert.Zero(t, fake.base.writes)
					assert.Zero(t, fake.base.previews)
					return
				}
				require.NoError(t, err)
				assert.NotContains(t, fake.base.parameters, "hostingPrincipalId",
					"fallback custom templates without agentHosting do not auto-inject principal IDs")
				assert.NotContains(t, fake.base.parameters, "workloadPrincipalId")
				assert.Contains(t, fake.base.parameters, "federatedIdentityRoleDefinitionId")
				if scenario != "disabled agentHosting parameter" {
					assert.NotContains(t, fake.base.parameters, "agentHosting")
				}
			})
		}
	}
}

func TestBYOFallbackPreviewSkipsUnneededProjectIdentity(t *testing.T) {
	p, fake, _ := customTemplateWithoutAgentHosting(t, 7, customBYOProperties(offlineClusterID))
	deploymentID := "/subscriptions/" + p.subID + "/providers/Microsoft.Resources/deployments/" + p.deploymentName()
	fake.overrides[strings.ToLower(deploymentID)] = suppliedReply{status: http.StatusOK, body: map[string]any{
		"properties": map[string]any{
			"provisioningState": "Succeeded",
			"outputs":           map[string]any{"AZURE_AI_PROJECT_ID": map[string]any{"value": offlineProjectID}},
		},
	}}
	fake.overrides[strings.ToLower(offlineProjectID)] = suppliedReply{status: http.StatusNotFound, body: map[string]any{
		"error": map[string]string{"code": "ResourceNotFound"},
	}}

	_, err := p.Preview(t.Context(), func(string) {})
	require.NoError(t, err)
	assert.Contains(t, fake.requests, "GET "+deploymentID)
	assert.NotContains(t, fake.requests, "GET "+offlineProjectID)
	assert.Equal(t, 1, fake.base.previews)
	assert.Zero(t, fake.base.writes)
}

func TestBYOFallbackRegistryRouting(t *testing.T) {
	outMode := func(val, cond any) map[string]any {
		out := map[string]any{"type": "string", "value": val}
		if cond != nil {
			out["condition"] = cond
		}
		return map[string]any{"AZD_FOUNDRY_ACR_MODE": out}
	}
	p := &FoundryProvisioningProvider{brownfieldEndpoint: offlineProjectEndpoint}
	for _, mode := range []string{"create", "reuse-connect", "none", "already-connected"} {
		reject := mode == "create" || mode == "reuse-connect"
		src := &templateSource{armTemplate: map[string]any{"outputs": outMode(mode, nil)}, parameters: map[string]any{}}
		if reject {
			require.ErrorContains(t, p.rejectFallbackBYORegistry(src), "existing-project container registry routing")
			src.parameters["acrMode"] = map[string]any{"value": "none"}
			require.ErrorContains(t, p.rejectFallbackBYORegistry(src), "existing-project container registry routing")
		} else {
			require.NoError(t, p.rejectFallbackBYORegistry(src))
		}
		src.armTemplate["parameters"] = map[string]any{"acrMode": map[string]any{"type": "string"}}
		src.parameters["acrMode"] = map[string]any{"value": mode}
		src.armTemplate["outputs"] = outMode("create", nil)
		if reject {
			require.ErrorContains(t, p.rejectFallbackBYORegistry(src), "existing-project container registry routing")
		} else {
			require.NoError(t, p.rejectFallbackBYORegistry(src))
		}
	}
	for _, src := range []*templateSource{
		{armTemplate: map[string]any{"outputs": outMode("[parameters('selectedMode')]", nil)}},
		{armTemplate: map[string]any{"outputs": outMode("none", "[parameters('includeOutput')]")}},
		{armTemplate: map[string]any{
			"parameters": map[string]any{"acrMode": map[string]any{"defaultValue": "[parameters('selectedMode')]"}},
			"outputs":    outMode("none", nil),
		}},
		{
			armTemplate: map[string]any{"parameters": map[string]any{"acrMode": map[string]any{"type": "string"}}},
			parameters:  map[string]any{"acrMode": map[string]any{"reference": map[string]any{}}},
		},
	} {
		require.ErrorContains(t, p.rejectFallbackBYORegistry(src), "existing-project container registry routing")
	}
	require.NoError(t, p.rejectFallbackBYORegistry(&templateSource{
		armTemplate: map[string]any{"outputs": outMode("create", false)},
	}))
	for _, mode := range []string{"create", "reuse-connect"} {
		retained := &FoundryProvisioningProvider{acrBinding: &synthesis.ACRBinding{Mode: mode}}
		src := &templateSource{armTemplate: map[string]any{}, parameters: map[string]any{"includeAcr": map[string]any{"value": false}}}
		require.ErrorContains(t, retained.rejectFallbackBYORegistry(src), "requires agentHosting.enabled=true")
	}
}

func TestBYOCustomTemplateGateAndNonAKSIsolation(t *testing.T) {
	const registryID = "/subscriptions/target-sub/resourceGroups/shared/providers/" +
		"Microsoft.ContainerRegistry/registries/registry"
	t.Setenv(synthesis.ACRReuseEnvVar, "true")

	for _, props := range []any{
		customBYOProperties(offlineClusterID),
		map[string]any{"agentHostingConfigurations": "[reference('runtimeSource').configs]"},
		"[shallowMerge(createArray(variables('baseProps'), variables('aksProps')))]",
		map[string]any{"copy": []any{map[string]any{
			"name": "agentHostingConfigurations", "count": 1.0,
			"input": customBYOProperties(offlineClusterID)["agentHostingConfigurations"].([]any)[0],
		}}},
	} {
		p, fake, source := customTemplateWithoutAgentHosting(t, 7, props)
		p.armTemplate["variables"] = map[string]any{
			"baseProps": map[string]any{"allowProjectManagement": true},
			"aksProps":  customBYOProperties(offlineClusterID),
		}
		p.acrRemoteBuild = true
		source.parameters["includeAcr"] = map[string]any{"value": true}
		source.parameters["existingAcrResourceId"] = map[string]any{"value": registryID}
		p.acrRequest = func(_ context.Context, method, path, _ string, _ any) error {
			t.Fatalf("remote-build ACR read must not precede BYO preview gate: %s %s", method, path)
			return nil
		}
		t.Setenv(synthesis.BYOAKSEnvVar, "false")
		p.credential = nil
		_, err := p.Deploy(t.Context(), func(string) {})
		requireBYOFeatureNotEnabled(t, err)
		assert.Nil(t, p.credential)
		assert.Empty(t, fake.requests)
	}

	p, fake, source := customTemplateWithoutAgentHosting(t, 7, customBYOProperties(offlineClusterID))
	source.parameters["existingAcrResourceId"] = map[string]any{"value": registryID}
	t.Setenv(synthesis.BYOAKSEnvVar, "true")
	p.credential = nil
	_, err := p.Deploy(t.Context(), func(string) {})
	require.ErrorContains(t, err, "requires agentHosting.enabled=true")
	assert.Empty(t, fake.requests)

	p.brownfieldEndpoint = offlineProjectEndpoint
	p.armTemplate["outputs"] = map[string]any{"AZD_FOUNDRY_ACR_MODE": map[string]any{"type": "string", "value": "create"}}
	_, err = p.prepareBYOLocal(t.Context(), source)
	require.ErrorContains(t, err, "existing-project container registry routing")

	// Both Deploy and Preview recover previous external ACR bindings before submission.
	for _, tc := range []struct {
		preview             bool
		snapshotUnavailable bool
	}{{}, {preview: true}, {snapshotUnavailable: true}, {preview: true, snapshotUnavailable: true}} {
		p, fake, source = customTemplateWithoutAgentHosting(t, 7, customBYOProperties(offlineClusterID))
		if tc.snapshotUnavailable {
			p.bicepCliInstance = &stubCompiler{snapshotErr: errors.New("bicep snapshot unavailable")}
			delete(source.armTemplate["parameters"].(map[string]any), "federatedIdentityRoleDefinitionId")
		}
		env := &resolveEnvStubEnvServer{envName: "test"}
		p.azdClient = newResolveEnvTestClient(t, env, &resolveEnvStubPromptServer{})
		p.acrRequest = func(_ context.Context, method, path, _ string, out any) error {
			require.Equal(t, http.MethodGet, method)
			switch {
			case strings.HasSuffix(path, "/deployments/"+p.deploymentName()):
				return acrTestReply(out, map[string]any{"properties": map[string]any{"provisioningState": "Succeeded"}})
			case strings.HasSuffix(path, "/deployments/foundry-resources/operations"):
				return acrTestReply(out, map[string]any{"value": []any{map[string]any{"properties": map[string]any{
					"targetResource": map[string]any{"id": offlineProjectID, "resourceType": "Microsoft.CognitiveServices/accounts/projects"},
				}}}})
			case path == offlineProjectID:
				return acrTestReply(out, map[string]any{"identity": map[string]string{"principalId": "22222222-2222-4222-8222-222222222222"}})
			case path == offlineProjectID+"/connections":
				return acrTestReply(out, map[string]any{"value": []any{map[string]any{"properties": map[string]any{
					"category": "ContainerRegistry", "metadata": map[string]string{"ResourceId": registryID},
				}}}})
			default:
				return acrTestReply(out, map[string]any{"value": []any{}})
			}
		}
		if tc.preview {
			_, err = p.Preview(t.Context(), func(string) {})
		} else {
			_, err = p.Deploy(t.Context(), func(string) {})
		}
		require.ErrorContains(t, err, "requires agentHosting.enabled=true")
		assert.Zero(t, fake.base.writes+fake.base.previews)
		assert.Empty(t, env.config)
	}

	noTypeInvalidCluster := customBYOProperties("/not-a-cluster")
	cfg0 := noTypeInvalidCluster["agentHostingConfigurations"].([]any)[0].(map[string]any)
	delete(cfg0, "hostingType")
	cfg0["clusterResourceId"] = 42
	for _, invalidCfg := range []map[string]any{customBYOProperties("/not-a-cluster"), noTypeInvalidCluster} {
		p, fake, source = customTemplateWithoutAgentHosting(t, 7, invalidCfg)
		t.Setenv(synthesis.BYOAKSEnvVar, "false")
		p.credential = nil
		err = p.prepareBYO(t.Context(), source, func(string) {})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), synthesis.BYOAKSEnvVar)
		assert.Empty(t, fake.requests)
	}

	// Unresolved clusterResourceId without hostingType still checks confirmed AgentSubnet; opaque workload scope fails closed.
	partialProps := customBYOProperties("[reference('runtimeSource').clusterResourceId]")
	delete(partialProps["agentHostingConfigurations"].([]any)[0].(map[string]any), "hostingType")
	partialProps["networkInjections"] = []any{map[string]any{
		"scenario": "agent", "subnetArmId": offlineVNetID + "/subnets/pe", "useMicrosoftManagedNetwork": false,
	}}
	p, fake, source = customTemplateWithoutAgentHosting(t, 7, partialProps)
	p.armTemplate["outputs"] = map[string]any{}
	for _, k := range []string{
		"hostingPrincipalId", "workloadPrincipalId",
		"federatedIdentityRoleDefinitionId", "byoAksExistingRoleAssignmentKeys",
	} {
		delete(p.armTemplate["parameters"].(map[string]any), k)
	}
	source.parameters["vnetId"] = map[string]any{"value": offlineVNetID}
	source.parameters["agentSubnetName"] = map[string]any{"value": "pe"}
	source.parameters["createAgentSubnet"] = map[string]any{"value": false}
	t.Setenv(synthesis.BYOAKSEnvVar, "true")
	_, err = p.Deploy(t.Context(), func(string) {})
	require.ErrorContains(t, err, "Agent subnet is not delegated to Microsoft.App/environments")
	assert.Contains(t, fake.requests, "GET "+offlineVNetID+"/subnets/pe")
	assert.Zero(t, fake.base.writes)

	opaqueWorkloadProps := customBYOProperties(offlineClusterID)
	opaqueWorkloadProps["agentHostingConfigurations"].([]any)[0].(map[string]any)["workloadIdentityResourceId"] =
		"[reference(subscriptionResourceId('Microsoft.Resources/deployments', 'identity-out'), '2025-04-01').outputs.id.value]"
	p, fake, _ = customTemplateWithoutAgentHosting(t, 7, opaqueWorkloadProps)
	delete(p.armTemplate["parameters"].(map[string]any), "workloadPrincipalId")
	_, err = p.Deploy(t.Context(), func(string) {})
	require.ErrorContains(t, err, "federatedIdentityRoleDefinitionId deployment binding requires a resolved workload identity scope")
	assert.Zero(t, fake.base.writes)

	// Conditional and multi-candidate resolution across Deploy and Preview.
	snapAcct := func(name string, cond, props any) map[string]any {
		res := map[string]any{
			"id":         suppliedGroupID + "/providers/Microsoft.CognitiveServices/accounts/" + name,
			"type":       "Microsoft.CognitiveServices/accounts",
			"name":       name,
			"properties": props,
		}
		if cond != nil {
			res["condition"] = cond
		}
		return res
	}
	for _, tc := range []struct {
		name          string
		predicted     []map[string]any
		offlineReject bool
		wantErr       string
		wantGet       bool
	}{
		{
			name: "offline multiple confirmed candidates rejected before auth", offlineReject: true,
			wantErr: "multiple active agentHostingConfigurations",
			predicted: []map[string]any{
				snapAcct("west-cog", nil, customBYOProperties(offlineClusterID)),
				snapAcct("other-cog", nil, customBYOProperties(offlineClusterID+"-2")),
			},
		},
		{
			name: "single active candidate in snapshot selects cluster", wantGet: true,
			predicted: []map[string]any{
				snapAcct("west-cog", nil, customBYOProperties(offlineClusterID)),
			},
		},
		{
			name: "unresolved runtime condition rejected before auth", offlineReject: true,
			wantErr: "cannot verify a unique active agentHostingConfigurations target",
			predicted: []map[string]any{
				snapAcct("west-cog", nil, customBYOProperties(offlineClusterID)),
				snapAcct("other-cog", "[equals(resourceGroup().location, 'westus')]", customBYOProperties(offlineClusterID+"-2")),
			},
		},
		{
			name: "all conditional candidates pruned in snapshot skips BYO",
			predicted: []map[string]any{
				snapAcct("cog-standard", nil, map[string]any{"allowProjectManagement": true}),
			},
		},
	} {
		for _, preview := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/preview=%t", tc.name, preview), func(t *testing.T) {
				p, fake, _ := customTemplateWithoutAgentHosting(t, 7, customBYOProperties(offlineClusterID))
				p.bicepCliInstance.(*stubCompiler).snapshotResult = snapshotJSONForResources(
					t, tc.predicted, map[string]any{"AZURE_AI_ACCOUNT_NAME": "west-cog"},
				)
				if len(tc.predicted) > 0 && tc.name != "all conditional candidates pruned in snapshot skips BYO" && !preview {
					t.Setenv(synthesis.BYOAKSEnvVar, "false")
					savedCred := p.credential
					p.credential = nil
					_, err := p.Deploy(t.Context(), func(string) {})
					requireBYOFeatureNotEnabled(t, err)
					assert.Empty(t, fake.requests)
					p.credential = savedCred
				}
				if tc.name == "all conditional candidates pruned in snapshot skips BYO" {
					t.Setenv(synthesis.BYOAKSEnvVar, "false")
				} else {
					t.Setenv(synthesis.BYOAKSEnvVar, "true")
				}
				if tc.offlineReject {
					p.credential = nil
				}
				var err error
				if preview {
					_, err = p.Preview(t.Context(), func(string) {})
				} else {
					_, err = p.Deploy(t.Context(), func(string) {})
				}
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
					if tc.offlineReject {
						assert.Nil(t, p.credential)
						assert.Empty(t, fake.requests)
					}
					assert.Zero(t, fake.base.writes+fake.base.previews)
					return
				}
				require.NoError(t, err)
				if preview {
					assert.Equal(t, 1, fake.base.previews)
					assert.Zero(t, fake.base.writes)
				} else {
					assert.Equal(t, 1, fake.base.writes)
					assert.Zero(t, fake.base.previews)
				}
				if tc.wantGet {
					assert.Contains(t, fake.requests, "GET "+offlineClusterID)
					assert.NotContains(t, fake.requests, "GET "+offlineClusterID+"-2")
				} else {
					assert.NotContains(t, fake.requests, "GET "+offlineClusterID)
				}
			})
		}
	}

	p, fake, source = customTemplateWithoutAgentHosting(t, 0, customBYOProperties(offlineClusterID))
	t.Setenv(synthesis.BYOAKSEnvVar, "false")
	p.credential = nil
	p.bicepCliInstance.(*stubCompiler).snapshotResult = snapshotJSONForResources(t, []map[string]any{
		snapAcct("aks-cog", false, customBYOProperties(offlineClusterID)),
		snapAcct("cog", nil, map[string]any{"allowProjectManagement": true}),
		snapAcct("cog-empty", nil, map[string]any{"agentHostingConfigurations": []any{}}),
		snapAcct("cog-zero-copy", nil, map[string]any{"copy": []any{map[string]any{
			"name": "agentHostingConfigurations", "count": 0.0,
		}}}),
	}, nil)
	require.NoError(t, p.prepareBYO(t.Context(), source, func(string) {}))
	assert.Nil(t, p.credential)
	assert.Empty(t, fake.requests)
}

func multiAccountBYOTemplate(
	accountBProperties, extraResources map[string]any, selectedAccount string,
) map[string]any {
	strParam := map[string]any{"type": "string", "defaultValue": ""}
	outStr := func(v string) map[string]any { return map[string]any{"type": "string", "value": v} }
	innerResources := map[string]any{
		"accountA": map[string]any{
			"type": "Microsoft.CognitiveServices/accounts", "apiVersion": "2026-07-15-preview", "name": "account-a",
			"properties": map[string]any{
				"agentHostingConfigurations": []any{map[string]any{
					"hostingType": "ManagedCluster", "clusterResourceId": offlineClusterID,
					"storageAccountResourceId": suppliedStorageID, "hostingManagementIdentityResourceId": suppliedHostingID,
					"workloadIdentityResourceId": suppliedWorkloadID,
				}},
				"networkInjections": []any{map[string]any{
					"scenario": "agent", "subnetArmId": offlineVNetID + "/subnets/nodes",
					"useMicrosoftManagedNetwork": false,
				}},
			},
		},
		"accountB": map[string]any{
			"type": "Microsoft.CognitiveServices/accounts", "apiVersion": "2026-07-15-preview", "name": "account-b",
			"properties": accountBProperties,
		},
	}
	maps.Copy(innerResources, extraResources)
	return map[string]any{
		"$schema":         "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
		"languageVersion": "2.0", "contentVersion": "1.0.0.0",
		"parameters": map[string]any{
			"agentHosting": map[string]any{"type": "object", "defaultValue": map[string]any{
				"enabled": true, "clusterResourceId": offlineClusterID,
			}},
			"includeAcr":         map[string]any{"type": "bool", "defaultValue": false},
			"acrPullPrincipalId": strParam, "kubeletObjectId": strParam,
			"federatedIdentityRoleDefinitionId": strParam, "hostingPrincipalId": strParam,
			"workloadPrincipalId":              strParam,
			"byoAksExistingRoleAssignmentKeys": map[string]any{"type": "array", "defaultValue": []any{}},
			"monitoringMode":                   map[string]any{"type": "string", "defaultValue": "none"},
		},
		"resources": map[string]any{"foundryResources": map[string]any{
			"type": "Microsoft.Resources/deployments", "apiVersion": "2025-04-01",
			"name": "foundry-resources", "resourceGroup": "target-rg",
			"properties": map[string]any{
				"expressionEvaluationOptions": map[string]any{"scope": "inner"},
				"template": map[string]any{
					"$schema":         "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
					"languageVersion": "2.0", "resources": innerResources,
				},
			},
		}},
		"outputs": map[string]any{
			"AZURE_AI_ACCOUNT_NAME": outStr(selectedAccount), "AZURE_AI_PROJECT_ID": outStr(offlineProjectID),
			"FOUNDRY_PROJECT_ENDPOINT": outStr(offlineProjectEndpoint), "AZURE_CONTAINER_REGISTRY_RESOURCE_ID": outStr(""),
		},
	}
}

func multiAccountBYOSnapshot(
	t *testing.T, accountBProperties any, accountBCond any, extraPredicted []map[string]any, selectedAccount string,
) []byte {
	t.Helper()
	predicted := []map[string]any{
		{
			"id":   suppliedGroupID + "/providers/Microsoft.CognitiveServices/accounts/account-a",
			"type": "Microsoft.CognitiveServices/accounts",
			"name": "account-a",
			"properties": map[string]any{
				"agentHostingConfigurations": []any{map[string]any{
					"hostingType":                         "ManagedCluster",
					"clusterResourceId":                   offlineClusterID,
					"storageAccountResourceId":            suppliedStorageID,
					"hostingManagementIdentityResourceId": suppliedHostingID,
					"workloadIdentityResourceId":          suppliedWorkloadID,
				}},
				"networkInjections": []any{map[string]any{
					"scenario": "agent", "subnetArmId": offlineVNetID + "/subnets/nodes",
					"useMicrosoftManagedNetwork": false,
				}},
			},
		},
	}
	accB := map[string]any{
		"id":         suppliedGroupID + "/providers/Microsoft.CognitiveServices/accounts/account-b",
		"type":       "Microsoft.CognitiveServices/accounts",
		"name":       "account-b",
		"properties": accountBProperties,
	}
	if accountBCond != nil {
		accB["condition"] = accountBCond
	}
	predicted = append(predicted, accB)
	predicted = append(predicted, extraPredicted...)
	outputs := map[string]any{
		"AZURE_AI_PROJECT_ID":                  offlineProjectID,
		"FOUNDRY_PROJECT_ENDPOINT":             offlineProjectEndpoint,
		"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "",
	}
	if selectedAccount != "" {
		outputs["AZURE_AI_ACCOUNT_NAME"] = selectedAccount
	}
	return snapshotJSONForResources(t, predicted, outputs)
}

func TestBYOPreflightSelectedAccountUnresolvedHosting(t *testing.T) {
	const (
		clusterB         = offlineClusterGroupID + "/providers/Microsoft.ContainerService/managedClusters/aks-b"
		kubeletB         = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		unresolvedConfig = "[reference(resourceId('Microsoft.CognitiveServices/accounts', 'runtime-source'), " +
			"'2026-07-15-preview').agentHostingConfigurations]"
		runtimeSelector = "[reference(subscriptionResourceId('Microsoft.Resources/deployments', 'selector'), " +
			"'2025-04-01').outputs.accountName.value]"
		explicitRoleID = "/subscriptions/sub-b/providers/Microsoft.Authorization/roleDefinitions/" +
			"7e559ce2-48d7-4b27-9128-fa1b247f1308"
	)
	val := func(v any) map[string]any { return map[string]any{"value": v} }
	runOp := func(t *testing.T, p *FoundryProvisioningProvider, preview bool) error {
		t.Helper()
		if preview {
			_, err := p.Preview(t.Context(), func(string) {})
			return err
		}
		_, err := p.Deploy(t.Context(), func(string) {})
		return err
	}
	assertOpOK := func(t *testing.T, p *FoundryProvisioningProvider, writes, previews *int, preview bool) {
		t.Helper()
		require.NoError(t, runOp(t, p, preview))
		if preview {
			assert.Equal(t, 1, *previews)
			assert.Zero(t, *writes)
		} else {
			assert.Equal(t, 1, *writes)
			assert.Zero(t, *previews)
		}
	}

	for _, preview := range []bool{false, true} {
		t.Run(fmt.Sprintf("blocksRequiredBindingsBeforeWrites/preview=%t", preview), func(t *testing.T) {
			acrParams := map[string]any{"includeAcr": val(true), "monitoringMode": val("none")}
			for _, tc := range []struct {
				name, wantErr, wantTarget, selected string
				bProperties, params                 map[string]any
				mask                                int
			}{
				{
					name: "acrAutoKubelet", mask: 7, selected: "account-b",
					bProperties: map[string]any{"agentHostingConfigurations": unresolvedConfig},
					wantErr:     "kubelet principal object ID from preflight",
					wantTarget:  "account account-b",
					params:      acrParams,
				},
				{
					name: "acrExplicitKubelet", mask: 7, selected: "account-b",
					bProperties: map[string]any{"agentHostingConfigurations": unresolvedConfig},
					wantErr:     "kubelet principal object ID from preflight",
					wantTarget:  "account account-b",
					params: map[string]any{
						"includeAcr": val(true), "kubeletObjectId": val(kubeletB), "monitoringMode": val("none"),
					},
				},
				{
					name: "unresolvedSelectorWithNonBYOBystander", mask: 7, selected: runtimeSelector,
					bProperties: map[string]any{"allowProjectManagement": true},
					wantErr:     "kubelet principal object ID from preflight",
					wantTarget:  "AZURE_AI_ACCOUNT_NAME",
					params:      acrParams,
				},
				{
					name: "unprovenFederationRoleBinding", mask: 0, selected: "account-b",
					bProperties: map[string]any{"agentHostingConfigurations": unresolvedConfig},
					wantErr: "federatedIdentityRoleDefinitionId deployment binding " +
						"requires a resolved workload identity scope",
					wantTarget: "account account-b",
					params:     map[string]any{"includeAcr": val(false), "monitoringMode": val("none")},
				},
				{
					name: "unresolvedWorkloadExpressionInMultiAccountBlocksRoleBinding", mask: 0, selected: "account-b",
					bProperties: map[string]any{"agentHostingConfigurations": []any{map[string]any{
						"hostingType": "ManagedCluster", "clusterResourceId": offlineClusterID,
						"storageAccountResourceId":            suppliedStorageID,
						"hostingManagementIdentityResourceId": suppliedHostingID,
						"workloadIdentityResourceId": "[resourceId('sub-b', 'rg-b', " +
							"'Microsoft.ManagedIdentity/userAssignedIdentities', " +
							"reference('runtime-id', '2025-04-01').outputs.name.value)]",
					}}},
					wantErr: "federatedIdentityRoleDefinitionId deployment binding " +
						"requires a resolved workload identity scope",
					wantTarget: "account account-b/properties.agentHostingConfigurations.workloadIdentityResourceId",
					params:     map[string]any{"includeAcr": val(false), "monitoringMode": val("none")},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Setenv(synthesis.ACRReuseEnvVar, "true")
					p, fake, compiler := suppliedProvider(t, tc.mask)
					env := &resolveEnvStubEnvServer{envName: "test"}
					p.azdClient = newResolveEnvTestClient(t, env, &resolveEnvStubPromptServer{})
					template := multiAccountBYOTemplate(tc.bProperties, nil, tc.selected)
					compiler.snapshotResult = multiAccountBYOSnapshot(t, tc.bProperties, nil, []map[string]any{{
						"id":   "[extensionResourceId('" + offlineClusterID + "', 'Microsoft.Authorization/roleAssignments', 'g1')]",
						"type": "Microsoft.Authorization/roleAssignments",
						"name": "g1",
					}}, tc.selected)
					params := maps.Clone(tc.params)
					original := maps.Clone(params)
					p.armTemplate = template
					p.onDiskSource = &templateSource{mode: templateModeBicep, armTemplate: template, parameters: params}
					p.acrRequest = func(_ context.Context, method, path string, _ string, _ any) error {
						t.Errorf("unexpected registry request: %s %s", method, path)
						return fmt.Errorf("unexpected registry request")
					}

					err := runOp(t, p, preview)
					require.ErrorContains(t, err, tc.wantErr)
					require.ErrorContains(t, err, tc.wantTarget)
					assert.NotContains(t, err.Error(), offlineKubeletObjectID)
					forbidden := []string{
						suppliedStorageID, suppliedHostingID, suppliedWorkloadID,
						offlineVNetID + "/subnets/nodes",
						"/subscriptions/target-sub/providers/Microsoft.Authorization/roleDefinitions",
					}
					if tc.name != "unresolvedWorkloadExpressionInMultiAccountBlocksRoleBinding" {
						forbidden = append(forbidden, offlineClusterID)
					}
					for _, f := range forbidden {
						assert.NotContains(t, fake.requests, "GET "+f)
					}
					assert.Equal(t, original, p.onDiskSource.parameters)
					assert.Zero(t, fake.base.writes)
					assert.Zero(t, fake.base.previews)
					assert.Empty(t, env.set)
					assert.Empty(t, env.config)
				})
			}
		})

		t.Run(fmt.Sprintf("preservesSubnetChecksWithoutUnprovenBindings/preview=%t", preview), func(t *testing.T) {
			for _, supplyExplicitRole := range []bool{false, true} {
				t.Run(fmt.Sprintf("explicitRole=%t", supplyExplicitRole), func(t *testing.T) {
					p, fake, compiler := suppliedProvider(t, 0)
					bProps := map[string]any{
						"agentHostingConfigurations": unresolvedConfig,
						"networkInjections": []any{map[string]any{
							"scenario": "agent", "subnetArmId": offlineVNetID + "/subnets/agents",
							"useMicrosoftManagedNetwork": false,
						}},
					}
					template := multiAccountBYOTemplate(bProps, nil, "account-b")
					definitions := template["parameters"].(map[string]any)
					definitions["vnetId"] = map[string]any{"type": "string", "defaultValue": ""}
					definitions["agentSubnetName"] = map[string]any{"type": "string", "defaultValue": "agents"}
					definitions["createAgentSubnet"] = map[string]any{"type": "bool", "defaultValue": false}
					compiler.snapshotResult = multiAccountBYOSnapshot(t, bProps, nil, nil, "account-b")

					crossSubWorkload := strings.Replace(suppliedWorkloadID, "/target-sub/", "/identity-sub/", 1)
					params := map[string]any{
						"agentHosting": val(map[string]any{
							"enabled": true, "clusterResourceId": offlineClusterID,
							"workloadIdentityResourceId": crossSubWorkload,
						}),
						"workloadPrincipalId": val(suppliedWorkloadPrincipal),
						"vnetId":              val(offlineVNetID),
						"agentSubnetName":     val("agents"),
						"createAgentSubnet":   val(false),
						"includeAcr":          val(false),
						"monitoringMode":      val("none"),
					}
					if supplyExplicitRole {
						params["federatedIdentityRoleDefinitionId"] = val(explicitRoleID)
					} else {
						delete(definitions, "federatedIdentityRoleDefinitionId")
					}
					p.armTemplate = template
					p.onDiskSource = &templateSource{mode: templateModeBicep, armTemplate: template, parameters: params}

					assertOpOK(t, p, &fake.base.writes, &fake.base.previews, preview)
					assert.Contains(t, fake.requests, "GET "+offlineVNetID+"/subnets/agents")
					assert.Contains(t, fake.requests, "GET "+offlineVNetID)
					assert.NotContains(t, fake.requests, "GET "+offlineClusterID)
					assert.NotContains(t, fake.requests, "GET "+offlineVNetID+"/subnets/nodes")
					for _, sub := range []string{"target-sub", "identity-sub"} {
						assert.NotContains(t, fake.reads,
							"/subscriptions/"+sub+"/providers/Microsoft.Authorization/roleDefinitions")
					}
					if supplyExplicitRole {
						assert.Equal(t, val(explicitRoleID), fake.base.parameters["federatedIdentityRoleDefinitionId"])
					} else {
						assert.NotContains(t, fake.base.parameters, "federatedIdentityRoleDefinitionId")
					}
				})
			}
		})

		t.Run(fmt.Sprintf("conditionalAccountDoesNotElevateSuppliedIdentityGate/preview=%t", preview), func(t *testing.T) {
			p, fake, compiler := suppliedProvider(t, 0)
			bProps := map[string]any{"agentHostingConfigurations": []any{map[string]any{
				"hostingType": "ManagedCluster", "clusterResourceId": clusterB,
				"storageAccountResourceId":            suppliedStorageID,
				"hostingManagementIdentityResourceId": suppliedHostingID,
				"workloadIdentityResourceId":          suppliedWorkloadID,
			}}}
			cond := "[equals(resourceGroup().location, 'westus')]"
			template := multiAccountBYOTemplate(bProps, nil, "account-b")
			compiler.snapshotResult = multiAccountBYOSnapshot(t, bProps, cond, nil, "account-b")
			p.armTemplate = template
			p.onDiskSource = &templateSource{
				mode: templateModeBicep, armTemplate: template,
				parameters: map[string]any{
					"federatedIdentityRoleDefinitionId": val(explicitRoleID),
					"includeAcr":                        val(false),
					"monitoringMode":                    val("none"),
				},
			}
			assertOpOK(t, p, &fake.base.writes, &fake.base.previews, preview)
			for _, forbidden := range []string{clusterB, suppliedStorageID, suppliedHostingID, suppliedWorkloadID} {
				assert.NotContains(t, fake.requests, "GET "+forbidden)
			}
			assert.NotContains(t, fake.base.parameters, "hostingPrincipalId")
			assert.NotContains(t, fake.base.parameters, "workloadPrincipalId")
		})

		t.Run(fmt.Sprintf("resolvedSelectedAccountUsesTargetClusterAndRoleScope/preview=%t", preview), func(t *testing.T) {
			p, fake, compiler := suppliedProvider(t, 0)
			fake.base.clusterID, fake.base.kubeletID = clusterB, kubeletB
			fake.base.nodeSubnetID = offlineVNetID + "/subnets/pe"
			const (
				storageB  = suppliedGroupID + "/providers/Microsoft.Storage/storageAccounts/storeb"
				hostingB  = suppliedGroupID + "/providers/Microsoft.ManagedIdentity/userAssignedIdentities/host-b"
				workloadB = "/subscriptions/sub-b/resourceGroups/rg-b/providers/" +
					"Microsoft.ManagedIdentity/userAssignedIdentities/work-b"
			)
			bProps := map[string]any{
				"agentHostingConfigurations": []any{map[string]any{
					"hostingType": "ManagedCluster", "clusterResourceId": clusterB,
					"storageAccountResourceId": storageB, "hostingManagementIdentityResourceId": hostingB,
					"workloadIdentityResourceId": workloadB,
				}},
				"networkInjections": []any{map[string]any{
					"scenario": "agent", "subnetArmId": offlineVNetID + "/subnets/agents",
					"useMicrosoftManagedNetwork": false,
				}},
			}
			template := multiAccountBYOTemplate(bProps, nil, "account-b")
			definitions := template["parameters"].(map[string]any)
			definitions["vnetId"] = map[string]any{"type": "string", "defaultValue": ""}
			definitions["agentSubnetName"] = map[string]any{"type": "string", "defaultValue": "agents"}
			definitions["createAgentSubnet"] = map[string]any{"type": "bool", "defaultValue": false}
			compiler.snapshotResult = multiAccountBYOSnapshot(t, bProps, nil, []map[string]any{
				{"id": storageB, "type": "Microsoft.Storage/storageAccounts", "name": "storeb"},
				{"id": hostingB, "type": "Microsoft.ManagedIdentity/userAssignedIdentities", "name": "host-b"},
				{"id": workloadB, "type": "Microsoft.ManagedIdentity/userAssignedIdentities", "name": "work-b"},
			}, "account-b")
			p.armTemplate = template
			p.onDiskSource = &templateSource{
				mode: templateModeBicep, armTemplate: template,
				parameters: map[string]any{
					"includeAcr":        val(true),
					"monitoringMode":    val("none"),
					"vnetId":            val(offlineVNetID),
					"agentSubnetName":   val("agents"),
					"createAgentSubnet": val(false),
				},
			}

			assertOpOK(t, p, &fake.base.writes, &fake.base.previews, preview)
			assert.Contains(t, fake.requests, "GET "+clusterB)
			assert.Contains(t, fake.requests, "GET "+offlineVNetID+"/subnets/agents")
			assert.NotContains(t, fake.requests, "GET "+offlineClusterID)
			assert.NotContains(t, fake.requests, "GET "+offlineVNetID+"/subnets/nodes")
			assert.Equal(t, val(kubeletB), fake.base.parameters["kubeletObjectId"])
			assert.Equal(t, val("/subscriptions/sub-b/providers/Microsoft.Authorization/"+
				"roleDefinitions/aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"),
				fake.base.parameters["federatedIdentityRoleDefinitionId"])
		})
	}
}

func TestBYORejectsSynthesizedHostingWhenOnDiskTemplateLacksAgentHosting(t *testing.T) {
	for _, preview := range []bool{false, true} {
		t.Run(fmt.Sprintf("preview=%t", preview), func(t *testing.T) {
			p, fake := offlineBYOProvider(t)
			t.Setenv(synthesis.BYOAKSEnvVar, "false")
			env := &resolveEnvStubEnvServer{envName: "test"}
			p.azdClient = newResolveEnvTestClient(t, env, &resolveEnvStubPromptServer{})
			p.credential = nil
			p.acrPromptedEnv = map[string]string{envKeySubscriptionID: p.subID, envKeyLocation: p.location}

			infraDir := filepath.Join(p.projectPath, onDiskInfraDir)
			require.NoError(t, os.MkdirAll(infraDir, 0o750))
			file := onDiskBicepFile
			if preview {
				file = onDiskBicepParamFile
			}
			expectedPath := filepath.Join(infraDir, file)
			require.NoError(t, os.WriteFile(expectedPath, []byte("// non-AKS\n"), 0o600))
			p.bicepCliInstance = &stubCompiler{
				buildResult: bicep.BuildResult{Compiled: minimalARMTemplate()},
				buildParamResult: bicep.BuildResult{
					Compiled: fmt.Sprintf(
						`{"templateJson":%q,"parametersJson":"{\"parameters\":{}}"}`, minimalARMTemplate(),
					),
				},
			}

			var err error
			if preview {
				_, err = p.Preview(t.Context(), func(string) {})
			} else {
				_, err = p.Deploy(t.Context(), func(string) {})
			}
			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected *azdext.LocalError, got %T: %v", err, err)
			assert.Equal(t, azdext.LocalErrorCategoryValidation, localErr.Category)
			assert.Equal(t, exterrors.CodeInvalidServiceConfig, localErr.Code)
			assert.Contains(t, localErr.Message, expectedPath)
			assert.Contains(t, localErr.Suggestion, "regenerate or update")
			assert.Nil(t, p.credential)
			assert.Empty(t, fake.requests)
			assert.Empty(t, env.set)
		})
	}
}

func customBYOIdentityPlanTemplate(
	hostingID, workloadID, storageID, hostingPrincipal, workloadPrincipal string,
) map[string]any {
	return map[string]any{
		"$schema":         "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
		"languageVersion": "2.0",
		"contentVersion":  "1.0.0.0",
		"parameters": map[string]any{
			"agentHosting": map[string]any{
				"type": "object",
				"defaultValue": map[string]any{
					"enabled": false, "clusterResourceId": "", "storageAccountResourceId": "",
					"hostingManagementIdentityResourceId": "", "workloadIdentityResourceId": "",
				},
			},
			"includeAcr":                        map[string]any{"type": "bool", "defaultValue": false},
			"kubeletObjectId":                   map[string]any{"type": "string", "defaultValue": ""},
			"federatedIdentityRoleDefinitionId": map[string]any{"type": "string", "defaultValue": ""},
			"byoAksExistingRoleAssignmentKeys":  map[string]any{"type": "array", "defaultValue": []any{}},
			"hostingPrincipalId":                map[string]any{"type": "string", "defaultValue": ""},
			"workloadPrincipalId":               map[string]any{"type": "string", "defaultValue": ""},
			"monitoringMode":                    map[string]any{"type": "string", "defaultValue": "none"},
		},
		"resources": map[string]any{
			"customDeployment": map[string]any{
				"type": "Microsoft.Resources/deployments", "apiVersion": "2025-04-01",
				"name": "custom-deployment", "resourceGroup": "target-rg",
				"properties": map[string]any{
					"expressionEvaluationOptions": map[string]any{"scope": "inner"},
					"parameters": map[string]any{
						"forwardedHostingPrincipal":  map[string]any{"value": "[parameters('hostingPrincipalId')]"},
						"forwardedWorkloadPrincipal": map[string]any{"value": "[parameters('workloadPrincipalId')]"},
					},
					"template": map[string]any{
						"$schema":         "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
						"languageVersion": "2.0",
						"parameters": map[string]any{
							"forwardedHostingPrincipal":  map[string]any{"type": "string", "defaultValue": ""},
							"forwardedWorkloadPrincipal": map[string]any{"type": "string", "defaultValue": ""},
						},
						"resources": map[string]any{
							"customHosting": map[string]any{
								"type": "Microsoft.ManagedIdentity/userAssignedIdentities", "apiVersion": "2023-01-31",
								"name": hostingID[strings.LastIndex(hostingID, "/")+1:], "location": "westus",
							},
							"customWorkload": map[string]any{
								"type": "Microsoft.ManagedIdentity/userAssignedIdentities", "apiVersion": "2023-01-31",
								"name": workloadID[strings.LastIndex(workloadID, "/")+1:], "location": "westus",
							},
							"customStorage": map[string]any{
								"type": "Microsoft.Storage/storageAccounts", "apiVersion": "2023-05-01",
								"name": storageID[strings.LastIndex(storageID, "/")+1:], "location": "westus",
							},
							"customAccount": map[string]any{
								"type": "Microsoft.CognitiveServices/accounts", "apiVersion": "2025-04-01-preview",
								"name": "custom-account",
								"properties": map[string]any{
									"agentHostingConfigurations": []any{map[string]any{
										"hostingType":                         "ManagedCluster",
										"clusterResourceId":                   offlineClusterID,
										"storageAccountResourceId":            storageID,
										"hostingManagementIdentityResourceId": hostingID,
										"workloadIdentityResourceId":          workloadID,
									}},
								},
							},
							"hostingGrant": map[string]any{
								"type": "Microsoft.Authorization/roleAssignments", "apiVersion": "2022-04-01",
								"name":       "[guid(resourceGroup().id, 'hosting-grant')]",
								"properties": map[string]any{"principalId": hostingPrincipal},
							},
							"workloadGrant": map[string]any{
								"type": "Microsoft.Authorization/roleAssignments", "apiVersion": "2022-04-01",
								"name":       "[guid(resourceGroup().id, 'workload-grant')]",
								"properties": map[string]any{"principalId": workloadPrincipal},
							},
						},
					},
				},
			},
		},
		"outputs": map[string]any{
			"AZURE_AI_PROJECT_ID":                  map[string]any{"type": "string", "value": offlineProjectID},
			"AZURE_AI_PROJECT_ENDPOINT":            map[string]any{"type": "string", "value": offlineProjectEndpoint},
			"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": map[string]any{"type": "string", "value": ""},
		},
	}
}

func TestBYOAutomaticPrincipalBindingsFollowCompiledPlan(t *testing.T) {
	const createdHostingID = suppliedGroupID + "/providers/Microsoft.ManagedIdentity/userAssignedIdentities/created-hosting"
	const createdWorkloadID = suppliedGroupID + "/providers/Microsoft.ManagedIdentity/userAssignedIdentities/created-workload"
	const externalUnselectedHostingID = suppliedGroupID +
		"/providers/Microsoft.ManagedIdentity/userAssignedIdentities/unselected-hosting"
	const storageID = suppliedGroupID + "/providers/Microsoft.Storage/storageAccounts/storage"

	tests := []struct {
		name              string
		selectorMask      int
		hostingID         string
		workloadID        string
		predictIdentities bool
		identityExists    bool
		fallbackHosting   bool
		expectInject      bool
		wantErr           string
	}{
		{
			name:           "suppliedIdentitiesInjectPrincipals",
			selectorMask:   6,
			hostingID:      suppliedHostingID,
			workloadID:     suppliedWorkloadID,
			identityExists: true,
			expectInject:   true,
		},
		{
			name:              "nonemptySelectorOverriddenByPredictedNewIdentity",
			selectorMask:      6,
			hostingID:         createdHostingID,
			workloadID:        createdWorkloadID,
			predictIdentities: true,
		},
		{
			name:           "missingSuppliedIdentityBlocksPreflight",
			selectorMask:   2,
			hostingID:      suppliedHostingID,
			workloadID:     createdWorkloadID,
			identityExists: false,
			wantErr:        "Hosting managed identity does not meet requirements.",
		},
		{
			name:           "hardcodedExternalIdentityWithoutAgentHostingSelectorSkipsAutoInject",
			selectorMask:   0,
			hostingID:      externalUnselectedHostingID,
			workloadID:     createdWorkloadID,
			identityExists: true,
		},
		{
			name:            "fallbackHostingSkipsAutoInject",
			hostingID:       suppliedHostingID,
			workloadID:      suppliedWorkloadID,
			identityExists:  true,
			fallbackHosting: true,
		},
	}

	for _, tt := range tests {
		for _, preview := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/preview=%t", tt.name, preview), func(t *testing.T) {
				p, fake, compiler := suppliedProvider(t, tt.selectorMask)
				if !tt.identityExists {
					fake.overrides[strings.ToLower(tt.hostingID)] = suppliedReply{
						status: 404,
						body:   map[string]any{"error": map[string]string{"code": "ResourceNotFound"}},
					}
				}
				template := customBYOIdentityPlanTemplate(
					tt.hostingID, tt.workloadID, storageID,
					"[parameters('forwardedHostingPrincipal')]",
					"[parameters('forwardedWorkloadPrincipal')]",
				)
				if tt.fallbackHosting {
					p.synthResult.Hosting = nil
					delete(template["parameters"].(map[string]any), "agentHosting")
				}
				predicted := []map[string]any{
					{"id": storageID, "type": "Microsoft.Storage/storageAccounts", "name": "storage"},
					{
						"id":   suppliedGroupID + "/providers/Microsoft.CognitiveServices/accounts/custom-account",
						"type": "Microsoft.CognitiveServices/accounts",
						"name": "custom-account",
						"properties": map[string]any{
							"agentHostingConfigurations": []any{map[string]any{
								"hostingType":                         "ManagedCluster",
								"clusterResourceId":                   offlineClusterID,
								"storageAccountResourceId":            storageID,
								"hostingManagementIdentityResourceId": tt.hostingID,
								"workloadIdentityResourceId":          tt.workloadID,
							}},
						},
					},
				}
				if tt.predictIdentities || tt.workloadID == createdWorkloadID {
					if tt.predictIdentities {
						predicted = append(predicted, map[string]any{
							"id": tt.hostingID, "type": "Microsoft.ManagedIdentity/userAssignedIdentities",
							"name": "created-hosting",
						})
					}
					predicted = append(predicted, map[string]any{
						"id": tt.workloadID, "type": "Microsoft.ManagedIdentity/userAssignedIdentities",
						"name": "created-workload",
					})
				}
				compiler.snapshotResult = snapshotJSONForResources(t, predicted, nil)
				p.armTemplate = template
				p.onDiskSource = &templateSource{
					mode:        templateModeBicep,
					armTemplate: template,
					parameters:  map[string]any{"monitoringMode": map[string]any{"value": "none"}},
				}

				var err error
				if preview {
					_, err = p.Preview(t.Context(), func(string) {})
				} else {
					_, err = p.Deploy(t.Context(), func(string) {})
				}
				assert.Empty(t, compiler.buildParamCalls)
				assert.Len(t, compiler.snapshotCalls, 1)
				if tt.wantErr != "" {
					require.ErrorContains(t, err, tt.wantErr)
					require.ErrorContains(t, err, "Managed identity does not exist")
					assert.Contains(t, fake.requests, "GET "+tt.hostingID)
					assert.NotContains(t, fake.requests, "GET "+tt.workloadID)
					assert.Zero(t, fake.base.writes)
					assert.Zero(t, fake.base.previews)
					return
				}
				require.NoError(t, err)
				if preview {
					assert.Equal(t, 1, fake.base.previews)
					assert.Zero(t, fake.base.writes)
				} else {
					assert.Equal(t, 1, fake.base.writes)
					assert.Zero(t, fake.base.previews)
				}
				if tt.expectInject {
					assert.Contains(t, fake.requests, "GET "+tt.hostingID)
					assert.Contains(t, fake.requests, "GET "+tt.workloadID)
					assert.Equal(t, map[string]any{"value": suppliedHostingPrincipal},
						fake.base.parameters["hostingPrincipalId"])
					assert.Equal(t, map[string]any{"value": suppliedWorkloadPrincipal},
						fake.base.parameters["workloadPrincipalId"])
				} else {
					assert.NotContains(t, fake.requests, "GET "+tt.hostingID)
					assert.NotContains(t, fake.requests, "GET "+tt.workloadID)
					assert.NotContains(t, fake.base.parameters, "hostingPrincipalId")
					assert.NotContains(t, fake.base.parameters, "workloadPrincipalId")
				}
			})
		}
	}
}
