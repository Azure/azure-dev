// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"azure.ai.projects/synthesis"
	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/inittelemetry"
	"azureaiagent/internal/project"
	"azureaiagent/internal/testutil"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// validFoundryAzureYAML returns an azure.yaml payload exercising the
// synthesizer's two derived parameters: deployments and includeAcr.
// Container deployment via the `docker:` block forces includeAcr=true.
const validFoundryAzureYAML = `name: my-project
metadata:
  template: azure.ai.agents
infra:
  provider: microsoft.foundry
services:
  my-foundry:
    host: azure.ai.project
    deployments:
      - name: gpt-4-1-mini
        model:
          name: gpt-4.1-mini
          format: OpenAI
          version: "2024-07-18"
        sku:
          name: GlobalStandard
          capacity: 50
    agents:
      - name: my-agent
        docker:
          path: src/my-agent
`

type missingEjectEnvironmentServer struct {
	azdext.UnimplementedEnvironmentServiceServer
	err          error
	currentCalls atomic.Int32
	getCalls     atomic.Int32
}

func (s *missingEjectEnvironmentServer) GetCurrent(
	context.Context, *azdext.EmptyRequest,
) (*azdext.EnvironmentResponse, error) {
	s.currentCalls.Add(1)
	return nil, s.err
}

func (s *missingEjectEnvironmentServer) Get(
	context.Context, *azdext.GetEnvironmentRequest,
) (*azdext.EnvironmentResponse, error) {
	s.getCalls.Add(1)
	return nil, s.err
}

func TestStandaloneInfraEjectWithoutDefaultEnvironment(t *testing.T) {
	for _, provider := range []string{"bicep", "terraform"} {
		for _, manifestName := range []string{"azure.yaml", "azure.yml"} {
			for _, test := range []struct {
				name, selected string
				err            error
				wantSuccess    bool
			}{
				{"missing default", "", status.Error(codes.Unknown, "default environment not found"), true},
				{"missing explicit", "dev", status.Error(codes.Unknown, "default environment not found"), false},
				{"other unknown", "", status.Error(codes.Unknown, "environment unavailable"), false},
				{"different status", "", status.Error(codes.PermissionDenied, "default environment not found"), false},
			} {
				t.Run(provider+"/"+manifestName+"/"+test.name, func(t *testing.T) {
					clearPreviewProcess(t)
					t.Setenv("AZD_EXEC_PROJECT_DIR", "")
					t.Setenv("AZD_ENVIRONMENT", test.selected)
					root := t.TempDir()
					t.Chdir(root)
					manifest := []byte("name: test\nservices:\n  ai-project:\n    host: azure.ai.project\n")
					path := filepath.Join(root, manifestName)
					require.NoError(t, os.WriteFile(path, manifest, 0o600))
					env := &missingEjectEnvironmentServer{err: test.err}
					t.Setenv("AZD_SERVER", newTestAzdServer(t, env, nil))
					_, err := executeRoot(t, "init", "--infra="+provider, "--no-prompt")
					if test.selected == "" {
						require.EqualValues(t, 1, env.currentCalls.Load())
						require.Zero(t, env.getCalls.Load())
					} else {
						require.Zero(t, env.currentCalls.Load())
						require.EqualValues(t, 1, env.getCalls.Load())
					}
					require.NoDirExists(t, filepath.Join(root, ".azure"))
					if !test.wantSuccess {
						require.ErrorContains(t, err, "read active azd environment for infrastructure eject")
						require.Equal(t, status.Code(test.err), status.Code(err))
						after, readErr := os.ReadFile(path)
						require.NoError(t, readErr)
						require.Equal(t, manifest, after)
						require.NoDirExists(t, filepath.Join(root, "infra"))
						return
					}
					require.NoError(t, err)
					file := "main.bicep"
					if provider == "terraform" {
						file = "main.tf"
					}
					require.FileExists(t, filepath.Join(root, "infra", file))
					if manifestName == "azure.yml" {
						require.NoFileExists(t, filepath.Join(root, "azure.yaml"))
					}
				})
			}
		}
	}
}

func TestEjectInfra_RefusesWhenAzureYamlMissing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)

	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok, "expected structured azdext.LocalError, got %T: %v", err, err)
	assert.Equal(t, exterrors.CodeInfraEjectAzureYamlMissing, localErr.Code)
	assert.Contains(t, localErr.Message, "azure.yaml not found")
	assert.NotEmpty(t, localErr.Suggestion)

	// Refusal must not produce ./infra/.
	_, statErr := os.Stat(filepath.Join(dir, "infra"))
	assert.True(t, os.IsNotExist(statErr), "infra/ must not be created on refusal")
}

func TestEjectInfra_MigratesExistingInfraToLayers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"),
		strings.Replace(validFoundryAzureYAML, "provider: microsoft.foundry", "provider: bicep", 1))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra"), 0o750))
	mustWriteFile(t, filepath.Join(dir, "infra", "main.bicep"), "// existing infrastructure\n")

	err := ejectInfra(dir, "bicep")
	require.NoError(t, err)

	existing, err := os.ReadFile(filepath.Join(dir, "infra", "main.bicep")) //nolint:gosec // temp test path
	require.NoError(t, err)
	assert.Equal(t, "// existing infrastructure\n", string(existing))
	assert.FileExists(t, filepath.Join(dir, "infra", "foundry", "main.bicep"))

	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec // temp test path
	require.NoError(t, err)
	var doc struct {
		Infra struct {
			Provider string `yaml:"provider"`
			Layers   []struct {
				Name      string   `yaml:"name"`
				Path      string   `yaml:"path"`
				Provider  string   `yaml:"provider"`
				DependsOn []string `yaml:"dependsOn"`
			} `yaml:"layers"`
		} `yaml:"infra"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	assert.Empty(t, doc.Infra.Provider)
	require.Len(t, doc.Infra.Layers, 2)
	assert.Equal(t, "infra", doc.Infra.Layers[0].Name)
	assert.Equal(t, "infra", doc.Infra.Layers[0].Path)
	assert.Equal(t, "bicep", doc.Infra.Layers[0].Provider)
	assert.Equal(t, "foundry", doc.Infra.Layers[1].Name)
	assert.Equal(t, "infra/foundry", doc.Infra.Layers[1].Path)
	assert.Equal(t, "microsoft.foundry", doc.Infra.Layers[1].Provider)
	assert.Empty(t, doc.Infra.Layers[0].DependsOn)
	assert.Empty(t, doc.Infra.Layers[1].DependsOn)

	params, err := os.ReadFile(filepath.Join(dir, "infra", "foundry", "main.parameters.json")) //nolint:gosec
	require.NoError(t, err)
	var paramsDoc struct {
		Parameters map[string]struct {
			Value any `json:"value"`
		} `json:"parameters"`
	}
	require.NoError(t, json.Unmarshal(params, &paramsDoc))
	assert.Equal(t, "${AZURE_LOCATION}", paramsDoc.Parameters["location"].Value)
	assert.Equal(t, "${AZURE_AI_PROJECT_NAME=${AZURE_ENV_NAME}}", paramsDoc.Parameters["foundryProjectName"].Value)
	assert.Equal(t, "${AZURE_FOUNDRY_RESOURCE_GROUP=rg-${AZURE_ENV_NAME}-foundry}",
		paramsDoc.Parameters["resourceGroupName"].Value)
	assert.Equal(t, "${AZD_RESOURCE_TOKEN_SALT}", paramsDoc.Parameters["resourceTokenSalt"].Value)
	assert.NotContains(t, paramsDoc.Parameters, "principalId")
	assert.NotContains(t, paramsDoc.Parameters, "principalType")
}

func TestEjectInfra_PreservesExistingInfraNameWhenMigratingToLayers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  name: existing
  provider: bicep
  path: infra/existing
services:
  my-foundry:
    host: azure.ai.project
`)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra", "existing"), 0o750))
	mustWriteFile(t, filepath.Join(dir, "infra", "existing", "main.bicep"), "// existing\n")

	require.NoError(t, ejectInfra(dir, "bicep"))
	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec
	require.NoError(t, err)
	var doc struct {
		Infra struct {
			Layers []struct {
				Name      string   `yaml:"name"`
				Provider  string   `yaml:"provider"`
				DependsOn []string `yaml:"dependsOn"`
			} `yaml:"layers"`
		} `yaml:"infra"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	require.Len(t, doc.Infra.Layers, 2)
	assert.Equal(t, "existing", doc.Infra.Layers[0].Name)
	assert.Equal(t, "foundry", doc.Infra.Layers[1].Name)
	assert.Equal(t, "microsoft.foundry", doc.Infra.Layers[1].Provider)
	assert.Empty(t, doc.Infra.Layers[1].DependsOn)
}

func TestEjectInfra_PreservesAllRootInfraProperties(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  name: existing
  provider: custom.platform
  path: infra/existing
  module: platform
  deploymentStacks:
    actionOnUnmanage:
      resources: delete
  config:
    nested:
      enabled: true
  futureProperty:
    value: preserved
services:
  my-foundry:
    host: azure.ai.project
`)

	require.NoError(t, ejectInfra(dir, "bicep"))
	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	layers := doc["infra"].(map[string]any)["layers"].([]any)
	existing := layers[0].(map[string]any)
	assert.Equal(t, "existing", existing["name"])
	assert.Equal(t, "infra/existing", existing["path"])
	assert.Equal(t, "custom.platform", existing["provider"])
	assert.Equal(t, "platform", existing["module"])
	assert.Equal(t, "delete", existing["deploymentStacks"].(map[string]any)["actionOnUnmanage"].(map[string]any)["resources"])
	assert.Equal(t, true, existing["config"].(map[string]any)["nested"].(map[string]any)["enabled"])
	assert.Equal(t, "preserved", existing["futureProperty"].(map[string]any)["value"])
}

func TestEjectInfra_ExistingFoundryLayerReportsAlreadyExists(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	yamlBody := `name: my-project
infra:
  provider: bicep
  layers:
    - name: app
      path: infra/app
    - name: foundry
      path: infra/foundry
      provider: microsoft.foundry
services:
  my-foundry:
    host: azure.ai.project
`
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), yamlBody)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra", "foundry"), 0o750))
	mustWriteFile(t, filepath.Join(dir, "infra", "foundry", "main.bicep"), "// existing Foundry\n")

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInfraEjectExists, localErr.Code)
	assert.Contains(t, localErr.Message, "Foundry infrastructure layer \"foundry\" already exists")
	assert.Contains(t, localErr.Message, "./infra/foundry")
}

func TestEjectInfra_RefusesFoundryProviderUnderDifferentLayerName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	yamlBody := `name: my-project
infra:
  provider: bicep
  layers:
    - name: app
      path: infra/app
    - name: ai
      path: infra/ai
      provider: microsoft.foundry
services:
  my-foundry:
    host: azure.ai.project
`
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), yamlBody)

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Contains(t, localErr.Message, "already exists as layer \"ai\"")
	assert.NoDirExists(t, filepath.Join(dir, "infra", "foundry"))
}

func TestEjectInfra_RefusesEditedGeneratedTerraformRoot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	yamlBody := `name: my-project
infra:
  provider: terraform
services:
  my-foundry:
    host: azure.ai.project
`
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), yamlBody)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra"), 0o750))
	mustWriteFile(t, filepath.Join(dir, "infra", "main.tf"), "# edited generated terraform\n")
	mustWriteFile(t, filepath.Join(dir, "infra", "main.tfvars.json"), "{}\n")
	mustWriteFile(t, filepath.Join(dir, "infra", foundryTerraformMarker), foundryTerraformV1)

	err := ejectInfra(dir, "terraform")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInfraEjectExists, localErr.Code)
	assert.Contains(t, localErr.Message, "Foundry infrastructure already exists")
	assert.NoDirExists(t, filepath.Join(dir, "infra", "foundry"))
}

func TestEjectInfra_MigratesOrdinaryTerraformProjectWithTfvars(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: terraform
services:
  my-foundry:
    host: azure.ai.project
`)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra"), 0o750))
	mustWriteFile(t, filepath.Join(dir, "infra", "main.tf"), "resource \"azurerm_resource_group\" \"app\" {}\n")
	mustWriteFile(t, filepath.Join(dir, "infra", "main.tfvars.json"), "{}\n")

	require.NoError(t, ejectInfra(dir, "terraform"))
	assert.FileExists(t, filepath.Join(dir, "infra", "main.tf"))
	assert.FileExists(t, filepath.Join(dir, "infra", "foundry", "main.tf"))
	assert.FileExists(t, filepath.Join(dir, "infra", "foundry", foundryTerraformMarker))
	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec
	require.NoError(t, err)
	assert.Contains(t, string(raw), "provider: terraform")
	assert.Contains(t, string(raw), "path: infra/foundry")
}

func TestEjectInfra_RefusesUnknownTerraformMarker(t *testing.T) {
	for _, marker := range []string{"terraform-v2\n", "edited\n", ""} {
		t.Run(strings.TrimSpace(marker), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			yamlBody := `name: my-project
infra:
  provider: terraform
services:
  my-foundry:
    host: azure.ai.project
`
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"), yamlBody)
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra"), 0o750))
			mustWriteFile(t, filepath.Join(dir, "infra", "main.tf"), "# user edited\n")
			mustWriteFile(t, filepath.Join(dir, "infra", foundryTerraformMarker), marker)

			err := ejectInfra(dir, "terraform")
			require.Error(t, err)
			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			assert.Equal(t, exterrors.CodeInfraEjectMarkerInvalid, localErr.Code)
			assert.Contains(t, localErr.Message, "unsupported or edited")
			assert.NoDirExists(t, filepath.Join(dir, "infra", "foundry"))
			raw, readErr := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec
			require.NoError(t, readErr)
			assert.Equal(t, yamlBody, string(raw))
		})
	}
}

func TestEjectInfra_RefusesNonRegularTerraformMarker(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: terraform
services:
  my-foundry:
    host: azure.ai.project
`)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra", foundryTerraformMarker), 0o750))
	mustWriteFile(t, filepath.Join(dir, "infra", "main.tf"), "# user edited\n")

	err := ejectInfra(dir, "terraform")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInfraEjectMarkerInvalid, localErr.Code)
	assert.Contains(t, localErr.Message, "not a regular file")
}

func TestEjectInfra_RefusesExplicitFilelessBuiltInProvider(t *testing.T) {
	for _, provider := range []string{"bicep", "terraform"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			yamlBody := `name: my-project
infra:
  provider: ` + provider + `
services:
  my-foundry:
    host: azure.ai.project
`
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"), yamlBody)

			err := ejectInfra(dir, "bicep")
			require.Error(t, err)
			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			assert.Equal(t, exterrors.CodeInvalidAzureYaml, localErr.Code)
			assert.Contains(t, localErr.Message, "contains no matching entry point")
			assert.NoDirExists(t, filepath.Join(dir, "infra", "foundry"))
			raw, readErr := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec
			require.NoError(t, readErr)
			assert.Equal(t, yamlBody, string(raw))
		})
	}
}

func TestEjectInfra_RefusesExistingFoundryEject(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), validFoundryAzureYAML)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra"), 0o750))
	mustWriteFile(t, filepath.Join(dir, "infra", "main.bicep"), "// existing project bicep\n")

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInfraEjectExists, localErr.Code)
	assert.Contains(t, localErr.Message, "Foundry infrastructure already exists")
	assert.Contains(t, localErr.Message, "./infra")
	existing, err := os.ReadFile(filepath.Join(dir, "infra", "main.bicep")) //nolint:gosec // temp test path
	require.NoError(t, err)
	assert.Equal(t, "// existing project bicep\n", string(existing))
	assert.NoDirExists(t, filepath.Join(dir, "infra", "foundry"))
}

func TestEjectInfra_FoundryProjectWithEmptyInfraDirectoryUsesLegacyLayout(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), validFoundryAzureYAML)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra"), 0o750))

	require.NoError(t, ejectInfra(dir, "bicep"))
	assert.FileExists(t, filepath.Join(dir, "infra", "main.bicep"))
	assert.NoDirExists(t, filepath.Join(dir, "infra", "foundry"))

	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec // temp test path
	require.NoError(t, err)
	assert.Equal(t, validFoundryAzureYAML, string(raw))
}

func TestEjectInfra_RefusesNonEmptyInfraWithoutEntrypoint(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), validFoundryAzureYAML)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra"), 0o750))
	mustWriteFile(t, filepath.Join(dir, "infra", "README.md"), "user-owned infrastructure notes\n")

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInvalidAzureYaml, localErr.Code)
	assert.Contains(t, localErr.Message, "no detectable entry point")
	assert.NoFileExists(t, filepath.Join(dir, "infra", "main.bicep"))
}

func TestEjectInfra_AppendsFoundryLayer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: bicep
  layers:
    - name: platform
      path: infra/platform
      module: platform
services:
  my-foundry:
    host: azure.ai.project
`)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra", "platform"), 0o750))
	mustWriteFile(t, filepath.Join(dir, "infra", "platform", "platform.bicep"), "// platform\n")

	require.NoError(t, ejectInfra(dir, "bicep"))
	assert.FileExists(t, filepath.Join(dir, "infra", "foundry", "main.bicep"))

	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec // temp test path
	require.NoError(t, err)
	var doc struct {
		Infra struct {
			Provider string `yaml:"provider"`
			Layers   []struct {
				Name      string   `yaml:"name"`
				Path      string   `yaml:"path"`
				Module    string   `yaml:"module"`
				Provider  string   `yaml:"provider"`
				DependsOn []string `yaml:"dependsOn"`
			} `yaml:"layers"`
		} `yaml:"infra"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	assert.Equal(t, "bicep", doc.Infra.Provider)
	require.Len(t, doc.Infra.Layers, 2)
	assert.Equal(t, "platform", doc.Infra.Layers[0].Name)
	assert.Equal(t, "platform", doc.Infra.Layers[0].Module)
	assert.Equal(t, "foundry", doc.Infra.Layers[1].Name)
	assert.Equal(t, "infra/foundry", doc.Infra.Layers[1].Path)
	assert.Equal(t, "microsoft.foundry", doc.Infra.Layers[1].Provider)
	assert.Empty(t, doc.Infra.Layers[0].DependsOn)
	assert.Empty(t, doc.Infra.Layers[1].DependsOn)
}

func TestEjectInfra_RefusesExistingLayerWithoutPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	yamlBody := `name: my-project
infra:
  provider: bicep
  layers:
    - name: app
services:
  my-foundry:
    host: azure.ai.project
`
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), yamlBody)

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInvalidAzureYaml, localErr.Code)
	assert.Contains(t, localErr.Message, "must declare path")
	assert.NoDirExists(t, filepath.Join(dir, "infra", "foundry"))
	raw, readErr := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec
	require.NoError(t, readErr)
	assert.Equal(t, yamlBody, string(raw))
}

