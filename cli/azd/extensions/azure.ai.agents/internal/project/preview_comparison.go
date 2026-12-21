// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"azureaiagent/internal/pkg/agents/agent_api"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"google.golang.org/protobuf/types/known/structpb"
)

type previewChange struct {
	Group     string `json:"group"`
	Path      string `json:"path"`
	Operation string `json:"operation"`
	Before    any    `json:"before,omitempty"`
	After     any    `json:"after,omitempty"`
}

type agentPreviewResult struct {
	Service        string                 `json:"service"`
	Agent          string                 `json:"agent"`
	Status         string                 `json:"status"`
	Changes        []previewChange        `json:"changes"`
	Unknown        []string               `json:"unknown"`
	Notes          []string               `json:"notes"`
	ContainerImage *previewContainerImage `json:"containerImage,omitempty"`
}

type previewContainerImage struct {
	Build *bool `json:"build"`
	Push  *bool `json:"push"`
}

type previewInputs struct {
	Unknown           []string
	ContainerImage    *previewContainerImage
	IgnoreImage       bool
	ImageChoice       string
	Declared          map[string]bool
	Description       *string
	ProtocolVersions  map[string]bool
	PublicEnvironment map[string]bool
	Secrets           []string
}

func comparePreviewRequest(
	service string, desired *agent_api.CreateAgentRequest, existing *agent_api.AgentObject, inputs previewInputs,
) (*azdext.ServiceDeployPreviewResult, error) {
	after, err := previewRequestState(desired)
	if err != nil {
		return nil, previewConfigurationError()
	}
	before := map[string]any{}
	if existing != nil {
		latest := existing.Versions.Latest
		// Inspect raw read-back before the typed projection omits removed fields.
		data, marshalErr := json.Marshal(latest.Definition)
		var raw struct {
			Kind   string                     `json:"kind"`
			Egress map[string]json.RawMessage `json:"egress_policy"`
		}
		if marshalErr == nil && json.Unmarshal(data, &raw) == nil && raw.Kind == "hosted" {
			for key := range raw.Egress {
				if strings.EqualFold(key, "mode") {
					return previewResponse(agentPreviewResult{
						Service: previewStructuralText(service), Agent: previewStructuralText(desired.Name),
						Status: "unknown", Changes: []previewChange{},
						Unknown: []string{"definition.egress_policy.mode"},
						Notes: []string{"The latest remote version contains removed egress_policy.mode. " +
							"Configure enforcement in its RAI policy and deploy a new latest version without inline mode. " +
							"Preview cannot treat this as unchanged or migrate policy intent automatically."},
					})
				}
			}
		}
		remote := &agent_api.CreateAgentRequest{
			Name:        existing.Name,
			Description: latest.Description, Metadata: latest.Metadata, Definition: latest.Definition,
			DigitalWorkerType: existing.DigitalWorkerType,
		}
		before, err = previewRequestState(remote)
		if err != nil {
			return nil, fmt.Errorf(
				"the Foundry service returned an invalid hosted-agent definition; preview cannot compare it")
		}
	}
	secrets := slices.Clone(inputs.Secrets)
	for _, state := range []map[string]any{before, after} {
		for path, value := range state {
			name, environment := strings.CutPrefix(path, "definition.environment_variables.")
			if environment && name != "AZURE_AI_MODEL_DEPLOYMENT_NAME" && !inputs.PublicEnvironment[name] {
				if text, ok := value.(string); ok {
					secrets = append(secrets, text)
				}
			}
		}
	}
	if inputs.Description != nil {
		after["description"] = *inputs.Description
	}
	if err := previewProtocolPresence(after, inputs.ProtocolVersions); err != nil {
		return nil, previewConfigurationError()
	}
	if err := previewProtocolPresence(before, inputs.ProtocolVersions); err != nil {
		return nil, fmt.Errorf("the Foundry service returned an invalid protocol definition; preview cannot compare it")
	}
	if inputs.Declared != nil {
		for path := range after {
			if !inputs.Declared[path] {
				// Normalization-only defaults are neither additions nor removals.
				delete(after, path)
				delete(before, path)
			}
		}
	}
	imageChoiceChanged := inputs.ImageChoice != "" && !reflect.DeepEqual(before[previewImagePath], inputs.ImageChoice)
	if inputs.IgnoreImage {
		delete(before, previewImagePath)
		delete(after, previewImagePath)
	}
	for _, secret := range slices.Clone(secrets) {
		if sanitized := redactPreviewURLs(secret); sanitized != secret {
			secrets = append(secrets, sanitized)
		}
	}
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	var replacements []string
	for _, secret := range secrets {
		if secret != "" {
			replacements = append(replacements, secret, previewRedactedValue)
		}
	}
	redactor := strings.NewReplacer(replacements...)
	clean := func(value string) string {
		return previewStructuralText(redactor.Replace(redactPreviewURLs(value)))
	}
	result := agentPreviewResult{
		Service: previewStructuralText(service), Agent: previewStructuralText(desired.Name),
		Status: "noChange", Changes: []previewChange{}, Unknown: []string{},
		Notes: []string{
			"Read-only comparison of the latest agent version; infrastructure and dependencies are not previewed.",
			"Configuration values are shown; resolved environment inputs and URL credentials are protected.",
			"Comparison is limited to metadata, protocols, resources, environment, model reference, " +
				"credential policy, and container image intent.",
			"Deploy creates a new agent version even when configuration has no changes.",
		},
	}
	keys := maps.Clone(before)
	maps.Copy(keys, after)
	for _, path := range slices.Sorted(maps.Keys(keys)) {
		if slices.Contains(inputs.Unknown, path) {
			continue
		}
		oldValue, oldExists := before[path]
		newValue, newExists := after[path]
		if oldExists == newExists && reflect.DeepEqual(oldValue, newValue) {
			continue
		}
		operation := "update"
		if !oldExists {
			operation = "add"
		} else if !newExists {
			operation = "remove"
		}
		change := previewChange{
			Group: previewFieldGroup(path), Path: previewStructuralText(path), Operation: operation,
		}
		if oldExists {
			change.Before = previewDisplayValue(path, oldValue, clean)
		}
		if newExists {
			change.After = previewDisplayValue(path, newValue, clean)
		}
		result.Changes = append(result.Changes, change)
	}
	containerChanged := (existing == nil && inputs.ContainerImage != nil) || imageChoiceChanged
	for _, change := range result.Changes {
		if change.Group == "containerImage" {
			containerChanged = true
		}
	}
	if containerChanged {
		result.ContainerImage = inputs.ContainerImage
	}
	if imageChoiceChanged {
		result.Unknown = append(result.Unknown, previewImagePath)
	}
	for _, path := range inputs.Unknown {
		if !containerChanged && (path == "containerImage.build" || path == "containerImage.push") {
			continue
		}
		if previewFieldGroup(path) != "" {
			result.Unknown = append(result.Unknown, previewStructuralText(path))
		}
	}
	slices.Sort(result.Unknown)
	result.Unknown = slices.Compact(result.Unknown)
	switch {
	case existing == nil:
		result.Status = "create"
	case len(result.Changes) > 0:
		result.Status = "update"
	case len(result.Unknown) > 0:
		result.Status = "unknown"
	}
	if len(result.Unknown) > 0 {
		result.Notes = append(result.Notes,
			"Resolve missing configuration inputs or select an image deployment strategy to compare these fields.")
	}
	return previewResponse(result)
}

