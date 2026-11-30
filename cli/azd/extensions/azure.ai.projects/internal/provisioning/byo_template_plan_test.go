// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package provisioning

import (
	"fmt"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBYOPlanNestedDeploymentName(t *testing.T) {
	scope := planScope{subscriptionID: "sub", subscriptionARMID: "/subscriptions/sub",
		group: "rg", groupARMID: "/subscriptions/sub/resourceGroups/rg", groupExists: true}
	for _, name := range []string{"inner", "[parameters('runtimeName')]"} {
		t.Run(name, func(t *testing.T) {
			resolver := &templatePlanResolver{scopes: map[string]planScope{"sub/rg": scope}}
			template := map[string]any{"resources": map[string]any{"nested": map[string]any{
				"type": "Microsoft.Resources/deployments", "name": name,
				"properties": map[string]any{
					"expressionEvaluationOptions": map[string]any{"scope": "inner"},
					"template": map[string]any{"resources": map[string]any{"identity": map[string]any{
						"type": "Microsoft.ManagedIdentity/userAssignedIdentities", "name": "[deployment().name]",
					}}},
				},
			}}}
			env := resolver.environment(template, nil, scope, "root", "outer")
			resolver.walk(env, "", 0)
			child := env.resources["nested"].module()
			require.NotNil(t, child)
			id, missing := child.resources["identity"].id()
			if name == "inner" {
				assert.Equal(t, scope.groupARMID+"/providers/Microsoft.ManagedIdentity/userAssignedIdentities/inner", id)
				assert.Empty(t, missing)
			} else {
				assert.Empty(t, id)
				assert.Contains(t, missing, "runtimeName")
			}
			assert.Equal(t, "outer", planField(env.value("[deployment()]"), "name"))
		})
	}
}

func TestBYOPlanCopyLoops(t *testing.T) {
	template := map[string]any{
		"variables": map[string]any{
			"copy": []any{map[string]any{
				"name":  "clusterIds",
				"count": "[length(parameters('clusters'))]",
				"input": "[parameters('clusters')[copyIndex('clusterIds')]]",
			}},
		},
	}
	env := (&templatePlanResolver{}).environment(template, map[string]func() any{
		"clusters": func() any { return []any{offlineClusterID} },
	}, planScope{}, "root", "test")
	resolved := env.value(map[string]any{
		"allowProjectManagement": true,
		"copy": []any{map[string]any{
			"name":  "agentHostingConfigurations",
			"count": "[length(variables('clusterIds'))]",
			"input": map[string]any{
				"hostingType":       "ManagedCluster",
				"clusterResourceId": "[variables('clusterIds')[copyIndex('agentHostingConfigurations')]]",
				"indexPlusOne":      "[copyIndex('agentHostingConfigurations', 1)]",
			},
		}},
	})
	object, ok := resolved.(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, object, "copy")
	assert.Equal(t, []any{map[string]any{
		"hostingType":       "ManagedCluster",
		"clusterResourceId": offlineClusterID,
		"indexPlusOne":      float64(1),
	}}, object["agentHostingConfigurations"])

	unresolvedEnv := (&templatePlanResolver{}).environment(template, nil, planScope{}, "root", "test")
	unresolvedObj, ok := unresolvedEnv.value(map[string]any{"copy": []any{map[string]any{
		"name": "agentHostingConfigurations", "count": "[length(parameters('runtimeClusters'))]", "input": map[string]any{},
	}}}).(map[string]any)
	require.True(t, ok)
	assert.IsType(t, planUnknown{}, unresolvedObj["agentHostingConfigurations"])

	merged := env.value("[union(createObject('allowProjectManagement', true(), 'nested', createObject('a', 1)), " +
		"createObject('nested', createObject('b', 2), 'agentHostingConfigurations', createArray('aks')))]")
	assert.Equal(t, map[string]any{
		"allowProjectManagement":     true,
		"nested":                     map[string]any{"a": float64(1), "b": float64(2)},
		"agentHostingConfigurations": []any{"aks"},
	}, merged)
	assert.IsType(t, planUnknown{}, env.value("[union(createArray('a'), createArray('b'))]"))
	assert.Equal(t, "{1}-0", env.value("[format('{0}-{1}', '{1}', 0)]"))
	assert.IsType(t, planUnknown{}, env.value("[format('{0}', 1.5)]"))

	loopResolver := &templatePlanResolver{}
	loopEnv := loopResolver.environment(map[string]any{"resources": map[string]any{"acc": map[string]any{
		"type": "Microsoft.CognitiveServices/accounts", "name": "cog",
		"copy": map[string]any{"name": "accounts", "count": "[length(parameters('runtimeClusters'))]"},
	}}}, nil, planScope{}, "root", "test")
	loopResolver.walk(loopEnv, "", 0)
	assert.IsType(t, planUnknown{}, loopEnv.resources["acc"].env.value("[copyIndex('accounts')]"))
}

func TestBYOPlanUnresolvedCopyBindings(t *testing.T) {
	for _, count := range []any{
		"[parameters('hostingPrincipalId')]", "[parameters('runtimeCount')]", -1.0, 1.5, 129.0,
	} {
		for _, variable := range []bool{false, true} {
			t.Run(fmt.Sprintf("count=%v/variable=%t", count, variable), func(t *testing.T) {
				loop := map[string]any{
					"name": "principals", "count": count,
					"input": "[parameters('workloadPrincipalId')]",
				}
				env := (&templatePlanResolver{}).environment(
					map[string]any{"variables": map[string]any{"copy": []any{loop}}},
					map[string]func() any{
						"hostingprincipalid": func() any {
							return planUnknown{reason: "automatic hosting principal", bindings: planBindingHostingPrincipal}
						},
						"workloadprincipalid": func() any {
							return planUnknown{reason: "automatic workload principal", bindings: planBindingWorkloadPrincipal}
						},
					}, planScope{}, "root", "test",
				)
				var result any
				if variable {
					result = env.variable("principals")
				} else {
					result = planField(env.value(map[string]any{"copy": []any{loop}}), "principals")
				}
				assert.IsType(t, planUnknown{}, result)
				expected := planBindingWorkloadPrincipal
				if count == "[parameters('hostingPrincipalId')]" {
					expected |= planBindingHostingPrincipal
				}
				assert.Equal(t, expected, planBindings(result))
			})
		}
	}
}

func TestBYOPlanCopiedVariableReevaluatesAfterBindingScan(t *testing.T) {
	resolver := &templatePlanResolver{}
	env := resolver.environment(map[string]any{"variables": map[string]any{"copy": []any{map[string]any{
		"name": "names", "count": 1.0, "input": "[uniqueString('cluster')]",
	}}}}, nil, planScope{}, "root", "test")
	calls := 0
	env.function = func(name string, args []string) any {
		if resolver.skipFunctions {
			return resolver.function(name, args)
		}
		calls++
		return "resolved-cluster"
	}
	var scanned any
	env.scanBindings(func() any {
		scanned = env.variable("names")
		return scanned
	})
	require.IsType(t, []any{}, scanned)
	assert.IsType(t, planUnknown{}, scanned.([]any)[0])
	assert.Equal(t, []any{"resolved-cluster"}, env.variable("names"))
	assert.Equal(t, []any{"resolved-cluster"}, env.variable("names"))
	assert.Equal(t, 1, calls, "normal evaluation is cached, but speculative evaluation is not")
}

func TestBYOPlanConsumedParameters(t *testing.T) {
	const hostingID = suppliedGroupID + "/providers/Microsoft.ManagedIdentity/userAssignedIdentities/custom-hosting"
	const workloadID = suppliedGroupID + "/providers/Microsoft.ManagedIdentity/userAssignedIdentities/custom-workload"
	const storageID = suppliedGroupID + "/providers/Microsoft.Storage/storageAccounts/storage"

	tests := []struct {
		name            string
		rootParamDefs   map[string]any
		rootResources   map[string]any
		variables       map[string]any
		childParams     map[string]any
		childParamDefs  map[string]any
		resources       map[string]any
		childOutputs    map[string]any
		outputs         map[string]any
		parameters      map[string]any
		wantHostingReq  bool
		wantWorkloadReq bool
	}{
		{
			name:      "unused, unselected field, array minLength, inactive outputs, and inactive module",
			variables: map[string]any{"unused": "[parameters('forwardedHostingPrincipal')]"},
			rootResources: map[string]any{"inactiveMod": map[string]any{
				"condition": "[false()]", "type": "Microsoft.Resources/deployments",
				"name": "inactive-mod", "subscriptionId": "00000000-0000-0000-0000-000000000099",
				"properties": map[string]any{"template": map[string]any{
					"languageVersion": "2.0", "resources": map[string]any{},
					"outputs": map[string]any{"x": map[string]any{"type": "string", "value": "unused"}},
				}},
			}},
			childParams: map[string]any{
				"config": map[string]any{"value": map[string]any{
					"name": "selected-name", "principalId": "[parameters('hostingPrincipalId')]",
				}},
				"principals": map[string]any{"value": []any{"[parameters('workloadPrincipalId')]"}},
			},
			childParamDefs: map[string]any{
				"config":     map[string]any{"type": "object"},
				"principals": map[string]any{"type": "array", "minLength": 1.0},
			},
			resources: map[string]any{
				"nameReader": map[string]any{
					"type": "Microsoft.Authorization/roleAssignments", "name": "[parameters('config').name]",
				},
				"disabled": map[string]any{
					"condition":  "[and(not(empty(parameters('forwardedHostingPrincipal'))), false())]",
					"type":       "Microsoft.Authorization/roleAssignments",
					"name":       "disabled",
					"properties": map[string]any{"principalId": "[parameters('forwardedHostingPrincipal')]"},
				},
			},
			childOutputs: map[string]any{
				"activeOut": map[string]any{"type": "string", "value": "ok"},
				"deadOut": map[string]any{
					"condition": "[false()]", "type": "string", "value": "[parameters('forwardedHostingPrincipal')]",
				},
			},
			outputs: map[string]any{
				"fromChild": map[string]any{
					"type": "string", "value": "[reference('customDeployment').outputs.activeOut.value]",
				},
				"speculativeInactive": map[string]any{
					"type":  "string",
					"value": "[if(greater(0, 1), reference('inactiveMod').outputs.x.value, 'ok')]",
				},
				"deadRoot": map[string]any{
					"condition": "[false()]", "type": "string", "value": "[parameters('workloadPrincipalId')]",
				},
			},
		},
		{
			name: "selected forwarded object field",
			childParams: map[string]any{"config": map[string]any{"value": map[string]any{
				"name": "selected-name", "principalId": "[parameters('hostingPrincipalId')]",
			}}},
			childParamDefs: map[string]any{"config": map[string]any{"type": "object"}},
			resources: map[string]any{"grant": map[string]any{
				"type": "Microsoft.Authorization/roleAssignments", "name": "grant",
				"properties": map[string]any{"principalId": "[parameters('config').principalId]"},
			}},
			wantHostingReq: true,
		},
		{
			name: "format and union retain unresolved principal bindings",
			resources: map[string]any{"grant": map[string]any{
				"type": "Microsoft.Authorization/roleAssignments", "name": "grant",
				"properties": map[string]any{
					"principalId": "[format('{0}', parameters('forwardedHostingPrincipal'))]",
					"metadata":    "[union(createObject('principal', parameters('forwardedWorkloadPrincipal')), null())]",
				},
			}},
			wantHostingReq:  true,
			wantWorkloadReq: true,
		},
		{
			name: "unknown-condition and false-condition child outputs trigger coalesce fallback",
			childOutputs: map[string]any{
				"maybeOut": map[string]any{
					"condition": "[contains(parameters('existingKeys'), 'k')]",
					"type":      "string",
					"value":     "22222222-2222-2222-2222-222222222222",
				},
				"falseOut": map[string]any{"condition": "[false()]", "type": "string", "value": "unused"},
			},
			outputs: map[string]any{
				"unknownFallback": map[string]any{
					"type": "string",
					"value": "[coalesce(tryGet(reference('customDeployment').outputs, 'maybeOut', 'value'), " +
						"parameters('hostingPrincipalId'))]",
				},
				"falseFallback": map[string]any{
					"type": "string",
					"value": "[coalesce(tryGet(reference('customDeployment').outputs, 'falseOut', 'value'), " +
						"parameters('workloadPrincipalId'))]",
				},
			},
			wantHostingReq:  true,
			wantWorkloadReq: true,
		},
		{
			name:          "no-default root param and string minLength child param",
			rootParamDefs: map[string]any{"hostingPrincipalId": map[string]any{"type": "string"}},
			childParams:   map[string]any{"validated": map[string]any{"value": "[parameters('workloadPrincipalId')]"}},
			childParamDefs: map[string]any{
				"validated": map[string]any{"type": "string", "minLength": 1.0},
			},
			wantHostingReq:  true,
			wantWorkloadReq: true,
		},
		{
			name: "expression-empty root default with minLength requires principal",
			rootParamDefs: map[string]any{
				"hostingPrincipalId": map[string]any{"type": "string", "defaultValue": "[concat('')]", "minLength": 1.0},
			},
			wantHostingReq: true,
		},
		{
			name:       "kubelet nonEmpty folds empty checks and truncates coalesce",
			parameters: map[string]any{"includeAcr": map[string]any{"value": true}},
			resources: map[string]any{"kubeletGrant": map[string]any{
				"type": "Microsoft.Authorization/roleAssignments", "name": "kubelet-grant",
				"properties": map[string]any{
					"principalId": "[if(not(empty(parameters('kubeletId'))), " +
						"parameters('forwardedWorkloadPrincipal'), '11111111-1111-1111-1111-111111111111')]",
					"deadEmpty": "[if(empty(parameters('kubeletId')), parameters('forwardedHostingPrincipal'), 'ok')]",
					"truncated": "[coalesce(parameters('kubeletId'), parameters('forwardedHostingPrincipal'))]",
				},
			}},
			wantWorkloadReq: true,
		},
		{
			name: "runtime unknown if cached during walk and nullable coalesce fallback",
			variables: map[string]any{
				"runtimeCond": "[if(equals(reference('customStorage').kind, 'StorageV2'), " +
					"'11111111-1111-1111-1111-111111111111', parameters('forwardedWorkloadPrincipal'))]",
			},
			resources: map[string]any{
				"walkCachedCondition": map[string]any{
					"condition": "[not(empty(variables('runtimeCond')))]",
					"type":      "Microsoft.Authorization/roleAssignments", "name": "cond-only",
				},
				"nullableFallback": map[string]any{
					"type": "Microsoft.Authorization/roleAssignments", "name": "coalesce-grant",
					"properties": map[string]any{
						"principalId": "[coalesce(tryGet(reference('customStorage'), 'secondaryEndpoints', 'blob'), " +
							"parameters('forwardedHostingPrincipal'))]",
					},
				},
			},
			wantHostingReq:  true,
			wantWorkloadReq: true,
		},
		{
			name: "unresolved dynamic tag key",
			resources: map[string]any{"tagged": map[string]any{
				"type": "Microsoft.Authorization/roleAssignments", "name": "tagged",
				"tags": map[string]any{"[uniqueString('tag-only')]": "[parameters('forwardedHostingPrincipal')]"},
			}},
			wantHostingReq: true,
		},
		{
			name:       "explicitly supplied parameter disables automatic requirement",
			parameters: map[string]any{"HostingPrincipalID": map[string]any{"value": suppliedHostingPrincipal}},
			resources: map[string]any{"grant": map[string]any{
				"type": "Microsoft.Authorization/roleAssignments", "name": "grant",
				"properties": map[string]any{"principalId": "[parameters('forwardedHostingPrincipal')]"},
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, fake, _ := suppliedProvider(t, 0)
			template := customBYOIdentityPlanTemplate(
				hostingID, workloadID, storageID,
				"[reference('customHosting').principalId]",
				"[reference('customWorkload').principalId]",
			)
			maps.Copy(template["parameters"].(map[string]any), tt.rootParamDefs)
			rootResources := template["resources"].(map[string]any)
			maps.Copy(rootResources, tt.rootResources)
			props := rootResources["customDeployment"].(map[string]any)["properties"].(map[string]any)
			propsParams := props["parameters"].(map[string]any)
			propsParams["kubeletId"] = map[string]any{"value": "[parameters('kubeletObjectId')]"}
			propsParams["existingKeys"] = map[string]any{"value": "[parameters('byoAksExistingRoleAssignmentKeys')]"}
			maps.Copy(propsParams, tt.childParams)
			inner := props["template"].(map[string]any)
			innerParams := inner["parameters"].(map[string]any)
			innerParams["kubeletId"] = map[string]any{"type": "string", "defaultValue": ""}
			innerParams["existingKeys"] = map[string]any{"type": "array", "defaultValue": []any{}}
			maps.Copy(innerParams, tt.childParamDefs)
			inner["variables"] = tt.variables
			inner["outputs"] = tt.childOutputs
			maps.Copy(inner["resources"].(map[string]any), tt.resources)
			maps.Copy(template["outputs"].(map[string]any), tt.outputs)

			plan, err := p.identifyBYOTemplatePlan(t.Context(), &templateSource{
				mode: templateModeBicep, armTemplate: template, parameters: tt.parameters,
			}, nil)
			require.NoError(t, err)
			assert.NotContains(t, fake.requests, "GET /subscriptions/00000000-0000-0000-0000-000000000099")
			assert.Equal(t, hostingID, plan.Hosting.ID)
			assert.Equal(t, workloadID, plan.Workload.ID)
			assert.False(t, plan.Hosting.Supplied)
			assert.False(t, plan.Workload.Supplied)
			assert.Equal(t, tt.wantHostingReq, plan.Hosting.PrincipalRequired)
			assert.Equal(t, tt.wantWorkloadReq, plan.Workload.PrincipalRequired)
		})
	}
}
