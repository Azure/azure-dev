// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore agenthostingconfigurations kubelet managedclusters managedidentity storageaccounts
// cspell:ignore subscriptiondeploymenttemplate userassignedidentities

package provisioning

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/internal/onboarding"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/bicep"
)

const snapshotUnknownLifecycle = "cannot determine creation/reference selection from snapshot"
const snapshotUnknownSubnetLifecycle = "cannot determine subnet creation/reference selection from snapshot"

type snapshotEnvContextKey struct{}

func withSnapshotEnv(ctx context.Context, env []string) context.Context {
	if len(env) == 0 {
		return ctx
	}
	return context.WithValue(ctx, snapshotEnvContextKey{}, slices.Clone(env))
}

func snapshotEnvFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	env, _ := ctx.Value(snapshotEnvContextKey{}).([]string)
	return env
}

// snapshotEnvRunner injects azd environment variables into `bicep snapshot` invocations
// without modifying core `(*bicep.Cli).Snapshot`.
type snapshotEnvRunner struct {
	inner exec.CommandRunner
}

func (r snapshotEnvRunner) Run(ctx context.Context, args exec.RunArgs) (exec.RunResult, error) {
	if len(args.Args) > 0 && args.Args[0] == "snapshot" && len(args.Env) == 0 {
		if env := snapshotEnvFromContext(ctx); len(env) > 0 {
			args = args.WithEnv(env)
		}
	}
	return r.inner.Run(ctx, args)
}

func (r snapshotEnvRunner) RunList(ctx context.Context, commands []string, args exec.RunArgs) (exec.RunResult, error) {
	return r.inner.RunList(ctx, commands, args)
}

func (r snapshotEnvRunner) ToolInPath(name string) error {
	return r.inner.ToolInPath(name)
}

func newProvisioningBicepCompiler() *bicep.Cli {
	console := input.NewConsole(
		false,
		true,
		input.Writers{Output: os.Stdout},
		input.ConsoleHandles{
			Stderr: os.Stderr,
			Stdin:  os.Stdin,
			Stdout: os.Stdout,
		},
		nil,
		nil,
	)
	return bicep.NewCli(console, snapshotEnvRunner{inner: exec.NewCommandRunner(nil)})
}

func sortedEnvPairs(envValues map[string]string) []string {
	if len(envValues) == 0 {
		return nil
	}
	out := make([]string, 0, len(envValues))
	for _, k := range slices.Sorted(maps.Keys(envValues)) {
		out = append(out, k+"="+envValues[k])
	}
	return out
}

func lookupMapCI(object map[string]any, key string) (any, bool) {
	if object == nil {
		return nil, false
	}
	if v, ok := object[key]; ok {
		return v, true
	}
	for _, name := range slices.Sorted(maps.Keys(object)) {
		if strings.EqualFold(name, key) {
			return object[name], true
		}
	}
	return nil, false
}

// snapshotLiteralParamValue accepts client-only metadata without treating runtime inputs as literal values.
func snapshotLiteralParamValue(raw any) (any, bool) {
	envelope, _ := raw.(map[string]any)
	value, present := envelope["value"]
	_, hasMetadata := envelope["metadata"]
	return value, present && (len(envelope) == 1 || len(envelope) == 2 && hasMetadata)
}

// templateMayContainBYOHosting looks for hints in the template and its effective literal inputs.
// A hint justifies trying Snapshot, not classifying the deployment as BYO.
func templateMayContainBYOHosting(source *templateSource) bool {
	if scanBYOHostingNode(source.armTemplate, 0) {
		return true
	}
	for _, raw := range source.parameters {
		if value, ok := snapshotLiteralParamValue(raw); ok && scanBYOHostingNode(value, 0) {
			return true
		}
	}
	return false
}

func scanBYOHostingNode(raw any, depth int) bool {
	if raw == nil || depth > 64 {
		return depth > 64
	}
	switch v := raw.(type) {
	case map[string]any:
		for k, child := range v {
			if strings.EqualFold(k, "agentHostingConfigurations") {
				return true
			}
			if strings.EqualFold(k, "copy") {
				if copies, ok := child.([]any); ok {
					for _, item := range copies {
						entry, isMap := item.(map[string]any)
						if !isMap {
							continue
						}
						if nameRaw, hasName := lookupMapCI(entry, "name"); hasName {
							if name, ok := nameRaw.(string); ok &&
								strings.EqualFold(name, "agentHostingConfigurations") {
								return true
							}
						}
					}
				}
			}
			if scanBYOHostingNode(child, depth+1) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if scanBYOHostingNode(item, depth+1) {
				return true
			}
		}
	case string:
		if strings.HasPrefix(v, "[") && !strings.HasPrefix(v, "[[") &&
			strings.Contains(strings.ToLower(v), "agenthostingconfigurations") {
			return true
		}
	}
	return false
}

// countActiveLiteralBYOHosting counts proven configurations without evaluating ARM expressions.
// It descends only through active inline deployments, not arbitrary objects such as parameter defaults.
func countActiveLiteralBYOHosting(resources any, depth int) int {
	if depth > 64 {
		return 0
	}
	count := 0
	switch resources := resources.(type) {
	case []any:
		for _, raw := range resources {
			count += countActiveLiteralBYOResource(raw, depth)
		}
	case map[string]any:
		for _, raw := range resources {
			count += countActiveLiteralBYOResource(raw, depth)
		}
	}
	return count
}

func countActiveLiteralBYOResource(raw any, depth int) int {
	resource, ok := raw.(map[string]any)
	if !ok {
		return 0
	}
	if condition, present := lookupMapCI(resource, "condition"); present && condition != true {
		return 0
	}
	if existing, present := lookupMapCI(resource, "existing"); present && existing != false {
		return 0
	}
	if _, hasCopy := lookupMapCI(resource, "copy"); hasCopy {
		return 0
	}

	resourceType, _ := lookupMapCI(resource, "type")
	kind, _ := resourceType.(string)
	rawProperties, _ := lookupMapCI(resource, "properties")
	properties, _ := rawProperties.(map[string]any)
	switch {
	case strings.EqualFold(kind, "Microsoft.Resources/deployments"):
		inline, _ := lookupMapCI(properties, "template")
		template, _ := inline.(map[string]any)
		resources, _ := lookupMapCI(template, "resources")
		return countActiveLiteralBYOHosting(resources, depth+1)
	case strings.EqualFold(kind, "Microsoft.CognitiveServices/accounts"):
		if copyCouldAffectHostingConfigurations(properties) {
			return 0
		}
		rawConfigs, _ := lookupMapCI(properties, "agentHostingConfigurations")
		configs, _ := rawConfigs.([]any)
		count := 0
		for _, item := range configs {
			config, _ := item.(map[string]any)
			rawType, _ := lookupMapCI(config, "hostingType")
			hostingType, _ := rawType.(string)
			if strings.EqualFold(hostingType, "ManagedCluster") {
				count++
			}
		}
		return count
	default:
		return 0
	}
}

