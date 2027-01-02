// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/azure/azure-dev/cli/azd/internal/scaffold"
	"github.com/azure/azure-dev/cli/azd/pkg/azure"
	azdexec "github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/infra"
	"github.com/azure/azure-dev/cli/azd/pkg/tools"
	bicepTool "github.com/azure/azure-dev/cli/azd/pkg/tools/bicep"
	"github.com/stretchr/testify/require"
)

func TestStageSnapshotPreservesResolvedParameters(t *testing.T) {
	t.Parallel()
	params := azure.ArmParameters{
		"azdSnapshotValues": {Value: "name collision"},
		"number":            {Value: json.Number("9007199254740993")},
		"nested":            {Value: map[string]any{"object-key": []any{"quote'\n", nil, true}}},
		"secret": {KeyVaultReference: &azure.KeyVaultParameterReference{
			KeyVault: azure.KeyVaultReference{
				ID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/vault",
			},
			SecretName: "secret-name",
		}},
	}
	template := azure.RawArmTemplate(`{"parameters":{"azdSnapshotValues":{"type":"string"},
		"number":{"type":"int"},"nested":{"type":"object"},"secret":{"type":"securestring"}},"resources":[]}`)
	path, cleanup, err := stageSnapshot(template, params)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	dir := filepath.Dir(path)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	}
	source, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(source), `param azdSnapshotValues = 'name collision'`)
	require.Contains(t, string(source), `param number = sys.json('9007199254740993')`)
	require.Contains(t, string(source), "param secret = az.getSecret('sub', 'rg', 'vault', 'secret-name')")
	require.Contains(t, string(source), "'object-key': [")
	require.NoFileExists(t, filepath.Join(dir, "parameters.json"))
	original, err := os.ReadFile(filepath.Join(dir, "template.json"))
	require.NoError(t, err)
	require.Equal(t, []byte(template), original)
}

func snapshotBicepCommand(t *testing.T, binary string, args ...string) *exec.Cmd {
	t.Helper()
	//nolint:gosec // G204: tests find Bicep on PATH and supply their own arguments.
	return exec.CommandContext(t.Context(), binary, args...)
}

func installedSnapshotBicep(t *testing.T) string {
	t.Helper()
	required := os.Getenv("AZD_TEST_REQUIRE_BICEP") == "1"
	if required {
		require.False(t, testing.Short(), "required Bicep tests cannot run in short mode")
	}
	if testing.Short() {
		t.Skip("requires the Bicep CLI and non-short mode")
	}
	binary, err := exec.LookPath("bicep")
	if err != nil {
		if required {
			t.Fatal(err)
		}
		t.Skip("Bicep CLI not found on PATH")
	}
	versionOutput, err := snapshotBicepCommand(t, binary, "--version").Output()
	if err != nil {
		if required {
			t.Fatal(err)
		}
		t.Skipf("cannot determine the installed Bicep CLI version: %v", err)
	}
	version, err := tools.ExtractVersion(string(versionOutput))
	if required {
		require.NoError(t, err)
		require.Equal(t, bicepTool.Version.String(), version.String())
	}
	if err != nil || version.LT(bicepTool.Version) {
		t.Skipf("requires Bicep CLI %s or later", bicepTool.Version)
	}
	return binary
}