func TestEjectInfra_MigratesFilelessCustomProviderToLayer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: custom.platform
services:
  my-foundry:
    host: azure.ai.project
`)

	require.NoError(t, ejectInfra(dir, "bicep"))
	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec
	require.NoError(t, err)
	assert.Contains(t, string(raw), "provider: custom.platform")
	assert.Contains(t, string(raw), "provider: microsoft.foundry")
	assert.FileExists(t, filepath.Join(dir, "infra", "foundry", "main.bicep"))
}

func TestEjectInfra_HonorsExistingBicepLayerPathAndModule(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: bicep
  layers:
    - name: app
      path: infra/app
    - name: foundry
      path: custom/foundry
      module: project
      provider: microsoft.foundry
      dependsOn: [app]
services:
  my-foundry:
    host: azure.ai.project
`)

	require.NoError(t, ejectInfra(dir, "bicep"))
	assert.FileExists(t, filepath.Join(dir, "custom", "foundry", "project.bicep"))
	assert.FileExists(t, filepath.Join(dir, "custom", "foundry", "project.parameters.json"))
	assert.NoFileExists(t, filepath.Join(dir, "custom", "foundry", "main.bicep"))
}

func TestEjectInfra_ModuleNamedMonitoringDoesNotCollideWithMonitoringTemplate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: bicep
  layers:
    - name: app
      path: infra/app
    - name: foundry
      path: infra/foundry
      module: monitoring
      provider: microsoft.foundry
      dependsOn: [app]
services:
  my-foundry:
    host: azure.ai.project
`)

	require.NoError(t, ejectInfra(dir, "bicep"))
	entrypoint, err := os.ReadFile(filepath.Join(dir, "infra", "foundry", "monitoring.bicep"))
	require.NoError(t, err)
	moduleTemplate, err := os.ReadFile(filepath.Join(dir, "infra", "foundry", "modules", "monitoring.bicep"))
	require.NoError(t, err)
	embedded, err := fs.ReadFile(synthesis.TemplatesFS(), "templates/modules/monitoring.bicep")
	require.NoError(t, err)
	mainTemplate, err := synthesis.RenderBicepTemplate("templates/main.bicep", false)
	require.NoError(t, err)

	assert.Equal(t, string(mainTemplate), string(entrypoint), "entrypoint must stay the renamed main.bicep")
	assert.Equal(t, string(embedded), string(moduleTemplate), "monitoring module must be the embedded template")
	assert.Contains(t, string(entrypoint), "modules/monitoring.bicep")
	assert.FileExists(t, filepath.Join(dir, "infra", "foundry", "monitoring.parameters.json"))
}

func TestEjectInfra_RefusesNonEmptyDeclaredFoundryTarget(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	yamlBody := `name: my-project
infra:
  provider: bicep
  layers:
    - name: app
      path: infra/app
    - name: foundry
      path: custom/foundry
      provider: microsoft.foundry
services:
  my-foundry:
    host: azure.ai.project
`
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), yamlBody)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "custom", "foundry"), 0o750))
	mustWriteFile(t, filepath.Join(dir, "custom", "foundry", "README.md"), "user content\n")

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInfraEjectExists, localErr.Code)
	assert.Contains(t, localErr.Message, "Foundry infrastructure layer \"foundry\" already exists")
	assert.NoFileExists(t, filepath.Join(dir, "custom", "foundry", "main.bicep"))
}

func TestAzureYAMLUnchanged(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "azure.yaml")
	mustWriteFile(t, path, "name: original\n")

	unchanged, err := azureYAMLUnchanged(path, []byte("name: original\n"))
	require.NoError(t, err)
	assert.True(t, unchanged)

	mustWriteFile(t, path, "name: changed\n")
	unchanged, err = azureYAMLUnchanged(path, []byte("name: original\n"))
	require.NoError(t, err)
	assert.False(t, unchanged)
}

func TestEjectInfra_RefusesInheritedBicepFoundryLayerProvider(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: bicep
  layers:
    - name: app
      path: infra/app
    - name: foundry
      path: infra/foundry
services:
  my-foundry:
    host: azure.ai.project
`)

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Contains(t, localErr.Message, "already uses provider \"bicep\"")
	assert.NoDirExists(t, filepath.Join(dir, "infra", "foundry"))
	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "microsoft.foundry")
}

func TestEjectInfra_AppendsIndependentFoundryLayer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: bicep
  layers:
    - name: network
      path: infra/network
    - name: app
      path: infra/app
      dependsOn: [network]
services:
  my-foundry:
    host: azure.ai.project
`)

	require.NoError(t, ejectInfra(dir, "bicep"))
	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec // temp test path
	require.NoError(t, err)
	var doc struct {
		Infra struct {
			Layers []struct {
				Name      string   `yaml:"name"`
				DependsOn []string `yaml:"dependsOn"`
			} `yaml:"layers"`
		} `yaml:"infra"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	require.Len(t, doc.Infra.Layers, 3)
	assert.Empty(t, doc.Infra.Layers[0].DependsOn)
	assert.Equal(t, []string{"network"}, doc.Infra.Layers[1].DependsOn)
	assert.Empty(t, doc.Infra.Layers[2].DependsOn)
}

func TestEjectInfra_PreservesExistingLayerHooksAndDependencies(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: bicep
  layers:
    - name: network
      path: infra/network
      hooks:
        postprovision:
          - run: azd env set VNET_ID value
    - name: app
      path: infra/app
      dependsOn: [network]
services:
  my-foundry:
    host: azure.ai.project
`)

	require.NoError(t, ejectInfra(dir, "bicep"))
	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec // temp test path
	require.NoError(t, err)
	var doc struct {
		Infra struct {
			Layers []struct {
				Name      string   `yaml:"name"`
				DependsOn []string `yaml:"dependsOn"`
				Hooks     map[string][]struct {
					Run string `yaml:"run"`
				} `yaml:"hooks"`
			} `yaml:"layers"`
		} `yaml:"infra"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	require.Len(t, doc.Infra.Layers, 3)
	assert.Equal(t, "azd env set VNET_ID value", doc.Infra.Layers[0].Hooks["postprovision"][0].Run)
	assert.Empty(t, doc.Infra.Layers[0].DependsOn)
	assert.Equal(t, []string{"network"}, doc.Infra.Layers[1].DependsOn)
	assert.Empty(t, doc.Infra.Layers[2].DependsOn)
}

func TestEjectInfra_RefusesChangingExistingBicepLayerProvider(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	yamlBody := `name: my-project
infra:
  provider: bicep
  layers:
    - name: app
      path: infra/app
    - name: foundry
      path: infra/foundry
      provider: bicep
services:
  my-foundry:
    host: azure.ai.project
`
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), yamlBody)

	err := ejectInfra(dir, "terraform")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInvalidAzureYaml, localErr.Code)
	assert.Contains(t, localErr.Message, "already uses provider")
	assert.NoDirExists(t, filepath.Join(dir, "infra", "foundry"))
}

func TestEjectInfra_RefusesExistingBicepFoundryLayer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: bicep
  layers:
    - name: app
      path: infra/app
    - name: foundry
      path: infra/foundry
      provider: bicep
services:
  my-foundry:
    host: azure.ai.project
`)

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Contains(t, localErr.Message, "already uses provider \"bicep\"")
	assert.NoDirExists(t, filepath.Join(dir, "infra", "foundry"))
}

func TestEjectInfra_AllowsNestedFoundryLayerPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: bicep
  layers:
    - name: app
      path: infra
services:
  my-foundry:
    host: azure.ai.project
`)

	require.NoError(t, ejectInfra(dir, "bicep"))
	assert.FileExists(t, filepath.Join(dir, "infra", "foundry", "main.bicep"))
}

func TestEjectInfra_MergesNonConflictingUndeclaredFoundryDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	yamlBody := `name: my-project
infra:
  provider: bicep
  layers:
    - name: app
      path: infra/app
services:
  my-foundry:
    host: azure.ai.project
`
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), yamlBody)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra", "foundry"), 0o750))
	mustWriteFile(t, filepath.Join(dir, "infra", "foundry", "README.md"), "keep me\n")

	require.NoError(t, ejectInfra(dir, "bicep"))
	assert.FileExists(t, filepath.Join(dir, "infra", "foundry", "main.bicep"))
	readme, err := os.ReadFile(filepath.Join(dir, "infra", "foundry", "README.md")) //nolint:gosec
	require.NoError(t, err)
	assert.Equal(t, "keep me\n", string(readme))
}

func TestEjectInfra_RefusesSymlinkedMergeParent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	outside := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: bicep
  layers:
    - name: app
      path: infra/app
services:
  my-foundry:
    host: azure.ai.project
`)
	target := filepath.Join(dir, "infra", "foundry")
	require.NoError(t, os.MkdirAll(target, 0o750))
	mustWriteFile(t, filepath.Join(target, "README.md"), "keep me\n")
	if err := os.Symlink(outside, filepath.Join(target, "modules")); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "symbolic link")
	assert.NoFileExists(t, filepath.Join(outside, "foundry-project.bicep"))
}

func TestRejectSymlinkedParentsRejectsRoot(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	outside := t.TempDir()
	root := filepath.Join(parent, "foundry")
	if err := os.Symlink(outside, root); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}

	err := rejectSymlinkedParents(root, filepath.Join(root, "modules"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "destination root")
}

func TestEjectInfra_RefusesGeneratedFileConflictWithoutUpdatingAzureYaml(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	yamlBody := `name: my-project
infra:
  provider: bicep
  layers:
    - name: app
      path: infra/app
services:
  my-foundry:
    host: azure.ai.project
`
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), yamlBody)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra", "foundry"), 0o750))
	mustWriteFile(t, filepath.Join(dir, "infra", "foundry", "main.bicep"), "// conflict\n")

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInfraEjectExists, localErr.Code)
	assert.Contains(t, localErr.Message, "./infra/foundry/main.bicep")

	raw, readErr := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec // temp test path
	require.NoError(t, readErr)
	assert.Equal(t, yamlBody, string(raw))
	conflict, readErr := os.ReadFile(filepath.Join(dir, "infra", "foundry", "main.bicep")) //nolint:gosec
	require.NoError(t, readErr)
	assert.Equal(t, "// conflict\n", string(conflict))
}

func TestEjectInfra_RefusesFoundryLayerOutsideProject(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  layers:
    - name: app
      path: infra/app
      provider: bicep
    - name: foundry
      path: ../foundry
      provider: microsoft.foundry
      dependsOn: [app]
services:
  my-foundry:
    host: azure.ai.project
`)

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInvalidAzureYaml, localErr.Code)
	assert.Contains(t, localErr.Message, "must not contain '..'")
	assert.NoDirExists(t, filepath.Join(filepath.Dir(dir), "foundry"))
}

func TestEjectInfra_RefusesWhenNoFoundryService(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		yaml string
	}{
		{
			name: "non-foundry services only",
			yaml: `name: my-project
services:
  webapp:
    host: containerapp
    project: src/web
`,
		},
		{
			name: "no services block at all",
			yaml: `name: my-project
infra:
  provider: microsoft.foundry
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"), tt.yaml)

			err := ejectInfra(dir, "bicep")
			require.Error(t, err)

			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected structured azdext.LocalError, got %T", err)
			assert.Equal(t, exterrors.CodeInfraEjectNoFoundryService, localErr.Code)
			assert.Contains(t, localErr.Message, "nothing to eject")

			_, statErr := os.Stat(filepath.Join(dir, "infra"))
			assert.True(t, os.IsNotExist(statErr), "infra/ must not be created on refusal")
		})
	}
}

func TestEjectInfra_RefusesWhenMultipleFoundryServices(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
services:
  agent-a:
    host: azure.ai.project
  agent-b:
    host: azure.ai.project
`)

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)

	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInfraEjectMultipleFoundryServices, localErr.Code)
	assert.Contains(t, localErr.Message, "multiple services")
	// Deterministic ordering check: matches are sorted before formatting.
	assert.Contains(t, localErr.Message, "[agent-a agent-b]")
}

func TestEjectInfra_ExistingProjectWritesEditableBicep(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: microsoft.foundry
services:
  ai-project:
    host: azure.ai.project
    endpoint: https://acct.services.ai.azure.com/api/projects/p1
    deployments: []
`)

	err := ejectInfra(dir, "bicep")
	require.NoError(t, err)

	template, err := os.ReadFile(filepath.Join(dir, "infra", "main.bicep")) //nolint:gosec
	require.NoError(t, err)
	assert.Contains(t, string(template), "existing =")
	assert.NotContains(t, string(template), "allowProjectManagement")
	assert.NotContains(t, string(template), "param acrMode")
	assert.NoFileExists(t, filepath.Join(dir, "infra", "modules", "container-registry.bicep"))
	assert.FileExists(t, filepath.Join(dir, "infra", "modules", "foundry-project.bicep"))
	assert.Contains(t, string(template), "output AZD_FOUNDRY_ACR_MODE string = 'none'")

	params, err := os.ReadFile(filepath.Join(dir, "infra", "main.parameters.json")) //nolint:gosec
	require.NoError(t, err)
	assert.Contains(t, string(params), "${AZURE_AI_PROJECT_ID}")
	assert.NotContains(t, string(params), `"acrMode"`)

	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec
	require.NoError(t, err)
	assert.Contains(t, string(raw), "provider: microsoft.foundry")
}

func TestValidateExistingProjectEjectEnvironment(t *testing.T) {
	t.Parallel()
	endpoint := "https://account.services.ai.azure.com/api/projects/project"
	resourceID := "/subscriptions/sub/resourceGroups/rg/providers/" +
		"Microsoft.CognitiveServices/accounts/account/projects/project"
	require.NoError(t, validateExistingProjectEjectEnvironment(endpoint, map[string]string{
		"FOUNDRY_PROJECT_ENDPOINT": endpoint,
		"AZURE_AI_PROJECT_ID":      resourceID,
	}))

	for _, values := range []map[string]string{
		{"AZURE_AI_PROJECT_ID": resourceID},
		{"FOUNDRY_PROJECT_ENDPOINT": endpoint},
		{"FOUNDRY_PROJECT_ENDPOINT": "https://account.services.ai.azure.com/api/projects/other"},
		{"FOUNDRY_PROJECT_ENDPOINT": endpoint, "AZURE_AI_PROJECT_ID": "/accounts/account/projects/project"},
		{"AZURE_AI_PROJECT_ID": strings.TrimSuffix(resourceID, "/project") + "/other"},
	} {
		err := validateExistingProjectEjectEnvironment(endpoint, values)
		require.Error(t, err)
		localErr, ok := errors.AsType[*azdext.LocalError](err)
		require.True(t, ok)
		assert.Equal(t, exterrors.CodeInvalidParameter, localErr.Code)
	}
}

func TestEjectInfra_ExistingProjectBicepSelectsAcrModule(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "true")

	const projectYAML = `name: my-project
infra:
  provider: microsoft.foundry
services:
  ai-project:
    host: azure.ai.project
    endpoint: https://acct.services.ai.azure.com/api/projects/p1
  agent:
    host: azure.ai.agent
    uses: [ai-project]
    project: src/agent
    docker:
      path: Dockerfile
`

	tests := []struct {
		name           string
		env            map[string]string
		wantMode       string
		wantMain       string
		wantRegistry   string
		expectRegistry bool
		wantAccess     bool
	}{
		{name: "create", env: map[string]string{"AZD_FOUNDRY_ACR_MODE": "create"}, wantMode: "create", wantMain: "resource adjunctResourceGroup", wantRegistry: "resource registry ", expectRegistry: true},
		{name: "reuse connect", env: map[string]string{
			"AZD_FOUNDRY_ACR_MODE":                 "reuse-connect",
			"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "registry.azurecr.io",
			"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/registry",
		}, wantMode: "reuse-connect", wantMain: "scope: resourceGroup(split(existingAcrResourceId", wantRegistry: "existing =", expectRegistry: true, wantAccess: true},
		{name: "reuse connect with AcrPull", env: map[string]string{
			"AZD_FOUNDRY_ACR_MODE":                 "reuse-connect",
			"AZD_FOUNDRY_ACR_PULL_ASSIGNED":        "true",
			"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "registry.azurecr.io",
			"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/registry",
		}, wantMode: "reuse-connect", wantMain: "acrResourceId: existingAcrResourceId"},
		{name: "already connected", env: map[string]string{
			"AZD_FOUNDRY_ACR_MODE":                 "already-connected",
			"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "registry.azurecr.io",
			"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/registry",
			"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "registry-conn",
		}, wantMode: "already-connected", wantMain: "existingAcrConnectionName"},
		{name: "none", env: map[string]string{"AZD_AGENT_SKIP_ACR": "true"}, wantMode: "none", wantMain: "output AZURE_CONTAINER_REGISTRY_ENDPOINT string = ''"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"), projectYAML)
			env := maps.Clone(tt.env)
			env["FOUNDRY_PROJECT_ENDPOINT"] = "https://acct.services.ai.azure.com/api/projects/p1"
			env["AZURE_AI_PROJECT_ID"] = "/subscriptions/sub/resourceGroups/rg/providers/" +
				"Microsoft.CognitiveServices/accounts/acct/projects/p1"

			require.NoError(t, ejectInfra(dir, "bicep", env))
			main, err := os.ReadFile(filepath.Join(dir, "infra", "main.bicep")) //nolint:gosec
			require.NoError(t, err)
			assert.Contains(t, string(main), "output AZD_FOUNDRY_ACR_MODE string = '"+tt.wantMode+"'")
			assert.Contains(t, string(main), tt.wantMain)
			registryPath := filepath.Join(dir, "infra", "modules", "container-registry.bicep")
			if tt.expectRegistry {
				registry, err := os.ReadFile(registryPath) //nolint:gosec
				require.NoError(t, err)
				assert.Contains(t, string(registry), tt.wantRegistry)
			} else {
				assert.NoFileExists(t, registryPath)
			}
			accessPath := filepath.Join(dir, "infra", "modules", "acr-pull-role-assignment.bicep")
			if tt.wantAccess {
				assert.FileExists(t, accessPath)
			} else {
				assert.NoFileExists(t, accessPath)
			}

			params, err := os.ReadFile(filepath.Join(dir, "infra", "main.parameters.json")) //nolint:gosec
			require.NoError(t, err)
			assert.NotContains(t, string(params), `"acrMode"`)
			if tt.wantMode == "create" || tt.wantMode == "none" {
				assert.NotContains(t, string(params), `"existingAcr`)
			}
		})
	}
}

