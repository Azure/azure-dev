// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore ARMID managedclusters managedidentity storageaccounts userassignedidentities

package provisioning

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"azure.ai.projects/internal/onboarding"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources/v4"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armsubscriptions/v2"
)

type templatePlanResolver struct {
	ctx                  context.Context
	provider             *FoundryProvisioningProvider
	evidence             *onboarding.AuthorizationEvidence
	offline              bool
	fallbackHosting      bool
	candidateCount       int
	confirmedCount       int
	scopes               map[string]planScope
	functions            map[string]any
	references           map[*planResource]bool
	owningSubscriptions  map[string]bool
	skipFunctions        bool
	skippedCount         int
	root                 *planEnvironment
	nodes                []*planResource
	account              *planResource
	accountHostingProven bool
	singleAccountHosting bool
	unresolved           []string
	unresolvedAccounts   []string
	err                  error
}

type planResource struct {
	raw       map[string]any
	env       *planEnvironment
	resolver  *templatePlanResolver
	path      string
	kind      string
	inactive  bool
	existing  bool
	missing   string
	child     *planEnvironment
	childRead bool
}

func (r *templatePlanResolver) scope(subscription, group string) planScope {
	key := strings.ToLower(subscription + "/" + group)
	if scope, present := r.scopes[key]; present {
		return scope
	}
	scope := planScope{subscriptionID: subscription, group: group}
	if subscription == "" || strings.ContainsAny(subscription+group, "/\\?#%@:\x00 \t\r\n") {
		scope.missing = "template deployment subscription/resource-group scope is not resolved"
		if !r.offline {
			r.err = errors.Join(r.err,
				fmt.Errorf("resource-plan: actual template subscription/resource-group scope is invalid"))
		}
		return scope
	}
	if r.offline {
		scope.subscriptionARMID = "/subscriptions/" + subscription
		if group != "" {
			scope.groupARMID = scope.subscriptionARMID + "/resourceGroups/" + group
		}
		r.scopes[key] = scope
		return scope
	}
	subKey := strings.ToLower(subscription + "/")
	subscriptionScope, found := r.scopes[subKey]
	if !found {
		response, err := r.evidence.GetSubscription(r.ctx, subscription)
		if err == nil {
			var result armsubscriptions.Subscription
			err = runtime.UnmarshalAsJSON(response, &result)
			if err == nil {
				if result.ID == nil || !strings.EqualFold(*result.ID, "/subscriptions/"+subscription) {
					err = fmt.Errorf(
						"resource-refs: subscription lookup did not return the actual selected subscription ARM ID")
				} else {
					subscriptionScope = planScope{subscriptionID: subscription, subscriptionARMID: *result.ID}
				}
			}
		}
		if err != nil {
			r.err = errors.Join(r.err, fmt.Errorf("resource-refs: read actual template subscription scope: %w", err))
			subscriptionScope.missing = "actual subscription scope could not be read"
		}
		r.scopes[subKey] = subscriptionScope
	}
	scope.subscriptionARMID = subscriptionScope.subscriptionARMID
	scope.missing = subscriptionScope.missing
	if group == "" || scope.missing != "" {
		return scope
	}
	scope.groupARMID = scope.subscriptionARMID + "/resourceGroups/" + group
	client, err := armresources.NewResourceGroupsClient(subscription, r.provider.credential,
		byoARMOptions(r.provider.armClientOptions))
	if err == nil {
		var response armresources.ResourceGroupsClientGetResponse
		response, err = client.Get(r.ctx, group, nil)
		if err == nil {
			if response.ID == nil || !strings.EqualFold(*response.ID, scope.groupARMID) {
				err = fmt.Errorf(
					"resource-refs: resource-group lookup did not return the actual selected resource-group ARM ID")
			} else {
				scope.groupARMID = *response.ID
				scope.groupExists = true
				if response.Location != nil {
					scope.location = *response.Location
				}
			}
		}
	}
	if response, ok := errors.AsType[*azcore.ResponseError](err); ok && response.StatusCode == http.StatusNotFound {
		err = nil
	}
	if err != nil {
		r.err = errors.Join(r.err, fmt.Errorf("resource-refs: read actual template resource-group scope: %w", err))
		scope.missing = "actual resource-group scope could not be read"
	}
	r.scopes[key] = scope
	return scope
}

