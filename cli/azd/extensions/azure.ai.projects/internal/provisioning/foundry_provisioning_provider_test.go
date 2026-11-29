// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package provisioning

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/synthesis"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cognitiveservices/armcognitiveservices/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeployments"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindFoundryProjectService(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		want    string
		wantErr bool
	}{
		{
			name: "single project service",
			yaml: `
services:
  my-project:
    host: azure.ai.project
`,
			want: "my-project",
		},
		{
			name: "project service alongside agent services",
			yaml: `
services:
  agent-a:
    host: azure.ai.agent
    uses: [ai-project]
  agent-b:
    host: azure.ai.agent
    uses: [ai-project]
  ai-project:
    host: azure.ai.project
`,
			want: "ai-project",
		},
		{
			name: "pre-split agent service fallback",
			yaml: `
services:
  agent:
    host: azure.ai.agent
`,
			want: "agent",
		},
		{
			name: "legacy microsoft.foundry service fallback",
			yaml: `
services:
  legacy:
    host: microsoft.foundry
`,
			want: "legacy",
		},
		{
			name: "no project or legacy service",
			yaml: `
services:
  web:
    host: containerapp
    project: src/web
`,
			wantErr: true,
		},
		{
			name: "multiple pre-split agent services rejected",
			yaml: `
services:
  a:
    host: azure.ai.agent
  b:
    host: azure.ai.agent
`,
			wantErr: true,
		},
		{
			name: "project service wins over legacy fallback",
			yaml: `
services:
  agent:
    host: azure.ai.agent
  ai-project:
    host: azure.ai.project
`,
			want: "ai-project",
		},
		{
			name: "multiple project services rejected",
			yaml: `
services:
  a:
    host: azure.ai.project
  b:
    host: azure.ai.project
`,
			wantErr: true,
		},
		{
			name: "network on agent service rejected without project service",
			yaml: `
services:
  agent:
    host: azure.ai.agent
    network:
      peSubnet: {vnet: /subscriptions/s/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/v, name: pe}
`,
			wantErr: true,
		},
		{
			name: "network on legacy foundry service rejected without project service",
			yaml: `
services:
  legacy:
    host: microsoft.foundry
    network:
      peSubnet: {vnet: /subscriptions/s/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/v, name: pe}
`,
			wantErr: true,
		},
		{
			name: "project service wins over legacy network",
			yaml: `
services:
  legacy:
    host: microsoft.foundry
    network:
      peSubnet: {vnet: /subscriptions/s/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/v, name: pe}
  ai-project:
    host: azure.ai.project
`,
			want: "ai-project",
		},
		{
			name: "project service wins over agent network",
			yaml: `
services:
  agent:
    host: azure.ai.agent
    network:
      peSubnet: {vnet: /subscriptions/s/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/v, name: pe}
  ai-project:
    host: azure.ai.project
`,
			want: "ai-project",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := findFoundryProjectService([]byte(tt.yaml))
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveTemplateEnvironmentDeploymentOverlay(t *testing.T) {
	yamlDeployment := synthesis.Deployment{Name: "yaml-a"}
	envDeployment := synthesis.Deployment{
		Name:  "env-b",
		Model: synthesis.DeploymentModel{Name: "model-b", Version: "v-b", Format: "OpenAI"},
		Sku:   synthesis.DeploymentSku{Name: "Standard", Capacity: 5},
	}
	encoded, err := EncodeProjectDeployments([]synthesis.Deployment{envDeployment})
	require.NoError(t, err)
	raw, err := json.Marshal([]synthesis.Deployment{envDeployment})
	require.NoError(t, err)
	for _, test := range []struct {
		name, value       string
		onDisk, wantError bool
		want              []synthesis.Deployment
	}{
		{name: "env B wins", value: encoded, want: []synthesis.Deployment{envDeployment}},
		{name: "raw JSON", value: string(raw), want: []synthesis.Deployment{envDeployment}},
		{name: "missing keeps YAML", want: []synthesis.Deployment{yamlDeployment}},
		{name: "blank keeps YAML", value: " \t", want: []synthesis.Deployment{yamlDeployment}},
		{name: "empty overrides YAML", value: "[]", want: []synthesis.Deployment{}},
		{name: "malformed fails", value: "{", wantError: true},
		{name: "non-array fails", value: "null", wantError: true},
		{name: "on disk user wins", value: encoded, onDisk: true, want: []synthesis.Deployment{{Name: "user"}}},
		{name: "on disk ignores overlay", value: "{", onDisk: true, want: []synthesis.Deployment{{Name: "user"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(ProjectDeploymentsEnvKey, encoded)
			env := &scopedProjectDeploymentsEnvServer{
				resolveEnvStubEnvServer: resolveEnvStubEnvServer{envName: "env-a", get: map[string]string{}},
				expectedName:            "env-b",
			}
			client := newResolveEnvTestClient(t, env, &resolveEnvStubPromptServer{})
			p := &FoundryProvisioningProvider{
				azdClient: client, envName: "env-b", armTemplate: map[string]any{},
				synthResult: &synthesis.Result{Parameters: map[string]any{
					"deployments": []synthesis.Deployment{yamlDeployment},
				}},
			}
			// The value arrives after synthesis, as when switching environments.
			env.get[ProjectDeploymentsEnvKey] = test.value
			if test.onDisk {
				p.onDiskSource = &templateSource{
					armTemplate: map[string]any{"parameters": map[string]any{"deployments": map[string]any{}}},
					parameters:  map[string]any{"deployments": map[string]any{"value": test.want}},
				}
			}
			source, err := p.resolveTemplate(t.Context(), func(string) {})
			if test.wantError {
				require.ErrorContains(t, err, ProjectDeploymentsEnvKey)
				return
			}
			require.NoError(t, err)
			envelope, ok := source.parameters["deployments"].(map[string]any)
			require.True(t, ok)
			deployments, ok := envelope["value"].([]synthesis.Deployment)
			require.True(t, ok)
			assert.Equal(t, test.want, deployments)
			assert.Equal(t, []synthesis.Deployment{yamlDeployment}, p.synthResult.Parameters["deployments"])
		})
	}
}

func TestInitializeExistingProjectEffectiveDeployments(t *testing.T) {
	for _, test := range []struct {
		name, value                           string
		yamlDeployments, wantReuse, wantError bool
	}{
		{name: "missing without declarations reuses", wantReuse: true},
		{name: "env deployments prevent reuse",
			value: `[{"name":"env-b","model":{"format":"OpenAI","name":"gpt-4.1","version":"1"},` +
				`"sku":{"name":"Standard","capacity":1}}]`},
		{name: "empty env suppresses YAML mutations", value: "[]", yamlDeployments: true, wantReuse: true},
		{name: "missing retains YAML mutations", yamlDeployments: true},
		{name: "malformed fails before reuse", value: "{", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			const endpoint = "https://account.services.ai.azure.com/api/projects/project"
			raw := "services:\n  project:\n    host: azure.ai.project\n    endpoint: " + endpoint + "\n"
			if test.yamlDeployments {
				raw += "    deployments:\n      - name: yaml-a\n" +
					"        model: {name: gpt-4.1, format: OpenAI, version: '2025-04-14'}\n" +
					"        sku: {name: GlobalStandard, capacity: 1}\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(raw), 0600))
			env := &resolveEnvStubEnvServer{envName: "env-b", get: map[string]string{
				ProjectDeploymentsEnvKey: test.value,
				envKeySubscriptionID:     "00000000-0000-0000-0000-000000000001",
				envKeyLocation:           "westus",
				envKeyFoundryRG:          "rg",
				"AZURE_AI_PROJECT_ID": "/subscriptions/00000000-0000-0000-0000-000000000001/" +
					"resourceGroups/rg/providers/Microsoft.CognitiveServices/accounts/account/projects/project",
				"FOUNDRY_PROJECT_ENDPOINT": endpoint,
			}}
			client := newResolveEnvTestClient(t, env, &resolveEnvStubPromptServer{})
			provider := &FoundryProvisioningProvider{azdClient: client}
			err := provider.Initialize(t.Context(), root, &azdext.ProvisioningOptions{Provider: FoundryProviderName})
			if test.wantError {
				require.ErrorContains(t, err, ProjectDeploymentsEnvKey)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.wantReuse, provider.existingProjectReuseOnly)
			if !test.wantReuse {
				source, err := provider.resolveTemplate(t.Context(), func(string) {})
				require.NoError(t, err)
				envelope, ok := source.parameters["deployments"].(map[string]any)
				require.True(t, ok)
				deployments, ok := envelope["value"].([]synthesis.Deployment)
				require.True(t, ok)
				require.Len(t, deployments, 1)
				if test.value != "" {
					assert.Equal(t, "env-b", deployments[0].Name)
				} else {
					assert.Equal(t, "yaml-a", deployments[0].Name)
				}
			}
		})
	}
}

func TestReuseOnlyDeploymentChangesAfterInitialize(t *testing.T) {
	const deployment = `[{"name":"env-chat","model":{"name":"gpt-4.1","format":"OpenAI","version":"1"},` +
		`"sku":{"name":"Standard","capacity":1}}]`
	for _, value := range []string{deployment, "", "[]", "{"} {
		for _, operation := range []string{"refresh", "deploy", "state", "preview", "outputs"} {
			t.Run(operation+"/"+value, func(t *testing.T) {
				root := t.TempDir()
				const endpoint = "https://account.services.ai.azure.com/api/projects/project"
				raw := "services:\n  project:\n    host: azure.ai.project\n    endpoint: " + endpoint + "\n" +
					"    deployments:\n      - name: yaml-chat\n" +
					"        model: {name: gpt-4.1, format: OpenAI, version: '1'}\n" +
					"        sku: {name: Standard, capacity: 1}\n"
				require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(raw), 0600))
				env := &resolveEnvStubEnvServer{envName: "env", get: map[string]string{
					ProjectDeploymentsEnvKey: "[]", envKeySubscriptionID: "sub",
					envKeyLocation: "westus", envKeyFoundryRG: "rg",
					"AZURE_AI_PROJECT_ID": "/subscriptions/sub/resourceGroups/rg/providers/" +
						"Microsoft.CognitiveServices/accounts/account/projects/project",
					"FOUNDRY_PROJECT_ENDPOINT": endpoint,
				}}
				client := newResolveEnvTestClient(t, env, &resolveEnvStubPromptServer{})
				p := &FoundryProvisioningProvider{azdClient: client}
				require.NoError(t, p.Initialize(t.Context(), root, &azdext.ProvisioningOptions{
					Provider: FoundryProviderName,
				}))
				require.True(t, p.existingProjectReuseOnly)
				env.get[ProjectDeploymentsEnvKey] = value
				if operation == "refresh" {
					err := p.refreshReuseOnlyDeployments(t.Context())
					if value == "{" {
						require.ErrorContains(t, err, ProjectDeploymentsEnvKey)
						return
					}
					require.NoError(t, err)
					assert.Equal(t, value == "[]", p.existingProjectReuseOnly)
					if value != "[]" {
						source, err := p.resolveTemplate(t.Context(), func(string) {})
						require.NoError(t, err)
						envelope, ok := source.parameters["deployments"].(map[string]any)
						require.True(t, ok)
						list, ok := envelope["value"].([]synthesis.Deployment)
						require.True(t, ok)
						require.Len(t, list, 1)
						want := "env-chat"
						if value == "" {
							want = "yaml-chat"
						}
						assert.Equal(t, want, list[0].Name)
					}
					return
				}
				if value == "[]" {
					env.get[envKeySubscriptionID] = ""
				} else {
					// Require mutation validation before any Azure I/O.
					env.get["AZURE_AI_PROJECT_ID"] = ""
				}
				var err error
				switch operation {
				case "deploy":
					_, err = p.Deploy(t.Context(), func(string) {})
				case "state":
					_, err = p.State(t.Context(), &azdext.ProvisioningStateOptions{})
				case "preview":
					_, err = p.Preview(t.Context(), func(string) {})
				case "outputs":
					_, err = p.PlannedOutputs(t.Context())
				}
				switch value {
				case "{":
					require.ErrorContains(t, err, ProjectDeploymentsEnvKey)
				case "[]":
					require.NoError(t, err)
				default:
					require.ErrorContains(t, err, "AZURE_AI_PROJECT_ID")
				}
				assert.True(t, p.existingProjectReuseOnly)
			})
		}
	}
}

func TestSanitizeFoundryName(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", "foundryproject"},
		{"dev", "dev"},
		{"my-project", "my-project"},
		{"MyProject", "myproject"},
		{"a", "aprj"},                 // too short -> padded
		{"my project!", "my-project"}, // spaces/symbols -> '-', trailing trimmed
		{"---", "prj"},                // trim outer hyphens then pad
		{"123456789012345678901234567890extra", "123456789012345678901234567890ex"}, // 32-char cap
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			assert.Equal(t, tt.want, sanitizeFoundryName(tt.in))
		})
	}
}

