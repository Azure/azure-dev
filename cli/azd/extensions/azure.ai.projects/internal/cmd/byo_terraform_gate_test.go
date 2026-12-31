// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/internal/provisioning"
	"azure.ai.projects/synthesis"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectLifecycleHandlerDoesNotDuplicateBYOTerraformValidation(t *testing.T) {
	t.Setenv(synthesis.BYOAKSEnvVar, "false")
	root := t.TempDir()
	const clusterID = "/subscriptions/00000000-0000-0000-0000-000000000002/" +
		"resourceGroups/rg-aks/providers/Microsoft.ContainerService/managedClusters/aks"
	require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(`name: gate
infra:
  provider: terraform
services:
  project:
    host: azure.ai.project
    agentHosting:
      clusterResourceId: `+clusterID+`
`), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "infra"), 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "infra", synthesis.FoundryTerraformMarker),
		[]byte(synthesis.FoundryTerraformBYOAKSV1),
		0o600,
	))
	server := &recordingProjectEnvironmentServer{
		envName: "dev",
		values:  map[string]string{projectDeploymentsEnvKey: "[]"},
	}
	client := newProjectEnvironmentClient(t, server)
	project := &azdext.ProjectConfig{
		Path: root,
		Services: map[string]*azdext.ServiceConfig{
			"project": {
				Name: "project",
				Host: aiProjectHost,
				AdditionalProperties: mustProjectProperties(t, map[string]any{
					"agentHosting": map[string]any{"clusterResourceId": clusterID},
				}),
			},
		},
	}

	require.NoError(t, projectLifecycleHandler(t.Context(), client, &azdext.ProjectEventArgs{Project: project}))
	assert.GreaterOrEqual(t, server.getValuesCalls, 1)
	assert.Empty(t, server.envNameSet)
}

func TestProjectAddTerraformExportRejectsBYOAKSBeforeWrites(t *testing.T) {
	root := t.TempDir()
	const clusterID = "/subscriptions/00000000-0000-0000-0000-000000000002/" +
		"resourceGroups/rg-aks/providers/Microsoft.ContainerService/managedClusters/aks"
	raw := []byte(`name: gate
infra:
  provider: microsoft.foundry
services:
  project:
    host: azure.ai.project
    agentHosting:
      clusterResourceId: ` + clusterID + `
`)
	require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), raw, 0o600))
	client, projectServer, _, _, _ := newSelfInitializingDeploymentClient(t, root)
	projectServer.project.Infra = &azdext.InfraOptions{Provider: provisioningFoundryProvider}
	projectServer.project.Services["project"] = &azdext.ServiceConfig{
		Name: "project",
		Host: aiProjectHost,
		AdditionalProperties: mustProjectProperties(t, map[string]any{
			"agentHosting": map[string]any{"clusterResourceId": clusterID},
		}),
	}
	projectServer.services["project"] = map[string]any{
		"host": aiProjectHost,
		"agentHosting": map[string]any{
			"clusterResourceId": clusterID,
		},
	}

	err := ejectProjectInfra(t.Context(), client, root, "project", provisioning.TerraformProviderName)
	require.Error(t, err)
	local, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInvalidParameter, local.Code)
	assert.Contains(t, local.Suggestion, "azd ai agent init --infra=terraform")
	assert.NoDirExists(t, filepath.Join(root, "infra"))
	assert.Equal(t, provisioningFoundryProvider, projectServer.project.GetInfra().GetProvider())
	//nolint:gosec // Test-owned azure.yaml path under t.TempDir().
	after, readErr := os.ReadFile(filepath.Join(root, "azure.yaml"))
	require.NoError(t, readErr)
	assert.Equal(t, raw, after)
}