func copyCouldAffectHostingConfigurations(properties map[string]any) bool {
	rawCopy, present := lookupMapCI(properties, "copy")
	if !present {
		return false
	}
	copies, ok := rawCopy.([]any)
	if !ok {
		return true
	}
	return slices.ContainsFunc(copies, func(item any) bool {
		entry, _ := item.(map[string]any)
		rawName, _ := lookupMapCI(entry, "name")
		name, missing, isString := parseSnapshotString(rawName)
		return !isString || missing != "" || name == "" || strings.EqualFold(name, "agentHostingConfigurations")
	})
}

// parseSnapshotString inspects a string value from a Bicep snapshot.
// Single leading '[' (not '[[') indicates an unresolved ARM expression; '[[' unescapes to '['.
func parseSnapshotString(raw any) (value string, missing string, isString bool) {
	s, ok := raw.(string)
	if !ok {
		return "", "", false
	}
	if strings.HasPrefix(s, "[[") {
		return s[1:], "", true
	}
	if strings.HasPrefix(s, "[") {
		return "", "unresolved ARM expression", true
	}
	return s, "", true
}

func escapeBicepString(value string) string {
	var b strings.Builder
	b.Grow(len(value))
	for _, r := range value {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '$':
			b.WriteString(`\$`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

type bicepSnapshotDocument struct {
	PredictedResources *[]map[string]any `json:"predictedResources"`
	Diagnostics        []any             `json:"diagnostics"`
	Outputs            map[string]any    `json:"outputs"`
}

func decodeBicepSnapshot(raw []byte, sourceLabel string) (bicepSnapshotDocument, error) {
	if len(raw) == 0 {
		return bicepSnapshotDocument{}, exterrors.Internal(
			exterrors.CodeOnDiskBicepParseFailed,
			fmt.Sprintf("bicep snapshot output from %s is empty", sourceLabel),
		)
	}
	var doc bicepSnapshotDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return bicepSnapshotDocument{}, exterrors.Internal(
			exterrors.CodeOnDiskBicepParseFailed,
			fmt.Sprintf("parse bicep snapshot JSON from %s: %s", sourceLabel, err),
		)
	}
	if doc.PredictedResources == nil {
		return bicepSnapshotDocument{}, exterrors.Internal(
			exterrors.CodeOnDiskBicepParseFailed,
			fmt.Sprintf("bicep snapshot JSON from %s is missing predictedResources", sourceLabel),
		)
	}
	return doc, nil
}

func (p *FoundryProvisioningProvider) snapshotOptions(
	source *templateSource, envValues map[string]string,
) bicep.SnapshotOptions {
	opts := bicep.NewSnapshotOptions()
	if p != nil {
		if p.subID != "" {
			opts = opts.WithSubscriptionID(p.subID)
		}
		if p.location != "" {
			opts = opts.WithLocation(p.location)
		}
		if depName := p.deploymentName(); depName != "" {
			opts = opts.WithDeploymentName(depName)
		}
	}
	tenantID := ""
	if p != nil {
		tenantID = strings.TrimSpace(p.tenantID)
	}
	if tenantID == "" {
		tenantID = strings.TrimSpace(envValues[envKeyTenantID])
	}
	if tenantID != "" {
		opts = opts.WithTenantID(tenantID)
	}
	schema, _ := source.armTemplate["$schema"].(string)
	isSubscriptionScope := strings.Contains(strings.ToLower(schema), "subscriptiondeploymenttemplate")
	if !isSubscriptionScope && p != nil && p.rgName != "" {
		opts = opts.WithResourceGroup(p.rgName)
	}
	return opts
}

const (
	snapshotPlaceholderGUID           = "00000000-0000-0000-0000-000000000000"
	snapshotPlaceholderRoleDefinition = "/subscriptions/00000000-0000-0000-0000-000000000000" +
		"/providers/Microsoft.Authorization/roleDefinitions/7e559ce2-48d7-4b27-9128-fa1b247f1308"
)

func snapshotPlaceholderForAutoBoundParam(
	declName string, def map[string]any, includeAcr bool,
) (any, bool) {
	if def == nil {
		return nil, false
	}
	if _, hasDefault := def["defaultValue"]; hasDefault {
		return nil, false
	}

	isRoleDefParam := false
	isGUIDParam := false
	isKeysArrayParam := false
	switch {
	case strings.EqualFold(declName, "federatedIdentityRoleDefinitionId"):
		isRoleDefParam = true
	case strings.EqualFold(declName, "hostingPrincipalId"),
		strings.EqualFold(declName, "workloadPrincipalId"):
		isGUIDParam = true
	case includeAcr && (strings.EqualFold(declName, "kubeletObjectId") ||
		strings.EqualFold(declName, "acrPullPrincipalId")):
		isGUIDParam = true
	case strings.EqualFold(declName, "byoAksExistingRoleAssignmentKeys"):
		isKeysArrayParam = true
	default:
		return nil, false
	}

	if allowed, ok := def["allowedValues"].([]any); ok && len(allowed) > 0 {
		return allowed[0], true
	}

	paramType, _ := def["type"].(string)
	switch {
	case isRoleDefParam && strings.EqualFold(paramType, "string"):
		return snapshotPlaceholderRoleDefinition, true
	case isGUIDParam && strings.EqualFold(paramType, "string"):
		return snapshotPlaceholderGUID, true
	case isKeysArrayParam && strings.EqualFold(paramType, "array"):
		minLen := 0
		switch v := def["minLength"].(type) {
		case float64:
			if v >= 1 {
				minLen = int(v)
			}
		case int:
			if v >= 1 {
				minLen = v
			}
		}
		items := make([]any, minLen)
		for i := range items {
			items[i] = fmt.Sprintf("placeholder-%d", i)
		}
		return items, true
	default:
		return nil, false
	}
}

// extractSnapshotLiteralParams extracts declared parameter values for temporary .bicepparam staging.
// If a non-literal parameter envelope (such as a Key Vault reference) targets a declared parameter
// with a defaultValue, skipReason is returned so Snapshot does not substitute the default value.
func extractSnapshotLiteralParams(source *templateSource) (params map[string]any, skipReason string, err error) {
	declaredRaw, _ := source.armTemplate["parameters"].(map[string]any)
	if len(declaredRaw) == 0 {
		return nil, "", nil
	}
	declaredByLower := make(map[string]string, len(declaredRaw))
	declaredDefs := make(map[string]map[string]any, len(declaredRaw))
	for _, declName := range slices.Sorted(maps.Keys(declaredRaw)) {
		lower := strings.ToLower(declName)
		declaredByLower[lower] = declName
		if def, ok := declaredRaw[declName].(map[string]any); ok {
			declaredDefs[declName] = def
		}
	}

	staged := make(map[string]any)
	suppliedDeclared := make(map[string]bool)
	for _, suppliedName := range slices.Sorted(maps.Keys(source.parameters)) {
		declName, isDeclared := declaredByLower[strings.ToLower(suppliedName)]
		if !isDeclared {
			continue
		}
		if suppliedDeclared[declName] {
			return nil, fmt.Sprintf("multiple deployment parameters match declared parameter %q", declName), nil
		}
		suppliedDeclared[declName] = true
		val, literal := snapshotLiteralParamValue(source.parameters[suppliedName])
		if !literal {
			if def := declaredDefs[declName]; def != nil {
				if _, hasDefault := def["defaultValue"]; hasDefault {
					return nil, fmt.Sprintf(
						"parameter %q uses a runtime parameter envelope and declares a defaultValue",
						declName,
					), nil
				}
			}
			continue
		}
		staged[declName] = val
	}

	includeAcr, _ := byoParameterValue(source, "includeAcr").(bool)
	for _, declName := range slices.Sorted(maps.Keys(declaredDefs)) {
		if _, exists := staged[declName]; exists || suppliedDeclared[declName] {
			continue
		}
		if placeholder, ok := snapshotPlaceholderForAutoBoundParam(
			declName, declaredDefs[declName], includeAcr,
		); ok {
			staged[declName] = placeholder
		}
	}
	if len(staged) == 0 {
		return nil, "", nil
	}
	return staged, "", nil
}

// invokeBYOSnapshot executes `bicep snapshot` using temporary sibling files so any existing
// `<module>.snapshot.json` in the user's directory is untouched.
// Returns (doc, skippedReason, fatalParseErr). Execution failures are logged and returned as skippedReason.
func (p *FoundryProvisioningProvider) invokeBYOSnapshot(
	ctx context.Context, source *templateSource,
) (bicepSnapshotDocument, string, error) {
	sourceLabel := strings.TrimSpace(source.sourcePath)
	if sourceLabel == "" {
		sourceLabel = "on-disk template"
	}

	var envValues map[string]string
	if p != nil {
		var err error
		envValues, err = p.envValues(ctx)
		if err != nil {
			return bicepSnapshotDocument{}, "", err
		}
	}
	snapshotCtx := withSnapshotEnv(ctx, sortedEnvPairs(envValues))
	opts := p.snapshotOptions(source, envValues)
	compiler := p.bicepCli()

	var stageDir string
	var cleanupStageDir func()
	if strings.TrimSpace(source.sourcePath) != "" {
		stageDir = filepath.Dir(source.sourcePath)
	} else {
		tmpDir, err := os.MkdirTemp("", "azd-byo-snapshot-")
		if err != nil {
			log.Printf("[debug] foundry provider: create temporary snapshot directory: %v", err)
			return bicepSnapshotDocument{}, "temporary snapshot directory could not be created", nil
		}
		stageDir = tmpDir
		cleanupStageDir = func() { _ = os.RemoveAll(tmpDir) }
	}
	if cleanupStageDir != nil {
		defer cleanupStageDir()
	}

	runOnTempBicepParam := func(bicepParamBody []byte) (bicepSnapshotDocument, string, error) {
		tmpParam, err := os.CreateTemp(stageDir, "azd-byo-snapshot-*.bicepparam")
		if err != nil {
			log.Printf("[debug] foundry provider: create temporary snapshot bicepparam in %s: %v", stageDir, err)
			return bicepSnapshotDocument{}, "temporary snapshot parameter file could not be created", nil
		}
		tmpParamPath := tmpParam.Name()
		companionSnapshotPath := strings.TrimSuffix(tmpParamPath, filepath.Ext(tmpParamPath)) + ".snapshot.json"
		defer func() {
			_ = os.Remove(tmpParamPath)          //nolint:gosec // G703: temp file cleanup
			_ = os.Remove(companionSnapshotPath) //nolint:gosec // G703: temp file cleanup
		}()
		if _, err := tmpParam.Write(bicepParamBody); err != nil {
			_ = tmpParam.Close()
			log.Printf("[debug] foundry provider: write temporary snapshot bicepparam %s: %v", tmpParamPath, err)
			return bicepSnapshotDocument{}, "temporary snapshot parameter file could not be written", nil
		}
		if err := tmpParam.Close(); err != nil {
			log.Printf("[debug] foundry provider: close temporary snapshot bicepparam %s: %v", tmpParamPath, err)
			return bicepSnapshotDocument{}, "temporary snapshot parameter file could not be closed", nil
		}

		raw, err := compiler.Snapshot(snapshotCtx, tmpParamPath, opts)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return bicepSnapshotDocument{}, "", ctxErr
			}
			log.Printf("[debug] foundry provider: bicep snapshot failed for %s: %s",
				sourceLabel, redactBYOErrorMessage(err.Error()))
			return bicepSnapshotDocument{}, "bicep snapshot could not evaluate template locally", nil
		}
		doc, parseErr := decodeBicepSnapshot(raw, sourceLabel)
		if parseErr != nil {
			return bicepSnapshotDocument{}, "", parseErr
		}
		return doc, "", nil
	}

	if source.mode == templateModeBicepParam {
		var body []byte
		if strings.TrimSpace(source.sourcePath) != "" {
			//nolint:gosec // G304: validated project bicepparam path
			raw, err := os.ReadFile(source.sourcePath)
			if err != nil {
				log.Printf("[debug] foundry provider: read %s for snapshot: %v", source.sourcePath, err)
				return bicepSnapshotDocument{}, "bicepparam source could not be read for snapshot", nil
			}
			body = raw
		}
		return runOnTempBicepParam(body)
	}

	stagedParams, skipReason, err := extractSnapshotLiteralParams(source)
	if err != nil {
		return bicepSnapshotDocument{}, "", err
	}
	if skipReason != "" {
		log.Printf("[debug] foundry provider: skipping bicep snapshot for %s: %s", sourceLabel, skipReason)
		return bicepSnapshotDocument{}, skipReason, nil
	}

	targetBicep := onDiskBicepFile
	if strings.TrimSpace(source.sourcePath) != "" {
		targetBicep = filepath.Base(source.sourcePath)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "using '%s'\n", escapeBicepString(targetBicep))

	if len(stagedParams) > 0 {
		encodedParams, err := json.Marshal(stagedParams)
		if err != nil {
			log.Printf("[debug] foundry provider: marshal snapshot parameters for %s: %v", sourceLabel, err)
			return bicepSnapshotDocument{}, "snapshot parameters could not be encoded", nil
		}
		tmpJSON, err := os.CreateTemp(stageDir, "azd-byo-snapshot-*.params.json")
		if err != nil {
			log.Printf("[debug] foundry provider: create temporary snapshot params JSON in %s: %v", stageDir, err)
			return bicepSnapshotDocument{}, "temporary snapshot JSON file could not be created", nil
		}
		tmpJSONPath := tmpJSON.Name()
		defer func() {
			_ = os.Remove(tmpJSONPath) //nolint:gosec // G703: temp file cleanup
		}()
		if _, err := tmpJSON.Write(encodedParams); err != nil {
			_ = tmpJSON.Close()
			log.Printf("[debug] foundry provider: write temporary snapshot params JSON %s: %v", tmpJSONPath, err)
			return bicepSnapshotDocument{}, "temporary snapshot JSON file could not be written", nil
		}
		if err := tmpJSON.Close(); err != nil {
			log.Printf("[debug] foundry provider: close temporary snapshot params JSON %s: %v", tmpJSONPath, err)
			return bicepSnapshotDocument{}, "temporary snapshot JSON file could not be closed", nil
		}

		fmt.Fprintf(&b, "var __azdSnapshotParams = loadJsonContent('./%s')\n",
			escapeBicepString(filepath.Base(tmpJSONPath)))
		for _, declName := range slices.Sorted(maps.Keys(stagedParams)) {
			b.WriteString("#disable-next-line prefer-unquoted-property-names\n")
			fmt.Fprintf(&b, "param %s = __azdSnapshotParams['%s']\n", declName, escapeBicepString(declName))
		}
	}

	return runOnTempBicepParam([]byte(b.String()))
}

