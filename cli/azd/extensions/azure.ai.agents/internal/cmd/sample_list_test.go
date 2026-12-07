// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// fixtureTemplates returns a small but representative mix used across the
// init-list tests: featured/recommended Python azure.yaml, featured C#
// azure.yaml, non-featured Python azd repo, and a recommended-only azure.yaml.
func fixtureTemplates() []AgentTemplate {
	return []AgentTemplate{
		{
			Title:         "Echo Agent",
			Description:   "An agent that echoes input.",
			Languages:     []string{"python"},
			Source:        "https://github.com/org/repo/blob/main/echo/azure.yaml",
			ExtensionTags: []string{"featured", "recommended"},
			TemplateType:  "extension.ai.agent",
		},
		{
			Title:         "Calculator Agent",
			Description:   "A calculator agent.",
			Languages:     []string{"dotnetCsharp"},
			Source:        "https://github.com/org/repo/blob/main/calc/azure.yaml",
			ExtensionTags: []string{"featured"},
			TemplateType:  "extension.ai.agent",
		},
		{
			Title:         "Full Stack Starter",
			Description:   "A full azd template repo.",
			Languages:     []string{"python"},
			Source:        "Azure-Samples/azd-agent-starter",
			ExtensionTags: nil,
			TemplateType:  "extension.ai.agent",
		},
		{
			Title:         "Recommended Only",
			Description:   "Marked recommended without featured.",
			Languages:     []string{"python"},
			Source:        "https://example.com/agents/rec/azure.yaml",
			ExtensionTags: []string{"recommended"},
			TemplateType:  "extension.ai.agent",
		},
	}
}

func TestValidateSampleListFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		flags   sampleListFlags
		wantErr bool
		errMsg  string
	}{
		{name: "all empty is valid", flags: sampleListFlags{}, wantErr: false},
		{name: "known language", flags: sampleListFlags{language: "python"}, wantErr: false},
		{name: "known type azure.yaml", flags: sampleListFlags{templateType: TemplateTypeAzureYaml}, wantErr: false},
		{name: "known type azd", flags: sampleListFlags{templateType: TemplateTypeAzd}, wantErr: false},
		{name: "unknown language", flags: sampleListFlags{language: "rust"}, wantErr: true, errMsg: `unknown language "rust"`},
		{name: "legacy type agent", flags: sampleListFlags{templateType: "agent"}, wantErr: true, errMsg: `unknown template type "agent"`},
		{name: "unknown type", flags: sampleListFlags{templateType: "bogus"}, wantErr: true, errMsg: `unknown template type "bogus"`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateSampleListFlags(&tc.flags)
			if tc.wantErr {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.errMsg)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestMapAgentTemplateToDTO_AzureYamlType(t *testing.T) {
	t.Parallel()

	src := "https://github.com/org/repo/blob/main/echo/azure.yaml"
	in := AgentTemplate{
		Title:         "Echo Agent",
		Description:   "An agent that echoes input.",
		Languages:     []string{"python"},
		Source:        src,
		ExtensionTags: []string{"featured", "recommended"},
		TemplateType:  "extension.ai.agent",
	}

	got := mapAgentTemplateToDTO(in)

	require.Equal(t, "Echo Agent", got.Title)
	require.Equal(t, "An agent that echoes input.", got.Description)
	require.Equal(t, []string{"python"}, got.Languages)
	require.Equal(t, TemplateTypeAzureYaml, got.Type)
	require.Equal(t, src, got.ManifestURL)
	require.Empty(t, got.RepoURL, "RepoURL must be empty for azure.yaml type")
	require.Equal(t, []string{"featured", "recommended"}, got.Tags)
	require.True(t, got.Featured)
	require.True(t, got.Recommended)
	require.Equal(t, "azd ai agent init -t '"+src+"'", got.InitCommand)
}

func TestMapAgentTemplateToDTO_AzdType(t *testing.T) {
	t.Parallel()

	src := "Azure-Samples/azd-agent-starter"
	in := AgentTemplate{
		Title:         "Full Stack Starter",
		Description:   "A full azd template repo.",
		Languages:     []string{"python"},
		Source:        src,
		ExtensionTags: nil,
	}

	got := mapAgentTemplateToDTO(in)

	require.Equal(t, TemplateTypeAzd, got.Type)
	require.Empty(t, got.ManifestURL, "ManifestURL must be empty for azd type")
	require.Equal(t, src, got.RepoURL)
	require.False(t, got.Featured)
	require.False(t, got.Recommended)
	require.Equal(t, "azd init -t '"+src+"'", got.InitCommand)
}

func TestMapAgentTemplateToDTO_ManifestUrlAndRepoUrlAreMutuallyExclusive(t *testing.T) {
	t.Parallel()

	// Critical contract: consumers branch on which URL is populated.
	for _, tmpl := range fixtureTemplates() {
		got := mapAgentTemplateToDTO(tmpl)
		hasManifest := got.ManifestURL != ""
		hasRepo := got.RepoURL != ""
		require.True(t, hasManifest != hasRepo,
			"exactly one of ManifestURL/RepoURL must be set for %q (got manifest=%q repo=%q)",
			got.Title, got.ManifestURL, got.RepoURL)
	}
}

func TestBuildTemplateListItems_NoFilters(t *testing.T) {
	t.Parallel()

	items := buildTemplateListItems(fixtureTemplates(), &sampleListFlags{})

	require.Len(t, items, 4)
	// Featured first, alphabetical within group.
	require.Equal(t, "Calculator Agent", items[0].Title)
	require.True(t, items[0].Featured)
	require.Equal(t, "Echo Agent", items[1].Title)
	require.True(t, items[1].Featured)
	// Non-featured in alphabetical order after featured group.
	require.Equal(t, "Full Stack Starter", items[2].Title)
	require.False(t, items[2].Featured)
	require.Equal(t, "Recommended Only", items[3].Title)
	require.False(t, items[3].Featured)
}

func TestBuildTemplateListItems_LanguageFilter(t *testing.T) {
	t.Parallel()

	items := buildTemplateListItems(fixtureTemplates(), &sampleListFlags{language: "python"})

	require.Len(t, items, 3)
	for _, it := range items {
		require.Contains(t, it.Languages, "python")
	}

	csItems := buildTemplateListItems(fixtureTemplates(), &sampleListFlags{language: "dotnetCsharp"})
	require.Len(t, csItems, 1)
	require.Equal(t, "Calculator Agent", csItems[0].Title)
}

func TestBuildTemplateListItems_FeaturedOnly(t *testing.T) {
	t.Parallel()

	items := buildTemplateListItems(fixtureTemplates(), &sampleListFlags{featuredOnly: true})

	require.Len(t, items, 2)
	for _, it := range items {
		require.True(t, it.Featured, "featured-only filter must drop non-featured entries")
	}
}

func TestBuildTemplateListItems_TypeFilter(t *testing.T) {
	t.Parallel()

	azureYamlItems := buildTemplateListItems(fixtureTemplates(), &sampleListFlags{templateType: TemplateTypeAzureYaml})
	require.Len(t, azureYamlItems, 3)
	for _, it := range azureYamlItems {
		require.Equal(t, TemplateTypeAzureYaml, it.Type)
		require.NotEmpty(t, it.ManifestURL)
	}

	azdItems := buildTemplateListItems(fixtureTemplates(), &sampleListFlags{templateType: TemplateTypeAzd})
	require.Len(t, azdItems, 1)
	require.Equal(t, TemplateTypeAzd, azdItems[0].Type)
	require.NotEmpty(t, azdItems[0].RepoURL)
}

func TestBuildTemplateListItems_CombinedFilters(t *testing.T) {
	t.Parallel()

	items := buildTemplateListItems(fixtureTemplates(), &sampleListFlags{
		language:     "python",
		featuredOnly: true,
		templateType: TemplateTypeAzureYaml,
	})

	require.Len(t, items, 1)
	require.Equal(t, "Echo Agent", items[0].Title)
	require.True(t, items[0].Featured)
	require.True(t, items[0].Recommended)
}

func TestBuildTemplateListItems_EmptyResultIsValid(t *testing.T) {
	t.Parallel()

	// Filter that matches nothing must return an empty slice, not nil, so the
	// JSON envelope serializes as "templates":[] rather than "templates":null.
	items := buildTemplateListItems(fixtureTemplates(), &sampleListFlags{language: "python", featuredOnly: true, templateType: TemplateTypeAzd})

	require.Empty(t, items)
	require.NotNil(t, items, "must return [] not nil so JSON is templates:[]")
}

func TestBuildTemplateListItems_FiltersUnsupportedSources(t *testing.T) {
	t.Parallel()

	templates := append(fixtureTemplates(), AgentTemplate{
		Title:        "Legacy manifest",
		Source:       "https://example.com/legacy/agent.yaml",
		TemplateType: "extension.ai.agent",
	})
	items := buildTemplateListItems(templates, &sampleListFlags{})

	require.Len(t, items, len(fixtureTemplates()))
	for _, item := range items {
		require.NotEqual(t, "Legacy manifest", item.Title)
	}
}

func TestSampleListJSONShape_EmptyEnvelopeUsesArray(t *testing.T) {
	t.Parallel()

	resp := sampleListResponse{Templates: buildTemplateListItems(nil, &sampleListFlags{})}
	data, err := json.Marshal(resp)
	require.NoError(t, err)

	// Consumers parse this as an array; null would break them.
	require.Equal(t, `{"templates":[]}`, string(data))
}

func TestSampleListJSONShape_StableFieldNames(t *testing.T) {
	t.Parallel()

	items := buildTemplateListItems(fixtureTemplates(), &sampleListFlags{})
	resp := sampleListResponse{Templates: items}
	data, err := json.Marshal(resp)
	require.NoError(t, err)

	// Spot-check field names that form the public contract. If any of these
	// names drift, this test fails loudly so the change is intentional.
	body := string(data)
	for _, want := range []string{
		`"templates":`,
		`"title":`,
		`"languages":`,
		`"type":`,
		`"manifestUrl":`,
		`"featured":`,
		`"recommended":`,
		`"initCommand":`,
	} {
		require.Contains(t, body, want, "missing public field %q", want)
	}

	// Also verify the azd-type item has repoUrl, not manifestUrl.
	require.Contains(t, body, `"repoUrl":"Azure-Samples/azd-agent-starter"`)
}

func TestNormalizeOutputFormat(t *testing.T) {
	t.Parallel()

	// AllowedValues rejects anything other than "json" or "text" at flag
	// parse time, so only those two and the SDK's pre-parse sentinel ever
	// reach normalizeOutputFormat in practice.
	tests := map[string]string{
		"json":    "json",
		"JSON":    "json",
		"text":    "text",
		"default": "text", // SDK pre-substitution sentinel
		"":        "text",
	}
	for in, want := range tests {
		require.Equal(t, want, normalizeOutputFormat(in), "input=%q", in)
	}
}

// TestPrintSampleListText_FormatContract asserts the exact format the user
// asked for: each item is a "Sample: <title>" / "Description: <desc>" /
// "Manifest: <url>" block separated by a blank line. No tabular columns,
// no LANG / TYPE / TAGS surface in the text format.
func TestPrintSampleListText_FormatContract(t *testing.T) {
	t.Parallel()

	items := []TemplateListItem{
		{
			Title:       "Echo Agent",
			Description: "An agent that echoes input.",
			Type:        TemplateTypeAzureYaml,
			ManifestURL: "https://example.com/echo/azure.yaml",
		},
		{
			Title:       "Full Stack Starter",
			Description: "A full azd template repo.",
			Type:        TemplateTypeAzd,
			RepoURL:     "Azure-Samples/azd-agent-starter",
		},
	}

	var buf strings.Builder
	require.NoError(t, printSampleListText(&buf, items))
	got := buf.String()

	// The exact paragraph for the first item, in order.
	require.Contains(t, got, "Sample: Echo Agent\nDescription: An agent that echoes input.\nManifest: https://example.com/echo/azure.yaml\n\n")

	// The azd-type item uses RepoURL in the Manifest line.
	require.Contains(t, got, "Sample: Full Stack Starter\nDescription: A full azd template repo.\nManifest: Azure-Samples/azd-agent-starter\n\n")

	// Removed columns must not appear in the human format.
	require.NotContains(t, got, "LANG")
	require.NotContains(t, got, "TYPE")
	require.NotContains(t, got, "TAGS")
}

func TestPrintSampleListText_EmptyShowsMessage(t *testing.T) {
	t.Parallel()
	var buf strings.Builder
	require.NoError(t, printSampleListText(&buf, nil))
	require.Contains(t, buf.String(), "No samples matched")
}

func TestPrintSampleListText_OmitsDescriptionWhenEmpty(t *testing.T) {
	t.Parallel()
	items := []TemplateListItem{
		{Title: "Bare", Type: TemplateTypeAzureYaml, ManifestURL: "https://x/azure.yaml"},
	}
	var buf strings.Builder
	require.NoError(t, printSampleListText(&buf, items))
	got := buf.String()
	require.Contains(t, got, "Sample: Bare\nManifest: https://x/azure.yaml\n\n")
	require.NotContains(t, got, "Description:")
}

// TestBuildTemplateListItems_InitCommandIsReadyToExecute verifies the
// initCommand string is the exact command an AI agent should run, with no
// substitution placeholders or quoting artifacts.
func TestBuildTemplateListItems_InitCommandIsReadyToExecute(t *testing.T) {
	t.Parallel()

	items := buildTemplateListItems(fixtureTemplates(), &sampleListFlags{})

	for _, it := range items {
		require.NotEmpty(t, it.InitCommand, "InitCommand must always be set for %q", it.Title)
		require.False(t, strings.Contains(it.InitCommand, "<"),
			"InitCommand must not contain placeholders like <url>: %q", it.InitCommand)
		switch it.Type {
		case TemplateTypeAzureYaml:
			require.True(t, strings.HasPrefix(it.InitCommand, "azd ai agent init -t "),
				"azure.yaml InitCommand must use 'azd ai agent init -t': %q", it.InitCommand)
		case TemplateTypeAzd:
			require.True(t, strings.HasPrefix(it.InitCommand, "azd init -t "),
				"azd-type InitCommand must use 'azd init -t': %q", it.InitCommand)
		}
	}
}

// TestMapAgentTemplateToDTO_InitCommandQuotesURLs asserts that the source
// URL/slug is wrapped with POSIX single-quoting in the generated initCommand
// so whitespace, quotes, `$`, backticks, and non-ASCII characters remain
// literal when pasted into a POSIX shell.
func TestMapAgentTemplateToDTO_InitCommandQuotesURLs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   AgentTemplate
		want string
	}{
		{
			name: "azure.yaml type quotes the manifest URL",
			in: AgentTemplate{
				Source:        "https://example.com/path with space/azure.yaml",
				TemplateType:  "extension.ai.agent",
				ExtensionTags: nil,
			},
			want: "azd ai agent init -t 'https://example.com/path with space/azure.yaml'",
		},
		{
			name: "azure.yaml type quotes a clean URL too",
			in: AgentTemplate{
				Source:        "https://example.com/clean/azure.yaml",
				TemplateType:  "extension.ai.agent",
				ExtensionTags: nil,
			},
			want: "azd ai agent init -t 'https://example.com/clean/azure.yaml'",
		},
		{
			name: "azd type quotes the repo slug",
			in: AgentTemplate{
				Source:        "Azure-Samples/some thing",
				TemplateType:  "azd.template",
				ExtensionTags: nil,
			},
			want: "azd init -t 'Azure-Samples/some thing'",
		},
		{
			name: "embedded double quotes stay literal inside single quotes",
			in: AgentTemplate{
				Source:        `https://x/y "evil" path/azure.yaml`,
				TemplateType:  "extension.ai.agent",
				ExtensionTags: nil,
			},
			want: `azd ai agent init -t 'https://x/y "evil" path/azure.yaml'`,
		},
		{
			name: "embedded single quotes, dollar, and backticks are shell-safe",
			in: AgentTemplate{
				Source:        "https://x/bob's $(id) `id`/azure.yaml",
				TemplateType:  "extension.ai.agent",
				ExtensionTags: nil,
			},
			want: `azd ai agent init -t 'https://x/bob'\''s $(id) ` + "`id`/azure.yaml'",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mapAgentTemplateToDTO(tc.in)
			require.Equal(t, tc.want, got.InitCommand)
		})
	}
}

