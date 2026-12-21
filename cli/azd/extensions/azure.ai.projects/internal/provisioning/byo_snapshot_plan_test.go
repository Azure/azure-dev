// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore agenthostingconfigurations kubelet managedclusters managedidentity storageaccounts
// cspell:ignore subscriptiondeploymenttemplate userassignedidentities

package provisioning

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/internal/onboarding"
	"azure.ai.projects/synthesis"
	"azure.ai.projects/synthesis/testutil"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/bicep"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingCommandRunner struct {
	calls []exec.RunArgs
}

func (r *recordingCommandRunner) Run(_ context.Context, args exec.RunArgs) (exec.RunResult, error) {
	r.calls = append(r.calls, args)
	return exec.RunResult{}, nil
}

func (r *recordingCommandRunner) RunList(
	_ context.Context, _ []string, args exec.RunArgs,
) (exec.RunResult, error) {
	r.calls = append(r.calls, args)
	return exec.RunResult{}, nil
}

func (r *recordingCommandRunner) ToolInPath(_ string) error {
	return nil
}

func TestTemplateMayContainBYOHosting(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		tmpl map[string]any
		want bool
	}{
		{name: "nil template", tmpl: nil, want: false},
		{name: "empty template", tmpl: map[string]any{}, want: false},
		{
			name: "ordinary non-BYO account",
			tmpl: map[string]any{
				"resources": []any{map[string]any{
					"type":       "Microsoft.CognitiveServices/accounts",
					"name":       "cog-standard",
					"properties": map[string]any{"allowProjectManagement": true},
				}},
			},
			want: false,
		},
		{
			name: "unrelated property copy",
			tmpl: map[string]any{
				"resources": []any{map[string]any{
					"properties": map[string]any{
						"copy": []any{map[string]any{"name": "subnets", "count": 2.0}},
					},
				}},
			},
			want: false,
		},
		{
			name: "escaped literal string",
			tmpl: map[string]any{
				"outputs": map[string]any{"NOTE": map[string]any{"value": "[[agentHostingConfigurations]"}},
			},
			want: false,
		},
		{
			name: "direct case-insensitive key",
			tmpl: map[string]any{
				"resources": map[string]any{
					"acc": map[string]any{
						"properties": map[string]any{"AGENTHOSTINGCONFIGURATIONS": []any{}},
					},
				},
			},
			want: true,
		},
		{
			name: "nested module variable",
			tmpl: map[string]any{
				"resources": []any{map[string]any{
					"type": "Microsoft.Resources/deployments",
					"properties": map[string]any{
						"template": map[string]any{
							"variables": map[string]any{
								"hosting": map[string]any{"agentHostingConfigurations": []any{}},
							},
						},
					},
				}},
			},
			want: true,
		},
		{
			name: "property copy loop for agentHostingConfigurations",
			tmpl: map[string]any{
				"resources": []any{map[string]any{
					"properties": map[string]any{
						"copy": []any{map[string]any{"name": "agentHostingConfigurations", "count": 1.0}},
					},
				}},
			},
			want: true,
		},
		{
			name: "ARM expression string constructing agentHostingConfigurations",
			tmpl: map[string]any{
				"resources": []any{map[string]any{
					"properties": "[createObject('agentHostingConfigurations', createArray())]",
				}},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, templateMayContainBYOHosting(&templateSource{armTemplate: tt.tmpl}))
		})
	}
}

func TestActiveLiteralBYOHostingWithPropertyCopy(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		copyName string
		want     int
	}{
		{name: "unrelated property", copyName: "networkInjections", want: 1},
		{name: "hosting property", copyName: "AgentHostingConfigurations"},
		{name: "unresolved property", copyName: "[parameters('propertyName')]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			properties := customBYOProperties(offlineClusterID)
			properties["copy"] = []any{map[string]any{"name": tt.copyName, "count": 1.0, "input": map[string]any{}}}
			resources := []any{map[string]any{
				"type":       "Microsoft.CognitiveServices/accounts",
				"properties": properties,
			}}
			assert.Equal(t, tt.want, countActiveLiteralBYOHosting(resources, 0))
		})
	}
}

func TestSnapshotEnvRunnerInjectsOnlyForSnapshotWithoutEnv(t *testing.T) {
	t.Parallel()
	inner := &recordingCommandRunner{}
	runner := snapshotEnvRunner{inner: inner}
	ctx := withSnapshotEnv(t.Context(), []string{"A=1", "B=2"})

	_, err := runner.Run(ctx, exec.NewRunArgs("bicep", "snapshot", "temp.bicepparam"))
	require.NoError(t, err)
	require.Len(t, inner.calls, 1)
	assert.Equal(t, []string{"A=1", "B=2"}, inner.calls[0].Env)

	_, err = runner.Run(ctx, exec.NewRunArgs("bicep", "--version"))
	require.NoError(t, err)
	assert.Empty(t, inner.calls[1].Env, "--version must not receive snapshot env")

	_, err = runner.Run(ctx, exec.NewRunArgs("bicep", "build", "main.bicep", "--stdout"))
	require.NoError(t, err)
	assert.Empty(t, inner.calls[2].Env, "build must not receive snapshot env")

	_, err = runner.Run(ctx, exec.NewRunArgs("bicep", "snapshot", "temp.bicepparam").WithEnv([]string{"EXISTING=true"}))
	require.NoError(t, err)
	assert.Equal(t, []string{"EXISTING=true"}, inner.calls[3].Env, "explicit env must not be overwritten")

	_, err = runner.Run(t.Context(), exec.NewRunArgs("bicep", "snapshot", "temp.bicepparam"))
	require.NoError(t, err)
	assert.Empty(t, inner.calls[4].Env, "snapshot without context env leaves Env empty")
}