func (r *templatePlanResolver) function(name string, args []string) any {
	if r.offline {
		return planUnknown{reason: "local Bicep function evaluation skipped"}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		if !r.skipFunctions {
			r.err = errors.Join(r.err, err)
		}
		return planUnknown{reason: "local Bicep arguments could not be encoded"}
	}
	key := name + string(raw)
	if value, present := r.functions[key]; present {
		return value
	}
	if r.skipFunctions {
		r.skippedCount++
		return planUnknown{reason: "local Bicep function evaluation skipped"}
	}
	value, err := evaluateBYOPlanFunction(r.ctx, r.provider.bicepCli(), name, args)
	if err != nil {
		r.err = errors.Join(r.err, err)
		unknown := planUnknown{reason: "azd-managed Bicep could not evaluate " + name + ": " + err.Error()}
		r.functions[key] = unknown
		return unknown
	}
	r.functions[key] = value
	return value
}

func (r *templatePlanResolver) environment(
	template map[string]any, parameters map[string]func() any, scope planScope, path string, deployment any,
) *planEnvironment {
	return &planEnvironment{
		template: template, parameters: parameters, scope: scope, path: path,
		deployment: deployment, function: r.function, resolver: r,
		variables: map[string]any{}, active: map[string]bool{}, resources: map[string]*planResource{},
	}
}

func (r *templatePlanResolver) walk(env *planEnvironment, inheritedMissing string, depth int) {
	if env.walked {
		return
	}
	env.walked = true
	incomplete := func() {
		reason := env.path + ": local module/resource enumeration limit reached"
		r.unresolved = append(r.unresolved, reason)
		if resourcesMayContainAccount(env.template["resources"], 0) {
			r.unresolvedAccounts = append(r.unresolvedAccounts, reason)
		}
	}
	if depth > 32 || len(r.nodes) > 2048 {
		incomplete()
		return
	}
	var entries []struct {
		symbol string
		raw    map[string]any
	}
	var modules []*planResource
	switch resources := env.template["resources"].(type) {
	case map[string]any:
		for _, symbol := range slices.Sorted(maps.Keys(resources)) {
			if resource, ok := resources[symbol].(map[string]any); ok {
				entries = append(entries, struct {
					symbol string
					raw    map[string]any
				}{symbol, resource})
			}
		}
	case []any:
		for index, value := range resources {
			if resource, ok := value.(map[string]any); ok {
				entries = append(entries, struct {
					symbol string
					raw    map[string]any
				}{fmt.Sprintf("resources[%d]", index), resource})
			}
		}
	}
	for _, entry := range entries {
		count := 1
		copyMissing := ""
		copyName := ""
		copy, hasCopy := entry.raw["copy"].(map[string]any)
		if hasCopy {
			name, _ := copy["name"].(string)
			value := env.value(copy["count"])
			number, ok := value.(float64)
			if !ok || number < 0 || number > 128 || number != float64(int(number)) {
				copyMissing = "resource copy count cannot be resolved within the local plan limit (128)"
			} else if count = int(number); count == 0 {
				if len(r.nodes) >= 2048 {
					incomplete()
					return
				}
				r.nodes = append(r.nodes, &planResource{
					raw: map[string]any{"copy": copy}, env: env, resolver: r, inactive: true,
				})
			} else {
				copyName = name
			}
		}
		for index := range count {
			if len(r.nodes) >= 2048 {
				incomplete()
				return
			}
			local := *env
			local.copyIndex = index
			if copyMissing != "" {
				local.copyIndex = -1
			}
			local.namedCopy = maps.Clone(env.namedCopy)
			if copyName != "" {
				if local.namedCopy == nil {
					local.namedCopy = map[string]int{}
				}
				local.namedCopy[strings.ToLower(copyName)] = index
			}
			local.variables, local.active = map[string]any{}, map[string]bool{}
			path := env.path + "/" + entry.symbol
			if count > 1 {
				path += fmt.Sprintf("[%d]", index)
			}
			resource := &planResource{
				raw: entry.raw, env: &local, resolver: r, path: path,
				missing: strings.Join(slices.DeleteFunc([]string{inheritedMissing, copyMissing},
					func(s string) bool { return s == "" }), "; "),
			}
			var typeMissing string
			resource.kind, typeMissing = planString(local.value(entry.raw["type"]))
			if condition, present := entry.raw["condition"]; present {
				value, missing := planBool(local.value(condition))
				if missing != "" {
					resource.missing = strings.Trim(resource.missing+"; creation condition: "+missing, "; ")
				} else {
					resource.inactive = !value
				}
			}
			if existing, _ := entry.raw["existing"].(bool); existing {
				resource.existing = true
			}
			if !resource.inactive && !resource.existing && typeMissing != "" {
				r.unresolved = append(r.unresolved, path+": resource type: "+typeMissing)
			}
			if !resource.inactive && typeMissing != "" {
				r.unresolvedAccounts = append(r.unresolvedAccounts, path+": resource type: "+typeMissing)
			} else if !resource.inactive && copyMissing != "" &&
				(strings.EqualFold(resource.kind, "Microsoft.CognitiveServices/accounts") ||
					(!resource.existing && strings.EqualFold(resource.kind, "Microsoft.Resources/deployments") &&
						moduleMayContainAccount(entry.raw, 0))) {
				r.unresolvedAccounts = append(r.unresolvedAccounts, path+": "+copyMissing)
			}
			if hasCopy && copyMissing == "" {
				env.resources[fmt.Sprintf("%s[%d]", entry.symbol, index)] = resource
			} else {
				env.resources[entry.symbol] = resource
			}
			r.nodes = append(r.nodes, resource)
			if !resource.inactive && !resource.existing &&
				strings.EqualFold(resource.kind, "Microsoft.Resources/deployments") {
				modules = append(modules, resource)
			}
		}
	}
	// Install all symbolic resources before resolving module-output references.
	for _, resource := range modules {
		if child := resource.module(); child != nil {
			r.walk(child, resource.missing, depth+1)
		}
	}
}