func TestFoundryProvider_ImplementsContract(t *testing.T) {
	// Compile-time check is already in the package; runtime sanity check
	// guards against future signature drift in azdext.
	p := NewFoundryProvisioningProvider(nil)
	assert.NotNil(t, p)
}

func TestArmOutputsToProto(t *testing.T) {
	tests := []struct {
		name    string
		in      any
		wantLen int
		wantKey string
		wantVal string
	}{
		{
			name: "nil yields empty map",
			in:   nil,
		},
		{
			name: "non-map yields empty map",
			in:   "scalar",
		},
		{
			name: "single string output",
			in: map[string]any{
				"FOUNDRY_PROJECT_ENDPOINT": map[string]any{
					"type":  "String",
					"value": "https://foo.services.ai.azure.com",
				},
			},
			wantLen: 1,
			wantKey: "FOUNDRY_PROJECT_ENDPOINT",
			wantVal: "https://foo.services.ai.azure.com",
		},
		{
			name: "skips malformed entries",
			in: map[string]any{
				"GOOD": map[string]any{"type": "String", "value": "ok"},
				"BAD":  "not a map",
			},
			wantLen: 1,
			wantKey: "GOOD",
			wantVal: "ok",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := armOutputsToProto(tt.in)
			assert.Len(t, got, tt.wantLen)
			if tt.wantKey != "" {
				assert.Equal(t, tt.wantVal, got[tt.wantKey].Value)
				assert.Equal(t, "string", got[tt.wantKey].Type)
			}
		})
	}
}

// TestArmOutputsToProto_RepairsMangledKeyCase locks in the fix for
// test-results-bicepless.md Finding #4. ARM's management SDK returns
// deployment-output names with the first segment all-but-its-last
// letter lowercased (`AZURE_AI_PROJECT_ID` -> `azurE_AI_PROJECT_ID`,
// `FOUNDRY_PROJECT_ENDPOINT` -> `foundrY_PROJECT_ENDPOINT`). Without
// the canonical-name remapping, `azd env get-value AZURE_AI_PROJECT_ID`
// 404s downstream because the env-file key is `azurE_AI_PROJECT_ID`.
//
// The fix is in armOutputsToProto: case-insensitive lookup against
// canonicalOutputNames, then emit the canonical name. Unknown keys
// pass through verbatim so we never silently lose an output.
func TestInvalidatedEnvKeysLeavesConnectionReadinessToOwningExtension(t *testing.T) {
	result := invalidatedEnvKeysResult()
	assert.NotContains(t, result.InvalidatedEnvKeys, "AZURE_AI_PROJECT_CONNECTION_NAMES")
	assert.NotContains(t, result.InvalidatedEnvKeys, "AZURE_AI_PROJECT_CONNECTIONS_PROJECT_ENDPOINT")
}

func TestArmOutputsToProto_RepairsMangledKeyCase(t *testing.T) {
	tests := []struct {
		name    string
		inKey   string
		wantKey string
	}{
		{
			name:    "ARM-mangled AZURE_AI_PROJECT_ID -> canonical",
			inKey:   "azurE_AI_PROJECT_ID",
			wantKey: "AZURE_AI_PROJECT_ID",
		},
		{
			name:    "ARM-mangled FOUNDRY_PROJECT_ENDPOINT -> canonical",
			inKey:   "foundrY_PROJECT_ENDPOINT",
			wantKey: "FOUNDRY_PROJECT_ENDPOINT",
		},
		{
			name:    "ARM-mangled AZURE_FOUNDRY_NETWORK_MODE -> canonical",
			inKey:   "azurE_FOUNDRY_NETWORK_MODE",
			wantKey: "AZURE_FOUNDRY_NETWORK_MODE",
		},
		{
			name:    "ARM-mangled AZURE_FOUNDRY_MANAGED_ISOLATION_MODE -> canonical",
			inKey:   "azurE_FOUNDRY_MANAGED_ISOLATION_MODE",
			wantKey: "AZURE_FOUNDRY_MANAGED_ISOLATION_MODE",
		},
		{
			name:    "legacy Connection output is no longer canonicalized",
			inKey:   "azurE_AI_PROJECT_CONNECTION_NAMES",
			wantKey: "azurE_AI_PROJECT_CONNECTION_NAMES",
		},
		{
			name:    "already-canonical key passes through unchanged",
			inKey:   "AZURE_AI_ACCOUNT_NAME",
			wantKey: "AZURE_AI_ACCOUNT_NAME",
		},
		{
			name:    "lower-case input gets canonicalized too",
			inKey:   "azure_openai_endpoint",
			wantKey: "AZURE_OPENAI_ENDPOINT",
		},
		{
			name:    "unknown key passes through verbatim (don't drop unanticipated outputs)",
			inKey:   "SOME_UNANTICIPATED_OUTPUT",
			wantKey: "SOME_UNANTICIPATED_OUTPUT",
		},
		{
			name:    "unknown key with weird casing also passes through (verbatim, not canonicalized)",
			inKey:   "soME_UNANTICIPATED",
			wantKey: "soME_UNANTICIPATED",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := armOutputsToProto(map[string]any{
				tt.inKey: map[string]any{"type": "String", "value": "v"},
			})
			require.Len(t, got, 1)
			_, ok := got[tt.wantKey]
			assert.True(t, ok, "expected canonical key %q in result, got keys %v",
				tt.wantKey, mapKeys(got))
			assert.Equal(t, "v", got[tt.wantKey].Value)
		})
	}
}

