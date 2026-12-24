// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package validation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

type armTemplateDoc struct {
	LanguageVersion string                 `json:"languageVersion"`
	Parameters      map[string]armParamDef `json:"parameters"`
	Variables       map[string]any         `json:"variables"`
	Resources       armResourceList        `json:"resources"`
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
	ResourceGroup  string          `json:"resourceGroup"`
	Existing       bool            `json:"existing"`
	Condition      json.RawMessage `json:"condition"`
	Copy           *armCopyBlock   `json:"copy"`
	SKU            json.RawMessage `json:"sku"`
	Properties     json.RawMessage `json:"properties"`
}

type armExpressionEvalOptions struct {
	Scope string `json:"scope"`
}

type armNestedDeploymentProps struct {
	ExpressionEvaluationOptions *armExpressionEvalOptions `json:"expressionEvaluationOptions"`
	Parameters                  map[string]armParamValue  `json:"parameters"`
	Template                    *armTemplateDoc           `json:"template"`
}

type armParamValue struct {
	Value     any             `json:"value"`
	Reference json.RawMessage `json:"reference"`
}

type armScopeValue struct {
	val      any
	resolved bool
}

type armExtractedResource struct {
	predicted             azdext.PredictedResource
	subscriptionID        string
	subscriptionDynamic   bool
	resourceGroup         string
	resourceGroupDynamic  bool
	eligibilityDynamic    bool
	deploymentNameDynamic bool
	fromShortCircuited    bool
}

type snapshotDiagnosticDoc struct {
	PredictedResources []json.RawMessage `json:"predictedResources"`
	Diagnostics        []json.RawMessage `json:"diagnostics"`
}

func extractShortCircuitedMessage(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", false
	}

	// Bicep v0.49.2 emits snapshot diagnostics as plain strings, e.g.:
	// "Warning NestedDeploymentShortCircuited: The nested deployment '.../deployments/database' ..."
	var msg string
	if json.Unmarshal(trimmed, &msg) == nil {
		if strings.Contains(strings.ToLower(msg), strings.ToLower("NestedDeploymentShortCircuited")) {
			return msg, true
		}
		return "", false
	}

	var obj struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(trimmed, &obj) == nil {
		if strings.EqualFold(strings.TrimSpace(obj.Code), "NestedDeploymentShortCircuited") {
			return obj.Message, true
		}
	}
	return "", false
}

type shortCircuitedDeployment struct {
	subscriptionID string
	resourceGroup  string
	name           string
}

func parseShortCircuitedDeployments(rawSnapshot []byte) (hasSnapshot bool, shortCircuited []shortCircuitedDeployment) {
	trimmed := bytes.TrimSpace(rawSnapshot)
	if len(trimmed) == 0 {
		return false, nil
	}
	var doc snapshotDiagnosticDoc
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return false, nil
	}
	if len(doc.PredictedResources) == 0 && len(doc.Diagnostics) == 0 {
		return false, nil
	}
	const marker = "/providers/microsoft.resources/deployments/"
	for _, rawDiag := range doc.Diagnostics {
		msg, ok := extractShortCircuitedMessage(rawDiag)
		if !ok {
			continue
		}
		lower := strings.ToLower(msg)
		idx := strings.Index(lower, marker)
		if idx < 0 {
			continue
		}
		// Slice normalized text so Unicode case folding cannot shift byte offsets.
		start := strings.LastIndex(lower[:idx], "/subscriptions/")
		if start < 0 {
			start = idx
		}
		rest := lower[start:]
		end := strings.IndexAny(rest, "'\" ,;)")
		if end >= 0 {
			rest = rest[:end]
		}
		fullID := strings.TrimSpace(rest)
		_, after, found := strings.Cut(fullID, marker)
		if !found {
			continue
		}
		name := strings.TrimSpace(after)
		if name == "" {
			continue
		}
		subID, _ := extractSubscriptionIDFromScope(fullID)
		rg, _ := extractResourceGroupFromScope(fullID)
		shortCircuited = append(shortCircuited, shortCircuitedDeployment{
			subscriptionID: strings.TrimSpace(subID),
			resourceGroup:  strings.TrimSpace(rg),
			name:           name,
		})
	}
	return true, shortCircuited
}

func matchesShortCircuitedDeployment(
	entries []shortCircuitedDeployment,
	subID string,
	subDynamic bool,
	rootSubID string,
	rg string,
	rgDynamic bool,
	depName string,
) (exactMatch bool, uncertainMatch bool) {
	normName := strings.ToLower(strings.TrimSpace(depName))
	if normName == "" {
		return false, false
	}
	effSub := effectiveSubKey(subID, rootSubID)
	normRG := strings.ToLower(strings.TrimSpace(rg))

	for _, entry := range entries {
		if entry.name != normName {
			continue
		}
		if subDynamic {
			uncertainMatch = true
			continue
		}
		if entry.subscriptionID != "" && effSub != "" && entry.subscriptionID != effSub {
			continue
		}
		if rgDynamic {
			uncertainMatch = true
			continue
		}
		if entry.resourceGroup != "" && normRG != "" && entry.resourceGroup != normRG {
			continue
		}
		if entry.resourceGroup != "" && normRG == "" {
			// Subscription-scoped or inherited deployment with no resolved RG cannot prove exact RG match.
			uncertainMatch = true
			continue
		}
		return true, false
	}
	return false, uncertainMatch
}