type snapshotHostingConfig struct {
	config     map[string]any
	confirmed  bool
	unresolved string
}

type snapshotAccount struct {
	origin        string
	id            string
	idMissing     string
	name          string
	nameMissing   string
	condMissing   string
	properties    any
	configs       []snapshotHostingConfig
	nonHosting    bool
	invalidErrors []error
}

type byoSnapshotPlanResult struct {
	plan                        onboarding.Plan
	snapshotUnavailable         bool
	candidateCount              int
	confirmedCount              int
	accountHostingProven        bool
	singleAccountHosting        bool
	canSkipFederationRoleLookup bool
	validationErr               error
}

func inspectSnapshotAccountHosting(acc *snapshotAccount) {
	if acc.properties == nil {
		acc.nonHosting = true
		return
	}
	if _, propMissing, isStr := parseSnapshotString(acc.properties); isStr {
		reason := propMissing
		if reason == "" {
			reason = "account properties are not an object"
		}
		acc.configs = append(acc.configs, snapshotHostingConfig{unresolved: acc.origin + ": " + reason})
		return
	}
	propsMap, ok := acc.properties.(map[string]any)
	if !ok {
		acc.configs = append(acc.configs, snapshotHostingConfig{
			unresolved: acc.origin + ": account properties are not an object",
		})
		return
	}
	configsRaw, hasConfigs := lookupMapCI(propsMap, "agentHostingConfigurations")
	if !hasConfigs || configsRaw == nil {
		if hasSnapshotHostingCopy(propsMap) {
			acc.configs = append(acc.configs, snapshotHostingConfig{
				unresolved: acc.origin + "/properties.copy: property copy loop for agentHostingConfigurations is unresolved",
			})
			return
		}
		acc.nonHosting = true
		return
	}
	if _, cfgMissing, isStr := parseSnapshotString(configsRaw); isStr {
		reason := cfgMissing
		if reason == "" {
			reason = "agentHostingConfigurations is not an array"
		}
		acc.configs = append(acc.configs, snapshotHostingConfig{
			unresolved: acc.origin + "/properties.agentHostingConfigurations: " + reason,
		})
		return
	}
	items, ok := configsRaw.([]any)
	if !ok {
		acc.configs = append(acc.configs, snapshotHostingConfig{
			unresolved: acc.origin + "/properties.agentHostingConfigurations: value is not an array",
		})
		return
	}
	for i, item := range items {
		if item == nil {
			continue
		}
		itemOrigin := fmt.Sprintf("%s/properties.agentHostingConfigurations[%d]", acc.origin, i)
		if _, itemMissing, isStr := parseSnapshotString(item); isStr {
			reason := itemMissing
			if reason == "" {
				reason = "configuration entry is not an object"
			}
			acc.configs = append(acc.configs, snapshotHostingConfig{unresolved: itemOrigin + ": " + reason})
			continue
		}
		cfgMap, isMap := item.(map[string]any)
		if !isMap {
			acc.configs = append(acc.configs, snapshotHostingConfig{
				unresolved: itemOrigin + ": configuration entry is not an object",
			})
			continue
		}
		inspectSnapshotConfigMap(acc, cfgMap, itemOrigin)
	}
	if len(acc.configs) == 0 && len(acc.invalidErrors) == 0 {
		acc.nonHosting = true
	}
}

