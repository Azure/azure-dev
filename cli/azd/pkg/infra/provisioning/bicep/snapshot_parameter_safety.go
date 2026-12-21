// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/azure/azure-dev/cli/azd/pkg/azure"
)

var errUnsafeSnapshotParameters = errors.New("cannot stage plaintext or unclassified secure parameter values")

type snapshotParameterSchema struct {
	Type                 string                              `json:"type"`
	Ref                  string                              `json:"$ref"`
	Secure               bool                                `json:"secure"`
	Default              json.RawMessage                     `json:"defaultValue"`
	Properties           map[string]*snapshotParameterSchema `json:"properties"`
	PatternProperties    map[string]*snapshotParameterSchema `json:"patternProperties"`
	AdditionalProperties json.RawMessage                     `json:"additionalProperties"`
	Items                json.RawMessage                     `json:"items"`
	PrefixItems          []*snapshotParameterSchema          `json:"prefixItems"`
	AllOf                []*snapshotParameterSchema          `json:"allOf"`
	AnyOf                []*snapshotParameterSchema          `json:"anyOf"`
	OneOf                []*snapshotParameterSchema          `json:"oneOf"`
	Discriminator        *struct {
		Mapping map[string]*snapshotParameterSchema `json:"mapping"`
	} `json:"discriminator"`
}

type snapshotTemplateSchema struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Parameters  map[string]*snapshotParameterSchema `json:"parameters"`
	Definitions map[string]*snapshotParameterSchema `json:"definitions"`
	Resources   json.RawMessage                     `json:"resources"`
}

type snapshotDeploymentResource struct {
	Type       string          `json:"type"`
	Resources  json.RawMessage `json:"resources"`
	Properties json.RawMessage `json:"properties"`
}

type snapshotDeploymentProperties struct {
	Template     *snapshotTemplateSchema    `json:"template"`
	TemplateLink json.RawMessage            `json:"templateLink"`
	Parameters   map[string]json.RawMessage `json:"parameters"`
}

type snapshotParameterInfo struct {
	name      string
	sensitive bool
	schema    *snapshotParameterSchema
}

func snapshotParameterIndex(schema *snapshotTemplateSchema) (map[string]snapshotParameterInfo, error) {
	entries := make(map[string]snapshotParameterInfo, len(schema.Parameters))
	classifier := snapshotSchemaClassifier{
		definitions:    schema.Definitions,
		active:         make(map[string]bool),
		knownNonSecure: make(map[string]bool),
	}
	for name, param := range schema.Parameters {
		key := strings.ToLower(name)
		if _, exists := entries[key]; exists {
			return nil, errUnsafeSnapshotParameters
		}
		sensitive := classifier.mayBeSecure(param)
		entries[key] = snapshotParameterInfo{name, sensitive, param}
	}
	return entries, nil
}

