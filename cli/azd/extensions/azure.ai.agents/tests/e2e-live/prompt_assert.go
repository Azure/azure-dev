// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package e2elive

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	// defaultPromptE2EModel aligns with the extension's defaultAgentModel and
	// shared scenario profile. Override via E2E_MODEL when needed.
	defaultPromptE2EModel = "gpt-5.4-mini"

	promptAgentHost    = "azure.ai.agent"
	foundryProjectHost = "azure.ai.project"
)

// ansiEscapeRe strips ANSI CSI/OSC escape sequences so assertions on raw PTY
// output work regardless of terminal color codes.
var ansiEscapeRe = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))`)

// promptE2EModelFromEnv resolves the model name for prompt-agent E2E runs.
func promptE2EModelFromEnv(raw string) string {
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		return trimmed
	}
	return defaultPromptE2EModel
}

// stripANSI removes terminal escape sequences from s.
func stripANSI(s string) string {
	return ansiEscapeRe.ReplaceAllString(s, "")
}

// hasPromptPreviewNotice reports whether init output displayed the prompt-agent
// preview notice.
func hasPromptPreviewNotice(raw string) bool {
	plain := strings.ToLower(stripANSI(raw))
	return strings.Contains(plain, "prompt agents are a") &&
		strings.Contains(plain, "preview feature")
}

// promptManifestInfo captures the scaffolded azure.yaml contract for a prompt
// agent project.
type promptManifestInfo struct {
	ProjectService string
	AgentService   string
	Kind           string
	Model          string
	Instructions   string
}

// parsePromptProjectManifest validates that azure.yaml declares both an
// azure.ai.project service and an azure.ai.agent service and extracts the
// prompt agent's inline configuration.
func parsePromptProjectManifest(data []byte) (*promptManifestInfo, error) {
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse azure.yaml: %w", err)
	}
	services, ok := raw["services"].(map[string]any)
	if !ok || len(services) == 0 {
		return nil, errors.New("azure.yaml has no services")
	}

	info := &promptManifestInfo{}
	for name, entry := range services {
		svc, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		host, _ := svc["host"].(string)
		switch host {
		case foundryProjectHost:
			if info.ProjectService == "" {
				info.ProjectService = name
			}
		case promptAgentHost:
			if info.AgentService == "" {
				info.AgentService = name
				info.Kind = yamlString(svc["kind"])
				info.Model = yamlModelName(svc["model"])
				info.Instructions = yamlString(svc["instructions"])
			}
		}
	}

	if info.ProjectService == "" {
		return nil, fmt.Errorf("azure.yaml missing service with host %q", foundryProjectHost)
	}
	if info.AgentService == "" {
		return nil, fmt.Errorf("azure.yaml missing service with host %q", promptAgentHost)
	}
	return info, nil
}

func yamlString(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func yamlModelName(v any) string {
	switch m := v.(type) {
	case string:
		return strings.TrimSpace(m)
	case map[string]any:
		if id := yamlString(m["id"]); id != "" {
			return id
		}
		return yamlString(m["name"])
	default:
		return ""
	}
}

// updatePromptAgentInstructions rewrites services.<serviceName>.instructions in
// azure.yaml while keeping all other fields intact.
func updatePromptAgentInstructions(data []byte, serviceName, newInstructions string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse azure.yaml: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, errors.New("azure.yaml is empty")
	}
	root := doc.Content[0]
	services := yamlMappingValue(root, "services")
	if services == nil || services.Kind != yaml.MappingNode {
		return nil, errors.New("azure.yaml missing services mapping")
	}
	svc := yamlMappingValue(services, serviceName)
	if svc == nil || svc.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("azure.yaml missing service %q", serviceName)
	}

	if instr := yamlMappingValue(svc, "instructions"); instr != nil {
		instr.Kind = yaml.ScalarNode
		instr.Tag = "!!str"
		instr.Value = newInstructions
	} else {
		svc.Content = append(svc.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "instructions"},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: newInstructions},
		)
	}

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return nil, fmt.Errorf("marshal azure.yaml: %w", err)
	}
	return out, nil
}

func yamlMappingValue(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

// promptEndpointEnvKey returns the azd environment key storing a prompt agent's
// responses endpoint (AGENT_<KEY>_ENDPOINT).
func promptEndpointEnvKey(serviceName string) string {
	var b strings.Builder
	b.Grow(len(serviceName))
	for _, r := range strings.ToUpper(strings.TrimSpace(serviceName)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return "AGENT_" + b.String() + "_ENDPOINT"
}

// expectedPromptEndpoint computes the plain prompt agent responses endpoint
// from FOUNDRY_PROJECT_ENDPOINT.
func expectedPromptEndpoint(projectEndpoint string) string {
	return strings.TrimRight(strings.TrimSpace(projectEndpoint), "/") + "/openai/v1/responses"
}

// deployOutputHasPackagingStep reports whether `azd deploy` output indicates
// Docker or ZIP packaging ran (forbidden for prompt agents).
func deployOutputHasPackagingStep(raw string) bool {
	lower := strings.ToLower(stripANSI(raw))
	for _, marker := range []string{
		"packaging code",
		"docker build",
		"acr build",
		"building container",
		"uploading zip",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// promptShowSummary holds the key contract fields from `azd ai agent show --output json`.
type promptShowSummary struct {
	Name         string
	Kind         string
	Version      string
	Status       string
	Model        string
	Instructions string
}

// parsePromptShowJSON parses `azd ai agent show --output json` output for a
// prompt agent.
func parsePromptShowJSON(raw string) (*promptShowSummary, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("empty show JSON output")
	}

	var payload struct {
		Name     string `json:"name"`
		Versions struct {
			Latest struct {
				Version    string         `json:"version"`
				Status     string         `json:"status"`
				Definition map[string]any `json:"definition"`
			} `json:"latest"`
		} `json:"versions"`
	}
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return nil, fmt.Errorf("parse show JSON: %w", err)
	}

	latest := payload.Versions.Latest
	return &promptShowSummary{
		Name:         strings.TrimSpace(payload.Name),
		Kind:         yamlString(latest.Definition["kind"]),
		Version:      strings.TrimSpace(latest.Version),
		Status:       strings.TrimSpace(latest.Status),
		Model:        yamlModelName(latest.Definition["model"]),
		Instructions: yamlString(latest.Definition["instructions"]),
	}, nil
}

// promptShowTableMatches verifies that `azd ai agent show` table output reports
// the expected Kind, Version, and Status fields.
func promptShowTableMatches(raw, wantKind, wantVersion, wantStatus string) error {
	fields := map[string]string{}
	for line := range strings.SplitSeq(stripANSI(raw), "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(val)
	}
	if got := fields["kind"]; !strings.EqualFold(got, wantKind) {
		return fmt.Errorf("show table Kind = %q, want %q", got, wantKind)
	}
	if got := fields["version"]; got != wantVersion {
		return fmt.Errorf("show table Version = %q, want %q", got, wantVersion)
	}
	if got := fields["status"]; !strings.EqualFold(got, wantStatus) {
		return fmt.Errorf("show table Status = %q, want %q", got, wantStatus)
	}
	return nil
}

// containsCodeWord reports whether text contains word as a standalone
// case-insensitive word (e.g. "AURORA").
func containsCodeWord(text, word string) bool {
	re := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(word) + `\b`)
	return re.MatchString(text)
}

// parseAzureResourceCount parses the JSON array emitted by `az resource list`
// and returns the number of matching resources.
func parseAzureResourceCount(rawJSON string) (int, error) {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" {
		return 0, errors.New("empty az resource list output")
	}
	var items []any
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return 0, fmt.Errorf("parse az resource list JSON: %w", err)
	}
	return len(items), nil
}

// findPromptConversationIDs reads the isolated AZD_CONFIG_DIR extension state
// store and returns sorted non-empty conversationId values for records
// associated with agentName (or all records when agentName is empty).
func findPromptConversationIDs(configDir, agentName string) ([]string, error) {
	agentsDir := filepath.Join(configDir, "state", "extensions", "azure.ai.agents", "agents")
	entries, err := os.ReadDir(agentsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read agent state dir: %w", err)
	}

	var ids []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(agentsDir, entry.Name())
		//nolint:gosec // path is rooted under the test's private AZD_CONFIG_DIR.
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil, fmt.Errorf("read state file %s: %w", entry.Name(), readErr)
		}
		var rec struct {
			AgentKey       string `json:"agentKey"`
			ConversationID string `json:"conversationId"`
		}
		if jsonErr := json.Unmarshal(data, &rec); jsonErr != nil {
			return nil, fmt.Errorf("parse state file %s: %w", entry.Name(), jsonErr)
		}
		if agentName != "" && !strings.Contains(strings.ToLower(rec.AgentKey), strings.ToLower(agentName)) {
			continue
		}
		if convID := strings.TrimSpace(rec.ConversationID); convID != "" {
			ids = append(ids, convID)
		}
	}
	slices.Sort(ids)
	return ids, nil
}