func TestInvokeBYOSnapshotProtectsCompanionSnapshotAndCleansTempFiles(t *testing.T) {
	t.Parallel()
	const userSnapshotBody = `{"userOwnedSnapshot": "must-not-be-modified-or-deleted"}`

	for _, mode := range []templateMode{templateModeBicep, templateModeBicepParam} {
		for _, fail := range []bool{false, true} {
			name := mode.String() + "/fail=" + map[bool]string{false: "false", true: "true"}[fail]
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				infraDir := filepath.Join(t.TempDir(), "infra")
				require.NoError(t, os.MkdirAll(infraDir, 0o750))

				bicepPath := filepath.Join(infraDir, "main.bicep")
				bicepparamPath := filepath.Join(infraDir, "main.bicepparam")
				userSnapshotPath := filepath.Join(infraDir, "main.snapshot.json")
				require.NoError(t, os.WriteFile(bicepPath, []byte("param location string = 'eastus2'\n"), 0o600))
				require.NoError(t, os.WriteFile(
					bicepparamPath, []byte("using 'main.bicep'\nparam location = 'eastus2'\n"), 0o600,
				))
				require.NoError(t, os.WriteFile(userSnapshotPath, []byte(userSnapshotBody), 0o600))

				sourcePath := bicepPath
				if mode == templateModeBicepParam {
					sourcePath = bicepparamPath
				}

				stub := &stubCompiler{
					snapshot: func(_ context.Context, stagedFile string, _ bicep.SnapshotOptions) ([]byte, error) {
						assert.Equal(t, infraDir, filepath.Dir(stagedFile))
						assert.NotEqual(t, bicepparamPath, stagedFile)
						assert.True(t, strings.HasPrefix(filepath.Base(stagedFile), "azd-byo-snapshot-"))
						// Simulate a CLI writing a companion snapshot before failing or succeeding.
						stagedSnap := strings.TrimSuffix(stagedFile, filepath.Ext(stagedFile)) + ".snapshot.json"
						emptySnap := []byte(`{"predictedResources":[],"diagnostics":[],"outputs":{}}`)
						_ = os.WriteFile(stagedSnap, emptySnap, 0o600)
						if fail {
							return nil, errors.New("simulated snapshot failure")
						}
						return []byte(`{"predictedResources":[],"diagnostics":[],"outputs":{}}`), nil
					},
				}

				p := &FoundryProvisioningProvider{
					projectPath:      filepath.Dir(infraDir),
					envName:          "dev",
					subID:            "sub-123",
					rgName:           "rg-dev",
					location:         "eastus2",
					foundryName:      "proj",
					synthesisEnv:     map[string]string{},
					bicepCliInstance: stub,
				}
				src := &templateSource{
					mode:       mode,
					sourcePath: sourcePath,
					armTemplate: map[string]any{
						"$schema":    "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
						"parameters": map[string]any{"location": map[string]any{"type": "string"}},
					},
					parameters: map[string]any{"location": map[string]any{"value": "eastus2"}},
				}

				doc, skipReason, err := p.invokeBYOSnapshot(t.Context(), src)
				require.NoError(t, err)
				if fail {
					assert.NotEmpty(t, skipReason)
				} else {
					assert.Empty(t, skipReason)
					require.NotNil(t, doc.PredictedResources)
				}

				// Verify user's main.snapshot.json is 100% intact.
				//nolint:gosec // G304: test-owned file under t.TempDir
				gotSnap, readErr := os.ReadFile(userSnapshotPath)
				require.NoError(t, readErr)
				assert.Equal(t, userSnapshotBody, string(gotSnap))

				// Verify zero temporary staging files remain in infraDir.
				entries, dirErr := os.ReadDir(infraDir)
				require.NoError(t, dirErr)
				var names []string
				for _, e := range entries {
					names = append(names, e.Name())
				}
				assert.ElementsMatch(t, []string{"main.bicep", "main.bicepparam", "main.snapshot.json"}, names)
			})
		}
	}
}

func TestSnapshotOptionsFollowTemplateScope(t *testing.T) {
	t.Parallel()
	p := &FoundryProvisioningProvider{
		projectPath: "/project",
		envName:     "dev",
		subID:       "sub-1",
		rgName:      "rg-1",
		location:    "westus3",
	}

	subSource := &templateSource{
		armTemplate: map[string]any{
			"$schema": "https://schema.management.azure.com/schemas/2018-05-01/subscriptionDeploymentTemplate.json#",
		},
	}
	subOpts := p.snapshotOptions(subSource, map[string]string{envKeyTenantID: "tenant-from-env"})
	assert.Equal(t, "sub-1", subOpts.SubscriptionID)
	assert.Equal(t, "westus3", subOpts.Location)
	assert.Equal(t, p.deploymentName(), subOpts.DeploymentName)
	assert.Equal(t, "tenant-from-env", subOpts.TenantID)
	assert.Empty(t, subOpts.ResourceGroup, "subscription-scoped templates must not pass --resource-group")

	p.tenantID = "resolved-tenant"
	rgSource := &templateSource{
		armTemplate: map[string]any{
			"$schema": "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
		},
	}
	rgOpts := p.snapshotOptions(rgSource, map[string]string{envKeyTenantID: "tenant-from-env"})
	assert.Equal(t, "resolved-tenant", rgOpts.TenantID)
	assert.Equal(t, "rg-1", rgOpts.ResourceGroup)
}