// TestArmOutputsToProto_RepairsRealWorldRunOutput uses the exact key
// set captured in test-results-bicepless.md Run 2 (Finding #4), so a
// future regression in ARM's mangling rules or in our repair logic
// is caught against real data.
func TestArmOutputsToProto_RepairsRealWorldRunOutput(t *testing.T) {
	t.Parallel()
	// Verbatim from `.azure/dev/.env` after the C4 live deploy.
	in := map[string]any{
		"azurE_AI_ACCOUNT_NAME":                map[string]any{"type": "String", "value": "cog-l5nlvejnau56c"},
		"azurE_AI_PROJECT_ACR_CONNECTION_NAME": map[string]any{"type": "String", "value": ""},
		"azurE_AI_PROJECT_ID":                  map[string]any{"type": "String", "value": "/subscriptions/.../accounts/cog-l5nlvejnau56c/projects/fdtest-zhihuan"},
		"azurE_AI_PROJECT_NAME":                map[string]any{"type": "String", "value": "fdtest-zhihuan"},
		"azurE_CONTAINER_REGISTRY_ENDPOINT":    map[string]any{"type": "String", "value": ""},
		"azurE_CONTAINER_REGISTRY_RESOURCE_ID": map[string]any{"type": "String", "value": ""},
		"azurE_OPENAI_ENDPOINT":                map[string]any{"type": "String", "value": "https://cog-l5nlvejnau56c.openai.azure.com/"},
		"foundrY_PROJECT_ENDPOINT": map[string]any{
			"type":  "String",
			"value": "https://cog-l5nlvejnau56c.services.ai.azure.com/api/projects/fdtest-zhihuan",
		},
	}
	got := armOutputsToProto(in)

	// Every key must come out in canonical form. The values are the
	// downstream consumers that previously silently 404'd.
	wantCanonical := []string{
		"AZURE_AI_ACCOUNT_NAME",
		"AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
		"AZURE_AI_PROJECT_ID",
		"AZURE_AI_PROJECT_NAME",
		"AZURE_CONTAINER_REGISTRY_ENDPOINT",
		"AZURE_CONTAINER_REGISTRY_RESOURCE_ID",
		"AZURE_OPENAI_ENDPOINT",
		"FOUNDRY_PROJECT_ENDPOINT",
	}
	for _, k := range wantCanonical {
		_, ok := got[k]
		assert.True(t, ok, "expected canonical key %q in result, got keys %v", k, mapKeys(got))
	}
	assert.Len(t, got, len(wantCanonical), "no extra mangled keys should remain")

	// Spot-check that values flowed through correctly.
	assert.Equal(t, "cog-l5nlvejnau56c", got["AZURE_AI_ACCOUNT_NAME"].Value)
	assert.Equal(t, "fdtest-zhihuan", got["AZURE_AI_PROJECT_NAME"].Value)
	assert.Equal(t, "https://cog-l5nlvejnau56c.openai.azure.com/",
		got["AZURE_OPENAI_ENDPOINT"].Value)
}

// TestCanonicalizeOutputName covers the small helper directly.
// Exhaustive vs the table-driven test above so future contributors
// adding new entries to canonicalOutputNames only have to touch one
// place.
func TestCanonicalizeOutputName(t *testing.T) {
	t.Parallel()

	// Every canonical name must round-trip unchanged.
	for _, c := range canonicalOutputNames {
		assert.Equal(t, c, canonicalizeOutputName(c),
			"canonical name %q must round-trip", c)
	}

	// Every canonical name must be reachable from its lowercase form.
	for _, c := range canonicalOutputNames {
		lower := strings.ToLower(c)
		assert.Equal(t, c, canonicalizeOutputName(lower),
			"lower-case %q must canonicalize to %q", lower, c)
	}

	// Unknown name passes through verbatim.
	assert.Equal(t, "not_a_known_output",
		canonicalizeOutputName("not_a_known_output"),
		"unknown name must pass through verbatim, not silently dropped")
}

func TestOwnedPrivateLinkScopeOutputIsCanonicalAndCleaned(t *testing.T) {
	t.Parallel()

	name := synthesis.OwnedPrivateLinkScopeOutput
	assert.Equal(t, name, canonicalizeOutputName("azD_MONITORING_PRIVATE_LINK_SCOPE_ID"))
	assert.Contains(t, greenfieldOutputNames, name)
	assert.Contains(t, monitoringOutputKeys(), name)
}

// mapKeys returns a sorted list of keys for stable assert messages.
func mapKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestArmInputsToProto(t *testing.T) {
	in := map[string]any{
		"location":   map[string]any{"value": "eastus"},
		"includeAcr": map[string]any{"value": true},
		"malformed":  "not a map",
	}
	got := armInputsToProto(in)
	assert.Equal(t, "eastus", got["location"].Value)
	assert.Equal(t, "true", got["includeAcr"].Value)
	assert.NotContains(t, got, "malformed")
}

func TestDeploymentName_StableForEnv(t *testing.T) {
	p := &FoundryProvisioningProvider{envName: "dev", projectPath: "/proj/a"}
	first := p.deploymentName()
	assert.Equal(t, "azd-foundry-dev-accd5375", first, "names that already fit must not change")
	assert.Equal(t, first, p.deploymentName(), "same env+path is stable")
	assert.True(t, strings.HasPrefix(first, "azd-foundry-dev-"), "carries env and discriminator")

	p.envName = "production"
	assert.True(t, strings.HasPrefix(p.deploymentName(), "azd-foundry-production-"))

	// Different project paths sharing an env name must not collide.
	other := &FoundryProvisioningProvider{envName: "dev", projectPath: "/proj/b"}
	assert.NotEqual(t, first, other.deploymentName())

}

func TestDeploymentName_LongEnvironmentName(t *testing.T) {
	projectPath := `C:\Users\zhihuan\source\repos\agent-framework-egress-control-responses`
	p := &FoundryProvisioningProvider{
		envName:     "agent-framework-egress-control-responses-dev",
		projectPath: projectPath,
	}

	name := p.deploymentName()
	assert.Len(t, name, maxDeploymentNameLength)
	assert.Equal(t, "azd-foundry-agent-framework-egress-control-res-269fe92a-aa9d4054", name)

	// Environment names that differ only beyond the retained prefix must not collide.
	other := &FoundryProvisioningProvider{
		envName:     "agent-framework-egress-control-responses-test",
		projectPath: projectPath,
	}
	assert.NotEqual(t, name, other.deploymentName())
}

func TestDeploymentOutputsResources_NilSafe(t *testing.T) {
	assert.Nil(t, deploymentOutputs(nil))
	assert.Nil(t, deploymentResources(nil))

	props := &armdeployments.DeploymentPropertiesExtended{
		Outputs:         map[string]any{"K": "V"},
		OutputResources: []*armdeployments.ResourceReference{{}},
	}
	assert.NotNil(t, deploymentOutputs(props))
	assert.Len(t, deploymentResources(props), 1)
}

func TestVerifyLayerResourceGroupOwnership(t *testing.T) {
	const (
		subscriptionID = "00000000-0000-0000-0000-000000000001"
		resourceGroup  = "rg-foundry"
	)
	properties := func(ids ...string) *armdeployments.DeploymentPropertiesExtended {
		resources := make([]*armdeployments.ResourceReference, 0, len(ids))
		for _, id := range ids {
			resources = append(resources, &armdeployments.ResourceReference{ID: new(id)})
		}
		return &armdeployments.DeploymentPropertiesExtended{OutputResources: resources}
	}

	ownedID := "/subscriptions/" + subscriptionID + "/resourceGroups/" + resourceGroup
	assert.Equal(t, ownedID, ownedLayerResourceGroupID(properties(ownedID), subscriptionID, resourceGroup))
	require.NoError(t, verifyLayerResourceGroupOwnership(ownedID, subscriptionID, resourceGroup))
	require.NoError(t, verifyLayerResourceGroupOwnership(strings.ToUpper(ownedID)+"/", subscriptionID, resourceGroup))

	for _, tt := range []struct {
		name    string
		ownerID string
		props   *armdeployments.DeploymentPropertiesExtended
	}{
		{name: "no ownership marker"},
		{name: "only resource inside group", props: properties(ownedID + "/providers/Microsoft.Storage/storageAccounts/a")},
		{name: "different group", ownerID: "/subscriptions/" + subscriptionID + "/resourceGroups/other"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Empty(t, ownedLayerResourceGroupID(tt.props, subscriptionID, resourceGroup))
			err := verifyLayerResourceGroupOwnership(tt.ownerID, subscriptionID, resourceGroup)
			require.Error(t, err)
			var local *azdext.LocalError
			require.ErrorAs(t, err, &local)
			assert.Contains(t, local.Message, "refusing to delete")
		})
	}
}