func inspectSnapshotConfigMap(acc *snapshotAccount, cfgMap map[string]any, itemOrigin string) {
	typeField, hasType := lookupMapCI(cfgMap, "hostingType")
	clusterField, hasCluster := lookupMapCI(cfgMap, "clusterResourceId")

	hType, hTypeMissing, hTypeIsStr := "", "", false
	if hasType && typeField != nil {
		hType, hTypeMissing, hTypeIsStr = parseSnapshotString(typeField)
	}
	cID, cIDMissing, cIDIsStr := "", "", false
	hasNonNilCluster := hasCluster && clusterField != nil
	if hasNonNilCluster {
		cID, cIDMissing, cIDIsStr = parseSnapshotString(clusterField)
	}

	hasClusterIntent := hasNonNilCluster && (!cIDIsStr || cIDMissing != "" || strings.TrimSpace(cID) != "")
	if hasType && typeField != nil {
		if !hTypeIsStr {
			acc.invalidErrors = append(acc.invalidErrors, fmt.Errorf(
				"resource-plan: actual Foundry hostingType must be ManagedCluster at %s", acc.origin))
			return
		}
		if hTypeMissing == "" && !strings.EqualFold(hType, "ManagedCluster") {
			if !hasClusterIntent {
				return
			}
			acc.invalidErrors = append(acc.invalidErrors, fmt.Errorf(
				"resource-plan: actual Foundry hostingType must be ManagedCluster at %s", acc.origin))
			return
		}
	}

	if hasNonNilCluster {
		if !cIDIsStr {
			acc.invalidErrors = append(acc.invalidErrors, fmt.Errorf(
				"resource-refs: actual template Microsoft.ContainerService/managedClusters resource ID must be a string"))
			acc.configs = append(acc.configs, snapshotHostingConfig{config: cfgMap, confirmed: acc.condMissing == ""})
			return
		}
		if cIDMissing == "" && strings.TrimSpace(cID) != "" {
			if _, err := onboarding.ParseID(cID, "Microsoft.ContainerService/managedClusters"); err != nil {
				acc.invalidErrors = append(acc.invalidErrors, fmt.Errorf(
					"resource-refs: actual template Microsoft.ContainerService/managedClusters: %w", err))
			}
			acc.configs = append(acc.configs, snapshotHostingConfig{
				config: cfgMap, confirmed: acc.condMissing == "",
			})
			return
		}
	}

	switch {
	case hTypeIsStr && hTypeMissing == "" && strings.EqualFold(hType, "ManagedCluster"):
		if hasNonNilCluster && cIDIsStr && cIDMissing != "" {
			// ManagedCluster config with an unresolved clusterResourceId is a confirmed BYO config
			// whose cluster resource itself will be marked Missing during resource binding.
			acc.configs = append(acc.configs, snapshotHostingConfig{
				config: cfgMap, confirmed: acc.condMissing == "",
			})
			return
		}
		acc.configs = append(acc.configs, snapshotHostingConfig{
			config: cfgMap, confirmed: acc.condMissing == "",
		})
	case hasNonNilCluster && cIDIsStr && cIDMissing != "":
		// No literal ManagedCluster hostingType, but clusterResourceId is an unresolved expression:
		// still bind concrete supporting resources when this is the sole candidate.
		acc.configs = append(acc.configs, snapshotHostingConfig{
			config: cfgMap, confirmed: false,
		})
	case hasType && hTypeIsStr && hTypeMissing != "":
		acc.configs = append(acc.configs, snapshotHostingConfig{
			unresolved: itemOrigin + ": " + hTypeMissing,
		})
	}
}

