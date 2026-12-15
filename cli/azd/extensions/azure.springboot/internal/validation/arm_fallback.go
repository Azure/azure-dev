// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package validation

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

type armTemplateDoc struct {
	Parameters map[string]armParamDef `json:"parameters"`
	Variables  map[string]any         `json:"variables"`
	Resources  []armTemplateResource  `json:"resources"`
}

type armParamDef struct {
	DefaultValue any `json:"defaultValue"`
}

type armTemplateResource struct {
	Type       string          `json:"type"`
	APIVersion string          `json:"apiVersion"`
	Name       string          `json:"name"`
	Location   string          `json:"location"`
	SKU        json.RawMessage `json:"sku"`
	Properties json.RawMessage `json:"properties"`
}

type armNestedDeploymentProps struct {
	Parameters map[string]armParamValue `json:"parameters"`
	Template   *armTemplateDoc          `json:"template"`
}

type armParamValue struct {
	Value any `json:"value"`
}

// extractResourcesFromARMTemplate extracts target resources from a compiled ARM template
// (including nested Microsoft.Resources/deployments) using resolved ARM parameters.
// It is used as a fallback when Bicep snapshot short-circuits a nested deployment.
func extractResourcesFromARMTemplate(
	armTemplateJSON []byte,
	armParamsJSON []byte,
	envLocation string,
) []TargetResource {
	if len(bytes.TrimSpace(armTemplateJSON)) == 0 {
		return nil
	}

	var doc armTemplateDoc
	if err := json.Unmarshal(armTemplateJSON, &doc); err != nil {
		return nil
	}

	resolvedParams := parseARMParameters(armParamsJSON)
	var predicted []azdext.PredictedResource
	collectARMResources(&doc, resolvedParams, &predicted, 0)
	return ExtractTargetResources(predicted, envLocation)
}

func parseARMParameters(raw []byte) map[string]any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}

	var wrapper struct {
		Parameters map[string]armParamValue `json:"parameters"`
	}
	if json.Unmarshal(trimmed, &wrapper) == nil && len(wrapper.Parameters) > 0 {
		out := make(map[string]any, len(wrapper.Parameters))
		for k, v := range wrapper.Parameters {
			out[strings.ToLower(k)] = v.Value
		}
		return out
	}

	var flat map[string]armParamValue
	if json.Unmarshal(trimmed, &flat) == nil && len(flat) > 0 {
		out := make(map[string]any, len(flat))
		for k, v := range flat {
			out[strings.ToLower(k)] = v.Value
		}
		return out
	}

	return nil
}

func collectARMResources(
	doc *armTemplateDoc,
	providedParams map[string]any,
	out *[]azdext.PredictedResource,
	depth int,
) {
	if doc == nil || depth > 8 {
		return
	}

	scopeParams := make(map[string]any, len(doc.Parameters)+len(providedParams))
	for k, def := range doc.Parameters {
		if def.DefaultValue != nil {
			scopeParams[strings.ToLower(k)] = def.DefaultValue
		}
	}
	for k, v := range providedParams {
		scopeParams[strings.ToLower(k)] = v
	}

	scopeVars := make(map[string]any, len(doc.Variables))
	for k, v := range doc.Variables {
		scopeVars[strings.ToLower(k)] = v
	}

	eval := &armEvalScope{params: scopeParams, vars: scopeVars}

	for _, res := range doc.Resources {
		if strings.EqualFold(strings.TrimSpace(res.Type), "Microsoft.Resources/deployments") {
			var nested armNestedDeploymentProps
			if json.Unmarshal(res.Properties, &nested) == nil && nested.Template != nil {
				childParams := make(map[string]any, len(nested.Parameters))
				for k, pv := range nested.Parameters {
					childParams[strings.ToLower(k)] = eval.evalValue(pv.Value, 0)
				}
				collectARMResources(nested.Template, childParams, out, depth+1)
			}
			continue
		}

		if _, ok := canonicalTargetResourceType(res.Type); !ok {
			continue
		}

		resolved := azdext.PredictedResource{
			Type:       res.Type,
			APIVersion: res.APIVersion,
			Name:       eval.evalString(res.Name),
			Location:   eval.evalString(res.Location),
			SKU:        eval.evalRawJSON(res.SKU),
			Properties: eval.evalRawJSON(res.Properties),
		}
		*out = append(*out, resolved)
	}
}

type armEvalScope struct {
	params map[string]any
	vars   map[string]any
}

func (s *armEvalScope) evalString(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !isARMExpression(trimmed) {
		return raw
	}
	if val, ok := s.evalExpr(trimmed[1:len(trimmed)-1], 0); ok {
		if str, isStr := val.(string); isStr {
			return str
		}
	}
	return raw
}

func (s *armEvalScope) evalValue(v any, depth int) any {
	if depth > 10 {
		return v
	}
	switch typed := v.(type) {
	case string:
		trimmed := strings.TrimSpace(typed)
		if isARMExpression(trimmed) {
			if resolved, ok := s.evalExpr(trimmed[1:len(trimmed)-1], depth+1); ok {
				return resolved
			}
		}
		return typed
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, item := range typed {
			out[k] = s.evalValue(item, depth+1)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = s.evalValue(item, depth+1)
		}
		return out
	default:
		return v
	}
}

