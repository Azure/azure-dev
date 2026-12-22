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
		{name: "empty input", in: ""},
		{
			name: "utf8 BOM and comment-like tokens inside string literals",
			in: "\uFEFFlocals {\n" +
				"  glob    = fileset(path.module, \"policies/*.json\")\n" +
				"  escaped = \"quote \\\"/*\\\" # // still string\"\n" +
				"}\n" +
				"output \"FOUNDRY_PROJECT_ENDPOINT\" {\n" +
				"  value = \"https://${azapi_resource.foundry_account.name}.services.ai.azure.com/#frag\"\n" +
				"}\n" +
				"output \"AZURE_AI_PROJECT_ID\" { value = azapi_resource.project.id }\n",
			want: []string{"AZURE_AI_PROJECT_ID", "FOUNDRY_PROJECT_ENDPOINT"},
		},
		{
			name: "hash, double-slash, and block comments stripped",
			in: `# output "HASH_COMMENTED" { value = "x" }
// output "SLASH_COMMENTED" { value = "y" }
/*
output "BLOCK_COMMENTED" { value = "z" }
*/
/* inline */ output /* mid */ "VISIBLE_ONE" { value = "ok" }
output "VISIBLE_TWO" // brace on next line
{
  value = "ok"
}
`,
			want: []string{"VISIBLE_ONE", "VISIBLE_TWO"},
		},
		{
			name: "heredoc delimiters with whitespace still end the string",
			in: "locals {\n" +
				"  doc1 = <<EOF\n" +
				"output \"FAKE_STD\" { value = 1 }\n" +
				"EOF \t\n" +
				"  doc2 = <<-EOT\r\n" +
				"    output \"FAKE_INDENTED\" { value = 2 }\r\n" +
				"  EOT \t\r\n" +
				"}\n" +
				"output \"REAL_OUT\" { value = local.doc1 }\n",
			want: []string{"REAL_OUT"},
		},
		{
			name: "attributes, multi-label blocks, and invalid names ignored",
			in: `output = "attr"
output "two" "labels" { value = "x" }
output "" { value = "empty" }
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
			assert.Equal(t, tc.want, parseTerraformOutputs(strings.NewReader(tc.in)))
		})
	}
}

func TestDiscoverInfraOutputs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		manifestName string
		manifest     string
		files        map[string]string
		outsideFiles map[string]string
		want         []string
	}{
		{
			name:         "terraform scans the root directory even when the module names a nested parameter file",
			manifestName: "azure.yaml",
			manifest:     "name: demo\ninfra:\n  provider: terraform\n  module: params/dev\n",
			files: map[string]string{
				"infra/outputs.tf":             "output \"FOUNDRY_PROJECT_ENDPOINT\" { value = \"x\" }\n",
				"infra/main.tf":                "output \"AZURE_AI_PROJECT_ID\" { value = \"y\" }\n",
				"infra/main.bicep":             "output STALE_BICEP string = ''\n",
				"infra/ignored.tf.json":        `{"output":{"JSON_IGNORED":{"value":"z"}}}`,
				"infra/modules/sub/outputs.tf": "output \"CHILD_IGNORED\" { value = \"w\" }\n",
				"infra/params/dev.tfvars.json": "{}",
			},
			want: []string{"AZURE_AI_PROJECT_ID", "FOUNDRY_PROJECT_ENDPOINT"},
		},
		{
			name:         "bicep resolves a dot-prefixed module and ignores .tf in the same directory",
			manifestName: "azure.yaml",
			manifest:     "name: demo\ninfra:\n  provider: bicep\n  module: ./main\n",
			files: map[string]string{
				"infra/main.bicep": "output BICEP_ONLY string = ''\n",
				"infra/outputs.tf": "output \"STALE_TF\" { value = \"x\" }\n",
			},
			want: []string{"BICEP_ONLY"},
		},
		{
			name:         "root without a provider infers terraform from its configured directory",
			manifestName: "azure.yml",
			manifest:     "name: demo\ninfra:\n  path: deploy/tf\n  module: custom\n",
			files: map[string]string{
				"deploy/tf/outputs.tf": "output \"AKS_CLUSTER_ID\" { value = \"id\" }\n",
			},
			want: []string{"AKS_CLUSTER_ID"},
		},
		{
			name:         "mixed root files without a provider do not count as outputs",
			manifestName: "azure.yaml",
			manifest:     "name: demo\n",
			files: map[string]string{
				"infra/main.bicep": "output BICEP_OUT string = ''\n",
				"infra/outputs.tf": "output \"TF_OUT\" { value = \"x\" }\n",
			},
		},
		{
			name:         "layers inherit the declared root provider unless overridden",
			manifestName: "azure.yaml",
			manifest: `name: demo
infra:
  provider: terraform
  layers:
    - name: aks
      path: infra/aks
    - name: shared
      path: infra/shared
      module: network
      provider: bicep
    - name: foundry
      provider: microsoft.foundry
`,
			files: map[string]string{
				"infra/aks/outputs.tf":       "output \"AKS_CLUSTER_ID\" { value = \"id\" }\n",
				"infra/aks/main.bicep":       "output STALE_BICEP string = ''\n",
				"infra/shared/network.bicep": "output VNET_ID string = ''\n",
				"infra/shared/outputs.tf":    "output \"STALE_TF\" { value = \"x\" }\n",
				"infra/main.bicep":           "output FOUNDRY_PROJECT_ENDPOINT string = ''\n",
			},
			want: []string{"AKS_CLUSTER_ID", "FOUNDRY_PROJECT_ENDPOINT", "VNET_ID"},
		},
		{
			name:         "layer defaults to bicep without a declared provider",
			manifestName: "azure.yaml",
			manifest:     "name: demo\ninfra:\n  layers:\n    - name: shared\n      path: infra/shared\n",
			files: map[string]string{
				"infra/outputs.tf":        "output \"ROOT_TF\" { value = \"x\" }\n",
				"infra/shared/main.bicep": "output BICEP_OUT string = ''\n",
				"infra/shared/outputs.tf": "output \"STALE_TF\" { value = \"x\" }\n",
			},
			want: []string{"BICEP_OUT"},
		},
		{
			name:         "escaping root path, module, layer path, and malformed yaml return nil",
			manifestName: "azure.yaml",
			manifest:     "name: demo\ninfra:\n  path: ../outside\n",
			outsideFiles: map[string]string{
				"outputs.tf": "output \"ESCAPED_TF\" { value = \"secret\" }\n",
				"main.bicep": "output ESCAPED_BICEP string = ''\n",
			},
		},
		{
			name:         "escaping layer path returns nil",
			manifestName: "azure.yaml",
			manifest:     "name: demo\ninfra:\n  layers:\n    - name: bad\n      path: ../outside\n",
			outsideFiles: map[string]string{"outputs.tf": "output \"ESCAPED_TF\" { value = \"x\" }\n"},
		},
		{
			name:         "escaping module returns nil",
			manifestName: "azure.yaml",
			manifest:     "name: demo\ninfra:\n  provider: bicep\n  module: ../../outside/main\n",
			outsideFiles: map[string]string{"main.bicep": "output ESCAPED_BICEP string = ''\n"},
		},
		{
			name:         "malformed yaml degrades to nil",
			manifestName: "azure.yaml",
			manifest:     "name: [malformed\n",
			files:        map[string]string{"infra/outputs.tf": "output \"IGNORED\" { value = \"x\" }\n"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			root := filepath.Join(parent, "project")
			outside := filepath.Join(parent, "outside")
			require.NoError(t, os.MkdirAll(root, 0o750))
			for rel, content := range tc.outsideFiles {
				full := filepath.Join(outside, filepath.FromSlash(rel))
				require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
				require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, tc.manifestName), []byte(tc.manifest), 0o600))
			for rel, content := range tc.files {
				full := filepath.Join(root, filepath.FromSlash(rel))
				require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
				require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
			}
			assert.Equal(t, tc.want, discoverInfraOutputs(root))
		})
	}
}
