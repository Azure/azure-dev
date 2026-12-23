// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package nextstep

import (
	"bufio"
	"cmp"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"azureaiagent/internal/pkg/paths"
	"azureaiagent/internal/pkg/projectconfig"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"go.yaml.in/yaml/v3"
)

const defaultInfraDir = "infra"

type outputLayer struct {
	Provider string `yaml:"provider"`
	Path     string `yaml:"path"`
	Module   string `yaml:"module"`
}

// bicepOutputPattern matches a Bicep top-level `output` declaration header.
// Group 1 is the output name. The header form supported is:
//
//	output <name> <type-expression> = <expression>
//
// where <type-expression> is anything between the name and the `=` sign:
// a single identifier (`string`, `int`, `bool`, `object`, `array`), a
// parameterized type (`string[]`, `string?`), a dotted alias
// (`Microsoft.Storage`), a literal-type union (`'gpt-4o' | 'gpt-4.1'`),
// or a user-defined alias. We do not validate the type expression — we
// only need to identify that this line is an output and capture its
// name. Optional leading whitespace is allowed so that indented outputs
// inside conditional / loop blocks still match. Decorators such as
// `@description('…')` live on their own line and do not interfere
// because of the line anchor.
//
// Multi-line object/array literals are accepted because we only need the
// header — once the expression begins after `=` the parser walks past the
// remainder regardless of how many lines it spans.
//
// Bicep top-level `output` declarations are written by azd's Bicep
// provider to the environment dotenv verbatim, with no case conversion
// (see cli/azd/pkg/infra/provisioning/bicep/bicep_provider.go around the
// `outputs[key] = ...` write and pkg/infra/provisioning/manager.go's
// `UpdateEnvironment` which calls `env.DotenvSet(key, ...)`). So the
// names captured here are exactly the env var names that `azd provision`
// will set in `.azure/<env>/.env`.
//
// Known limitations (acceptable for v1):
//   - String literals are not parsed: if a Bicep `var x = 'literal /*
//     ...'` opens a fake block comment, subsequent lines may be skipped.
//   - Triple-quoted multi-line strings (`”'...”'`) are not tracked:
//     embedding the literal text `output X Y = Z` inside one can produce
//     a spurious capture. azd-generated templates do not exhibit either
//     pattern in practice.
//   - `module.<m>.outputs.<x>` re-exports are not followed: only the
//     outputs `main.bicep` itself declares are written to `.env` by azd.
var (
	bicepOutputPattern     = regexp.MustCompile(`^\s*output\s+([A-Za-z_][A-Za-z0-9_]*)\s+[^=]+=`)
	terraformOutputPattern = regexp.MustCompile(`^\s*output\s+"([A-Za-z_][A-Za-z0-9_-]*)"\s*(?:\{|$)`)
	terraformHeredocOpener = regexp.MustCompile(`<<-?([A-Za-z_][A-Za-z0-9_-]*)\s*$`)
)

// bicepLineCommentPrefix is the only line-comment style Bicep supports
// (apart from `/* … */` block comments, which we handle separately).
const bicepLineCommentPrefix = "//"