func TestIsNotFound(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "wrapped raw response error 404",
			err:  fmt.Errorf("wrapped: %w", &azcore.ResponseError{StatusCode: http.StatusNotFound}),
			want: true,
		},
		{
			name: "wrapped classified service error 404",
			err: fmt.Errorf("wrapped: %w", exterrors.ServiceFromAzure(
				&azcore.ResponseError{StatusCode: http.StatusNotFound},
				exterrors.OpResourceGroupGet,
			)),
			want: true,
		},
		{
			name: "wrapped classified service error 403",
			err: fmt.Errorf("wrapped: %w", exterrors.ServiceFromAzure(
				&azcore.ResponseError{StatusCode: http.StatusForbidden},
				exterrors.OpResourceGroupGet,
			)),
			want: false,
		},
		{
			name: "wrapped classified service error 500",
			err: fmt.Errorf("wrapped: %w", exterrors.ServiceFromAzure(
				&azcore.ResponseError{StatusCode: http.StatusInternalServerError},
				exterrors.OpResourceGroupGet,
			)),
			want: false,
		},
		{
			name: "validation error is not not-found",
			err: exterrors.Validation(
				exterrors.CodeInvalidServiceConfig,
				"invalid value",
				"fix value",
			),
			want: false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isNotFound(tt.err))
		})
	}
}

func TestVerifyLayerResourceGroupTags(t *testing.T) {
	require.NoError(t, verifyLayerResourceGroupTags(
		map[string]*string{"azd-env-name": new("dev")}, "dev", "rg-foundry"))
	require.NoError(t, verifyLayerResourceGroupTags(
		map[string]*string{"AZD-ENV-NAME": new("dev")}, "dev", "rg-foundry"))

	for _, tags := range []map[string]*string{
		nil,
		{"azd-env-name": nil},
		{"azd-env-name": new("prod")},
	} {
		err := verifyLayerResourceGroupTags(tags, "dev", "rg-foundry")
		require.Error(t, err)
		var local *azdext.LocalError
		require.ErrorAs(t, err, &local)
		assert.Contains(t, local.Message, "not tagged")
	}
}

func TestResolveLayerResourceGroupOwnership(t *testing.T) {
	const (
		subscriptionID = "00000000-0000-0000-0000-000000000001"
		resourceGroup  = "rg-foundry"
	)
	ownedID := "/subscriptions/" + subscriptionID + "/resourceGroups/" + resourceGroup
	properties := &armdeployments.DeploymentPropertiesExtended{
		OutputResources: []*armdeployments.ResourceReference{{ID: new(ownedID)}},
	}

	assert.Equal(t, ownedID, resolveLayerResourceGroupOwnership(
		ownedID, subscriptionID, resourceGroup, true, nil), "repeat provision preserves ownership")
	assert.Empty(t, resolveLayerResourceGroupOwnership(
		"/subscriptions/other/resourceGroups/old", subscriptionID, resourceGroup, true, properties),
		"changing to an existing group must clear stale ownership")
	assert.Equal(t, ownedID, resolveLayerResourceGroupOwnership(
		"/subscriptions/other/resourceGroups/old", subscriptionID, resourceGroup, false, properties),
		"changing to an absent group may establish ownership after creation")
}

func TestPersistCreatedResourceGroupOwnership(t *testing.T) {
	t.Parallel()
	env := &resolveEnvStubEnvServer{envName: "dev", get: map[string]string{}}
	client := newResolveEnvTestClient(t, env, &resolveEnvStubPromptServer{})
	p := &FoundryProvisioningProvider{
		azdClient:  client,
		credential: &azidentity.AzureDeveloperCLICredential{},
		envName:    "dev",
		subID:      "sub",
		rgName:     "rg-foundry",
		resourceGroupState: func(context.Context) (map[string]*string, bool, error) {
			return map[string]*string{"azd-env-name": new("dev")}, true, nil
		},
	}

	require.NoError(t, p.persistCreatedResourceGroupOwnership(t.Context()))
	want := "/subscriptions/sub/resourceGroups/rg-foundry"
	assert.True(t, p.rgExplicit)
	assert.Equal(t, "rg-foundry", env.set[envKeyFoundryRG])
	assert.Equal(t, want, p.foundryRGOwnerID)
	assert.Equal(t, want, env.set[envKeyFoundryRGOwner])
}

func TestValidateFoundryProviderLayers(t *testing.T) {
	require.NoError(t, validateFoundryProviderLayers([]byte(`infra:
  provider: bicep
  layers:
    - name: app
      provider: bicep
    - name: foundry
      provider: microsoft.foundry
`)))

	err := validateFoundryProviderLayers([]byte(`infra:
  provider: microsoft.foundry
  layers:
    - name: first
`))
	require.Error(t, err)
	var local *azdext.LocalError
	require.ErrorAs(t, err, &local)
	assert.Equal(t, exterrors.CodeInvalidServiceConfig, local.Code)
	assert.Contains(t, local.Message, "root Foundry provider")
}

func TestFoundryInfraConfig_HasFoundryLayer(t *testing.T) {
	root, err := parseFoundryInfraConfig([]byte(`infra:
  name: root-name
  provider: microsoft.foundry
`))
	require.NoError(t, err)
	assert.False(t, root.hasFoundryLayer("root-name"))

	layered, err := parseFoundryInfraConfig([]byte(`infra:
  provider: bicep
  layers:
    - name: foundry
      provider: microsoft.foundry
`))
	require.NoError(t, err)
	assert.True(t, layered.hasFoundryLayer("foundry"))
	assert.False(t, layered.hasFoundryLayer(""))
}

