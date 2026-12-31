// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore tftest kubelet

package synthesis

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBYOAKSTerraformTemplateContract(t *testing.T) {
	files := map[string]string{}
	entries, err := os.ReadDir("templates/terraform-byo-aks")
	require.NoError(t, err)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".tf") {
			continue
		}
		content, err := os.ReadFile(filepath.Join("templates/terraform-byo-aks", entry.Name()))
		require.NoError(t, err)
		files[entry.Name()] = string(content)
	}
	assert.Equal(t, []string{
		"byo-aks.tf",
		"container-registry.tf",
		"main.tf",
		"provider.tf",
		"variables.tf",
	}, slices.Sorted(maps.Keys(files)))

	provider := files["provider.tf"]
	assert.Contains(t, provider, `required_version = ">= 1.11.0, < 2.0.0"`)
	assert.Contains(t, provider, `version = "~> 2.7"`)
	assert.Equal(t, 2, strings.Count(provider, `= "aks"`))
	assert.Equal(t, 1, strings.Count(provider, `resource_provider_registrations = "none"`))
	assert.Contains(t, provider, `provider_tenant_id = var.tenant_id == "" ? null : var.tenant_id`)
	assert.Equal(t, 4, strings.Count(provider, `local.provider_tenant_id`))
	assert.NotContains(t, provider, `tenant_id       = var.tenant_id`)

	main := files["main.tf"]
	assert.Contains(t, main, "Microsoft.CognitiveServices/accounts@2026-07-15-preview")
	assert.Contains(t, main, "Microsoft.CognitiveServices/accounts/deployments@2026-07-15-preview")
	assert.Contains(t, main, "Microsoft.CognitiveServices/accounts/projects@2026-07-15-preview")
	assert.Contains(t, main, `locks     = [azapi_resource.foundry_account.id]`)
	assert.Contains(t, main, `foundry_account_name = "aks-cog-${local.resource_token}"`)
	assert.NotContains(t, files["variables.tf"], `enabled`)

	aks := files["byo-aks.tf"]
	for _, value := range []string{
		`provider    = azapi.aks`,
		`provider           = azurerm.aks`,
		`Managed Identity Federated Identity Credential Contributor`,
		`acdd72a7-3385-48ef-bd42-f606fba81ae7`,
		`85cb6faf-e071-4c9b-8136-154b5a04f717`,
		`ba92f5b4-2d11-453d-a403-e96b0029c9fe`,
		`resource "azapi_resource" "hosting_storage"`,
		`allowSharedKeyAccess     = false`,
		`allowBlobPublicAccess    = false`,
		`supportsHttpsTrafficOnly = true`,
		`minimumTlsVersion        = "TLS1_2"`,
		`isHnsEnabled             = false`,
		`https://aka.ms/byo-aks-onboarding-prerequisites`,
	} {
		assert.Contains(t, aks, value)
	}
	assert.NotContains(t, aks, "virtualMachineScaleSets")
	assert.NotContains(t, aks, "networkInterfaces")

	registry := files["container-registry.tf"]
	assert.Contains(t, registry, `sku                 = "Premium"`)
	assert.Contains(t, registry, `resource "azurerm_role_assignment" "kubelet_acr_pull"`)
	assert.Contains(t, registry, `principal_id       = local.kubelet_object_id`)
	assert.NotContains(t, registry, "foundry_acr_pull")
	assert.Contains(t, registry, `clientId   = local.project_principal_id`)
	assert.Contains(t, registry, `isSharedToAll = false`)
	assert.Contains(t, registry, `azuread_authentication_as_arm_policy_enabled = false`)
}