func moduleMayContainAccount(raw map[string]any, depth int) bool {
	props, ok := raw["properties"].(map[string]any)
	if !ok || depth > 32 {
		return true
	}
	tmpl, ok := props["template"].(map[string]any)
	return !ok || resourcesMayContainAccount(tmpl["resources"], depth)
}

func resourcesMayContainAccount(raw any, depth int) bool {
	if raw == nil {
		return false
	}
	if depth > 32 {
		return true
	}
	var items []any
	switch resources := raw.(type) {
	case map[string]any:
		items = slices.Collect(maps.Values(resources))
	case []any:
		items = resources
	default:
		return true
	}
	return slices.ContainsFunc(items, func(item any) bool {
		entry, ok := item.(map[string]any)
		if !ok {
			return true
		}
		if cond, isBool := entry["condition"].(bool); isBool && !cond {
			return false
		}
		kind, ok := entry["type"].(string)
		if !ok || (strings.HasPrefix(kind, "[") && !strings.HasPrefix(kind, "[[")) {
			return true
		}
		return strings.EqualFold(kind, "Microsoft.CognitiveServices/accounts") ||
			(strings.EqualFold(kind, "Microsoft.Resources/deployments") && moduleMayContainAccount(entry, depth+1)) ||
			resourcesMayContainAccount(entry["resources"], depth+1)
	})
}

func (n *planResource) module() *planEnvironment {
	if n.childRead {
		return n.child
	}
	n.childRead = true
	unresolved := func(reason string) *planEnvironment {
		n.missing = reason
		message := n.path + ": " + reason
		n.resolver.unresolved = append(n.resolver.unresolved, message)
		if moduleMayContainAccount(n.raw, 0) {
			n.resolver.unresolvedAccounts = append(n.resolver.unresolvedAccounts, message)
		}
		return nil
	}
	properties, ok := n.raw["properties"].(map[string]any)
	if !ok {
		return unresolved("deployment module properties are not an inline object")
	}
	template, ok := properties["template"].(map[string]any)
	if !ok {
		return unresolved("linked or runtime-generated deployment template is not locally available")
	}
	evaluation, hasEvaluation := properties["expressionEvaluationOptions"]
	options, validEvaluation := evaluation.(map[string]any)
	evaluationScope, hasScope := options["scope"]
	if !hasScope && (!hasEvaluation || validEvaluation) && n.env.template["languageVersion"] == "2.0" {
		evaluationScope = "inner"
	}
	if evaluationScope != "inner" {
		return unresolved("nested template does not use supported inner expression evaluation")
	}
	scope := n.env.scope
	if schema, _ := template["$schema"].(string); strings.Contains(schema, "subscriptionDeploymentTemplate") {
		scope.group, scope.groupARMID = "", ""
		scope.groupExists = false
	}
	if raw, present := n.raw["subscriptionId"]; present {
		subscription, missing := planString(n.env.value(raw))
		if missing != "" {
			scope.missing = "module subscription: " + missing
			scope.subscriptionID, scope.subscriptionARMID, scope.groupARMID = "", "", ""
			scope.groupExists = false
		} else {
			scope.subscriptionID = subscription
		}
	}
	if raw, present := n.raw["resourceGroup"]; present {
		group, missing := planString(n.env.value(raw))
		if missing != "" {
			scope.missing = "module resource group: " + missing
			scope.group, scope.groupARMID = "", ""
			scope.groupExists = false
		} else {
			scope.group = group
		}
	}
	if scope.missing == "" {
		scope = n.resolver.scope(scope.subscriptionID, scope.group)
		if scope.location == "" && !scope.groupExists && scope.groupARMID != "" {
			for _, resource := range n.env.resources {
				if resource.inactive || resource.existing || resource.missing != "" ||
					!strings.EqualFold(resource.kind, "Microsoft.Resources/resourceGroups") {
					continue
				}
				if id, missing := resource.id(); missing == "" && strings.EqualFold(id, scope.groupARMID) {
					scope.location, _ = planString(resource.env.value(resource.raw["location"]))
				}
			}
		}
	}
	parameters := map[string]func() any{}
	if supplied, ok := properties["parameters"].(map[string]any); ok {
		for key, envelope := range supplied {
			parameters[strings.ToLower(key)] = func() any {
				value := n.env.value(envelope)
				return planField(value, "value")
			}
		}
	}
	n.child = n.resolver.environment(template, parameters, scope, n.path, n.env.value(n.raw["name"]))
	return n.child
}

