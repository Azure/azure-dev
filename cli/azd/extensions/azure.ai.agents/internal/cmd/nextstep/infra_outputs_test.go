// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package nextstep

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseBicepOutputs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "empty input → nil",
			in:   "",
			want: nil,
		},
		{
			name: "single output, common shape",
			in: `param location string = resourceGroup().location

output FOUNDRY_PROJECT_ENDPOINT string = aiProject.outputs.endpoint
`,
			want: []string{"FOUNDRY_PROJECT_ENDPOINT"},
		},
		{
			name: "multiple outputs in sorted order regardless of source order",
			in: `output ZED string = ''
output ALPHA string = ''
output MIDDLE string = ''
`,
			want: []string{"ALPHA", "MIDDLE", "ZED"},
		},
		{
			name: "duplicate output names deduplicated",
			in: `output FOO string = ''
output FOO string = ''
`,
			want: []string{"FOO"},
		},
		{
			name: "typed array output",
			in:   `output FOO string[] = []`,
			want: []string{"FOO"},
		},
		{
			name: "optional/nullable type output",
			in:   `output FOO string? = null`,
			want: []string{"FOO"},
		},
		{
			name: "dotted/qualified type output",
			in:   `output FOO Microsoft.Storage = bar`,
			want: []string{"FOO"},
		},
		{
			name: "literal-union type output",
			in:   `output FOO 'gpt-4o' | 'gpt-4.1' = 'gpt-4o'`,
			want: []string{"FOO"},
		},
		{
			name: "inferred-type output (no type token between name and =) rejected",
			in:   `output FOO = 'no-type'`,
			want: nil,
		},
		{
			name: "ternary right-hand side accepted",
			in:   `output AZURE_AI_PROJECT_ID string = useExistingAiProject ? existingAiProject.outputs.projectId : aiProject.outputs.projectId`,
			want: []string{"AZURE_AI_PROJECT_ID"},
		},
		{
			name: "indented output (inside a conditional block) accepted",
			in: `if (condition) {
  output INDENTED_OUTPUT string = 'value'
}
`,
			want: []string{"INDENTED_OUTPUT"},
		},
		{
			name: "underscore-prefixed name accepted",
			in:   `output _PRIVATE_THING string = ''`,
			want: []string{"_PRIVATE_THING"},
		},
		{
			name: "non-AZURE prefix output is captured (spec compliance)",
			in: `output APPLICATIONINSIGHTS_CONNECTION_STRING string = ''
output BING_GROUNDING_CONNECTION_ID string = ''
output TOOLBOX_WEB_SEARCH_TOOLS_MCP_ENDPOINT string = ''
`,
			want: []string{
				"APPLICATIONINSIGHTS_CONNECTION_STRING",
				"BING_GROUNDING_CONNECTION_ID",
				"TOOLBOX_WEB_SEARCH_TOOLS_MCP_ENDPOINT",
			},
		},
		{
			name: "single-line comment masks output declaration",
			in: `// output COMMENTED_OUT string = 'foo'
output REAL_ONE string = ''
`,
			want: []string{"REAL_ONE"},
		},
		{
			name: "trailing single-line comment after output declaration captured",
			in:   `output FOO string = '' // this is a comment`,
			want: []string{"FOO"},
		},
		{
			name: "block comment spanning multiple lines suppresses outputs inside",
			in: `/* output HIDDEN_A string = ''
output HIDDEN_B string = ''
*/
output VISIBLE string = ''
`,
			want: []string{"VISIBLE"},
		},
		{
			name: "block comment opening and closing on same line does not suppress later output on same line",
			in:   `/* hidden */ output SURFACE string = ''`,
			want: []string{"SURFACE"},
		},
		{
			name: "@description decorator on previous line does not interfere",
			in: `@description('Project endpoint URL')
output FOUNDRY_PROJECT_ENDPOINT string = 'value'
`,
			want: []string{"FOUNDRY_PROJECT_ENDPOINT"},
		},
		{
			name: "param / var / resource keywords are ignored",
			in: `param p string = ''
var v = 'x'
resource r 'Microsoft.Foo/bar@2024-01-01' = {}
output ACTUAL_OUTPUT string = ''
`,
			want: []string{"ACTUAL_OUTPUT"},
		},
		{
			name: "output keyword must be followed by name and type — bare 'output' line ignored",
			in: `output
output ONLY_REAL_ONE string = ''
`,
			want: []string{"ONLY_REAL_ONE"},
		},
		{
			name: "no outputs → nil",
			in: `param x string = ''
var y = x
`,
			want: nil,
		},
		{
			name: "names starting with a digit are not valid Bicep identifiers and are not captured",
			in:   `output 9INVALID string = ''`,
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := parseBicepOutputs(strings.NewReader(tc.in))
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDiscoverBicepOutputs_MissingFileOrEmptyPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		projectPath string
	}{
		{name: "empty projectPath returns nil", projectPath: ""},
		{name: "non-existent projectPath returns nil", projectPath: filepath.Join(t.TempDir(), "does-not-exist")},
		{
			name:        "projectPath without infra/main.bicep returns nil",
			projectPath: t.TempDir(),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Nil(t, discoverBicepOutputs(tc.projectPath))
		})
	}
}