func TestExistingProjectArtifactsNormalizeAcrEndpoint(t *testing.T) {
	t.Parallel()

	const (
		endpoint = "https://acr-user:acr-password@registry.azurecr.io" +
			"?sig=acr-query#acr-fragment"
		resourceID = "/subscriptions/sub/resourceGroups/rg/providers/" +
			"Microsoft.ContainerRegistry/registries/registry"
	)
	values := []map[string]string{{
		"AZURE_CONTAINER_REGISTRY_ENDPOINT":    endpoint,
		"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceID,
	}}

	tests := []struct {
		name string
		file string
		run  func(string, map[string]any, []map[string]string) error
	}{
		{
			name: "bicep",
			file: "main.parameters.json",
			run: func(dir string, params map[string]any, values []map[string]string) error {
				_, err := ejectExistingProjectBicep(
					dir, "infra", "main", params, infraEjectAcrReuseConnect, values)
				return err
			},
		},
		{
			name: "terraform",
			file: "main.tfvars.json",
			run: func(dir string, params map[string]any, values []map[string]string) error {
				_, err := ejectExistingProjectTerraform(
					dir, "infra", "main", params, infraEjectAcrReuseConnect, values)
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			params := map[string]any{
				"deployments": []synthesis.Deployment{},
			}
			require.NoError(t, tt.run(dir, params, values))

			raw, err := os.ReadFile(filepath.Join(dir, tt.file)) //nolint:gosec
			require.NoError(t, err)
			output := string(raw)
			assert.Contains(t, output, "https://registry.azurecr.io")
			for _, secret := range []string{
				"acr-user", "acr-password", "acr-query", "acr-fragment",
			} {
				assert.NotContains(t, output, secret)
			}
		})
	}
}

func TestExistingProjectWritersIgnoreUnusedAcrEndpoint(t *testing.T) {
	t.Parallel()

	params := map[string]any{
		"deployments": []synthesis.Deployment{},
	}
	resourceID := "/subscriptions/sub/resourceGroups/rg/providers/" +
		"Microsoft.ContainerRegistry/registries/registry"
	malformedEndpoint := "https://registry.azurecr.io/%zz?sig=" +
		"unused-secret#fragment"
	tests := []struct {
		name      string
		mode      infraEjectAcrMode
		wantError bool
		bicep     bool
	}{
		{name: "bicep none", mode: infraEjectAcrNone, bicep: true},
		{name: "bicep create", mode: infraEjectAcrCreate, bicep: true},
		{name: "terraform none"},
		{name: "terraform create", mode: infraEjectAcrCreate},
		{name: "bicep reuse rejects", mode: infraEjectAcrReuseConnect, wantError: true, bicep: true},
		{name: "terraform reuse rejects", mode: infraEjectAcrReuseConnect, wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			values := []map[string]string{{
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    malformedEndpoint,
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceID,
			}}
			var err error
			var outputPath string
			if tt.bicep {
				_, err = ejectExistingProjectBicep(
					dir,
					"infra",
					"main",
					params,
					tt.mode,
					values,
				)
				outputPath = filepath.Join(dir, "main.parameters.json")
			} else {
				_, err = ejectExistingProjectTerraform(
					dir,
					"infra",
					"main",
					params,
					tt.mode,
					values,
				)
				outputPath = filepath.Join(dir, "main.tfvars.json")
			}
			if tt.wantError {
				require.Error(t, err)
				assert.NotContains(t, err.Error(), "unused-secret")
				return
			}
			require.NoError(t, err)

			output, readErr := os.ReadFile(outputPath) //nolint:gosec
			require.NoError(t, readErr)
			assert.NotContains(t, string(output), "unused-secret")
			if !tt.bicep {
				var values map[string]any
				require.NoError(t, json.Unmarshal(output, &values))
				assert.Equal(t, "", values["existing_acr_endpoint"])
			}
		})
	}
}

func TestNormalizeContainerRegistryEndpointRejectsMalformedURL(t *testing.T) {
	_, err := normalizeContainerRegistryEndpoint(
		"https://registry.azurecr.io/%zz?sig=malformed-secret",
	)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "malformed-secret")

	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInvalidServiceConfig, localErr.Code)
}

func TestEjectInfra_NewProjectBicepCompiles(t *testing.T) {
	t.Setenv(synthesis.BYOAKSEnvVar, "true")
	t.Setenv(synthesis.ACRReuseEnvVar, "true")
	bicep := testutil.LookupBicep(t)

	const projectYAML = `name: my-project
services:
  my-foundry:
    host: azure.ai.project
`
	for _, tt := range []struct {
		name         string
		azureYAML    string
		templatePath string
		environment  map[string]string
		byoAks       bool
	}{
		{
			name:         "container_agent",
			azureYAML:    validFoundryAzureYAML,
			templatePath: filepath.Join("infra", "main.bicep"),
		},
		{
			name:         "without_registry",
			azureYAML:    projectYAML,
			templatePath: filepath.Join("infra", "main.bicep"),
		},
		{
			name: "byo_network",
			azureYAML: projectYAML + `    network:
      agentSubnet: {vnet: "${VNET_ID}", name: agents}
      peSubnet: {vnet: "${VNET_ID}", name: endpoints}
    monitoring:
      enabled: false
`,
			templatePath: filepath.Join("infra", "main.bicep"),
		},
		{
			name: "managed_network",
			azureYAML: projectYAML + `    network:
      isolationMode: AllowOnlyApprovedOutbound
      peSubnet: {vnet: "${VNET_ID}", name: endpoints}
`,
			templatePath: filepath.Join("infra", "main.bicep"),
		},
		{
			name:         "external_registry",
			azureYAML:    validFoundryAzureYAML,
			templatePath: filepath.Join("infra", "main.bicep"),
			environment: map[string]string{
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "/subscriptions/11111111-1111-1111-1111-111111111111/" +
					"resourceGroups/shared/providers/Microsoft.ContainerRegistry/registries/sharedregistry",
			},
		},
		{
			name: "byo_aks",
			azureYAML: strings.Replace(validFoundryAzureYAML, "    host: azure.ai.project",
				"    host: azure.ai.project\n    agentHosting:\n      clusterResourceId: ${CLUSTER_ID}", 1),
			templatePath: filepath.Join("infra", "main.bicep"),
			byoAks:       true,
		},
		{
			name: "custom_module",
			azureYAML: strings.Replace(validFoundryAzureYAML, "  provider: microsoft.foundry", `  provider: bicep
  layers:
    - name: app
      path: infra/app
    - name: foundry
      path: custom/foundry
      module: project
      provider: microsoft.foundry`, 1),
			templatePath: filepath.Join("custom", "foundry", "project.bicep"),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"), tt.azureYAML)
			withCapturedStdout(t, func() {
				require.NoError(t, ejectInfra(dir, "bicep", tt.environment))
			})

			infraDir := filepath.Join(dir, filepath.Dir(tt.templatePath))
			require.NoError(t, filepath.WalkDir(infraDir, func(path string, entry fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				assert.False(t, strings.HasSuffix(entry.Name(), ".tmpl"), "source template leaked: %s", path)
				if !tt.byoAks {
					assert.False(t, strings.HasPrefix(entry.Name(), "byo-"), "AKS-only module leaked: %s", path)
				}
				return nil
			}))
			resources, err := os.ReadFile(filepath.Join(infraDir, "modules", "resources.bicep"))
			require.NoError(t, err)
			assert.Contains(t, string(resources), "byoProjectCapabilityHost", "ordinary private networking must remain")
			assert.Contains(t, string(resources), "foundryManagedNetwork")
			assert.Contains(t, string(resources), "pullPrincipalId:")
			assert.FileExists(t, filepath.Join(infraDir, "modules", "monitoring.bicep"))
			if tt.byoAks {
				assert.FileExists(t, filepath.Join(infraDir, "modules", "byo-prerequisites.bicep"))
			} else {
				assert.Contains(t, string(resources), "pullPrincipalId: foundryAccount::project.identity.principalId")
			}

			out := filepath.Join(t.TempDir(), "main.json")
			cmd := exec.CommandContext(t.Context(), bicep, "build",
				filepath.Join(dir, tt.templatePath), "--outfile", out)
			output, err := cmd.CombinedOutput()
			require.NoErrorf(t, err, "generated %s Bicep failed to compile: %s", tt.name, output)
			require.FileExists(t, out)
			compiled, err := os.ReadFile(out)
			require.NoError(t, err)
			var template struct {
				Parameters map[string]json.RawMessage `json:"parameters"`
				Outputs    map[string]json.RawMessage `json:"outputs"`
			}
			require.NoError(t, json.Unmarshal(compiled, &template))
			parameters, err := os.ReadFile(filepath.Join(infraDir,
				strings.TrimSuffix(filepath.Base(tt.templatePath), ".bicep")+".parameters.json"))
			require.NoError(t, err)
			var parameterFile struct {
				Parameters map[string]json.RawMessage `json:"parameters"`
			}
			require.NoError(t, json.Unmarshal(parameters, &parameterFile))
			for name := range parameterFile.Parameters {
				assert.Contains(t, template.Parameters, name, "exported parameters must match the selected template")
			}
			assert.Contains(t, template.Outputs, "FOUNDRY_PROJECT_ENDPOINT")
			assert.Contains(t, template.Outputs, "AZURE_CONTAINER_REGISTRY_RESOURCE_ID")
			assert.Contains(t, template.Outputs, "AZURE_APPLICATION_INSIGHTS_RESOURCE_ID")
			if tt.byoAks {
				assert.Contains(t, template.Parameters, "agentHosting")
				assert.Contains(t, string(compiled), "agentHostingConfigurations")
				assert.Contains(t, string(compiled), "parameters('kubeletObjectId'), variables('acrPullRoleId')")
			} else {
				for _, symbol := range []string{
					"agentHosting", "kubeletObjectId", "byoAks", "byoFoundryAccount", "2026-07-15-preview",
				} {
					assert.NotContains(t, string(compiled), symbol)
				}
			}
		})
	}
}

func TestEjectInfra_ExistingProjectBicepModesCompile(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "true")
	bicep := testutil.LookupBicep(t)

	const projectYAML = `name: my-project
services:
  ai-project:
    host: azure.ai.project
    endpoint: https://acct.services.ai.azure.com/api/projects/p1
  agent:
    host: azure.ai.agent
    uses: [ai-project]
    project: src/agent
    docker:
      path: Dockerfile
`
	environments := map[string]map[string]string{
		"create": {"AZD_FOUNDRY_ACR_MODE": "create"},
		"reuse-connect": {
			"AZD_FOUNDRY_ACR_MODE":                 "reuse-connect",
			"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "registry.azurecr.io",
			"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/registry",
		},
		"reuse-connect-with-acr-pull": {
			"AZD_FOUNDRY_ACR_MODE":                 "reuse-connect",
			"AZD_FOUNDRY_ACR_PULL_ASSIGNED":        "true",
			"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "registry.azurecr.io",
			"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/registry",
		},
		"already-connected": {
			"AZD_FOUNDRY_ACR_MODE":                 "already-connected",
			"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "registry.azurecr.io",
			"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/registry",
			"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "registry-conn",
		},
		"none": {"AZD_AGENT_SKIP_ACR": "true"},
	}

	for mode, env := range environments {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"), projectYAML)
			env := maps.Clone(env)
			env["FOUNDRY_PROJECT_ENDPOINT"] = "https://acct.services.ai.azure.com/api/projects/p1"
			env["AZURE_AI_PROJECT_ID"] = "/subscriptions/sub/resourceGroups/rg/providers/" +
				"Microsoft.CognitiveServices/accounts/acct/projects/p1"
			require.NoError(t, ejectInfra(dir, "bicep", env))

			out := filepath.Join(t.TempDir(), "main.json")
			cmd := exec.CommandContext(t.Context(), bicep, "build",
				filepath.Join(dir, "infra", "main.bicep"), "--outfile", out)
			output, err := cmd.CombinedOutput()
			require.NoErrorf(t, err, "generated %s Bicep failed to compile: %s", mode, output)
		})
	}
}

func TestEjectInfra_ExistingProjectAddsBicepLayerBesideExistingInfra(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: bicep
services:
  ai-project:
    host: azure.ai.project
    endpoint: https://acct.services.ai.azure.com/api/projects/p1
`)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra"), 0o750))
	mustWriteFile(t, filepath.Join(dir, "infra", "main.bicep"), "// existing infrastructure\n")

	require.NoError(t, ejectInfra(dir, "bicep"))
	assert.FileExists(t, filepath.Join(dir, "infra", "foundry", "main.bicep"))

	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec
	require.NoError(t, err)
	var doc struct {
		Infra struct {
			Layers []struct {
				Name     string `yaml:"name"`
				Provider string `yaml:"provider"`
			} `yaml:"layers"`
		} `yaml:"infra"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	require.Len(t, doc.Infra.Layers, 2)
	assert.Equal(t, "foundry", doc.Infra.Layers[1].Name)
	assert.Equal(t, "microsoft.foundry", doc.Infra.Layers[1].Provider)
}

func TestEjectInfra_ExistingProjectWritesTerraform(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: microsoft.foundry
services:
  ai-project:
    host: azure.ai.project
    endpoint: https://acct.services.ai.azure.com/api/projects/p1
    deployments: []
  agent:
    host: azure.ai.agent
    uses: [ai-project]
    project: src/agent
    docker:
      path: Dockerfile
`)

	err := ejectInfra(dir, "terraform")
	require.NoError(t, err)

	for _, name := range []string{
		"provider.tf", "variables.tf", "main.tf", "model-deployments.tf",
		"container-registry.tf", "outputs.tf", "main.tfvars.json",
	} {
		assert.FileExists(t, filepath.Join(dir, "infra", name))
	}
	main, err := os.ReadFile(filepath.Join(dir, "infra", "main.tf")) //nolint:gosec
	require.NoError(t, err)
	assert.NotContains(t, string(main), `resource "azapi_resource" "foundry_account"`)
	assert.NotContains(t, string(main), `resource "azapi_resource" "project"`)
	assert.NotContains(t, string(main), `resource "azapi_resource" "model_deployment"`)
	assert.Contains(t, string(main), "project_endpoint_matches")
	deployments, err := os.ReadFile(filepath.Join(dir, "infra", "model-deployments.tf")) //nolint:gosec
	require.NoError(t, err)
	assert.NotContains(t, string(deployments), `resource "azapi_resource"`)
	assert.NoFileExists(t, filepath.Join(dir, "infra", "connections.tf"))

	tfvars, err := os.ReadFile(filepath.Join(dir, "infra", "main.tfvars.json")) //nolint:gosec
	require.NoError(t, err)
	assert.Contains(t, string(tfvars), "${AZURE_AI_PROJECT_ID}")
	assert.Contains(t, string(tfvars), "${FOUNDRY_PROJECT_ENDPOINT}")
	assert.NotContains(t, string(tfvars), `"acr_mode"`)

	outputs, err := os.ReadFile(filepath.Join(dir, "infra", "outputs.tf")) //nolint:gosec
	require.NoError(t, err)
	assert.Contains(t, string(outputs), `value = "create"`)
	assert.NotContains(t, string(outputs), "var.acr_mode")
	assert.Contains(t, string(outputs), "project_endpoint must identify the same Foundry project")

	variables, err := os.ReadFile(filepath.Join(dir, "infra", "variables.tf")) //nolint:gosec
	require.NoError(t, err)
	assert.NotContains(t, string(variables), `variable "acr_mode"`)

	assert.NotContains(t, string(main), "resource_token")
	registry, err := os.ReadFile(filepath.Join(dir, "infra", "container-registry.tf")) //nolint:gosec
	require.NoError(t, err)
	assert.Contains(t, string(registry), "resource_token")

	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec
	require.NoError(t, err)
	assert.Contains(t, string(raw), "provider: terraform")

	provider, err := os.ReadFile(filepath.Join(dir, "infra", "provider.tf")) //nolint:gosec
	require.NoError(t, err)
	assert.Contains(t, string(provider), `required_version = ">= 1.11.0, < 2.0.0"`)
	assert.Contains(t, string(provider), "subscription_id = local.project_subscription_id")
	assert.Contains(t, string(provider), "tenant_id       = var.tenant_id")
	assert.Contains(t, string(tfvars), `"tenant_id": "${AZURE_TENANT_ID}"`)
}

func TestWriteExistingProjectTerraformTemplatesSeparatesAdjunctResourceGroup(t *testing.T) {
	t.Parallel()

	for _, mode := range []infraEjectAcrMode{
		infraEjectAcrNone, infraEjectAcrCreate, infraEjectAcrReuseConnect, infraEjectAcrAlreadyConnected,
	} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "infra")
			artifacts, err := writeExistingProjectTerraformTemplates(dir, "infra", mode, false)
			require.NoError(t, err)
			adjunctPath := filepath.Join(dir, "adjunct-resource-group.tf")
			if mode == infraEjectAcrCreate {
				adjunct, err := os.ReadFile(adjunctPath) //nolint:gosec // test-owned path
				require.NoError(t, err)
				assert.Contains(t, string(adjunct), `resource "azurerm_resource_group" "adjunct"`)
				registry, err := os.ReadFile(filepath.Join(dir, "container-registry.tf")) //nolint:gosec
				require.NoError(t, err)
				assert.NotContains(t, string(registry), `resource "azurerm_resource_group"`)
				assert.Contains(t, string(registry), "azurerm_resource_group.adjunct.name")
				assert.Contains(t, artifacts, ejectArtifact{
					relPath: "infra/adjunct-resource-group.tf",
					bytes:   len(adjunct),
				})
			} else {
				assert.NoFileExists(t, adjunctPath)
				for _, artifact := range artifacts {
					assert.NotEqual(t, "infra/adjunct-resource-group.tf", artifact.relPath)
				}
			}
		})
	}
}

func TestEjectInfra_ExistingProjectTerraformPrebuiltOmitsAcr(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
services:
  ai-project:
    host: azure.ai.project
    endpoint: https://acct.services.ai.azure.com/api/projects/p1
    deployments: []
  agent:
    host: azure.ai.agent
    uses: [ai-project]
    project: src/agent
    image: registry.example.com/agent:latest
    docker:
      imagePassthrough: true
`)

	require.NoError(t, ejectInfra(dir, "terraform"))
	assert.NoFileExists(t, filepath.Join(dir, "infra", "container-registry.tf"))
	outputs, err := os.ReadFile(filepath.Join(dir, "infra", "outputs.tf")) //nolint:gosec
	require.NoError(t, err)
	assert.Contains(t, string(outputs), "AZURE_CONTAINER_REGISTRY_ENDPOINT")
	assert.Contains(t, string(outputs), `value = ""`)
	assert.Contains(t, string(outputs), "FOUNDRY_PROJECT_ENDPOINT")
	assert.Contains(t, string(outputs), `value = "none"`)
	assert.NotContains(t, string(outputs), "var.acr_mode")

	tfvars, err := os.ReadFile(filepath.Join(dir, "infra", "main.tfvars.json")) //nolint:gosec
	require.NoError(t, err)
	assert.NotContains(t, string(tfvars), `"acr_mode"`)
}

