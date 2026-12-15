// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package validation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

type armTemplateDoc struct {
	Parameters map[string]armParamDef `json:"parameters"`
	Variables  map[string]any         `json:"variables"`
	Resources  armResourceList        `json:"resources"`
}

// armResourceList decodes both ARM languageVersion 1.0 (JSON array) and
// languageVersion 2.0 (JSON object keyed by symbolic name) resource blocks.
type armResourceList []armTemplateResource

func (r *armResourceList) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*r = nil
		return nil
	}

	var arr []armTemplateResource
	if err := json.Unmarshal(trimmed, &arr); err == nil {
		*r = arr
		return nil
	}

	var obj map[string]armTemplateResource
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		keys := slices.Sorted(maps.Keys(obj))
		resources := make([]armTemplateResource, 0, len(keys))
		for _, k := range keys {
			resources = append(resources, obj[k])
		}
		*r = resources
		return nil
	}

	return fmt.Errorf("ARM resources must be a JSON array or object")
}

type armParamDef struct {
	DefaultValue any `json:"defaultValue"`
}

type armCopyBlock struct {
	Name  string          `json:"name"`
	Count json.RawMessage `json:"count"`
}

type armTemplateResource struct {
	Type           string          `json:"type"`
	APIVersion     string          `json:"apiVersion"`
	Name           string          `json:"name"`
	Location       string          `json:"location"`
	Scope          string          `json:"scope"`
	SubscriptionID string          `json:"subscriptionId"`
	Existing       bool            `json:"existing"`
	Condition      json.RawMessage `json:"condition"`
	Copy           *armCopyBlock   `json:"copy"`
	SKU            json.RawMessage `json:"sku"`
	Properties     json.RawMessage `json:"properties"`
}

type armNestedDeploymentProps struct {
	Parameters map[string]armParamValue `json:"parameters"`
	Template   *armTemplateDoc          `json:"template"`
}

type armParamValue struct {
	Value any `json:"value"`
}

type armScopeValue struct {
	val      any
	resolved bool
}

type armExtractedResource struct {
	predicted           azdext.PredictedResource
	subscriptionID      string
	subscriptionDynamic bool
	eligibilityDynamic  bool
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
	var extracted []armExtractedResource
	collectARMResources(&doc, resolvedParams, "", false, false, &extracted, 0)
	if len(extracted) == 0 {
		return nil
	}

	seen := make(map[TargetResource]struct{}, len(extracted))
	targets := make([]TargetResource, 0, len(extracted))
	for _, item := range extracted {
		parsed := ExtractTargetResources([]azdext.PredictedResource{item.predicted}, envLocation)
		for _, target := range parsed {
			if item.subscriptionDynamic {
				target.SubscriptionDynamic = true
			} else if target.SubscriptionID == "" && item.subscriptionID != "" {
				target.SubscriptionID = item.subscriptionID
			}
			if item.eligibilityDynamic {
				target.EligibilityDynamic = true
			}
			if _, exists := seen[target]; exists {
				continue
			}
			seen[target] = struct{}{}
			targets = append(targets, target)
		}
	}

	sortTargets(targets)
	return targets
}

func parseARMParameters(raw []byte) map[string]armScopeValue {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}

	var wrapper struct {
		Parameters map[string]armParamValue `json:"parameters"`
	}
	if json.Unmarshal(trimmed, &wrapper) == nil && len(wrapper.Parameters) > 0 {
		out := make(map[string]armScopeValue, len(wrapper.Parameters))
		for k, v := range wrapper.Parameters {
			out[strings.ToLower(k)] = armScopeValue{val: v.Value, resolved: !containsUnresolvedExpr(v.Value)}
		}
		return out
	}

	var flat map[string]armParamValue
	if json.Unmarshal(trimmed, &flat) == nil && len(flat) > 0 {
		out := make(map[string]armScopeValue, len(flat))
		for k, v := range flat {
			out[strings.ToLower(k)] = armScopeValue{val: v.Value, resolved: !containsUnresolvedExpr(v.Value)}
		}
		return out
	}

	return nil
}

