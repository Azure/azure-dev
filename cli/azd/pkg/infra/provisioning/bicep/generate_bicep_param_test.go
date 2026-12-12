// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/azure"
	"github.com/stretchr/testify/require"
)

func TestGenerateBicepParam_EmptyParams(t *testing.T) {
	result := generateBicepParam("main.bicep", azure.ArmParameters{})

	expected := "using 'main.bicep'\n"
	require.Equal(t, expected, result)
}

func TestGenerateBicepParam_StringParam(t *testing.T) {
	params := azure.ArmParameters{
		"location": {Value: "eastus2"},
	}

	result := generateBicepParam("main.bicep", params)

	expected := "using 'main.bicep'\n\nparam location = 'eastus2'\n"
	require.Equal(t, expected, result)
}

func TestGenerateBicepParam_MultipleParamsSorted(t *testing.T) {
	params := azure.ArmParameters{
		"location":        {Value: "eastus2"},
		"environmentName": {Value: "dev"},
		"sku":             {Value: "Standard"},
	}

	result := generateBicepParam("infra/main.bicep", params)

	expected := "using 'infra/main.bicep'\n\n" +
		"param environmentName = 'dev'\n\n" +
		"param location = 'eastus2'\n\n" +
		"param sku = 'Standard'\n"
	require.Equal(t, expected, result)
}

func TestGenerateBicepParam_BoolParam(t *testing.T) {
	params := azure.ArmParameters{
		"enableLogging": {Value: true},
		"debugMode":     {Value: false},
	}

	result := generateBicepParam("main.bicep", params)

	expected := "using 'main.bicep'\n\n" +
		"param debugMode = false\n\n" +
		"param enableLogging = true\n"
	require.Equal(t, expected, result)
}

func TestGenerateBicepParam_NumericParam(t *testing.T) {
	params := azure.ArmParameters{
		"count": {Value: float64(3)},
	}

	result := generateBicepParam("main.bicep", params)

	expected := "using 'main.bicep'\n\nparam count = 3\n"
	require.Equal(t, expected, result)
}

func TestGenerateBicepParam_NullParam(t *testing.T) {
	params := azure.ArmParameters{
		"optionalValue": {Value: nil},
	}

	result := generateBicepParam("main.bicep", params)

	expected := "using 'main.bicep'\n\nparam optionalValue = null\n"
	require.Equal(t, expected, result)
}

func TestGenerateBicepParam_ArrayParam(t *testing.T) {
	params := azure.ArmParameters{
		"zones": {Value: []any{"1", "2", "3"}},
	}

	result := generateBicepParam("main.bicep", params)

	expected := "using 'main.bicep'\n\nparam zones = [\n  '1'\n  '2'\n  '3'\n]\n"
	require.Equal(t, expected, result)
}

func TestGenerateBicepParam_ObjectParam(t *testing.T) {
	params := azure.ArmParameters{
		"tags": {Value: map[string]any{
			"env":     "prod",
			"project": "myapp",
		}},
	}

	result := generateBicepParam("main.bicep", params)

	expected := "using 'main.bicep'\n\nparam tags = {\n  env: 'prod'\n  project: 'myapp'\n}\n"
	require.Equal(t, expected, result)
}

func TestGenerateBicepParam_SkipsKeyVaultReferences(t *testing.T) {
	params := azure.ArmParameters{
		"location": {Value: "eastus2"},
		"secret": {
			KeyVaultReference: &azure.KeyVaultParameterReference{
				KeyVault: azure.KeyVaultReference{
					ID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/myvault",
				},
				SecretName: "mySecret",
			},
		},
	}

	result := generateBicepParam("main.bicep", params)

	expected := "using 'main.bicep'\n\nparam location = 'eastus2'\n"
	require.Equal(t, expected, result)
}

func TestGenerateBicepParam_StringWithSingleQuotes(t *testing.T) {
	params := azure.ArmParameters{
		"message": {Value: "it's a test"},
	}

	result := generateBicepParam("main.bicep", params)

	expected := "using 'main.bicep'\n\nparam message = 'it\\'s a test'\n"
	require.Equal(t, expected, result)
}

func TestGenerateBicepParam_EmptyObject(t *testing.T) {
	params := azure.ArmParameters{
		"config": {Value: map[string]any{}},
	}

	result := generateBicepParam("main.bicep", params)

	expected := "using 'main.bicep'\n\nparam config = {}\n"
	require.Equal(t, expected, result)
}

func TestGenerateBicepParam_NilParams(t *testing.T) {
	result := generateBicepParam("main.bicep", nil)

	expected := "using 'main.bicep'\n"
	require.Equal(t, expected, result)
}

func TestGenerateBicepParam_QuotesReservedObjectKeys(t *testing.T) {
	params := azure.ArmParameters{
		"settings": {Value: map[string]any{
			"true":  "truth",
			"false": "falsehood",
			"null":  "empty",
		}},
	}
	result := generateBicepParam("main.bicep", params)
	require.Contains(t, result, "'false': 'falsehood'")
	require.Contains(t, result, "'null': 'empty'")
	require.Contains(t, result, "'true': 'truth'")
}

func TestGenerateBicepParam_EscapesStringsAndObjectKeys(t *testing.T) {
	params := azure.ArmParameters{
		"metadata": {Value: map[string]any{
			"cost-center": "it's ${environment} \\ shared\nline",
			"simple_key":  "plain",
		}},
	}

	result := generateBicepParam("main.bicep", params)
	require.Contains(t, result, "'cost-center': 'it\\'s \\${environment} \\\\ shared\\nline'")
	require.Contains(t, result, "simple_key: 'plain'")
}

func TestBicepParamUsingPath_IgnoresCommentedDeclarations(t *testing.T) {
	dir := t.TempDir()
	paramFile := filepath.Join(dir, "main.bicepparam")
	content := "/*\nusing './old-block.bicep'\n*/\n" +
		"// using './old-line.bicep'\nusing './main.bicep'\n" +
		"param name = 'https://example.test/*not-comment*/'\n"
	require.NoError(t, os.WriteFile(paramFile, []byte(content), 0o600))

	got, err := bicepParamUsingPath(paramFile)
	require.NoError(t, err)
	require.Equal(t, "./main.bicep", got)
}

func TestGenerateBicepParam_NonIntegerNumbersUseJSONFunction(t *testing.T) {
	params := azure.ArmParameters{
		"ratio": {Value: float64(0.5)},
	}
	result := generateBicepParam("main.bicep", params)
	require.Contains(t, result, "param ratio = json('0.5')")
}

func TestGenerateBicepParam_EscapesUsingPath(t *testing.T) {
	result := generateBicepParam("team's\\main.bicep", nil)
	require.Equal(t, "using 'team\\'s\\\\main.bicep'\n", result)
}