func (n *planResource) resourceScope() (string, string) {
	sub, subMissing := n.env.scope.subscriptionID, n.env.scope.missing
	rawRG, hasRG := planObjectField(n.raw, "resourceGroup")
	isRG := strings.EqualFold(n.kind, "Microsoft.Resources/resourceGroups")
	if rawSub, hasSub := planObjectField(n.raw, "subscriptionId"); hasSub {
		var why string
		if sub, why = planString(n.env.value(rawSub)); why != "" {
			return "", "resource subscription: " + why
		}
		if hasRG || isRG {
			subMissing = ""
		}
	} else if (hasRG || isRG) && sub != "" &&
		strings.EqualFold(n.env.scope.subscriptionARMID, "/subscriptions/"+sub) &&
		strings.HasPrefix(subMissing, "module resource group: ") {
		subMissing = ""
	}
	if subMissing != "" {
		return "", subMissing
	}
	if sub == "" || strings.ContainsAny(sub, "/\\?#%@:\x00 \t\r\n") {
		return "", "resource subscription scope is not resolved"
	}
	if strings.EqualFold(n.kind, "Microsoft.Resources/resourceGroups") {
		return "/subscriptions/" + sub, ""
	}
	group := n.env.scope.group
	if hasRG {
		var why string
		if group, why = planString(n.env.value(rawRG)); why != "" {
			return "", "resource group: " + why
		}
	}
	scope := ""
	if group != "" {
		if strings.ContainsAny(group, "/\\?#%@:\x00 \t\r\n") {
			return "", "resource group scope is not resolved"
		}
		scope = "/subscriptions/" + sub + "/resourceGroups/" + group
	}
	if raw, present := planObjectField(n.raw, "scope"); present {
		value, why := planString(n.env.value(raw))
		if why != "" {
			return "", "resource scope: " + why
		}
		if strings.HasPrefix(value, "/") {
			scope = value
		} else if scope != "" {
			scope += "/providers/" + value
		} else {
			return "", "resource type or deployment resource-group scope is not resolved"
		}
	}
	if scope == "" {
		return "", "resource type or deployment resource-group scope is not resolved"
	}
	return scope, ""
}

func (n *planResource) id() (string, string) {
	name, missing := planString(n.env.value(n.raw["name"]))
	if missing != "" {
		return "", "resource name: " + missing
	}
	scope, missing := n.resourceScope()
	if missing != "" {
		return "", missing
	}
	if strings.EqualFold(n.kind, "Microsoft.Resources/resourceGroups") {
		return scope + "/resourceGroups/" + name, ""
	}
	if n.kind == "" {
		return "", "resource type or deployment resource-group scope is not resolved"
	}
	types, names := strings.Split(n.kind, "/"), strings.Split(name, "/")
	if len(types)-1 != len(names) {
		return "", "resource type/name hierarchy is not resolved"
	}
	var result strings.Builder
	result.WriteString(scope + "/providers/" + types[0])
	for i, part := range names {
		result.WriteString("/" + types[i+1] + "/" + part)
	}
	return result.String(), ""
}