// discoverBicepOutputs keeps the existing fixed lookup of infra/main.bicep.
func discoverBicepOutputs(projectPath string) []string {
	if strings.TrimSpace(projectPath) == "" {
		return nil
	}
	path, err := paths.JoinAllowRoot(projectPath, defaultInfraDir, "main.bicep")
	if err != nil {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	return parseBicepOutputs(file)
}

// discoverInfraOutputsForProject only scans Terraform outputs in the default root of a project without layers.
func discoverInfraOutputsForProject(project *azdext.ProjectConfig) []string {
	root := project.GetPath()
	if strings.TrimSpace(root) == "" {
		return nil
	}
	raw, _, err := projectconfig.ReadProjectFile(root)
	var doc struct {
		Infra struct {
			Provider string        `yaml:"provider"`
			Path     string        `yaml:"path"`
			Layers   []outputLayer `yaml:"layers"`
		} `yaml:"infra"`
		Layers []struct {
			Infra []outputLayer `yaml:"infra"`
		} `yaml:"layers"`
	}
	if err != nil || yaml.Unmarshal(raw, &doc) != nil {
		return nil
	}

	// Layered projects can use the legacy Bicep file, but no other output file is scanned.
	declaredProvider := strings.TrimSpace(doc.Infra.Provider)
	if len(doc.Layers) > 0 {
		for _, layer := range doc.Layers {
			if hasDefaultBicepLayer(layer.Infra, "") {
				return discoverBicepOutputs(root)
			}
		}
		return nil
	}
	if len(doc.Infra.Layers) > 0 {
		if hasDefaultBicepLayer(doc.Infra.Layers, declaredProvider) {
			return discoverBicepOutputs(root)
		}
		return nil
	}

	infra := project.GetInfra()
	provider := cmp.Or(declaredProvider, strings.TrimSpace(infra.GetProvider()))
	switch provider {
	case "bicep", "microsoft.foundry":
		return discoverBicepOutputs(root)
	case "", "terraform":
		// An undeclared provider can only be inferred for the default root.
	default:
		return nil
	}

	path := cmp.Or(strings.TrimSpace(doc.Infra.Path), strings.TrimSpace(infra.GetPath()), defaultInfraDir)
	if filepath.Clean(filepath.FromSlash(path)) != defaultInfraDir {
		if provider == "" {
			return discoverBicepOutputs(root)
		}
		return nil
	}

	infraDir, err := paths.JoinAllowRoot(root, defaultInfraDir)
	if err != nil {
		return nil
	}
	entries, err := os.ReadDir(infraDir)
	if err != nil {
		return nil
	}
	if provider == "" {
		provider = inferRootOutputProvider(entries)
	}
	switch provider {
	case "bicep":
		return discoverBicepOutputs(root)
	case "terraform":
		return discoverTerraformOutputs(root, entries)
	default:
		return nil
	}
}

func hasDefaultBicepLayer(layers []outputLayer, rootProvider string) bool {
	return slices.ContainsFunc(layers, func(layer outputLayer) bool {
		provider := cmp.Or(strings.TrimSpace(layer.Provider), rootProvider, "bicep")
		if provider != "bicep" && provider != "microsoft.foundry" {
			return false
		}
		path := cmp.Or(strings.TrimSpace(layer.Path), defaultInfraDir)
		module := cmp.Or(strings.TrimSpace(layer.Module), "main")
		return filepath.Clean(filepath.FromSlash(path)) == defaultInfraDir &&
			filepath.Clean(filepath.FromSlash(module)) == "main"
	})
}

func discoverTerraformOutputs(root string, entries []os.DirEntry) []string {
	seen := make(map[string]struct{})
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".tf") {
			continue
		}
		path, err := paths.JoinAllowRoot(root, defaultInfraDir, entry.Name())
		if err != nil {
			continue
		}
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			continue
		}
		file, err := os.Open(path)
		if err != nil {
			continue
		}
		for _, name := range parseTerraformOutputs(file) {
			seen[name] = struct{}{}
		}
		_ = file.Close()
	}
	return sortedKeys(seen)
}

// inferRootOutputProvider mirrors Core's file-based root provider selection:
// mixed Bicep and Terraform files require an explicit provider.
func inferRootOutputProvider(entries []os.DirEntry) string {
	var provider string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		var detected string
		switch filepath.Ext(entry.Name()) {
		case ".bicep", ".bicepparam":
			detected = "bicep"
		case ".tf", ".tfvars":
			detected = "terraform"
		default:
			continue
		}
		if provider != "" && provider != detected {
			return ""
		}
		provider = detected
	}
	return provider
}

// parseTerraformOutputs finds ordinary `output "<NAME>"` headers line by line,
// skipping comments and heredoc bodies without evaluating expressions.
// This is best-effort, not an HCL parser: nested quotes inside interpolation
// can hide later declarations. Use these results for diagnostics, not deployment ordering.
func parseTerraformOutputs(r io.Reader) []string {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	seen := make(map[string]struct{})
	inBlockComment := false
	heredocMarker := ""
	firstLine := true

	for scanner.Scan() {
		line := scanner.Text()
		if firstLine {
			line = strings.TrimPrefix(line, "\uFEFF")
			firstLine = false
		}

		if heredocMarker != "" {
			if strings.TrimSpace(line) == heredocMarker {
				heredocMarker = ""
			}
			continue
		}

		stripped, stillInBlock := stripInfraComments(line, inBlockComment, true)
		inBlockComment = stillInBlock
		if strings.TrimSpace(stripped) == "" {
			continue
		}

		if m := terraformHeredocOpener.FindStringSubmatch(stripped); m != nil {
			heredocMarker = m[1]
			continue
		}

		if m := terraformOutputPattern.FindStringSubmatch(stripped); m != nil {
			seen[m[1]] = struct{}{}
		}
	}

	return sortedKeys(seen)
}