func TestRealBicepSnapshotStagingWithHyphenatedKeysAndEnvVars(t *testing.T) {
	tool := testutil.LookupBicep(t)
	t.Setenv("AZD_BICEP_TOOL_PATH", tool)
	const validSubUUID = "00000000-0000-0000-0000-000000000010"

	t.Run("bicep loadJsonContent handles hyphenated keys while preserving main.snapshot.json", func(t *testing.T) {
		t.Setenv(synthesis.BYOAKSEnvVar, "true")
		infraDir := filepath.Join(t.TempDir(), "infra")
		require.NoError(t, os.MkdirAll(infraDir, 0o750))

		bicepBody := `targetScope = 'resourceGroup'
param location string = 'eastus2'
param tags object = {}
param accountProperties object

resource acc 'Microsoft.CognitiveServices/accounts@2026-07-15-preview' = {
  name: 'acc-${tags['azd-env-name']}'
  location: location
  tags: tags
  kind: 'AIServices'
  sku: { name: 'S0' }
  properties: accountProperties
}

output AZURE_AI_ACCOUNT_NAME string = acc.name
`
		bicepPath := filepath.Join(infraDir, "main.bicep")
		userSnapshotPath := filepath.Join(infraDir, "main.snapshot.json")
		require.NoError(t, os.WriteFile(bicepPath, []byte(bicepBody), 0o600))
		require.NoError(t, os.WriteFile(userSnapshotPath, []byte(`{"keep":true}`), 0o600))

		cli := newProvisioningBicepCompiler()
		built, err := cli.Build(t.Context(), bicepPath)
		require.NoError(t, err)
		assert.NotContains(t, built.Compiled, "agentHostingConfigurations")
		armTmpl, err := unmarshalARMTemplate(built.Compiled, bicepPath)
		require.NoError(t, err)

		p := &FoundryProvisioningProvider{
			projectPath:      filepath.Dir(infraDir),
			envName:          "myenv",
			subID:            validSubUUID,
			rgName:           "target-rg",
			location:         "eastus2",
			foundryName:      "myproj",
			synthesisEnv:     map[string]string{},
			bicepCliInstance: cli,
		}
		src := &templateSource{
			mode:        templateModeBicep,
			sourcePath:  bicepPath,
			armTemplate: armTmpl,
			parameters: map[string]any{
				"accountProperties": map[string]any{
					"value":    customBYOProperties(offlineClusterID),
					"metadata": map[string]any{"description": "Account properties"},
				},
				"tags": map[string]any{"value": map[string]any{
					"azd-env-name": "myenv",
					"note":         "single'quote-and-${dollar}",
				}},
			},
		}

		local, err := p.prepareBYOLocal(t.Context(), src)
		require.NoError(t, err)
		require.NotNil(t, local, "hosting supplied only through a parameter must reach Snapshot")
		plan := local.plan
		assert.Equal(t, offlineClusterID, plan.Cluster.ID)
		assert.True(t, plan.Cluster.Supplied)
		assert.Equal(t, suppliedStorageID, plan.Storage.ID)
		assert.False(t, plan.Storage.Supplied)
		assert.Equal(t, snapshotUnknownLifecycle, plan.Storage.LifecycleMissing)

		//nolint:gosec // G304: test-owned file under t.TempDir
		gotSnap, err := os.ReadFile(userSnapshotPath)
		require.NoError(t, err)
		assert.Equal(t, `{"keep":true}`, string(gotSnap))
		entries, err := os.ReadDir(infraDir)
		require.NoError(t, err)
		assert.Len(t, entries, 2, "only main.bicep and main.snapshot.json may remain")
	})

	t.Run("bicepparam resolves readEnvironmentVariable via snapshotEnvRunner", func(t *testing.T) {
		infraDir := filepath.Join(t.TempDir(), "infra")
		require.NoError(t, os.MkdirAll(infraDir, 0o750))
		const envClusterID = offlineClusterID + "-from-azd-env"

		bicepBody := `targetScope = 'resourceGroup'
param aksClusterId string
resource acc 'Microsoft.CognitiveServices/accounts@2026-07-15-preview' = {
  name: 'env-acc'
  location: 'eastus2'
  kind: 'AIServices'
  sku: { name: 'S0' }
  properties: {
    agentHostingConfigurations: [
      {
        hostingType: 'ManagedCluster'
        name: 'default'
        clusterResourceId: aksClusterId
        storageAccountResourceId: '` + suppliedStorageID + `'
        hostingManagementIdentityResourceId: '` + suppliedHostingID + `'
        workloadIdentityResourceId: '` + suppliedWorkloadID + `'
      }
    ]
  }
}
`
		bicepparamBody := "using './main.bicep'\nparam aksClusterId = readEnvironmentVariable('CUSTOM_BYO_CLUSTER_ID')\n"
		bicepPath := filepath.Join(infraDir, "main.bicep")
		bicepparamPath := filepath.Join(infraDir, "main.bicepparam")
		require.NoError(t, os.WriteFile(bicepPath, []byte(bicepBody), 0o600))
		require.NoError(t, os.WriteFile(bicepparamPath, []byte(bicepparamBody), 0o600))

		cli := newProvisioningBicepCompiler()
		envMap := map[string]string{"CUSTOM_BYO_CLUSTER_ID": envClusterID}
		armTmpl, params, err := synthesis.CompileBicepParameters(t.Context(), cli, bicepparamPath, envMap)
		require.NoError(t, err)

		p := &FoundryProvisioningProvider{
			projectPath:      filepath.Dir(infraDir),
			envName:          "dev",
			subID:            validSubUUID,
			rgName:           "target-rg",
			location:         "eastus2",
			foundryName:      "proj",
			synthesisEnv:     envMap,
			bicepCliInstance: cli,
		}
		src := &templateSource{
			mode:        templateModeBicepParam,
			sourcePath:  bicepparamPath,
			armTemplate: armTmpl,
			parameters:  params,
		}
		plan, err := p.identifyBYOTemplatePlan(t.Context(), src)
		require.NoError(t, err)
		assert.Equal(t, envClusterID, plan.Cluster.ID)
		assert.True(t, plan.Cluster.Supplied)
	})
}