func (n *planResource) reference(full bool) any {
	if n.inactive {
		return planUnknown{reason: "referenced resource/module at " + n.path + " is inactive"}
	}
	if n.existing && strings.EqualFold(n.kind, "Microsoft.Resources/deployments") {
		return planUnknown{
			reason: "existing deployment outputs at " + n.path + " are runtime values",
		}
	}
	if n.missing != "" {
		return planUnknown{reason: n.missing}
	}
	if n.resolver.references[n] {
		return planUnknown{reason: "cyclic local resource/module reference at " + n.path}
	}
	n.resolver.references[n] = true
	defer delete(n.resolver.references, n)
	if strings.EqualFold(n.kind, "Microsoft.Resources/deployments") {
		if n.inactive {
			return planUnknown{reason: "deployment module " + n.path + " is not active"}
		}
		if n.resolver.skipFunctions && (n.child == nil || !n.child.walked) {
			n.resolver.skippedCount++
			return planUnknown{reason: "speculative deployment module reference deferred"}
		}
		child := n.module()
		if child == nil {
			return planUnknown{reason: n.missing}
		}
		if !child.walked {
			// Output evaluation can precede the main walk (e.g. one module uses another's output).
			n.resolver.walk(child, n.missing, 1)
		}
		properties := map[string]any{"outputs": n.resolver.outputs(child)}
		if full {
			return map[string]any{"properties": properties}
		}
		return properties
	}
	id, missing := n.id()
	if missing != "" {
		return planUnknown{
			reason:   missing,
			bindings: planBindings(n.env.value(n.raw["name"]), n.env.value(n.raw["scope"])),
		}
	}
	properties := planUnknown{reason: "runtime resource properties are not local template values"}
	if !full {
		return properties
	}
	return map[string]any{
		"id":         id,
		"properties": properties,
		"location":   planUnknown{reason: "runtime resource location is not a local template value"},
	}
}

func (r *templatePlanResolver) resource(value any, kind, origin string) onboarding.Resource {
	id, missing := planString(value)
	result := onboarding.Resource{ID: id, Origin: kind + " at " + origin, Missing: missing}
	if missing != "" {
		if partial, ok := value.(planPartialID); ok {
			if !strings.EqualFold(partial.kind, kind) {
				r.err = errors.Join(r.err,
					fmt.Errorf("resource-refs: actual template resource type differs from expected %s", kind))
				return result
			}
			if strings.ContainsAny(partial.scope, "?#%\\@:\x00 \t\r\n") {
				r.err = errors.Join(r.err, fmt.Errorf("resource-refs: actual template resource scope is malformed"))
				return result
			}
			if scope, err := arm.ParseResourceID(partial.scope); err == nil && scope.SubscriptionID != "" {
				result.Parent = partial.scope
				r.recordOwningSubscription(kind, scope.SubscriptionID)
				if strings.EqualFold(kind, "Microsoft.Network/virtualNetworks/subnets") &&
					len(partial.components) > 2 {
					var prefix []string
					for _, component := range partial.components[:len(partial.components)-2] {
						part, missing := planString(component)
						if missing != "" {
							prefix = nil
							break
						}
						prefix = append(prefix, part)
					}
					parent := strings.Join(prefix, "/")
					if _, err := onboarding.ParseID(parent, "Microsoft.Network/virtualNetworks"); err == nil {
						result.Parent = parent
					}
				}
			} else if partial.scope != "" {
				r.err = errors.Join(r.err, fmt.Errorf("resource-refs: actual template resource scope is malformed"))
			}
		} else if _, unknown := value.(planUnknown); !unknown {
			r.err = errors.Join(r.err, fmt.Errorf("resource-refs: actual template %s resource ID must be a string", kind))
		}
		return result
	}
	parsed, err := onboarding.ParseID(id, kind)
	if err != nil {
		r.err = errors.Join(r.err, fmt.Errorf("resource-refs: actual template %s: %w", kind, err))
		return result
	}
	result.Parent = parsed.Parent.String()
	r.recordOwningSubscription(kind, parsed.SubscriptionID)
	parentScope := parsed.Parent
	for range strings.Count(kind, "/") - 1 {
		parentScope = parentScope.Parent
	}
	uncertain := strings.Join(r.unresolved, "; ")
	for _, node := range r.nodes {
		if node.inactive || node.existing || !strings.EqualFold(node.kind, kind) {
			continue
		}
		_, hasScope := planObjectField(node.raw, "scope")
		_, hasSub := planObjectField(node.raw, "subscriptionId")
		_, hasRG := planObjectField(node.raw, "resourceGroup")
		if !hasScope && !hasSub && !hasRG {
			if node.env.scope.subscriptionID != "" &&
				!strings.EqualFold(node.env.scope.subscriptionID, parsed.SubscriptionID) {
				continue
			}
			if node.env.scope.group != "" && !strings.EqualFold(node.env.scope.group, parsed.ResourceGroupName) {
				continue
			}
		}
		if scope, why := node.resourceScope(); why == "" && !strings.EqualFold(scope, parentScope.String()) {
			continue
		}
		actual, why := node.id()
		if why != "" {
			uncertain = node.path + ": " + why
			continue
		}
		if !strings.EqualFold(actual, id) {
			continue
		}
		if node.missing != "" {
			uncertain = node.path + ": " + node.missing
			continue
		}
		if node.env.scope.groupExists {
			result.Parent = node.env.scope.groupARMID
		} else {
			result.Parent = node.env.scope.subscriptionARMID
		}
		return result
	}
	if uncertain != "" {
		result.LifecycleMissing = "cannot determine creation/reference selection: " + uncertain
	} else {
		result.Supplied = true
	}
	return result
}