func TestDiscoverBicepOutputs_RealFile(t *testing.T) {
	t.Parallel()

	projectRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, "infra"), 0o750))
	contents := `// Auto-generated header

param location string = resourceGroup().location

output FOUNDRY_PROJECT_ENDPOINT string = aiProject.outputs.endpoint
output TOOLBOX_WEB_SEARCH_TOOLS_MCP_ENDPOINT string = toolbox.outputs.mcpEndpoint

/* output COMMENTED_OUT string = '' */
output APPLICATIONINSIGHTS_CONNECTION_STRING string = appInsights.outputs.connectionString
`
	require.NoError(t, os.WriteFile(
		filepath.Join(projectRoot, "infra", "main.bicep"),
		[]byte(contents),
		0o600,
	))

	got := discoverBicepOutputs(projectRoot)
	want := []string{
		"APPLICATIONINSIGHTS_CONNECTION_STRING",
		"FOUNDRY_PROJECT_ENDPOINT",
		"TOOLBOX_WEB_SEARCH_TOOLS_MCP_ENDPOINT",
	}
	assert.Equal(t, want, got)
}

func TestStripBicepComments(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		line        string
		inBlock     bool
		wantOut     string
		wantInBlock bool
	}{
		{
			name:    "plain line passes through unchanged",
			line:    "output FOO string = ''",
			wantOut: "output FOO string = ''",
		},
		{
			name:    "line comment trims trailing text",
			line:    "output FOO string = '' // explanation",
			wantOut: "output FOO string = '' ",
		},
		{
			name:    "single-line block comment removed inline",
			line:    "output /* note */ FOO string = ''",
			wantOut: "output  FOO string = ''",
		},
		{
			name:        "block comment opened but not closed flags inBlock",
			line:        "output /* eaten",
			wantOut:     "output ",
			wantInBlock: true,
		},
		{
			name:        "continuation of block comment with no closer keeps state",
			line:        "still inside the comment",
			inBlock:     true,
			wantOut:     "",
			wantInBlock: true,
		},
		{
			name:        "continuation of block comment with closer clears state",
			line:        "still inside */ output VISIBLE string = ''",
			inBlock:     true,
			wantOut:     " output VISIBLE string = ''",
			wantInBlock: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, gotInBlock := stripBicepComments(tc.line, tc.inBlock)
			assert.Equal(t, tc.wantOut, got)
			assert.Equal(t, tc.wantInBlock, gotInBlock)
		})
	}
}