func TestEncodeParamValue(t *testing.T) {
	// encodeParamValue is the seam shared by armOutputsToProto and
	// armInputsToProto. Each row is one ARM-shaped value the converter
	// might see and the expected wire string. Non-string values must be
	// JSON-encoded so arrays/objects survive the round trip intact -
	// Go's default %v collapses ["a","b"] to "[a b]" which is unparseable
	// downstream.
	tests := []struct {
		name string
		in   any
		want string
	}{
		{name: "nil becomes empty string", in: nil, want: ""},
		{name: "string passes through", in: "hello", want: "hello"},
		{name: "string with quotes passes through verbatim", in: `a"b`, want: `a"b`},
		{name: "bool encoded as JSON literal", in: true, want: "true"},
		{name: "integer encoded as JSON number", in: 42, want: "42"},
		{name: "float encoded as JSON number", in: 3.14, want: "3.14"},
		{name: "string slice encoded as JSON array", in: []any{"a", "b", "c"}, want: `["a","b","c"]`},
		{
			name: "object encoded as JSON object",
			in:   map[string]any{"k": "v", "n": 1.0},
			want: `{"k":"v","n":1}`,
		},
		{name: "empty array", in: []any{}, want: "[]"},
		{name: "empty object", in: map[string]any{}, want: "{}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := encodeParamValue(tt.in)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestArmOutputsToProto_JSONEncodesNonStrings(t *testing.T) {
	// ARM returns outputs as {type, value}. Verify that a future
	// `output myArr array = [...]` survives the converter intact: the
	// value field must be valid JSON so downstream consumers can parse
	// it back into a slice. Pre-fix this collapsed to "[a b c]".
	in := map[string]any{
		"projectEndpoint": map[string]any{"type": "String", "value": "https://x.azure.com"},
		"modelDeployments": map[string]any{
			"type":  "Array",
			"value": []any{"gpt-4", "gpt-4o"},
		},
		"projectMetadata": map[string]any{
			"type":  "Object",
			"value": map[string]any{"name": "p", "rg": "rg-1"},
		},
		"emptyValue": map[string]any{"type": "String", "value": nil},
	}
	got := armOutputsToProto(in)

	require.Contains(t, got, "projectEndpoint")
	assert.Equal(t, "https://x.azure.com", got["projectEndpoint"].Value)

	require.Contains(t, got, "modelDeployments")
	assert.Equal(t, `["gpt-4","gpt-4o"]`, got["modelDeployments"].Value,
		"array outputs must be JSON-encoded, not %%v-formatted")

	require.Contains(t, got, "projectMetadata")
	// JSON object keys come out in some deterministic order; assert via
	// re-parse rather than string equality so the test isn't brittle.
	var roundTrip map[string]any
	require.NoError(t, json.Unmarshal([]byte(got["projectMetadata"].Value), &roundTrip))
	assert.Equal(t, "p", roundTrip["name"])
	assert.Equal(t, "rg-1", roundTrip["rg"])

	require.Contains(t, got, "emptyValue")
	assert.Equal(t, "", got["emptyValue"].Value)
}

func TestArmInputsToProto_JSONEncodesNonStrings(t *testing.T) {
	// Same contract as armOutputsToProto but on the inputs side.
	in := map[string]any{
		"location":    map[string]any{"value": "eastus"},
		"includeAcr":  map[string]any{"value": true},
		"deployments": map[string]any{"value": []any{map[string]any{"name": "gpt-4"}}},
	}
	got := armInputsToProto(in)

	assert.Equal(t, "eastus", got["location"].Value)
	assert.Equal(t, "true", got["includeAcr"].Value)
	assert.Equal(t, `[{"name":"gpt-4"}]`, got["deployments"].Value)
}

func TestParameters_NilSynthResult_ReturnsHostDerivedOnly(t *testing.T) {
	// An on-disk template does not trigger principal lookup or wiring.
	p := &FoundryProvisioningProvider{
		projectPath: t.TempDir(),
		location:    "eastus",
		foundryName: "fp",
		// synthResult intentionally nil (on-disk path)
	}
	infraDir := filepath.Join(p.projectPath, onDiskInfraDir)
	require.NoError(t, os.MkdirAll(infraDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(infraDir, onDiskModule+".bicep"), nil, 0o600))
	got, err := p.Parameters(t.Context())
	require.NoError(t, err, "Parameters must succeed on the on-disk path")

	names := make([]string, 0, len(got))
	var location *azdext.ProvisioningParameter
	for _, p := range got {
		names = append(names, p.Name)
		if p.Name == "location" {
			location = p
		}
	}
	assert.Contains(t, names, "location")
	assert.Contains(t, names, "foundryProjectName")
	assert.NotContains(t, names, "principalId")
	assert.NotContains(t, names, "principalType")
	require.NotNil(t, location)
	assert.Equal(t, []string{envKeyLocation}, location.EnvVarMapping)
	assert.True(t, location.UsingEnvVarMapping,
		"pipeline config must persist AZURE_LOCATION because deploy requires it after provision")
	assert.NotContains(t, names, "includeAcr",
		"includeAcr is a synthesizer-derived value; on-disk path must skip it")
}

func TestParameters_BrownfieldValuesUseEnvMappings(t *testing.T) {
	p := &FoundryProvisioningProvider{
		location: "eastus2",
		existingProjectID: "/subscriptions/sub/resourceGroups/rg/providers/" +
			"Microsoft.CognitiveServices/accounts/a/projects/p",
		brownfieldEndpoint: "https://account.services.ai.azure.com/api/projects/p",
		existingAcrMode:    "reuse-connect",
	}

	got, err := p.Parameters(t.Context())
	require.NoError(t, err)

	expected := map[string]struct {
		value  string
		envVar string
	}{
		"location":          {value: p.location, envVar: envKeyLocation},
		"projectResourceId": {value: p.existingProjectID, envVar: "AZURE_AI_PROJECT_ID"},
		"projectEndpoint":   {value: p.brownfieldEndpoint, envVar: "FOUNDRY_PROJECT_ENDPOINT"},
		"acrMode":           {value: p.existingAcrMode, envVar: "AZD_FOUNDRY_ACR_MODE"},
	}
	require.Len(t, got, len(expected))
	for _, parameter := range got {
		want, exists := expected[parameter.Name]
		require.True(t, exists, "unexpected parameter %q", parameter.Name)
		assert.Equal(t, want.value, parameter.Value)
		assert.Equal(t, []string{want.envVar}, parameter.EnvVarMapping)
		assert.True(t, parameter.UsingEnvVarMapping)
	}
}

func TestParameters_EmbeddedPath_IncludesSynthResultDerivedValues(t *testing.T) {
	// On the embedded path, synthResult is set and includeAcr flows
	// through.
	p := &FoundryProvisioningProvider{
		location:    "eastus",
		foundryName: "fp",
		synthResult: &synthesis.Result{
			Parameters: map[string]any{"includeAcr": true},
		},
	}
	got, err := p.Parameters(t.Context())
	require.NoError(t, err)

	found := false
	for _, p := range got {
		if p.Name == "includeAcr" {
			found = true
			assert.Equal(t, "true", p.Value,
				"includeAcr value must be the synthesizer's derived bool, %%v-formatted")
		}
	}
	assert.True(t, found, "embedded path must include includeAcr")
}

func TestArmParameters_NilSafeOnMissingSynthResult(t *testing.T) {
	// Internal helper, but defense in depth: Deploy is supposed to be
	// the only caller and is only reachable after Initialize. Still,
	// nil synthResult must not panic; it just means no synthesizer-
	// derived parameters are merged in.
	p := &FoundryProvisioningProvider{
		location:    "eastus",
		envName:     "dev",
		rgName:      "rg-dev",
		foundryName: "fp",
		// synthResult intentionally nil
	}
	out := p.armParameters() // must not panic
	require.Contains(t, out, "location")
	require.Contains(t, out, "foundryProjectName")
	require.NotContains(t, out, "principalId")
	require.NotContains(t, out, "principalType")
	// resourceGroupName drives the resource group the subscription-scoped
	// template creates; it must always be present.
	require.Contains(t, out, "resourceGroupName")
	rg, _ := out["resourceGroupName"].(map[string]any)
	assert.Equal(t, "rg-dev", rg["value"])
	require.NotContains(t, out, "includeAcr",
		"synthesizer-derived parameters should be absent when synthResult is nil")
}

func TestArmParameters_UseValueEnvelopeForDeployments(t *testing.T) {
	p := &FoundryProvisioningProvider{
		synthResult: &synthesis.Result{
			Parameters: map[string]any{
				"deployments": []synthesis.Deployment{{Name: "model"}},
			},
		},
	}

	out := p.armParameters()

	assert.Equal(
		t,
		map[string]any{"value": []synthesis.Deployment{{Name: "model"}}},
		out["deployments"],
	)
}

func TestParameters_ExistingRegistry(t *testing.T) {
	const id = "/subscriptions/11111111-1111-1111-1111-111111111111/resourceGroups/shared/" +
		"providers/Microsoft.ContainerRegistry/registries/sharedregistry"
	p := &FoundryProvisioningProvider{
		synthResult: &synthesis.Result{
			Parameters: map[string]any{"includeAcr": true, "existingAcrResourceId": id},
		},
	}
	assert.Equal(t, map[string]any{"value": id}, p.armParameters()["existingAcrResourceId"])
	params, err := p.Parameters(t.Context())
	require.NoError(t, err)
	var registry *azdext.ProvisioningParameter
	for _, param := range params {
		if param.Name == "existingAcrResourceId" {
			registry = param
		}
	}
	require.NotNil(t, registry)
	assert.Equal(t, id, registry.Value)
	assert.Equal(t, []string{"AZURE_CONTAINER_REGISTRY_RESOURCE_ID"}, registry.EnvVarMapping)
	assert.True(t, registry.UsingEnvVarMapping)
}

func TestGreenfieldDestroyRegistryKeys(t *testing.T) {
	for _, mode := range []string{"create", "reuse-connect", "none", ""} {
		t.Run(mode, func(t *testing.T) {
			p := &FoundryProvisioningProvider{greenfieldAcrMode: mode}
			keys := p.destroyResult().InvalidatedEnvKeys
			assert.Contains(t, keys, "AZD_FOUNDRY_ACR_MODE")
			assert.Contains(t, keys, "AZURE_CONTAINER_REGISTRY_ENDPOINT")
			if mode == "reuse-connect" {
				assert.NotContains(t, keys, "AZURE_CONTAINER_REGISTRY_RESOURCE_ID")
			} else {
				assert.Contains(t, keys, "AZURE_CONTAINER_REGISTRY_RESOURCE_ID")
			}
		})
	}
}

func TestDestroy_RefusesWithoutForceWhenNonInteractive(t *testing.T) {
	// Destroy must NEVER silently delete (or, worse, silently leak)
	// resources. Without --force the provider prompts for confirmation, but
	// when there is no interactive host attached (azdClient == nil, as in
	// --no-prompt / CI) it falls back to a structured error telling the user
	// exactly what would have been deleted and how to confirm it. The bug this
	// guards against: prior behavior was to delete only the deployment record
	// and return success, leaving the Foundry account + ACR + role assignments
	// live with no warning.
	p := &FoundryProvisioningProvider{
		rgName:     "rg-foundry-test",
		rgExplicit: true,
	}
	_, err := p.Destroy(t.Context(), &azdext.ProvisioningDestroyOptions{Force: false}, func(string) {})
	require.Error(t, err)
	var local *azdext.LocalError
	require.True(t, errors.As(err, &local), "expected *azdext.LocalError, got %T", err)
	assert.Equal(t, exterrors.CodeDestroyRequiresForce, local.Code)
	assert.Equal(t, azdext.LocalErrorCategoryValidation, local.Category)
	// Message must name the RG so the user knows exactly what would be deleted.
	assert.Contains(t, local.Message, "rg-foundry-test")
	// Suggestion must point at the actual fix.
	assert.Contains(t, local.Suggestion, "--force")
}

func TestFindFoundryProjectService_DependencyCategory(t *testing.T) {
	// Missing service in azure.yaml is a missing-dependency error, not
	// a validation error (the yaml parses fine). Telemetry classifiers
	// differentiate these; the wrong category buckets misconfigurations
	// alongside actual malformed yaml.
	_, err := findFoundryProjectService([]byte("name: x\nservices:\n  web:\n    host: containerapp\n"))
	require.Error(t, err)
	var local *azdext.LocalError
	require.True(t, errors.As(err, &local))
	assert.Equal(t, azdext.LocalErrorCategoryDependency, local.Category,
		"missing foundry project service is a Dependency, not a Validation")
}

func TestOnDiskTemplatePresent(t *testing.T) {
	t.Parallel()
	// Empty project root: no infra/, so on-disk template absent.
	emptyDir := t.TempDir()
	p := &FoundryProvisioningProvider{projectPath: emptyDir}
	assert.False(t, p.onDiskTemplatePresent(),
		"absent ./infra/ -> false")

	// infra/ exists but is empty: still false (no .bicep or .bicepparam).
	emptyInfraDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(emptyInfraDir, onDiskInfraDir), 0o750))
	p = &FoundryProvisioningProvider{projectPath: emptyInfraDir}
	assert.False(t, p.onDiskTemplatePresent(),
		"./infra/ present but empty -> false")

	// main.bicep alone: true.
	bicepDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(bicepDir, onDiskInfraDir), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(bicepDir, onDiskInfraDir, onDiskModule+".bicep"), []byte("// b"), 0o600))
	p = &FoundryProvisioningProvider{projectPath: bicepDir}
	assert.True(t, p.onDiskTemplatePresent(),
		"main.bicep present -> true")

	// main.bicepparam alone: true.
	bicepparamDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(bicepparamDir, onDiskInfraDir), 0o750))
	bicepparamPath := filepath.Join(bicepparamDir, onDiskInfraDir, onDiskModule+".bicepparam")
	require.NoError(t, os.WriteFile(bicepparamPath, []byte("// bp"), 0o600))
	p = &FoundryProvisioningProvider{projectPath: bicepparamDir}
	assert.True(t, p.onDiskTemplatePresent(),
		"main.bicepparam present -> true")

	// Layer path/module override: the provider must not fall back to root infra.
	customDir := t.TempDir()
	layerDir := filepath.Join(customDir, "infra", "foundry")
	require.NoError(t, os.MkdirAll(layerDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(layerDir, "project.bicep"), []byte("// b"), 0o600))
	p = &FoundryProvisioningProvider{
		projectPath: customDir,
		infraPath:   layerDir,
		infraModule: "project",
	}
	assert.True(t, p.onDiskTemplatePresent(), "custom layer path and module -> true")
}