func TestSnapshotFromCompiledInputsWithBicep(t *testing.T) {
	binary := installedSnapshotBicep(t)
	project := t.TempDir()
	template := filepath.Join(project, "main.bicep")
	sourceParameter := filepath.Join(project, "main.bicepparam")
	baseline := filepath.Join(project, "main.snapshot.json")
	require.NoError(t, os.WriteFile(template, []byte(`
param name string
param metadata object
resource storage 'Microsoft.Storage/storageAccounts@2023-05-01' = {
  name: name
  location: 'eastus'
  sku: { name: 'Standard_LRS' }
  kind: 'StorageV2'
  tags: { note: metadata['display-name'] }
}
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "values.json"), []byte(`{"display-name":"it's safe"}`), 0o600))
	require.NoError(t, os.WriteFile(sourceParameter, []byte(`
using './main.bicep'
param name = readEnvironmentVariable('AZD_TEST_SNAPSHOT_STORE')
param metadata = loadJsonContent('./values.json')
`), 0o600))
	t.Setenv("AZD_TEST_SNAPSHOT_STORE", "mystorageexample")
	cmd := snapshotBicepCommand(t, binary, "build-params", sourceParameter, "--stdout")
	out, err := cmd.Output()
	require.NoError(t, err)
	var compiled compiledBicepParamResult
	require.NoError(t, json.Unmarshal(out, &compiled))
	var params azure.ArmParameterFile
	require.NoError(t, json.Unmarshal([]byte(compiled.ParametersJson), &params))
	require.NoError(t, os.WriteFile(baseline, []byte("original baseline"), 0o600))
	require.NoError(t, os.Unsetenv("AZD_TEST_SNAPSHOT_STORE"))
	staged, cleanup, err := stageSnapshot(azure.RawArmTemplate(compiled.TemplateJson), params.Parameters)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	cmd = snapshotBicepCommand(t, binary, "snapshot", staged)
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	snapshot, err := os.ReadFile(filepath.Join(filepath.Dir(staged), "deployment.snapshot.json"))
	require.NoError(t, err)
	var result snapshotResult
	require.NoError(t, json.Unmarshal(snapshot, &result))
	require.Len(t, result.PredictedResources, 1)
	require.Equal(t, "mystorageexample", result.PredictedResources[0].Name)
	tags, ok := result.PredictedResources[0].Tags.Value()
	require.True(t, ok)
	require.Equal(t, "it's safe", tags["note"])
	original, err := os.ReadFile(baseline)
	require.NoError(t, err)
	require.Equal(t, "original baseline", string(original))
	cleanup()
	require.NoDirExists(t, filepath.Dir(staged))
	// Cleanup is confined to the staging directory, even after a snapshot exists.
	original, err = os.ReadFile(baseline)
	require.NoError(t, err)
	require.Equal(t, "original baseline", string(original))
}

func TestSnapshotBicepLargeParametersAndNames(t *testing.T) {
	binary := installedSnapshotBicep(t)
	dir := t.TempDir()
	source := filepath.Join(dir, "main.bicep")
	require.NoError(t, os.WriteFile(source, []byte(`
param loadJsonContent string
param json string
param first object
param second object
var firstSize = length(first.data) * length(first.data[0])
var secondSize = length(second.data) * length(second.data[0])
resource storage 'Microsoft.Storage/storageAccounts@2023-05-01' = {
  name: 'stagesynthetic'
  location: 'eastus'
  sku: { name: 'Standard_LRS' }
  kind: 'StorageV2'
  tags: {
    check: '${loadJsonContent}:${json}:${firstSize}:${secondSize}'
  }
}
`), 0o600))
	cmd := snapshotBicepCommand(t, binary, "build", source, "--stdout")
	raw, err := cmd.Output()
	require.NoError(t, err)
	data := func(letter string) []string {
		parts := make([]string, 30)
		for i := range parts {
			parts[i] = strings.Repeat(letter, 20_000)
		}
		return parts
	}
	params := azure.ArmParameters{
		"loadJsonContent": {Value: "load"},
		"json":            {Value: "parse"},
		"first":           {Value: map[string]any{"data": data("a")}},
		"second":          {Value: map[string]any{"data": data("b")}},
	}
	path, cleanup, err := stageSnapshot(azure.RawArmTemplate(raw), params)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	cmd = snapshotBicepCommand(t, binary, "snapshot", path)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	raw, err = os.ReadFile(filepath.Join(filepath.Dir(path), "deployment.snapshot.json"))
	require.NoError(t, err)
	var snapshot snapshotResult
	require.NoError(t, json.Unmarshal(raw, &snapshot))
	require.Len(t, snapshot.PredictedResources, 1)
	tags, ok := snapshot.PredictedResources[0].Tags.Value()
	require.True(t, ok)
	require.Equal(t, "load:parse:600000:600000", tags["check"])
}

func TestSnapshotBicepWithUnresolvedSecureInputs(t *testing.T) {
	binary := installedSnapshotBicep(t)
	project := t.TempDir()
	source := filepath.Join(project, "main.bicep")
	require.NoError(t, os.WriteFile(source, []byte(`
@secure()
param password string
@secure()
param credentials object
@secure()
param privateDefault string = 'synthetic-default-marker'
param location string
resource storage 'Microsoft.Storage/storageAccounts@2023-05-01' = {
  name: 'stagesynthetic'
  location: location
  sku: { name: 'Standard_LRS' }
  kind: 'StorageV2'
}
output unresolvedPassword string = password
output unresolvedCredentials object = credentials
output unresolvedDefault string = privateDefault
`), 0o600))
	raw, err := snapshotBicepCommand(t, binary, "build", source, "--stdout").Output()
	require.NoError(t, err)
	path, cleanup, err := stageSnapshot(azure.RawArmTemplate(raw), azure.ArmParameters{
		"password":    {Value: "synthetic-password-marker"},
		"credentials": {Value: map[string]string{"test": "synthetic-credentials-marker"}},
		"location":    {Value: "eastus"},
	})
	require.NoError(t, err)
	t.Cleanup(cleanup)
	out, err := snapshotBicepCommand(t, binary, "snapshot", path).CombinedOutput()
	require.NoError(t, err, "%s", out)
	for _, name := range []string{"template.json", "deployment.bicepparam", "deployment.snapshot.json"} {
		content, err := os.ReadFile(filepath.Join(filepath.Dir(path), name))
		require.NoError(t, err)
		require.NotContains(t, string(content), "synthetic-password-marker")
		require.NotContains(t, string(content), "synthetic-credentials-marker")
		require.NotContains(t, string(content), "synthetic-default-marker")
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(path), "deployment.snapshot.json"))
	require.NoError(t, err)
	var snapshot struct {
		snapshotResult
		Outputs map[string]string `json:"outputs"`
	}
	require.NoError(t, json.Unmarshal(data, &snapshot))
	require.Len(t, snapshot.PredictedResources, 1)
	require.Equal(t, "stagesynthetic", snapshot.PredictedResources[0].Name)
	for _, key := range []string{"unresolvedPassword", "unresolvedCredentials", "unresolvedDefault"} {
		require.Contains(t, snapshot.Outputs[key], "externalInputs(")
	}
}

func TestSnapshotBicepPreservesContainerAppsScaffoldGraph(t *testing.T) {
	binary := installedSnapshotBicep(t)
	project := t.TempDir()
	source := filepath.Join(project, "main.bicep")
	require.NoError(t, os.WriteFile(filepath.Join(project, "app.bicep"), []byte(`
metadata name = 'Container Apps'
@secure()
param secrets object
@secure()
param token string
param location string
resource app 'Microsoft.App/containerApps@2024-03-01' = if (!empty(secrets.secureList)) {
  name: 'snapshot-app'
  location: location
  properties: {
    configuration: {
      secrets: concat(secrets.secureList, [{ name: 'token', value: token }])
    }
  }
}
`), 0o600))
	require.NoError(t, os.WriteFile(source, []byte(`
param location string
@secure()
param password string
param vaultUri string
param identity string
module app './app.bicep' = {
  name: 'app'
  params: {
    location: location
    token: '${password}-synthetic-suffix'
    secrets: {
      secureList: [
        {
          name: 'db-url'
          value: 'postgresql://user:${password}@example.test/database'
        }
        {
          name: 'redis-url'
          identity: identity
          keyVaultUrl: vaultUri
        }
      ]
    }
  }
}
resource storage 'Microsoft.Storage/storageAccounts@2023-05-01' = {
  name: 'snapshototherstore'
  location: location
  sku: { name: 'Standard_LRS' }
  kind: 'StorageV2'
}
`), 0o600))
	raw, err := snapshotBicepCommand(t, binary, "build", source, "--stdout").Output()
	require.NoError(t, err)
	require.Contains(t, string(raw), "postgresql://")
	params := azure.ArmParameters{
		"location": {Value: "eastus"},
		"password": {Value: "synthetic-password-marker"},
		"vaultUri": {Value: "https://example.vault.azure.net/secrets/synthetic-reference"},
		"identity": {Value: "synthetic-identity"},
	}
	path, cleanup, err := stageSnapshot(azure.RawArmTemplate(raw), params)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	out, err := snapshotBicepCommand(t, binary, "snapshot", path).CombinedOutput()
	require.NoError(t, err, "%s", out)

	for _, name := range []string{"template.json", "deployment.bicepparam", "deployment.snapshot.json"} {
		data, err := os.ReadFile(filepath.Join(filepath.Dir(path), name))
		require.NoError(t, err)
		require.NotContains(t, string(data), "synthetic-password-marker")
		require.NotContains(t, string(data), "postgresql://")
		require.NotContains(t, string(data), "synthetic-suffix")
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(path), "deployment.snapshot.json"))
	require.NoError(t, err)
	var snapshot snapshotResult
	require.NoError(t, json.Unmarshal(data, &snapshot))
	var names []string
	for _, resource := range snapshot.PredictedResources {
		names = append(names, resource.Name)
	}
	// Filling secureList with an empty array removes snapshot-app entirely.
	require.ElementsMatch(t, []string{"snapshot-app", "snapshototherstore"}, names)
	require.Equal(t, "synthetic-password-marker", params["password"].Value)

	// Check the azd entry point also runs a local check and supplies a snapshot
	// to the context used to dispatch extension validation.
	t.Setenv("AZD_BICEP_TOOL_PATH", binary)
	dm := infra.NewDeploymentManager(nil, nil, nil)
	target := infra.NewResourceGroupDeployment(
		dm.ResourceGroupScope("11111111-1111-1111-1111-111111111111", "snapshot-test"), "snapshot-test")
	validator := newProvisionValidator(bicepTool.NewCli(nil, azdexec.NewCommandRunner(nil)), target, "eastus")
	ranCheck := false
	validator.AddCheck(ProvisionValidationCheck{
		RuleID: "scaffold",
		Fn: func(_ context.Context, got *validationContext) ([]ProvisionValidationCheckResult, error) {
			ranCheck = true
			require.Len(t, got.SnapshotResources, 2)
			return nil, nil
		},
	})
	valCtx, results, err := validator.validate(t.Context(), nil, azure.RawArmTemplate(raw), params)
	require.NoError(t, err)
	require.True(t, ranCheck)
	require.NotNil(t, results)
	require.NotEmpty(t, valCtx.ResourcesSnapshot)
}

// Exercise the actual main -> resources -> Container Apps deployment graph.
// Use the local module cache for ordinary tests; the dedicated CI job restores missing modules.
func TestSnapshotScaffoldNestedAVMWithBicep(t *testing.T) {
	binary := installedSnapshotBicep(t)
	project := t.TempDir()
	tmpl, err := scaffold.Load()
	require.NoError(t, err)
	spec := scaffold.InfraSpec{
		KeyVault:      &scaffold.KeyVault{},
		DbPostgres:    &scaffold.DatabasePostgres{DatabaseName: "appdb"},
		DbMySql:       &scaffold.DatabaseMysql{DatabaseName: "mysqldb"},
		DbCosmosMongo: &scaffold.DatabaseCosmosMongo{DatabaseName: "mongodb"},
		DbRedis:       &scaffold.DatabaseRedis{},
		Services: []scaffold.ServiceSpec{{
			Name: "api", Port: 8080, Host: "containerapp",
			DbPostgres:    &scaffold.DatabaseReference{DatabaseName: "appdb"},
			DbMySql:       &scaffold.DatabaseReference{DatabaseName: "mysqldb"},
			DbCosmosMongo: &scaffold.DatabaseReference{DatabaseName: "mongodb"},
			DbRedis:       &scaffold.DatabaseReference{},
		}},
	}
	require.NoError(t, scaffold.ExecInfra(tmpl, spec, project))
	source := filepath.Join(project, "main.bicep")
	if os.Getenv("AZD_TEST_REQUIRE_BICEP") == "1" {
		out, err := snapshotBicepCommand(t, binary, "restore", source).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	cmd := snapshotBicepCommand(t, binary, "build", source, "--no-restore", "--stdout")
	var diagnostics strings.Builder
	cmd.Stderr = &diagnostics
	raw, err := cmd.Output()
	if err != nil && strings.Contains(diagnostics.String(), "BCP190") && os.Getenv("AZD_TEST_REQUIRE_BICEP") != "1" {
		t.Skip("the Bicep module cache is missing scaffold dependencies")
	}
	require.NoError(t, err, "%s", diagnostics.String())
	params := azure.ArmParameters{
		"environmentName":          {Value: "snapshot"},
		"location":                 {Value: "eastus"},
		"principalId":              {Value: "11111111-1111-1111-1111-111111111111"},
		"principalType":            {Value: "ServicePrincipal"},
		"apiExists":                {Value: false},
		"postgresDatabasePassword": {Value: "synthetic-postgres-secret"},
		"mysqlDatabasePassword":    {Value: "synthetic-mysql-secret"},
	}
	path, cleanup, err := stageSnapshot(azure.RawArmTemplate(raw), params)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	out, err := snapshotBicepCommand(t, binary, "snapshot", path).CombinedOutput()
	require.NoError(t, err, "%s", out)
	staged, err := os.ReadFile(filepath.Join(filepath.Dir(path), "deployment.snapshot.json"))
	require.NoError(t, err)
	var result snapshotResult
	require.NoError(t, json.Unmarshal(staged, &result))
	var types []string
	for _, resource := range result.PredictedResources {
		types = append(types, resource.Type)
	}
	require.Contains(t, types, "Microsoft.App/containerApps")
	require.Contains(t, types, "Microsoft.Authorization/roleAssignments")
	require.Contains(t, types, "Microsoft.KeyVault/vaults/secrets")
	for _, name := range []string{"template.json", "deployment.bicepparam", "deployment.snapshot.json"} {
		data, err := os.ReadFile(filepath.Join(filepath.Dir(path), name))
		require.NoError(t, err)
		require.NotContains(t, string(data), "synthetic-postgres-secret")
		require.NotContains(t, string(data), "synthetic-mysql-secret")
	}
}

func TestSnapshotWithBicepEnvironmentOverride(t *testing.T) {
	binary := installedSnapshotBicep(t)
	dir := t.TempDir()
	paramFile := filepath.Join(dir, "main.bicepparam")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.bicep"), []byte(`
param name string
resource storage 'Microsoft.Storage/storageAccounts@2023-05-01' = {
  name: name
  location: 'eastus'
  sku: { name: 'Standard_LRS' }
  kind: 'StorageV2'
}
`), 0o600))
	require.NoError(t, os.WriteFile(paramFile, []byte(`
using './main.bicep'
param name = readEnvironmentVariable('AZD_TEST_SNAPSHOT_CALLER', 'fallbackstore')
`), 0o600))
	t.Setenv("AZD_BICEP_TOOL_PATH", binary)
	t.Setenv("AZD_TEST_SNAPSHOT_CALLER", "shellstore")
	cli := bicepTool.NewCli(nil, azdexec.NewCommandRunner(nil))
	data, err := cli.Snapshot(t.Context(), paramFile,
		bicepTool.NewSnapshotOptions().WithEnv([]string{"AZD_TEST_SNAPSHOT_CALLER=callerstore"}))
	require.NoError(t, err)
	var snapshot snapshotResult
	require.NoError(t, json.Unmarshal(data, &snapshot))
	require.Len(t, snapshot.PredictedResources, 1)
	require.Equal(t, "callerstore", snapshot.PredictedResources[0].Name)
	require.Equal(t, "shellstore", os.Getenv("AZD_TEST_SNAPSHOT_CALLER"))
}