func (r *templatePlanResolver) recordOwningSubscription(kind, subscription string) {
	switch strings.ToLower(kind) {
	case "microsoft.containerservice/managedclusters", "microsoft.storage/storageaccounts",
		"microsoft.managedidentity/userassignedidentities":
		r.owningSubscriptions[strings.ToLower(subscription)] = true
	}
}

func (r *templatePlanResolver) outputs(env *planEnvironment) map[string]any {
	if env.outputs != nil && !r.skipFunctions {
		return env.outputs
	}
	beforeSkipped := r.skippedCount
	definitions, _ := env.template["outputs"].(map[string]any)
	result := make(map[string]any, len(definitions))
	for _, key := range slices.Sorted(maps.Keys(definitions)) {
		name, missing := planString(env.value(key))
		if missing != "" {
			name = key
		}
		output, ok := definitions[key].(map[string]any)
		if !ok {
			result[name] = planLazyOutput{env: env, name: name, raw: definitions[key]}
			continue
		}
		if condition, present := planObjectField(output, "condition"); present {
			condVal := env.value(condition)
			active, condMissing := planBool(condVal)
			if condMissing == "" && !active {
				continue
			}
			if condMissing != "" {
				mask := planBindings(condVal) | env.scanBindings(func() any { return env.value(output) })
				result[name] = planUnknownPresence{
					reason:   "output condition cannot be resolved: " + condMissing,
					bindings: mask | planBindingUnknown,
				}
				continue
			}
		}
		if _, hasCopy := planObjectField(output, "copy"); hasCopy {
			result[name] = planUnknown{
				reason:   "output copy is not locally expanded at " + env.path + "/" + name,
				bindings: planBindingUnknown | env.scanBindings(func() any { return env.value(output) }),
			}
			continue
		}
		result[name] = planLazyOutput{env: env, name: name, raw: output}
	}
	if !r.skipFunctions && r.skippedCount == beforeSkipped {
		env.outputs = result
	}
	return result
}

func valueMeetsMinLength(value any, minLen int) bool {
	switch typed := value.(type) {
	case string:
		return utf8.RuneCountInString(typed) >= minLen
	case []any:
		return len(typed) >= minLen
	default:
		return false
	}
}

func (e *planEnvironment) requiredParameterBindings() planBindingMask {
	var mask planBindingMask
	definitions, _ := e.template["parameters"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(definitions)) {
		definition, ok := definitions[name].(map[string]any)
		if !ok {
			continue
		}
		if minLen, ok := definition["minLength"].(float64); ok && minLen >= 1 {
			value := e.parameter(name)
			if !valueMeetsMinLength(value, int(minLen)) {
				mask |= planBindings(value)
			}
		}
		if _, hasAllowed := definition["allowedValues"]; hasAllowed {
			mask |= planBindings(e.parameter(name)) & (planBindingFederationRole | planBindingUnknown)
		}
	}
	return mask
}

func templateRequiresParameter(env *planEnvironment, name string, unresolvedRequired bool) bool {
	definitions, _ := env.template["parameters"].(map[string]any)
	for declared, raw := range definitions {
		if strings.EqualFold(declared, name) {
			definition, ok := raw.(map[string]any)
			if !ok {
				return false
			}
			defaultVal, hasDefault := definition["defaultValue"]
			if !hasDefault {
				return true
			}
			if minLen, ok := definition["minLength"].(float64); ok && minLen >= 1 {
				var resolved any
				env.scanBindings(func() any {
					resolved = env.value(defaultVal)
					return nil
				})
				switch typed := resolved.(type) {
				case string:
					return utf8.RuneCountInString(typed) < int(minLen)
				case []any:
					return len(typed) < int(minLen)
				default:
					return unresolvedRequired
				}
			}
			return false
		}
	}
	return false
}