func hasSnapshotHostingCopy(propsMap map[string]any) bool {
	rawCopy, hasCopy := lookupMapCI(propsMap, "copy")
	if !hasCopy || rawCopy == nil {
		return false
	}
	copies, ok := rawCopy.([]any)
	if !ok {
		return false
	}
	for _, item := range copies {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		nameRaw, _ := lookupMapCI(entry, "name")
		name, nameMissing, isStr := parseSnapshotString(nameRaw)
		if isStr && nameMissing == "" && !strings.EqualFold(name, "agentHostingConfigurations") {
			continue
		}
		countRaw, hasCount := lookupMapCI(entry, "count")
		if num, isNum := countRaw.(float64); hasCount && isNum && num == 0 {
			continue
		}
		if isStr && strings.EqualFold(name, "agentHostingConfigurations") {
			return true
		}
	}
	return false
}

func extractSnapshotAccountNameOutput(outputs map[string]any) (name string, unresolved string) {
	raw, found := lookupMapCI(outputs, "AZURE_AI_ACCOUNT_NAME")
	if !found || raw == nil {
		return "", ""
	}
	valRaw := raw
	if obj, isMap := raw.(map[string]any); isMap {
		if condRaw, hasCond := lookupMapCI(obj, "condition"); hasCond {
			if condBool, isBool := condRaw.(bool); isBool {
				if !condBool {
					return "", ""
				}
			} else if _, condMissing, isStr := parseSnapshotString(condRaw); isStr && condMissing != "" {
				return "", "AZURE_AI_ACCOUNT_NAME: output condition: " + condMissing
			} else if condRaw != nil {
				return "", "AZURE_AI_ACCOUNT_NAME: output condition is unresolved"
			}
		}
		var hasVal bool
		valRaw, hasVal = lookupMapCI(obj, "value")
		if !hasVal || valRaw == nil {
			return "", ""
		}
	}
	str, missing, isStr := parseSnapshotString(valRaw)
	if !isStr {
		return "", "AZURE_AI_ACCOUNT_NAME: output value is not a string"
	}
	if missing != "" {
		return "", "AZURE_AI_ACCOUNT_NAME: " + missing
	}
	return str, ""
}

func templateParameterHasValidDefault(armTemplate map[string]any, paramName string) bool {
	definitions, _ := armTemplate["parameters"].(map[string]any)
	defRaw, found := lookupMapCI(definitions, paramName)
	if !found {
		return false
	}
	definition, ok := defRaw.(map[string]any)
	if !ok {
		return false
	}
	defaultVal, hasDefault := definition["defaultValue"]
	if !hasDefault || defaultVal == nil {
		return false
	}
	resolvedDefault := defaultVal
	if s, missing, isStr := parseSnapshotString(defaultVal); isStr {
		if missing != "" {
			return false
		}
		resolvedDefault = s
	}
	if minLen, ok := definition["minLength"].(float64); ok && minLen >= 1 {
		switch typed := resolvedDefault.(type) {
		case string:
			if utf8.RuneCountInString(typed) < int(minLen) {
				return false
			}
		case []any:
			if len(typed) < int(minLen) {
				return false
			}
		default:
			return false
		}
	}
	if allowed, ok := definition["allowedValues"].([]any); ok {
		if !slices.Contains(allowed, resolvedDefault) {
			return false
		}
	}
	return true
}