// extractResourcesFromARMTemplate extracts target resources from a compiled ARM template
// (including nested Microsoft.Resources/deployments) using resolved ARM parameters.
func extractResourcesFromARMTemplate(
	armTemplateJSON []byte,
	armParamsJSON []byte,
	envLocation string,
) []TargetResource {
	return extractResourcesFromARMTemplateForSnapshot(armTemplateJSON, armParamsJSON, envLocation, nil, "", "")
}

func extractResourcesFromARMTemplateForSnapshot(
	armTemplateJSON []byte,
	armParamsJSON []byte,
	envLocation string,
	rawSnapshot []byte,
	rootSubscriptionID string,
	rootResourceGroup string,
) []TargetResource {
	if len(bytes.TrimSpace(armTemplateJSON)) == 0 {
		return nil
	}

	hasSnapshot, shortCircuited := parseShortCircuitedDeployments(rawSnapshot)
	if hasSnapshot && len(shortCircuited) == 0 {
		// Bicep snapshot expanded the full template without short-circuiting any nested deployment.
		return nil
	}

	var doc armTemplateDoc
	if err := json.Unmarshal(armTemplateJSON, &doc); err != nil {
		return nil
	}

	resolvedParams := parseARMParameters(armParamsJSON)
	var extracted []armExtractedResource
	collectARMResources(
		&doc,
		resolvedParams,
		nil,
		armTraversalContext{
			rootSubscriptionID:   rootSubscriptionID,
			resourceGroup:        strings.TrimSpace(rootResourceGroup),
			filterShortCircuited: hasSnapshot,
			shortCircuited:       shortCircuited,
		},
		&extracted,
		0,
	)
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
			if item.resourceGroupDynamic {
				target.ResourceGroupDynamic = true
			} else if target.ResourceGroup == "" && item.resourceGroup != "" {
				target.ResourceGroup = item.resourceGroup
			}
			if item.eligibilityDynamic {
				target.EligibilityDynamic = true
			}
			if item.deploymentNameDynamic {
				target.DeploymentNameDynamic = true
			}
			target.fromShortCircuited = item.fromShortCircuited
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

func isResolvedParamValue(v armParamValue) bool {
	if v.Value == nil {
		return false
	}
	if len(bytes.TrimSpace(v.Reference)) > 0 && !bytes.Equal(bytes.TrimSpace(v.Reference), []byte("null")) {
		return false
	}
	return !containsUnresolvedExpr(v.Value)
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
			out[strings.ToLower(k)] = armScopeValue{val: v.Value, resolved: isResolvedParamValue(v)}
		}
		return out
	}

	var flat map[string]armParamValue
	if json.Unmarshal(trimmed, &flat) == nil && len(flat) > 0 {
		out := make(map[string]armScopeValue, len(flat))
		for k, v := range flat {
			out[strings.ToLower(k)] = armScopeValue{val: v.Value, resolved: isResolvedParamValue(v)}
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

type armTraversalContext struct {
	rootSubscriptionID     string
	subscriptionID         string
	subscriptionDynamic    bool
	resourceGroup          string
	resourceGroupDynamic   bool
	eligibilityDynamic     bool
	deploymentNameDynamic  bool
	filterShortCircuited   bool
	shortCircuited         []shortCircuitedDeployment
	insideShortCircuited   bool
	fromComputedDeployment bool
}

func usesOuterEvaluationScope(parentLanguageVersion string, nested *armNestedDeploymentProps) bool {
	if nested == nil {
		return false
	}
	if nested.ExpressionEvaluationOptions != nil {
		scope := strings.TrimSpace(nested.ExpressionEvaluationOptions.Scope)
		if strings.EqualFold(scope, "outer") {
			return true
		}
		if strings.EqualFold(scope, "inner") {
			return false
		}
	}
	// Per ARM specification, omitted expressionEvaluationOptions.scope defaults to "inner"
	// when the containing template uses languageVersion 2.0, and "outer" for languageVersion 1.0.
	return strings.TrimSpace(parentLanguageVersion) != "2.0"
}

func collectARMResources(
	doc *armTemplateDoc,
	providedParams map[string]armScopeValue,
	outerEval *armEvalScope,
	traverseCtx armTraversalContext,
	out *[]armExtractedResource,
	depth int,
) {
	if doc == nil || depth > 8 {
		return
	}

	eval := outerEval
	if eval == nil {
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

		eval = &armEvalScope{params: scopeParams, vars: scopeVars}
	}

	for _, res := range doc.Resources {
		if res.Existing {
			continue
		}

		eligibility := evaluateResourceEligibility(eval, res.Condition, res.Copy)
		if eligibility == eligibilityInactive {
			continue
		}

		childCtx := traverseCtx
		childCtx.eligibilityDynamic = traverseCtx.eligibilityDynamic || eligibility == eligibilityUnresolved

		if strings.TrimSpace(res.SubscriptionID) != "" {
			if val, ok := eval.evalString(res.SubscriptionID); ok && strings.TrimSpace(val) != "" {
				childCtx.subscriptionID = strings.TrimSpace(val)
				childCtx.subscriptionDynamic = false
			} else {
				childCtx.subscriptionDynamic = true
			}
		}

		if strings.TrimSpace(res.ResourceGroup) != "" {
			if val, ok := eval.evalString(res.ResourceGroup); ok && strings.TrimSpace(val) != "" {
				childCtx.resourceGroup = strings.TrimSpace(val)
				childCtx.resourceGroupDynamic = false
			} else {
				childCtx.resourceGroupDynamic = true
			}
		}

		if strings.EqualFold(strings.TrimSpace(res.Type), "Microsoft.Resources/deployments") {
			var nested armNestedDeploymentProps
			if json.Unmarshal(res.Properties, &nested) == nil && nested.Template != nil {
				if childCtx.filterShortCircuited && !childCtx.insideShortCircuited {
					depName, ok := eval.evalString(res.Name)
					if ok {
						exact, uncertain := matchesShortCircuitedDeployment(
							childCtx.shortCircuited,
							childCtx.subscriptionID,
							childCtx.subscriptionDynamic,
							childCtx.rootSubscriptionID,
							childCtx.resourceGroup,
							childCtx.resourceGroupDynamic,
							depName,
						)
						if exact {
							childCtx.insideShortCircuited = true
							childCtx.deploymentNameDynamic = false
							childCtx.fromComputedDeployment = false
						} else if uncertain {
							childCtx.fromComputedDeployment = true
							childCtx.deploymentNameDynamic = true
						}
					} else {
						// Computed deployment name could not be matched against snapshot diagnostics;
						// collect conservatively without bypassing snapshot deduplication.
						childCtx.fromComputedDeployment = true
						childCtx.deploymentNameDynamic = true
					}
				}
				if usesOuterEvaluationScope(doc.LanguageVersion, &nested) {
					collectARMResources(nested.Template, nil, eval, childCtx, out, depth+1)
				} else {
					childParams := make(map[string]armScopeValue, len(nested.Parameters))
					for k, pv := range nested.Parameters {
						val, resolved := eval.evalValue(pv.Value, 0)
						if pv.Value == nil ||
							(len(bytes.TrimSpace(pv.Reference)) > 0 &&
								!bytes.Equal(bytes.TrimSpace(pv.Reference), []byte("null"))) {
							resolved = false
						}
						childParams[strings.ToLower(k)] = armScopeValue{val: val, resolved: resolved}
					}
					collectARMResources(nested.Template, childParams, nil, childCtx, out, depth+1)
				}
			}
			continue
		}

		if childCtx.filterShortCircuited && !childCtx.insideShortCircuited && !childCtx.fromComputedDeployment {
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
			predicted:             resolved,
			subscriptionID:        childCtx.subscriptionID,
			subscriptionDynamic:   childCtx.subscriptionDynamic,
			resourceGroup:         childCtx.resourceGroup,
			resourceGroupDynamic:  childCtx.resourceGroupDynamic,
			eligibilityDynamic:    childCtx.eligibilityDynamic,
			deploymentNameDynamic: childCtx.deploymentNameDynamic,
			fromShortCircuited:    childCtx.insideShortCircuited,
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

	case "format":
		if len(args) < 1 {
			return nil, false
		}
		fmtVal, ok := s.evalExpr(args[0], depth+1)
		if !ok {
			return nil, false
		}
		tmpl, isStr := fmtVal.(string)
		if !isStr {
			return nil, false
		}
		evalArgs := make([]any, 0, len(args)-1)
		for i := 1; i < len(args); i++ {
			argVal, ok := s.evalExpr(args[i], depth+1)
			if !ok {
				return nil, false
			}
			evalArgs = append(evalArgs, argVal)
		}
		return evalARMFormat(tmpl, evalArgs)

	default:
		return nil, false
	}
}

// evalARMFormat evaluates simple {N} placeholders and {{ / }} escapes, returning false
// for unsupported composite format items (e.g. {0:D1}, alignment specifiers) or malformed braces.
func evalARMFormat(tmpl string, args []any) (string, bool) {
	var b strings.Builder
	b.Grow(len(tmpl))
	for i := 0; i < len(tmpl); i++ {
		switch tmpl[i] {
		case '{':
			if i+1 < len(tmpl) && tmpl[i+1] == '{' {
				b.WriteByte('{')
				i++
				continue
			}
			closeIdx := strings.IndexByte(tmpl[i+1:], '}')
			if closeIdx < 0 {
				return "", false
			}
			token := tmpl[i+1 : i+1+closeIdx]
			if len(token) == 0 {
				return "", false
			}
			for j := 0; j < len(token); j++ {
				if token[j] < '0' || token[j] > '9' {
					// Composite format specifier (e.g. ":D1", ",4") or invalid index -> leave unresolved.
					return "", false
				}
			}
			idx, err := strconv.Atoi(token)
			if err != nil || idx < 0 || idx >= len(args) {
				return "", false
			}
			b.WriteString(fmt.Sprint(args[idx]))
			i += closeIdx + 1
		case '}':
			if i+1 < len(tmpl) && tmpl[i+1] == '}' {
				b.WriteByte('}')
				i++
				continue
			}
			return "", false
		default:
			b.WriteByte(tmpl[i])
		}
	}
	return b.String(), true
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
	resourceGroup  string
	name           string
}

type targetNameKey struct {
	resourceType   string
	subscriptionID string
	name           string
}

type targetScopeKey struct {
	resourceType   string
	subscriptionID string
	resourceGroup  string
}

func effectiveSubKey(subID, rootSubID string) string {
	if trimmed := strings.TrimSpace(subID); trimmed != "" {
		return strings.ToLower(trimmed)
	}
	return strings.ToLower(strings.TrimSpace(rootSubID))
}

// mergeFallbackTargets adds ARM-template fallback targets for resource instances not
// already present in Bicep snapshot's predicted resources. Concrete-named instances are
// matched by (ResourceType, SubscriptionID, ResourceGroup, Name), or by
// (ResourceType, SubscriptionID, Name) when the fallback resource has an omitted or
// unresolved resource group. Dynamically-named fallback instances are preserved when
// proven short-circuited or from an unmatched computed-name deployment.
func mergeFallbackTargets(primary, fallback []TargetResource, rootSubscriptionID string) []TargetResource {
	if len(fallback) == 0 {
		return primary
	}

	primaryByInstance := make(map[targetInstanceKey]struct{}, len(primary))
	primaryByName := make(map[targetNameKey]struct{}, len(primary))
	primaryByScope := make(map[targetScopeKey]struct{}, len(primary))
	for _, t := range primary {
		subKey := effectiveSubKey(t.SubscriptionID, rootSubscriptionID)
		rgKey := strings.ToLower(t.ResourceGroup)
		if t.Name != "" && !isARMExpression(t.Name) {
			nameKey := strings.ToLower(t.Name)
			primaryByInstance[targetInstanceKey{
				resourceType:   t.ResourceType,
				subscriptionID: subKey,
				resourceGroup:  rgKey,
				name:           nameKey,
			}] = struct{}{}
			primaryByName[targetNameKey{
				resourceType:   t.ResourceType,
				subscriptionID: subKey,
				name:           nameKey,
			}] = struct{}{}
		}
		primaryByScope[targetScopeKey{
			resourceType:   t.ResourceType,
			subscriptionID: subKey,
			resourceGroup:  rgKey,
		}] = struct{}{}
	}

	var added []TargetResource
	for _, fb := range fallback {
		if fb.fromShortCircuited {
			added = append(added, fb)
			continue
		}

		subKey := effectiveSubKey(fb.SubscriptionID, rootSubscriptionID)
		rgKey := strings.ToLower(fb.ResourceGroup)
		if fb.Name != "" && !isARMExpression(fb.Name) {
			nameKey := strings.ToLower(fb.Name)
			instKey := targetInstanceKey{
				resourceType:   fb.ResourceType,
				subscriptionID: subKey,
				resourceGroup:  rgKey,
				name:           nameKey,
			}
			if _, matched := primaryByInstance[instKey]; matched {
				continue
			}
			if fb.ResourceGroup == "" || fb.ResourceGroupDynamic {
				if _, matched := primaryByName[targetNameKey{
					resourceType:   fb.ResourceType,
					subscriptionID: subKey,
					name:           nameKey,
				}]; matched {
					continue
				}
			}
			added = append(added, fb)
			continue
		}

		if fb.DeploymentNameDynamic {
			added = append(added, fb)
			continue
		}

		scopeKey := targetScopeKey{
			resourceType:   fb.ResourceType,
			subscriptionID: subKey,
			resourceGroup:  rgKey,
		}
		if _, existsInScope := primaryByScope[scopeKey]; existsInScope {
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
