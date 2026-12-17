// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	v1beta "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
	"github.com/azure/azure-dev/cli/azd/pkg/environment/azdcontext"
	"github.com/azure/azure-dev/cli/azd/pkg/infra/provisioning"
	"github.com/azure/azure-dev/cli/azd/pkg/ioc"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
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
	tests := []struct {
		name        string
		directory   string
		windowsOnly string
	}{
		{name: "con", directory: "con", windowsOnly: "_con"},
		{name: "LPT1.logs", directory: "LPT1.logs", windowsOnly: "_LPT1.logs"},
		{name: "NUL. ", directory: "NUL", windowsOnly: "_NUL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := tt.directory
			if runtime.GOOS == "windows" {
				want = tt.windowsOnly
			}
			require.Equal(t, "infra/"+want, generationOutputPath(provisioning.Options{Name: tt.name}))
		})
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

func TestPrepareExtensionGenerationRejectsInvalidProjectYAML(t *testing.T) {
	config := generationTestConfig(t, generationProject)
	manager := generationTestManager(t, &testInfrastructureGenerator{}, config)
	file := filepath.Join(config.Path, "azure.yaml")
	require.NoError(t, os.WriteFile(file, []byte(generationProject+"invalid: [\n"), 0o600))

	prepared, err := manager.PrepareExtensions(config)
	require.ErrorContains(t, err, "reading project YAML")
	require.Nil(t, prepared)
}

func TestPrepareExtensionGenerationRejectsEditsSinceLoad(t *testing.T) {
	config := generationTestConfig(t, generationProject)
	manager := generationTestManager(t, &testInfrastructureGenerator{}, config)
	file := filepath.Join(config.Path, "azure.yaml")
	edited := strings.Replace(generationProject, "type: storage", "type: redis", 1)
	require.NoError(t, os.WriteFile(file, []byte(edited), 0o600))

	prepared, err := manager.PrepareExtensions(config)
	require.ErrorContains(t, err, `infrastructure entry "data" changed since the project was loaded`)
	require.Nil(t, prepared)
}

func TestPrepareExtensionGenerationRequiresRegisteredCapability(t *testing.T) {
	config := generationTestConfig(t, generationProject)
	manager := generationTestManager(t, &testInfrastructureGenerator{}, config)
	manager.locator = ioc.NewNestedContainer(nil)

	prepared, err := manager.PrepareExtensions(config)
	require.ErrorContains(t, err, `infrastructure provider "resources" does not have an available infra-generation-provider`)
	require.Nil(t, prepared)
}