// parseBicepOutputs walks the given reader line-by-line, stripping comments
// and matching the output header pattern. Split out from discoverBicepOutputs
// so tests can drive it without writing to disk.
func parseBicepOutputs(r io.Reader) []string {
	scanner := bufio.NewScanner(r)
	// main.bicep files in real templates routinely exceed bufio's default
	// 64 KiB scanner line limit when single-line outputs reference deeply
	// nested module expressions; raise the cap to 1 MiB so we do not
	// silently miss outputs near the end of a long file.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	seen := make(map[string]struct{})
	inBlockComment := false

	for scanner.Scan() {
		line := scanner.Text()

		// Strip in-flight or starting block comments. We track block-comment
		// state across lines because Bicep allows `/* … */` to span
		// multiple lines.
		stripped, stillInBlock := stripBicepComments(line, inBlockComment)
		inBlockComment = stillInBlock

		// Skip the line if, after stripping, it begins with a line comment
		// (very rare to see `// output foo …` but possible in templates).
		trimmed := strings.TrimSpace(stripped)
		if trimmed == "" || strings.HasPrefix(trimmed, bicepLineCommentPrefix) {
			continue
		}

		match := bicepOutputPattern.FindStringSubmatch(stripped)
		if match == nil {
			continue
		}
		seen[match[1]] = struct{}{}
	}
	// scanner.Err() (e.g., bufio.ErrTooLong on a >1 MiB line) is
	// intentionally not surfaced: this is a best-effort classifier and a
	// partial parse is more useful than nil. Any outputs successfully
	// captured before a scan error still route to infra correctly,
	// instead of silently falling back to the fully-manual default.
	return sortedKeys(seen)
}

func sortedKeys(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// stripBicepComments removes `// …` line comments and `/* … */` block
// comments from a single line, given the inBlock state carried over from
// previous lines. Returns the stripped text and the new inBlock state.
// The implementation is intentionally simple: it does not honor comment
// markers that appear inside string literals because Bicep's comment
// syntax is restricted and the output-pattern regex requires a leading
// `output` keyword that cannot appear inside a string literal context
// before the `=` anyway.
func stripBicepComments(line string, inBlock bool) (string, bool) {
	return stripInfraComments(line, inBlock, false)
}

func stripInfraComments(line string, inBlock, allowHash bool) (string, bool) {
	var b strings.Builder
	inQuotes := false
	for i := 0; i < len(line); {
		if inBlock {
			// Look for the end of the block comment on this line.
			end := strings.Index(line[i:], "*/")
			if end < 0 {
				// Block comment continues past end of line.
				return b.String(), true
			}
			i += end + 2
			inBlock = false
			continue
		}
		if inQuotes {
			if line[i] == '\\' && i+1 < len(line) {
				b.WriteString(line[i : i+2])
				i += 2
				continue
			}
			if line[i] == '"' {
				inQuotes = false
			}
			b.WriteByte(line[i])
			i++
			continue
		}
		if allowHash {
			if line[i] == '"' {
				inQuotes = true
				b.WriteByte(line[i])
				i++
				continue
			}
			if line[i] == '#' {
				return b.String(), false
			}
		}
		// Not in a block comment: look for the next comment opener.
		if i+1 < len(line) {
			pair := line[i : i+2]
			if pair == "/*" {
				inBlock = true
				i += 2
				continue
			}
			if pair == bicepLineCommentPrefix {
				// Rest of line is a line comment.
				return b.String(), false
			}
		}
		b.WriteByte(line[i])
		i++
	}
	return b.String(), inBlock
}
