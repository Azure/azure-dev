// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package agent_yaml

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"azureaiagent/internal/pkg/agents/agent_api"

	"go.yaml.in/yaml/v3"
)

// HostedEgressPolicy declares agent-identity token protection. Public inline and
// root-$ref definitions use the same camelCase keys.
type HostedEgressPolicy struct {
	CredentialRules []agent_api.CredentialRule `json:"credentialRules,omitzero" yaml:"credentialRules,omitempty"`
}

// UnmarshalJSON rejects unknown security settings rather than silently dropping them.
func (p *HostedEgressPolicy) UnmarshalJSON(data []byte) error {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if err := ValidateEgressPolicyMode(raw); err != nil {
		return err
	}
	if err := rejectNullCredentialSetting(raw, "egressPolicy"); err != nil {
		return err
	}
	if err := validateCredentialKeys(raw, "egressPolicy", "egressPolicy"); err != nil {
		return err
	}
	type fields HostedEgressPolicy
	var value fields
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return fmt.Errorf("egressPolicy: %w", err)
	}
	*p = HostedEgressPolicy(value)
	return nil
}

func rejectNullCredentialSetting(value any, path string) error {
	switch value := value.(type) {
	case nil:
		return fmt.Errorf("%s must not be null; omit optional settings instead", path)
	case map[string]any:
		for key, child := range value {
			// An explicit empty path must not become an omitted (all paths) match.
			if (key == "path" || key == "name" || key == "type" || key == "format" || key == "mode") && child == "" {
				return fmt.Errorf("%s.%s must not be empty; omit optional settings to use defaults", path, key)
			}
			if err := rejectNullCredentialSetting(child, path+"."+key); err != nil {
				return err
			}
		}
	case []any:
		for i, child := range value {
			if err := rejectNullCredentialSetting(child, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// UnmarshalYAML applies the same sealed configuration boundary for direct parsing.
func (p *HostedEgressPolicy) UnmarshalYAML(node *yaml.Node) error {
	var value map[string]any
	if err := node.Decode(&value); err != nil {
		return fmt.Errorf("egressPolicy: %w", err)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("egressPolicy: %w", err)
	}
	return p.UnmarshalJSON(data)
}

// encoding/json accepts case-insensitive struct keys, even with
// DisallowUnknownFields. Security settings require exact authoring spellings.
func validateCredentialKeys(value any, field, path string) error {
	if items, ok := value.([]any); ok {
		for i, item := range items {
			if err := validateCredentialKeys(item, field, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		return nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil // Typed decoding checks scalar and object types.
	}
	var allowed []string
	switch field {
	case "egressPolicy":
		allowed = []string{"credentialRules"}
	case "credentialRules":
		allowed = []string{"name", "type", "resource", "identity", "mode", "destinations"}
	case "destinations":
		allowed = []string{"match", "headers", "inject"}
	case "match":
		allowed = []string{"host", "path", "methods"}
	case "headers":
		allowed = []string{"name", "type", "format"}
	}
	for key, child := range object {
		if !slices.Contains(allowed, key) {
			return fmt.Errorf("%s: unknown field %q; credential settings require exact field names", path, key)
		}
		if err := validateCredentialKeys(child, key, path+"."+key); err != nil {
			return err
		}
	}
	return nil
}

// ValidateEgressProperties runs before kind-specific decoding can discard an
// unsupported policy. Destination reachability, matching, and RBAC are service-owned.
func ValidateEgressProperties(values map[string]any) error {
	for key, value := range values {
		if strings.EqualFold(key, "credentialRules") || strings.EqualFold(key, "credential_rules") {
			return fmt.Errorf("%s must be declared under egressPolicy.credentialRules, not at the agent service root", key)
		}
		if (strings.EqualFold(key, "egressPolicy") || strings.EqualFold(key, "egress_policy")) && key != "egressPolicy" {
			return fmt.Errorf("use egressPolicy, not %s, in the agent definition", key)
		}
		if key != "egressPolicy" && key != "metadata" && key != "env" && key != "environmentVariables" {
			if object, ok := value.(map[string]any); ok {
				for child := range object {
					if strings.EqualFold(child, "credentialRules") || strings.EqualFold(child, "credential_rules") {
						return fmt.Errorf("%s contains misplaced credential rules; use egressPolicy.credentialRules", key)
					}
				}
			}
		}
	}
	value, exists := values["egressPolicy"]
	if !exists {
		return nil
	}
	if err := ValidateEgressReferenceShape(value); err != nil {
		return err
	}
	if values["kind"] != string(AgentKindHosted) {
		return fmt.Errorf("egressPolicy is only supported on hosted agents")
	}
	if _, ok := value.(map[string]any); !ok {
		return fmt.Errorf("egressPolicy must be an object")
	}
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("egressPolicy: %w", err)
	}
	var policy HostedEgressPolicy
	if err := json.Unmarshal(data, &policy); err != nil {
		return err
	}
	return validateEgressPolicy(&policy, nil)
}

// ValidateEgressReferenceShape rejects unsupported nested reference authoring
// before the general file resolver can merge away security settings.
func ValidateEgressReferenceShape(value any) error {
	switch value := value.(type) {
	case map[string]any:
		if _, exists := value["$ref"]; exists {
			return fmt.Errorf("file references inside egressPolicy are not supported; " +
				"declare rules inline or reference the agent definition at the service root")
		}
		for _, child := range value {
			if err := ValidateEgressReferenceShape(child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range value {
			if err := ValidateEgressReferenceShape(child); err != nil {
				return err
			}
		}
	}
	return nil
}

// ValidateEgressPolicyMode checks presence, not value, before decoding or overlays
// can discard a removed enforcement setting. Rule-level mode is unrelated.
func ValidateEgressPolicyMode(value any) error {
	switch policy := value.(type) {
	case map[string]any:
		for key := range policy {
			if strings.EqualFold(key, "mode") {
				return fmt.Errorf("%s", agent_api.InlineEgressModeUnsupportedMessage)
			}
		}
	case map[any]any:
		for key := range policy {
			if name, ok := key.(string); ok && strings.EqualFold(name, "mode") {
				return fmt.Errorf("%s", agent_api.InlineEgressModeUnsupportedMessage)
			}
		}
	}
	return nil
}

var credentialRuleName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
var credentialProtocolVersion = regexp.MustCompile(`^([2-9]|[1-9][0-9]+)\.[0-9]+\.[0-9]+$`)

func validateEgressPolicy(policy *HostedEgressPolicy, protocols []ProtocolVersionRecord) error {
	if policy == nil {
		return nil
	}
	if len(policy.CredentialRules) > 50 {
		return fmt.Errorf("egressPolicy.credentialRules must contain at most 50 rules")
	}
	if len(policy.CredentialRules) == 0 {
		return nil
	}
	for _, protocol := range protocols {
		// Match the service's minimum semantic version without accepting malformed versions.
		if !credentialProtocolVersion.MatchString(protocol.Version) {
			return fmt.Errorf("egressPolicy requires every declared protocol version to be 2.0.0 or later")
		}
	}
	names := map[string]bool{}
	wildcards, totalMatches := 0, 0
	for i, rule := range policy.CredentialRules {
		path := fmt.Sprintf("egressPolicy.credentialRules[%d]", i)
		if !credentialRuleName.MatchString(rule.Name) || names[rule.Name] {
			return fmt.Errorf("%s.name must be unique and start with a letter or digit, "+
				"followed by letters, digits, underscores or hyphens (maximum 64 characters)", path)
		}
		names[rule.Name] = true
		if rule.Identity != "agent" {
			return fmt.Errorf("%s.identity must be agent; user delegation is not supported by this preview", path)
		}
		switch rule.Type {
		case "entra":
			if strings.TrimSpace(rule.Resource) == "" {
				return fmt.Errorf("%s.resource is required for entra", path)
			}
		case "entra_wildcard":
			wildcards++
			if rule.Resource != "" || wildcards > 1 {
				return fmt.Errorf("%s: only one entra_wildcard is allowed and it must not specify resource", path)
			}
		default:
			return fmt.Errorf("%s.type must be entra or entra_wildcard", path)
		}
		if rule.Mode != "mask" && rule.Mode != "real" {
			return fmt.Errorf("%s.mode must be mask or real", path)
		}
		if len(rule.Destinations) > 5 || (rule.Mode == "mask" && len(rule.Destinations) == 0) {
			return fmt.Errorf("%s.destinations must contain 1-5 entries for mask, "+
				"and at most 5 for real", path)
		}
		if rule.Type == "entra_wildcard" && rule.Mode == "real" && len(rule.Destinations) > 0 {
			return fmt.Errorf("%s: real entra_wildcard must not specify destinations", path)
		}
		for j, destination := range rule.Destinations {
			if len(destination.Headers) > 1 || (destination.Headers != nil && len(destination.Headers) == 0) {
				return fmt.Errorf("%s.destinations[%d].headers must contain exactly one entry when specified", path, j)
			}
			for _, header := range destination.Headers {
				headerType := header.Type
				if headerType == "" {
					if header.Name == "" || strings.EqualFold(header.Name, "Authorization") {
						headerType = "bearer"
					} else {
						headerType = "raw"
					}
				}
				switch headerType {
				case "bearer":
					if header.Format != "" {
						return fmt.Errorf("%s: bearer headers must not specify format", path)
					}
				case "raw":
					if header.Format != "" && strings.Count(header.Format, "{0}") != 1 {
						return fmt.Errorf("%s: raw header format requires exactly one {0} placeholder", path)
					}
				default:
					return fmt.Errorf("%s: header type must be bearer or raw", path)
				}
			}
			if len(destination.Match) == 0 || len(destination.Match) > 10 {
				return fmt.Errorf("%s.destinations[%d].match must contain 1-10 entries", path, j)
			}
			totalMatches += len(destination.Match)
			inject := destination.Inject != nil && *destination.Inject
			if (rule.Mode == "real" && !inject) || (rule.Type == "entra_wildcard" && inject) {
				return fmt.Errorf("%s.destinations[%d].inject is incompatible with the rule type or mode", path, j)
			}
			for _, match := range destination.Match {
				if len([]rune(match.Path)) > 2048 {
					return fmt.Errorf("%s: match path must contain at most 2048 characters", path)
				}
				if strings.TrimSpace(match.Host) == "" {
					return fmt.Errorf("%s.destinations[%d].match requires a host", path, j)
				}
				if len(match.Methods) > 16 || (match.Methods != nil && len(match.Methods) == 0) {
					return fmt.Errorf("%s: methods must contain 1-16 entries when specified", path)
				}
				for _, method := range match.Methods {
					if strings.TrimSpace(method) == "" || len(method) > 32 {
						return fmt.Errorf("%s: methods must contain nonempty names of at most 32 characters", path)
					}
				}
			}
		}
	}
	if totalMatches > 100 {
		return fmt.Errorf("egressPolicy.credentialRules must contain at most 100 matches in total")
	}
	return nil
}

func mapEgressPolicy(agent ContainerAgent) (*agent_api.HostedEgressPolicy, error) {
	if err := validateEgressPolicy(agent.EgressPolicy, agent.Protocols); err != nil {
		return nil, err
	}
	if agent.EgressPolicy == nil || len(agent.EgressPolicy.CredentialRules) == 0 {
		return nil, nil
	}
	return &agent_api.HostedEgressPolicy{
		CredentialRules: agent.EgressPolicy.CredentialRules,
	}, nil
}