func TestIsFoundryTerraformMarker(t *testing.T) {
	for _, tt := range []struct {
		name, marker string
		want         bool
	}{
		{name: "ordinary LF", marker: FoundryTerraformV1, want: true},
		{name: "ordinary CRLF", marker: strings.ReplaceAll(FoundryTerraformV1, "\n", "\r\n"), want: true},
		{name: "BYO LF", marker: FoundryTerraformBYOAKSV1, want: true},
		{name: "BYO CRLF", marker: strings.ReplaceAll(FoundryTerraformBYOAKSV1, "\n", "\r\n"), want: true},
		{name: "edited", marker: "terraform-byo-aks-v1 \r\n"},
		{name: "extra content", marker: FoundryTerraformBYOAKSV1 + "edited\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsFoundryTerraformMarker(
				[]byte(tt.marker),
				FoundryTerraformV1,
				FoundryTerraformBYOAKSV1,
			))
		})
	}
}

func TestBYOAKSTerraformPrerequisitePlans(t *testing.T) {
	terraform := os.Getenv("AZD_TEST_TERRAFORM_PATH")
	if terraform == "" {
		t.Skip("set AZD_TEST_TERRAFORM_PATH to opt in to Terraform/provider integration tests")
	}

	dir := t.TempDir()
	for _, name := range []string{"provider.tf", "variables.tf", "main.tf", "byo-aks.tf"} {
		content, err := terraformBYOAKSTemplatesFS.ReadFile("templates/terraform-byo-aks/" + name)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), content, 0o600))
	}
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "byo_aks.tftest.hcl"),
		[]byte(byoAKSTerraformPlanCases(t)),
		0o600,
	))

	run := func(arguments ...string) {
		t.Helper()
		//nolint:gosec // This opt-in test explicitly selects the Terraform executable.
		cmd := exec.CommandContext(t.Context(), terraform, arguments...)
		cmd.Dir = dir
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		t.Logf("%s", output)
	}
	initArguments := []string{"init", "-backend=false", "-input=false", "-no-color"}
	if pluginDir := os.Getenv("AZD_TEST_TERRAFORM_PLUGIN_DIR"); pluginDir != "" {
		initArguments = append(initArguments, "-plugin-dir="+pluginDir)
	}
	run(initArguments...)
	run("validate", "-no-color")
	run("test", "-no-color")
}