func containsUnresolvedExpr(v any) bool {
	switch typed := v.(type) {
	case string:
		return isARMExpression(typed)
	case []any:
		return slices.ContainsFunc(typed, containsUnresolvedExpr)
	case map[string]any:
		for _, item := range typed {
			if containsUnresolvedExpr(item) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

type eligibilityState int

const (
	eligibilityActive eligibilityState = iota
	eligibilityInactive
	eligibilityUnresolved
)

func collectARMResources(
	doc *armTemplateDoc,
	providedParams map[string]armScopeValue,
	parentSubID string,
	parentSubDynamic bool,
	parentEligibilityDynamic bool,
	out *[]armExtractedResource,
	depth int,
) {
	if doc == nil || depth > 8 {
		return
	}

	scopeParams := make(map[string]armScopeValue, len(doc.Parameters)+len(providedParams))
	for k, def := range doc.Parameters {
		if def.DefaultValue != nil {
			scopeParams[strings.ToLower(k)] = armScopeValue{
				val:      def.DefaultValue,
				resolved: !containsUnresolvedExpr(def.DefaultValue),
			}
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
		if res.Existing {
			continue
		}

		eligibility := evaluateResourceEligibility(eval, res.Condition, res.Copy)
		if eligibility == eligibilityInactive {
			continue
		}
		resEligibilityDynamic := parentEligibilityDynamic || eligibility == eligibilityUnresolved

		resSubID := parentSubID
		resSubDynamic := parentSubDynamic
		if strings.TrimSpace(res.SubscriptionID) != "" {
			if val, ok := eval.evalString(res.SubscriptionID); ok && strings.TrimSpace(val) != "" {
				resSubID = strings.TrimSpace(val)
				resSubDynamic = false
			} else {
				resSubDynamic = true
			}
		}

		if strings.EqualFold(strings.TrimSpace(res.Type), "Microsoft.Resources/deployments") {
			var nested armNestedDeploymentProps
			if json.Unmarshal(res.Properties, &nested) == nil && nested.Template != nil {
				childParams := make(map[string]armScopeValue, len(nested.Parameters))
				for k, pv := range nested.Parameters {
					val, resolved := eval.evalValue(pv.Value, 0)
					childParams[strings.ToLower(k)] = armScopeValue{val: val, resolved: resolved}
				}
				collectARMResources(
					nested.Template,
					childParams,
					resSubID,
					resSubDynamic,
					resEligibilityDynamic,
					out,
					depth+1,
				)
			}
			continue
		}

		if _, ok := canonicalTargetResourceType(res.Type); !ok {
			continue
		}

		nameStr, _ := eval.evalString(res.Name)
		locStr, _ := eval.evalString(res.Location)
		scopeStr, _ := eval.evalString(res.Scope)

		resolved := azdext.PredictedResource{
			Type:       res.Type,
			APIVersion: res.APIVersion,
			Name:       nameStr,
			Location:   locStr,
			Scope:      scopeStr,
			SKU:        eval.evalRawJSON(res.SKU),
			Properties: eval.evalRawJSON(res.Properties),
		}
		*out = append(*out, armExtractedResource{
			predicted:           resolved,
			subscriptionID:      resSubID,
			subscriptionDynamic: resSubDynamic,
			eligibilityDynamic:  resEligibilityDynamic,
		})
	}
}

func evaluateResourceEligibility(
	eval *armEvalScope,
	conditionRaw json.RawMessage,
	copyBlock *armCopyBlock,
) eligibilityState {
	state := eligibilityActive

	condTrimmed := bytes.TrimSpace(conditionRaw)
	if len(condTrimmed) > 0 && !bytes.Equal(condTrimmed, []byte("null")) {
		var parsed any
		if err := json.Unmarshal(condTrimmed, &parsed); err != nil {
			state = eligibilityUnresolved
		} else {
			val, resolved := eval.evalValue(parsed, 0)
			if !resolved {
				state = eligibilityUnresolved
			} else if b, ok := val.(bool); ok {
				if !b {
					return eligibilityInactive
				}
			} else {
				state = eligibilityUnresolved
			}
		}
	}

	if copyBlock != nil {
		countTrimmed := bytes.TrimSpace(copyBlock.Count)
		if len(countTrimmed) > 0 && !bytes.Equal(countTrimmed, []byte("null")) {
			var parsed any
			if err := json.Unmarshal(countTrimmed, &parsed); err != nil {
				state = eligibilityUnresolved
			} else {
				val, resolved := eval.evalValue(parsed, 0)
				if !resolved {
					state = eligibilityUnresolved
				} else if num, ok := asFloat64(val); ok {
					if num <= 0 {
						return eligibilityInactive
					}
				} else {
					state = eligibilityUnresolved
				}
			}
		}
	}

	return state
}

type armEvalScope struct {
	params map[string]armScopeValue
	vars   map[string]any
}

func (s *armEvalScope) evalString(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if !isARMExpression(trimmed) {
		return raw, true
	}
	if val, ok := s.evalExpr(trimmed[1:len(trimmed)-1], 0); ok {
		if str, isStr := val.(string); isStr {
			return str, true
		}
	}
	return raw, false
}

func (s *armEvalScope) evalValue(v any, depth int) (any, bool) {
	if depth > 10 {
		return v, false
	}
	switch typed := v.(type) {
	case string:
		trimmed := strings.TrimSpace(typed)
		if isARMExpression(trimmed) {
			if resolved, ok := s.evalExpr(trimmed[1:len(trimmed)-1], depth+1); ok {
				return resolved, true
			}
			return typed, false
		}
		return typed, true
	case map[string]any:
		out := make(map[string]any, len(typed))
		allResolved := true
		for k, item := range typed {
			rv, ok := s.evalValue(item, depth+1)
			out[k] = rv
			if !ok {
				allResolved = false
			}
		}
		return out, allResolved
	case []any:
		out := make([]any, len(typed))
		allResolved := true
		for i, item := range typed {
			rv, ok := s.evalValue(item, depth+1)
			out[i] = rv
			if !ok {
				allResolved = false
			}
		}
		return out, allResolved
	default:
		return v, true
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
	resolved, _ := s.evalValue(parsed, 0)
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
		entry, exists := s.params[strings.ToLower(key)]
		if !exists || !entry.resolved {
			return nil, false
		}
		return s.evalValue(entry.val, depth+1)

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
		return s.evalValue(val, depth+1)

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

// armValuesEqual performs panic-safe, case-sensitive ARM structural equality across scalars, slices, and maps.
func armValuesEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if fa, okA := asFloat64(a); okA {
		fb, okB := asFloat64(b)
		return okB && fa == fb
	}
	switch va := a.(type) {
	case string:
		vb, ok := b.(string)
		return ok && va == vb
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !armValuesEqual(va[i], vb[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, elemA := range va {
			elemB, exists := vb[k]
			if !exists || !armValuesEqual(elemA, elemB) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func asFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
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

type targetInstanceKey struct {
	resourceType   string
	subscriptionID string
	name           string
}

type targetBucketKey struct {
	resourceType   string
	subscriptionID string
	location       string
}

// mergeFallbackTargets adds ARM-template fallback targets for resource instances not
// already present in Bicep snapshot's predicted resources. Concrete-named instances are
// matched by (ResourceType, SubscriptionID, Name); dynamic-named fallback instances are
// matched against remaining unmatched snapshot instances in the same (ResourceType,
// SubscriptionID, Location) bucket so mixed partial snapshots neither drop missing
// instances nor duplicate already-predicted ones.
func mergeFallbackTargets(primary, fallback []TargetResource) []TargetResource {
	if len(fallback) == 0 {
		return primary
	}

	primaryByName := make(map[targetInstanceKey]int, len(primary))
	primaryBucketRemaining := make(map[targetBucketKey]int, len(primary))
	for i, t := range primary {
		subKey := strings.ToLower(t.SubscriptionID)
		if t.Name != "" && !isARMExpression(t.Name) {
			primaryByName[targetInstanceKey{
				resourceType:   t.ResourceType,
				subscriptionID: subKey,
				name:           strings.ToLower(t.Name),
			}] = i
		}
		primaryBucketRemaining[targetBucketKey{
			resourceType:   t.ResourceType,
			subscriptionID: subKey,
			location:       NormalizeLocation(t.Location),
		}]++
	}

	var added []TargetResource
	var dynamicFallback []TargetResource

	for _, fb := range fallback {
		subKey := strings.ToLower(fb.SubscriptionID)
		if fb.Name != "" && !isARMExpression(fb.Name) {
			instKey := targetInstanceKey{
				resourceType:   fb.ResourceType,
				subscriptionID: subKey,
				name:           strings.ToLower(fb.Name),
			}
			if idx, matched := primaryByName[instKey]; matched {
				p := primary[idx]
				primaryBucketRemaining[targetBucketKey{
					resourceType:   p.ResourceType,
					subscriptionID: strings.ToLower(p.SubscriptionID),
					location:       NormalizeLocation(p.Location),
				}]--
				continue
			}
			added = append(added, fb)
			continue
		}
		dynamicFallback = append(dynamicFallback, fb)
	}

	for _, fb := range dynamicFallback {
		bucket := targetBucketKey{
			resourceType:   fb.ResourceType,
			subscriptionID: strings.ToLower(fb.SubscriptionID),
			location:       NormalizeLocation(fb.Location),
		}
		if primaryBucketRemaining[bucket] > 0 {
			primaryBucketRemaining[bucket]--
			continue
		}
		added = append(added, fb)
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
