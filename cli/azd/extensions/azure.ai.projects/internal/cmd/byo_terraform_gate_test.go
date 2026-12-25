// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