func (p *FoundryProvisioningProvider) resolveBYOSnapshotPlan(
	ctx context.Context,
	source *templateSource,
	selection *parsedBYOHosting,
	fallbackHosting bool,
) (byoSnapshotPlanResult, error) {
	var subID string
	if p != nil {
		subID = p.subID
	}
	sourceLabel := strings.TrimSpace(source.sourcePath)
	if sourceLabel == "" {
		sourceLabel = "compiled template"
	}

	doc, skipReason, err := p.invokeBYOSnapshot(ctx, source)
	if err != nil {
		return byoSnapshotPlanResult{}, err
	}
	if skipReason != "" {
		plan := onboarding.Plan{SubscriptionID: subID}
		if validScopeSegment(subID) {
			plan.OwningSubscriptions = []string{strings.ToLower(subID)}
		}
		plan.SkippedChecks = append(
			plan.SkippedChecks,
			onboarding.SkippedCheck("resource-plan", sourceLabel, "Foundry account"),
		)
		setMissingBYOPlan(&plan, sourceLabel, skipReason, true)
		return byoSnapshotPlanResult{plan: plan, snapshotUnavailable: true}, nil
	}

	confirmedPredictedIDs := map[string]bool{}
	conditionalPredictedIDs := map[string]bool{}
	hasRoleAssignment := false
	var incompleteAccountReasons []string
	var accounts []snapshotAccount

	for idx, res := range *doc.PredictedResources {
		if res == nil {
			continue
		}
		condMissing := ""
		if condRaw, hasCond := lookupMapCI(res, "condition"); hasCond && condRaw != nil {
			if condBool, isBool := condRaw.(bool); isBool {
				if !condBool {
					continue
				}
			} else if _, missing, isStr := parseSnapshotString(condRaw); isStr && missing != "" {
				condMissing = missing
			} else {
				condMissing = "unresolved resource condition"
			}
		}

		idRaw, _ := lookupMapCI(res, "id")
		idVal, idMissing, idIsStr := parseSnapshotString(idRaw)
		if idIsStr && idMissing == "" && idVal != "" {
			if condMissing == "" {
				confirmedPredictedIDs[strings.ToLower(idVal)] = true
			} else {
				conditionalPredictedIDs[strings.ToLower(idVal)] = true
			}
		}

		typeRaw, _ := lookupMapCI(res, "type")
		resType, typeMissing, typeIsStr := parseSnapshotString(typeRaw)
		if !typeIsStr || typeMissing != "" || resType == "" {
			hasRoleAssignment = true
			incompleteAccountReasons = append(
				incompleteAccountReasons,
				fmt.Sprintf("predictedResources[%d]: resource type is unresolved", idx),
			)
			continue
		}
		if strings.EqualFold(resType, "Microsoft.Authorization/roleAssignments") {
			hasRoleAssignment = true
			continue
		}
		if strings.EqualFold(resType, "Microsoft.Resources/deployments") {
			incompleteAccountReasons = append(
				incompleteAccountReasons,
				fmt.Sprintf("predictedResources[%d]: linked or unexpanded deployment", idx),
			)
			continue
		}
		if !strings.EqualFold(resType, "Microsoft.CognitiveServices/accounts") {
			continue
		}

		nameRaw, _ := lookupMapCI(res, "name")
		nameVal, nameMissing, nameIsStr := parseSnapshotString(nameRaw)
		if (!nameIsStr || (nameMissing == "" && nameVal == "")) && idIsStr && idMissing == "" && idVal != "" {
			if parsed, parseErr := arm.ParseResourceID(idVal); parseErr == nil && parsed.Name != "" {
				nameVal = parsed.Name
				nameMissing = ""
				nameIsStr = true
			}
		}
		if !nameIsStr && nameMissing == "" {
			nameMissing = "account name is unresolved"
		}

		origin := fmt.Sprintf("predictedResources[%d]", idx)
		if nameMissing == "" && nameVal != "" {
			origin = fmt.Sprintf("account %s", nameVal)
		}
		propsRaw, _ := lookupMapCI(res, "properties")
		acc := snapshotAccount{
			origin:      origin,
			id:          idVal,
			idMissing:   idMissing,
			name:        nameVal,
			nameMissing: nameMissing,
			condMissing: condMissing,
			properties:  propsRaw,
		}
		if !idIsStr && acc.idMissing == "" {
			acc.idMissing = "account resource ID is unresolved"
		}
		inspectSnapshotAccountHosting(&acc)
		accounts = append(accounts, acc)
	}

	owningSubs := map[string]bool{}
	if validScopeSegment(subID) {
		owningSubs[strings.ToLower(subID)] = true
	}
	plan := onboarding.Plan{SubscriptionID: subID}
	if !validScopeSegment(subID) {
		plan.SkippedChecks = append(
			plan.SkippedChecks,
			onboarding.SkippedCheck("resource-plan", sourceLabel, "Foundry account"),
		)
	}

	var res byoSnapshotPlanResult
	if fallbackHosting {
		p.bindFallbackSnapshotResources(
			source, &plan, &res, accounts, confirmedPredictedIDs, conditionalPredictedIDs, owningSubs, sourceLabel,
		)
	} else {
		p.bindStandardSnapshotResources(
			source, selection, &plan, &res, doc.Outputs, accounts, incompleteAccountReasons,
			confirmedPredictedIDs, conditionalPredictedIDs, owningSubs, sourceLabel,
		)
	}

	plan.OwningSubscriptions = slices.Sorted(maps.Keys(owningSubs))
	res.plan = plan
	res.canSkipFederationRoleLookup = !plan.NeedsRoleAssignmentKeys() &&
		len(doc.Diagnostics) == 0 &&
		!hasRoleAssignment &&
		templateParameterHasValidDefault(source.armTemplate, "federatedIdentityRoleDefinitionId")
	return res, nil
}

func (p *FoundryProvisioningProvider) bindFallbackSnapshotResources(
	source *templateSource,
	plan *onboarding.Plan,
	res *byoSnapshotPlanResult,
	accounts []snapshotAccount,
	confirmedPredictedIDs, conditionalPredictedIDs, owningSubs map[string]bool,
	sourceLabel string,
) {
	type candidateEntry struct {
		acc *snapshotAccount
		cfg snapshotHostingConfig
	}
	var candidates []candidateEntry
	var invalidErrs []error

	for i := range accounts {
		acc := &accounts[i]
		invalidErrs = append(invalidErrs, acc.invalidErrors...)
		for _, cfg := range acc.configs {
			res.candidateCount++
			if cfg.confirmed && acc.condMissing == "" && acc.idMissing == "" {
				res.confirmedCount++
			}
			candidates = append(candidates, candidateEntry{acc: acc, cfg: cfg})
		}
	}

	if len(invalidErrs) > 0 {
		res.validationErr = errors.Join(invalidErrs...)
		return
	}
	if res.candidateCount == 0 {
		return
	}
	if res.confirmedCount > 1 || res.candidateCount > 1 {
		return
	}

	chosen := candidates[0]
	if chosen.acc.condMissing != "" {
		setMissingBYOPlan(
			plan,
			chosen.acc.origin,
			fmt.Sprintf("no unique local Foundry account/agentHostingConfigurations association at %s: %s",
				chosen.acc.origin, chosen.acc.condMissing),
			true,
		)
		return
	}

	applySnapshotAccountScope(plan, chosen.acc, owningSubs)
	netErr := bindSnapshotNetwork(source, plan, chosen.acc, confirmedPredictedIDs, conditionalPredictedIDs)
	if chosen.cfg.unresolved != "" || chosen.cfg.config == nil {
		res.validationErr = netErr
		setMissingBYOPlan(
			plan,
			chosen.acc.origin,
			"no unique local Foundry account/agentHostingConfigurations association: "+chosen.cfg.unresolved,
			false,
		)
		return
	}

	res.accountHostingProven = true
	cfgErr := bindSnapshotHostingConfig(
		plan, chosen.acc, chosen.cfg.config, nil, confirmedPredictedIDs, conditionalPredictedIDs, owningSubs,
	)
	res.validationErr = errors.Join(netErr, cfgErr)
}

