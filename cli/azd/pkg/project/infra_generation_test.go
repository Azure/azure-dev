// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	v1beta "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
	"github.com/azure/azure-dev/cli/azd/pkg/environment/azdcontext"
	"github.com/azure/azure-dev/cli/azd/pkg/infra/provisioning"
	"github.com/azure/azure-dev/cli/azd/pkg/ioc"
	"github.com/stretchr/testify/require"
)

type testInfrastructureGenerator struct {
	generate func(context.Context, *v1beta.InfraGenerateRequest) (*v1beta.InfraGenerateResponse, error)
}

func TestGenerationOutputPathSanitizesDefaultDirectory(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{"data-store", "infra/data-store"},
		{"data store", "infra/data store"},
		{`data<>:"/\|?*`, "infra/data_________"},
		{"data\x00\n", "infra/data__"},
		{"data. ", "infra/data"},
		{"../data", "infra/.._data"},
		{"..", "infra/_"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, generationOutputPath(provisioning.Options{Name: tt.name}))
		})
	}

}

func TestGenerationOutputPathIgnoresEntryPath(t *testing.T) {
	require.Equal(t, "infra/data", generationOutputPath(provisioning.Options{
		Name: "data", Path: "custom/output",
	}))
}

func TestGenerationOutputPathUnnamed(t *testing.T) {
	require.Equal(t, "infra", generationOutputPath(provisioning.Options{}))

	require.Equal(t, "infra", generationOutputPath(provisioning.Options{Path: "custom/output"}),
		"path is ignored and doesn't affect infra path")
}

func TestGenerationOutputPathWindowsDeviceNames(t *testing.T) {
	for _, name := range []string{"con", "LPT1.logs"} {
		want := "infra/" + name
		if runtime.GOOS == "windows" {
			want = "infra/_" + name
		}
		require.Equal(t, want, generationOutputPath(provisioning.Options{Name: name}))
	}
}

func (g *testInfrastructureGenerator) Generate(
	ctx context.Context, request *v1beta.InfraGenerateRequest,
) (*v1beta.InfraGenerateResponse, error) {
	return g.generate(ctx, request)
}

func generationTestManager(
	t *testing.T, provider *testInfrastructureGenerator, config *ProjectConfig,
) *InfraGenerationManager {
	t.Helper()
	container := ioc.NewNestedContainer(nil)
	require.NoError(t, container.RegisterNamedTransient(InfraGenerationProviderKey("resources"),
		func() InfrastructureGenerator { return provider }))
	azdCtx, err := azdcontext.NewAzdContextFromWd(config.Path)
	require.NoError(t, err)
	return NewInfraGenerationManager(NewImportManager(nil), container, azdCtx)
}

const generationProject = `# Keep project comment
name: example
infra:
  layers:
    - name: existing
      provider: bicep
      path: infra/existing
    # Keep entry comment
    - name: data
      provider: resources # Keep provider comment
      dependsOn: [existing]
      hooks:
        postprovision:
          run: echo done
      config:
        files:
          type: storage
`

func generationTestConfig(t *testing.T, source string) *ProjectConfig {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "azure.yaml"), []byte(source), 0o600))
	config, err := Parse(t.Context(), source)
	require.NoError(t, err)
	config.Path = dir
	return config
}

func TestPrepareExtensionGenerationWithNamedTopLevelInfra(t *testing.T) {
	config := generationTestConfig(t, `name: example
infra:
  name: data
  provider: resources
  path: custom/output
`)
	manager := generationTestManager(t, &testInfrastructureGenerator{}, config)

	prepared, err := manager.PrepareExtensions(config)
	require.NoError(t, err)
	require.Equal(t, []string{"infra/data"}, prepared.OutputPaths())
}

func TestPrepareExtensionGenerationWithUnnamedTopLevelInfra(t *testing.T) {
	config := generationTestConfig(t, `name: example
infra:
  provider: resources
  path: custom/output
`)
	manager := generationTestManager(t, &testInfrastructureGenerator{}, config)

	prepared, err := manager.PrepareExtensions(config)
	require.NoError(t, err)
	require.Equal(t, []string{"infra"}, prepared.OutputPaths())
}

func TestPrepareExtensionGenerationRejectsCaseInsensitiveOutputPathCollision(t *testing.T) {
	config := generationTestConfig(t, `name: example
infra:
  layers:
    - name: data
      provider: resources
    - name: Data
      provider: resources
`)
	manager := generationTestManager(t, &testInfrastructureGenerator{}, config)

	_, err := manager.PrepareExtensions(config)
	require.ErrorContains(t, err, `infrastructure entries "data" and "Data" share output path "infra/Data"`)
}

func TestExtensionGenerationConfigRejectsUnnamedLayeredInfra(t *testing.T) {
	_, err := Parse(t.Context(), `name: example
layers:
  - name: data
    infra:
      - provider: resources
`)
	require.ErrorContains(t, err, "name must be specified for each provisioning layer")
}

func TestGenerateLegacyRejectsExtensionProviders(t *testing.T) {
	t.Parallel()

	extensionConfig := generationTestConfig(t, generationProject)
	manager := generationTestManager(t, &testInfrastructureGenerator{}, extensionConfig)
	_, err := manager.GenerateLegacy(t.Context(), extensionConfig)
	require.ErrorContains(t, err, "cannot be used with extension providers")
}

const aspireServiceSection = `services:
  apphost:
    project: ./apphost
    language: dotnet
    host: containerapp
`

const legacyResourcesSection = `resources:
  cache:
    type: db.redis
`

// aspireGenerationTestManager returns a manager whose importer detects the project's "apphost" service as an
// Aspire AppHost without needing the dotnet CLI.
func aspireGenerationTestManager(t *testing.T, config *ProjectConfig) *InfraGenerationManager {
	t.Helper()

	dotNetImporter := NewDotNetImporter(nil, nil, nil, nil, nil)
	dotNetImporter.hostCheck[filepath.Join(config.Path, "apphost")] = hostCheckResult{is: true}

	manager := generationTestManager(t, &testInfrastructureGenerator{}, config)
	manager.importer = NewImportManager(dotNetImporter)
	return manager
}

func TestInfraGenerationRejectsAspireWithLegacyResources(t *testing.T) {
	config := generationTestConfig(t, "name: example\n"+aspireServiceSection+legacyResourcesSection)

	_, err := aspireGenerationTestManager(t, config).GenerateLegacy(t.Context(), config)
	require.EqualError(t, err, "generation cannot combine an Aspire AppHost with a resources section")
}
