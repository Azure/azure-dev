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

// snapshotPredictedResource mirrors azdext.PredictedResource while preserving the resolved ARM
// resource ID ("id") emitted by Bicep snapshot so subscription and resource group scope are retained.
type snapshotPredictedResource struct {
	ID         string          `json:"id,omitempty"`
	Type       string          `json:"type"`
	APIVersion string          `json:"apiVersion"`
	Name       string          `json:"name"`
	Location   string          `json:"location,omitempty"`
	Scope      string          `json:"scope,omitempty"`
	SKU        json.RawMessage `json:"sku,omitempty"`
	Properties json.RawMessage `json:"properties,omitempty"`
}

func extractTargetResourcesFromRawPredicted(raw []byte, envLocation string) ([]TargetResource, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var resources []snapshotPredictedResource
	if err := json.Unmarshal(trimmed, &resources); err != nil {
		return nil, err
	}
	return extractSnapshotTargets(resources, envLocation), nil
}

// ExtractTargetResources filters, normalizes, deduplicates, and deterministically sorts
// predicted ARM resources relevant to Spring Boot provisioning.
func ExtractTargetResources(resources []azdext.PredictedResource, envLocation string) []TargetResource {
	if len(resources) == 0 {
		return nil
	}
	converted := make([]snapshotPredictedResource, 0, len(resources))
	for _, res := range resources {
		converted = append(converted, snapshotPredictedResource{
			Type:       res.Type,
			APIVersion: res.APIVersion,
			Name:       res.Name,
			Location:   res.Location,
			Scope:      res.Scope,
			SKU:        res.SKU,
			Properties: res.Properties,
		})
	}
	return extractSnapshotTargets(converted, envLocation)
}

func extractSnapshotTargets(resources []snapshotPredictedResource, envLocation string) []TargetResource {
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

		resolveResourceScope(&target, res.ID, res.Scope)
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

func resolveResourceScope(target *TargetResource, rawID, rawScope string) {
	if id := strings.TrimSpace(rawID); id != "" {
		if subID, ok := extractSubscriptionIDFromScope(id); ok {
			if isARMExpression(subID) {
				target.SubscriptionDynamic = true
			} else {
				target.SubscriptionID = subID
			}
		}
		if rg, ok := extractResourceGroupFromScope(id); ok {
			if isARMExpression(rg) {
				target.ResourceGroupDynamic = true
			} else {
				target.ResourceGroup = rg
			}
		}
	}

	scope := strings.TrimSpace(rawScope)
	if scope == "" {
		return
	}
	if isARMExpression(scope) {
		if target.SubscriptionID == "" {
			target.SubscriptionDynamic = true
		}
		if target.ResourceGroup == "" {
			target.ResourceGroupDynamic = true
		}
		return
	}
	if target.SubscriptionID == "" {
		if subID, ok := extractSubscriptionIDFromScope(scope); ok {
			if isARMExpression(subID) {
				target.SubscriptionDynamic = true
			} else {
				target.SubscriptionID = subID
			}
		}
	}
	if target.ResourceGroup == "" {
		if rg, ok := extractResourceGroupFromScope(scope); ok {
			if isARMExpression(rg) {
				target.ResourceGroupDynamic = true
			} else {
				target.ResourceGroup = rg
			}
		}
	}
}

func extractSubscriptionIDFromScope(scope string) (string, bool) {
	return extractScopeSegment(scope, "/subscriptions/")
}

func extractResourceGroupFromScope(scope string) (string, bool) {
	return extractScopeSegment(scope, "/resourcegroups/")
}

func extractScopeSegment(scope, prefix string) (string, bool) {
	lower := strings.ToLower(scope)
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
		if c := cmp.Compare(strings.ToLower(a.ResourceGroup), strings.ToLower(b.ResourceGroup)); c != 0 {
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