func TestValidateProjectAddBYOAKSTerraform(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "project.yaml"), []byte(
		"deployments: []\nagentHosting:\n  clusterResourceId: cluster\n"), 0o600))
	for _, host := range provisioning.FoundryProvisioningServiceHosts {
		t.Run(host, func(t *testing.T) {
			project := &azdext.ProjectConfig{
				Path: root,
				Services: map[string]*azdext.ServiceConfig{
					"project": {
						Host:                 host,
						AdditionalProperties: mustProjectProperties(t, map[string]any{"$ref": "project.yaml"}),
					},
				},
			}
			require.Error(t, validateProjectAddBYOAKSTerraform(project, provisioning.TerraformProviderName))
			require.NoError(t, validateProjectAddBYOAKSTerraform(project, provisioning.BicepProviderName))
		})
	}
	require.NoError(t, validateProjectAddBYOAKSTerraform(
		&azdext.ProjectConfig{Services: map[string]*azdext.ServiceConfig{
			"project": {Host: aiProjectHost},
		}},
		provisioning.TerraformProviderName,
	))
	require.NoError(t, validateProjectAddBYOAKSTerraform(
		&azdext.ProjectConfig{Services: map[string]*azdext.ServiceConfig{
			"project": {Host: aiProjectHost},
			"legacy": {
				Host: "microsoft.foundry",
				AdditionalProperties: mustProjectProperties(t, map[string]any{
					"agentHosting": map[string]any{"clusterResourceId": "stale"},
				}),
			},
		}},
		provisioning.TerraformProviderName,
	))
}

func TestProjectAddBYOAKSTerraformRejectionDoesNotSelectEnvironment(t *testing.T) {
	for _, host := range provisioning.FoundryProvisioningServiceHosts {
		t.Run(host, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			t.Setenv("AZD_EXEC_PROJECT_DIR", root)
			require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(`name: gate
services:
  project:
    host: `+host+`
    $ref: project.yaml
`), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(root, "project.yaml"), []byte(
				"deployments: []\nagentHosting:\n  clusterResourceId: cluster\n"), 0o600))
			client, projectServer, environmentServer, _, _ := newSelfInitializingDeploymentClient(t, root)
			projectServer.project.Services["project"] = &azdext.ServiceConfig{
				Name:                 host,
				Host:                 host,
				AdditionalProperties: mustProjectProperties(t, map[string]any{"$ref": "project.yaml"}),
			}
			projectServer.services["project"] = map[string]any{"host": host, "$ref": "project.yaml"}
			action := &ProjectAddAction{
				client: client,
				flags:  &projectAddFlags{infra: provisioning.TerraformProviderName},
				extCtx: &azdext.ExtensionContext{Environment: "other"},
				stdout: io.Discard,
				stderr: io.Discard,
			}

			err := action.Run(t.Context())
			require.Error(t, err)
			local, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			assert.Equal(t, exterrors.CodeInvalidParameter, local.Code)
			assert.Equal(t, "test", environmentServer.current)
			assert.NoDirExists(t, filepath.Join(root, "infra"))
		})
	}
}

func TestBYOAKSTerraformMarkerIsRecognizedAsEjectedInfrastructure(t *testing.T) {
	for _, version := range []string{
		synthesis.FoundryTerraformV1,
		synthesis.FoundryTerraformBYOAKSV1,
	} {
		for _, lineEnding := range []string{"LF", "CRLF"} {
			t.Run(strings.TrimSpace(version)+"/"+lineEnding, func(t *testing.T) {
				root := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(`name: gate
infra:
  provider: terraform
services:
  project:
    host: azure.ai.project
`), 0o600))
				require.NoError(t, os.MkdirAll(filepath.Join(root, "infra"), 0o750))
				marker := version
				if lineEnding == "CRLF" {
					marker = strings.ReplaceAll(marker, "\n", "\r\n")
				}
				require.NoError(t, os.WriteFile(
					filepath.Join(root, "infra", synthesis.FoundryTerraformMarker),
					[]byte(marker),
					0o600,
				))
				require.NoError(t, os.WriteFile(filepath.Join(root, "infra", "main.tf"), []byte(
					`resource "azapi_resource" "foundry_account" {}`+"\n"+
						`resource "azapi_resource" "project" {}`+"\n",
				), 0o600))
				require.NoError(t, os.WriteFile(
					filepath.Join(root, "infra", "main.tfvars.json"),
					[]byte("{}\n"),
					0o600,
				))
				project := &azdext.ProjectConfig{Path: root}

				found, err := projectOnDiskFoundryTemplatePresent(project)
				require.NoError(t, err)
				assert.True(t, found)
			})
		}
	}
}