func previewProtocolPresence(state map[string]any, versions map[string]bool) error {
	raw, exists := state["definition.protocol_versions"]
	if !exists || versions == nil {
		return nil
	}
	records, ok := raw.([]any)
	if !ok {
		return fmt.Errorf("invalid protocol records")
	}
	for _, record := range records {
		fields, ok := record.(map[string]any)
		if !ok {
			return fmt.Errorf("invalid protocol record")
		}
		protocol, ok := fields["protocol"].(string)
		if !ok {
			return fmt.Errorf("invalid protocol name")
		}
		if declared, tracked := versions[protocol]; tracked && !declared && fields["version"] == "" {
			delete(fields, "version")
		}
	}
	return nil
}

func previewRequestState(request *agent_api.CreateAgentRequest) (map[string]any, error) {
	data, err := json.Marshal(request.Definition)
	if err != nil {
		return nil, err
	}
	var definition agent_api.HostedAgentDefinition
	if err := json.Unmarshal(data, &definition); err != nil {
		return nil, err
	}
	if definition.Kind != agent_api.AgentKindHosted || definition.CPU == "" || definition.Memory == "" ||
		(definition.ContainerConfiguration == nil && definition.CodeConfiguration == nil) {
		return nil, fmt.Errorf("invalid hosted definition")
	}
	if definition.CodeConfiguration != nil {
		if definition.CodeConfiguration.Runtime == "" || len(definition.CodeConfiguration.EntryPoint) == 0 {
			return nil, fmt.Errorf("invalid code configuration")
		}
		// The service can expose its built image alongside the source code config.
		definition.ContainerConfiguration = nil
	} else if definition.ContainerConfiguration.Image == "" {
		return nil, fmt.Errorf("invalid container configuration")
	}
	if cpu, err := strconv.ParseFloat(definition.CPU, 64); err == nil {
		definition.CPU = strconv.FormatFloat(cpu, 'f', -1, 64)
	}
	slices.SortFunc(definition.ProtocolVersions, func(a, b agent_api.ProtocolVersionRecord) int {
		return strings.Compare(string(a.Protocol)+"/"+a.Version, string(b.Protocol)+"/"+b.Version)
	})
	definition.ProtocolVersions = slices.Compact(definition.ProtocolVersions)
	clone := *request
	clone.Definition = definition
	clone.AgentEndpoint = nil
	clone.AgentCard = nil
	data, err = json.Marshal(clone)
	if err != nil {
		return nil, err
	}
	var object map[string]any
	if err := json.Unmarshal(data, &object); err != nil {
		return nil, err
	}
	result := map[string]any{}
	flattenPreviewState("", object, result)
	for path := range result {
		if previewFieldGroup(path) == "" {
			delete(result, path)
		}
	}
	return result, nil
}