func TestMapAgentTemplateToDTO_InitCommandShellRoundTrip(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not available on PATH")
	}

	for _, tmplType := range []struct {
		name         string
		templateType string
		sources      []string
		wantPrefix   []string
	}{
		{
			name:         "azure.yaml",
			templateType: "extension.ai.agent",
			sources: []string{
				"https://example.com/path with space/azure.yaml",
				"https://example.com/$(printf INJECTED)/`printf INJECTED`/azure.yaml",
				`https://example.com/bob's "agent"/café/azure.yaml`,
			},
			wantPrefix: []string{"ai", "agent", "init", "-t"},
		},
		{
			name:         "azd",
			templateType: "azd.template",
			sources: []string{
				"Azure-Samples/path with space",
				"https://example.com/$(printf INJECTED)/`printf INJECTED`/repo",
				`Azure-Samples/bob's "agent"/café`,
			},
			wantPrefix: []string{"init", "-t"},
		},
	} {
		for _, src := range tmplType.sources {
			t.Run(tmplType.name+"/"+src, func(t *testing.T) {
				t.Parallel()
				got := mapAgentTemplateToDTO(AgentTemplate{
					Source:       src,
					TemplateType: tmplType.templateType,
				})
				require.NotEmpty(t, got.InitCommand)
				script := `azd() { printf '%s\n' "$@"; }; ` + got.InitCommand
				// #nosec G204 -- test invokes system sh to verify InitCommand parses literally.
				out, err := exec.CommandContext(t.Context(), "sh", "-c", script).Output()
				require.NoError(t, err)
				lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
				want := append(append([]string(nil), tmplType.wantPrefix...), src)
				require.Equal(t, want, lines)
			})
		}
	}
}