func TestPrepareExtensionGenerationRejectsInvalidEntry(t *testing.T) {
	tests := []struct {
		name   string
		edit   func(*provisioning.Options)
		errMsg string
	}{
		{
			name:   "unnamed layered entry",
			edit:   func(entry *provisioning.Options) { entry.Name = "" },
			errMsg: "name must be specified for each layered infrastructure entry to generate",
		},
		{
			name: "invalid output path",
			edit: func(entry *provisioning.Options) {
				// The sanitizer leaves invalid UTF-8 for the path check to reject.
				entry.Name = "data\xff"
			},
			errMsg: `generated infrastructure output path "infra/data\xff" must be project-relative`,
		},
		{
			name:   "unencodable config",
			edit:   func(entry *provisioning.Options) { entry.Config = map[string]any{"invalid": struct{}{}} },
			errMsg: `encoding infrastructure entry "data"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := generationTestConfig(t, generationProject)
			tt.edit(&config.Infra.Layers[1])
			manager := generationTestManager(t, &testInfrastructureGenerator{}, config)

			prepared, err := manager.PrepareExtensions(config)
			require.ErrorContains(t, err, tt.errMsg)
			require.Nil(t, prepared)
		})
	}
}

func TestGenerateExtensionUpdatesLayeredProject(t *testing.T) {
	const source = `# Keep project comment
name: example
layers:
  - name: shared
    infra:
      - name: network
        provider: bicep
        path: infra/network
  - name: app
    infra:
      - name: data
        provider: resources # Keep provider comment
        path: custom\source
        module: obsolete
        config:
          files:
            type: storage
        hooks:
          postprovision:
            run: echo done
`
	config := generationTestConfig(t, source)
	replacementConfig, err := structpb.NewStruct(map[string]any{"workspace": "app"})
	require.NoError(t, err)
	manager := generationTestManager(t, &testInfrastructureGenerator{generate: func(
		_ context.Context, request *v1beta.InfraGenerateRequest,
	) (*v1beta.InfraGenerateResponse, error) {
		require.Equal(t, config.Path, request.ProjectPath)
		require.Equal(t, "infra/data", request.OutputPath)
		require.Equal(t, "data", request.Entry.Name)
		require.Equal(t, "custom/source", request.Entry.Path)
		require.Equal(t, "obsolete", request.Entry.Module)
		require.Equal(t, "storage", request.Entry.Config.Fields["files"].GetStructValue().Fields["type"].GetStringValue())
		require.True(t, request.Options.Force)
		return &v1beta.InfraGenerateResponse{Entry: &v1beta.ProvisioningOptions{
			Provider: "terraform",
			Path:     request.OutputPath,
			Config:   replacementConfig,
		}}, nil
	}}, config)

	prepared, err := manager.PrepareExtensions(config)
	require.NoError(t, err)
	require.Equal(t, []string{"infra/data"}, prepared.OutputPaths())
	require.NoError(t, prepared.Generate(t.Context(), &v1beta.InfraGenerateOptions{Force: true}))

	saved, err := os.ReadFile(filepath.Join(config.Path, "azure.yaml"))
	require.NoError(t, err)
	require.Contains(t, string(saved), "# Keep project comment")
	require.Contains(t, string(saved), "provider: terraform # Keep provider comment")
	require.YAMLEq(t, `name: example
layers:
  - name: shared
    infra:
      - name: network
        provider: bicep
        path: infra/network
  - name: app
    infra:
      - name: data
        provider: terraform
        path: infra/data
        config:
          workspace: app
        hooks:
          postprovision:
            run: echo done
`, string(saved))

	require.Equal(t, provisioning.Bicep, config.Layers[0].Infra[0].Provider)
	entry := config.Layers[1].Infra[0]
	require.Equal(t, provisioning.Terraform, entry.Provider)
	require.Equal(t, filepath.FromSlash("infra/data"), entry.Path)
	require.Empty(t, entry.Module)
	require.Equal(t, map[string]any{"workspace": "app"}, entry.Config)
}

func TestGenerateExtensionDoesNotOverwriteAnEditedEntry(t *testing.T) {
	source := generationProject + `    - name: queue
      provider: resources
`
	config := generationTestConfig(t, source)
	file := filepath.Join(config.Path, "azure.yaml")
	edited := source + "      path: custom/queue\n"
	var generated []string
	manager := generationTestManager(t, &testInfrastructureGenerator{generate: func(
		_ context.Context, request *v1beta.InfraGenerateRequest,
	) (*v1beta.InfraGenerateResponse, error) {
		generated = append(generated, request.Entry.Name)
		if request.Entry.Name == "queue" {
			require.NoError(t, os.WriteFile(file, []byte(edited), 0o600))
		}
		return &v1beta.InfraGenerateResponse{Entry: &v1beta.ProvisioningOptions{
			Provider: "bicep", Path: request.OutputPath,
		}}, nil
	}}, config)

	prepared, err := manager.PrepareExtensions(config)
	require.NoError(t, err)
	err = prepared.Generate(t.Context(), &v1beta.InfraGenerateOptions{})
	require.ErrorContains(t, err, `infrastructure entry "queue" changed during generation`)
	require.Equal(t, []string{"data", "queue"}, generated)
	saved, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, edited, string(saved), "neither replacement should be saved")
	require.Equal(t, provisioning.ProviderKind("resources"), config.Infra.Layers[1].Provider)
}

func TestGenerateExtensionRejectsInvalidReplacement(t *testing.T) {
	tests := []struct {
		name  string
		entry *v1beta.ProvisioningOptions
		error string
	}{
		{name: "missing provider", entry: &v1beta.ProvisioningOptions{Provider: " "},
			error: "returned no replacement provider entry"},
		{name: "path outside project", entry: &v1beta.ProvisioningOptions{Provider: "bicep", Path: "../outside"},
			error: "contains an invalid path or module"},
		{name: "module outside project", entry: &v1beta.ProvisioningOptions{Provider: "bicep", Module: "../outside"},
			error: "contains an invalid path or module"},
		{
			name:  "unsupported runtime options",
			entry: &v1beta.ProvisioningOptions{Provider: "bicep", VirtualEnv: map[string]string{"KEY": "value"}},
			error: "contains unsupported runtime or deployment stack options",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := generationTestConfig(t, generationProject)
			manager := generationTestManager(t, &testInfrastructureGenerator{generate: func(
				context.Context, *v1beta.InfraGenerateRequest,
			) (*v1beta.InfraGenerateResponse, error) {
				return &v1beta.InfraGenerateResponse{Entry: tt.entry}, nil
			}}, config)

			prepared, err := manager.PrepareExtensions(config)
			require.NoError(t, err)
			require.ErrorContains(t, prepared.Generate(t.Context(), &v1beta.InfraGenerateOptions{}), tt.error)
			saved, err := os.ReadFile(filepath.Join(config.Path, "azure.yaml"))
			require.NoError(t, err)
			require.Equal(t, generationProject, string(saved))
		})
	}
}

func TestGenerateExtensionStopsOnGeneratorError(t *testing.T) {
	source := generationProject + `    - name: queue
      provider: resources
`
	config := generationTestConfig(t, source)
	generateErr := errors.New("generation failed")
	var generated []string
	manager := generationTestManager(t, &testInfrastructureGenerator{generate: func(
		_ context.Context, request *v1beta.InfraGenerateRequest,
	) (*v1beta.InfraGenerateResponse, error) {
		generated = append(generated, request.Entry.Name)
		return nil, generateErr
	}}, config)

	prepared, err := manager.PrepareExtensions(config)
	require.NoError(t, err)
	err = prepared.Generate(t.Context(), &v1beta.InfraGenerateOptions{})
	require.ErrorIs(t, err, generateErr)
	require.ErrorContains(t, err, `generating infrastructure entry "data"`)
	require.Equal(t, []string{"data"}, generated)
	saved, err := os.ReadFile(filepath.Join(config.Path, "azure.yaml"))
	require.NoError(t, err)
	require.Equal(t, source, string(saved))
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
