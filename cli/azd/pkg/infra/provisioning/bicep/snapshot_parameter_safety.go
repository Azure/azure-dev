// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"regexp"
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
	Template     *snapshotTemplateSchema `json:"template"`
	TemplateLink json.RawMessage         `json:"templateLink"`
	Parameters   map[string]struct {
		Value json.RawMessage `json:"value"`
	} `json:"parameters"`
}

type snapshotParameterInfo struct {
	name      string
	sensitive bool
	schema    *snapshotParameterSchema
}

func snapshotParameterIndex(schema *snapshotTemplateSchema) (map[string]snapshotParameterInfo, error) {
	entries := make(map[string]snapshotParameterInfo, len(schema.Parameters))
	classifier := snapshotSchemaClassifier{
		definitions: schema.Definitions,
		active:      make(map[string]bool),
		nonsecure:   make(map[string]bool),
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
	if err := checkNestedSnapshotResources(schema.Resources, index); err != nil {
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
	return template, sanitized, unresolved, nil
}

var snapshotParameterPassthrough = regexp.MustCompile(`(?i)^\[parameters\('([a-z_][a-z0-9_]*)'\)\]$`)

// Both ARM resource collections (arrays and symbolic-name objects) can contain inline deployments.
func checkNestedSnapshotResources(raw json.RawMessage, parent map[string]snapshotParameterInfo) error {
	raw = bytes.TrimSpace(raw)
	if !snapshotNonNull(raw) {
		return nil
	}
	var resources []snapshotDeploymentResource
	if raw[0] == '{' {
		var named map[string]snapshotDeploymentResource
		if err := json.Unmarshal(raw, &named); err != nil {
			return errUnsafeSnapshotParameters
		}
		for _, resource := range named {
			resources = append(resources, resource)
		}
	} else if err := json.Unmarshal(raw, &resources); err != nil {
		return errUnsafeSnapshotParameters
	}
	for _, resource := range resources {
		if err := checkNestedSnapshotResources(resource.Resources, parent); err != nil {
			return err
		}
		if !strings.EqualFold(resource.Type, "Microsoft.Resources/deployments") {
			continue
		}
		var deployment snapshotDeploymentProperties
		if json.Unmarshal(resource.Properties, &deployment) != nil || deployment.Template == nil ||
			snapshotNonNull(deployment.TemplateLink) {
			// A linked or opaque child template cannot be classified locally.
			return errUnsafeSnapshotParameters
		}
		child, err := snapshotParameterIndex(deployment.Template)
		if err != nil {
			return err
		}
		for _, info := range child {
			if info.sensitive && info.schema != nil && snapshotChildConfidentialValue(info.schema.Default, info.schema) {
				return errUnsafeSnapshotParameters
			}
		}
		for name, binding := range deployment.Parameters {
			info, known := child[strings.ToLower(name)]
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
			// Do not substitute an empty object or list: child resource conditions
			// and copy counts can depend on the original binding.
			return errUnsafeSnapshotParameters
		}
		if err := checkNestedSnapshotResources(deployment.Template.Resources, child); err != nil {
			return err
		}
	}
	return nil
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
	definitions map[string]*snapshotParameterSchema
	active      map[string]bool
	nonsecure   map[string]bool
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
		if !c.nonsecure[name] {
			c.active[name] = true
			secure := c.mayBeSecure(c.definitions[name])
			delete(c.active, name)
			if secure {
				return true
			}
			// Cache only fully checked definitions, not the schema that references them.
			c.nonsecure[name] = true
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
		for _, variant := range variants {
			if c.mayBeSecure(variant) {
				return true
			}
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
			for _, item := range items {
				if c.mayBeSecure(item) {
					return true
				}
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