// Omit confidential root values from the snapshot, not from the actual deployment.
// Bicep represents them as unresolved external inputs without reading or writing the values.
func prepareSnapshotInputs(
	template azure.RawArmTemplate, params azure.ArmParameters,
) (azure.RawArmTemplate, azure.ArmParameters, map[string]bool, error) {
	var schema snapshotTemplateSchema
	if err := json.Unmarshal(template, &schema); err != nil {
		return nil, nil, nil, errUnsafeSnapshotParameters
	}
	index, err := snapshotParameterIndex(&schema)
	if err != nil {
		return nil, nil, nil, err
	}

	sanitized := maps.Clone(params)
	if sanitized == nil {
		sanitized = make(azure.ArmParameters)
	}
	unresolved := make(map[string]bool)
	overrides := make(map[string]bool, len(params))
	for name, param := range params {
		key := strings.ToLower(name)
		if overrides[key] {
			return nil, nil, nil, errUnsafeSnapshotParameters
		}
		overrides[key] = true
		info, known := index[key]
		if !known && param.Value != nil {
			return nil, nil, nil, errUnsafeSnapshotParameters
		}
		if info.sensitive && param.Value != nil && param.KeyVaultReference == nil {
			value, err := json.Marshal(param.Value)
			if err != nil {
				return nil, nil, nil, errUnsafeSnapshotParameters
			}
			if snapshotConfidentialValue(value, info.schema) {
				delete(sanitized, name)
				unresolved[info.name] = true
			}
		}
	}

	var doc map[string]json.RawMessage
	var declarations map[string]json.RawMessage
	var field string
	for key, info := range index {
		if !info.sensitive || info.schema == nil || !snapshotConfidentialValue(info.schema.Default, info.schema) {
			continue
		}
		if doc == nil {
			if err := json.Unmarshal(template, &doc); err != nil {
				return nil, nil, nil, errUnsafeSnapshotParameters
			}
			for name := range doc {
				if strings.EqualFold(name, "parameters") {
					if field != "" {
						return nil, nil, nil, errUnsafeSnapshotParameters
					}
					field = name
				}
			}
			if err := json.Unmarshal(doc[field], &declarations); err != nil {
				return nil, nil, nil, errUnsafeSnapshotParameters
			}
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(declarations[info.name], &fields); err != nil {
			return nil, nil, nil, errUnsafeSnapshotParameters
		}
		for name := range fields {
			if strings.EqualFold(name, "defaultValue") {
				delete(fields, name)
			}
		}
		declarations[info.name], err = json.Marshal(fields)
		if err != nil {
			return nil, nil, nil, errUnsafeSnapshotParameters
		}
		if !overrides[key] {
			unresolved[info.name] = true
		}
	}
	if doc != nil {
		doc[field], err = json.Marshal(declarations)
		if err != nil {
			return nil, nil, nil, errUnsafeSnapshotParameters
		}
		template, err = json.Marshal(doc)
		if err != nil {
			return nil, nil, nil, errUnsafeSnapshotParameters
		}
	}
	// The generated parameters are snapshot-only. Never let a generated name
	// shadow any declaration or actual deployment override.
	generated := make(map[string]json.RawMessage)
	nextInput := func() string {
		for i := len(generated); ; i++ {
			name := fmt.Sprintf("azdSnapshotSecure%d", i)
			key := strings.ToLower(name)
			if _, exists := index[key]; exists || overrides[key] {
				continue
			}
			if _, exists := generated[name]; exists {
				continue
			}
			generated[name] = json.RawMessage(`{"type":"secureString"}`)
			unresolved[name] = true
			return "[parameters('" + name + "')]"
		}
	}
	resources, err := prepareNestedSnapshotResources(schema.Resources, index, nextInput)
	if err != nil {
		return nil, nil, nil, err
	}
	if resources != nil {
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(template, &doc); err != nil {
			return nil, nil, nil, errUnsafeSnapshotParameters
		}
		resourceKey, err := snapshotFieldKey(doc, "resources")
		if err != nil {
			return nil, nil, nil, err
		}
		parameterKey, err := snapshotFieldKey(doc, "parameters")
		if err != nil {
			return nil, nil, nil, err
		}
		if snapshotNonNull(doc[parameterKey]) {
			var original map[string]json.RawMessage
			if err := json.Unmarshal(doc[parameterKey], &original); err != nil {
				return nil, nil, nil, errUnsafeSnapshotParameters
			}
			maps.Copy(generated, original)
		}
		doc[resourceKey] = resources
		doc[parameterKey], err = json.Marshal(generated)
		if err != nil {
			return nil, nil, nil, errUnsafeSnapshotParameters
		}
		template, err = json.Marshal(doc)
		if err != nil {
			return nil, nil, nil, errUnsafeSnapshotParameters
		}
	}
	return template, sanitized, unresolved, nil
}

var snapshotParameterPassthrough = regexp.MustCompile(`(?i)^\[parameters\('([a-z_][a-z0-9_]*)'\)\]$`)

// A nil result means the original collection is safe and unchanged.
func prepareNestedSnapshotResources(
	raw json.RawMessage, parent map[string]snapshotParameterInfo, nextInput func() string,
) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if !snapshotNonNull(raw) {
		return nil, nil
	}
	changed := false
	if raw[0] == '{' {
		var resources map[string]json.RawMessage
		if err := json.Unmarshal(raw, &resources); err != nil {
			return nil, errUnsafeSnapshotParameters
		}
		for _, name := range slices.Sorted(maps.Keys(resources)) {
			resource, err := prepareNestedSnapshotResource(resources[name], parent, nextInput)
			if err != nil {
				return nil, err
			}
			if resource != nil {
				resources[name] = resource
				changed = true
			}
		}
		if changed {
			return json.Marshal(resources)
		}
		return nil, nil
	}
	var resources []json.RawMessage
	if err := json.Unmarshal(raw, &resources); err != nil {
		return nil, errUnsafeSnapshotParameters
	}
	for i, original := range resources {
		resource, err := prepareNestedSnapshotResource(original, parent, nextInput)
		if err != nil {
			return nil, err
		}
		if resource != nil {
			resources[i] = resource
			changed = true
		}
	}
	if changed {
		return json.Marshal(resources)
	}
	return nil, nil
}