const previewRedactedValue = "[redacted]"

// previewStructuralText preserves identifiers without treating matching secret
// substrings as credentials, while still neutralizing URLs and terminal controls.
func previewStructuralText(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, redactPreviewURLs(value))
}

// previewDisplayValue sanitizes values after comparison without classifying
// ordinary in-scope properties as sensitive based on their field path.
func previewDisplayValue(path string, value any, clean func(string) string) any {
	if strings.HasPrefix(path, "definition.egress_policy.") {
		return previewRedactedValue
	}
	if previewFieldGroup(path) == "" {
		return previewRedactedValue
	}
	if path == "metadata.tags" {
		if text, ok := value.(string); ok {
			// Lists use a string-valued wire field; decode only actual string lists.
			var tags []any
			if json.Unmarshal([]byte(text), &tags) == nil && tags != nil {
				for i, item := range tags {
					tag, ok := item.(string)
					if !ok {
						return clean(text)
					}
					tags[i] = clean(tag)
				}
				return tags
			}
			return clean(text)
		}
	}
	switch typed := value.(type) {
	case string:
		if path == "name" {
			return previewStructuralText(typed)
		}
		return clean(typed)
	case []any:
		result := make([]any, len(typed))
		for i, item := range typed {
			result[i] = previewDisplayValue(path, item, clean)
		}
		return result
	case map[string]any:
		result := make(map[string]any, len(typed))
		for key, item := range typed {
			result[previewStructuralText(key)] = previewDisplayValue(path, item, clean)
		}
		return result
	default:
		return value
	}
}

func previewFieldGroup(path string) string {
	switch {
	case path == "definition.environment_variables.AZURE_AI_MODEL_DEPLOYMENT_NAME":
		return "modelDeployment"
	case strings.HasPrefix(path, "definition.environment_variables."):
		return "environmentVariables"
	case path == "definition.cpu" || path == "definition.memory":
		return "resources"
	case path == "definition.protocol_versions":
		return "protocols"
	case strings.HasPrefix(path, "definition.egress_policy."):
		return "credentialPolicy"
	case path == previewImagePath || path == "definition.container_configuration.registry_connection_id" ||
		path == "containerImage.build" || path == "containerImage.push":
		return "containerImage"
	case path == "name" || path == "description" || strings.HasPrefix(path, "metadata."):
		return "metadata"
	default:
		return ""
	}
}