func (r *templatePlanResolver) consumedBindings() planBindingMask {
	r.skipFunctions = true
	defer func() { r.skipFunctions = false }()
	environmentBindings := func(env *planEnvironment) planBindingMask {
		mask := planBindings(r.outputs(env))
		// Unexpanded variable copies can hide dependencies behind property selections.
		mask |= planBindings(env.template["variables"]) & planBindingUnknown
		definitions, _ := env.template["outputs"].(map[string]any)
		for key := range definitions {
			if _, missing := planString(env.value(key)); missing != "" {
				mask |= planBindingUnknown
			}
		}
		return mask
	}
	var mask planBindingMask
	for _, node := range r.nodes {
		if node.inactive {
			copy, _ := node.raw["copy"].(map[string]any)
			mask |= planBindings(
				node.env.value(node.raw["condition"]),
				node.env.value(copy["count"]),
			) & planBindingFederationRole
			continue
		}
		if node.missing != "" || node.raw["resources"] != nil {
			mask |= planBindingUnknown
		}
		if strings.EqualFold(node.kind, "Microsoft.Resources/deployments") {
			var child *planEnvironment
			if node.child != nil && node.child.walked {
				child = node.child
			}
			for _, key := range slices.Sorted(maps.Keys(node.raw)) {
				if strings.EqualFold(key, "properties") {
					continue
				}
				mask |= planBindings(node.env.value(node.raw[key]))
			}
			if properties, ok := node.raw["properties"].(map[string]any); ok {
				for _, key := range slices.Sorted(maps.Keys(properties)) {
					if strings.EqualFold(key, "template") ||
						child != nil && strings.EqualFold(key, "parameters") {
						continue
					}
					mask |= planBindings(node.env.value(properties[key]))
				}
			}
			if child != nil {
				mask |= child.requiredParameterBindings()
				mask |= environmentBindings(child)
			}
			continue
		}
		mask |= planBindings(node.env.value(node.raw))
	}
	if r.root != nil {
		mask |= environmentBindings(r.root)
		mask |= r.root.requiredParameterBindings() & (planBindingFederationRole | planBindingUnknown)
	}
	if len(r.unresolved) > 0 || len(r.unresolvedAccounts) > 0 {
		mask |= planBindingUnknown
	}
	return mask
}

func byoPlanParameters(source *templateSource, automaticBindings map[string]any) (map[string]func() any, error) {
	encoded, err := json.Marshal(source.parameters)
	if err != nil {
		return nil, fmt.Errorf("encode actual merged BYO plan parameters: %w", err)
	}
	var merged map[string]any
	if err := json.Unmarshal(encoded, &merged); err != nil {
		return nil, fmt.Errorf("decode actual merged BYO plan parameters: %w", err)
	}
	parameters := make(map[string]func() any, len(merged)+len(automaticBindings))
	for key, envelope := range merged {
		parameters[strings.ToLower(key)] = func() any {
			if value, ok := envelope.(map[string]any); ok {
				if literal, present := value["value"]; present {
					return literal
				}
			}
			return planUnknown{reason: "parameter " + key + " requires a runtime parameter reference"}
		}
	}
	for name, binding := range automaticBindings {
		parameters[strings.ToLower(name)] = func() any {
			return binding
		}
	}
	return parameters, nil
}

func (p *FoundryProvisioningProvider) localBYOPlan(source *templateSource) (candidateCount, confirmedCount int, err error) {
	if source == nil || source.armTemplate == nil {
		return 0, 0, nil
	}
	parameters, err := byoPlanParameters(source, automaticBYOBindings(source))
	if err != nil {
		return 0, 0, err
	}
	subID, deploymentName := "", ""
	if p != nil {
		subID = p.subID
		deploymentName = p.deploymentName()
	}
	resolver := &templatePlanResolver{
		offline: true, scopes: map[string]planScope{}, functions: map[string]any{},
		references: map[*planResource]bool{}, owningSubscriptions: map[string]bool{},
	}
	scope := resolver.scope(subID, "")
	env := resolver.environment(source.armTemplate, parameters, scope, "compiled template", deploymentName)
	resolver.walk(env, "", 0)
	var plan onboarding.Plan
	resolver.bindResources(&plan, env)
	if resolver.candidateCount == 0 {
		return 0, 0, nil
	}
	return resolver.candidateCount, resolver.confirmedCount, resolver.err
}