func prepareNestedSnapshotResource(
	raw json.RawMessage, parent map[string]snapshotParameterInfo, nextInput func() string,
) (json.RawMessage, error) {
	var resource snapshotDeploymentResource
	if err := json.Unmarshal(raw, &resource); err != nil {
		return nil, errUnsafeSnapshotParameters
	}
	// A synthetic root parameter may only be used in a root-level deployment's
	// bindings. Do not refer to it across a child template's parameter scope.
	if _, err := prepareNestedSnapshotResources(resource.Resources, parent, nil); err != nil {
		return nil, err
	}
	if !strings.EqualFold(resource.Type, "Microsoft.Resources/deployments") {
		return nil, nil
	}
	var deployment snapshotDeploymentProperties
	if json.Unmarshal(resource.Properties, &deployment) != nil || deployment.Template == nil ||
		snapshotNonNull(deployment.TemplateLink) {
		return nil, errUnsafeSnapshotParameters
	}
	child, err := snapshotParameterIndex(deployment.Template)
	if err != nil {
		return nil, err
	}
	for _, info := range child {
		if info.sensitive && info.schema != nil && snapshotChildConfidentialValue(info.schema.Default, info.schema) {
			return nil, errUnsafeSnapshotParameters
		}
	}

	changed := false
	seen := make(map[string]bool, len(deployment.Parameters))
	for _, name := range slices.Sorted(maps.Keys(deployment.Parameters)) {
		key := strings.ToLower(name)
		if seen[key] {
			return nil, errUnsafeSnapshotParameters
		}
		seen[key] = true
		bindingRaw := deployment.Parameters[name]
		var binding struct{ Value json.RawMessage }
		if err := json.Unmarshal(bindingRaw, &binding); err != nil {
			return nil, errUnsafeSnapshotParameters
		}
		info, known := child[key]
		if !snapshotNonNull(binding.Value) ||
			(known && (!info.sensitive || !snapshotChildConfidentialValue(binding.Value, info.schema))) {
			continue
		}
		// A direct reference to an already classified secure parent carries no literal.
		var expression string
		if known && json.Unmarshal(binding.Value, &expression) == nil {
			match := snapshotParameterPassthrough.FindStringSubmatch(expression)
			if len(match) == 2 && parent[strings.ToLower(match[1])].sensitive {
				continue
			}
		}
		if nextInput == nil || !known || key != "secrets" || deployment.Template.Metadata.Name != "Container Apps" ||
			info.schema == nil || !strings.EqualFold(info.schema.Type, "secureObject") {
			return nil, errUnsafeSnapshotParameters
		}
		value, err := snapshotScaffoldSecrets(binding.Value, parent, nextInput)
		if err != nil {
			return nil, err
		}
		// Replace the complete binding: do not copy the original expressions.
		deployment.Parameters[name], err = json.Marshal(map[string]json.RawMessage{"value": value})
		if err != nil {
			return nil, errUnsafeSnapshotParameters
		}
		changed = true
	}
	if _, err := prepareNestedSnapshotResources(deployment.Template.Resources, child, nil); err != nil {
		return nil, err
	}
	if !changed {
		return nil, nil
	}
	parameters, err := json.Marshal(deployment.Parameters)
	if err != nil {
		return nil, errUnsafeSnapshotParameters
	}
	props, err := replaceSnapshotField(resource.Properties, "parameters", parameters)
	if err != nil {
		return nil, err
	}
	return replaceSnapshotField(raw, "properties", props)
}

func replaceSnapshotField(raw json.RawMessage, field string, value json.RawMessage) (json.RawMessage, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, errUnsafeSnapshotParameters
	}
	key, err := snapshotFieldKey(doc, field)
	if err != nil || doc[key] == nil {
		return nil, errUnsafeSnapshotParameters
	}
	doc[key] = value
	return json.Marshal(doc)
}