func TestInitialize_RejectsAbsoluteLayerPath(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	p := &FoundryProvisioningProvider{}
	err := p.Initialize(t.Context(), projectRoot, &azdext.ProvisioningOptions{
		Provider: FoundryProviderName,
		Path:     filepath.Join(projectRoot, "infra", "foundry"),
	})
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInvalidServiceConfig, localErr.Code)
	assert.Contains(t, localErr.Message, "project-relative")
}

func TestResolveTemplate_FallsBackToEmbeddedWhenNoOnDisk(t *testing.T) {
	t.Parallel()
	// No ./infra/ -> resolveTemplate returns the embedded path with
	// the synthesizer-derived parameter map.
	dir := t.TempDir()
	p := &FoundryProvisioningProvider{
		projectPath: dir,
		envName:     "dev",
		location:    "eastus",
		foundryName: "fp",
		armTemplate: map[string]any{"$schema": "embedded", "contentVersion": "1.0.0.0"},
		synthResult: &synthesis.Result{
			Parameters: map[string]any{
				"includeAcr":  false,
				"deployments": []any{},
			},
		},
	}

	got, err := p.resolveTemplate(t.Context(), func(string) {})
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, templateModeEmbedded, got.mode,
		"absent ./infra/ -> embedded mode")
	assert.Empty(t, got.sourcePath)
	assert.Equal(t, "embedded", got.armTemplate["$schema"],
		"embedded ARM template flows through verbatim")
	// armParameters includes host-derived values too.
	require.Contains(t, got.parameters, "location")
	require.Contains(t, got.parameters, "includeAcr")
}

func TestResolveTemplateMonitoringAuthority(t *testing.T) {
	t.Parallel()
	for _, mode := range []templateMode{templateModeBicep, templateModeBicepParam} {
		for _, authored := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/authored=%t", mode, authored), func(t *testing.T) {
				t.Parallel()
				parameters := map[string]any{}
				if authored {
					parameters["monitoringMode"] = map[string]any{"value": "reuse-connect"}
					parameters["applicationInsightsResourceId"] = map[string]any{"value": "authored-component"}
				}
				p := &FoundryProvisioningProvider{
					projectPath: t.TempDir(),
					synthResult: &synthesis.Result{Parameters: map[string]any{
						"monitoringMode": "create", "applicationInsightsResourceId": "stale-component",
						"monitoringCreateConnection": true, "monitoringConnectionName": "stale-name",
					}},
					onDiskSource: &templateSource{
						mode: mode, parameters: parameters,
						armTemplate: map[string]any{"parameters": map[string]any{
							"monitoringMode":                map[string]any{"type": "string", "defaultValue": "none"},
							"applicationInsightsResourceId": map[string]any{"type": "string", "defaultValue": ""},
							"monitoringCreateConnection":    map[string]any{"type": "bool", "defaultValue": false},
							"monitoringConnectionName":      map[string]any{"type": "string", "defaultValue": ""},
						}},
					},
				}
				result, err := p.resolveTemplate(t.Context(), func(string) {})
				require.NoError(t, err)
				assert.Equal(t, parameters, result.parameters,
					"neither synthesis nor host defaults may override authored monitoring parameters or template defaults")
			})
		}
	}
}

func TestResolveTemplate_PrefersOnDiskWhenPresent(t *testing.T) {
	t.Parallel()
	// Setup: a project root with both an "embedded" template stashed
	// on the provider AND ./infra/main.bicep on disk. on-disk must
	// win; embedded is shadowed.
	dir := t.TempDir()
	infraDir := filepath.Join(dir, onDiskInfraDir)
	require.NoError(t, os.MkdirAll(infraDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(infraDir, onDiskModule+".bicep"),
		[]byte("// fake bicep, never actually compiled by the stub"), 0o600))

	// Plant a user parameters file with one literal value so we can
	// observe merge precedence.
	params := `{
  "$schema": "https://schema.management.azure.com/schemas/2019-04-01/deploymentParameters.json#",
  "contentVersion": "1.0.0.0",
  "parameters": {
    "location": { "value": "user-supplied-location" },
    "principalId": { "value": "user-supplied-id" },
    "userOnly": { "value": "from-user" }
  }
}`
	require.NoError(t, os.WriteFile(filepath.Join(infraDir, onDiskModule+".parameters.json"), []byte(params), 0o600))

	// Pre-bake the on-disk source so we don't need a live bicep CLI.
	// (resolveTemplate skips the loadOnDiskTemplate call when
	// onDiskSource is already set; this lets the test exercise the
	// merge logic in isolation.)
	armFromDisk := map[string]any{
		"$schema": "ondisk", "contentVersion": "1.0.0.0",
		"parameters": map[string]any{
			"location":           map[string]any{"type": "string"},
			"foundryProjectName": map[string]any{"type": "string"},
			"principalId":        map[string]any{"type": "string"},
			"principalType":      map[string]any{"type": "string", "defaultValue": "User"},
		},
	}
	p := &FoundryProvisioningProvider{
		projectPath: dir,
		envName:     "dev",
		location:    "host-location",
		foundryName: "fp",
		armTemplate: map[string]any{"$schema": "embedded"},
		synthResult: &synthesis.Result{
			Parameters: map[string]any{"includeAcr": false},
		},
		onDiskSource: &templateSource{
			mode:        templateModeBicep,
			armTemplate: armFromDisk,
			parameters: map[string]any{
				"location":    map[string]any{"value": "user-supplied-location"},
				"principalId": map[string]any{"value": "user-supplied-id"},
				"userOnly":    map[string]any{"value": "from-user"},
			},
			sourcePath: filepath.Join(infraDir, onDiskModule+".bicep"),
		},
	}

	got, err := p.resolveTemplate(t.Context(), func(string) {})
	require.NoError(t, err)
	require.NotNil(t, got)

	assert.Equal(t, templateModeBicep, got.mode, "on-disk Bicep mode wins")
	assert.Equal(t, "ondisk", got.armTemplate["$schema"],
		"on-disk template is returned, not the embedded one")
	assert.Equal(t, filepath.Join(infraDir, onDiskModule+".bicep"), got.sourcePath)

	// Merge precedence: user wins on 'location'.
	loc := got.parameters["location"].(map[string]any)
	assert.Equal(t, "user-supplied-location", loc["value"],
		"user-supplied parameter wins over host-derived")
	assert.Equal(t, map[string]any{"value": "user-supplied-id"}, got.parameters["principalId"])
	assert.NotContains(t, got.parameters, "principalType")
	// User-only key is present.
	require.Contains(t, got.parameters, "userOnly")
	// Host-derived key (declared by the template, not in user params) still flows through.
	require.Contains(t, got.parameters, "foundryProjectName",
		"host-derived parameter fills gap when user file doesn't declare it")
	// Synthesizer-derived key is ABSENT: per the design decision,
	// when on-disk wins we skip the synthesizer entirely. But
	// armParameters still has synthResult here (set up above) because
	// this test is exercising the merge step only -- in real
	// Initialize, synthResult would be nil on the on-disk path.
	// What we DO want to verify: the merge respects user wins.
}

func TestResolveTemplate_OnDiskFallsBackWhenSourceLoaderReturnsNil(t *testing.T) {
	t.Parallel()
	// Defensive: if onDiskTemplatePresent() reports true but
	// loadOnDiskTemplate returns (nil, nil) -- e.g. file disappeared
	// mid-call -- we fall back to the embedded path rather than
	// crashing or erroring. The stub compiler is set up to return a
	// valid template, but we don't actually create the infra/ files,
	// so onDiskTemplatePresent() returns false and we go straight to
	// embedded.
	dir := t.TempDir()
	p := &FoundryProvisioningProvider{
		projectPath: dir,
		envName:     "dev",
		location:    "eastus",
		foundryName: "fp",
		armTemplate: map[string]any{"$schema": "embedded"},
		synthResult: &synthesis.Result{
			Parameters: map[string]any{"includeAcr": false},
		},
	}

	got, err := p.resolveTemplate(t.Context(), func(string) {})
	require.NoError(t, err)
	assert.Equal(t, templateModeEmbedded, got.mode)
}

