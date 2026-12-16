// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package filerefs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"

	"github.com/azure/azure-dev/cli/shared/foundry/ferrors"
	"go.yaml.in/yaml/v3"
)

const (
	defaultMaxYAMLNodes       = 100_000
	defaultMaxYAMLDepth       = 128
	defaultMaxYAMLMappingKeys = 1_024
)

var (
	utf8BOM = []byte{0xEF, 0xBB, 0xBF}

	// yamlLinePattern extracts only numeric line numbers from yaml/v3 single-line and multi-line
	// errors so file contents, anchor names, and raw parser strings are never echoed.
	yamlLinePattern = regexp.MustCompile(`(?m)(?:^yaml: |^\s+)line ([0-9]+):`)
)

type yamlScalarKey struct {
	tag   string
	value string
}

func decodeSingleObject(
	data []byte,
	displayPath string,
	fileLabel string,
	remainingNodes *int,
) (map[string]any, error) {
	trimmed := bytes.TrimPrefix(data, utf8BOM)

	var doc yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(trimmed))
	if err := decoder.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, ferrors.InvalidFileRefValidation(
				fmt.Sprintf("%s %q is empty or not a mapping", fileLabel, displayPath),
				"The referenced file must contain a YAML or JSON object.",
			)
		}
		message := fmt.Sprintf("%s %q is not a valid YAML or JSON object", fileLabel, displayPath)
		message += formatYAMLLineSuffix(err)
		return nil, ferrors.InvalidFileRefValidation(
			message,
			"Fix the file so it parses as a YAML or JSON object.",
		)
	}

	var trailing yaml.Node
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		message := fmt.Sprintf("%s %q must contain exactly one YAML or JSON object", fileLabel, displayPath)
		if err != nil {
			message += "; trailing YAML or JSON is invalid" + formatYAMLLineSuffix(err)
		}
		return nil, ferrors.InvalidFileRefValidation(
			message,
			"Remove additional documents or trailing content from the referenced file.",
		)
	}

	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return nil, ferrors.InvalidFileRefValidation(
			fmt.Sprintf("%s %q is empty or not a mapping", fileLabel, displayPath),
			"The referenced file must contain a YAML or JSON object.",
		)
	}
	rootNode := doc.Content[0]
	if rootNode.Kind == yaml.ScalarNode && rootNode.Tag == "!!null" {
		return nil, ferrors.InvalidFileRefValidation(
			fmt.Sprintf("%s %q is empty or not a mapping", fileLabel, displayPath),
			"The referenced file must contain a YAML or JSON object.",
		)
	}
	if rootNode.Kind != yaml.MappingNode {
		message := fmt.Sprintf("%s %q is not a valid YAML or JSON object", fileLabel, displayPath)
		if rootNode.Line > 0 {
			message += fmt.Sprintf(" at line %d", rootNode.Line)
		}
		return nil, ferrors.InvalidFileRefValidation(
			message,
			"Fix the file so it parses as a YAML or JSON object.",
		)
	}

	budget := defaultMaxYAMLNodes
	if remainingNodes != nil {
		budget = *remainingNodes
	}
	if err := validateYAMLNode(
		rootNode,
		0,
		&budget,
		make(map[*yaml.Node]struct{}),
		displayPath,
		fileLabel,
	); err != nil {
		return nil, err
	}
	if remainingNodes != nil {
		*remainingNodes = budget
	}

	var out map[string]any
	if err := doc.Decode(&out); err != nil {
		message := fmt.Sprintf("%s %q is not a valid YAML or JSON object", fileLabel, displayPath)
		message += formatYAMLLineSuffix(err)
		return nil, ferrors.InvalidFileRefValidation(
			message,
			"Fix the file so it parses as a YAML or JSON object.",
		)
	}
	if out == nil {
		return map[string]any{}, nil
	}
	return out, nil
}