func snapshotFieldKey(doc map[string]json.RawMessage, field string) (string, error) {
	var key string
	for name := range doc {
		if strings.EqualFold(name, field) {
			if key != "" {
				return "", errUnsafeSnapshotParameters
			}
			key = name
		}
	}
	if key == "" {
		return field, nil
	}
	return key, nil
}

var snapshotSecretName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,253}$`)

func snapshotScaffoldSecrets(
	raw json.RawMessage, parent map[string]snapshotParameterInfo, nextInput func() string,
) (json.RawMessage, error) {
	var wrapper map[string]json.RawMessage
	if json.Unmarshal(raw, &wrapper) != nil || len(wrapper) != 1 {
		return nil, errUnsafeSnapshotParameters
	}
	var list []map[string]string
	if json.Unmarshal(wrapper["secureList"], &list) != nil || len(list) == 0 {
		return nil, errUnsafeSnapshotParameters
	}
	for _, entry := range list {
		if !snapshotSecretName.MatchString(entry["name"]) {
			return nil, errUnsafeSnapshotParameters
		}
		switch {
		case len(entry) == 2 && snapshotScaffoldValue(entry["value"], parent):
			entry["value"] = nextInput()
		case len(entry) == 3 && snapshotScaffoldParam(entry["identity"], parent, false) &&
			snapshotScaffoldParam(entry["keyVaultUrl"], parent, false):
			entry["identity"], entry["keyVaultUrl"] = nextInput(), nextInput()
		default:
			return nil, errUnsafeSnapshotParameters
		}
	}
	// Preserve entry order, count, and reference names. Values remain unknown,
	// rather than becoming empty strings or otherwise misleading the evaluator.
	return json.Marshal(map[string][]map[string]string{"secureList": list})
}

// Allow only expressions with known root parameter dependencies. Omitting
// an expression does not remove template variables it might otherwise read.
var (
	snapshotScaffoldParamCall = regexp.MustCompile(`(?i)parameters\('([a-z_][a-z0-9_]*)'\)`)
	snapshotScaffoldFormat    = regexp.MustCompile(
		`(?i)^\[format\('(?:[^']|'')*'((?:,\s*parameters\('[a-z_][a-z0-9_]*'\))+)\)\]$`,
	)
)

func snapshotScaffoldValue(expression string, parent map[string]snapshotParameterInfo) bool {
	if snapshotScaffoldParam(expression, parent, true) {
		return true
	}
	format := snapshotScaffoldFormat.FindStringSubmatch(expression)
	if len(format) != 2 {
		return false
	}
	// Inspect only the captured arguments. The format string and expression
	// are both discarded, not staged.
	for _, arg := range snapshotScaffoldParamCall.FindAllStringSubmatch(format[1], -1) {
		if !snapshotScaffoldRootParam(arg[1], parent, true) {
			return false
		}
	}
	return true
}

func snapshotScaffoldParam(
	expression string, parent map[string]snapshotParameterInfo, secure bool,
) bool {
	match := snapshotParameterPassthrough.FindStringSubmatch(expression)
	return len(match) == 2 && snapshotScaffoldRootParam(match[1], parent, secure)
}

func snapshotScaffoldRootParam(name string, parent map[string]snapshotParameterInfo, secure bool) bool {
	info, known := parent[strings.ToLower(name)]
	if !known || info.schema == nil {
		return false
	}
	protectedString := info.sensitive && strings.EqualFold(info.schema.Type, "secureString")
	ordinaryString := !info.sensitive && strings.EqualFold(info.schema.Type, "string")
	if !protectedString && (secure || !ordinaryString) {
		return false
	}
	// Leave bindings with potentially computed defaults to server validation.
	if !snapshotNonNull(info.schema.Default) {
		return true
	}
	var literal string
	return json.Unmarshal(info.schema.Default, &literal) == nil &&
		(!strings.HasPrefix(literal, "[") || strings.HasPrefix(literal, "[["))
}

func snapshotNonNull(raw json.RawMessage) bool {
	value := bytes.TrimSpace(raw)
	return len(value) != 0 && !bytes.Equal(value, []byte("null"))
}

func snapshotConfidentialValue(raw json.RawMessage, schema *snapshotParameterSchema) bool {
	if !snapshotNonNull(raw) {
		return false
	}
	if schema != nil {
		switch strings.ToLower(schema.Type) {
		case "securestring":
			return !bytes.Equal(bytes.TrimSpace(raw), []byte(`""`))
		case "secureobject":
			var value map[string]json.RawMessage
			return json.Unmarshal(raw, &value) != nil || len(value) != 0
		}
	}
	return true
}