func (s *armEvalScope) evalRawJSON(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return raw
	}
	var parsed any
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return raw
	}
	resolved := s.evalValue(parsed, 0)
	encoded, err := json.Marshal(resolved)
	if err != nil {
		return raw
	}
	return encoded
}

func (s *armEvalScope) evalExpr(expr string, depth int) (any, bool) {
	if depth > 10 {
		return nil, false
	}
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return nil, false
	}

	// Single-quoted ARM string literal.
	if len(expr) >= 2 && expr[0] == '\'' && expr[len(expr)-1] == '\'' {
		return strings.ReplaceAll(expr[1:len(expr)-1], "''", "'"), true
	}

	if strings.EqualFold(expr, "true") {
		return true, true
	}
	if strings.EqualFold(expr, "false") {
		return false, true
	}

	openIdx := strings.IndexByte(expr, '(')
	if openIdx <= 0 || expr[len(expr)-1] != ')' {
		return nil, false
	}
	fnName := strings.ToLower(strings.TrimSpace(expr[:openIdx]))
	args, ok := splitARMArgs(expr[openIdx+1 : len(expr)-1])
	if !ok {
		return nil, false
	}

	switch fnName {
	case "parameters":
		if len(args) != 1 {
			return nil, false
		}
		keyVal, ok := s.evalExpr(args[0], depth+1)
		if !ok {
			return nil, false
		}
		key, isStr := keyVal.(string)
		if !isStr {
			return nil, false
		}
		val, exists := s.params[strings.ToLower(key)]
		if !exists {
			return nil, false
		}
		return s.evalValue(val, depth+1), true

	case "variables":
		if len(args) != 1 {
			return nil, false
		}
		keyVal, ok := s.evalExpr(args[0], depth+1)
		if !ok {
			return nil, false
		}
		key, isStr := keyVal.(string)
		if !isStr {
			return nil, false
		}
		val, exists := s.vars[strings.ToLower(key)]
		if !exists {
			return nil, false
		}
		return s.evalValue(val, depth+1), true

	case "equals":
		if len(args) != 2 {
			return nil, false
		}
		left, okL := s.evalExpr(args[0], depth+1)
		right, okR := s.evalExpr(args[1], depth+1)
		if !okL || !okR {
			return nil, false
		}
		return armValuesEqual(left, right), true

	case "if":
		if len(args) != 3 {
			return nil, false
		}
		condVal, ok := s.evalExpr(args[0], depth+1)
		if !ok {
			return nil, false
		}
		cond, isBool := condVal.(bool)
		if !isBool {
			return nil, false
		}
		if cond {
			return s.evalExpr(args[1], depth+1)
		}
		return s.evalExpr(args[2], depth+1)

	case "not":
		if len(args) != 1 {
			return nil, false
		}
		v, ok := s.evalExpr(args[0], depth+1)
		if !ok {
			return nil, false
		}
		b, isBool := v.(bool)
		if !isBool {
			return nil, false
		}
		return !b, true

	case "tolower":
		if len(args) != 1 {
			return nil, false
		}
		v, ok := s.evalExpr(args[0], depth+1)
		if !ok {
			return nil, false
		}
		str, isStr := v.(string)
		if !isStr {
			return nil, false
		}
		return strings.ToLower(str), true

	case "trim":
		if len(args) != 1 {
			return nil, false
		}
		v, ok := s.evalExpr(args[0], depth+1)
		if !ok {
			return nil, false
		}
		str, isStr := v.(string)
		if !isStr {
			return nil, false
		}
		return strings.TrimSpace(str), true

	default:
		return nil, false
	}
}

func armValuesEqual(a, b any) bool {
	if sa, okA := a.(string); okA {
		if sb, okB := b.(string); okB {
			return strings.EqualFold(sa, sb)
		}
	}
	return a == b
}

func splitARMArgs(raw string) ([]string, bool) {
	if strings.TrimSpace(raw) == "" {
		return nil, true
	}
	var args []string
	depth := 0
	inQuote := false
	start := 0

	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if inQuote {
			if ch == '\'' {
				if i+1 < len(raw) && raw[i+1] == '\'' {
					i++
					continue
				}
				inQuote = false
			}
			continue
		}
		switch ch {
		case '\'':
			inQuote = true
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return nil, false
			}
		case ',':
			if depth == 0 {
				args = append(args, strings.TrimSpace(raw[start:i]))
				start = i + 1
			}
		}
	}
	if inQuote || depth != 0 {
		return nil, false
	}
	args = append(args, strings.TrimSpace(raw[start:]))
	return args, true
}

// mergeFallbackTargets adds ARM-template fallback targets for any target resource type
// that was missing from Bicep snapshot's predicted resources (e.g., short-circuited nested deployments).
func mergeFallbackTargets(primary, fallback []TargetResource) []TargetResource {
	if len(fallback) == 0 {
		return primary
	}
	presentTypes := make(map[string]struct{}, len(primary))
	for _, t := range primary {
		presentTypes[t.ResourceType] = struct{}{}
	}
	var added []TargetResource
	for _, t := range fallback {
		if _, exists := presentTypes[t.ResourceType]; !exists {
			added = append(added, t)
		}
	}
	if len(added) == 0 {
		return primary
	}
	combined := make([]TargetResource, 0, len(primary)+len(added))
	combined = append(combined, primary...)
	combined = append(combined, added...)
	sortTargets(combined)
	return combined
}