func TestEjectInfra_ExistingProjectIgnoresUnusedAcrEndpoint(t *testing.T) {
	t.Parallel()

	const projectYAML = `name: my-project
services:
  ai-project:
    host: azure.ai.project
    endpoint: https://acct.services.ai.azure.com/api/projects/p1
  agent:
    host: azure.ai.agent
    uses: [ai-project]
    project: src/agent
    docker:
      path: Dockerfile
`
	malformedEndpoint := "https://registry.azurecr.io/%zz?sig=" +
		"unused-secret#fragment"
	resourceID := "/subscriptions/sub/resourceGroups/rg/providers/" +
		"Microsoft.ContainerRegistry/registries/registry"

	for _, provider := range []string{"bicep", "terraform"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"), projectYAML)
			env := map[string]string{
				"AZD_FOUNDRY_ACR_MODE":                 "none",
				"FOUNDRY_PROJECT_ENDPOINT":             "https://acct.services.ai.azure.com/api/projects/p1",
				"AZURE_AI_PROJECT_ID":                  "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.CognitiveServices/accounts/acct/projects/p1",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT":    malformedEndpoint,
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": resourceID,
			}

			require.NoError(t, ejectInfra(dir, provider, env))
			var output []byte
			var err error
			if provider == "bicep" {
				output, err = os.ReadFile(
					filepath.Join(dir, "infra", "main.parameters.json"), //nolint:gosec
				)
			} else {
				output, err = os.ReadFile(
					filepath.Join(dir, "infra", "main.tfvars.json"), //nolint:gosec
				)
			}
			require.NoError(t, err)
			assert.NotContains(t, string(output), "unused-secret")
			if provider == "terraform" {
				var values map[string]any
				require.NoError(t, json.Unmarshal(output, &values))
				assert.Equal(t, "", values["existing_acr_endpoint"])
			}
		})
	}
}

func TestEjectInfra_ExistingProjectTerraformDeploymentsRemainEditable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
services:
  ai-project:
    host: azure.ai.project
    endpoint: https://acct.services.ai.azure.com/api/projects/p1
    deployments:
      - name: first
        model: { name: first-model, format: OpenAI, version: "1" }
        sku: { name: GlobalStandard, capacity: 1 }
      - name: second
        model: { name: second-model, format: OpenAI, version: "1" }
        sku: { name: GlobalStandard, capacity: 1 }
`)

	require.NoError(t, ejectInfra(dir, "terraform"))
	data, err := os.ReadFile(filepath.Join(dir, "infra", "model-deployments.tf")) //nolint:gosec
	require.NoError(t, err)
	contents := string(data)
	assert.Contains(t, contents, `resource "azapi_resource_action" "model_deployment"`)
	assert.Contains(t, contents, `for_each = { for deployment in var.deployments : deployment.name => deployment }`)
	assert.Contains(t, contents, `method      = "PUT"`)
	assert.Contains(t, contents, `locks       = [local.foundry_account_id]`)
	assert.NotContains(t, contents, "var.deployments[")
}

func TestEjectInfra_ExistingProjectTerraformRejectsProvisionedCreateMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
services:
  project:
    host: azure.ai.project
    endpoint: https://acct.services.ai.azure.com/api/projects/p1
  agent:
    host: azure.ai.agent
    uses: [project]
    docker: { path: Dockerfile }
`)
	env := map[string]string{
		"AZD_FOUNDRY_ACR_MODE":     "create",
		"FOUNDRY_PROJECT_ENDPOINT": "https://acct.services.ai.azure.com/api/projects/p1",
		"AZURE_AI_PROJECT_ID": "/subscriptions/sub/resourceGroups/rg/providers/" +
			"Microsoft.CognitiveServices/accounts/acct/projects/p1",
		"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "/subscriptions/sub/resourceGroups/owned/providers/" +
			"Microsoft.ContainerRegistry/registries/registry",
	}

	err := ejectInfra(dir, "terraform", env)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot adopt")
	assert.NoDirExists(t, filepath.Join(dir, "infra"))
}

func TestResolveInfraEjectAcrMode(t *testing.T) {
	t.Parallel()
	params := map[string]any{"includeAcr": true}
	tests := []struct {
		name   string
		values map[string]string
		want   infraEjectAcrMode
		fail   bool
	}{
		{name: "create", values: map[string]string{}, want: infraEjectAcrCreate},
		{name: "reuse and connect", values: map[string]string{
			"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "registry.azurecr.io",
			"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/registry",
		}, want: infraEjectAcrReuseConnect},
		{name: "already connected", values: map[string]string{
			"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "registry.azurecr.io",
			"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/registry",
			"AZURE_AI_PROJECT_ACR_CONNECTION_NAME": "registry-conn",
		}, want: infraEjectAcrAlreadyConnected},
		{name: "skip", values: map[string]string{"AZD_AGENT_SKIP_ACR": "true"}, want: infraEjectAcrNone},
		{name: "incomplete", values: map[string]string{
			"AZURE_CONTAINER_REGISTRY_ENDPOINT": "registry.azurecr.io",
		}, fail: true},
		{name: "explicit reuse missing registry", values: map[string]string{
			"AZD_FOUNDRY_ACR_MODE": "reuse-connect",
		}, fail: true},
		{name: "explicit connected missing connection", values: map[string]string{
			"AZD_FOUNDRY_ACR_MODE":                 "already-connected",
			"AZURE_CONTAINER_REGISTRY_ENDPOINT":    "registry.azurecr.io",
			"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/registry",
		}, fail: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolveInfraEjectAcrMode(params, tt.values)
			if tt.fail {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestEjectInfra_HappyPath_WritesExpectedFiles(t *testing.T) {
	// Intentionally NOT parallel: this test captures os.Stdout, and running
	// it concurrently with other stdout-capturing tests in the same package
	// would race over the global file descriptor.
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), validFoundryAzureYAML)

	stdout := withCapturedStdout(t, func() {
		err := ejectInfra(dir, "bicep")
		require.NoError(t, err)
	})

	// Every project-creation template under templates/ (except compiled and
	// provider-runtime assets) should
	// be on disk under ./infra/, plus the synthesized main.parameters.json.
	expected := []string{
		filepath.Join("infra", "main.bicep"),
		filepath.Join("infra", "abbreviations.json"),
		filepath.Join("infra", "modules", "acr.bicep"),
		filepath.Join("infra", "modules", "container-registry.bicep"),
		filepath.Join("infra", "modules", "foundry-project.bicep"),
		filepath.Join("infra", "modules", "network.bicep"),
		filepath.Join("infra", "modules", "subnet.bicep"),
		filepath.Join("infra", "modules", "private-endpoint-dns.bicep"),
		filepath.Join("infra", "main.parameters.json"),
	}
	for _, rel := range expected {
		path := filepath.Join(dir, rel)
		info, err := os.Stat(path)
		require.NoError(t, err, "expected file %s", rel)
		assert.Greater(t, info.Size(), int64(0), "file %s should not be empty", rel)
	}

	// main.arm.json is deliberately excluded.
	_, err := os.Stat(filepath.Join(dir, "infra", "main.arm.json"))
	assert.True(t, os.IsNotExist(err),
		"main.arm.json should be excluded from the ejected tree (it would be stale "+
			"the moment the user edits main.bicep)")

	// New-project exports exclude existing-project rendering assets.
	for _, rel := range []string{
		filepath.Join("infra", "existing-project.bicep"),
		filepath.Join("infra", "existing-project-eject.bicep"),
		filepath.Join("infra", "existing-project-eject.bicep.tmpl"),
		filepath.Join("infra", "existing-project.arm.json"),
		filepath.Join("infra", "modules", "container-registry-eject.bicep.tmpl"),
	} {
		_, err := os.Stat(filepath.Join(dir, rel))
		assert.True(t, os.IsNotExist(err),
			"%s should be excluded from the ejected tree (unused in a greenfield eject)", rel)
	}

	// Spec's success block elements.
	assert.Contains(t, stdout, "Generating infrastructure files from azure.yaml")
	assert.Contains(t, stdout, "infra/main.bicep")
	assert.Contains(t, stdout, "infra/modules/acr.bicep")
	assert.Contains(t, stdout, "infra/main.parameters.json")
	assert.Contains(t, stdout, "Future provisions will read the Foundry layer from ./infra/")
	assert.Contains(t, stdout, "Next steps:")
	assert.Contains(t, stdout, "azd provision")

	// azure.yaml must not be mutated by eject (spec is explicit on this).
	got, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec // G304: test file path from t.TempDir()
	require.NoError(t, err)
	assert.Equal(t, validFoundryAzureYAML, string(got),
		"azure.yaml must not be mutated by eject")
}

func TestEjectInfra_ExistingRegistry(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "true")
	const id = "/subscriptions/11111111-1111-1111-1111-111111111111/resourceGroups/shared/" +
		"providers/Microsoft.ContainerRegistry/registries/sharedregistry"
	for _, provider := range []string{"bicep", "terraform"} {
		t.Run(provider, func(t *testing.T) {
			dir := t.TempDir()
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"), validFoundryAzureYAML)
			env := map[string]string{"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": id}
			if provider == "terraform" {
				err := ejectInfra(dir, provider, env)
				require.ErrorContains(t, err, "AZURE_CONTAINER_REGISTRY_RESOURCE_ID")
				require.ErrorContains(t, err, "not supported with Terraform")
				assert.NoDirExists(t, filepath.Join(dir, "infra"))
				raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml"))
				require.NoError(t, err)
				assert.Equal(t, validFoundryAzureYAML, string(raw))
				return
			}
			env["AZURE_SUBSCRIPTION_ID"] = "11111111-1111-1111-1111-111111111111"
			env["AZURE_RESOURCE_GROUP"] = "shared"
			env["AZD_FOUNDRY_ACR_MODE"] = "reuse-connect"
			require.ErrorContains(t, ejectInfra(dir, provider, env), "azd down deletes")
			delete(env, "AZD_FOUNDRY_ACR_MODE")
			assert.NoDirExists(t, filepath.Join(dir, "infra"))
			env["AZURE_RESOURCE_GROUP"] = "foundry"
			withCapturedStdout(t, func() {
				require.NoError(t, ejectInfra(dir, provider, env))
			})
			for _, module := range []string{"container-registry.bicep", "foundry-project.bicep"} {
				assert.FileExists(t, filepath.Join(dir, "infra", "modules", module))
			}
			raw, err := os.ReadFile(filepath.Join(dir, "infra", "main.parameters.json"))
			require.NoError(t, err)
			var params struct {
				Parameters map[string]struct {
					Value any `json:"value"`
				} `json:"parameters"`
			}
			require.NoError(t, json.Unmarshal(raw, &params))
			assert.Equal(t, "${AZURE_CONTAINER_REGISTRY_RESOURCE_ID}",
				params.Parameters["existingAcrResourceId"].Value)
			assert.NotContains(t, string(raw), id)
			if bicep, err := exec.LookPath("bicep"); err == nil {
				cmd := exec.CommandContext(t.Context(), bicep, "build",
					filepath.Join(dir, "infra", "main.bicep"), "--stdout")
				compiled, err := cmd.CombinedOutput()
				require.NoError(t, err, "ejected template must compile: %s", compiled)
			}
		})
	}
}

func TestEjectInfra_RecordedRegistryMode(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "true")
	const id = "/subscriptions/sub/resourceGroups/shared/providers/Microsoft.ContainerRegistry/registries/registry"
	for _, provider := range []string{"bicep", "terraform"} {
		for _, mode := range []string{"create", "reuse-connect", "already-connected"} {
			t.Run(provider+"/"+mode, func(t *testing.T) {
				dir := t.TempDir()
				mustWriteFile(t, filepath.Join(dir, "azure.yaml"), validFoundryAzureYAML)
				env := map[string]string{
					"AZD_FOUNDRY_ACR_MODE": mode, "AZURE_CONTAINER_REGISTRY_RESOURCE_ID": id,
				}
				if mode == "create" {
					env["AZURE_SUBSCRIPTION_ID"] = "sub"
					env["AZURE_RESOURCE_GROUP"] = "shared"
					env["AZURE_AI_PROJECT_ID"] = "/subscriptions/sub/resourceGroups/shared/" +
						"providers/Microsoft.CognitiveServices/accounts/account/projects/project"
					env["AZURE_CONTAINER_REGISTRY_ENDPOINT"] = "registry.azurecr.io"
				}
				var err error
				withCapturedStdout(t, func() {
					err = ejectInfra(dir, provider, env)
				})
				switch {
				case mode == "already-connected":
					require.ErrorContains(t, err, "AZD_FOUNDRY_ACR_MODE")
					assert.NoDirExists(t, filepath.Join(dir, "infra"))
				case provider == "terraform" && mode == "reuse-connect":
					require.ErrorContains(t, err, "reuse mode")
					require.ErrorContains(t, err, "AZURE_CONTAINER_REGISTRY_RESOURCE_ID")
					assert.NoDirExists(t, filepath.Join(dir, "infra"))
				case provider == "terraform":
					require.NoError(t, err)
					assert.FileExists(t, filepath.Join(dir, "infra", "main.tf"))
				default:
					require.NoError(t, err)
					raw, err := os.ReadFile(filepath.Join(dir, "infra", "main.parameters.json"))
					require.NoError(t, err)
					var params struct {
						Parameters map[string]struct {
							Value any `json:"value"`
						} `json:"parameters"`
					}
					require.NoError(t, json.Unmarshal(raw, &params))
					if mode == "reuse-connect" {
						assert.Equal(t, "${AZURE_CONTAINER_REGISTRY_RESOURCE_ID}",
							params.Parameters["existingAcrResourceId"].Value)
					} else {
						assert.NotContains(t, params.Parameters, "existingAcrResourceId")
					}
				}
				assert.Equal(t, mode, env["AZD_FOUNDRY_ACR_MODE"], "eject must not mutate its snapshot")
			})
		}
	}
}

func TestEjectInfra_ProjectOnlyRegistrySelectionRejectsTerraform(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "true")
	const registryID = "/subscriptions/sub/resourceGroups/shared/" +
		"providers/Microsoft.ContainerRegistry/registries/registry"
	for _, mode := range []string{"", "create", "reuse-connect"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			yaml := "name: project-only\ninfra:\n  provider: microsoft.foundry\n" +
				"services:\n  foundry:\n    host: azure.ai.project\n"
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"), yaml)
			values := map[string]string{
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": registryID, "AZD_FOUNDRY_ACR_MODE": mode,
			}
			before := maps.Clone(values)
			err := ejectInfra(dir, "terraform", values)
			require.ErrorContains(t, err, "not supported with Terraform")
			suggestion := azdext.ErrorSuggestion(err)
			assert.Contains(t, suggestion, "Bicep")
			assert.Contains(t, suggestion, "new azd environment")
			assert.NotContains(t, suggestion, "AZD_FOUNDRY_ACR_MODE=create")
			assert.NoDirExists(t, filepath.Join(dir, "infra"))
			raw, readErr := os.ReadFile(filepath.Join(dir, "azure.yaml"))
			require.NoError(t, readErr)
			assert.Equal(t, yaml, string(raw))
			assert.Equal(t, before, values)
		})
	}
}

