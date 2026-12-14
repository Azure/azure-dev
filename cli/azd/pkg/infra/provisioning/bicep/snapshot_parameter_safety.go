// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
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

// Secure values and secure defaults must not reach disk, even in a private directory.
func checkSnapshotParameterSafety(template azure.RawArmTemplate, params azure.ArmParameters) error {
	var schema struct {
		Parameters  map[string]*snapshotParameterSchema `json:"parameters"`
		Definitions map[string]*snapshotParameterSchema `json:"definitions"`
	}
	if err := json.Unmarshal(template, &schema); err != nil {
		return errUnsafeSnapshotParameters
	}
	sensitive := make(map[string]bool, len(schema.Parameters))
	for name, param := range schema.Parameters {
		key := strings.ToLower(name)
		mayBeSecure := snapshotMayBeSecure(param, schema.Definitions, make(map[string]bool))
		sensitive[key] = sensitive[key] || mayBeSecure
		if param != nil && mayBeSecure && snapshotNonNull(param.Default) {
			return errUnsafeSnapshotParameters
		}
	}
	for name, value := range params {
		secure, known := sensitive[strings.ToLower(name)]
		if value.Value != nil && (secure || !known) {
			return errUnsafeSnapshotParameters
		}
	}
	return nil
}

func snapshotNonNull(raw json.RawMessage) bool {
	value := bytes.TrimSpace(raw)
	return len(value) != 0 && !bytes.Equal(value, []byte("null"))
}

func snapshotMayBeSecure(
	schema *snapshotParameterSchema, definitions map[string]*snapshotParameterSchema, active map[string]bool,
) bool {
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
		if active[name] {
			return true
		}
		active[name] = true
		secure := snapshotMayBeSecure(definitions[name], definitions, active)
		delete(active, name)
		if secure {
			return true
		}
	}
	for _, members := range []map[string]*snapshotParameterSchema{schema.Properties, schema.PatternProperties} {
		for _, member := range members {
			if snapshotMayBeSecure(member, definitions, active) {
				return true
			}
		}
	}
	if schema.Discriminator != nil {
		for _, variant := range schema.Discriminator.Mapping {
			if snapshotMayBeSecure(variant, definitions, active) {
				return true
			}
		}
	}
	for _, variants := range [][]*snapshotParameterSchema{schema.PrefixItems, schema.AllOf, schema.AnyOf, schema.OneOf} {
		for _, variant := range variants {
			if snapshotMayBeSecure(variant, definitions, active) {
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
				if snapshotMayBeSecure(item, definitions, active) {
					return true
				}
			}
			continue
		}
		var member snapshotParameterSchema
		if json.Unmarshal(raw, &member) != nil || snapshotMayBeSecure(&member, definitions, active) {
			return true
		}
	}
	return false
}
