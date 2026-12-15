// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package validation

import (
	"bytes"
	"cmp"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

// ExtractTargetResources filters, normalizes, deduplicates, and deterministically sorts
// predicted ARM resources relevant to Spring Boot provisioning.
func ExtractTargetResources(resources []azdext.PredictedResource, envLocation string) []TargetResource {
	if len(resources) == 0 {
		return nil
	}

	seen := make(map[TargetResource]struct{}, len(resources))
	targets := make([]TargetResource, 0, len(resources))

	for _, res := range resources {
		canonicalType, ok := canonicalTargetResourceType(res.Type)
		if !ok {
			continue
		}

		target := TargetResource{
			ResourceType: canonicalType,
			Name:         strings.TrimSpace(res.Name),
		}

		resolveSubscriptionScope(&target, res.Scope)
		resolveLocation(&target, res.Location, envLocation)
		parseSKU(&target, res.SKU)
		if canonicalType == ResourceTypePostgresFlexibleServer {
			parsePostgresProperties(&target, res.Properties)
		}

		if _, exists := seen[target]; exists {
			continue
		}
		seen[target] = struct{}{}
		targets = append(targets, target)
	}

	sortTargets(targets)
	return targets
}

func resolveSubscriptionScope(target *TargetResource, rawScope string) {
	scope := strings.TrimSpace(rawScope)
	if scope == "" {
		return
	}
	if isARMExpression(scope) {
		target.SubscriptionDynamic = true
		return
	}
	if subID, ok := extractSubscriptionIDFromScope(scope); ok {
		if isARMExpression(subID) {
			target.SubscriptionDynamic = true
			return
		}
		target.SubscriptionID = subID
	}
}

func extractSubscriptionIDFromScope(scope string) (string, bool) {
	lower := strings.ToLower(scope)
	const prefix = "/subscriptions/"
	idx := strings.Index(lower, prefix)
	if idx < 0 {
		return "", false
	}
	rest := scope[idx+len(prefix):]
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", false
	}
	return rest, true
}

func sortTargets(targets []TargetResource) {
	slices.SortFunc(targets, func(a, b TargetResource) int {
		if c := cmp.Compare(a.ResourceType, b.ResourceType); c != 0 {
			return c
		}
		if c := cmp.Compare(strings.ToLower(a.SubscriptionID), strings.ToLower(b.SubscriptionID)); c != 0 {
			return c
		}
		if c := cmp.Compare(NormalizeLocation(a.Location), NormalizeLocation(b.Location)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Location, b.Location); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		if c := cmp.Compare(a.SKUName, b.SKUName); c != 0 {
			return c
		}
		if c := cmp.Compare(a.SKUTier, b.SKUTier); c != 0 {
			return c
		}
		if c := cmp.Compare(a.PostgresVersion, b.PostgresVersion); c != 0 {
			return c
		}
		return cmp.Compare(a.PostgresHAMode, b.PostgresHAMode)
	})
}

func canonicalTargetResourceType(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case strings.ToLower(ResourceTypePostgresFlexibleServer):
		return ResourceTypePostgresFlexibleServer, true
	case strings.ToLower(ResourceTypeManagedEnvironment):
		return ResourceTypeManagedEnvironment, true
	case strings.ToLower(ResourceTypeContainerRegistry):
		return ResourceTypeContainerRegistry, true
	default:
		return "", false
	}
}

func resolveLocation(target *TargetResource, resourceLocation, envLocation string) {
	trimmedResourceLoc := strings.TrimSpace(resourceLocation)
	if trimmedResourceLoc != "" {
		target.LocationExplicit = true
		target.Location = trimmedResourceLoc
		if isARMExpression(trimmedResourceLoc) {
			target.LocationDynamic = true
		}
		return
	}

	trimmedEnvLoc := strings.TrimSpace(envLocation)
	if trimmedEnvLoc != "" {
		target.Location = trimmedEnvLoc
		if isARMExpression(trimmedEnvLoc) {
			target.LocationDynamic = true
		}
		return
	}

	target.LocationDynamic = true
}

func parseSKU(target *TargetResource, raw json.RawMessage) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return
	}

	var expr string
	if json.Unmarshal(trimmed, &expr) == nil {
		expr = strings.TrimSpace(expr)
		if expr != "" {
			if isARMExpression(expr) {
				target.SKUNameDynamic = true
				if target.ResourceType == ResourceTypePostgresFlexibleServer {
					target.SKUTierDynamic = true
				}
			} else {
				target.SKUName = expr
			}
		}
		return
	}

	var skuObj struct {
		Name json.RawMessage `json:"name"`
		Tier json.RawMessage `json:"tier"`
	}
	if json.Unmarshal(trimmed, &skuObj) != nil {
		return
	}

	target.SKUName, target.SKUNameDynamic = parseStringOrDynamic(skuObj.Name)
	target.SKUTier, target.SKUTierDynamic = parseStringOrDynamic(skuObj.Tier)
}

func parsePostgresProperties(target *TargetResource, raw json.RawMessage) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return
	}

	var expr string
	if json.Unmarshal(trimmed, &expr) == nil {
		if isARMExpression(strings.TrimSpace(expr)) {
			target.PostgresVersionDynamic = true
			target.PostgresHAModeDynamic = true
		}
		return
	}

	var props struct {
		Version          json.RawMessage `json:"version"`
		HighAvailability json.RawMessage `json:"highAvailability"`
	}
	if json.Unmarshal(trimmed, &props) != nil {
		return
	}

	target.PostgresVersion, target.PostgresVersionDynamic = parseStringOrNumberOrDynamic(props.Version)

	haTrimmed := bytes.TrimSpace(props.HighAvailability)
	if len(haTrimmed) == 0 || bytes.Equal(haTrimmed, []byte("null")) {
		return
	}

	var haExpr string
	if json.Unmarshal(haTrimmed, &haExpr) == nil {
		if isARMExpression(strings.TrimSpace(haExpr)) {
			target.PostgresHAModeDynamic = true
		}
		return
	}

	var haObj struct {
		Mode json.RawMessage `json:"mode"`
	}
	if json.Unmarshal(haTrimmed, &haObj) != nil {
		return
	}
	target.PostgresHAMode, target.PostgresHAModeDynamic = parseStringOrDynamic(haObj.Mode)
}

func parseStringOrDynamic(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}

	var value string
	if json.Unmarshal(trimmed, &value) != nil {
		return "", true
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", false
	}
	if isARMExpression(value) {
		return value, true
	}
	return value, false
}

func parseStringOrNumberOrDynamic(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}

	var strVal string
	if json.Unmarshal(trimmed, &strVal) == nil {
		strVal = strings.TrimSpace(strVal)
		if strVal == "" {
			return "", false
		}
		if isARMExpression(strVal) {
			return strVal, true
		}
		return strVal, false
	}

	var numVal json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if dec.Decode(&numVal) == nil {
		if i, err := numVal.Int64(); err == nil {
			return strconv.FormatInt(i, 10), false
		}
		return strings.TrimSpace(numVal.String()), false
	}

	return "", true
}

// isARMExpression reports whether s is an unresolved ARM template expression such as "[parameters('sku')]".
// Escaped literal brackets ("[[...]") are not ARM expressions.
func isARMExpression(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 2 || trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return false
	}
	return !strings.HasPrefix(trimmed, "[[")
}
