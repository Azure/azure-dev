// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package agent_yaml

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"
)

// ValidateEndpointAuthorizationProperties validates resolved authoring before
// projecting it into a kind-specific model. It does not change configuration.
func ValidateEndpointAuthorizationProperties(values map[string]any) error {
	for key := range values {
		if (strings.EqualFold(key, "agentEndpoint") || strings.EqualFold(key, "agent_endpoint")) && key != "agentEndpoint" {
			return fmt.Errorf("use agentEndpoint, not %s, in the agent definition", key)
		}
	}
	value, exists := values["agentEndpoint"]
	if !exists || value == nil {
		return nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("agentEndpoint must be an object")
	}
	if err := ValidateEndpointAuthorizationReferences(value); err != nil {
		return err
	}
	for key := range object {
		if key != "versionSelector" && key != "protocols" && key != "authorizationSchemes" {
			return fmt.Errorf("unknown agentEndpoint field %q; use exact camelCase field names", key)
		}
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var endpoint AgentEndpoint
	if err := json.Unmarshal(data, &endpoint); err != nil {
		return err
	}
	if err := validateEndpointAuthorization(&endpoint); err != nil {
		return err
	}
	kind, _ := values["kind"].(string)
	for _, scheme := range endpoint.AuthorizationSchemes {
		if (scheme.Type == "AgentBlueprint" || scheme.TokenValidationRules != nil) &&
			kind != "" && kind != string(AgentKindHosted) {
			return fmt.Errorf("AgentBlueprint endpoint authoring is currently supported on hosted agents only")
		}
	}
	return nil
}

// ValidateEndpointAuthorizationReferences checks authored endpoint objects before
// general reference expansion can replace a restriction with an inline default.
func ValidateEndpointAuthorizationReferences(value any) error {
	switch value := value.(type) {
	case map[string]any:
		if _, present := value["$ref"]; present {
			return fmt.Errorf("file references inside agentEndpoint are not supported; " +
				"declare endpoint authorization inline or use a service-root definition reference")
		}
		for _, child := range value {
			if err := ValidateEndpointAuthorizationReferences(child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range value {
			if err := ValidateEndpointAuthorizationReferences(child); err != nil {
				return err
			}
		}
	}
	return nil
}

// MarshalYAML keeps explicit block-all lists when a definition is written back.
func (s IsolationKeySource) MarshalYAML() (any, error) {
	result := map[string]any{"kind": s.Kind}
	if s.AllowedClients != nil {
		result["allowed_clients"] = s.AllowedClients
	}
	return result, nil
}

// MarshalYAML keeps explicit block-all lists when a definition is written back.
func (r TokenValidationRules) MarshalYAML() (any, error) {
	result := map[string]any{}
	for _, field := range []struct {
		name   string
		values []string
	}{
		{"allowed_audiences", r.AllowedAudiences}, {"allowed_tenants", r.AllowedTenants},
		{"allowed_clients", r.AllowedClients}, {"allowed_principals", r.AllowedPrincipals},
		{"required_scopes", r.RequiredScopes},
	} {
		if field.values != nil {
			result[field.name] = field.values
		}
	}
	return result, nil
}

// UnmarshalYAML validates the existing direct-definition snake_case projection.
func (r *TokenValidationRules) UnmarshalYAML(node *yaml.Node) error {
	type fields TokenValidationRules
	var result fields
	if err := decodeStrict(node, &result); err != nil {
		return err
	}
	*r = TokenValidationRules(result)
	return nil
}

// UnmarshalJSON checks security-sensitive field names before struct decoding can
// discard unknown fields or accept case-insensitive duplicates.
func (s *AuthorizationScheme) UnmarshalJSON(data []byte) error {
	if err := exactAuthorizationKeys(data, []string{"type", "isolationKeySource", "tokenValidationRules"}); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if value := raw["isolationKeySource"]; len(value) > 0 {
		if err := exactAuthorizationKeys(value, []string{"kind", "allowedClients"}); err != nil {
			return err
		}
	}
	type fields AuthorizationScheme
	var result fields
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	*s = AuthorizationScheme(result)
	return nil
}

// UnmarshalJSON preserves explicit empty lists while rejecting misspelled rules.
func (r *TokenValidationRules) UnmarshalJSON(data []byte) error {
	if err := exactAuthorizationKeys(data, []string{
		"allowedAudiences", "allowedTenants", "allowedClients", "allowedPrincipals", "requiredScopes",
	}); err != nil {
		return err
	}
	type fields TokenValidationRules
	var result fields
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	*r = TokenValidationRules(result)
	return nil
}

func exactAuthorizationKeys(data []byte, allowed []string) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		return fmt.Errorf("agentEndpoint authorization configuration must be an object: %w", err)
	}
	for key := range object {
		if !slices.Contains(allowed, key) {
			return fmt.Errorf("unknown agentEndpoint authorization field %q; use exact camelCase field names", key)
		}
	}
	return nil
}

func validateEndpointAuthorization(endpoint *AgentEndpoint) error {
	if endpoint == nil {
		return nil
	}
	if endpoint.AuthorizationSchemes != nil && len(endpoint.AuthorizationSchemes) == 0 {
		return fmt.Errorf("agentEndpoint.authorizationSchemes must not be empty; " +
			"omit it to retain the endpoint's authorization configuration")
	}
	seen := map[string]bool{}
	for i, scheme := range endpoint.AuthorizationSchemes {
		path := fmt.Sprintf("agentEndpoint.authorizationSchemes[%d]", i)
		blueprint := scheme.Type == "AgentBlueprint"
		if strings.TrimSpace(scheme.Type) == "" {
			return fmt.Errorf("%s.type must not be empty", path)
		}
		if scheme.Type == "AgentBlueprint" || scheme.Type == "AzureRbac" || scheme.Type == "Entra" {
			if seen[scheme.Type] {
				return fmt.Errorf("%s duplicates an authorization scheme", path)
			}
			seen[scheme.Type] = true
			if seen["AzureRbac"] && seen["Entra"] {
				return fmt.Errorf("agentEndpoint must not combine AzureRbac with its Entra alias")
			}
		}
		if scheme.TokenValidationRules != nil && !blueprint {
			return fmt.Errorf("%s.tokenValidationRules is only supported for AgentBlueprint", path)
		}
		if rules := scheme.TokenValidationRules; rules != nil {
			for _, field := range []struct {
				name   string
				values []string
			}{
				{"allowedAudiences", rules.AllowedAudiences}, {"allowedTenants", rules.AllowedTenants},
				{"allowedClients", rules.AllowedClients}, {"allowedPrincipals", rules.AllowedPrincipals},
				{"requiredScopes", rules.RequiredScopes},
			} {
				if err := validateAuthorizationList(field.name, field.values); err != nil {
					return fmt.Errorf("%s.tokenValidationRules: %w", path, err)
				}
			}
			if rules.RequiredScopes != nil && len(rules.RequiredScopes) == 0 {
				return fmt.Errorf("%s.tokenValidationRules.requiredScopes must not be empty", path)
			}
			for _, scope := range rules.RequiredScopes {
				if strings.ContainsAny(scope, "/:") || strings.ContainsFunc(scope, unicode.IsSpace) {
					return fmt.Errorf("%s.requiredScopes must use permission names, not fully qualified scopes", path)
				}
			}
		}
		if source := scheme.IsolationKeySource; source != nil {
			if strings.TrimSpace(source.Kind) == "" {
				return fmt.Errorf("%s.isolationKeySource.kind must not be empty", path)
			}
			if source.AllowedClients != nil && (!blueprint || source.Kind != "Header") {
				return fmt.Errorf("%s.isolationKeySource.allowedClients requires AgentBlueprint Header isolation", path)
			}
			if blueprint && source.Kind != "Entra" && source.Kind != "Header" {
				return fmt.Errorf("%s.isolationKeySource.kind must be Entra or Header", path)
			}
			if err := validateAuthorizationList("allowedClients", source.AllowedClients); err != nil {
				return fmt.Errorf("%s.isolationKeySource: %w", path, err)
			}
			if blueprint && source.Kind == "Header" && (len(source.AllowedClients) == 0 ||
				scheme.TokenValidationRules == nil || len(scheme.TokenValidationRules.AllowedClients) == 0) {
				return fmt.Errorf("%s: Blueprint Header isolation requires nonempty allowedClients in both "+
					"isolationKeySource and tokenValidationRules", path)
			}
		}
	}
	return nil
}

func validateAuthorizationList(name string, values []string) error {
	if len(values) > 10 {
		return fmt.Errorf("%s supports at most 10 values", name)
	}
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s must contain nonempty values", name)
		}
	}
	return nil
}