func TestEjectInfra_ProjectOnlyRegistrySelectionPreservesDemand(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "true")
	const registryID = "/subscriptions/sub/resourceGroups/shared/" +
		"providers/Microsoft.ContainerRegistry/registries/registry"
	dir := t.TempDir()
	raw := "name: project-only\ninfra:\n  provider: microsoft.foundry\n" +
		"services:\n  project:\n    host: azure.ai.project\n"
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), raw)
	values := map[string]string{
		"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": registryID, "AZURE_SUBSCRIPTION_ID": "sub",
	}
	before := maps.Clone(values)
	withCapturedStdout(t, func() {
		require.NoError(t, ejectInfra(dir, "bicep", values))
	})
	data, err := os.ReadFile(filepath.Join(dir, "infra", "main.parameters.json"))
	require.NoError(t, err)
	var doc struct {
		Parameters map[string]struct {
			Value any `json:"value"`
		} `json:"parameters"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	assert.NotContains(t, doc.Parameters, "includeAcr")
	assert.Equal(t, "${AZURE_CONTAINER_REGISTRY_RESOURCE_ID}", doc.Parameters["existingAcrResourceId"].Value)
	assert.Equal(t, before, values)
	after, err := os.ReadFile(filepath.Join(dir, "azure.yaml"))
	require.NoError(t, err)
	assert.Equal(t, raw, string(after))
}

func TestEjectInfra_HappyPath_ParametersFileShape(t *testing.T) {
	// See TestEjectInfra_HappyPath_WritesExpectedFiles for why this is not parallel.
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), validFoundryAzureYAML)

	withCapturedStdout(t, func() {
		require.NoError(t, ejectInfra(dir, "bicep"))
	})

	raw, err := os.ReadFile(filepath.Join(dir, "infra", "main.parameters.json")) //nolint:gosec // G304: test file path from t.TempDir()
	require.NoError(t, err)

	var doc struct {
		Schema         string `json:"$schema"`
		ContentVersion string `json:"contentVersion"`
		Parameters     map[string]struct {
			Value any `json:"value"`
		} `json:"parameters"`
	}

	require.NoError(t, json.Unmarshal(raw, &doc),
		"main.parameters.json must be valid JSON")

	assert.Contains(t, doc.Schema, "deploymentParameters.json",
		"$schema must point at the ARM parameters schema")
	assert.Equal(t, "1.0.0.0", doc.ContentVersion)

	// Synthesizer derives exactly these two from the test YAML: includeAcr
	// because of the docker: block, and a single deployment entry.
	require.Contains(t, doc.Parameters, "includeAcr")
	assert.Equal(t, true, doc.Parameters["includeAcr"].Value)

	require.Contains(t, doc.Parameters, "deployments")
	deps, ok := doc.Parameters["deployments"].Value.([]any)
	require.True(t, ok, "deployments should be an array, got %T",
		doc.Parameters["deployments"].Value)
	require.Len(t, deps, 1)

	// Deploy-time-only params that we intentionally omit so the file isn't
	// stale the moment the user runs `azd env new`.
	for _, k := range []string{
		"location", "foundryProjectName", "resourceTokenSalt",
		"tags",
	} {
		assert.NotContains(t, doc.Parameters, k,
			"%s is supplied at provision time and must not be hard-coded in the ejected file", k)
	}
}

func TestEjectInfraPreservesAdoptionChoices(t *testing.T) {
	for _, provider := range []string{"bicep", "terraform"} {
		t.Run(provider, func(t *testing.T) {
			dir := t.TempDir()
			endpoint := "https://acct.services.ai.azure.com/api/projects/p1"
			template, _, _ := strings.Cut(validFoundryAzureYAML, "    agents:")
			template = strings.Replace(template, "host: azure.ai.project",
				"host: azure.ai.project\n    endpoint: "+endpoint, 1)
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"), template)
			env := map[string]string{
				projectDeploymentsEnvKey:   "[]",
				"FOUNDRY_PROJECT_ENDPOINT": endpoint,
				"AZURE_AI_PROJECT_ID": "/subscriptions/sub/resourceGroups/rg/providers/" +
					"Microsoft.CognitiveServices/accounts/acct/projects/p1",
				synthesis.DeploymentBindingsEnvKey: `{"gpt-4-1-mini":"selected-existing"}`,
				"AZURE_AI_MODEL_DEPLOYMENT_NAME":   "unrelated-default",
			}
			withCapturedStdout(t, func() {
				require.NoError(t, ejectInfra(dir, provider, env))
			})
			filename := "main.parameters.json"
			if provider == "terraform" {
				filename = "main.tfvars.json"
			}
			raw, err := os.ReadFile(filepath.Join(dir, "infra", filename))
			require.NoError(t, err)
			var doc map[string]any
			require.NoError(t, json.Unmarshal(raw, &doc))
			var value any
			if provider == "bicep" {
				parameters, ok := doc["parameters"].(map[string]any)
				require.True(t, ok)
				deployments, ok := parameters["deployments"].(map[string]any)
				require.True(t, ok)
				value = deployments["value"]
			} else {
				value = doc["deployments"]
			}
			require.Equal(t, []any{}, value)
			agent := &azdext.ServiceConfig{Uses: []string{"my-foundry"}}
			services := map[string]*azdext.ServiceConfig{
				"my-foundry": {
					Host: project.FoundryProjectHost,
					AdditionalProperties: mustStruct(t, map[string]any{
						"deployments": []any{map[string]any{"name": "gpt-4-1-mini"}},
					}),
				},
			}
			model, err := project.ResolvePromptAgentModel("gpt-4-1-mini", agent, services, dir, env)
			require.NoError(t, err)
			require.Equal(t, "selected-existing", model)
		})
	}
}

func TestEjectInfra_HappyPath_NoDockerOmitsAcrParam(t *testing.T) {
	// See TestEjectInfra_HappyPath_WritesExpectedFiles for why this is not parallel.
	dir := t.TempDir()
	// Legacy prebuilt selection needs no ACR.
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
services:
  my-foundry:
    host: azure.ai.project
    deployments: []
    agents:
      - name: my-agent
        image: registry.io/myorg/myagent:latest
`)

	withCapturedStdout(t, func() {
		require.NoError(t, ejectInfra(dir, "bicep", map[string]string{"AZD_AGENT_SKIP_ACR": "true"}))
	})

	// acr.bicep is still in the ejected tree -- the template is static.
	_, err := os.Stat(filepath.Join(dir, "infra", "modules", "acr.bicep"))
	assert.NoError(t, err, "acr.bicep module is part of the static template set")

	raw, err := os.ReadFile(filepath.Join(dir, "infra", "main.parameters.json")) //nolint:gosec // G304: test file path from t.TempDir()
	require.NoError(t, err)
	var doc struct {
		Parameters map[string]struct {
			Value any `json:"value"`
		} `json:"parameters"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	assert.Equal(t, false, doc.Parameters["includeAcr"].Value)
}

func TestEjectInfra_DoesNotOwnDeclaredConnections(t *testing.T) {
	// Not parallel: eject summaries use the captured process stdout.
	for _, provider := range []string{"bicep", "terraform"} {
		for _, existing := range []bool{false, true} {
			for _, includeAcr := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/existing=%v/acr=%v", provider, existing, includeAcr), func(t *testing.T) {
					dir := t.TempDir()
					config := validFoundryAzureYAML
					if existing {
						config = strings.Replace(config, "host: azure.ai.project", "host: azure.ai.project\n"+
							"    endpoint: https://acct.services.ai.azure.com/api/projects/p1", 1)
					}
					if !includeAcr {
						config = strings.Replace(config, "- name: my-agent", "- name: my-agent\n        kind: prompt", 1)
					}
					config += `  search-connection:
    host: azure.ai.connection
    uses: [my-foundry]
    name: '  Private Registry  '
    category: CognitiveSearch
    target: ${UNRESOLVED_SEARCH_ENDPOINT}
    authType: ApiKey
    credentials: {key: secret-must-not-leak}
    env: {KEY: '${UNRESOLVED_KEY}'}
  malformed-connection:
    host: azure.ai.connection
    condition: {invalid: condition}
    credentials: [invalid]
    $ref: ./missing-connection.yaml
  toolbox:
    host: azure.ai.toolbox
    uses: [my-foundry, search-connection]
    condition: [invalid]
    config:
      $ref: ./missing-toolbox.yaml
`
					mustWriteFile(t, filepath.Join(dir, "azure.yaml"), config)
					withCapturedStdout(t, func() {
						require.NoError(t, ejectInfra(dir, provider))
					})
					infraDir := filepath.Join(dir, "infra")
					paramsName := "main.parameters.json"
					if provider == "terraform" {
						paramsName = "main.tfvars.json"
					}
					data, err := os.ReadFile(filepath.Join(infraDir, paramsName)) //nolint:gosec // test directory
					require.NoError(t, err)
					var params map[string]any
					require.NoError(t, json.Unmarshal(data, &params))
					if provider == "bicep" {
						var ok bool
						params, ok = params["parameters"].(map[string]any)
						require.True(t, ok)
					}
					assert.Contains(t, params, "deployments")
					assert.Contains(t, string(data), "gpt-4-1-mini")
					assert.NotContains(t, params, "connections")
					assert.NotContains(t, params, "connectionCredentials")
					err = filepath.WalkDir(infraDir, func(path string, entry fs.DirEntry, err error) error {
						require.NoError(t, err)
						if entry.IsDir() {
							return nil
						}
						assert.NotEqual(t, "connections.bicep", entry.Name())
						assert.NotEqual(t, "connections.tf", entry.Name())
						content, err := os.ReadFile(path) //nolint:gosec // generated test infrastructure
						require.NoError(t, err)
						for _, forbidden := range []string{
							"connectionCredentials", "param connections ", `variable "connections"`,
							"var.connections", "projectConnections", "secret-must-not-leak", "UNRESOLVED_SEARCH_ENDPOINT",
							"AZURE_AI_PROJECT_CONNECTION_NAMES", "AZURE_AI_PROJECT_CONNECTIONS_PROJECT_ENDPOINT",
						} {
							assert.NotContains(t, string(content), forbidden, path)
						}
						return nil
					})
					require.NoError(t, err)
					if provider == "terraform" && includeAcr {
						acr, err := os.ReadFile(filepath.Join(infraDir, "container-registry.tf")) //nolint:gosec
						require.NoError(t, err)
						assert.Contains(t, string(acr), `resource "azapi_resource" "acr_connection"`)
						assert.Contains(t, string(acr), "ContainerRegistry")
					}
				})
			}
		}
	}
}

func TestEjectInfra_RejectsBundledDeclarationsBeforeWriting(t *testing.T) {
	for _, provider := range []string{"bicep", "terraform"} {
		for _, existing := range []bool{false, true} {
			for _, field := range []string{"connections", "toolboxes"} {
				t.Run(fmt.Sprintf("%s/existing=%v/%s", provider, existing, field), func(t *testing.T) {
					dir := t.TempDir()
					endpoint := ""
					if existing {
						endpoint = "https://acct.services.ai.azure.com/api/projects/p1"
					}
					config := fmt.Sprintf(`name: test
services:
  project:
    host: azure.ai.project
    endpoint: %q
    %s: [{name: legacy, $ref: ./missing.yaml}]
`, endpoint, field)
					mustWriteFile(t, filepath.Join(dir, "azure.yaml"), config)
					err := ejectInfra(dir, provider)
					require.ErrorContains(t, err, "bundled declarations are no longer supported")
					assert.NoDirExists(t, filepath.Join(dir, "infra"))
					unchanged, err := azureYAMLUnchanged(filepath.Join(dir, "azure.yaml"), []byte(config))
					require.NoError(t, err)
					assert.True(t, unchanged)
				})
			}
		}
	}
}

func TestEjectInfra_IgnoresSplitConnectionCredentials(t *testing.T) {
	// Not parallel: capture the eject summary and assert after stdout is restored.
	const secretValue = "inline-value-must-not-leak" // #nosec G101 -- synthetic test credential for non-disclosure assertions.
	const endpoint = "https://account.services.ai.azure.com/api/projects/project"

	tests := []struct {
		name            string
		provider        string
		existing        bool
		externalRef     bool
		connectionValue string
	}{
		{
			name:            "greenfield bicep ignores inline credentials",
			provider:        "bicep",
			connectionValue: secretValue,
		},
		{
			name:            "greenfield terraform ignores inline credentials",
			provider:        "terraform",
			connectionValue: secretValue,
		},
		{
			name:            "existing bicep ignores external ref credentials",
			provider:        "bicep",
			existing:        true,
			externalRef:     true,
			connectionValue: secretValue,
		},
		{
			name:            "existing terraform ignores inline credentials",
			provider:        "terraform",
			existing:        true,
			connectionValue: secretValue,
		},
		{
			name:            "greenfield bicep ignores environment reference",
			provider:        "bicep",
			connectionValue: "${SEARCH_API_KEY}",
		},
		{
			name:            "existing terraform ignores environment reference",
			provider:        "terraform",
			existing:        true,
			connectionValue: "${SEARCH_API_KEY}",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			existing := ""
			if tt.existing {
				existing = "    endpoint: " + endpoint + "\n"
			}
			connectionConfig := "      key: " + tt.connectionValue + "\n"
			var connectionYAML string
			if tt.externalRef {
				connectionYAML = "host: azure.ai.connection\n" +
					"uses: [my-foundry]\n" +
					"category: CognitiveSearch\n" +
					"target: https://search.example.com\n" +
					"authType: ApiKey\n" +
					"credentials:\n" + connectionConfig
				mustWriteFile(t, filepath.Join(dir, "connection.yaml"), connectionYAML)
				connectionConfig = "    $ref: ./connection.yaml\n"
			} else {
				connectionConfig = "    host: azure.ai.connection\n" +
					"    uses: [my-foundry]\n" +
					"    category: CognitiveSearch\n" +
					"    target: https://search.example.com\n" +
					"    authType: ApiKey\n" +
					"    credentials:\n" + connectionConfig
			}
			yamlBody := "name: my-project\n" +
				"infra:\n" +
				"  provider: microsoft.foundry\n" +
				"services:\n" +
				"  my-foundry:\n" +
				"    host: azure.ai.project\n" +
				existing +
				"  search-conn:\n" +
				connectionConfig
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"), yamlBody)

			var err error
			stdout := withCapturedStdout(t, func() {
				err = ejectInfra(dir, tt.provider)
			})
			require.NoError(t, err)
			assert.NotContains(t, stdout, secretValue)
			assert.NotContains(t, stdout, "${SEARCH_API_KEY}")

			parameterFile := "main.parameters.json"
			if tt.provider == "terraform" {
				parameterFile = "main.tfvars.json"
			}
			infraDir := filepath.Join(dir, "infra")
			raw, readErr := os.ReadFile(filepath.Join(infraDir, parameterFile)) //nolint:gosec // test directory
			require.NoError(t, readErr)
			var params map[string]any
			require.NoError(t, json.Unmarshal(raw, &params))
			if tt.provider == "bicep" {
				var ok bool
				params, ok = params["parameters"].(map[string]any)
				require.True(t, ok, "expected a Bicep parameters object")
			}
			assert.Contains(t, params, "deployments")
			assert.NotContains(t, params, "connections")
			assert.NotContains(t, params, "connectionCredentials")
			require.NoError(t, filepath.WalkDir(infraDir, func(path string, entry fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if entry.IsDir() {
					return nil
				}
				content, err := os.ReadFile(path) //nolint:gosec // generated test infrastructure
				if err != nil {
					return err
				}
				for _, forbidden := range []string{
					secretValue, "${SEARCH_API_KEY}", "connectionCredentials",
					"AZURE_AI_PROJECT_CONNECTION_NAMES", "AZURE_AI_PROJECT_CONNECTIONS_PROJECT_ENDPOINT",
				} {
					assert.NotContains(t, string(content), forbidden, path)
				}
				return nil
			}))

			// Ignoring split services must not remove credentials from user-owned files.
			actualYAML, readErr := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec // test directory
			require.NoError(t, readErr)
			if tt.provider == "bicep" {
				assert.Equal(t, yamlBody, string(actualYAML))
			} else {
				// Terraform changes only the provider; YAML formatting may change too.
				wantYAML := strings.Replace(yamlBody, "provider: microsoft.foundry", "provider: terraform", 1)
				var wantDoc, actualDoc map[string]any
				require.NoError(t, yaml.Unmarshal([]byte(wantYAML), &wantDoc))
				require.NoError(t, yaml.Unmarshal(actualYAML, &actualDoc))
				assert.Equal(t, wantDoc, actualDoc)
			}
			if tt.externalRef {
				actualConnection, readErr := os.ReadFile(filepath.Join(dir, "connection.yaml")) //nolint:gosec
				require.NoError(t, readErr)
				assert.Equal(t, connectionYAML, string(actualConnection))
			}
		})
	}
}

func TestEjectInfra_PreservesNetworkVarRefs(t *testing.T) {
	// See TestEjectInfra_HappyPath_WritesExpectedFiles for why this is not parallel.
	// Eject must keep ${VAR} references verbatim in main.parameters.json so the
	// ejected tree stays environment-portable; the on-disk provision flow
	// resolves them from the azd environment at provision time.
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
services:
  my-foundry:
    host: azure.ai.project
    network:
      peSubnet: {vnet: "${AZURE_VNET_ID}", name: pe-subnet}
      dns:
        resourceGroup: rg-dns
        subscription: "${AZURE_DNS_SUBSCRIPTION_ID}"
    monitoring:
      enabled: false
    deployments: []
    agents:
      - name: my-agent
        image: registry.io/myorg/myagent:latest
`)

	withCapturedStdout(t, func() {
		require.NoError(t, ejectInfra(dir, "bicep", map[string]string{"AZD_AGENT_SKIP_ACR": "true"}))
	})

	raw, err := os.ReadFile(filepath.Join(dir, "infra", "main.parameters.json")) //nolint:gosec // G304: test file path from t.TempDir()
	require.NoError(t, err)
	var doc struct {
		Parameters map[string]struct {
			Value any `json:"value"`
		} `json:"parameters"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))

	assert.Equal(t, "${AZURE_VNET_ID}", doc.Parameters["vnetId"].Value,
		"vnet id ${VAR} must be preserved for provision-time resolution")
	assert.Equal(t, "${AZURE_DNS_SUBSCRIPTION_ID}", doc.Parameters["dnsZonesSubscription"].Value,
		"dns subscription ${VAR} must be preserved for provision-time resolution")
	assert.Equal(t, true, doc.Parameters["enableNetworkIsolation"].Value)

	// Managed egress (no agentSubnet): the full param set must thread through.
	assert.Equal(t, true, doc.Parameters["useManagedEgress"].Value,
		"omitting agentSubnet selects managed egress")
	assert.Equal(t, false, doc.Parameters["createAgentSubnet"].Value,
		"managed egress creates no agent subnet")
	assert.Equal(t, "pe-subnet", doc.Parameters["peSubnetName"].Value)
	assert.Equal(t, false, doc.Parameters["createPESubnet"].Value,
		"peSubnet without prefix references an existing subnet")
	assert.Equal(t, "rg-dns", doc.Parameters["dnsZonesResourceGroup"].Value,
		"dns.resourceGroup selects reference mode")
}

// TestEjectInfra_Bicep_NetworkParamsComplete_Byo ejects a BYO-egress service
// (agentSubnet + peSubnet, both with prefixes) and asserts the complete network
// parameter set lands in main.parameters.json. This is the Bicep eject path's
// end-to-end contract: every value the synthesizer derives from network: must
// reach the ejected parameters file so a later `azd provision` reproduces the
// declared topology.
func TestEjectInfra_Bicep_NetworkParamsComplete_Byo(t *testing.T) {
	// Not parallel: shares the stdout-capture rationale of the other eject tests.
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: microsoft.foundry
services:
  my-foundry:
    host: azure.ai.project
    network:
      agentSubnet:
        vnet: "${AZURE_VNET_ID}"
        name: agent-subnet
        prefix: 192.168.10.0/24
      peSubnet:
        vnet: "${AZURE_VNET_ID}"
        name: pe-subnet
        prefix: 192.168.11.0/24
    monitoring:
      enabled: false
    deployments: []
    agents:
      - name: my-agent
        image: registry.io/myorg/myagent:latest
`)

	withCapturedStdout(t, func() {
		require.NoError(t, ejectInfra(dir, "bicep", map[string]string{"AZD_AGENT_SKIP_ACR": "true"}))
	})

	raw, err := os.ReadFile(filepath.Join(dir, "infra", "main.parameters.json")) //nolint:gosec // G304: test file path from t.TempDir()
	require.NoError(t, err)
	var doc struct {
		Parameters map[string]struct {
			Value any `json:"value"`
		} `json:"parameters"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))

	// Ingress + egress are both private; agentSubnet present => BYO egress.
	assert.Equal(t, true, doc.Parameters["enableNetworkIsolation"].Value)
	assert.Equal(t, false, doc.Parameters["useManagedEgress"].Value,
		"agentSubnet present selects BYO egress")
	assert.Equal(t, "${AZURE_VNET_ID}", doc.Parameters["vnetId"].Value,
		"vnet id ${VAR} must be preserved for provision-time resolution")

	// Agent (egress) subnet: prefix set => create.
	assert.Equal(t, "agent-subnet", doc.Parameters["agentSubnetName"].Value)
	assert.Equal(t, "192.168.10.0/24", doc.Parameters["agentSubnetPrefix"].Value)
	assert.Equal(t, true, doc.Parameters["createAgentSubnet"].Value,
		"agentSubnet with a prefix is created")

	// PE (ingress) subnet: prefix set => create.
	assert.Equal(t, "pe-subnet", doc.Parameters["peSubnetName"].Value)
	assert.Equal(t, "192.168.11.0/24", doc.Parameters["peSubnetPrefix"].Value)
	assert.Equal(t, true, doc.Parameters["createPESubnet"].Value,
		"peSubnet with a prefix is created")

	// BYO egress has no managed-network knobs.
	assert.Equal(t, "", doc.Parameters["managedIsolationMode"].Value,
		"isolationMode is managed-egress only")
}

func TestEjectInfra_RefusesWhenInfraIsAFile(t *testing.T) {
	t.Parallel()
	// Pre-existing `infra` as a regular file cannot be used as the generated
	// directory and must never be overwritten.
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), validFoundryAzureYAML)
	mustWriteFile(t, filepath.Join(dir, "infra"), "this is a file, not a dir")

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)

	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInfraEjectExists, localErr.Code,
		"a pre-existing file at ./infra is reported as an exists conflict, "+
			"not silently overwritten")

	// User's file must survive the refusal.
	got, err := os.ReadFile(filepath.Join(dir, "infra")) //nolint:gosec // G304: test file path from t.TempDir()
	require.NoError(t, err)
	assert.Equal(t, "this is a file, not a dir", string(got))
}

func TestEjectInfra_BYOAKS(t *testing.T) {
	const config = `name: byo-aks
infra:
  provider: microsoft.foundry
services:
  project:
    host: azure.ai.project
    agentHosting:
      clusterResourceId: ${CLUSTER_ID}
    network:
      agentSubnet: {vnet: "${VNET_ID}", name: agents}
      peSubnet: {vnet: "${VNET_ID}", name: endpoints}
    monitoring:
      enabled: false
`
	t.Run("Bicep preserves the provider and unresolved inputs", func(t *testing.T) {
		dir := t.TempDir()
		mustWriteFile(t, filepath.Join(dir, "azure.yaml"), config)
		withCapturedStdout(t, func() {
			require.NoError(t, ejectInfra(dir, "bicep"))
		})
		raw, err := os.ReadFile(filepath.Join(dir, "infra", "main.parameters.json"))
		require.NoError(t, err)
		var parameters struct {
			Parameters map[string]struct {
				Value any `json:"value"`
			} `json:"parameters"`
		}
		require.NoError(t, json.Unmarshal(raw, &parameters))
		hosting, ok := parameters.Parameters["agentHosting"].Value.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "${CLUSTER_ID}", hosting["clusterResourceId"])
		assert.Empty(t, hosting["storageAccountResourceId"])
		assert.Equal(t, false, parameters.Parameters["includeAcr"].Value)
		assert.NotContains(t, parameters.Parameters, "byoOnboarding")
		require.FileExists(t, filepath.Join(dir, "infra", "modules", "byo-prerequisites.bicep"))
		raw, err = os.ReadFile(filepath.Join(dir, "azure.yaml"))
		require.NoError(t, err)
		assert.Contains(t, string(raw), "provider: microsoft.foundry")
	})
	t.Run("Terraform fails before changing any files", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "azure.yaml")
		mustWriteFile(t, path, config)
		err := ejectInfra(dir, "terraform")
		require.ErrorContains(t, err, "BYO AKS requires the microsoft.foundry provisioning provider")
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, config, string(raw))
		require.NoDirExists(t, filepath.Join(dir, "infra"))
	})
	t.Run("Bicep preserves supplied-resource references", func(t *testing.T) {
		dir := t.TempDir()
		supplied := strings.Replace(config, "    network:",
			"      storageAccountResourceId: ${STORAGE_ID}\n"+
				"      hostingManagementIdentityResourceId: ${HOSTING_ID}\n"+
				"      workloadIdentityResourceId: ${WORKLOAD_ID}\n    network:", 1)
		mustWriteFile(t, filepath.Join(dir, "azure.yaml"), supplied)
		withCapturedStdout(t, func() {
			require.NoError(t, ejectInfra(dir, "bicep"))
		})
		raw, err := os.ReadFile(filepath.Join(dir, "infra", "main.parameters.json"))
		require.NoError(t, err)
		var parameters struct {
			Parameters map[string]struct{ Value any }
		}
		require.NoError(t, json.Unmarshal(raw, &parameters))
		hosting, ok := parameters.Parameters["agentHosting"].Value.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "${STORAGE_ID}", hosting["storageAccountResourceId"])
		assert.Equal(t, "${HOSTING_ID}", hosting["hostingManagementIdentityResourceId"])
		assert.Equal(t, "${WORKLOAD_ID}", hosting["workloadIdentityResourceId"])
		assert.Equal(t, "${CLUSTER_ID}", hosting["clusterResourceId"])
	})
}

func TestEjectInfra_RefusesSymlinkedFoundryPath(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, "infra"), 0o750))
	if err := os.Symlink(outside, filepath.Join(projectRoot, "infra", "foundry")); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	mustWriteFile(t, filepath.Join(projectRoot, "azure.yaml"), `name: my-project
infra:
  layers:
    - name: app
      path: infra/app
      provider: bicep
services:
  my-foundry:
    host: azure.ai.project
`)

	err := ejectInfra(projectRoot, "bicep")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeInvalidAzureYaml, localErr.Code)
	assert.Contains(t, localErr.Message, "escapes project root")
	assert.NoFileExists(t, filepath.Join(outside, "main.bicep"))
}

func TestValidateStandaloneEjectArgs(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		changed   map[string]string
		wantError bool
		wantInput string
	}{
		{name: "no extras: ok"},
		{name: "positional arg: refuse", args: []string{"./foo"}, wantError: true, wantInput: "positional path"},
		{
			name:      "template flag: refuse",
			changed:   map[string]string{"template": "./agent.yaml"},
			wantError: true,
			wantInput: "--template",
		},
		{
			name:      "scalar init flag: refuse",
			changed:   map[string]string{"model": "gpt-5.4-mini"},
			wantError: true,
			wantInput: "--model",
		},
		{
			name:      "slice init flag: refuse",
			changed:   map[string]string{"protocol": "responses"},
			wantError: true,
			wantInput: "--protocol",
		},
		{
			name:      "boolean init flag: refuse",
			changed:   map[string]string{"force": "true"},
			wantError: true,
			wantInput: "--force",
		},
		{
			name:      "environment flag: refuse",
			changed:   map[string]string{"environment": "dev"},
			wantError: true,
			wantInput: "--environment",
		},
		{
			name: "global execution controls: ok",
			changed: map[string]string{
				"cwd":       ".",
				"debug":     "true",
				"infra":     "bicep",
				"no-prompt": "true",
				"output":    "json",
			},
		},
		{
			name:      "multiple inputs including deprecated manifest: refuse",
			args:      []string{"./pos"},
			changed:   map[string]string{"manifest": "./agent.yaml", "src": "./src"},
			wantError: true,
			wantInput: "--manifest",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cmd := newInitCommand(&azdext.ExtensionContext{})
			// These are inherited global flags on the real extension command.
			// Register them locally here so the standalone helper sees the same
			// changed-flag state without constructing the full command tree.
			if cmd.Flags().Lookup("cwd") == nil {
				cmd.Flags().String("cwd", "", "")
				cmd.Flags().Bool("debug", false, "")
				cmd.Flags().String("environment", "", "")
				cmd.Flags().Bool("no-prompt", false, "")
				cmd.Flags().String("output", "default", "")
			}
			for name, value := range tt.changed {
				require.NoError(t, cmd.Flags().Set(name, value))
			}

			err := validateStandaloneEjectArgs(cmd, tt.args)
			if !tt.wantError {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected *azdext.LocalError, got %T", err)
			assert.Equal(t, exterrors.CodeInfraEjectConflictingArguments, localErr.Code)
			assert.Equal(t, azdext.LocalErrorCategoryValidation, localErr.Category,
				"the conflict is bad-user-input, classified Validation")
			assert.Contains(t, localErr.Message, tt.wantInput)
			// Suggestion must point at both ways out: drop the arg, or drop --infra.
			assert.Contains(t, localErr.Suggestion, "drop the init inputs")
			assert.Contains(t, localErr.Suggestion, "remove --infra")
		})
	}
}

func TestValidateStandaloneEjectArgs_AllowsSDKTraceFlags(t *testing.T) {
	// Not parallel: NewRootCommand enables Cobra's package-level traverse-run
	// hooks while constructing the real extension command tree.
	root := NewRootCommand()
	initCmd, _, err := root.Find([]string{"init"})
	require.NoError(t, err)
	require.NotNil(t, initCmd)

	require.NotNil(t, initCmd.InheritedFlags().Lookup("trace-log-file"))
	require.NotNil(t, initCmd.InheritedFlags().Lookup("trace-log-url"))
	require.NoError(t, initCmd.InheritedFlags().Set("trace-log-file", "trace.jsonl"))
	require.NoError(t, initCmd.InheritedFlags().Set("trace-log-url", "http://localhost:4318"))
	require.NoError(t, initCmd.Flags().Set("infra", "bicep"))

	var visited []string
	initCmd.InheritedFlags().Visit(func(flag *pflag.Flag) {
		visited = append(visited, flag.Name)
	})
	assert.Contains(t, visited, "trace-log-file", "the test must exercise changed inherited flags")
	assert.Contains(t, visited, "trace-log-url", "the test must exercise changed inherited flags")

	assert.NoError(t, validateStandaloneEjectArgs(initCmd, nil),
		"SDK tracing and --infra are execution controls, not discarded init inputs")
}

func TestParseInfraProvider(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "bicep", in: "bicep", want: "bicep"},
		{name: "terraform", in: "terraform", want: "terraform"},
		{name: "uppercase terraform", in: "TERRAFORM", want: "terraform"},
		{name: "mixed case bicep", in: "Bicep", want: "bicep"},
		{name: "whitespace trimmed", in: "  terraform  ", want: "terraform"},
		{name: "unknown value", in: "pulumi", wantErr: true},
		{name: "arm not supported", in: "arm", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseInfraProvider(tt.in)
			if tt.wantErr {
				require.Error(t, err)
				localErr, ok := errors.AsType[*azdext.LocalError](err)
				require.True(t, ok, "expected *azdext.LocalError, got %T", err)
				assert.Equal(t, exterrors.CodeInvalidParameter, localErr.Code)
				assert.Contains(t, localErr.Suggestion, "--infra=bicep")
				assert.Contains(t, localErr.Suggestion, "--infra=terraform")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestEjectInfraAfterInit_IgnoresParentProject(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	projectRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "azure.yaml"), []byte(`name: test
services:
  ai-project:
    host: azure.ai.project
`), 0600))
	nestedDir := filepath.Join(projectRoot, "src", "agent")
	require.NoError(t, os.MkdirAll(nestedDir, 0750))
	t.Chdir(nestedDir)

	withCapturedStdout(t, func() {
		require.NoError(t, ejectInfraAfterInit(t.Context(), "bicep"))
	})

	assert.NoDirExists(t, filepath.Join(projectRoot, "infra"))
	assert.NoDirExists(t, filepath.Join(nestedDir, "infra"))
}

func TestEjectInfraAfterInit_UsesActiveEnvironmentForCondition(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	t.Setenv("ENABLE_AGENT", "true")
	projectRoot := t.TempDir()
	mustWriteFile(t, filepath.Join(projectRoot, "azure.yaml"),
		"name: test\nservices:\n  ai-project:\n    host: azure.ai.project\n"+
			"  active-agent:\n    host: azure.ai.agent\n    condition: ${ENABLE_AGENT}\n    kind: hosted\n")
	t.Chdir(projectRoot)

	envServer := &testEnvironmentServiceServer{
		current: &azdext.Environment{Name: "dev"},
		values: map[string]map[string]string{
			"dev": {"ENABLE_AGENT": "false"},
		},
	}
	azdClient := newTestAzdClient(t, envServer, &testWorkflowServiceServer{})
	ctx, timing := inittelemetry.NewContext(t.Context())

	withCapturedStdout(t, func() {
		require.NoError(t, ejectInfraAfterInit(ctx, "bicep", azdClient))
	})
	recorder := &initTimingRecorder{}
	timing.Flush(ctx, recorder)
	require.Len(t, recordedStepDurations(t, recorder, inittelemetry.InfraGeneration), 1)

	// G304: the test path comes from t.TempDir.
	//nolint:gosec
	raw, err := os.ReadFile(filepath.Join(projectRoot, "infra", "main.parameters.json"))
	require.NoError(t, err)
	var doc struct {
		Parameters map[string]struct {
			Value any `json:"value"`
		} `json:"parameters"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))

	require.Contains(t, doc.Parameters, "includeAcr")
	assert.Equal(t, false, doc.Parameters["includeAcr"].Value,
		"the active azd environment must override the process environment")
}

