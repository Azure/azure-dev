// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"os"
	"path/filepath"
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
	project := &azdext.ProjectConfig{Path: root}

	require.NoError(t, projectLifecycleHandler(t.Context(), nil, &azdext.ProjectEventArgs{Project: project}))
}

func TestBYOAKSTerraformMarkerIsRecognizedAsEjectedInfrastructure(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(`name: gate
infra:
  provider: terraform
services:
  project:
    host: azure.ai.project
`), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "infra"), 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "infra", synthesis.FoundryTerraformMarker),
		[]byte(synthesis.FoundryTerraformBYOAKSV1),
		0o600,
	))
	require.NoError(t, os.WriteFile(filepath.Join(root, "infra", "main.tf"), []byte(
		`resource "azapi_resource" "foundry_account" {}`+"\n"+
			`resource "azapi_resource" "project" {}`+"\n",
	), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "infra", "main.tfvars.json"), []byte("{}\n"), 0o600))
	project := &azdext.ProjectConfig{Path: root}

	found, err := projectOnDiskFoundryTemplatePresent(project)
	require.NoError(t, err)
	assert.True(t, found)
}