func (p *FoundryProvisioningProvider) bindStandardSnapshotResources(
	source *templateSource,
	selection *parsedBYOHosting,
	plan *onboarding.Plan,
	res *byoSnapshotPlanResult,
	outputs map[string]any,
	accounts []snapshotAccount,
	incompleteAccountReasons []string,
	confirmedPredictedIDs, conditionalPredictedIDs, owningSubs map[string]bool,
	sourceLabel string,
) {
	outputName, outputUnresolved := extractSnapshotAccountNameOutput(outputs)
	var selectedAccount *snapshotAccount
	var reasons []string
	appendReason := func(items ...string) {
		for _, item := range items {
			if item != "" && !slices.Contains(reasons, item) {
				reasons = append(reasons, item)
			}
		}
	}

	if outputName != "" {
		var exactMatches, unknownNames []*snapshotAccount
		for i := range accounts {
			acc := &accounts[i]
			if acc.nameMissing != "" {
				unknownNames = append(unknownNames, acc)
			} else if strings.EqualFold(acc.name, outputName) {
				exactMatches = append(exactMatches, acc)
			}
		}
		switch {
		case len(exactMatches) == 1 && len(unknownNames) == 0 && len(incompleteAccountReasons) == 0:
			selectedAccount = exactMatches[0]
		case len(exactMatches) == 0:
			appendReason(fmt.Sprintf("AZURE_AI_ACCOUNT_NAME %q did not match a local Foundry account", outputName))
			for _, u := range unknownNames {
				appendReason(u.origin + ": " + u.nameMissing)
			}
			appendReason(incompleteAccountReasons...)
		default:
			appendReason(fmt.Sprintf(
				"AZURE_AI_ACCOUNT_NAME %q matched multiple or ambiguous Foundry account candidates", outputName,
			))
			for _, u := range unknownNames {
				appendReason(u.origin + ": " + u.nameMissing)
			}
			appendReason(incompleteAccountReasons...)
		}
	} else {
		var hostingAccounts []*snapshotAccount
		for i := range accounts {
			if !accounts[i].nonHosting {
				hostingAccounts = append(hostingAccounts, &accounts[i])
			}
		}
		if len(hostingAccounts) == 1 && len(incompleteAccountReasons) == 0 &&
			(outputUnresolved == "" || len(accounts) == 1) {
			selectedAccount = hostingAccounts[0]
		} else {
			appendReason(outputUnresolved)
			appendReason(incompleteAccountReasons...)
		}
	}

	if selectedAccount == nil {
		reason := "no unique local Foundry account/agentHostingConfigurations association"
		if len(reasons) > 0 {
			reason += ": " + strings.Join(reasons, "; ")
		}
		origin := sourceLabel
		if outputUnresolved != "" {
			origin = "AZURE_AI_ACCOUNT_NAME"
		}
		setMissingBYOPlan(plan, origin, reason, true)
		return
	}

	if len(selectedAccount.invalidErrors) > 0 {
		res.validationErr = errors.Join(selectedAccount.invalidErrors...)
		return
	}
	if selectedAccount.nonHosting || len(selectedAccount.configs) == 0 {
		setMissingBYOPlan(
			plan,
			selectedAccount.origin,
			fmt.Sprintf("selected Foundry account at %s has no ManagedCluster agentHostingConfigurations",
				selectedAccount.origin),
			true,
		)
		return
	}
	if selectedAccount.condMissing != "" {
		setMissingBYOPlan(
			plan,
			selectedAccount.origin,
			fmt.Sprintf("no unique local Foundry account/agentHostingConfigurations association at %s: %s",
				selectedAccount.origin, selectedAccount.condMissing),
			true,
		)
		return
	}

	applySnapshotAccountScope(plan, selectedAccount, owningSubs)
	netErr := bindSnapshotNetwork(source, plan, selectedAccount, confirmedPredictedIDs, conditionalPredictedIDs)

	if len(selectedAccount.configs) != 1 || selectedAccount.configs[0].unresolved != "" ||
		selectedAccount.configs[0].config == nil {
		res.validationErr = netErr
		reason := "no unique local Foundry account/agentHostingConfigurations association"
		if len(selectedAccount.configs) == 1 && selectedAccount.configs[0].unresolved != "" {
			reason += ": " + selectedAccount.configs[0].unresolved
		} else {
			reason += " at " + selectedAccount.origin
		}
		setMissingBYOPlan(plan, selectedAccount.origin, reason, false)
		return
	}

	res.accountHostingProven = true
	cfgErr := bindSnapshotHostingConfig(
		plan, selectedAccount, selectedAccount.configs[0].config, selection,
		confirmedPredictedIDs, conditionalPredictedIDs, owningSubs,
	)
	res.validationErr = errors.Join(netErr, cfgErr)
	if len(incompleteAccountReasons) == 0 {
		if len(accounts) == 1 {
			res.singleAccountHosting = true
		} else if plan.Workload.ID == "" && plan.Workload.Parent == "" {
			res.singleAccountHosting = !slices.ContainsFunc(accounts, func(other snapshotAccount) bool {
				return other.origin != selectedAccount.origin && !other.nonHosting
			})
		}
	}
}

func applySnapshotAccountScope(plan *onboarding.Plan, acc *snapshotAccount, owningSubs map[string]bool) {
	if acc.idMissing == "" && acc.id != "" {
		if parsed, err := arm.ParseResourceID(acc.id); err == nil && parsed.SubscriptionID != "" {
			plan.SubscriptionID = parsed.SubscriptionID
			owningSubs[strings.ToLower(parsed.SubscriptionID)] = true
			return
		}
	}
	plan.SkippedChecks = append(
		plan.SkippedChecks,
		onboarding.SkippedCheck("resource-refs", acc.origin, "Subscription"),
		onboarding.SkippedCheck("resource-plan", acc.origin, "Foundry account"),
	)
}

