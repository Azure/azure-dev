// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package provisioning

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/synthesis"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

const byoTerraformCheckClusterID = "/subscriptions/00000000-0000-0000-0000-000000000002/" +
	"resourceGroups/rg-aks/providers/Microsoft.ContainerService/managedClusters/aks"

func TestValidateBYOAKSTerraformProjectIsolation(t *testing.T) {
	cases := []struct {
		name, provider, marker, infra, raw string
		hosting, invalid, layers, network  bool
		projectRef                         bool
		terraformFile                      bool
		feature                            string
		wantCode                           string
	}{
		{name: "ordinary terraform", provider: TerraformProviderName},
		{
			name:  "ordinary terraform custom path",
			infra: "infra:\n  provider: terraform\n  path: .\n",
		},
		{
			name: "ordinary marker without hosting", provider: TerraformProviderName,
			marker: synthesis.FoundryTerraformV1,
		},
		{name: "bicep hosting", provider: BicepProviderName, hosting: true},
		{name: "native hosting", provider: FoundryProviderName, hosting: true},
		{name: "bicep invalid hosting remains isolated", provider: BicepProviderName, invalid: true},
		{name: "native invalid hosting remains isolated", provider: FoundryProviderName, invalid: true},
		{
			name: "native foundry with terraform app layer", hosting: true,
			infra: "infra:\n  provider: microsoft.foundry\n  layers:\n" +
				"    - name: app\n      path: infra/app\n      provider: terraform\n" +
				"    - name: foundry\n      path: infra/foundry\n      provider: microsoft.foundry\n",
		},
		{
			name: "BYO marker without hosting", provider: TerraformProviderName,
			marker: synthesis.FoundryTerraformBYOAKSV1, feature: "true",
			wantCode: exterrors.CodeInvalidServiceConfig,
		},
		{
			name: "BYO marker with invalid hosting", provider: TerraformProviderName,
			marker: synthesis.FoundryTerraformBYOAKSV1, invalid: true, feature: "true",
			wantCode: exterrors.CodeInvalidAzureYaml,
		},
		{
			name: "missing marker", provider: TerraformProviderName, hosting: true,
			feature: "true", wantCode: exterrors.CodeInvalidServiceConfig,
		},
		{
			name: "ordinary marker", provider: TerraformProviderName, hosting: true,
			marker: synthesis.FoundryTerraformV1, feature: "true",
			wantCode: exterrors.CodeInvalidServiceConfig,
		},
		{
			name: "feature disabled", provider: TerraformProviderName, hosting: true,
			marker: synthesis.FoundryTerraformBYOAKSV1, feature: "false",
			wantCode: exterrors.CodeFeatureNotEnabled,
		},
		{
			name: "service env cannot enable", provider: TerraformProviderName, hosting: true,
			marker:   synthesis.FoundryTerraformBYOAKSV1,
			wantCode: exterrors.CodeFeatureNotEnabled,
		},
		{
			name: "enabled", provider: TerraformProviderName, hosting: true,
			marker: synthesis.FoundryTerraformBYOAKSV1, feature: "true",
		},
		{
			name: "network added after export", provider: TerraformProviderName, hosting: true, network: true,
			marker: synthesis.FoundryTerraformBYOAKSV1, feature: "true",
			wantCode: exterrors.CodeInvalidServiceConfig,
		},
		{
			name: "network from project reference", hosting: true, network: true, projectRef: true,
			marker: synthesis.FoundryTerraformBYOAKSV1, feature: "true",
			raw:      "name: gate\ninfra:\n  provider: terraform\nservices:\n  project:\n    $ref: project.yaml\n",
			wantCode: exterrors.CodeInvalidServiceConfig,
		},
		{
			name: "CRLF marker", provider: TerraformProviderName, hosting: true,
			marker: "terraform-byo-aks-v1\r\n", feature: "true",
		},
		{
			name: "auto-detected Terraform", hosting: true, terraformFile: true,
			marker: synthesis.FoundryTerraformBYOAKSV1, feature: "true",
		},
		{
			name: "auto-detected Terraform missing marker", hosting: true, terraformFile: true, feature: "true",
			wantCode: exterrors.CodeInvalidServiceConfig,
		},
		{
			name: "ordinary auto-detected Terraform", terraformFile: true,
		},
		{
			name:     "arbitrarily named Terraform layer rejected",
			provider: TerraformProviderName, hosting: true, layers: true,
			marker: synthesis.FoundryTerraformBYOAKSV1, feature: "true",
			wantCode: exterrors.CodeInvalidServiceConfig,
		},
		{
			name: "top-level project layer rejected", hosting: true, feature: "true",
			raw: "name: gate\nlayers:\n" +
				"  - name: foundry\n    infra:\n" +
				"      - name: foundry\n        provider: terraform\n        path: infra/foundry\n" +
				"    services:\n      project:\n        host: azure.ai.project\n" +
				"        agentHosting:\n          clusterResourceId: " + byoTerraformCheckClusterID + "\n",
			wantCode: exterrors.CodeInvalidServiceConfig,
		},
		{
			name:    "top-level project layer auto-detected Terraform rejected",
			hosting: true, terraformFile: true, feature: "true",
			raw: "name: gate\nlayers:\n" +
				"  - name: foundry\n    infra:\n" +
				"      - name: foundry\n        path: infra\n" +
				"    services:\n      project:\n        host: azure.ai.project\n" +
				"        agentHosting:\n          clusterResourceId: " + byoTerraformCheckClusterID + "\n",
			wantCode: exterrors.CodeInvalidServiceConfig,
		},
		{
			name: "top-level native Foundry layer exempt", hosting: true,
			raw: "name: gate\nlayers:\n" +
				"  - name: foundry\n    infra:\n" +
				"      - name: foundry\n        provider: microsoft.foundry\n        path: infra/foundry\n" +
				"    services:\n      project:\n        host: azure.ai.project\n" +
				"        agentHosting:\n          clusterResourceId: " + byoTerraformCheckClusterID + "\n",
		},
		{
			name:    "unrelated native layer does not exempt Terraform hosting layer",
			hosting: true, feature: "true",
			raw: "name: gate\nlayers:\n" +
				"  - name: hosting\n    infra:\n" +
				"      - name: hosting\n        provider: terraform\n        path: infra/hosting\n" +
				"    services:\n      project:\n        host: azure.ai.project\n" +
				"        agentHosting:\n          clusterResourceId: " + byoTerraformCheckClusterID + "\n" +
				"  - name: native\n    infra:\n" +
				"      - name: native\n        provider: microsoft.foundry\n        path: infra/native\n" +
				"    services:\n      other:\n        host: containerapp\n",
			wantCode: exterrors.CodeInvalidServiceConfig,
		},
		{
			name:    "empty top-level layers do not auto-detect stray Terraform",
			hosting: true, terraformFile: true,
			raw: "name: gate\nlayers: []\n",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(synthesis.BYOAKSEnvVar, tt.feature)
			root := t.TempDir()
			hostingYAML := ""
			properties := map[string]any{}
			if tt.hosting {
				hostingYAML = "    agentHosting:\n      clusterResourceId: " + byoTerraformCheckClusterID + "\n"
				properties["agentHosting"] = map[string]any{"clusterResourceId": byoTerraformCheckClusterID}
			} else if tt.invalid {
				hostingYAML = "    agentHosting:\n      clusterResourceId: {}\n"
				properties["agentHosting"] = map[string]any{"clusterResourceId": map[string]any{}}
			}
			if tt.network {
				properties["network"] = map[string]any{
					"peSubnet": map[string]any{"vnet": "${VNET_ID}", "name": "endpoints"},
				}
			}
			infra := "infra:\n  provider: " + tt.provider + "\n"
			if tt.layers {
				infra = "infra:\n  provider: terraform\n  layers:\n    - name: infrastructure\n      path: infra/custom\n"
			} else if tt.infra != "" {
				infra = tt.infra
			}
			raw := "name: gate\n" + infra + "services:\n  project:\n    host: azure.ai.project\n" +
				hostingYAML + "    env:\n      " + synthesis.BYOAKSEnvVar + ": \"true\"\n"
			if tt.raw != "" {
				raw = tt.raw
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(raw), 0o600))
			if tt.projectRef {
				require.NoError(t, os.WriteFile(
					filepath.Join(root, "project.yaml"),
					[]byte("host: azure.ai.project\n"+
						"agentHosting:\n  clusterResourceId: "+byoTerraformCheckClusterID+"\n"+
						"network:\n  peSubnet: {vnet: \"${VNET_ID}\", name: endpoints}\n"),
					0o600,
				))
			}
			if tt.terraformFile {
				require.NoError(t, os.MkdirAll(filepath.Join(root, "infra"), 0o750))
				require.NoError(t, os.WriteFile(
					filepath.Join(root, "infra", "main.tf"),
					[]byte("# auto-detected Terraform\n"),
					0o600,
				))
			}
			if tt.marker != "" {
				require.NoError(t, os.MkdirAll(filepath.Join(root, "infra"), 0o750))
				require.NoError(t, os.WriteFile(
					filepath.Join(root, "infra", synthesis.FoundryTerraformMarker),
					[]byte(tt.marker),
					0o600,
				))
			}
			project := byoTerraformCheckProject(t, root, properties)
			err := ValidateBYOAKSTerraformProject(project)
			if tt.wantCode == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			local, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected structured error, got %T: %v", err, err)
			assert.Equal(t, tt.wantCode, local.Code)
		})
	}
}