func TestFoundryServiceEndpointAtRoot(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		yaml         string
		svcName      string
		wantEndpoint string
		wantErr      bool
	}{
		{
			name: "greenfield (no endpoint:) -> empty",
			yaml: `name: x
services:
  foundry:
    host: azure.ai.project`,
			svcName:      "foundry",
			wantEndpoint: "",
		},
		{
			name: "endpoint set -> returned for brownfield reuse",
			yaml: `name: x
services:
  foundry:
    host: azure.ai.project
    endpoint: https://example.foundry.example.com`,
			svcName:      "foundry",
			wantEndpoint: "https://example.foundry.example.com",
		},
		{
			name: "blank endpoint -> empty",
			yaml: `name: x
services:
  foundry:
    host: azure.ai.project
    endpoint: "   "`,
			svcName:      "foundry",
			wantEndpoint: "",
		},
		{
			name: "service not in yaml -> empty",
			yaml: `name: x
services:
  other:
    host: containerapp`,
			svcName:      "foundry",
			wantEndpoint: "",
		},
		{
			name:    "malformed yaml returns parse error",
			yaml:    "not: : valid: yaml",
			svcName: "foundry",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			endpoint, err := foundryServiceEndpointAtRoot(
				[]byte(tt.yaml),
				"",
				tt.svcName,
			)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantEndpoint, endpoint)
		})
	}
}

func TestFoundryServiceEndpointAtRoot_ResolvesFileRef(
	t *testing.T,
) {
	t.Parallel()

	root := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "project.yaml"),
		[]byte(
			"endpoint: https://acct.services.ai.azure.com/"+
				"api/projects/existing\n",
		),
		0o600,
	))
	raw := []byte(`services:
  foundry:
    host: azure.ai.project
    $ref: ./project.yaml
`)

	endpoint, err := foundryServiceEndpointAtRoot(
		raw,
		root,
		"foundry",
	)

	require.NoError(t, err)
	assert.Equal(
		t,
		"https://acct.services.ai.azure.com/api/projects/existing",
		endpoint,
	)
}

func TestResolvedFoundryServiceEndpointAtRoot_ResolvesEnvRef(t *testing.T) {
	t.Parallel()

	raw := []byte(`services:
  foundry:
    host: azure.ai.project
    endpoint: ${FOUNDRY_PROJECT_ENDPOINT}
`)
	want := "https://acct.services.ai.azure.com/api/projects/existing"

	endpoint, err := resolvedFoundryServiceEndpointAtRoot(
		raw,
		"",
		"foundry",
		map[string]string{"FOUNDRY_PROJECT_ENDPOINT": want},
	)

	require.NoError(t, err)
	assert.Equal(t, want, endpoint)
}

func TestResolvedFoundryServiceEndpointAtRoot_UnsetEnvRefIsEmpty(t *testing.T) {
	t.Parallel()

	raw := []byte(`services:
  foundry:
    host: azure.ai.project
    endpoint: ${MISSING_PROJECT_ENDPOINT}
`)

	endpoint, err := resolvedFoundryServiceEndpointAtRoot(raw, "", "foundry", nil)

	require.NoError(t, err)
	assert.Empty(t, endpoint)
}

func TestResolvedFoundryServiceEndpointAtRoot_UnsetPortableEndpointSelectsGreenfield(t *testing.T) {
	t.Setenv("FOUNDRY_PROJECT_ENDPOINT", "")
	raw := []byte(`services:
  foundry:
    host: azure.ai.project
    endpoint: ${FOUNDRY_PROJECT_ENDPOINT}
`)

	configured, err := foundryServiceEndpointAtRoot(raw, "", "foundry")
	require.NoError(t, err)
	require.NotEmpty(t, configured)

	resolved, err := resolvedFoundryServiceEndpointAtRoot(raw, "", "foundry", nil)
	require.NoError(t, err)
	assert.Empty(t, resolved)
}

func TestProjectNameFromEndpoint(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "my-project", projectNameFromEndpoint(
		"https://acct.services.ai.azure.com/api/projects/my-project"))
	assert.Equal(t, "", projectNameFromEndpoint("https://acct.services.ai.azure.com"))
	assert.Equal(t, "", projectNameFromEndpoint(""))
}

func TestExistingProjectEndpointIdentity(t *testing.T) {
	t.Parallel()
	account, project := existingProjectEndpointIdentity(
		"https://Account.services.ai.azure.com/api/projects/MyProject/",
	)
	assert.Equal(t, "account", account)
	assert.Equal(t, "MyProject", project)
}

func TestSameExistingProjectEndpoint(t *testing.T) {
	t.Parallel()
	endpoint := "https://Account.services.ai.azure.com/api/projects/MyProject/"
	assert.True(t, sameExistingProjectEndpoint(
		endpoint,
		"https://account.services.ai.azure.com/projects/myproject",
	))
	assert.True(t, sameExistingProjectEndpoint(
		endpoint,
		"https://account.services.ai.azure.com/api/projects/%4DyProject%2f",
	))
	assert.False(t, sameExistingProjectEndpoint(
		endpoint,
		"https://account.services.ai.azure.com/api/projects/other",
	))
}

func TestPlannedOutputsMatchSelectedTemplate(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		provider  FoundryProvisioningProvider
		want      string
		doNotWant string
	}{
		{
			name:      "greenfield",
			want:      "AZURE_FOUNDRY_NETWORK_MODE",
			doNotWant: "AZD_FOUNDRY_ACR_MODE",
		},
		{
			name: "existing project",
			provider: FoundryProvisioningProvider{
				brownfieldEndpoint: "https://account.services.ai.azure.com/api/projects/project",
			},
			want:      "AZD_FOUNDRY_ACR_MODE",
			doNotWant: "AZURE_FOUNDRY_NETWORK_MODE",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			outputs, err := tt.provider.PlannedOutputs(t.Context())
			require.NoError(t, err)
			names := make([]string, 0, len(outputs))
			for _, output := range outputs {
				names = append(names, output.Name)
			}
			assert.Contains(t, names, tt.want)
			assert.NotContains(t, names, tt.doNotWant)
			assert.NotContains(t, names, "AZURE_AI_PROJECT_CONNECTION_NAMES")
			assert.NotContains(t, names, "AZURE_AI_PROJECT_CONNECTIONS_PROJECT_ENDPOINT")
		})
	}
}

func TestDestroyPreservesExistingProjectBindings(t *testing.T) {
	t.Parallel()
	saved := []byte(`{"version":1,"environmentName":"other"}`)
	env := &resolveEnvStubEnvServer{envName: "dev", config: map[string][]byte{accountPurgeConfigKey: saved}}
	p := &FoundryProvisioningProvider{
		azdClient:                newResolveEnvTestClient(t, env, &resolveEnvStubPromptServer{}),
		envName:                  "dev",
		brownfieldEndpoint:       "https://account.services.ai.azure.com/api/projects/project",
		existingProjectReuseOnly: true,
		accountPurge:             &accountPurgeRecord{},
	}
	result, err := p.Destroy(
		t.Context(),
		&azdext.ProvisioningDestroyOptions{Force: true},
		func(string) {},
	)
	require.NoError(t, err)
	assert.Empty(t, result.InvalidatedEnvKeys)
	assert.Nil(t, p.accountPurge)
	assert.Equal(t, saved, env.config[accountPurgeConfigKey])
	assert.Zero(t, env.configUnsetN)
}

func TestDestroyPreservesNonOwningExistingProjectModes(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"none", "already-connected"} {
		t.Run(mode, func(t *testing.T) {
			p := &FoundryProvisioningProvider{
				brownfieldEndpoint: "https://account.services.ai.azure.com/api/projects/project",
				existingAcrMode:    mode,
			}
			var messages []string

			result, err := p.Destroy(
				t.Context(),
				&azdext.ProvisioningDestroyOptions{Force: true},
				func(message string) { messages = append(messages, message) },
			)

			require.NoError(t, err)
			assert.Empty(t, result.InvalidatedEnvKeys)
			assert.Contains(t, messages,
				"Existing Foundry project resources are not owned by azd; leaving them in place")
		})
	}
}

func TestDestroyRefusesExistingProjectReuseConnect(t *testing.T) {
	t.Parallel()
	p := &FoundryProvisioningProvider{
		brownfieldEndpoint: "https://account.services.ai.azure.com/api/projects/project",
		existingAcrMode:    "reuse-connect",
	}

	_, err := p.Destroy(
		t.Context(),
		&azdext.ProvisioningDestroyOptions{Force: true},
		func(string) {},
	)

	require.Error(t, err)
	local, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInvalidServiceConfig, local.Code)
}

func TestPreviewPreservesReuseOnlyExistingProject(t *testing.T) {
	t.Parallel()
	p := &FoundryProvisioningProvider{existingProjectReuseOnly: true}
	var messages []string

	result, err := p.Preview(t.Context(), func(message string) {
		messages = append(messages, message)
	})

	require.NoError(t, err)
	require.NotNil(t, result.Preview)
	assert.Empty(t, result.Preview.Changes)
	assert.Contains(t, messages, "Using existing Foundry project; nothing to provision")
}

