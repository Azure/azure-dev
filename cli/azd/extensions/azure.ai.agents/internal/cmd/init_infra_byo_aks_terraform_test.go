// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore tfvars kubelet

package cmd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"azure.ai.projects/synthesis"
	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/project"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const byoTerraformClusterID = "/subscriptions/00000000-0000-0000-0000-000000000002/" +
	"resourceGroups/rg-aks/providers/Microsoft.ContainerService/managedClusters/aks"

func TestEjectInfra_TerraformOrdinaryBaselineIsByteStable(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: terraform-baseline
infra:
  provider: microsoft.foundry
services:
  project:
    host: azure.ai.project
    monitoring:
      enabled: false
    deployments:
      - name: chat
        model: {name: gpt-4.1-mini, format: OpenAI, version: "2024-07-18"}
        sku: {name: GlobalStandard, capacity: 10}
  worker:
    host: azure.ai.agent
    kind: hosted
    project: .
    language: docker
`)

	withCapturedStdout(t, func() {
		require.NoError(t, ejectInfra(dir, project.TerraformProviderName))
	})

	files := readGeneratedInfraFiles(t, dir)
	fileNames := mapsKeys(files)
	slices.Sort(fileNames)
	assert.Equal(t, []string{
		".azd-foundry",
		"container-registry.tf",
		"main.tf",
		"main.tfvars.json",
		"outputs.tf",
		"provider.tf",
		"variables.tf",
	}, fileNames)
	assert.Equal(t, map[string]string{
		".azd-foundry":          "bf9aacb2bc0857ee66c7b39c22e267f25dc5a454d8489d9355f2458447c3dbe4",
		"container-registry.tf": "fd6f73de3324773aa1210af71070be594c93129c58a3c0c0b4b98e4efb4eeb11",
		"main.tf":               "8921af9c60bbec92406bec30772ea53bd393637136faffbd9d7a4aad52f8981d",
		"main.tfvars.json":      "d0a9a3c6b462ed10e3de1f5332f48bb3da1c199d365924394cfc12605452d996",
		"outputs.tf":            "e44b3d44dac6289d4413ed2ce94effb47e36649d615765afe89191d236d434f2",
		"provider.tf":           "f78c2829e369989cec70e7835ffc05aff8bfb1656a08371033a6256e3a035229",
		"variables.tf":          "277781663284ca2f33a744d67ffdf2195e42a6857d6b50ee981f1a32a2ac00e7",
	}, generatedInfraHashes(files))
}

func TestEjectInfra_BYOAKSTerraformFeatureGatePrecedesWrites(t *testing.T) {
	t.Setenv(synthesis.BYOAKSEnvVar, "false")
	for _, tt := range []struct {
		name, projectYAML string
		env               map[string]string
	}{
		{
			name: "valid public project",
			projectYAML: byoTerraformProjectYAML(
				byoTerraformSourceAgent(false), "    monitoring: {enabled: false}\n"),
		},
		{
			name: "private network does not mask gate",
			projectYAML: byoTerraformProjectYAML(
				byoTerraformSourceAgent(false),
				"    network:\n"+
					"      peSubnet: {vnet: \"${VNET_ID}\", name: endpoints}\n"+
					"    monitoring: {enabled: false}\n",
			),
		},
		{
			name: "external source registry does not mask gate",
			projectYAML: byoTerraformProjectYAML(
				byoTerraformSourceAgent(false), "    monitoring: {enabled: false}\n"),
			env: map[string]string{
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "/subscriptions/00000000-0000-0000-0000-000000000001/" +
					"resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/external",
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "azure.yaml")
			mustWriteFile(t, path, tt.projectYAML)

			err := ejectInfra(dir, project.TerraformProviderName, tt.env)
			require.Error(t, err)
			local, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			assert.Equal(t, exterrors.CodeFeatureNotEnabled, local.Code)
			require.NoDirExists(t, filepath.Join(dir, "infra"))
			raw, readErr := os.ReadFile(path) //nolint:gosec // test-owned path
			require.NoError(t, readErr)
			assert.Equal(t, tt.projectYAML, string(raw))
		})
	}
}

func TestEjectInfra_BYOAKSTerraformSourceBuildsShareModule(t *testing.T) {
	t.Setenv(synthesis.BYOAKSEnvVar, "true")
	outputs := map[bool]map[string][]byte{}
	for _, remote := range []bool{false, true} {
		dir := t.TempDir()
		mustWriteFile(t, filepath.Join(dir, "azure.yaml"),
			byoTerraformProjectYAML(byoTerraformSourceAgent(remote), "    monitoring: {enabled: false}\n"))
		withCapturedStdout(t, func() {
			require.NoError(t, ejectInfra(dir, project.TerraformProviderName))
		})
		outputs[remote] = readGeneratedInfraFiles(t, dir)

		assert.Equal(t, synthesis.FoundryTerraformBYOAKSV1, string(outputs[remote][synthesis.FoundryTerraformMarker]))
		require.Contains(t, outputs[remote], "container-registry.tf")
		assert.Contains(t, string(outputs[remote]["container-registry.tf"]),
			`resource "azurerm_role_assignment" "kubelet_acr_pull"`)
		assert.NotContains(t, string(outputs[remote]["container-registry.tf"]), "foundry_acr_pull")
		assert.Contains(t, string(outputs[remote]["container-registry.tf"]),
			"clientId   = local.project_principal_id")
		assert.Contains(t, string(outputs[remote]["provider.tf"]), `alias           = "aks"`)
		assert.Contains(t, string(outputs[remote]["provider.tf"]), `version = "~> 2.7"`)
		assert.Contains(t, string(outputs[remote]["provider.tf"]), `required_version = ">= 1.11.0, < 2.0.0"`)

		var tfvars map[string]any
		require.NoError(t, json.Unmarshal(outputs[remote]["main.tfvars.json"], &tfvars))
		assert.Equal(t, "${AZURE_TENANT_ID}", tfvars["tenant_id"])
		hosting, ok := tfvars["agent_hosting"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, byoTerraformClusterID, hosting["cluster_resource_id"])
	}
	assert.Equal(t, outputs[false], outputs[true],
		"local and remote source builds must use the same Terraform infrastructure")
}

func TestEjectInfra_BYOAKSTerraformPrebuiltImagesOmitRegistry(t *testing.T) {
	t.Setenv(synthesis.BYOAKSEnvVar, "true")
	for _, registryConnection := range []string{"", "production-registry"} {
		t.Run(valueOrDefault(registryConnection, "public"), func(t *testing.T) {
			dir := t.TempDir()
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"),
				byoTerraformProjectYAML(
					byoTerraformPrebuiltAgent(registryConnection),
					"    monitoring: {enabled: false}\n",
				))
			withCapturedStdout(t, func() {
				require.NoError(t, ejectInfra(dir, project.TerraformProviderName))
			})
			files := readGeneratedInfraFiles(t, dir)
			assert.NotContains(t, files, "container-registry.tf")
			outputs := string(files["outputs.tf"])
			assert.NotContains(t, outputs, "AZURE_CONTAINER_REGISTRY_ENDPOINT")
			assert.NotContains(t, outputs, "AZURE_CONTAINER_REGISTRY_RESOURCE_ID")
			assert.NotContains(t, outputs, "AZURE_AI_PROJECT_ACR_CONNECTION_NAME")
		})
	}
}

func TestEjectInfra_BYOAKSTerraformMonitoringAndRegistryCombinations(t *testing.T) {
	t.Setenv(synthesis.BYOAKSEnvVar, "true")
	const existingAppInsights = "/subscriptions/00000000-0000-0000-0000-000000000001/" +
		"resourceGroups/monitoring/providers/Microsoft.Insights/components/appi"
	for _, monitoring := range []struct {
		name, yaml, mode string
		file             bool
	}{
		{name: "default", mode: "create", file: true},
		{name: "disabled", yaml: "    monitoring: {enabled: false}\n", file: false},
		{
			name: "reuse", mode: "reuse-connect", file: true,
			yaml: "    monitoring:\n      applicationInsightsResourceId: " + existingAppInsights + "\n",
		},
	} {
		for _, includeAcr := range []bool{false, true} {
			t.Run(monitoring.name+"/acr-"+strconvBool(includeAcr), func(t *testing.T) {
				dir := t.TempDir()
				agent := byoTerraformPrebuiltAgent("")
				if includeAcr {
					agent = byoTerraformSourceAgent(false)
				}
				mustWriteFile(t, filepath.Join(dir, "azure.yaml"),
					byoTerraformProjectYAML(agent, monitoring.yaml))
				withCapturedStdout(t, func() {
					require.NoError(t, ejectInfra(dir, project.TerraformProviderName))
				})
				files := readGeneratedInfraFiles(t, dir)
				_, hasMonitoring := files["monitoring.tf"]
				_, hasAcr := files["container-registry.tf"]
				assert.Equal(t, monitoring.file, hasMonitoring)
				assert.Equal(t, includeAcr, hasAcr)
				assert.Equal(t,
					mustReadEmbeddedTerraformFile(t, "templates/terraform-byo-aks/provider.tf"),
					files["provider.tf"],
					"monitoring must not overwrite the BYO provider aliases and version requirements",
				)
				var tfvars map[string]any
				require.NoError(t, json.Unmarshal(files["main.tfvars.json"], &tfvars))
				if monitoring.file {
					assert.Equal(t, monitoring.mode, tfvars["monitoring_mode"])
				} else {
					assert.NotContains(t, tfvars, "monitoring_mode")
				}
			})
		}
	}
}

func TestEjectInfra_BYOAKSTerraformValidate(t *testing.T) {
	terraform := os.Getenv("AZD_TEST_TERRAFORM_PATH")
	if terraform == "" {
		t.Skip("set AZD_TEST_TERRAFORM_PATH to opt in to Terraform/provider integration tests")
	}
	t.Setenv(synthesis.BYOAKSEnvVar, "true")
	const existingAppInsights = "/subscriptions/00000000-0000-0000-0000-000000000001/" +
		"resourceGroups/monitoring/providers/Microsoft.Insights/components/appi"
	for _, monitoring := range []struct {
		name, yaml string
	}{
		{name: "default"},
		{name: "disabled", yaml: "    monitoring: {enabled: false}\n"},
		{
			name: "reuse",
			yaml: "    monitoring:\n      applicationInsightsResourceId: " + existingAppInsights + "\n",
		},
	} {
		for _, includeAcr := range []bool{false, true} {
			t.Run(monitoring.name+"/acr-"+strconvBool(includeAcr), func(t *testing.T) {
				dir := t.TempDir()
				agent := byoTerraformPrebuiltAgent("")
				if includeAcr {
					agent = byoTerraformSourceAgent(false)
				}
				mustWriteFile(t, filepath.Join(dir, "azure.yaml"),
					byoTerraformProjectYAML(agent, monitoring.yaml))
				withCapturedStdout(t, func() {
					require.NoError(t, ejectInfra(dir, project.TerraformProviderName))
				})
				run := func(arguments ...string) {
					t.Helper()
					//nolint:gosec // This opt-in test explicitly selects the Terraform executable.
					cmd := exec.CommandContext(t.Context(), terraform, arguments...)
					cmd.Dir = filepath.Join(dir, "infra")
					output, err := cmd.CombinedOutput()
					require.NoError(t, err, "%s", output)
					t.Logf("%s", output)
				}
				run("init", "-backend=false", "-input=false", "-no-color")
				run("validate", "-no-color")
			})
		}
	}
}

func TestEjectInfra_BYOAKSTerraformStandardOutputs(t *testing.T) {
	t.Setenv(synthesis.BYOAKSEnvVar, "true")
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"),
		byoTerraformProjectYAML(byoTerraformSourceAgent(false), "    monitoring: {enabled: false}\n"))
	withCapturedStdout(t, func() {
		require.NoError(t, ejectInfra(dir, project.TerraformProviderName))
	})
	outputs, err := os.ReadFile(filepath.Join(dir, "infra", "outputs.tf")) //nolint:gosec // test-owned path
	require.NoError(t, err)
	for _, name := range []string{
		"AZURE_RESOURCE_GROUP",
		"AZURE_FOUNDRY_RESOURCE_GROUP",
		"AZURE_AI_PROJECT_ID",
		"AZURE_AI_ACCOUNT_NAME",
		"AZURE_AI_PROJECT_NAME",
		"AZURE_OPENAI_ENDPOINT",
		"FOUNDRY_PROJECT_ENDPOINT",
		"AZURE_CONTAINER_REGISTRY_ENDPOINT",
		"AZURE_CONTAINER_REGISTRY_RESOURCE_ID",
		"AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
	} {
		assert.Contains(t, string(outputs), `output "`+name+`"`)
	}
}

func TestEjectInfra_BYOAKSTerraformRejectsOutOfScopeInputs(t *testing.T) {
	t.Setenv(synthesis.BYOAKSEnvVar, "true")
	cases := []struct {
		name, projectYAML string
		env               map[string]string
		code              string
	}{
		{
			name: "supplied storage",
			projectYAML: strings.Replace(
				byoTerraformProjectYAML(byoTerraformSourceAgent(false), "    monitoring: {enabled: false}\n"),
				"      clusterResourceId: "+byoTerraformClusterID,
				"      clusterResourceId: "+byoTerraformClusterID+
					"\n      storageAccountResourceId: /subscriptions/00000000-0000-0000-0000-000000000001/"+
					"resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/storage",
				1,
			),
			code: exterrors.CodeInvalidParameter,
		},
		{
			name: "code configuration",
			projectYAML: byoTerraformProjectYAML(`  worker:
    host: azure.ai.agent
    kind: hosted
    project: .
    codeConfiguration:
      runtime: python
      entryPoint: main.py
`, "    monitoring: {enabled: false}\n"),
			code: exterrors.CodeInvalidServiceConfig,
		},
		{
			name: "layers",
			projectYAML: strings.Replace(
				byoTerraformProjectYAML(byoTerraformSourceAgent(false), "    monitoring: {enabled: false}\n"),
				"infra:\n  provider: microsoft.foundry",
				"infra:\n  layers:\n    - name: app\n      path: infra/app\n      provider: bicep",
				1,
			),
			code: exterrors.CodeInfraEjectLayersUnsupported,
		},
		{
			name: "custom path",
			projectYAML: strings.Replace(
				byoTerraformProjectYAML(byoTerraformSourceAgent(false), "    monitoring: {enabled: false}\n"),
				"  provider: microsoft.foundry",
				"  provider: microsoft.foundry\n  path: custom-infra",
				1,
			),
			code: exterrors.CodeInfraEjectCustomInfraPath,
		},
		{
			name: "external source registry",
			projectYAML: byoTerraformProjectYAML(
				byoTerraformSourceAgent(false), "    monitoring: {enabled: false}\n"),
			env: map[string]string{
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "/subscriptions/00000000-0000-0000-0000-000000000001/" +
					"resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/external",
			},
			code: exterrors.CodeInvalidParameter,
		},
		{
			name: "same resource group",
			projectYAML: strings.Replace(
				byoTerraformProjectYAML(byoTerraformSourceAgent(false), "    monitoring: {enabled: false}\n"),
				byoTerraformClusterID,
				"/subscriptions/00000000-0000-0000-0000-000000000001/resourceGroups/rg-foundry/"+
					"providers/Microsoft.ContainerService/managedClusters/aks",
				1,
			),
			env: map[string]string{
				"AZURE_SUBSCRIPTION_ID": "00000000-0000-0000-0000-000000000001",
				"AZURE_RESOURCE_GROUP":  "rg-foundry",
			},
			code: exterrors.CodeInvalidParameter,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "azure.yaml")
			mustWriteFile(t, path, tt.projectYAML)
			err := ejectInfra(dir, project.TerraformProviderName, tt.env)
			require.Error(t, err)
			local, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected structured error, got %T: %v", err, err)
			assert.Equal(t, tt.code, local.Code)
			require.NoDirExists(t, filepath.Join(dir, "infra"))
			raw, readErr := os.ReadFile(path) //nolint:gosec // test-owned path
			require.NoError(t, readErr)
			assert.Equal(t, tt.projectYAML, string(raw))
		})
	}
}

func byoTerraformProjectYAML(agent, monitoring string) string {
	return `name: byo-aks
infra:
  provider: microsoft.foundry
services:
  project:
    host: azure.ai.project
    agentHosting:
      clusterResourceId: ` + byoTerraformClusterID + `
` + monitoring + `    deployments: []
` + agent
}

func byoTerraformSourceAgent(remote bool) string {
	return `  worker:
    host: azure.ai.agent
    kind: hosted
    project: .
    language: docker
    docker:
      remoteBuild: ` + strconvBool(remote) + `
`
}

func byoTerraformPrebuiltAgent(registryConnection string) string {
	connection := ""
	if registryConnection != "" {
		connection = "    registryConnectionId: " + registryConnection + "\n"
	}
	return `  worker:
    host: azure.ai.agent
    kind: hosted
    project: .
    image: ghcr.io/example/agent:latest
` + connection + `    docker:
      imagePassthrough: true
`
}

func strconvBool(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

func readGeneratedInfraFiles(t *testing.T, root string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	infraDir := filepath.Join(root, "infra")
	entries, err := os.ReadDir(infraDir)
	require.NoError(t, err)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		// #nosec G304 -- entry is enumerated from the test-owned temporary directory.
		content, err := os.ReadFile(filepath.Join(infraDir, entry.Name()))
		require.NoError(t, err)
		files[entry.Name()] = content
	}
	return files
}

func generatedInfraHashes(files map[string][]byte) map[string]string {
	hashes := make(map[string]string, len(files))
	for name, content := range files {
		hash := sha256.Sum256(content)
		hashes[name] = hex.EncodeToString(hash[:])
	}
	return hashes
}

func mapsKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

func mustReadEmbeddedTerraformFile(t *testing.T, path string) []byte {
	t.Helper()
	content, err := synthesis.TerraformBYOAKSTemplatesFS().ReadFile(path)
	require.NoError(t, err)
	return content
}