func TestExtractSnapshotLiteralParamsKeyVaultDefaultProtection(t *testing.T) {
	t.Parallel()
	kvRef := map[string]any{
		"reference": map[string]any{
			"keyVault": map[string]any{
				"id": "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/kv",
			},
			"secretName": "cluster-id",
		},
	}

	t.Run("non-literal override on parameter with defaultValue skips entire snapshot", func(t *testing.T) {
		t.Parallel()
		stub := &stubCompiler{}
		p := &FoundryProvisioningProvider{
			subID:            "target-sub",
			rgName:           "target-rg",
			location:         "eastus2",
			synthesisEnv:     map[string]string{},
			bicepCliInstance: stub,
		}
		src := &templateSource{
			mode: templateModeBicep,
			armTemplate: map[string]any{
				"parameters": map[string]any{
					"customClusterId": map[string]any{"type": "string", "defaultValue": offlineClusterID},
					"agentHosting": map[string]any{
						"type": "object",
						"defaultValue": map[string]any{
							"enabled":           true,
							"clusterResourceId": offlineClusterID,
						},
					},
				},
			},
			parameters: map[string]any{
				"CUSTOMCLUSTERID": kvRef,
			},
		}
		plan, err := p.identifyBYOTemplatePlan(t.Context(), src)
		require.NoError(t, err)
		assert.Empty(t, stub.snapshotCalls, "Snapshot must not run when a defaulted parameter has a Key Vault reference")
		assert.Empty(t, plan.Cluster.ID)
		assert.Contains(t, plan.Cluster.Missing, "customClusterId")
	})

	t.Run("non-literal override on parameter without defaultValue omits only that parameter", func(t *testing.T) {
		t.Parallel()
		src := &templateSource{
			mode: templateModeBicep,
			armTemplate: map[string]any{
				"parameters": map[string]any{
					"secretWithoutDefault": map[string]any{"type": "securestring"},
					"location":             map[string]any{"type": "string"},
				},
			},
			parameters: map[string]any{
				"secretWithoutDefault": kvRef,
				"LOCATION":             map[string]any{"value": "eastus2"},
				"undeclared":           map[string]any{"value": "ignored"},
			},
		}
		staged, skipReason, err := extractSnapshotLiteralParams(src)
		require.NoError(t, err)
		assert.Empty(t, skipReason)
		assert.Equal(t, map[string]any{"location": "eastus2"}, staged)
	})
}