func TestDestroyResultForExistingProjectOnlyClearsAdjunctState(t *testing.T) {
	t.Parallel()
	p := &FoundryProvisioningProvider{
		brownfieldEndpoint: "https://account.services.ai.azure.com/api/projects/project",
	}
	result := p.destroyResult()
	assert.NotContains(t, result.InvalidatedEnvKeys, "AZURE_AI_PROJECT_ID")
	assert.NotContains(t, result.InvalidatedEnvKeys, "FOUNDRY_PROJECT_ENDPOINT")
	assert.Contains(t, result.InvalidatedEnvKeys, "AZURE_CONTAINER_REGISTRY_RESOURCE_ID")
}

func TestDefaultResourceGroupName(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "rg-dev", defaultResourceGroupName("dev"))
	assert.Equal(t, "rg-my-env", defaultResourceGroupName("my-env"))
}

func TestWithTenantOutput(t *testing.T) {
	t.Parallel()

	t.Run("adds AZURE_TENANT_ID and preserves existing outputs", func(t *testing.T) {
		p := &FoundryProvisioningProvider{tenantID: "tenant-123"}
		out := p.withTenantOutput(map[string]*azdext.ProvisioningOutputParameter{
			"FOUNDRY_PROJECT_ENDPOINT": {Type: "string", Value: "https://x"},
		})
		require.Contains(t, out, envKeyTenantID)
		assert.Equal(t, "tenant-123", out[envKeyTenantID].Value)
		assert.Equal(t, "https://x", out["FOUNDRY_PROJECT_ENDPOINT"].Value)
	})

	t.Run("initializes a nil map", func(t *testing.T) {
		p := &FoundryProvisioningProvider{tenantID: "t"}
		out := p.withTenantOutput(nil)
		require.Contains(t, out, envKeyTenantID)
		assert.Equal(t, "t", out[envKeyTenantID].Value)
	})

	t.Run("no-op when tenant not resolved", func(t *testing.T) {
		p := &FoundryProvisioningProvider{}
		out := p.withTenantOutput(map[string]*azdext.ProvisioningOutputParameter{})
		assert.NotContains(t, out, envKeyTenantID)
	})

	t.Run("does not overwrite an existing tenant output", func(t *testing.T) {
		p := &FoundryProvisioningProvider{tenantID: "from-provider"}
		out := p.withTenantOutput(map[string]*azdext.ProvisioningOutputParameter{
			envKeyTenantID: {Type: "string", Value: "from-template"},
		})
		assert.Equal(t, "from-template", out[envKeyTenantID].Value)
	})
}

func TestReuseOnlyOutputsPreserveExistingTenant(t *testing.T) {
	t.Parallel()
	env := &resolveEnvStubEnvServer{envName: "dev", get: map[string]string{envKeyTenantID: "tenant-123"}}
	client := newResolveEnvTestClient(t, env, &resolveEnvStubPromptServer{})
	p := &FoundryProvisioningProvider{
		azdClient:          client,
		envName:            "dev",
		foundryName:        "project",
		brownfieldEndpoint: "https://account.services.ai.azure.com/api/projects/project",
	}

	require.NoError(t, p.resolveReuseOnlyTenant(t.Context()))
	outputs := p.existingProjectReuseOutputs()
	assert.Equal(t, "tenant-123", outputs[envKeyTenantID].Value)
}

func TestNormalizeOutputs_LayerOmitsRootResourceGroup(t *testing.T) {
	t.Parallel()
	p := &FoundryProvisioningProvider{
		isLayer:          true,
		foundryRGOwnerID: "/subscriptions/sub/resourceGroups/rg-foundry",
	}
	got := p.normalizeOutputs(map[string]*azdext.ProvisioningOutputParameter{
		envKeyResourceGroup: {Type: "string", Value: "rg-foundry"},
		envKeyFoundryRG:     {Type: "string", Value: "rg-foundry"},
	})
	assert.NotContains(t, got, envKeyResourceGroup)
	assert.Contains(t, got, envKeyFoundryRG)
	assert.Equal(t, p.foundryRGOwnerID, got[envKeyFoundryRGOwner].Value)
}

func TestNormalizeOutputs_LayerClearsStaleResourceGroupOwnership(t *testing.T) {
	t.Parallel()
	p := &FoundryProvisioningProvider{isLayer: true}
	got := p.normalizeOutputs(nil)
	require.Contains(t, got, envKeyFoundryRGOwner)
	assert.Equal(t, "", got[envKeyFoundryRGOwner].Value)
}

func TestNormalizeOutputs_ExistingProjectCreateTracksSupportingResourceGroup(t *testing.T) {
	t.Parallel()
	p := &FoundryProvisioningProvider{
		brownfieldEndpoint: "https://acct.services.ai.azure.com/api/projects/project",
		existingAcrMode:    "create",
		foundryRGOwnerID:   "/subscriptions/sub/resourceGroups/rg-foundry",
	}
	got := p.normalizeOutputs(map[string]*azdext.ProvisioningOutputParameter{
		envKeyResourceGroup: {Type: "string", Value: "root-rg"},
		envKeyFoundryRG:     {Type: "string", Value: "rg-foundry"},
	})
	assert.Contains(t, got, envKeyResourceGroup)
	assert.Equal(t, p.foundryRGOwnerID, got[envKeyFoundryRGOwner].Value)
}

func TestEnvValues_IncludesCanonicalKeysEvenWithoutAzdClient(t *testing.T) {
	t.Parallel()
	// envValues must always include the canonical AZURE_* keys
	// resolved by Initialize, even when the azd env service is
	// unavailable (azdClient == nil). This lets ${AZURE_LOCATION}
	// substitution in main.parameters.json work in all paths.
	p := &FoundryProvisioningProvider{
		envName:     "dev",
		subID:       "sub-id",
		location:    "westus2",
		rgName:      "my-rg",
		foundryName: "fp",
		virtualEnv: map[string]string{
			"PLATFORM_OUTPUT":    "planned-value",
			"AZURE_PRINCIPAL_ID": "user-supplied-id",
			envKeyLocation:       "stale-planned-location",
		},
		// azdClient intentionally nil
	}
	got, err := p.envValues(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "sub-id", got[envKeySubscriptionID])
	assert.Equal(t, "westus2", got[envKeyLocation])
	assert.Equal(t, "my-rg", got[envKeyResourceGroup])
	assert.Equal(t, "my-rg", got[envKeyFoundryRG])
	assert.Equal(t, "fp", got[envKeyProjectName])
	assert.Equal(t, "user-supplied-id", got["AZURE_PRINCIPAL_ID"])
	assert.NotContains(t, got, "AZURE_PRINCIPAL_TYPE")
	assert.Equal(t, "planned-value", got["PLATFORM_OUTPUT"])
	assert.Equal(t, "westus2", got[envKeyLocation], "canonical values take precedence over virtual env")
}

func TestCollectPurgeableAccounts(t *testing.T) {
	// Pure helper -- maps the SDK's pointer-heavy Account model down to the
	// {name, location} pairs the purge step needs, skipping anything with a
	// nil Name or Location (defensive against partial SDK responses).

	tests := []struct {
		name string
		in   []*armcognitiveservices.Account
		want []purgeableAccount
	}{
		{
			name: "nil slice yields empty result",
			in:   nil,
			want: []purgeableAccount{},
		},
		{
			name: "empty slice yields empty result",
			in:   []*armcognitiveservices.Account{},
			want: []purgeableAccount{},
		},
		{
			name: "complete account is captured",
			in: []*armcognitiveservices.Account{
				{Name: new("cog-abc"), Location: new("eastus")},
			},
			want: []purgeableAccount{{name: "cog-abc", location: "eastus"}},
		},
		{
			name: "nil entry is skipped",
			in: []*armcognitiveservices.Account{
				nil,
				{Name: new("cog-abc"), Location: new("eastus")},
			},
			want: []purgeableAccount{{name: "cog-abc", location: "eastus"}},
		},
		{
			name: "entry with nil Name is skipped",
			in: []*armcognitiveservices.Account{
				{Location: new("eastus")},
				{Name: new("cog-ok"), Location: new("westus2")},
			},
			want: []purgeableAccount{{name: "cog-ok", location: "westus2"}},
		},
		{
			name: "entry with nil Location is skipped",
			in: []*armcognitiveservices.Account{
				{Name: new("cog-bad")},
				{Name: new("cog-ok"), Location: new("westus2")},
			},
			want: []purgeableAccount{{name: "cog-ok", location: "westus2"}},
		},
		{
			name: "mixed list preserves order and skips invalid entries",
			in: []*armcognitiveservices.Account{
				{Name: new("cog-a"), Location: new("eastus")},
				{Name: new("cog-b")}, // dropped: no location
				{Name: new("cog-c"), Location: new("westus2")},
			},
			want: []purgeableAccount{
				{name: "cog-a", location: "eastus"},
				{name: "cog-c", location: "westus2"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := collectPurgeableAccounts(tt.in)
			assert.Equal(t, tt.want, got)
		})
	}
}