func bindSnapshotHostingConfig(
	plan *onboarding.Plan,
	acc *snapshotAccount,
	cfg map[string]any,
	selection *parsedBYOHosting,
	confirmedPredictedIDs, conditionalPredictedIDs, owningSubs map[string]bool,
) error {
	var errs []error
	var suppliedStorage, suppliedHosting, suppliedWorkload string
	if selection != nil {
		suppliedStorage = selection.storageID
		suppliedHosting = selection.hostingID
		suppliedWorkload = selection.workloadID
	}

	for _, entry := range []struct {
		field       string
		kind        string
		isCluster   bool
		suppliedRef string
		out         *onboarding.Resource
	}{
		{"clusterResourceId", "Microsoft.ContainerService/managedClusters", true, "", &plan.Cluster},
		{"storageAccountResourceId", "Microsoft.Storage/storageAccounts", false, suppliedStorage, &plan.Storage},
		{
			"hostingManagementIdentityResourceId",
			"Microsoft.ManagedIdentity/userAssignedIdentities",
			false,
			suppliedHosting,
			&plan.Hosting,
		},
		{
			"workloadIdentityResourceId",
			"Microsoft.ManagedIdentity/userAssignedIdentities",
			false,
			suppliedWorkload,
			&plan.Workload,
		},
	} {
		rawVal, present := lookupMapCI(cfg, entry.field)
		if !present {
			errs = append(errs, fmt.Errorf(
				"resource-refs: actual Foundry hosting configuration is missing %s at %s",
				entry.field, acc.origin,
			))
			continue
		}
		origin := fmt.Sprintf("%s at %s/properties.agentHostingConfigurations.%s",
			entry.kind, acc.origin, entry.field)
		id, missing, isStr := parseSnapshotString(rawVal)
		if !isStr {
			errs = append(errs, fmt.Errorf(
				"resource-refs: actual template %s resource ID must be a string", entry.kind,
			))
			*entry.out = onboarding.Resource{Origin: origin, Missing: "resource ID is not a string"}
			continue
		}
		if missing != "" {
			*entry.out = onboarding.Resource{Origin: origin, Missing: missing}
			continue
		}
		parsed, err := onboarding.ParseID(id, entry.kind)
		if err != nil {
			errs = append(errs, fmt.Errorf("resource-refs: actual template %s: %w", entry.kind, err))
			*entry.out = onboarding.Resource{ID: id, Origin: origin}
			continue
		}
		owningSubs[strings.ToLower(parsed.SubscriptionID)] = true
		key := strings.ToLower(id)

		res := onboarding.Resource{
			ID:     id,
			Parent: parsed.Parent.String(),
			Origin: origin,
		}
		if entry.isCluster {
			switch {
			case confirmedPredictedIDs[key]:
				res.Supplied = false
			case conditionalPredictedIDs[key]:
				res.Supplied = false
				res.LifecycleMissing = snapshotUnknownLifecycle
			default:
				res.Supplied = true
			}
		} else {
			switch {
			case confirmedPredictedIDs[key]:
				res.Supplied = false
			case !conditionalPredictedIDs[key] && selection != nil &&
				entry.suppliedRef != "" && strings.EqualFold(id, entry.suppliedRef):
				res.Supplied = true
			default:
				res.Supplied = false
				res.LifecycleMissing = snapshotUnknownLifecycle
			}
		}
		*entry.out = res
	}
	return errors.Join(errs...)
}

func bindSnapshotNetwork(
	source *templateSource,
	plan *onboarding.Plan,
	acc *snapshotAccount,
	confirmedPredictedIDs, conditionalPredictedIDs map[string]bool,
) error {
	propsMap, ok := acc.properties.(map[string]any)
	if !ok {
		return nil
	}
	rawInjections, found := lookupMapCI(propsMap, "networkInjections")
	if !found || rawInjections == nil {
		return nil
	}
	if _, missing, isStr := parseSnapshotString(rawInjections); isStr {
		reason := missing
		if reason == "" {
			reason = "networkInjections is not an array"
		}
		plan.AgentSubnet = onboarding.Resource{
			Origin:  acc.origin + "/networkInjections",
			Missing: "networkInjections cannot be resolved: " + reason,
		}
		return nil
	}
	items, ok := rawInjections.([]any)
	if !ok {
		plan.AgentSubnet = onboarding.Resource{
			Origin:  acc.origin + "/networkInjections",
			Missing: "networkInjections cannot be resolved: value is not an array",
		}
		return nil
	}

	const subnetKind = "Microsoft.Network/virtualNetworks/subnets"
	var errs []error
	for _, item := range items {
		injMap, isMap := item.(map[string]any)
		if !isMap {
			plan.AgentSubnet = onboarding.Resource{
				Origin:  acc.origin + "/networkInjections",
				Missing: "network injection entry is unresolved",
			}
			continue
		}
		scenarioRaw, _ := lookupMapCI(injMap, "scenario")
		scenario, scenarioMissing, scenarioIsStr := parseSnapshotString(scenarioRaw)
		if !scenarioIsStr {
			scenarioMissing = "scenario is not a string"
		}
		managedRaw, hasManaged := lookupMapCI(injMap, "useMicrosoftManagedNetwork")
		managed, managedIsBool := managedRaw.(bool)
		managedMissing := ""
		if !hasManaged || !managedIsBool {
			if _, mMissing, isStr := parseSnapshotString(managedRaw); isStr && mMissing != "" {
				managedMissing = mMissing
			} else {
				managedMissing = "useMicrosoftManagedNetwork is unresolved"
			}
		}
		if scenarioMissing != "" || (scenario == "agent" && managedMissing != "") {
			reason := strings.Trim(scenarioMissing+"; "+managedMissing, "; ")
			plan.AgentSubnet = onboarding.Resource{
				Origin:  acc.origin + "/networkInjections",
				Missing: reason,
			}
			continue
		}
		if scenario != "agent" || managed {
			continue
		}
		subnetRaw, _ := lookupMapCI(injMap, "subnetArmId")
		origin := subnetKind + " at " + acc.origin + "/networkInjections.subnetArmId"
		subnetID, subnetMissing, subnetIsStr := parseSnapshotString(subnetRaw)
		if !subnetIsStr {
			errs = append(errs, fmt.Errorf("resource-refs: actual template %s resource ID must be a string", subnetKind))
			plan.AgentSubnet = onboarding.Resource{Origin: origin, Missing: "subnetArmId is not a string"}
			continue
		}
		if subnetMissing != "" {
			plan.AgentSubnet = onboarding.Resource{Origin: origin, Missing: subnetMissing}
			continue
		}
		parsed, err := onboarding.ParseID(subnetID, subnetKind)
		if err != nil {
			errs = append(errs, fmt.Errorf("resource-refs: actual template %s: %w", subnetKind, err))
			plan.AgentSubnet = onboarding.Resource{ID: subnetID, Origin: origin}
			continue
		}
		key := strings.ToLower(subnetID)
		res := onboarding.Resource{
			ID:     subnetID,
			Parent: parsed.Parent.String(),
			Origin: origin,
		}
		switch {
		case confirmedPredictedIDs[key]:
			res.Supplied = false
		case !conditionalPredictedIDs[key] && isConfirmedSuppliedSubnet(source, subnetID):
			res.Supplied = true
		default:
			res.Supplied = false
			res.LifecycleMissing = snapshotUnknownSubnetLifecycle
		}
		plan.AgentSubnet = res
	}
	return errors.Join(errs...)
}

func isConfirmedSuppliedSubnet(source *templateSource, subnetID string) bool {
	createSubnet, isBool := byoParameterValue(source, "createAgentSubnet").(bool)
	if !isBool || createSubnet {
		return false
	}
	vnetID, _ := byoParameterValue(source, "vnetId").(string)
	subnetName, _ := byoParameterValue(source, "agentSubnetName").(string)
	if vnetID == "" || subnetName == "" {
		return false
	}
	return strings.EqualFold(vnetID+"/subnets/"+subnetName, subnetID)
}