func flattenPreviewState(prefix string, object map[string]any, result map[string]any) {
	for key, value := range object {
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		if nested, ok := value.(map[string]any); ok {
			flattenPreviewState(path, nested, result)
		} else {
			result[path] = value
		}
	}
}

var previewURLPattern = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s"'<>]+`)

func redactPreviewURLs(value string) string {
	return previewURLPattern.ReplaceAllStringFunc(value, func(raw string) string {
		parsed, err := url.Parse(raw)
		if err != nil {
			return "[redacted URL]"
		}
		parsed.User = nil
		parsed.RawQuery = ""
		parsed.ForceQuery = false
		parsed.Fragment = ""
		parsed.RawFragment = ""
		return parsed.String()
	})
}

func previewResponse(result agentPreviewResult) (*azdext.ServiceDeployPreviewResult, error) {
	var message bytes.Buffer
	if err := writeAgentPreview(&message, result); err != nil {
		return nil, err
	}
	data, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("cannot encode deployment preview")
	}
	var values map[string]any
	if err := json.Unmarshal(data, &values); err != nil {
		return nil, fmt.Errorf("cannot encode deployment preview data")
	}
	fields, err := structpb.NewStruct(values)
	if err != nil {
		return nil, fmt.Errorf("cannot encode deployment preview fields")
	}
	return &azdext.ServiceDeployPreviewResult{Message: message.String(), Data: fields}, nil
}

func writeAgentPreview(writer io.Writer, result agentPreviewResult) error {
	var message strings.Builder
	_, _ = fmt.Fprintf(&message, "Service: %s (agent: %s)\n", result.Service, result.Agent)
	switch result.Status {
	case "create":
		message.WriteString("Would create the hosted agent.\n")
	case "update":
		message.WriteString("Would update the hosted agent.\n")
	case "unknown":
		message.WriteString("Known configuration matches; some preview inputs are unresolved.\n")
	default:
		message.WriteString("No deployment configuration changes.\n")
	}
	for _, group := range []struct{ key, label string }{
		{"metadata", "Metadata"}, {"protocols", "Protocols"}, {"resources", "Resources"},
		{"environmentVariables", "Environment variables"}, {"modelDeployment", "Model deployment"},
		{"containerImage", "Container image"},
		{"credentialPolicy", "Credential policy (values redacted)"},
	} {
		shown := false
		for _, change := range result.Changes {
			if change.Group != group.key {
				continue
			}
			if !shown {
				_, _ = fmt.Fprintf(&message, "  %s:\n", group.label)
				shown = true
			}
			before, err := json.Marshal(change.Before)
			if err != nil {
				return fmt.Errorf("cannot encode deployment preview before value")
			}
			after, err := json.Marshal(change.After)
			if err != nil {
				return fmt.Errorf("cannot encode deployment preview after value")
			}
			_, _ = fmt.Fprintf(&message, "    %s: %s: ", change.Operation, change.Path)
			switch change.Operation {
			case "add":
				_, _ = fmt.Fprintf(&message, "%s\n", after)
			case "remove":
				_, _ = fmt.Fprintf(&message, "%s -> (removed)\n", before)
			default:
				_, _ = fmt.Fprintf(&message, "%s -> %s\n", before, after)
			}
		}
		if group.key == "containerImage" && result.ContainerImage != nil &&
			(result.ContainerImage.Build != nil || result.ContainerImage.Push != nil) {
			if !shown {
				_, _ = fmt.Fprintf(&message, "  %s:\n", group.label)
			}
			for _, operation := range []struct {
				label string
				value *bool
			}{{"build", result.ContainerImage.Build}, {"push", result.ContainerImage.Push}} {
				if operation.value != nil {
					_, _ = fmt.Fprintf(&message, "    %s: %t\n", operation.label, *operation.value)
				}
			}
		}
	}
	for _, unknown := range result.Unknown {
		_, _ = fmt.Fprintf(&message, "  unknown: %s\n", unknown)
	}
	for _, note := range result.Notes {
		_, _ = fmt.Fprintln(&message, note)
	}
	_, err := io.WriteString(writer, message.String())
	return err
}