func TestEjectInfraAfterInit_RegistryBinding(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "true")
	const registryID = "/subscriptions/sub/resourceGroups/foundry/" +
		"providers/Microsoft.ContainerRegistry/registries/registry"
	for _, tt := range []struct {
		name, mode, invalid, wantError string
		readErr                        error
		missingAliases                 bool
	}{
		{name: "created binding", mode: "create"},
		{name: "external binding", mode: "reuse-connect"},
		{name: "created binding without aliases", mode: "create", missingAliases: true},
		{name: "external binding without aliases", mode: "reuse-connect", missingAliases: true},
		{name: "invalid binding", invalid: `{"version":2}`, wantError: "invalid deployed ACR binding"},
		{name: "unreadable binding", readErr: errors.New("binding read failed"), wantError: "binding read failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("AZD_EXEC_PROJECT_DIR", root)
			mustWriteFile(t, filepath.Join(root, "azure.yaml"),
				"name: test\nservices:\n  project:\n    host: azure.ai.project\n"+
					"  agent:\n    host: azure.ai.agent\n    kind: hosted\n")
			id := registryID
			if tt.mode == "reuse-connect" {
				id = strings.Replace(id, "/foundry/", "/external/", 1)
			}
			binding, err := json.Marshal(synthesis.ACRBinding{
				Version: 1, Mode: tt.mode, RegistryResourceID: id, PrincipalID: "principal",
				ProjectResourceID: "/subscriptions/sub/resourceGroups/foundry/" +
					"providers/Microsoft.CognitiveServices/accounts/account/projects/project",
			})
			require.NoError(t, err)
			if tt.invalid != "" {
				binding = []byte(tt.invalid)
			}
			env := &testEnvironmentServiceServer{
				current: &azdext.Environment{Name: "test"},
				values: map[string]map[string]string{"test": {
					"AZURE_SUBSCRIPTION_ID": "sub", "AZURE_RESOURCE_GROUP": "foundry",
					"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": id,
				}},
				config:    map[string][]byte{synthesis.ACRBindingConfigKey: binding},
				configErr: tt.readErr,
			}
			if tt.missingAliases {
				delete(env.values["test"], "AZURE_CONTAINER_REGISTRY_RESOURCE_ID")
			}
			client := newTestAzdClient(t, env, &testWorkflowServiceServer{})
			withCapturedStdout(t, func() {
				err = ejectInfraAfterInit(t.Context(), "bicep", client)
			})
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				assert.NoDirExists(t, filepath.Join(root, "infra"))
			} else {
				require.NoError(t, err)
				raw, readErr := os.ReadFile(filepath.Join(root, "infra", "main.parameters.json"))
				require.NoError(t, readErr)
				var document struct {
					Parameters map[string]struct {
						Value any `json:"value"`
					} `json:"parameters"`
				}
				require.NoError(t, json.Unmarshal(raw, &document))
				if tt.mode == "create" {
					assert.NotContains(t, document.Parameters, "existingAcrResourceId")
				} else {
					expected := "${AZURE_CONTAINER_REGISTRY_RESOURCE_ID}"
					if tt.missingAliases {
						expected = id
					}
					assert.Equal(t, expected, document.Parameters["existingAcrResourceId"].Value)
				}
			}
			assert.Empty(t, env.setKeys)
			if tt.missingAliases {
				assert.NotContains(t, env.values["test"], "AZURE_CONTAINER_REGISTRY_RESOURCE_ID")
				assert.NotContains(t, env.values["test"], "AZURE_AI_PROJECT_ID")
			}
		})
	}
}

func TestEjectInfraAfterInit_RegistryDefaultGroupWithoutDotenvName(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "true")
	for _, layer := range []bool{false, true} {
		t.Run(strconv.FormatBool(layer), func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("AZD_EXEC_PROJECT_DIR", root)
			raw := "name: test\nservices:\n  project:\n    host: azure.ai.project\n" +
				"  agent:\n    host: azure.ai.agent\n    kind: hosted\n"
			group := "rg-dev"
			if layer {
				raw += "infra:\n  layers:\n    - name: app\n      provider: bicep\n      path: infra/app\n" +
					"    - name: foundry\n" +
					"      provider: microsoft.foundry\n      path: infra/foundry\n"
				group += "-foundry"
			}
			path := filepath.Join(root, "azure.yaml")
			require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))
			env := &testEnvironmentServiceServer{
				current: &azdext.Environment{Name: "dev"},
				values: map[string]map[string]string{"dev": {
					"AZURE_SUBSCRIPTION_ID": "sub",
					"AZURE_CONTAINER_REGISTRY_RESOURCE_ID": "/subscriptions/sub/resourceGroups/" + group +
						"/providers/Microsoft.ContainerRegistry/registries/shared",
				}},
			}
			client := newTestAzdClient(t, env, &testWorkflowServiceServer{})
			values, err := readInfraEjectEnvironment(t.Context(), client)
			require.NoError(t, err)
			assert.Equal(t, "dev", values["AZURE_ENV_NAME"])
			withCapturedStdout(t, func() {
				err = ejectInfraAfterInit(t.Context(), "bicep", client)
			})
			require.ErrorContains(t, err, "azd down deletes")
			assert.NoDirExists(t, filepath.Join(root, "infra"))
			assert.NoDirExists(t, filepath.Join(root, ".azure"))
			assert.Empty(t, env.setKeys)
			assert.NotContains(t, env.values["dev"], "AZURE_ENV_NAME")
			persisted, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			assert.Equal(t, raw, string(persisted))
		})
	}
}

func TestInitInfra_NoPromptIgnoresParentProject(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	projectRoot := resolvedTempDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "azure.yaml"), []byte(`name: test
services:
  ai-project:
    host: azure.ai.project
`), 0600))
	nestedDir := filepath.Join(projectRoot, "src", "agent")
	require.NoError(t, os.MkdirAll(nestedDir, 0750))
	t.Chdir(nestedDir)
	t.Setenv("AZD_SERVER", newTestAzdServer(
		t,
		&testEnvironmentServiceServer{
			current: &azdext.Environment{Name: "dev"},
		},
		&testWorkflowServiceServer{},
	))

	cmd := newInitCommand(&azdext.ExtensionContext{NoPrompt: true})
	cmd.SetArgs([]string{"--infra"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	var execErr error
	withCapturedStdout(t, func() {
		execErr = cmd.Execute()
	})

	local, ok := errors.AsType[*azdext.LocalError](execErr)
	require.True(t, ok)
	require.Contains(t, local.Message, "cannot initialize in a subdirectory")
	require.Contains(t, local.Suggestion, fmt.Sprintf("%q", projectRoot))
	assert.NoDirExists(t, filepath.Join(projectRoot, "infra"))
	assert.NoDirExists(t, filepath.Join(nestedDir, "infra"))
}

func TestEjectInfraAfterInit_NoProject(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	t.Chdir(t.TempDir())

	ctx, timing := inittelemetry.NewContext(t.Context())
	assert.NoError(t, ejectInfraAfterInit(ctx, "bicep"))
	recorder := &initTimingRecorder{}
	timing.Flush(ctx, recorder)
	require.Empty(t, recordedStepDurations(t, recorder, inittelemetry.InfraGeneration))
}

func TestEjectInfraAfterInit_SkipsProjectWithoutFoundryService(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	projectRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "azure.yaml"), []byte(`name: test
services:
  web:
    host: containerapp
`), 0600))
	t.Chdir(projectRoot)

	ctx, timing := inittelemetry.NewContext(t.Context())
	assert.NoError(t, ejectInfraAfterInit(ctx, "bicep"))
	assert.NoDirExists(t, filepath.Join(projectRoot, "infra"))
	recorder := &initTimingRecorder{}
	timing.Flush(ctx, recorder)
	require.Empty(t, recordedStepDurations(t, recorder, inittelemetry.InfraGeneration))
}