// validateYAMLNode bounds nesting depth, per-mapping key count (preventing quadratic duplicate-key
// scans in yaml/v3), expanded node count (including aliases), cyclic YAML aliases, and duplicate
// scalar mapping keys in linear time before yaml/v3 decodes into Go maps.
func validateYAMLNode(
	node *yaml.Node,
	depth int,
	remainingNodes *int,
	activeAliases map[*yaml.Node]struct{},
	displayPath string,
	fileLabel string,
) error {
	if node == nil {
		return nil
	}
	if depth > defaultMaxYAMLDepth {
		return ferrors.InvalidFileRefValidation(
			fmt.Sprintf(
				"%s %q exceeds maximum YAML or JSON nesting depth of %d",
				fileLabel,
				displayPath,
				defaultMaxYAMLDepth,
			),
			"Reduce nesting depth in the referenced file.",
		)
	}
	*remainingNodes--
	if *remainingNodes < 0 {
		return ferrors.InvalidFileRefValidation(
			fmt.Sprintf("%s %q exceeds maximum allowed YAML or JSON complexity budget", fileLabel, displayPath),
			"Reduce document size or alias expansion in the referenced file.",
		)
	}

	if node.Anchor != "" {
		if _, active := activeAliases[node]; active {
			return cyclicYAMLAliasError(displayPath, fileLabel)
		}
		activeAliases[node] = struct{}{}
		defer delete(activeAliases, node)
	}

	switch node.Kind {
	case yaml.AliasNode:
		if node.Alias != nil {
			if _, active := activeAliases[node.Alias]; active {
				return cyclicYAMLAliasError(displayPath, fileLabel)
			}
			if node.Alias.Anchor == "" {
				activeAliases[node.Alias] = struct{}{}
				defer delete(activeAliases, node.Alias)
			}
			return validateYAMLNode(
				node.Alias,
				depth+1,
				remainingNodes,
				activeAliases,
				displayPath,
				fileLabel,
			)
		}
		return nil
	case yaml.MappingNode:
		if len(node.Content)%2 != 0 {
			return ferrors.InvalidFileRefValidation(
				fmt.Sprintf("%s %q is not a valid YAML or JSON object", fileLabel, displayPath),
				"Fix the file so it parses as a YAML or JSON object.",
			)
		}
		keyCount := len(node.Content) / 2
		if keyCount > defaultMaxYAMLMappingKeys {
			return ferrors.InvalidFileRefValidation(
				fmt.Sprintf(
					"%s %q exceeds maximum mapping key count of %d",
					fileLabel,
					displayPath,
					defaultMaxYAMLMappingKeys,
				),
				"Reduce the number of keys in a single YAML or JSON object.",
			)
		}
		seen := make(map[yamlScalarKey]struct{}, keyCount)
		for i := 0; i < len(node.Content); i += 2 {
			keyNode := node.Content[i]
			valNode := node.Content[i+1]
			if keyNode.Kind == yaml.ScalarNode {
				k := yamlScalarKey{tag: keyNode.Tag, value: keyNode.Value}
				if _, dup := seen[k]; dup {
					message := fmt.Sprintf("%s %q is not a valid YAML or JSON object", fileLabel, displayPath)
					if keyNode.Line > 0 {
						message += fmt.Sprintf(" at line %d", keyNode.Line)
					}
					return ferrors.InvalidFileRefValidation(
						message,
						"Remove duplicate keys so the file parses as a valid YAML or JSON object.",
					)
				}
				seen[k] = struct{}{}
			}
			if err := validateYAMLNode(
				keyNode,
				depth+1,
				remainingNodes,
				activeAliases,
				displayPath,
				fileLabel,
			); err != nil {
				return err
			}
			if err := validateYAMLNode(
				valNode,
				depth+1,
				remainingNodes,
				activeAliases,
				displayPath,
				fileLabel,
			); err != nil {
				return err
			}
		}
		return nil
	case yaml.SequenceNode:
		for _, child := range node.Content {
			if err := validateYAMLNode(
				child,
				depth+1,
				remainingNodes,
				activeAliases,
				displayPath,
				fileLabel,
			); err != nil {
				return err
			}
		}
		return nil
	default:
		return nil
	}
}

func cyclicYAMLAliasError(displayPath, fileLabel string) *ferrors.Error {
	return ferrors.InvalidFileRefValidation(
		fmt.Sprintf("%s %q contains a cyclic YAML alias", fileLabel, displayPath),
		"Remove the circular YAML alias reference in the referenced file.",
	)
}

func formatYAMLLineSuffix(err error) string {
	if err == nil {
		return ""
	}
	if match := yamlLinePattern.FindStringSubmatch(err.Error()); len(match) == 2 {
		return " at line " + match[1]
	}
	return ""
}