func TestDecodeBicepSnapshotRejectsInvalidPayloadsAndExecutionFailureMarksMissing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{name: "empty", raw: nil},
		{name: "invalid JSON", raw: []byte("not-json")},
		{name: "missing predictedResources", raw: []byte(`{"outputs":{}}`)},
		{name: "null predictedResources", raw: []byte(`{"predictedResources":null}`)},
		{name: "invalid predictedResources type", raw: []byte(`{"predictedResources":"bad"}`)},
		{name: "invalid outputs type", raw: []byte(`{"predictedResources":[],"outputs":"bad"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := decodeBicepSnapshot(tc.raw, "infra/main.bicep")
			require.Error(t, err)
			local, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			assert.Equal(t, exterrors.CodeOnDiskBicepParseFailed, local.Code)
			assert.Equal(t, azdext.LocalErrorCategoryInternal, local.Category)
		})
	}

	stub := &stubCompiler{snapshotErr: errors.New("bicep snapshot unsupported flag")}
	p := &FoundryProvisioningProvider{
		subID:            "target-sub",
		rgName:           "target-rg",
		location:         "eastus2",
		synthesisEnv:     map[string]string{},
		bicepCliInstance: stub,
	}
	src := &templateSource{
		mode: templateModeBicep,
		armTemplate: map[string]any{
			"parameters": map[string]any{
				"agentHosting": map[string]any{
					"type": "object",
					"defaultValue": map[string]any{
						"enabled":           true,
						"clusterResourceId": offlineClusterID,
					},
				},
			},
		},
		parameters: map[string]any{},
	}
	plan, err := p.identifyBYOTemplatePlan(t.Context(), src)
	require.NoError(t, err, "Snapshot execution error must degrade to Missing rather than a parse failure")
	assert.Empty(t, plan.Cluster.ID)
	assert.NotEmpty(t, plan.Cluster.Missing)
}

func TestSnapshotAccountSelectionAndOption1TriStateMapping(t *testing.T) {
	t.Parallel()
	const (
		createdStorageID  = suppliedGroupID + "/providers/Microsoft.Storage/storageAccounts/createdstore"
		unselectedStoreID = suppliedGroupID + "/providers/Microsoft.Storage/storageAccounts/unselectedstore"
		subnetID          = offlineVNetID + "/subnets/agents"
	)

	t.Run("AZURE_AI_ACCOUNT_NAME locks target account for both string and value-envelope outputs", func(t *testing.T) {
		t.Parallel()
		for _, outVal := range []any{"account-b", map[string]any{"type": "string", "value": "account-b"}} {
			stub := &stubCompiler{
				snapshotResult: snapshotJSONForResources(t, []map[string]any{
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
					{
						"id":         suppliedGroupID + "/providers/Microsoft.CognitiveServices/accounts/account-b",
						"type":       "Microsoft.CognitiveServices/accounts",
						"name":       "account-b",
						"properties": map[string]any{"allowProjectManagement": true},
					},
				}, map[string]any{"AZURE_AI_ACCOUNT_NAME": outVal}),
			}
			p := &FoundryProvisioningProvider{
				subID:            "target-sub",
				rgName:           "target-rg",
				location:         "eastus2",
				synthesisEnv:     map[string]string{},
				bicepCliInstance: stub,
			}
			src := &templateSource{
				mode: templateModeBicep,
				armTemplate: map[string]any{
					"parameters": map[string]any{
						"agentHosting": map[string]any{
							"type": "object",
							"defaultValue": map[string]any{
								"enabled":           true,
								"clusterResourceId": offlineClusterID,
							},
						},
					},
				},
			}
			plan, err := p.identifyBYOTemplatePlan(t.Context(), src)
			require.NoError(t, err)
			assert.Empty(t, plan.Cluster.ID, "must not fall back to bystander account-a")
			assert.Contains(t, plan.Cluster.Missing, "has no ManagedCluster agentHostingConfigurations")
		}
	})

	t.Run("Option 1 tri-state mapping and residual ARM expression handling", func(t *testing.T) {
		t.Parallel()
		stub := &stubCompiler{
			snapshotResult: snapshotJSONForResources(t, []map[string]any{
				{"id": createdStorageID, "type": "Microsoft.Storage/storageAccounts", "name": "createdstore"},
				{
					"id":   suppliedGroupID + "/providers/Microsoft.CognitiveServices/accounts/acc",
					"type": "Microsoft.CognitiveServices/accounts",
					"name": "acc",
					"properties": map[string]any{
						"agentHostingConfigurations": []any{map[string]any{
							"hostingType":                         "ManagedCluster",
							"clusterResourceId":                   offlineClusterID,
							"storageAccountResourceId":            createdStorageID,
							"hostingManagementIdentityResourceId": suppliedHostingID,
							"workloadIdentityResourceId":          "[reference('runtime').workloadId]",
						}},
						"networkInjections": []any{map[string]any{
							"scenario":                   "agent",
							"subnetArmId":                subnetID,
							"useMicrosoftManagedNetwork": false,
						}},
					},
				},
			}, nil),
		}
		p := &FoundryProvisioningProvider{
			subID:            "target-sub",
			rgName:           "target-rg",
			location:         "eastus2",
			synthesisEnv:     map[string]string{},
			bicepCliInstance: stub,
		}
		src := &templateSource{
			mode: templateModeBicep,
			armTemplate: map[string]any{
				"parameters": map[string]any{
					"agentHosting":      map[string]any{"type": "object"},
					"vnetId":            map[string]any{"type": "string"},
					"agentSubnetName":   map[string]any{"type": "string"},
					"createAgentSubnet": map[string]any{"type": "bool"},
				},
			},
			parameters: map[string]any{
				"agentHosting": map[string]any{"value": map[string]any{
					"enabled":                             true,
					"clusterResourceId":                   offlineClusterID,
					"storageAccountResourceId":            unselectedStoreID,
					"hostingManagementIdentityResourceId": suppliedHostingID,
				}},
				"vnetId":            map[string]any{"value": offlineVNetID},
				"agentSubnetName":   map[string]any{"value": "agents"},
				"createAgentSubnet": map[string]any{"value": false},
			},
		}

		plan, err := p.identifyBYOTemplatePlan(t.Context(), src)
		require.NoError(t, err)

		// State 1: createdStorageID is in predictedResources -> Supplied=false, LifecycleMissing=""
		assert.Equal(t, createdStorageID, plan.Storage.ID)
		assert.False(t, plan.Storage.Supplied)
		assert.Empty(t, plan.Storage.LifecycleMissing)

		// State 2: suppliedHostingID is not in predictedResources AND matches agentHosting -> Supplied=true
		assert.Equal(t, suppliedHostingID, plan.Hosting.ID)
		assert.True(t, plan.Hosting.Supplied)
		assert.Empty(t, plan.Hosting.LifecycleMissing)

		// Residual '[' expression -> Missing!="", ID=""
		assert.Empty(t, plan.Workload.ID)
		assert.NotEmpty(t, plan.Workload.Missing)

		// Subnet not in predictedResources AND matches vnetId/agentSubnetName with createAgentSubnet=false -> Supplied=true
		assert.Equal(t, subnetID, plan.AgentSubnet.ID)
		assert.True(t, plan.AgentSubnet.Supplied)
		assert.Empty(t, plan.AgentSubnet.LifecycleMissing)

		// State 3 (Gap 1 Scenario C): resource not in predictedResources AND does not match agentHosting -> LifecycleMissing
		stub.snapshotResult = snapshotJSONForResources(t, []map[string]any{{
			"id":   suppliedGroupID + "/providers/Microsoft.CognitiveServices/accounts/acc",
			"type": "Microsoft.CognitiveServices/accounts",
			"name": "acc",
			"properties": map[string]any{
				"agentHostingConfigurations": []any{map[string]any{
					"hostingType":                         "ManagedCluster",
					"clusterResourceId":                   offlineClusterID,
					"storageAccountResourceId":            unselectedStoreID,
					"hostingManagementIdentityResourceId": suppliedHostingID,
					"workloadIdentityResourceId":          suppliedWorkloadID,
				}},
				"networkInjections": []any{map[string]any{
					"scenario":                   "agent",
					"subnetArmId":                subnetID,
					"useMicrosoftManagedNetwork": false,
				}},
			},
		}}, nil)
		src.parameters["agentHosting"] = map[string]any{"value": map[string]any{
			"enabled":           true,
			"clusterResourceId": offlineClusterID,
		}}
		src.parameters["createAgentSubnet"] = map[string]any{"value": true}

		planGap, err := p.identifyBYOTemplatePlan(t.Context(), src)
		require.NoError(t, err)
		assert.Equal(t, unselectedStoreID, planGap.Storage.ID)
		assert.False(t, planGap.Storage.Supplied)
		assert.Equal(t, snapshotUnknownLifecycle, planGap.Storage.LifecycleMissing)
		assert.False(t, planGap.AgentSubnet.Supplied)
		assert.Equal(t, snapshotUnknownSubnetLifecycle, planGap.AgentSubnet.LifecycleMissing)

		// Escaped '[[' unescapes to literal '[' rather than unresolved ARM expression, failing ParseID.
		val, missing, isStr := parseSnapshotString("[[literal-bracket]")
		assert.True(t, isStr)
		assert.Empty(t, missing)
		assert.Equal(t, "[literal-bracket]", val)
	})
}

func TestBuildEmbeddedBYOPlanFixedContract(t *testing.T) {
	t.Parallel()
	selection, err := parseBYOHostingSelection(byoHostingParameters{
		Enabled:                             true,
		ClusterResourceID:                   json.RawMessage(`"` + offlineClusterID + `"`),
		HostingManagementIdentityResourceID: json.RawMessage(`"` + suppliedHostingID + `"`),
	})
	require.NoError(t, err)

	p := &FoundryProvisioningProvider{subID: "target-sub", rgName: "target-rg"}
	src := &templateSource{
		mode: templateModeEmbedded,
		armTemplate: map[string]any{
			"parameters": map[string]any{
				"enableNetworkIsolation": map[string]any{"defaultValue": true},
				"useManagedEgress":       map[string]any{"defaultValue": false},
				"vnetId":                 map[string]any{"defaultValue": offlineVNetID},
				"agentSubnetName":        map[string]any{"defaultValue": "agents"},
				"createAgentSubnet":      map[string]any{"defaultValue": false},
			},
		},
	}

	plan, err := p.buildEmbeddedBYOPlan(src, selection)
	require.NoError(t, err)
	assert.Equal(t, "target-sub", plan.SubscriptionID)
	assert.ElementsMatch(t, []string{"cluster-sub", "target-sub"}, plan.OwningSubscriptions)
	assert.Empty(t, plan.SkippedChecks)

	assert.Equal(t, offlineClusterID, plan.Cluster.ID)
	assert.True(t, plan.Cluster.Supplied)

	assert.Equal(t, suppliedHostingID, plan.Hosting.ID)
	assert.True(t, plan.Hosting.Supplied)

	assert.Empty(t, plan.Storage.ID)
	assert.False(t, plan.Storage.Supplied)
	assert.Equal(t, "/subscriptions/target-sub/resourceGroups/target-rg", plan.Storage.Parent)
	assert.Equal(t, "created by embedded template", plan.Storage.Missing)

	assert.Empty(t, plan.Workload.ID)
	assert.False(t, plan.Workload.Supplied)
	assert.Equal(t, "/subscriptions/target-sub/resourceGroups/target-rg", plan.Workload.Parent)
	assert.Equal(t, "created by embedded template", plan.Workload.Missing)

	assert.Equal(t, offlineVNetID+"/subnets/agents", plan.AgentSubnet.ID)
	assert.True(t, plan.AgentSubnet.Supplied)

	// Missing target scope records SkippedCheck instead of malformed Parent.
	unresolvedProvider := &FoundryProvisioningProvider{}
	unresolvedPlan, err := unresolvedProvider.buildEmbeddedBYOPlan(
		&templateSource{mode: templateModeEmbedded, armTemplate: map[string]any{}},
		selection,
	)
	require.NoError(t, err)
	assert.Empty(t, unresolvedPlan.Storage.Parent)
	require.Len(t, unresolvedPlan.SkippedChecks, 1)
	assert.Equal(t, onboarding.Skipped, unresolvedPlan.SkippedChecks[0].Status)
}

func TestRealBicepSnapshotAutoBoundParamsWithoutDefaults(t *testing.T) {
	t.Run("extractSnapshotLiteralParams synthesizes type-safe placeholders without mutating source", func(t *testing.T) {
		src := &templateSource{
			mode: templateModeBicep,
			armTemplate: map[string]any{
				"parameters": map[string]any{
					"includeAcr":                        map[string]any{"type": "bool", "defaultValue": true},
					"federatedIdentityRoleDefinitionId": map[string]any{"type": "string"},
					"hostingPrincipalId": map[string]any{
						"type":          "string",
						"allowedValues": []any{"11111111-1111-4111-8111-111111111111"},
					},
					"workloadPrincipalId": map[string]any{"type": "string"},
					"kubeletObjectId":     map[string]any{"type": "string"},
					"acrPullPrincipalId":  map[string]any{"type": "string"},
					"byoAksExistingRoleAssignmentKeys": map[string]any{
						"type":      "array",
						"minLength": float64(2),
					},
				},
			},
		}
		staged, skipReason, err := extractSnapshotLiteralParams(src)
		require.NoError(t, err)
		assert.Empty(t, skipReason)
		assert.Nil(t, src.parameters, "source.parameters must not be mutated")
		assert.Equal(t, snapshotPlaceholderRoleDefinition, staged["federatedIdentityRoleDefinitionId"])
		assert.Equal(t, "11111111-1111-4111-8111-111111111111", staged["hostingPrincipalId"])
		assert.Equal(t, snapshotPlaceholderGUID, staged["workloadPrincipalId"])
		assert.Equal(t, snapshotPlaceholderGUID, staged["kubeletObjectId"])
		assert.Equal(t, snapshotPlaceholderGUID, staged["acrPullPrincipalId"])
		assert.Equal(t, []any{"placeholder-0", "placeholder-1"}, staged["byoAksExistingRoleAssignmentKeys"])

		src.parameters = map[string]any{"includeAcr": map[string]any{"value": false}}
		stagedNoACR, _, err := extractSnapshotLiteralParams(src)
		require.NoError(t, err)
		assert.NotContains(t, stagedNoACR, "kubeletObjectId")
		assert.NotContains(t, stagedNoACR, "acrPullPrincipalId")
	})

	t.Run("real bicep snapshot and Deploy succeed without BCP258 and omit unsupplied workloadPrincipalId", func(t *testing.T) {
		tool := testutil.LookupBicep(t)
		t.Setenv("AZD_BICEP_TOOL_PATH", tool)
		t.Setenv(synthesis.BYOAKSEnvVar, "true")

		const (
			targetSubUUID  = "00000000-0000-0000-0000-000000000010"
			clusterSubUUID = "00000000-0000-0000-0000-000000000020"
			tenantUUID     = "00000000-0000-0000-0000-000000000099"
			realClusterID  = "/subscriptions/" + clusterSubUUID +
				"/resourceGroups/aks-rg/providers/Microsoft.ContainerService/managedClusters/aks"
			realStorageID = "/subscriptions/" + targetSubUUID +
				"/resourceGroups/target-rg/providers/Microsoft.Storage/storageAccounts/suppliedstore"
			realHostingID = "/subscriptions/" + targetSubUUID +
				"/resourceGroups/target-rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/supplied-hosting"
		)

		p, fake, _ := suppliedProvider(t, 3)
		p.subID = targetSubUUID
		p.tenantID = tenantUUID
		fake.base.clusterID = realClusterID
		rawYAML := "services:\n  project:\n    host: azure.ai.project\n    monitoring: {enabled: false}\n" +
			"    agentHosting:\n      clusterResourceId: " + realClusterID + "\n" +
			"      storageAccountResourceId: " + realStorageID + "\n" +
			"      hostingManagementIdentityResourceId: " + realHostingID + "\n"
		synthRes, err := synthesis.Synthesize(synthesis.Input{ServiceName: "project", RawAzureYAML: []byte(rawYAML)})
		require.NoError(t, err)
		p.synthResult = synthRes
		fake.selection = synthRes.Hosting
		p.bicepCliInstance = newProvisioningBicepCompiler()

		infraDir := filepath.Join(p.projectPath, "infra")
		require.NoError(t, os.MkdirAll(infraDir, 0o750))
		mainBicep := `targetScope = 'subscription'
param federatedIdentityRoleDefinitionId string
param hostingPrincipalId string
param workloadPrincipalId string
param kubeletObjectId string
param acrPullPrincipalId string
param byoAksExistingRoleAssignmentKeys string[]
param includeAcr bool = true
param monitoringMode string = 'none'
param agentHosting object = {
  enabled: true
  clusterResourceId: '` + realClusterID + `'
  storageAccountResourceId: '` + realStorageID + `'
  hostingManagementIdentityResourceId: '` + realHostingID + `'
}

resource rg 'Microsoft.Resources/resourceGroups@2021-04-01' = {
  name: 'target-rg'
  location: 'westus'
}

module mod 'mod.bicep' = {
  name: 'mod'
  scope: rg
  params: {
    clusterId: string(agentHosting.clusterResourceId)
    storageId: string(agentHosting.storageAccountResourceId)
    hostingId: string(agentHosting.hostingManagementIdentityResourceId)
    roleDefId: federatedIdentityRoleDefinitionId
    hostingPrinc: hostingPrincipalId
    workloadPrinc: workloadPrincipalId
    kubeletPrinc: kubeletObjectId
    acrPrinc: acrPullPrincipalId
    existingKeys: byoAksExistingRoleAssignmentKeys
  }
}

output AZURE_AI_ACCOUNT_NAME string = mod.outputs.accountName
output suppress string = '${includeAcr}${monitoringMode}'
`
		modBicep := `targetScope = 'resourceGroup'
param clusterId string
param storageId string
param hostingId string
param roleDefId string
param hostingPrinc string
param workloadPrinc string
param kubeletPrinc string
param acrPrinc string
param existingKeys string[]

resource workloadMi 'Microsoft.ManagedIdentity/userAssignedIdentities@2023-01-31' = {
  name: 'created-workload-mi'
  location: 'westus'
}

resource grant 'Microsoft.Authorization/roleAssignments@2022-04-01' = {
  name: guid(workloadMi.id, roleDefId)
  scope: workloadMi
  properties: {
    principalId: hostingPrinc
    roleDefinitionId: roleDefId
  }
}

resource acc 'Microsoft.CognitiveServices/accounts@2026-07-15-preview' = {
  name: 'custom-acc'
  location: 'westus'
  kind: 'AIServices'
  sku: { name: 'S0' }
  properties: {
    agentHostingConfigurations: [
      {
        hostingType: 'ManagedCluster'
        name: 'default'
        clusterResourceId: clusterId
        storageAccountResourceId: storageId
        hostingManagementIdentityResourceId: hostingId
        workloadIdentityResourceId: workloadMi.id
      }
    ]
  }
}

output accountName string = acc.name
output used string = '${workloadPrinc}${kubeletPrinc}${acrPrinc}${length(existingKeys)}'
`
		require.NoError(t, os.WriteFile(filepath.Join(infraDir, "main.bicep"), []byte(mainBicep), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(infraDir, "mod.bicep"), []byte(modBicep), 0o600))

		// Verify empty source.parameters (no main.parameters.json) still stages placeholders for real bicep snapshot.
		noParamsSrc, loadErr := loadOnDiskTemplate(t.Context(), p.projectPath, p.bicepCliInstance, map[string]string{})
		require.NoError(t, loadErr)
		require.Empty(t, noParamsSrc.parameters)
		localPlan, prepErr := p.prepareBYOLocal(t.Context(), noParamsSrc)
		require.NoError(t, prepErr)
		require.NotNil(t, localPlan)
		assert.Equal(t, realClusterID, localPlan.plan.Cluster.ID)
		assert.Empty(t, noParamsSrc.parameters, "prepareBYOLocal must not mutate empty source.parameters")

		paramsJSON := `{"parameters":{"includeAcr":{"value":true}}}`
		require.NoError(t, os.WriteFile(filepath.Join(infraDir, "main.parameters.json"), []byte(paramsJSON), 0o600))

		_, err = p.Deploy(t.Context(), func(string) {})
		require.NoError(t, err)
		assert.Equal(t, 1, fake.base.writes)

		expectedRoleDef := "/subscriptions/" + targetSubUUID +
			"/providers/Microsoft.Authorization/roleDefinitions/aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
		assert.Equal(t, map[string]any{"value": expectedRoleDef}, fake.base.parameters["federatedIdentityRoleDefinitionId"])
		assert.Equal(t, map[string]any{"value": suppliedHostingPrincipal}, fake.base.parameters["hostingPrincipalId"])
		assert.Equal(t, map[string]any{"value": offlineKubeletObjectID}, fake.base.parameters["kubeletObjectId"])
		assert.Equal(t, map[string]any{"value": offlineKubeletObjectID}, fake.base.parameters["acrPullPrincipalId"])
		assert.Contains(t, fake.base.parameters, "byoAksExistingRoleAssignmentKeys")
		assert.NotContains(t, fake.base.parameters, "workloadPrincipalId",
			"unsupplied workload identity must not leak snapshot placeholder into deployment parameters")
	})
}

func TestFallbackSnapshotUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name        string
		paramsJSON  string
		snapshotErr error
	}{
		{
			name: "Key Vault reference overriding defaulted parameter",
			paramsJSON: `{"parameters":{"includeAcr":{"value":true},"secretSetting":{"reference":{` +
				`"keyVault":{"id":"/subscriptions/target-sub/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/kv"},` +
				`"secretName":"my-secret"}}}}`,
		},
		{
			name:        "snapshot CLI execution failure",
			paramsJSON:  `{"parameters":{"includeAcr":{"value":true}}}`,
			snapshotErr: errors.New("bicep snapshot unsupported on host"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, scenario := range []struct {
				name      string
				condition any
				enabled   string
			}{
				{name: "active with preview flag off", condition: true, enabled: "false"},
				{name: "active with managed ACR", condition: true, enabled: "true"},
				{name: "inactive", condition: false, enabled: "false"},
				{name: "unresolved", condition: "[reference('runtimeSource').enabled]", enabled: "false"},
			} {
				for _, operation := range []string{"deploy", "preview"} {
					t.Run(scenario.name+"/"+operation, func(t *testing.T) {
						p, fake, src := customTemplateWithoutAgentHosting(t, 0, customBYOProperties(offlineClusterID))
						resources := src.armTemplate["resources"].(map[string]any)
						if operation == "preview" {
							src.armTemplate["resources"] = []any{map[string]any{
								"type":      "Microsoft.Resources/deployments",
								"condition": scenario.condition,
								"properties": map[string]any{"template": map[string]any{
									"resources": resources,
								}},
							}}
						} else {
							resources["customAccount"].(map[string]any)["condition"] = scenario.condition
						}
						definitions := src.armTemplate["parameters"].(map[string]any)
						definitions["secretSetting"] = map[string]any{"type": "securestring", "defaultValue": "placeholder"}
						var params struct{ Parameters map[string]any }
						require.NoError(t, json.Unmarshal([]byte(tc.paramsJSON), &params))
						for k, v := range params.Parameters {
							src.parameters[k] = v
						}
						p.bicepCliInstance = &stubCompiler{snapshotErr: tc.snapshotErr}
						t.Setenv(synthesis.BYOAKSEnvVar, scenario.enabled)

						var err error
						if operation == "preview" {
							_, err = p.Preview(t.Context(), func(string) {})
						} else {
							_, err = p.Deploy(t.Context(), func(string) {})
						}
						if scenario.condition == true {
							if scenario.enabled == "true" {
								require.ErrorContains(t, err, "requires agentHosting.enabled=true")
							} else {
								requireBYOFeatureNotEnabled(t, err)
							}
							assert.Empty(t, fake.requests)
							assert.Zero(t, fake.base.writes+fake.base.previews)
						} else {
							require.NoError(t, err)
							assert.False(t, p.byoHostingEnabled)
							if operation == "preview" {
								assert.Equal(t, 1, fake.base.previews)
								assert.Zero(t, fake.base.writes)
							} else {
								assert.Equal(t, 1, fake.base.writes)
								assert.Zero(t, fake.base.previews)
							}
						}
					})
				}
			}
		})
	}
}