func TestEjectInfraAfterInit_EnvironmentFailureIsNotGeneration(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(
		"name: test\nservices:\n  project:\n    host: azure.ai.project\n",
	), 0o600))
	t.Chdir(root)
	environment := &helpersFailingEnvironmentServer{
		testEnvironmentServiceServer: testEnvironmentServiceServer{current: &azdext.Environment{Name: "dev"}},
		getValuesErr:                 errors.New("environment loading stopped"),
	}
	client := newTestAzdClient(t, environment, nil)
	ctx, timing := inittelemetry.NewContext(t.Context())
	require.ErrorContains(t, ejectInfraAfterInit(ctx, "bicep", client), "environment loading stopped")
	recorder := &initTimingRecorder{}
	timing.Flush(ctx, recorder)
	require.Empty(t, recordedStepDurations(t, recorder, inittelemetry.InfraGeneration))
	require.NoDirExists(t, filepath.Join(root, "infra"))
}

func TestEjectInfraAfterInit_PropagatesInvalidFoundryConfiguration(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	projectRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "azure.yaml"), []byte(`name: test
services:
  first-project:
    host: azure.ai.project
  second-project:
    host: azure.ai.project
`), 0600))
	t.Chdir(projectRoot)

	err := ejectInfraAfterInit(t.Context(), "bicep")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok, "expected *azdext.LocalError, got %T", err)
	assert.Equal(t, exterrors.CodeInfraEjectMultipleFoundryServices, localErr.Code)
	assert.NoDirExists(t, filepath.Join(projectRoot, "infra"))
}

func TestHasFoundryServiceForEject(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		yaml        string
		omitYAML    bool
		want        bool
		wantErrCode string
	}{
		{name: "foundry project service", yaml: validFoundryAzureYAML, want: true},
		{
			name: "legacy foundry host",
			yaml: `name: my-project
services:
  agent:
    host: azure.ai.agent
`,
			want: true,
		},
		{
			name: "non-foundry services only",
			yaml: `name: my-project
services:
  web:
    host: containerapp
    project: src/web
`,
			want: false,
		},
		{name: "no services block", yaml: "name: my-project\n", want: false},
		{
			name: "multiple foundry services",
			yaml: `name: my-project
services:
  first:
    host: azure.ai.project
  second:
    host: azure.ai.project
`,
			wantErrCode: exterrors.CodeInfraEjectMultipleFoundryServices,
		},
		{name: "azure.yaml missing", omitYAML: true, wantErrCode: exterrors.CodeInfraEjectAzureYamlMissing},
		{
			name:        "malformed yaml",
			yaml:        "name: my-project\nservices: [oops\n",
			wantErrCode: exterrors.CodeInvalidAzureYaml,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if !tt.omitYAML {
				mustWriteFile(t, filepath.Join(dir, "azure.yaml"), tt.yaml)
			}

			got, err := hasFoundryServiceForEject(dir)
			if tt.wantErrCode != "" {
				require.Error(t, err)
				localErr, ok := errors.AsType[*azdext.LocalError](err)
				require.True(t, ok, "expected *azdext.LocalError, got %T", err)
				assert.Equal(t, tt.wantErrCode, localErr.Code)
				assert.False(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFindFoundryServiceForEject_ProjectPrecedesLegacyNetwork(t *testing.T) {
	for _, legacyHost := range []string{"azure.ai.agent", "microsoft.foundry"} {
		t.Run(legacyHost, func(t *testing.T) {
			raw := []byte(`name: my-project
services:
  project:
    host: azure.ai.project
  legacy:
    host: ` + legacyHost + `
    image: registry.example/agent:latest
    network:
      mode: managed
`)

			selected, err := findFoundryServiceForEject(raw)
			require.NoError(t, err)
			assert.Equal(t, "project", selected)

			dir := t.TempDir()
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"), string(raw))
			withCapturedStdout(t, func() {
				require.NoError(t, ejectInfra(dir, "bicep"))
			})
			assert.FileExists(t, filepath.Join(dir, "infra", "main.bicep"))
		})
	}
}

func TestFindFoundryServiceForEject_RejectsLegacyNetworkWithoutProject(t *testing.T) {
	for _, legacyHost := range []string{"azure.ai.agent", "microsoft.foundry"} {
		t.Run(legacyHost, func(t *testing.T) {
			raw := []byte(`name: my-project
services:
  legacy:
    host: ` + legacyHost + `
    network:
      mode: managed
`)

			_, err := findFoundryServiceForEject(raw)
			require.Error(t, err)
			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			assert.Equal(t, exterrors.CodeInvalidAzureYaml, localErr.Code)
			assert.Contains(t, localErr.Message, "network: is only supported")

			dir := t.TempDir()
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"), string(raw))
			err = ejectInfra(dir, "bicep")
			require.Error(t, err)
			assert.NoDirExists(t, filepath.Join(dir, "infra"))
		})
	}
}

func TestEnsureInfraDirAbsent(t *testing.T) {
	t.Parallel()

	t.Run("absent", func(t *testing.T) {
		t.Parallel()
		assert.NoError(t, ensureInfraDirAbsent(t.TempDir()))
	})

	t.Run("directory present", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra"), 0o750))

		err := ensureInfraDirAbsent(dir)
		require.Error(t, err)
		localErr, ok := errors.AsType[*azdext.LocalError](err)
		require.True(t, ok, "expected *azdext.LocalError, got %T", err)
		assert.Equal(t, exterrors.CodeInfraEjectExists, localErr.Code)
	})

	t.Run("file present", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		mustWriteFile(t, filepath.Join(dir, "infra"), "not a dir")

		err := ensureInfraDirAbsent(dir)
		require.Error(t, err)
		localErr, ok := errors.AsType[*azdext.LocalError](err)
		require.True(t, ok, "expected *azdext.LocalError, got %T", err)
		assert.Equal(t, exterrors.CodeInfraEjectExists, localErr.Code)
	})

	t.Run("dangling symlink present", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("creating symlinks requires elevated privileges on some Windows hosts")
		}

		dir := t.TempDir()
		require.NoError(t, os.Symlink("missing-target", filepath.Join(dir, "infra")))

		err := ensureInfraDirAbsent(dir)
		require.Error(t, err)
		localErr, ok := errors.AsType[*azdext.LocalError](err)
		require.True(t, ok, "expected *azdext.LocalError, got %T", err)
		assert.Equal(t, exterrors.CodeInfraEjectExists, localErr.Code)
	})
}

// A project can point azd at IaC outside ./infra/ with `infra.path`. Eject
// always writes ./infra/, and the Terraform path drops `infra.path` on its way
// out, so such a project has to be refused before anything is written — an
// absent ./infra/ says nothing about whether the project owns infrastructure.
func TestEnsureDefaultInfraPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		yaml     string
		wantCode string
	}{
		{name: "no infra block", yaml: "name: my-project\n"},
		{name: "infra block without path", yaml: "name: my-project\ninfra:\n  provider: bicep\n"},
		{name: "explicit default path", yaml: "name: my-project\ninfra:\n  path: infra\n"},
		{name: "explicit default path dot-prefixed", yaml: "name: my-project\ninfra:\n  path: ./infra\n"},
		{name: "explicit default path windows separators", yaml: "name: my-project\ninfra:\n  path: .\\infra\n"},
		{name: "empty path", yaml: "name: my-project\ninfra:\n  path: \"\"\n"},
		{
			name:     "custom path",
			yaml:     "name: my-project\ninfra:\n  path: myinfra\n",
			wantCode: exterrors.CodeInfraEjectCustomInfraPath,
		},
		{
			name:     "nested path",
			yaml:     "name: my-project\ninfra:\n  path: deploy/infra\n",
			wantCode: exterrors.CodeInfraEjectCustomInfraPath,
		},
		{
			name:     "space-padded path remains custom",
			yaml:     "name: my-project\ninfra:\n  path: \" infra \"\n",
			wantCode: exterrors.CodeInfraEjectCustomInfraPath,
		},
		{name: "malformed yaml", yaml: "name: [unterminated\n", wantCode: exterrors.CodeInvalidAzureYaml},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ensureDefaultInfraPath([]byte(tt.yaml))
			if tt.wantCode == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected *azdext.LocalError, got %T", err)
			assert.Equal(t, tt.wantCode, localErr.Code)
			if tt.wantCode == exterrors.CodeInfraEjectCustomInfraPath {
				assert.Contains(t, localErr.Suggestion, "without --infra",
					"the non-destructive path has to be offered")
			}
		})
	}
}

func TestEnsureDefaultInfraModule(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		yaml     string
		wantCode string
	}{
		{name: "no infra block", yaml: "name: my-project\n"},
		{name: "infra block without module", yaml: "name: my-project\ninfra:\n  provider: bicep\n"},
		{name: "explicit default module", yaml: "name: my-project\ninfra:\n  module: main\n"},
		{name: "dot-prefixed default module", yaml: "name: my-project\ninfra:\n  module: ./main\n"},
		{
			name:     "trailing separator is not the default module",
			yaml:     "name: my-project\ninfra:\n  module: main/\n",
			wantCode: exterrors.CodeInfraEjectCustomModule,
		},
		{
			name:     "trailing dot segment is not the default module",
			yaml:     "name: my-project\ninfra:\n  module: main/.\n",
			wantCode: exterrors.CodeInfraEjectCustomModule,
		},
		{
			name:     "custom module",
			yaml:     "name: my-project\ninfra:\n  module: platform\n",
			wantCode: exterrors.CodeInfraEjectCustomModule,
		},
		{
			name:     "type-invalid module",
			yaml:     "name: my-project\ninfra:\n  module: [main]\n",
			wantCode: exterrors.CodeInvalidAzureYaml,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := ensureDefaultInfraModule([]byte(tt.yaml))
			if tt.wantCode == "" {
				assert.NoError(t, err)
				return
			}

			require.Error(t, err)
			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected *azdext.LocalError, got %T", err)
			assert.Equal(t, tt.wantCode, localErr.Code)
			if tt.wantCode == exterrors.CodeInfraEjectCustomModule {
				assert.Contains(t, localErr.Message, "infra.module")
				assert.Contains(t, localErr.Suggestion, "without --infra")
			}
		})
	}
}

func TestEnsureNoInfraLayers(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		yaml     string
		wantCode string
	}{
		{name: "no infra block", yaml: "name: my-project\n"},
		{name: "empty layers", yaml: "name: my-project\ninfra:\n  layers: []\n"},
		{
			name: "layer with explicit provider",
			yaml: `name: my-project
infra:
  provider: terraform
  layers:
    - name: app
      provider: bicep
      path: infra/app
`,
			wantCode: exterrors.CodeInfraEjectLayersUnsupported,
		},
		{
			name: "layer inherits root provider",
			yaml: `name: my-project
infra:
  provider: terraform
  layers:
    - name: app
      path: infra/app
`,
			wantCode: exterrors.CodeInfraEjectLayersUnsupported,
		},
		{
			name:     "type-invalid layers",
			yaml:     "name: my-project\ninfra:\n  layers: unexpected\n",
			wantCode: exterrors.CodeInvalidAzureYaml,
		},
		{name: "malformed yaml", yaml: "name: [unterminated\n", wantCode: exterrors.CodeInvalidAzureYaml},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := ensureNoInfraLayers([]byte(tt.yaml))
			if tt.wantCode == "" {
				assert.NoError(t, err)
				return
			}

			require.Error(t, err)
			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected *azdext.LocalError, got %T", err)
			assert.Equal(t, tt.wantCode, localErr.Code)
			if tt.wantCode == exterrors.CodeInfraEjectLayersUnsupported {
				assert.Contains(t, localErr.Suggestion, "without --infra")
			}
		})
	}
}

func TestEnsureCompatibleInfraProvider(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		yaml      string
		requested string
		wantCode  string
	}{
		{name: "unspecified provider accepts bicep", yaml: "name: my-project\n", requested: "bicep"},
		{
			name:      "bicep provider accepts bicep",
			yaml:      "name: my-project\ninfra:\n  provider: bicep\n",
			requested: "bicep",
		},
		{
			name:      "foundry provider accepts bicep",
			yaml:      "name: my-project\ninfra:\n  provider: microsoft.foundry\n",
			requested: "bicep",
		},
		{
			name:      "terraform provider rejects bicep",
			yaml:      "name: my-project\ninfra:\n  provider: terraform\n",
			requested: "bicep",
			wantCode:  exterrors.CodeInfraEjectProviderConflict,
		},
		{
			name:      "terraform provider accepts terraform",
			yaml:      "name: my-project\ninfra:\n  provider: terraform\n",
			requested: "terraform",
		},
		{
			name:      "type-invalid provider",
			yaml:      "name: my-project\ninfra:\n  provider: [terraform]\n",
			requested: "terraform",
			wantCode:  exterrors.CodeInvalidAzureYaml,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := ensureCompatibleInfraProvider([]byte(tt.yaml), tt.requested)
			if tt.wantCode == "" {
				assert.NoError(t, err)
				return
			}

			require.Error(t, err)
			localErr, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected *azdext.LocalError, got %T", err)
			assert.Equal(t, tt.wantCode, localErr.Code)
			if tt.wantCode == exterrors.CodeInfraEjectProviderConflict {
				assert.Contains(t, localErr.Message, "ignore the generated files")
				assert.Contains(t, localErr.Suggestion, "--infra=terraform")
			}
		})
	}
}