func (p *FoundryProvisioningProvider) identifyBYOTemplatePlan(
	ctx context.Context, source *templateSource, evidence *onboarding.AuthorizationEvidence,
) (onboarding.Plan, error) {
	plan, _, _, err := p.identifyBYOPlan(ctx, source, evidence, automaticBYOBindings(source))
	return plan, err
}

func (p *FoundryProvisioningProvider) identifyBYOPlan(
	ctx context.Context, source *templateSource,
	evidence *onboarding.AuthorizationEvidence, automaticBindings map[string]any,
) (onboarding.Plan, bool, bool, error) {
	plan, _, proven, single, err := p.identifyBYOPlanWithMode(ctx, source, evidence, automaticBindings, false)
	return plan, proven, single, err
}

func (p *FoundryProvisioningProvider) identifyBYOPlanWithMode(
	ctx context.Context, source *templateSource,
	evidence *onboarding.AuthorizationEvidence, automaticBindings map[string]any, fallbackHosting bool,
) (onboarding.Plan, bool, bool, bool, error) {
	if evidence == nil {
		evidence = onboarding.NewAuthorizationEvidence(p.credential, p.armClientOptions)
	}
	resolver := &templatePlanResolver{
		ctx: ctx, provider: p, evidence: evidence, fallbackHosting: fallbackHosting,
		scopes: map[string]planScope{}, functions: map[string]any{},
		references: map[*planResource]bool{}, owningSubscriptions: map[string]bool{},
	}
	parameters, err := byoPlanParameters(source, automaticBindings)
	if err != nil {
		return onboarding.Plan{}, false, false, false, err
	}
	scope := resolver.scope(p.subID, "")
	env := resolver.environment(source.armTemplate, parameters, scope, "compiled template", p.deploymentName())
	resolver.root = env
	resolver.walk(env, "", 0)
	plan := onboarding.Plan{SubscriptionID: p.subID}
	resolver.owningSubscriptions[strings.ToLower(p.subID)] = true
	resolver.bindResources(&plan, env)
	if fallbackHosting && resolver.candidateCount == 0 {
		return plan, false, false, false, resolver.err
	}
	_, missing := planString(env.parameter("resourceGroupName"))
	unresolvedScope := missing != ""
	if resolver.account != nil {
		unresolvedScope = resolver.account.env.scope.missing != ""
		if subscription := resolver.account.env.scope.subscriptionID; subscription != "" {
			plan.SubscriptionID = subscription
			resolver.owningSubscriptions[strings.ToLower(subscription)] = true
		} else {
			unresolvedScope = true
			plan.SkippedChecks = append(plan.SkippedChecks, onboarding.SkippedCheck("resource-refs",
				resolver.account.path, "Subscription"))
		}
	}
	if unresolvedScope {
		plan.SkippedChecks = append(plan.SkippedChecks, onboarding.SkippedCheck("resource-plan", env.path,
			"Foundry account"))
	}
	resolver.bindNetwork(&plan)
	principalBindings := []struct {
		binding  string
		mask     planBindingMask
		resource *onboarding.Resource
	}{
		{"hostingPrincipalId", planBindingHostingPrincipal, &plan.Hosting},
		{"workloadPrincipalId", planBindingWorkloadPrincipal, &plan.Workload},
	}
	needsScan := false
	for _, item := range principalBindings {
		if _, automatic := automaticBindings[item.binding]; automatic {
			if item.resource.Supplied || templateRequiresParameter(env, item.binding, false) {
				item.resource.PrincipalRequired = true
			} else {
				needsScan = true
			}
		}
	}
	_, automaticRole := automaticBindings["federatedIdentityRoleDefinitionId"]
	var consumed planBindingMask
	if needsScan || automaticRole {
		consumed = resolver.consumedBindings()
	}
	if needsScan {
		for _, item := range principalBindings {
			if _, automatic := automaticBindings[item.binding]; automatic && !item.resource.PrincipalRequired {
				item.resource.PrincipalRequired = consumed&item.mask != 0
			}
		}
	}
	if automaticRole && consumed&(planBindingFederationRole|planBindingUnknown) == 0 &&
		!templateRequiresParameter(env, "federatedIdentityRoleDefinitionId", true) {
		_, needsKeys := automaticBindings["byoAksExistingRoleAssignmentKeys"]
		if !needsKeys || !plan.NeedsRoleAssignmentKeys() {
			delete(automaticBindings, "federatedIdentityRoleDefinitionId")
		}
	}
	plan.OwningSubscriptions = append(plan.OwningSubscriptions, slices.Sorted(maps.Keys(resolver.owningSubscriptions))...)
	return plan, true, resolver.accountHostingProven, resolver.singleAccountHosting, resolver.err
}
