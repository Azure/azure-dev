// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/azure"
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
	template := azure.RawArmTemplate(`{"resources":[]}`)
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
	require.Contains(t, string(source), "var azdSnapshotValues_ =")
	require.Contains(t, string(source), "param number = azdSnapshotValues_.number")
	require.Contains(t, string(source), "param secret = az.getSecret('sub', 'rg', 'vault', 'secret-name')")
	values, err := os.ReadFile(filepath.Join(dir, "parameters.json"))
	require.NoError(t, err)
	require.Contains(t, string(values), `"number":9007199254740993`)
	require.NotContains(t, string(values), "secret-name")
	require.Contains(t, string(values), `"object-key":["quote'\n",null,true]`)
	original, err := os.ReadFile(filepath.Join(dir, "template.json"))
	require.NoError(t, err)
	require.Equal(t, []byte(template), original)
}

func TestSnapshotFromCompiledInputsWithBicep(t *testing.T) {
	binary, err := exec.LookPath("bicep")
	if err != nil || testing.Short() {
		t.Skip("requires the Bicep CLI and non-short mode")
	}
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
	cmd := exec.CommandContext(t.Context(), binary, "build-params", sourceParameter, "--stdout")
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
	cmd = exec.CommandContext(t.Context(), binary, "snapshot", staged)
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
}