// snapshotChildConfidentialValue also accepts empty container literals whose
// keys are fixed by the child schema or the Container Apps scaffold.
// It does not evaluate ARM expressions.
func snapshotChildConfidentialValue(raw json.RawMessage, schema *snapshotParameterSchema) bool {
	if !snapshotConfidentialValue(raw, schema) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	return !snapshotEmptyContainer(decoder, schema)
}

func snapshotEmptyContainer(decoder *json.Decoder, schema *snapshotParameterSchema) bool {
	if schema == nil || schema.Ref != "" {
		return false
	}
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	kind := strings.ToLower(schema.Type)
	switch kind {
	case "array":
		if token != json.Delim('[') || decoder.More() {
			return false
		}
		close, err := decoder.Token()
		return err == nil && close == json.Delim(']')
	case "object", "secureobject":
		if token != json.Delim('{') {
			return false
		}
		seen := make(map[string]bool)
		for decoder.More() {
			field, err := decoder.Token()
			name, ok := field.(string)
			if err != nil || !ok || seen[name] {
				return false
			}
			member := schema.Properties[name]
			// The Container Apps scaffold passes an untyped secureObject wrapper.
			// Only its fixed key with an empty array is safe without a child schema.
			if kind == "secureobject" && len(schema.Properties) == 0 && name == "secureList" {
				member = &snapshotParameterSchema{Type: "array"}
			}
			if !snapshotEmptyContainer(decoder, member) {
				return false
			}
			seen[name] = true
		}
		close, err := decoder.Token()
		return err == nil && close == json.Delim('}')
	default:
		return false
	}
}

type snapshotSchemaClassifier struct {
	definitions    map[string]*snapshotParameterSchema
	active         map[string]bool
	knownNonSecure map[string]bool
}

func (c *snapshotSchemaClassifier) mayBeSecure(schema *snapshotParameterSchema) bool {
	if schema == nil || schema.Secure {
		return true
	}
	switch strings.ToLower(schema.Type) {
	case "securestring", "secureobject":
		return true
	case "", "string", "int", "bool", "array", "object", "number", "null":
		// Inspect the remaining shape, including references and nested members.
	default:
		return true
	}

	if schema.Ref != "" {
		ptr, err := url.PathUnescape(schema.Ref)
		name, local := strings.CutPrefix(ptr, "#/definitions/")
		if err != nil || !local || name == "" || strings.Contains(name, "/") {
			return true
		}
		name = strings.NewReplacer("~1", "/", "~0", "~").Replace(name)
		if c.active[name] {
			return true
		}
		if !c.knownNonSecure[name] {
			c.active[name] = true
			secure := c.mayBeSecure(c.definitions[name])
			delete(c.active, name)
			if secure {
				return true
			}
			// Cache only fully checked definitions, not the schema that references them.
			c.knownNonSecure[name] = true
		}
	}
	for _, members := range []map[string]*snapshotParameterSchema{schema.Properties, schema.PatternProperties} {
		for _, member := range members {
			if c.mayBeSecure(member) {
				return true
			}
		}
	}
	if schema.Discriminator != nil {
		for _, variant := range schema.Discriminator.Mapping {
			if c.mayBeSecure(variant) {
				return true
			}
		}
	}
	for _, variants := range [][]*snapshotParameterSchema{schema.PrefixItems, schema.AllOf, schema.AnyOf, schema.OneOf} {
		if slices.ContainsFunc(variants, c.mayBeSecure) {
			return true
		}
	}
	for _, raw := range []json.RawMessage{schema.Items, schema.AdditionalProperties} {
		raw = bytes.TrimSpace(raw)
		if !snapshotNonNull(raw) || bytes.Equal(raw, []byte("true")) || bytes.Equal(raw, []byte("false")) {
			continue
		}
		if raw[0] == '[' {
			var items []*snapshotParameterSchema
			if json.Unmarshal(raw, &items) != nil {
				return true
			}
			if slices.ContainsFunc(items, c.mayBeSecure) {
				return true
			}
			continue
		}
		var member snapshotParameterSchema
		if json.Unmarshal(raw, &member) != nil || c.mayBeSecure(&member) {
			return true
		}
	}
	return false
}