func TestResolveInfraGate_AllowsCustomInfraPath(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{
			name: "project without a foundry service",
			yaml: `name: my-project
infra:
  path: myinfra
services:
  web:
    host: containerapp
`,
		},
		{
			name: "project that already declares a foundry service",
			yaml: `name: my-project
infra:
  path: myinfra
services:
  ai-project:
    host: azure.ai.project
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AZD_EXEC_PROJECT_DIR", "")
			projectRoot := t.TempDir()
			mustWriteFile(t, filepath.Join(projectRoot, "azure.yaml"), tt.yaml)
			// The declared directory exists; ./infra/ deliberately does not, so
			// only the infra.path check can catch this.
			require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, "myinfra"), 0o750))
			t.Chdir(projectRoot)

			gate, err := resolveInfraGate("bicep")
			require.NoError(t, err)
			assert.Equal(t, tt.name == "project that already declares a foundry service", gate.standaloneEject)
		})
	}
}

func TestEjectInfra_Terraform_HonorsCustomInfraPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	azureYAML := `name: my-project
infra:
  path: myinfra
services:
  my-foundry:
    host: azure.ai.project
`
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), azureYAML)

	require.NoError(t, ejectInfra(dir, "terraform"))
	assert.FileExists(t, filepath.Join(dir, "myinfra", "main.tf"))
	assert.FileExists(t, filepath.Join(dir, "myinfra", "main.tfvars.json"))
}

func TestResolveInfraGate_AllowsInfraLayers(t *testing.T) {
	tests := []struct {
		name string
		host string
	}{
		{name: "init fall-through", host: "containerapp"},
		{name: "standalone eject", host: "azure.ai.project"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AZD_EXEC_PROJECT_DIR", "")
			projectRoot := t.TempDir()
			mustWriteFile(t, filepath.Join(projectRoot, "azure.yaml"), fmt.Sprintf(`name: my-project
infra:
  provider: terraform
  layers:
    - name: existing
      path: infra/existing
services:
  service:
    host: %s
`, tt.host))
			t.Chdir(projectRoot)

			gate, err := resolveInfraGate("terraform")
			require.NoError(t, err)
			assert.Equal(t, tt.host == "azure.ai.project", gate.standaloneEject)
		})
	}
}

func TestResolveInfraGate_DefersProviderCompatibility(t *testing.T) {
	tests := []struct {
		name string
		host string
	}{
		{name: "init fall-through", host: "containerapp"},
		{name: "standalone eject", host: "azure.ai.project"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AZD_EXEC_PROJECT_DIR", "")
			projectRoot := t.TempDir()
			mustWriteFile(t, filepath.Join(projectRoot, "azure.yaml"), fmt.Sprintf(`name: my-project
infra:
  provider: terraform
services:
  service:
    host: %s
`, tt.host))
			t.Chdir(projectRoot)

			gate, err := resolveInfraGate("bicep")
			require.NoError(t, err)
			assert.Equal(t, tt.host == "azure.ai.project", gate.standaloneEject)
		})
	}
}

func TestResolveInfraGate_AllowsCustomInfraModule(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	projectRoot := t.TempDir()
	mustWriteFile(t, filepath.Join(projectRoot, "azure.yaml"), `name: my-project
infra:
  module: platform
services:
  service:
    host: containerapp
`)
	t.Chdir(projectRoot)

	gate, err := resolveInfraGate("bicep")
	require.NoError(t, err)
	assert.False(t, gate.standaloneEject)
}

func TestEjectInfra_RefusesOnlyFoundryLayer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	azureYAML := `name: my-project
infra:
  provider: terraform
  layers:
    - name: foundry
      path: infra/foundry
services:
  my-foundry:
    host: azure.ai.project
`
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), azureYAML)

	err := ejectInfra(dir, "terraform")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok, "expected *azdext.LocalError, got %T", err)
	assert.Equal(t, exterrors.CodeInvalidAzureYaml, localErr.Code)
	assert.NoDirExists(t, filepath.Join(dir, "infra"))

	raw, readErr := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec // G304: test path from t.TempDir()
	require.NoError(t, readErr)
	assert.Equal(t, azureYAML, string(raw), "a refused eject must not rewrite the provider or layers")
}

func TestEjectInfra_HonorsCustomInfraModule(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{"bicep", "terraform"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			azureYAML := `name: my-project
infra:
  module: platform
services:
  my-foundry:
    host: azure.ai.project
`
			mustWriteFile(t, filepath.Join(dir, "azure.yaml"), azureYAML)

			require.NoError(t, ejectInfra(dir, provider))
			if provider == "bicep" {
				assert.FileExists(t, filepath.Join(dir, "infra", "platform.bicep"))
				assert.FileExists(t, filepath.Join(dir, "infra", "platform.parameters.json"))
			} else {
				assert.FileExists(t, filepath.Join(dir, "infra", "platform.tfvars.json"))
			}
		})
	}
}

func TestEjectInfra_BicepRefusesTerraformProvider(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	azureYAML := `name: my-project
infra:
  provider: terraform
services:
  my-foundry:
    host: azure.ai.project
`
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), azureYAML)

	err := ejectInfra(dir, "bicep")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok, "expected *azdext.LocalError, got %T", err)
	assert.Equal(t, exterrors.CodeInvalidAzureYaml, localErr.Code)
	assert.NoDirExists(t, filepath.Join(dir, "infra"))
}

// TestResolveInfraGate_ExistingProjectWithoutFoundryServiceRunsInit is the
// regression test for #9124: `azd ai agent init --infra` inside an azd project
// that has no Foundry service must fall through to the normal init flow rather
// than refusing with CodeInfraEjectNoFoundryService ("nothing to eject").
func TestResolveInfraGate_ExistingProjectWithoutFoundryServiceRunsInit(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	projectRoot := t.TempDir()
	mustWriteFile(t, filepath.Join(projectRoot, "azure.yaml"), `name: my-project
services:
  web:
    host: containerapp
    project: src/web
`)
	t.Chdir(projectRoot)

	gate, err := resolveInfraGate("bicep")
	require.NoError(t, err, "an existing project without a Foundry service must not refuse")
	assert.False(t, gate.standaloneEject, "init runs first, then the trailing eject")
	assert.Equal(t, projectRoot, gate.projectRoot)
}

func TestResolveInfraGate_ExistingFoundryProjectEjectsStandalone(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	projectRoot := t.TempDir()
	mustWriteFile(t, filepath.Join(projectRoot, "azure.yaml"), validFoundryAzureYAML)
	t.Chdir(projectRoot)

	gate, err := resolveInfraGate("bicep")
	require.NoError(t, err)
	assert.True(t, gate.standaloneEject)
	assert.Equal(t, projectRoot, gate.projectRoot)
}

func TestResolveInfraGate_NoProjectRunsInit(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	t.Chdir(t.TempDir())

	gate, err := resolveInfraGate("bicep")
	require.NoError(t, err)
	assert.False(t, gate.standaloneEject)
	assert.Empty(t, gate.projectRoot, "no project root to eject from yet")
}

func TestResolveInfraGate_AllowsExistingInfraBeforeRunningInit(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	projectRoot := t.TempDir()
	mustWriteFile(t, filepath.Join(projectRoot, "azure.yaml"), `name: my-project
services:
  web:
    host: containerapp
`)
	require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, "infra"), 0o750))
	t.Chdir(projectRoot)

	gate, err := resolveInfraGate("bicep")
	require.NoError(t, err)
	assert.False(t, gate.standaloneEject)
	assert.Equal(t, projectRoot, gate.projectRoot)
}

func TestResolveInfraGate_PropagatesInvalidFoundryConfiguration(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	projectRoot := t.TempDir()
	mustWriteFile(t, filepath.Join(projectRoot, "azure.yaml"), `name: my-project
services:
  first:
    host: azure.ai.project
  second:
    host: azure.ai.project
`)
	t.Chdir(projectRoot)

	_, err := resolveInfraGate("bicep")
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok, "expected *azdext.LocalError, got %T", err)
	assert.Equal(t, exterrors.CodeInfraEjectMultipleFoundryServices, localErr.Code)
}

// End-to-end through cobra with nothing in the way: before #9124 this returned
// CodeInfraEjectNoFoundryService before the command did anything else. The gate
// now falls through, so the run reaches the normal init flow and only stops
// there, on the azd host RPCs this test deliberately leaves unreachable.
//
// The interesting assertions are negative — no eject-gate refusal fires, and a
// refused-at-the-gate run cannot be mistaken for a fall-through because it never
// reaches the azd host at all.
func TestInitInfra_ExistingProjectWithoutFoundryServiceFallsThroughToInit(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	// No azd host, and no `azd` on PATH for the auth probe, so the run fails at
	// a fixed point inside init instead of depending on the developer's machine.
	t.Setenv("AZD_SERVER", "")
	t.Setenv("PATH", "")
	projectRoot := t.TempDir()
	azureYAML := `name: my-project
services:
  web:
    host: containerapp
`
	mustWriteFile(t, filepath.Join(projectRoot, "azure.yaml"), azureYAML)
	t.Chdir(projectRoot)

	cmd := newInitCommand(&azdext.ExtensionContext{})
	cmd.SetArgs([]string{"--infra"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	var execErr error
	withCapturedStdout(t, func() {
		execErr = cmd.Execute()
	})

	require.Error(t, execErr, "init cannot complete without an azd host")
	if localErr, ok := errors.AsType[*azdext.LocalError](execErr); ok {
		assert.NotContains(t, []string{
			exterrors.CodeInfraEjectNoFoundryService,
			exterrors.CodeInfraEjectExists,
			exterrors.CodeInfraEjectCustomInfraPath,
			exterrors.CodeInfraEjectConflictingArguments,
		}, localErr.Code, "--infra must not refuse a project that simply has no agent service yet")
	}
	assert.Contains(t, execErr.Error(), "rpc error",
		"the run has to get far enough into init to talk to the azd host")

	// A refusal at the gate is the only thing that could have stopped the run
	// earlier, and it would have left these untouched too — so also assert init
	// did not half-write anything on its way out.
	assert.NoDirExists(t, filepath.Join(projectRoot, "infra"))
	raw, err := os.ReadFile(filepath.Join(projectRoot, "azure.yaml")) //nolint:gosec // G304: test path from t.TempDir()
	require.NoError(t, err)
	assert.Equal(t, azureYAML, string(raw))
}

// The fall-through only pays off if the trailing eject still runs: every init
// exit path ends in ejectInfraAfterInit. Drive that seam end to end — gate,
// then the azure.yaml mutation init performs when it adds the agent service,
// then the trailing eject — so a regression that stopped generating IaC after
// init on an existing project cannot pass.
//
// The init flow in between is exercised by its own tests; reproducing it here
// would mean standing up the whole azd host (prompts, model catalog, template
// download), which belongs in the functional suite.
func TestInitInfra_FallThroughEjectsAfterInitAddsFoundryService(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	projectRoot := t.TempDir()
	mustWriteFile(t, filepath.Join(projectRoot, "azure.yaml"), `name: my-project
services:
  web:
    host: containerapp
`)
	t.Chdir(projectRoot)

	gate, err := resolveInfraGate("bicep")
	require.NoError(t, err)
	require.False(t, gate.standaloneEject, "no Foundry service yet, so init has to run first")
	require.Equal(t, projectRoot, gate.projectRoot)

	// Stand in for the init flow: add the Foundry project service the same way
	// init does before it hands off to ejectInfraAfterInit.
	mustWriteFile(t, filepath.Join(projectRoot, "azure.yaml"), `name: my-project
services:
  web:
    host: containerapp
  ai-project:
    host: azure.ai.project
    deployments:
      - name: gpt-4-1-mini
        model:
          name: gpt-4.1-mini
          format: OpenAI
          version: "2024-07-18"
        sku:
          name: GlobalStandard
          capacity: 50
`)

	withCapturedStdout(t, func() {
		require.NoError(t, ejectInfraAfterInit(t.Context(), "bicep"))
	})

	assert.FileExists(t, filepath.Join(projectRoot, "infra", "main.bicep"))
	assert.FileExists(t, filepath.Join(projectRoot, "infra", "main.parameters.json"))

	// The project's pre-existing service has to survive the round trip.
	raw, err := os.ReadFile(filepath.Join(projectRoot, "azure.yaml")) //nolint:gosec // G304: test path from t.TempDir()
	require.NoError(t, err)
	assert.Contains(t, string(raw), "host: containerapp")
	assert.Contains(t, string(raw), "host: azure.ai.project")
}

func TestEjectInfra_Terraform_HappyPath_WritesExpectedFiles(t *testing.T) {
	// Not parallel: captures os.Stdout (see TestEjectInfra_HappyPath_WritesExpectedFiles).
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), validFoundryAzureYAML)

	stdout := withCapturedStdout(t, func() {
		require.NoError(t, ejectInfra(dir, "terraform"))
	})

	// Every embedded .tf under templates/terraform/ should be on disk under
	// ./infra/, plus the generated marker and main.tfvars.json. Bicep artifacts must NOT
	// be present.
	expected := []string{
		filepath.Join("infra", "provider.tf"),
		filepath.Join("infra", "variables.tf"),
		filepath.Join("infra", "main.tf"),
		filepath.Join("infra", "container-registry.tf"),
		filepath.Join("infra", "outputs.tf"),
		filepath.Join("infra", "main.tfvars.json"),
		filepath.Join("infra", foundryTerraformMarker),
	}
	for _, rel := range expected {
		info, err := os.Stat(filepath.Join(dir, rel))
		require.NoError(t, err, "expected file %s", rel)
		assert.Greater(t, info.Size(), int64(0), "file %s should not be empty", rel)
	}

	// Bicep outputs must not leak onto the Terraform path.
	for _, rel := range []string{
		filepath.Join("infra", "main.bicep"),
		filepath.Join("infra", "main.parameters.json"),
		filepath.Join("infra", "modules", "acr.bicep"),
	} {
		_, err := os.Stat(filepath.Join(dir, rel))
		assert.True(t, os.IsNotExist(err), "%s must not be written on the terraform path", rel)
	}

	// Summary mentions the created files and the azure.yaml provider stamp.
	assert.Contains(t, stdout, "Generating infrastructure files from azure.yaml")
	assert.Contains(t, stdout, "infra/main.tf")
	assert.Contains(t, stdout, "infra/main.tfvars.json")
	assert.Contains(t, stdout, "infra.provider: terraform")
	assert.Contains(t, stdout, "azd provision")

	rawYAML, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec // G304: test path from t.TempDir()
	require.NoError(t, err)
	var projectDoc struct {
		Infra struct {
			Provider string `yaml:"provider"`
			Layers   []any  `yaml:"layers"`
		} `yaml:"infra"`
	}
	require.NoError(t, yaml.Unmarshal(rawYAML, &projectDoc))
	assert.Equal(t, "terraform", projectDoc.Infra.Provider)
	assert.Empty(t, projectDoc.Infra.Layers)

	// This fixture has a docker: agent, so acr.tf is present and the generated
	// outputs.tf must reference the registry resources (not empty strings).
	outputs, err := os.ReadFile(filepath.Join(dir, "infra", "outputs.tf")) //nolint:gosec // G304: test path from t.TempDir()
	require.NoError(t, err)
	assert.Contains(t, string(outputs), "azurerm_container_registry.this.login_server",
		"docker fixture => ACR outputs reference the registry")
}

func TestEjectInfra_Terraform_StampsProviderInAzureYaml(t *testing.T) {
	// Not parallel: captures os.Stdout.
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), validFoundryAzureYAML)

	withCapturedStdout(t, func() {
		require.NoError(t, ejectInfra(dir, "terraform"))
	})

	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec // G304: test file path from t.TempDir()
	require.NoError(t, err)

	var doc struct {
		Infra struct {
			Provider string `yaml:"provider"`
			Path     string `yaml:"path"`
		} `yaml:"infra"`
		Services map[string]any `yaml:"services"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))

	// The Terraform path is the one place eject mutates azure.yaml: the
	// provider must flip from microsoft.foundry to terraform so azd-core's
	// built-in provider handles provisioning.
	assert.Equal(t, "terraform", doc.Infra.Provider)
	assert.Empty(t, doc.Infra.Path, "starter infra.path must be dropped")
	// The rest of azure.yaml (services) must survive the edit.
	require.Contains(t, doc.Services, "my-foundry")
}

func TestEjectInfra_Terraform_TfvarsShape(t *testing.T) {
	// Not parallel: captures os.Stdout.
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), validFoundryAzureYAML)

	withCapturedStdout(t, func() {
		require.NoError(t, ejectInfra(dir, "terraform"))
	})

	raw, err := os.ReadFile(filepath.Join(dir, "infra", "main.tfvars.json")) //nolint:gosec // G304: test file path from t.TempDir()
	require.NoError(t, err)

	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc), "main.tfvars.json must be valid JSON")

	// Static keys carry ${...} placeholders azd resolves at provision time.
	assert.Equal(t, "${AZURE_LOCATION}", doc["location"])
	assert.Equal(t, "${AZURE_RESOURCE_GROUP}", doc["resource_group_name"])
	assert.Equal(t, "${AZURE_AI_PROJECT_NAME}", doc["foundry_project_name"])
	assert.Equal(t, "${AZURE_SUBSCRIPTION_ID}", doc["subscription_id"])
	assert.NotContains(t, doc, "principal_id")
	assert.NotContains(t, doc, "create_resource_group")

	// include_acr is NOT written to tfvars; the ACR decision is the presence of
	// acr.tf at eject time, not a Terraform variable.
	assert.NotContains(t, doc, "include_acr",
		"include_acr must not be emitted to main.tfvars.json")

	// deployments is the synthesizer-derived value carried into tfvars.
	deps, ok := doc["deployments"].([]any)
	require.True(t, ok, "deployments should be an array, got %T", doc["deployments"])
	require.Len(t, deps, 1)

	assert.NotContains(t, doc, "connections")
	assert.NotContains(t, doc, "connectionCredentials")
}

func TestEjectInfra_Terraform_NoDockerOmitsAcr(t *testing.T) {
	// Not parallel: captures os.Stdout.
	dir := t.TempDir()
	// A prebuilt selection needs no source-build registry.
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
services:
  my-foundry:
    host: azure.ai.project
    deployments: []
    agents:
      - name: my-agent
        image: registry.io/myorg/myagent:latest
`)

	withCapturedStdout(t, func() {
		require.NoError(t, ejectInfra(dir, "terraform", map[string]string{"AZD_AGENT_SKIP_ACR": "true"}))
	})

	// No source-build resources are needed for a pre-built image.
	_, err := os.Stat(filepath.Join(dir, "infra", "container-registry.tf"))
	assert.True(t, os.IsNotExist(err), "acr.tf must be omitted for pre-built images")

	// outputs.tf must not contain any ACR output at all when ACR is not used --
	// no resource references and no empty-string placeholders.
	outputs, err := os.ReadFile(filepath.Join(dir, "infra", "outputs.tf")) //nolint:gosec // G304: test path from t.TempDir()
	require.NoError(t, err)
	assert.NotContains(t, string(outputs), "azurerm_container_registry",
		"no ACR resource references when acr.tf is omitted")
	assert.NotContains(t, string(outputs), "azapi_resource.acr_connection",
		"no ACR connection reference when acr.tf is omitted")
	assert.NotContains(t, string(outputs), "AZURE_CONTAINER_REGISTRY_ENDPOINT",
		"ACR outputs must be omitted entirely, not emitted as empty strings")
	assert.NotContains(t, string(outputs), "AZURE_CONTAINER_REGISTRY_RESOURCE_ID")
	assert.NotContains(t, string(outputs), "AZURE_AI_PROJECT_ACR_CONNECTION_NAME")
	// The non-ACR outputs are still present.
	assert.Contains(t, string(outputs), "AZURE_FOUNDRY_RESOURCE_GROUP")
	assert.Contains(t, string(outputs), "FOUNDRY_PROJECT_ENDPOINT")

	// main.tf must not carry any ACR leftovers (e.g. container_registry_name).
	main, err := os.ReadFile(filepath.Join(dir, "infra", "main.tf")) //nolint:gosec // G304: test path from t.TempDir()
	require.NoError(t, err)
	assert.NotContains(t, string(main), "container_registry",
		"main.tf must have no ACR references when ACR is not used")

	// include_acr is not emitted to tfvars either.
	raw, err := os.ReadFile(filepath.Join(dir, "infra", "main.tfvars.json")) //nolint:gosec // G304: test file path from t.TempDir()
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	assert.NotContains(t, doc, "include_acr")
}

func TestEjectInfra_Terraform_MigratesExistingInfraToLayers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"),
		strings.Replace(validFoundryAzureYAML, "provider: microsoft.foundry", "provider: bicep", 1))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infra"), 0o750))
	mustWriteFile(t, filepath.Join(dir, "infra", "main.bicep"), "// existing infrastructure\n")

	err := ejectInfra(dir, "terraform")
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(dir, "infra", "foundry", "main.tf"))
	tfvars, err := os.ReadFile(filepath.Join(dir, "infra", "foundry", "main.tfvars.json")) //nolint:gosec
	require.NoError(t, err)
	var tfvarsDoc map[string]any
	require.NoError(t, json.Unmarshal(tfvars, &tfvarsDoc))
	assert.NotContains(t, tfvarsDoc, "create_resource_group")
	assert.Equal(t, "${AZURE_FOUNDRY_RESOURCE_GROUP=rg-${AZURE_ENV_NAME}-foundry}",
		tfvarsDoc["resource_group_name"])
	assert.Equal(t, "${AZURE_AI_PROJECT_NAME=}", tfvarsDoc["foundry_project_name"])
	assert.Equal(t, "${AZD_RESOURCE_TOKEN_SALT}", tfvarsDoc["resource_token_salt"])

	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec // G304: test file path from t.TempDir()
	require.NoError(t, err)
	assert.Contains(t, string(raw), "path: infra/foundry")
	assert.Contains(t, string(raw), "provider: terraform")
}

func TestEjectInfra_Terraform_RefusesWhenNetworkDeclared(t *testing.T) {
	t.Parallel()
	// Private networking is Bicep-only: the Terraform module has no VNet / PE /
	// DNS / networkInjections resources. Ejecting it for a network: service would
	// silently drop the config and provision a public account. Eject must refuse
	// rather than emit an insecure template.
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "azure.yaml"), `name: my-project
infra:
  provider: microsoft.foundry
services:
  my-foundry:
    host: azure.ai.project
    network:
      peSubnet: {vnet: "${AZURE_VNET_ID}", name: pe-subnet}
    monitoring:
      enabled: false
    deployments: []
    agents:
      - name: my-agent
        image: registry.io/myorg/myagent:latest
`)

	err := ejectInfra(dir, "terraform", map[string]string{"AZD_AGENT_SKIP_ACR": "true"})
	require.Error(t, err)
	localErr, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok, "expected structured azdext.LocalError, got %T", err)
	assert.Equal(t, exterrors.CodeInfraEjectNetworkUnsupported, localErr.Code)

	// The refusal must fire before any files land or azure.yaml is stamped.
	_, statErr := os.Stat(filepath.Join(dir, "infra"))
	assert.True(t, os.IsNotExist(statErr), "infra/ must not be written when eject refuses")
	raw, err := os.ReadFile(filepath.Join(dir, "azure.yaml")) //nolint:gosec // G304: test file path from t.TempDir()
	require.NoError(t, err)
	assert.Contains(t, string(raw), "provider: microsoft.foundry",
		"azure.yaml must not be stamped when eject refuses")
}