func TestValidateBYOAKSTerraformProjectResolvesProjectRef(t *testing.T) {
	t.Setenv(synthesis.BYOAKSEnvVar, "true")
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(`name: gate
infra:
  provider: terraform
services:
  project:
    $ref: project.yaml
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "project.yaml"), []byte(
		"host: azure.ai.project\nagentHosting:\n  clusterResourceId: "+byoTerraformCheckClusterID+"\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "infra"), 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "infra", synthesis.FoundryTerraformMarker),
		[]byte(synthesis.FoundryTerraformBYOAKSV1),
		0o600,
	))

	project := byoTerraformCheckProject(t, root, map[string]any{
		"agentHosting": map[string]any{"clusterResourceId": byoTerraformCheckClusterID},
	})
	require.NoError(t, ValidateBYOAKSTerraformProject(project))
}

func TestBYOAKSTerraformCheckFailureIsBlocking(t *testing.T) {
	err := exterrors.Compatibility(
		exterrors.CodeFeatureNotEnabled,
		"preview feature disabled",
		"set the process environment switch",
	)
	response := byoAKSTerraformCheckFailure(err)
	require.Len(t, response.Results, 1)
	assert.Equal(t, BYOAKSTerraformRuleID, response.Results[0].DiagnosticId)
	assert.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_ERROR,
		response.Results[0].Severity)
	assert.Equal(t, "set the process environment switch", response.Results[0].Suggestion)
}

func byoTerraformCheckProject(
	t *testing.T,
	root string,
	properties map[string]any,
) *azdext.ProjectConfig {
	t.Helper()
	props, err := structpb.NewStruct(properties)
	require.NoError(t, err)
	return &azdext.ProjectConfig{
		Path: root,
		Services: map[string]*azdext.ServiceConfig{
			"project": {
				Name:                 "project",
				Host:                 FoundryProjectHost,
				AdditionalProperties: props,
			},
		},
	}
}