func byoAKSTerraformPlanCases(t *testing.T) string {
	t.Helper()
	const (
		foundrySubscription = "00000000-0000-0000-0000-000000000001"
		aksSubscription     = "00000000-0000-0000-0000-000000000002"
		tenant              = "00000000-0000-0000-0000-000000000003"
		clusterID           = "/subscriptions/" + aksSubscription +
			"/resourceGroups/rg-aks/providers/Microsoft.ContainerService/managedClusters/aks"
	)
	baseCluster := map[string]any{
		"sku_name":            "Base",
		"identity_type":       "SystemAssigned",
		"kubernetes_version":  "1.31.0",
		"network_plugin":      "azure",
		"network_plugin_mode": "overlay",
		"network_policy":      "",
		"network_dataplane":   "cilium",
		"kubelet_object_id":   "00000000-0000-0000-0000-000000000004",
		"oidc_enabled":        true,
		"oidc_issuer_url":     "https://issuer.example.test/",
		"workload_enabled":    true,
		"agent_pool_profiles": []any{
			map[string]any{"pod_subnet_id": nil},
		},
	}
	basePools := []any{
		map[string]any{
			"mode": "System", "os_sku": "AzureLinux", "workload_runtime": "",
			"node_count": 1, "node_image_version": "AKSAzureLinux-V3katagen2-202608.14.0",
			"node_labels": map[string]any{},
		},
		map[string]any{
			"mode": "User", "os_sku": "AzureLinux3", "workload_runtime": "KataVmIsolation",
			"node_count": 1, "node_image_version": "AKSAzureLinux-V3katagen2-202608.14.0",
			"node_labels": map[string]any{"agents.ai.azure.com/sandbox-node": "true"},
		},
	}
	type planCase struct {
		name          string
		cluster       map[string]any
		pools         []any
		tenant        string
		subscription  string
		resourceGroup string
		clusterID     string
		failure       bool
	}
	changedCluster := func(key string, value any) map[string]any {
		result := maps.Clone(baseCluster)
		result[key] = value
		return result
	}
	changedUserPool := func(key string, value any) []any {
		result := slices.Clone(basePools)
		user := maps.Clone(result[1].(map[string]any))
		user[key] = value
		result[1] = user
		return result
	}
	cases := []planCase{
		{name: "valid_overlay"},
		{
			name: "valid_pod_subnets",
			cluster: func() map[string]any {
				result := changedCluster("network_plugin_mode", "")
				result["agent_pool_profiles"] = []any{
					map[string]any{"pod_subnet_id": "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/system"},
					map[string]any{"pod_subnet_id": "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/user"},
				}
				return result
			}(),
		},
		{
			name:  "valid_newer_numeric_image",
			pools: changedUserPool("node_image_version", "AKSAzureLinux-V3katagen2-202609.1.0"),
		},
		{name: "invalid_sku", cluster: changedCluster("sku_name", "Free"), failure: true},
		{name: "invalid_kubernetes_version", cluster: changedCluster("kubernetes_version", "1.30.9"), failure: true},
		{name: "invalid_cni_plugin", cluster: changedCluster("network_plugin", "kubenet"), failure: true},
		{
			name: "invalid_pod_subnet_coverage",
			cluster: func() map[string]any {
				result := changedCluster("network_plugin_mode", "")
				result["agent_pool_profiles"] = []any{
					map[string]any{"pod_subnet_id": "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/pods"},
					map[string]any{"pod_subnet_id": ""},
				}
				return result
			}(),
			failure: true,
		},
		{
			name: "invalid_network_policy",
			cluster: func() map[string]any {
				result := changedCluster("network_policy", "none")
				result["network_dataplane"] = "azure"
				return result
			}(),
			failure: true,
		},
		{name: "invalid_managed_identity", cluster: changedCluster("identity_type", "None"), failure: true},
		{name: "missing_kubelet_identity", cluster: changedCluster("kubelet_object_id", ""), failure: true},
		{name: "oidc_disabled", cluster: changedCluster("oidc_enabled", false), failure: true},
		{name: "oidc_issuer_missing", cluster: changedCluster("oidc_issuer_url", ""), failure: true},
		{name: "workload_identity_disabled", cluster: changedCluster("workload_enabled", false), failure: true},
		{name: "system_pool_missing", pools: basePools[1:], failure: true},
		{name: "invalid_user_os", pools: changedUserPool("os_sku", "Ubuntu"), failure: true},
		{name: "invalid_user_runtime", pools: changedUserPool("workload_runtime", ""), failure: true},
		{name: "empty_user_pool", pools: changedUserPool("node_count", 0), failure: true},
		{
			name:    "numeric_image_comparison",
			pools:   changedUserPool("node_image_version", "AKSAzureLinux-V3katagen2-202608.9.0"),
			failure: true,
		},
		{
			name:    "sandbox_label_missing",
			pools:   changedUserPool("node_labels", map[string]any{}),
			failure: true,
		},
		{
			name: "requirements_cannot_span_pools",
			pools: []any{
				basePools[0],
				map[string]any{
					"mode": "User", "os_sku": "AzureLinux3", "workload_runtime": "KataVmIsolation",
					"node_count": 1, "node_image_version": "AKSAzureLinux-V3katagen2-202608.14.0",
					"node_labels": map[string]any{},
				},
				map[string]any{
					"mode": "User", "os_sku": "Ubuntu", "workload_runtime": "",
					"node_count": 1, "node_image_version": "AKSAzureLinux-V3katagen2-202608.14.0",
					"node_labels": map[string]any{"agents.ai.azure.com/sandbox-node": "true"},
				},
			},
			failure: true,
		},
		{name: "cross_tenant", tenant: "00000000-0000-0000-0000-000000000099", failure: true},
		{
			name: "same_resource_group", subscription: foundrySubscription, resourceGroup: "rg-foundry",
			clusterID: "/subscriptions/" + foundrySubscription +
				"/resourceGroups/rg-foundry/providers/Microsoft.ContainerService/managedClusters/aks",
			failure: true,
		},
	}

	encode := func(value any) string {
		data, err := json.Marshal(value)
		require.NoError(t, err)
		return string(data)
	}
	var result strings.Builder
	result.WriteString("mock_provider \"azurerm\" {\n alias = \"mocked\"\n override_during = plan\n}\n")
	result.WriteString("mock_provider \"azapi\" {\n alias = \"mocked\"\n override_during = plan\n}\n")
	for _, tt := range cases {
		cluster := baseCluster
		if tt.cluster != nil {
			cluster = tt.cluster
		}
		pools := basePools
		if tt.pools != nil {
			pools = tt.pools
		}
		aksTenant := tenant
		if tt.tenant != "" {
			aksTenant = tt.tenant
		}
		foundrySub := foundrySubscription
		if tt.subscription != "" {
			foundrySub = tt.subscription
		}
		group := "rg-foundry"
		if tt.resourceGroup != "" {
			group = tt.resourceGroup
		}
		selectedCluster := clusterID
		if tt.clusterID != "" {
			selectedCluster = tt.clusterID
		}
		result.WriteString("run \"" + tt.name + "\" {\n command = plan\n providers = {\n")
		result.WriteString("  azurerm = azurerm.mocked\n  azurerm.aks = azurerm.mocked\n")
		result.WriteString("  azapi = azapi.mocked\n  azapi.aks = azapi.mocked\n }\n variables {\n")
		result.WriteString("  subscription_id = \"" + foundrySub + "\"\n")
		result.WriteString("  tenant_id = \"" + tenant + "\"\n")
		result.WriteString("  location = \"eastus\"\n")
		result.WriteString("  resource_group_name = \"" + group + "\"\n")
		result.WriteString("  environment_name = \"test\"\n")
		result.WriteString("  foundry_project_name = \"test-project\"\n")
		result.WriteString("  agent_hosting = { cluster_resource_id = \"" + selectedCluster + "\" }\n")
		result.WriteString(" }\n")
		result.WriteString(" override_data {\n  target = data.azurerm_subscription.aks\n  values = " +
			encode(map[string]any{"tenant_id": aksTenant}) + "\n }\n")
		result.WriteString(" override_data {\n  target = data.azurerm_subscription.foundry\n  values = " +
			encode(map[string]any{"tenant_id": tenant}) + "\n }\n")
		result.WriteString(" override_data {\n  target = data.azapi_resource.aks_cluster\n  values = " +
			encode(map[string]any{"output": cluster}) + "\n }\n")
		result.WriteString(" override_data {\n  target = data.azapi_resource_list.aks_agent_pools\n  values = " +
			encode(map[string]any{"output": map[string]any{"pools": pools}}) + "\n }\n")
		result.WriteString(" override_data {\n  target = data.azurerm_role_definition.federation\n  values = " +
			encode(map[string]any{
				"role_definition_id": "7e559ce2-48d7-4b27-9128-fa1b247f1308",
				"id": "/subscriptions/" + foundrySub +
					"/providers/Microsoft.Authorization/roleDefinitions/7e559ce2-48d7-4b27-9128-fa1b247f1308",
			}) + "\n }\n")
		if tt.failure {
			result.WriteString(" expect_failures = [terraform_data.aks_prerequisites]\n")
		} else {
			result.WriteString(" assert {\n")
			result.WriteString("  condition = terraform_data.aks_prerequisites.input == var.agent_hosting.cluster_resource_id\n")
			result.WriteString("  error_message = \"AKS prerequisite validation did not complete.\"\n }\n")
		}
		result.WriteString("}\n")
	}
	return result.String()
}