func TestParseTerraformOutputs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "empty input returns nil",
			in:   "",
			want: nil,
		},
		{
			name: "utf8 BOM before first output is handled",
			in:   "\uFEFFoutput \"FOUNDRY_PROJECT_ENDPOINT\" {\n  value = \"https://example.services.ai.azure.com\"\n}\n",
			want: []string{"FOUNDRY_PROJECT_ENDPOINT"},
		},
		{
			name: "standard deployment contract outputs with URL slashes inside strings",
			in: `output "FOUNDRY_PROJECT_ENDPOINT" {
  value = "https://${azapi_resource.foundry_account.name}.services.ai.azure.com/api/projects/${azapi_resource.project.name}"
}

output "AZURE_AI_PROJECT_ID" {
  value = azapi_resource.project.id
}

output "AZURE_CONTAINER_REGISTRY_ENDPOINT" {
  value = azurerm_container_registry.this.login_server
}
`,
			want: []string{
				"AZURE_AI_PROJECT_ID",
				"AZURE_CONTAINER_REGISTRY_ENDPOINT",
				"FOUNDRY_PROJECT_ENDPOINT",
			},
		},
		{
			name: "hash, double-slash, and block comments are stripped",
			in: `# output "HASH_COMMENTED" { value = "x" }
// output "SLASH_COMMENTED" { value = "y" }
/*
output "BLOCK_COMMENTED_A" {
  value = "a"
}
output "BLOCK_COMMENTED_B" { value = "b" }
*/
/* inline */ output /* mid */ "VISIBLE_ONE" /* brace */ {
  value = "ok" // trailing comment
}
output "VISIBLE_TWO"
# comment between label and opening brace
{
  value = "ok2"
}
`,
			want: []string{"VISIBLE_ONE", "VISIBLE_TWO"},
		},
		{
			name: "strings containing comment markers do not open fake comments",
			in: `locals {
  fake_block = "/* not a block comment"
  fake_line  = "// not a line comment"
  fake_hash  = "# not a hash comment"
  escaped    = "quote \" /* still string"
}

output "AFTER_STRINGS" {
  value = local.fake_block
}
`,
			want: []string{"AFTER_STRINGS"},
		},
		{
			name: "standard and indented heredocs skip fake outputs",
			in: "locals {\n" +
				"  doc1 = <<EOF\n" +
				"output \"FAKE_HEREDOC_STD\" {\n" +
				"  value = \"fake\"\n" +
				"}\n" +
				"EOF\n" +
				"  doc2 = <<-EOT\r\n" +
				"    output \"FAKE_HEREDOC_INDENTED\" {\r\n" +
				"      value = \"fake\"\r\n" +
				"    }\r\n" +
				"  EOT\r\n" +
				"}\n\n" +
				"output \"REAL_AFTER_HEREDOC\" {\n" +
				"  value = local.doc1\n" +
				"}\n",
			want: []string{"REAL_AFTER_HEREDOC"},
		},
		{
			name: "output attributes and multi-label blocks are ignored",
			in: `resource "azapi_resource" "example" {
  output = "attribute"
}
output "two" "labels" {
  value = "ignored"
}
output "TOP_LEVEL_ONLY" {
  value = {
    output = "still-ignored"
  }
}
`,
			want: []string{"TOP_LEVEL_ONLY"},
		},
		{
			name: "invalid or dynamic output labels are ignored",
			in: `output "" { value = "empty" }
output "9INVALID" { value = "digit" }
output "${var.dynamic}" { value = "interp" }
output "VALID_NAME" { value = "ok" }
`,
			want: []string{"VALID_NAME"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := parseTerraformOutputs(strings.NewReader(tc.in))
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDiscoverInfraOutputs(t *testing.T) {
	t.Parallel()

	t.Run("default infra scans *.tf and ignores .tf.json and child subdirectories", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(root, "azure.yaml"),
			[]byte("name: demo\ninfra:\n  provider: terraform\n"),
			0o600,
		))
		require.NoError(t, os.MkdirAll(filepath.Join(root, "infra", "modules", "sub"), 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(root, "infra", "outputs.tf"),
			[]byte("output \"FOUNDRY_PROJECT_ENDPOINT\" {\n  value = \"x\"\n}\n"),
			0o600,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(root, "infra", "main.tf"),
			[]byte("output \"AZURE_AI_PROJECT_ID\" {\n  value = \"y\"\n}\n"),
			0o600,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(root, "infra", "ignored.tf.json"),
			[]byte(`{"output":{"JSON_IGNORED":{"value":"z"}}}`),
			0o600,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(root, "infra", "modules", "sub", "outputs.tf"),
			[]byte("output \"CHILD_MODULE_IGNORED\" {\n  value = \"w\"\n}\n"),
			0o600,
		))

		assert.Equal(t, []string{
			"AZURE_AI_PROJECT_ID",
			"FOUNDRY_PROJECT_ENDPOINT",
		}, discoverInfraOutputs(root))
	})

	t.Run("custom root infra.path and module in azure.yml", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(root, "azure.yml"),
			[]byte("name: demo\ninfra:\n  path: deploy/tf\n  module: custom\n"),
			0o600,
		))
		require.NoError(t, os.MkdirAll(filepath.Join(root, "deploy", "tf"), 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(root, "deploy", "tf", "outputs.tf"),
			[]byte("output \"AKS_CLUSTER_ID\" {\n  value = \"id\"\n}\n"),
			0o600,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(root, "deploy", "tf", "custom.bicep"),
			[]byte("output CUSTOM_BICEP_OUT string = ''\n"),
			0o600,
		))

		assert.Equal(t, []string{
			"AKS_CLUSTER_ID",
			"CUSTOM_BICEP_OUT",
		}, discoverInfraOutputs(root))
	})

	t.Run("infra.layers aggregates terraform and bicep layer outputs", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(root, "azure.yaml"),
			[]byte(`name: demo
infra:
  layers:
    - name: aks
      path: infra/aks
      provider: terraform
    - name: shared
      path: infra/shared
      module: network
      provider: bicep
    - name: foundry
      provider: microsoft.foundry
`),
			0o600,
		))
		require.NoError(t, os.MkdirAll(filepath.Join(root, "infra", "aks"), 0o750))
		require.NoError(t, os.MkdirAll(filepath.Join(root, "infra", "shared"), 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(root, "infra", "aks", "outputs.tf"),
			[]byte("output \"AKS_CLUSTER_ID\" {\n  value = \"id\"\n}\n"),
			0o600,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(root, "infra", "shared", "network.bicep"),
			[]byte("output VNET_ID string = ''\n"),
			0o600,
		))

		assert.Equal(t, []string{"AKS_CLUSTER_ID", "VNET_ID"}, discoverInfraOutputs(root))
	})

	t.Run("path-containment rejects escaping infra.path, layers, and modules", func(t *testing.T) {
		t.Parallel()

		parent := t.TempDir()
		outside := filepath.Join(parent, "outside")
		root := filepath.Join(parent, "project")
		require.NoError(t, os.MkdirAll(outside, 0o750))
		require.NoError(t, os.MkdirAll(root, 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(outside, "outputs.tf"),
			[]byte("output \"ESCAPED_TF\" {\n  value = \"secret\"\n}\n"),
			0o600,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(outside, "main.bicep"),
			[]byte("output ESCAPED_BICEP string = ''\n"),
			0o600,
		))

		for _, badYAML := range []string{
			"name: demo\ninfra:\n  path: ../outside\n",
			"name: demo\ninfra:\n  module: ../outside\n",
			"name: demo\ninfra:\n  layers:\n    - name: bad\n      path: ../outside\n",
			"name: [malformed\n",
		} {
			require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(badYAML), 0o600))
			assert.Nil(t, discoverInfraOutputs(root), "config:\n%s", badYAML)
		}
	})
}
