// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/pkg/agents/agent_yaml"
	"azureaiagent/internal/pkg/agents/agentkind"
	"azureaiagent/internal/pkg/containerref"
	"azureaiagent/internal/pkg/paths"
	"azureaiagent/internal/pkg/projectconfig"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/foundry"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/braydonk/yaml"
	referenceYAML "go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/types/known/structpb"
)

// AgentDefinitionSource identifies where a loaded agent definition came from.
type AgentDefinitionSource int

const (
	// AgentDefinitionSourceInline means the definition was read from the agent
	// service entry's service-level (inline) properties — the unified shape.
	AgentDefinitionSourceInline AgentDefinitionSource = iota
	// AgentDefinitionSourceLegacyConfig is retained for compatibility with
	// callers that report historical source shapes. Runtime loading rejects it.
	AgentDefinitionSourceLegacyConfig
	// AgentDefinitionSourceDisk is retained for compatibility with callers that
	// report historical source shapes. Runtime loading rejects it.
	AgentDefinitionSourceDisk
)

// IsLegacy reports whether the source is one of the deprecated shapes (a
// config-nested entry or an on-disk agent.yaml) that callers should warn about.
func (s AgentDefinitionSource) IsLegacy() bool {
	return s == AgentDefinitionSourceLegacyConfig || s == AgentDefinitionSourceDisk
}

// MigrationGuideURL points at guidance for migrating older Foundry agent
// projects onto the unified azure.yaml shape.
const MigrationGuideURL = "https://github.com/Azure/azure-dev/tree/main/cli/azd/extensions/" +
	"azure.ai.agents#migrating-legacy-agent-configuration"

var legacyAgentShapeWarnOnce sync.Once

// WarnLegacyAgentShape prints a one-time deprecation warning when an agent
// definition is read from a deprecated shape — an on-disk agent.yaml or the
// config-nested azure.ai.agent service entry — rather than from the unified
// service-level properties. azd keeps reading the old shape during the
// deprecation window; the warning points the user at the migration guide.
func WarnLegacyAgentShape(source AgentDefinitionSource) {
	if !source.IsLegacy() {
		return
	}
	legacyAgentShapeWarnOnce.Do(func() {
		detail := "the deprecated config-nested azure.ai.agent shape"
		if source == AgentDefinitionSourceDisk {
			detail = "an on-disk agent.yaml/agent.yml"
		}
		fmt.Fprintf(os.Stderr,
			"WARNING: this project uses %s. azd still reads it, but the shape is deprecated; "+
				"re-run `azd ai agent init` to move the agent definition into azure.yaml. See %s\n",
			detail, MigrationGuideURL,
		)
	})
}

// WarnOrphanedConfigEnv warns when a service still declares
// environment variables under the deprecated config-nested env:
// block. azd reads service environment values only from the
// service-level env:, so anything left under config: is ignored by
// both `azd ai agent run` and deploy.
//
// Unlike the deprecated environmentVariables list, nothing migrates
// config.env and no azd command ever wrote it, so without this the
// values would disappear with no other signal.
func WarnOrphanedConfigEnv(svc *azdext.ServiceConfig) {
	names := orphanedConfigEnvNames(svc)
	if len(names) == 0 {
		return
	}
	fmt.Printf("%s\n", output.WithWarningFormat(
		"WARNING: service %q sets %s under the deprecated `config: "+
			"env:` block, which is no longer read and will be "+
			"ignored. Move them to the service-level `env:` so they "+
			"apply to both run and deploy. See %s",
		svc.GetName(), strings.Join(names, ", "), MigrationGuideURL,
	))
}

// orphanedConfigEnvNames returns the variable names a service still
// declares under the deprecated config-nested env: block, sorted.
// It reads svc.Config directly because core binds the service-level
// env: to ServiceConfig.Environment, so an env key can only reach a
// property bag from the nested shape.
func orphanedConfigEnvNames(svc *azdext.ServiceConfig) []string {
	value, found := svc.GetConfig().GetFields()["env"]
	if !found {
		return nil
	}
	fields := value.GetStructValue().GetFields()
	if len(fields) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(fields))
}

// AgentDefinitionInline is the hosted-agent definition (formerly agent.yaml)
// carried as flat service-level properties on the azure.ai.agent service entry.
//
// It mirrors [agent_yaml.ContainerAgent] except for two fields that map onto core
// [azdext.ServiceConfig] fields instead of the inline property bag: the CPU/memory
// Resources (carried in the `container` config to avoid a key/type collision with
// the tool Resources list [ServiceTargetAgentConfig.Resources], also keyed
// `resources`), and Image (carried on the core `image` service field, since
// `image` is a first-class ServiceConfig field that core binds and round-trips).
// The embedded [agent_yaml.AgentDefinition] promotes kind, name, description, and
// the schema fields to the top level.
type AgentDefinitionInline struct {
	EgressPolicy               *agent_yaml.HostedEgressPolicy `json:"egressPolicy,omitempty"`
	agent_yaml.AgentDefinition `json:",inline"`
	Language                   string                             `json:"language,omitempty"`
	Protocols                  []agent_yaml.ProtocolVersionRecord `json:"protocols,omitempty"`
	RegistryConnectionID       string                             `json:"registryConnectionId,omitempty"`
	// EnvironmentVariables reads the deprecated inline shape.
	EnvironmentVariables *[]agent_yaml.EnvironmentVariable `json:"environmentVariables,omitempty"`
	AgentEndpoint        *agent_yaml.AgentEndpoint         `json:"agentEndpoint,omitempty"`
	AgentCard            *agent_yaml.AgentCard             `json:"agentCard,omitempty"`
	CodeConfiguration    *agent_yaml.CodeConfiguration     `json:"codeConfiguration,omitempty"`
	Container            *ContainerSettings                `json:"container,omitempty"`
	Policies             []agent_yaml.Policy               `json:"policies,omitempty"`
	SessionConfiguration *agent_yaml.SessionConfiguration  `json:"sessionConfiguration,omitempty"`
	EnableMemorySnapshot *bool                             `json:"enableMemorySnapshot,omitempty"`

	// Voice-agent fields (kind: prompt-voice). All omitempty so container/
	// workflow entries are byte-for-byte unchanged.
	DefinitionOverlay  map[string]any                      `json:"definitionOverlay,omitempty"`
	ModelType          agent_yaml.VoiceModelType           `json:"modelType,omitempty"`
	SubProtocol        agent_yaml.VoiceSubProtocol         `json:"subProtocol,omitempty"`
	Model              *agent_yaml.Model                   `json:"model,omitempty"`
	TargetAgent        *agent_yaml.VoiceTargetAgent        `json:"targetAgent,omitempty"`
	ConversationEngine *agent_yaml.VoiceConversationEngine `json:"conversationEngine,omitempty"`
	Instructions       *string                             `json:"instructions,omitempty"`
	Voice              *string                             `json:"voice,omitempty"`
	StructuredInputs   map[string]any                      `json:"structuredInputs,omitempty"`
	Audio              *agent_yaml.VoiceAudio              `json:"audio,omitempty"`
	OutputModalities   []string                            `json:"outputModalities,omitempty"`
	Store              *bool                               `json:"store,omitempty"`
	Tools              []map[string]any                    `json:"tools,omitempty"`
	Avatar             map[string]any                      `json:"avatar,omitempty"`
	Greeting           map[string]any                      `json:"greeting,omitempty"`
	Handoff            map[string]any                      `json:"handoff,omitempty"`
	ToolChoice         any                                 `json:"toolChoice,omitempty"`
	ParallelToolCalls  *bool                               `json:"parallelToolCalls,omitempty"`
	MaxOutputTokens    any                                 `json:"maxOutputTokens,omitempty"`
	Include            []string                            `json:"include,omitempty"`
	Telephony          *agent_yaml.VoiceTelephony          `json:"telephony,omitempty"`
	Delegation         *agent_yaml.LiveVoiceDelegation     `json:"delegation,omitempty"`
}

// voiceAgentDefinitionToInline projects a VoiceAgent into the inline definition
// written to azure.yaml. Voice agents carry no container/image/code config.
func voiceAgentDefinitionToInline(va agent_yaml.VoiceAgent) AgentDefinitionInline {
	return AgentDefinitionInline{
		AgentDefinition:    va.AgentDefinition,
		DefinitionOverlay:  va.DefinitionOverlay,
		ModelType:          va.ModelType,
		SubProtocol:        va.SubProtocol,
		Model:              va.Model,
		TargetAgent:        va.TargetAgent,
		ConversationEngine: va.ConversationEngine,
		Instructions:       va.Instructions,
		Voice:              va.Voice,
		StructuredInputs:   va.StructuredInputs,
		Audio:              va.Audio,
		OutputModalities:   va.OutputModalities,
		Store:              va.Store,
		Tools:              va.Tools,
		Avatar:             va.Avatar,
		Greeting:           va.Greeting,
		Handoff:            va.Handoff,
		ToolChoice:         va.ToolChoice,
		ParallelToolCalls:  va.ParallelToolCalls,
		MaxOutputTokens:    va.MaxOutputTokens,
		Include:            va.Include,
		Telephony:          va.Telephony,
		Delegation:         va.Delegation,
		Policies:           va.Policies,
	}
}

// toVoiceAgent rebuilds an agent_yaml.VoiceAgent from the inline definition.
func (d AgentDefinitionInline) toVoiceAgent() agent_yaml.VoiceAgent {
	return agent_yaml.VoiceAgent{
		AgentDefinition:    d.AgentDefinition,
		DefinitionOverlay:  d.DefinitionOverlay,
		ModelType:          d.ModelType,
		SubProtocol:        d.SubProtocol,
		Model:              d.Model,
		TargetAgent:        d.TargetAgent,
		ConversationEngine: d.ConversationEngine,
		Instructions:       d.Instructions,
		Voice:              d.Voice,
		StructuredInputs:   d.StructuredInputs,
		Audio:              d.Audio,
		OutputModalities:   d.OutputModalities,
		Store:              d.Store,
		Tools:              d.Tools,
		Avatar:             d.Avatar,
		Greeting:           d.Greeting,
		Handoff:            d.Handoff,
		ToolChoice:         d.ToolChoice,
		ParallelToolCalls:  d.ParallelToolCalls,
		MaxOutputTokens:    d.MaxOutputTokens,
		Include:            d.Include,
		Telephony:          d.Telephony,
		Delegation:         d.Delegation,
		Policies:           d.Policies,
	}
}

// agentDefinitionToInline splits a ContainerAgent into the inline definition,
// the CPU/memory ContainerSettings (carried in the `container` config), and the
// prebuilt image (carried on the core `image` service field). The latter two are
// returned separately so the caller can place them on their respective homes.
func agentDefinitionToInline(ca agent_yaml.ContainerAgent) (AgentDefinitionInline, *ContainerSettings, string) {
	inline := AgentDefinitionInline{
		AgentDefinition:      ca.AgentDefinition,
		Language:             ca.Language,
		Protocols:            ca.Protocols,
		AgentEndpoint:        ca.AgentEndpoint,
		AgentCard:            ca.AgentCard,
		CodeConfiguration:    ca.CodeConfiguration,
		Policies:             ca.Policies,
		RegistryConnectionID: ca.RegistryConnectionID,
		SessionConfiguration: ca.SessionConfiguration,
		EnableMemorySnapshot: ca.EnableMemorySnapshot,
		EgressPolicy:         ca.EgressPolicy,
	}

	var container *ContainerSettings
	if ca.Resources != nil {
		container = &ContainerSettings{
			Resources: &ResourceSettings{Cpu: ca.Resources.Cpu, Memory: ca.Resources.Memory},
		}
	}

	return inline, container, ca.Image
}

// toContainerAgent rebuilds the agent_yaml.ContainerAgent from the inline
// definition, the CPU/memory carried in the `container` config, and the image
// carried on the core service field.
func (d AgentDefinitionInline) toContainerAgent(
	container *ContainerSettings,
	image string,
	environment map[string]string,
) agent_yaml.ContainerAgent {
	environmentVariables := d.EnvironmentVariables
	if len(environment) > 0 {
		legacyEnvironment := AgentEnvironment(agent_yaml.ContainerAgent{
			EnvironmentVariables: d.EnvironmentVariables,
		})
		if legacyEnvironment == nil {
			legacyEnvironment = map[string]string{}
		}
		maps.Copy(legacyEnvironment, environment)
		environmentVariables = environmentVariablesFromMap(legacyEnvironment)
	}

	ca := agent_yaml.ContainerAgent{
		AgentDefinition:      d.AgentDefinition,
		Language:             d.Language,
		Image:                image,
		RegistryConnectionID: d.RegistryConnectionID,
		Protocols:            d.Protocols,
		EnvironmentVariables: environmentVariables,
		AgentEndpoint:        d.AgentEndpoint,
		AgentCard:            d.AgentCard,
		CodeConfiguration:    d.CodeConfiguration,
		Policies:             d.Policies,
		SessionConfiguration: d.SessionConfiguration,
		EnableMemorySnapshot: d.EnableMemorySnapshot,
		EgressPolicy:         d.EgressPolicy,
	}

	if container != nil && container.Resources != nil {
		ca.Resources = &agent_yaml.ContainerResources{
			Cpu:    container.Resources.Cpu,
			Memory: container.Resources.Memory,
		}
	}

	return ca
}

// AgentEnvironment converts an agent environment list to a map.
func AgentEnvironment(ca agent_yaml.ContainerAgent) map[string]string {
	if ca.EnvironmentVariables == nil || len(*ca.EnvironmentVariables) == 0 {
		return nil
	}

	environment := make(map[string]string, len(*ca.EnvironmentVariables))
	for _, variable := range *ca.EnvironmentVariables {
		environment[variable.Name] = variable.Value
	}
	return environment
}

// ResolveAgentEnvironmentVariable preserves values forwarded by core.
// A name the service declares in env: wins outright. Every other
// name expands through mapping, which both callers back with the
// full azd environment even when the service declares env:.
//
// That project fallback is deliberate. environment_variables is
// deprecated but additive: mergeAgentRunEnvironment lets env:
// override a same-named entry and keeps the rest, so a ${FOO} an
// author wrote there stays resolvable mid-migration. Dropping the
// fallback would turn it into an empty string with no error.
//
// The connections extension does drop it once env: is declared
// (connectionEnvironmentMapping in azure.ai.projects), because
// those values become ARM parameters at provision time rather
// than runtime values for a container the author owns.
func ResolveAgentEnvironmentVariable(
	name string,
	value string,
	serviceEnvironment map[string]string,
	mapping func(string) string,
) (string, error) {
	if environmentValue, found := serviceEnvironment[name]; found {
		return environmentValue, nil
	}
	return ExpandEnv(value, func(variableName string) string {
		if environmentValue, found := serviceEnvironment[variableName]; found {
			return environmentValue
		}
		if mapping == nil {
			return ""
		}
		return mapping(variableName)
	})
}

func environmentVariablesFromMap(
	environment map[string]string,
) *[]agent_yaml.EnvironmentVariable {
	if len(environment) == 0 {
		return nil
	}

	variables := make(
		[]agent_yaml.EnvironmentVariable,
		0,
		len(environment),
	)
	for _, name := range slices.Sorted(maps.Keys(environment)) {
		variables = append(variables, agent_yaml.EnvironmentVariable{
			Name:  name,
			Value: environment[name],
		})
	}
	return &variables
}

// structHasKind reports whether the struct carries a non-empty string `kind`,
// the marker that an agent definition is present in a service entry's inline or
// config properties.
func structHasKind(s *structpb.Struct) bool {
	return structKind(s) != ""
}

// structKind returns the string `kind` a service entry's properties carry, or
// "" when the field is absent or is not a string. Callers use it to pick the
// right definition shape before decoding, because the kinds share the entry's
// key space but not its types.
func structKind(s *structpb.Struct) string {
	if s == nil {
		return ""
	}
	v, ok := s.Fields["kind"]
	if !ok {
		return ""
	}
	return v.GetStringValue()
}

func validateRuntimeAgentSources(svc *azdext.ServiceConfig) error {
	if svc != nil && svc.GetHost() != "" && svc.GetHost() != "azure.ai.agent" {
		return nil
	}
	if value := os.Getenv("AGENT_DEFINITION_PATH"); value != "" {
		return exterrors.Validation(
			exterrors.CodeUnsupportedAgentDefinitionPath,
			"AGENT_DEFINITION_PATH is no longer supported for agent runtime configuration",
			"unset AGENT_DEFINITION_PATH, then move the agent definition to the azure.ai.agent service in azure.yaml, "+
				"or add an explicit root $ref on the service entry to a direct agent definition",
		)
	}
	if svc != nil && svc.GetHost() == "azure.ai.agent" &&
		svc.GetConfig() != nil && len(svc.GetConfig().GetFields()) > 0 {
		return exterrors.Validation(
			exterrors.CodeDeprecatedAgentServiceConfig,
			fmt.Sprintf("service %q uses the unsupported nested config block", svc.GetName()),
			"move the agent definition to service-level properties in azure.yaml, "+
				"or add an explicit root $ref on the service entry to a direct agent definition",
		)
	}
	return nil
}

// ValidateRuntimeAgentSources rejects runtime definition sources that are no
// longer supported before lifecycle hooks normalize or mutate service config.
func ValidateRuntimeAgentSources(svc *azdext.ServiceConfig) error {
	return validateRuntimeAgentSources(svc)
}

// LoadHostedAgentDefinition resolves the hosted-agent definition for an azure.ai.agent
// service. The definition must be carried by service-level properties, either
// directly or through the existing root $ref behavior.
//
// It returns the parsed ContainerAgent, whether it is a hosted agent (false for
// other kinds), and the source the definition came from (see
// [AgentDefinitionSource.IsLegacy]).
func LoadHostedAgentDefinition(
	svc *azdext.ServiceConfig,
	projectRoot string,
) (agent_yaml.ContainerAgent, bool, AgentDefinitionSource, error) {
	if err := validateRuntimeAgentSources(svc); err != nil {
		return agent_yaml.ContainerAgent{}, false, AgentDefinitionSourceInline, err
	}
	ca, isHosted, found, source, err :=
		AgentDefinitionFromResolvedService(svc, projectRoot)
	if err != nil {
		return agent_yaml.ContainerAgent{}, false, source, err
	}
	if found {
		return ca, isHosted, source, nil
	}

	return agentDefinitionFromDisk(svc, projectRoot)
}

// AgentDefinitionFromResolvedService expands local file includes.
func AgentDefinitionFromResolvedService(
	svc *azdext.ServiceConfig,
	projectRoot string,
) (
	agent_yaml.ContainerAgent,
	bool,
	bool,
	AgentDefinitionSource,
	error,
) {
	if err := validateRuntimeAgentSources(svc); err != nil {
		return agent_yaml.ContainerAgent{}, false, false, AgentDefinitionSourceInline, err
	}
	return agentDefinitionFromResolvedService(svc, projectRoot)
}

// AgentDefinitionFromResolvedServiceForInit preserves init-only compatibility
// with legacy service shapes while runtime commands enforce unified sources.
func AgentDefinitionFromResolvedServiceForInit(
	svc *azdext.ServiceConfig,
	projectRoot string,
) (
	agent_yaml.ContainerAgent,
	bool,
	bool,
	AgentDefinitionSource,
	error,
) {
	return agentDefinitionFromResolvedService(svc, projectRoot)
}

func agentDefinitionFromResolvedService(
	svc *azdext.ServiceConfig,
	projectRoot string,
) (
	agent_yaml.ContainerAgent,
	bool,
	bool,
	AgentDefinitionSource,
	error,
) {
	props := svc.GetAdditionalProperties()
	if props == nil || len(props.GetFields()) == 0 {
		return agent_yaml.ContainerAgent{}, false, false, AgentDefinitionSourceInline, nil
	}
	resolved, err := resolveServiceProps(props, svc.GetName(), projectRoot)
	if err != nil {
		return agent_yaml.ContainerAgent{}, false, false, AgentDefinitionSourceInline, err
	}
	if !structHasKind(resolved) {
		return agent_yaml.ContainerAgent{}, false, false, AgentDefinitionSourceInline, nil
	}
	image := svc.GetImage()
	if image == "" {
		if value := resolved.GetFields()["image"]; value != nil {
			image = value.GetStringValue()
		}
	}
	ca, isHosted, err := agentDefinitionFromStruct(
		resolved,
		image,
		svc.GetEnvironment(),
	)
	return ca, isHosted, true, AgentDefinitionSourceInline, err
}

// AgentDefinitionUsesFileRef reports whether a root $ref supplies the
// agent definition.
func AgentDefinitionUsesFileRef(
	svc *azdext.ServiceConfig,
	projectRoot string,
) (bool, error) {
	if err := validateRuntimeAgentSources(svc); err != nil {
		return false, err
	}
	props := svc.GetAdditionalProperties()
	if props == nil || props.GetFields()["$ref"] == nil {
		return false, nil
	}
	refOnly := &structpb.Struct{Fields: map[string]*structpb.Value{
		"$ref": props.GetFields()["$ref"],
	}}
	if err := validateRootRefCoreFields(refOnly, projectRoot, svc.GetName()); err != nil {
		return false, err
	}
	// This is a provenance query, not effective-definition validation. A root
	// reference may supply only settings while inline siblings supply kind.
	// Validate the full definition only after those siblings have been merged.
	resolved, err := foundry.ResolveFileRefs(refOnly.AsMap(), projectRoot)
	if err != nil {
		return false, err
	}
	kind, _ := resolved["kind"].(string)
	return kind != "", nil
}

// AgentDefinitionFromService returns the direct agent definition carried on the
// service entry. It does not resolve a root $ref.
func AgentDefinitionFromService(
	svc *azdext.ServiceConfig,
) (agent_yaml.ContainerAgent, bool, bool, AgentDefinitionSource, error) {
	if err := validateRuntimeAgentSources(svc); err != nil {
		return agent_yaml.ContainerAgent{}, false, false, AgentDefinitionSourceInline, err
	}
	inlineStruct := svc.GetAdditionalProperties()
	source := AgentDefinitionSourceInline
	if !structHasKind(inlineStruct) {
		return agent_yaml.ContainerAgent{}, false, false, source, nil
	}

	ca, isHosted, err := agentDefinitionFromStruct(
		inlineStruct,
		svc.GetImage(),
		svc.GetEnvironment(),
	)
	return ca, isHosted, true, source, err
}

// LoadServiceTargetAgentConfig reads the agent service's deploy/provision config
// (container settings, tool resources, tool connections, startup command, and —
// for pre-split projects — bundled deployments) from the
// service-level properties.
// Callers resolve file references before loading the effective configuration.
// Connections and toolbox definitions belong to standalone services, not agents.
// Prompt connection names stay on the definition for its own validation graph;
// they are not decoded as generic Connection resources here.
func LoadServiceTargetAgentConfig(svc *azdext.ServiceConfig) (*ServiceTargetAgentConfig, error) {
	s := ServiceConfigProps(svc)
	if err := validateHostedAgentContainerSettings(svc.GetName(), s); err != nil {
		return nil, err
	}
	cfg := &ServiceTargetAgentConfig{}
	if s == nil {
		return cfg, nil
	}
	if connections := s.GetFields()["connections"]; connections != nil {
		if structKind(s) != string(agent_yaml.AgentKindPrompt) {
			return nil, fmt.Errorf(
				"bundled connections on agent service %q are not supported; move them to azure.ai.connection services, "+
					"add them to the agent uses list, and run 'azd deploy --all'", svc.GetName(),
			)
		}
		if connections.GetListValue() == nil {
			return nil, fmt.Errorf(
				"connections on prompt agent service %q must be an array of azure.ai.connection service names",
				svc.GetName(),
			)
		}
		for i, connection := range connections.GetListValue().GetValues() {
			if strings.TrimSpace(connection.GetStringValue()) == "" {
				return nil, fmt.Errorf(
					"connections[%d] on prompt agent service %q must be a non-empty azure.ai.connection service name; "+
						"Connection objects are not supported", i, svc.GetName(),
				)
			}
		}
		// Do not mutate the original properties: the prompt loader still needs
		// these references when it builds the prompt-specific dependency graph.
		s = &structpb.Struct{Fields: maps.Clone(s.GetFields())}
		delete(s.Fields, "connections")
	}
	if s.GetFields()["toolbox"] != nil {
		if s.GetFields()["toolboxes"] != nil {
			return nil, fmt.Errorf(
				"agent service %q cannot specify both \"toolbox\" and \"toolboxes\"; "+
					"remove \"toolbox\" and list each azure.ai.toolbox service under \"toolboxes\"",
				svc.GetName(),
			)
		}
		return nil, fmt.Errorf(
			"singular \"toolbox\" on agent service %q is no longer supported; "+
				"use \"toolboxes\" with a list of azure.ai.toolbox service names",
			svc.GetName(),
		)
	}
	for _, toolbox := range s.GetFields()["toolboxes"].GetListValue().GetValues() {
		if name, ok := toolbox.Kind.(*structpb.Value_StringValue); ok && strings.TrimSpace(name.StringValue) != "" {
			continue
		}
		fields := toolbox.GetStructValue().GetFields()
		if len(fields) == 1 && strings.TrimSpace(fields["name"].GetStringValue()) != "" {
			continue
		}
		return nil, fmt.Errorf(
			"bundled toolbox definitions on agent service %q are not supported; move them to azure.ai.toolbox services, "+
				"keep only strings or name-only objects in agent toolboxes, add them to uses, and run 'azd deploy --all'; "+
				"set endpoint on the toolbox service to reuse an existing toolbox", svc.GetName(),
		)
	}
	if activity := s.GetFields()["activity"].GetStructValue(); activity.GetFields()["useCase"] != nil {
		return nil, fmt.Errorf(
			"activity.useCase is not supported; use activity.digitalWorkerType: m365 for a Digital Worker " +
				"or omit digitalWorkerType for simple mode",
		)
	}
	if err := UnmarshalStruct(s, &cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ServiceConfigProps returns non-empty AdditionalProperties first.
// An azure.ai.agent service never falls back to its nested Config and returns
// nil when service-level properties are absent. Other providers may fall back
// to Config.
func ServiceConfigProps(svc *azdext.ServiceConfig) *structpb.Struct {
	if s := svc.GetAdditionalProperties(); s != nil && len(s.GetFields()) > 0 {
		return s
	}
	if svc.GetHost() == "azure.ai.agent" {
		return nil
	}
	return svc.GetConfig()
}

// ResolveServiceConfigProps expands local $ref file includes.
func ResolveServiceConfigProps(
	svc *azdext.ServiceConfig,
	projectRoot string,
) (*structpb.Struct, error) {
	props := ServiceConfigProps(svc)
	if props == nil {
		return nil, nil
	}
	return resolveServiceProps(props, svc.GetName(), projectRoot)
}

// ResolveServiceConfigInPlace expands local file references in service-level
// properties and, for non-agent providers, Config. It also normalizes
// environment scalars so consumers receive an effective config.
func ResolveServiceConfigInPlace(
	svc *azdext.ServiceConfig,
	projectRoot string,
) error {
	if err := validateRuntimeAgentSources(svc); err != nil {
		return err
	}
	if props := svc.GetAdditionalProperties(); props != nil &&
		len(props.GetFields()) > 0 {
		resolved, err := resolveServiceProps(
			props,
			svc.GetName(),
			projectRoot,
		)
		if err != nil {
			return err
		}
		svc.AdditionalProperties = resolved
	}
	if svc.GetHost() != "azure.ai.agent" {
		config := svc.GetConfig()
		if config != nil &&
			len(config.GetFields()) > 0 {
			resolved, err := resolveServiceProps(
				config,
				svc.GetName(),
				projectRoot,
			)
			if err != nil {
				return err
			}
			svc.Config = resolved
		}
	}
	return nil
}

// ResolveAgentContainerSettings resolves and validates only the hosted container subtree before defaults.
func ResolveAgentContainerSettings(svc *azdext.ServiceConfig, projectRoot string) error {
	props := ServiceConfigProps(svc)
	if structKind(props) != string(agent_yaml.AgentKindHosted) {
		return nil
	}
	container, declared := props.GetFields()["container"]
	if !declared {
		return nil
	}
	resolved, err := foundry.ResolveFileRefs(
		map[string]any{"kind": "hosted", "container": container.AsInterface()}, projectRoot,
	)
	if err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("service %q has invalid container references", svc.GetName()),
			"check that file references in container.resources are readable local files with valid YAML or JSON",
		)
	}
	candidate, err := structpb.NewStruct(resolved)
	if err != nil {
		return fmt.Errorf("encode resolved container settings: %w", err)
	}
	if err := validateHostedAgentContainerSettings(svc.GetName(), candidate); err != nil {
		return err
	}
	props.Fields["container"] = candidate.Fields["container"]
	return nil
}

// NormalizeServiceConfigInPlace converts environment scalars in both
// service-level properties and legacy config.
// File references remain intact for persistence.
func NormalizeServiceConfigInPlace(svc *azdext.ServiceConfig) error {
	if props := svc.GetAdditionalProperties(); props != nil &&
		len(props.GetFields()) > 0 {
		normalized, err := normalizeServiceProps(props, svc.GetName())
		if err != nil {
			return err
		}
		svc.AdditionalProperties = normalized
	}
	if config := svc.GetConfig(); config != nil &&
		len(config.GetFields()) > 0 {
		normalized, err := normalizeServiceProps(config, svc.GetName())
		if err != nil {
			return err
		}
		svc.Config = normalized
	}
	return nil
}

func resolveServiceProps(
	props *structpb.Struct,
	serviceName string,
	projectRoot string,
) (*structpb.Struct, error) {
	resolved, err := resolveRawServiceProps(props, serviceName, projectRoot)
	if err != nil {
		return nil, err
	}
	if err := validateMemorySnapshotSetting(resolved); err != nil {
		return nil, err
	}
	return resolved, nil
}

func resolveRawServiceProps(
	props *structpb.Struct,
	serviceName string,
	projectRoot string,
) (*structpb.Struct, error) {
	if err := validateRootRefCoreFields(props, projectRoot, serviceName); err != nil {
		return nil, fmt.Errorf(
			"validating service %q config: %w",
			serviceName,
			err,
		)
	}
	values := props.AsMap()
	var resolved map[string]any
	var err error
	if ref, ok := values[AgentDefinitionRefKey].(string); ok && strings.TrimSpace(ref) != "" {
		// Normalize a direct voice definition while its root-ref provenance is
		// still known. Inline siblings are camelCase authoring and shallowly
		// override the normalized file, matching ResolveFileRefs semantics.
		resolved, err = foundry.ResolveFileRefs(map[string]any{AgentDefinitionRefKey: ref}, projectRoot)
		if err == nil && agent_yaml.IsVoiceAgentKind(agent_yaml.AgentKind(fmt.Sprint(resolved["kind"]))) {
			resolved, err = normalizeRootVoiceDefinitionMap(resolved)
		}
		if err == nil {
			siblings := maps.Clone(values)
			delete(siblings, AgentDefinitionRefKey)
			var overlays map[string]any
			overlays, err = foundry.ResolveFileRefs(siblings, projectRoot)
			if err == nil && agent_yaml.IsVoiceAgentKind(agent_yaml.AgentKind(fmt.Sprint(resolved["kind"]))) {
				overlays, err = rejectRootStyleVoiceOverlayAliases(overlays)
			}
			if err == nil {
				maps.Copy(resolved, overlays)
			}
		}
	} else {
		resolved, err = foundry.ResolveFileRefs(values, projectRoot)
	}
	if err != nil {
		return nil, fmt.Errorf(
			"resolving service %q config: %w",
			serviceName,
			err,
		)
	}
	return normalizedServiceProps(resolved, serviceName)
}

func normalizeServiceProps(
	props *structpb.Struct,
	serviceName string,
) (*structpb.Struct, error) {
	return normalizedServiceProps(props.AsMap(), serviceName)
}

func normalizedServiceProps(
	values map[string]any,
	serviceName string,
) (*structpb.Struct, error) {
	if err := agent_yaml.ValidateEgressProperties(values); err != nil {
		return nil, exterrors.Validation(exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("agent service %q has invalid egressPolicy: %s", serviceName, err),
			"correct egressPolicy in the hosted agent definition and retry")
	}
	if err := projectconfig.NormalizeEnvironment(values); err != nil {
		return nil, fmt.Errorf(
			"normalizing service %q environment: %w",
			serviceName,
			err,
		)
	}

	out, err := structpb.NewStruct(values)
	if err != nil {
		return nil, fmt.Errorf(
			"encoding normalized service %q config: %w",
			serviceName,
			err,
		)
	}
	return out, nil
}

func validateRootRefCoreFields(
	props *structpb.Struct,
	projectRoot string,
	serviceName string,
) error {
	if err := validateEgressReferenceChain(props.AsMap(), projectRoot, serviceName); err != nil {
		return err
	}
	return validateReferencedCoreFields(props, projectRoot)
}

func validateReferencedCoreFields(props *structpb.Struct, projectRoot string) error {
	ref := props.GetFields()["$ref"]
	if ref == nil || ref.GetStringValue() == "" {
		return nil
	}
	referenced, err := foundry.ResolveFileRefs(
		map[string]any{"$ref": ref.GetStringValue()},
		projectRoot,
	)
	if err != nil {
		return err
	}
	for _, field := range []string{
		"env",
		"project",
		"language",
		"image",
		"docker",
	} {
		if _, found := referenced[field]; found {
			return fmt.Errorf(
				"root $ref must not provide core field %q; declare it in azure.yaml",
				field,
			)
		}
	}
	return nil
}

// IsHostedAgentForRuntime classifies an existing service for invocation and
// teardown without validating fields used only when writing a new definition.
// References and runtime-source restrictions are still checked. It never mutates
// the service or returns a definition that could bypass deployment validation.
func IsHostedAgentForRuntime(svc *azdext.ServiceConfig, projectRoot string) (bool, error) {
	values, err := runtimeAgentProperties(svc, projectRoot)
	if err != nil {
		return false, err
	}
	kind, _ := values["kind"].(string)
	return strings.EqualFold(strings.TrimSpace(kind), string(agent_yaml.AgentKindHosted)), nil
}

// IsHostedActivityAgentForRuntime classifies Activity cleanup without decoding
// deployment-only settings. It returns no writable agent definition.
func IsHostedActivityAgentForRuntime(svc *azdext.ServiceConfig, projectRoot string) (bool, error) {
	values, err := runtimeAgentProperties(svc, projectRoot)
	if err != nil {
		return false, err
	}
	kind, _ := values["kind"].(string)
	if !strings.EqualFold(strings.TrimSpace(kind), string(agent_yaml.AgentKindHosted)) {
		return false, nil
	}
	metadata := map[string]any{}
	for _, key := range []string{"protocols", "agentEndpoint"} {
		if value, exists := values[key]; exists {
			metadata[key] = value
		}
	}
	props, err := structpb.NewStruct(metadata)
	if err != nil {
		return false, err
	}
	var protocols struct {
		Protocols     []agent_yaml.ProtocolVersionRecord `json:"protocols,omitempty"`
		AgentEndpoint *agent_yaml.AgentEndpoint          `json:"agentEndpoint,omitempty"`
	}
	if err := UnmarshalStruct(props, &protocols); err != nil {
		return false, err
	}
	return IsActivityProtocol(agent_yaml.ContainerAgent{
		Protocols: protocols.Protocols, AgentEndpoint: protocols.AgentEndpoint,
	}), nil
}

// InlineHostedAgentNameForRuntime reads only an inline hosted agent's identity.
// The name is a candidate, not deployment state: callers must verify its existence
// in the explicitly adopted project before invoking it.
func InlineHostedAgentNameForRuntime(svc *azdext.ServiceConfig, projectRoot string) (string, error) {
	hosted, err := IsHostedAgentForRuntime(svc, projectRoot)
	if err != nil || !hosted {
		return "", err
	}
	props := ServiceConfigProps(svc)
	if !strings.EqualFold(strings.TrimSpace(structKind(props)), string(agent_yaml.AgentKindHosted)) {
		return "", nil // Do not turn referenced identities into an inline-name fallback.
	}
	return strings.TrimSpace(props.GetFields()["name"].GetStringValue()), nil
}

// runtimeAgentProperties resolves read-only metadata without deployment policy
// validation or normalization. Never persist it or use it to write a definition.
func runtimeAgentProperties(svc *azdext.ServiceConfig, projectRoot string) (map[string]any, error) {
	if err := validateRuntimeAgentSources(svc); err != nil {
		return nil, err
	}
	props := ServiceConfigProps(svc)
	if props == nil || len(props.GetFields()) == 0 {
		return nil, nil // Runtime callers may rely on existing deployed metadata.
	}
	if err := inspectEgressReferenceChain(props.AsMap(), projectRoot, svc.GetName(), false); err != nil {
		return nil, err
	}
	if err := validateReferencedCoreFields(props, projectRoot); err != nil {
		return nil, err
	}
	values, err := foundry.ResolveFileRefs(props.AsMap(), projectRoot)
	if err != nil {
		return nil, err
	}
	return values, nil
}

var egressReferenceURL = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*://`)

// Inspect raw root documents before recursive expansion can overwrite rules.
func validateEgressReferenceChain(values map[string]any, projectRoot, serviceName string) error {
	return inspectEgressReferenceChain(values, projectRoot, serviceName, true)
}

func inspectEgressReferenceChain(values map[string]any, projectRoot, serviceName string, rejectLegacyMode bool) error {
	directory := filepath.Clean(projectRoot)
	documentPath := "azure.yaml"
	for depth := 0; depth <= 32; depth++ {
		if rejectLegacyMode {
			if err := agent_yaml.ValidateEgressPolicyMode(values["egressPolicy"]); err != nil {
				return exterrors.Validation(exterrors.CodeInvalidAgentManifest,
					fmt.Sprintf("agent service %q in %q: %s", serviceName, documentPath, err),
					"remove egressPolicy.mode and configure enforcement in the referenced RAI policy")
			}
		}
		if err := agent_yaml.ValidateEgressReferenceShape(values["egressPolicy"]); err != nil {
			return exterrors.Validation(exterrors.CodeInvalidAgentManifest,
				fmt.Sprintf("agent service %q in %q: %s", serviceName, documentPath, err),
				"declare egressPolicy inline; only service-root references are supported")
		}
		ref, ok := values["$ref"].(string)
		if !ok || strings.TrimSpace(ref) == "" {
			return nil // The existing resolver reports malformed directives.
		}
		if depth == 32 {
			return nil // Check the final allowed document, but never follow reference 33.
		}
		// Match the published ResolveFileRefs path rules, not the stricter
		// agent-add file picker: trusted includes may be absolute, padded,
		// outside projectRoot, or have no YAML/JSON filename extension.
		path := strings.TrimSpace(ref)
		if egressReferenceURL.MatchString(path) {
			return nil // Preserve existing resolver URL diagnostics.
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(directory, path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		// Match ResolveFileRefs' map-target decoding. Decoding via any rejects
		// mixed root keys that the resolver accepts, hiding mode before overlays.
		decoder := referenceYAML.NewDecoder(bytes.NewReader(data))
		var document map[string]any
		if err := decoder.Decode(&document); err != nil || document == nil {
			return nil
		}
		var trailing referenceYAML.Node
		if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
			return nil // Preserve existing resolver's invalid/trailing document errors.
		}
		values = document
		documentPath = path
		directory = filepath.Dir(path)
	}
	return nil // Existing resolver owns cycle and reference-budget errors.
}

// UpsertAgentEnvVars updates the service-level environment map.
func UpsertAgentEnvVars(svc *azdext.ServiceConfig, kv map[string]string) error {
	ca, _, found, source, err := AgentDefinitionFromService(svc)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("service %q does not carry an inline agent definition", svc.GetName())
	}

	environment := AgentEnvironment(ca)
	if environment == nil {
		environment = map[string]string{}
	}
	maps.Copy(environment, kv)
	svc.Environment = environment

	props := svc.GetAdditionalProperties()
	if source == AgentDefinitionSourceLegacyConfig {
		props = svc.GetConfig()
	}
	if props != nil {
		delete(props.Fields, "environmentVariables")
	}
	return nil
}

// InlineAgentEnvironmentVariables returns the deprecated inline
// environmentVariables carried on the agent definition as a raw
// template map, without merging the core-forwarded (already expanded)
// service environment. Values are the templates as authored, suitable
// for migrating into the env section without losing them.
func InlineAgentEnvironmentVariables(
	svc *azdext.ServiceConfig,
) (map[string]string, error) {
	props := ServiceConfigProps(svc)
	if props == nil || len(props.GetFields()) == 0 {
		return nil, nil
	}
	// Decode only the one deprecated field. The full inline shape is the hosted
	// agent's, and a prompt or voice entry would fail to decode against it over
	// fields this function never reads.
	var inline struct {
		EnvironmentVariables *[]agent_yaml.EnvironmentVariable `json:"environmentVariables,omitempty"`
	}
	if err := UnmarshalStruct(props, &inline); err != nil {
		return nil, err
	}
	return AgentEnvironment(agent_yaml.ContainerAgent{
		EnvironmentVariables: inline.EnvironmentVariables,
	}), nil
}

// SetAgentContainerSettings writes the resolved container settings onto the
// agent service's inline properties, preserving every other key (the agent
// definition and the rest of the deploy/provision config). It mutates whichever
// shape the service uses (the unified AdditionalProperties, or — for older
// projects — the config-nested struct).
func SetAgentContainerSettings(
	svc *azdext.ServiceConfig,
	container *ContainerSettings,
) error {
	props := svc.GetAdditionalProperties()
	legacy := false
	if props == nil || (!structHasKind(props) && structHasKind(svc.GetConfig())) {
		props = svc.GetConfig()
		legacy = props != nil
	}
	if props == nil {
		props = &structpb.Struct{}
	}
	if props.Fields == nil {
		props.Fields = map[string]*structpb.Value{}
	}

	containerStruct, err := MarshalStruct(container)
	if err != nil {
		return fmt.Errorf("marshaling container settings: %w", err)
	}
	props.Fields["container"] = structpb.NewStructValue(containerStruct)

	if legacy {
		svc.Config = props
	} else {
		svc.AdditionalProperties = props
	}
	return nil
}

func validateMemorySnapshotSetting(props *structpb.Struct) error {
	if setting, exists := props.GetFields()["enableMemorySnapshot"]; exists {
		if structKind(props) != string(agent_yaml.AgentKindHosted) {
			return exterrors.Validation(
				exterrors.CodeInvalidAgentManifest,
				"enableMemorySnapshot is only supported on hosted agents",
				"remove enableMemorySnapshot or configure it on a hosted agent service",
			)
		}
		if _, isBoolean := setting.GetKind().(*structpb.Value_BoolValue); !isBoolean {
			return exterrors.Validation(
				exterrors.CodeInvalidAgentManifest,
				"enableMemorySnapshot must be a boolean",
				"set enableMemorySnapshot to true or false, or omit it to keep memory snapshots disabled",
			)
		}
	}
	return nil
}

// agentDefinitionFromStruct builds the ContainerAgent from an inline/config
// struct that carries the agent definition as service-level properties. coreImage
// is the value of the service's `image` field, which is carried on the core
// [azdext.ServiceConfig] rather than in the inline property bag.
func agentDefinitionFromStruct(
	s *structpb.Struct,
	coreImage string,
	environment map[string]string,
) (agent_yaml.ContainerAgent, bool, error) {
	if err := agent_yaml.ValidateEgressProperties(s.AsMap()); err != nil {
		return agent_yaml.ContainerAgent{}, false, exterrors.Validation(exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("agent %q has invalid egressPolicy: %s", s.GetFields()["name"].GetStringValue(), err),
			"correct egressPolicy in the hosted agent definition and retry")
	}
	if err := validateMemorySnapshotSetting(s); err != nil {
		return agent_yaml.ContainerAgent{}, false, err
	}
	if err := validateDefinitionOverlayKind(s); err != nil {
		return agent_yaml.ContainerAgent{}, false, err
	}
	// The kind gate has to come before the decode, not after it. Every agent
	// kind lands in the same property bag but they do not agree on types: a
	// prompt agent's `model` is a deployment name, while the hosted and voice
	// shapes model it as an object. Decoding first would reject a perfectly
	// valid prompt agent with a type error naming a field it does not have.
	if structKind(s) == string(agent_yaml.AgentKindPrompt) {
		return agent_yaml.ContainerAgent{}, false, nil
	}
	if agent_yaml.IsVoiceAgentKind(agent_yaml.AgentKind(structKind(s))) {
		if err := validateUnsupportedVoiceFields(s); err != nil {
			return agent_yaml.ContainerAgent{}, false, err
		}
		if err := validateVoiceRawProperties(s); err != nil {
			return agent_yaml.ContainerAgent{}, false, err
		}
	}

	var inline AgentDefinitionInline
	if err := UnmarshalStruct(s, &inline); err != nil {
		return agent_yaml.ContainerAgent{}, false, exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("agent service config is not valid: %s", err),
			"re-run `azd ai agent init` to regenerate the agent service entry",
		)
	}
	copySnakeDefinitionOverlay(s, &inline)

	if inline.Kind != agent_yaml.AgentKindHosted {
		definition := any(s.AsMap())
		if agent_yaml.IsVoiceAgentKind(inline.Kind) {
			if err := validateVoiceInlineAgent(inline, s); err != nil {
				return agent_yaml.ContainerAgent{}, false, err
			}
			definition = inline.toVoiceAgent()
		}
		if err := validateDirectAgentDefinition(definition); err != nil {
			return agent_yaml.ContainerAgent{}, false, err
		}
		return agent_yaml.ContainerAgent{}, false, nil
	}

	if s.GetFields()["toolbox"] != nil {
		if s.GetFields()["toolboxes"] != nil {
			return agent_yaml.ContainerAgent{}, false, exterrors.Validation(
				exterrors.CodeInvalidAgentManifest,
				"cannot specify both \"toolbox\" and \"toolboxes\"",
				"remove 'toolbox' and list each azure.ai.toolbox service under 'toolboxes'",
			)
		}
		return agent_yaml.ContainerAgent{}, false, exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"field \"toolbox\" is no longer supported; use \"toolboxes\"",
			"replace 'toolbox' with 'toolboxes' listing your azure.ai.toolbox service names",
		)
	}

	if inline.ModelType == agent_yaml.VoiceModelTypeHostedAgent || inline.TargetAgent != nil ||
		inline.ConversationEngine != nil {
		return agent_yaml.ContainerAgent{}, false, exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"hosted voice wrapper fields are not supported on hosted agents",
			"move modelType, conversationEngine, or targetAgent to a voice wrapper service",
		)
	}
	if inline.Telephony != nil {
		return agent_yaml.ContainerAgent{}, false, exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"telephony bindings are only supported on voice agents",
			"move telephony to a service with kind: voice or kind: prompt-voice",
		)
	}

	var cfg ServiceTargetAgentConfig
	if err := UnmarshalStruct(s, &cfg); err != nil {
		return agent_yaml.ContainerAgent{}, false, exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("agent service config is not valid: %s", err),
			"re-run `azd ai agent init` to regenerate the agent service entry",
		)
	}

	ca := inline.toContainerAgent(cfg.Container, coreImage, environment)

	if err := validateDirectAgentDefinition(ca); err != nil {
		return agent_yaml.ContainerAgent{}, false, err
	}

	if ca.Image != "" && !containerref.IsValid(ca.Image) {
		return agent_yaml.ContainerAgent{}, false, exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("invalid container image reference in agent service config: %q", ca.Image),
			"use a valid image reference, e.g. 'myregistry.azurecr.io/image:v1'",
		)
	}

	return ca, true, nil
}

func validateVoiceInlineAgent(inline AgentDefinitionInline, s *structpb.Struct) error {
	if inline.CodeConfiguration != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"codeConfiguration is not supported on voice agents",
			"configure code settings on the hosted target",
		)
	}
	if inline.SessionConfiguration != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"sessionConfiguration is not supported on voice agents",
			"configure session settings on the hosted target",
		)
	}
	if inline.EnvironmentVariables != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"environmentVariables is not supported on voice agents",
			"configure environment variables on the hosted target",
		)
	}
	if s.GetFields()["protocols"] != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"protocols are not supported on voice agents",
			"configure protocols on the hosted target",
		)
	}
	if s.GetFields()["toolbox"] != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"toolbox is not supported on voice agents",
			"remove toolbox from the voice agent definition",
		)
	}
	if s.GetFields()["toolboxes"] != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"toolboxes is not supported on voice agents",
			"remove toolboxes from the voice agent definition",
		)
	}
	if s.GetFields()["policies"] != nil {
		if inline.SubProtocol == agent_yaml.VoiceSubProtocolLive {
			if len(inline.Policies) != 1 {
				return exterrors.Validation(
					exterrors.CodeInvalidAgentManifest,
					"GPT Live policies must contain exactly one named rai_policy",
					"provide one RAI policy entry or remove the policies field",
				)
			}
			policy := inline.Policies[0]
			if policy.Type != agent_yaml.PolicyTypeRai || policy.RaiPolicyName == "" {
				return exterrors.Validation(
					exterrors.CodeInvalidAgentManifest,
					"GPT Live policies must contain one named rai_policy",
					"set type to rai_policy and provide raiPolicyName",
				)
			}
			if err := agent_yaml.ValidateRaiPolicyName(policy.RaiPolicyName); err != nil {
				return exterrors.Validation(exterrors.CodeInvalidAgentManifest, err.Error(), "use a valid RAI policy name or ARM ID")
			}
			if policy.InvocationsModeration != nil {
				return exterrors.Validation(
					exterrors.CodeInvalidAgentManifest,
					"invocationsModeration is not supported for GPT Live",
					"remove invocationsModeration from the RAI policy",
				)
			}
			return validateDirectAgentDefinition(inline.toVoiceAgent())
		}
		for _, policy := range inline.Policies {
			if policy.InvocationsModeration != nil {
				return exterrors.Validation(
					exterrors.CodeInvalidAgentManifest,
					"invocationsModeration is only supported for 'hosted' agents",
					"remove invocationsModeration from the voice agent or move it to a hosted target",
				)
			}
		}
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"policies are not supported on voice agents",
			"configure content policy fields supported by the Voice API, or move target-owned policy "+
				"configuration to the hosted target",
		)
	}
	if err := validateDirectAgentDefinition(inline.toVoiceAgent()); err != nil {
		return err
	}
	return nil
}

func validateDefinitionOverlayKind(s *structpb.Struct) error {
	fields := s.GetFields()
	camel, hasCamel := fields["definitionOverlay"]
	snake, hasSnake := fields["definition_overlay"]
	if !hasCamel && !hasSnake {
		return nil
	}
	if !agent_yaml.IsVoiceAgentKind(agent_yaml.AgentKind(structKind(s))) {
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"definitionOverlay is only supported on voice agents",
			"remove definitionOverlay or change the service to kind: voice",
		)
	}
	if hasCamel && hasSnake {
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"cannot specify both definitionOverlay and definition_overlay",
			"keep only one definition overlay spelling",
		)
	}
	overlay := camel
	if hasSnake {
		overlay = snake
	}
	if overlay == nil || overlay.GetStructValue() == nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"definitionOverlay must be an object and cannot be null",
			"set definitionOverlay to an object or remove it",
		)
	}
	return nil
}

func copySnakeDefinitionOverlay(s *structpb.Struct, inline *AgentDefinitionInline) {
	if overlay := s.GetFields()["definition_overlay"]; overlay != nil {
		inline.DefinitionOverlay = overlay.GetStructValue().AsMap()
	}
}

func validateUnsupportedVoiceFields(s *structpb.Struct) error {
	for _, field := range []string{"subagent_config", "subagentConfig", "interim_response", "interimResponse"} {
		if _, found := s.GetFields()[field]; found {
			return exterrors.Validation(
				exterrors.CodeInvalidAgentManifest,
				fmt.Sprintf("%s is not supported by this azd version", field),
				"remove the field or upgrade azd",
			)
		}
	}
	return nil
}

func validateDirectAgentDefinition(definition any) error {
	defBytes, err := yaml.Marshal(definition)
	if err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf(
				"agent service definition is not valid: failed to marshal: %s",
				err,
			),
			"fix the agent service entry in azure.yaml or re-run `azd ai agent init`",
		)
	}
	if err := agent_yaml.ValidateAgentDefinition(defBytes); err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("agent service definition is not valid: %s", err),
			"fix the agent service entry in azure.yaml or re-run `azd ai agent init`",
		)
	}
	return nil
}

// agentDefinitionFromDisk detects known legacy filenames using metadata only
// and returns migration guidance. Runtime never reads these files.
func agentDefinitionFromDisk(
	svc *azdext.ServiceConfig,
	projectRoot string,
) (agent_yaml.ContainerAgent, bool, AgentDefinitionSource, error) {
	type legacyFile struct {
		name       string
		suggestion string
	}
	files := []legacyFile{
		{
			name: "agent.yaml",
			suggestion: "move the direct agent definition into the azure.ai.agent service in azure.yaml, " +
				"or move any env, project, language, image, or docker fields onto the service before adding " +
				"an explicit root $ref on the service entry to the remaining direct definition",
		},
		{
			name: "agent.yml",
			suggestion: "move the direct agent definition into the azure.ai.agent service in azure.yaml, " +
				"or move any env, project, language, image, or docker fields onto the service before adding " +
				"an explicit root $ref on the service entry to the remaining direct definition",
		},
		{
			name: "agent.manifest.yaml",
			suggestion: "extract the AgentManifest template into a direct agent definition, then move it into " +
				"the azure.ai.agent service in azure.yaml or reference it with an explicit root $ref on the service entry",
		},
		{
			name: "agent.manifest.yml",
			suggestion: "extract the AgentManifest template into a direct agent definition, then move it into " +
				"the azure.ai.agent service in azure.yaml or reference it with an explicit root $ref on the service entry",
		},
	}
	for _, legacy := range files {
		defPath, err := paths.JoinAllowRoot(projectRoot, svc.GetRelativePath(), legacy.name)
		if err != nil {
			return agent_yaml.ContainerAgent{}, false, AgentDefinitionSourceDisk, exterrors.Validation(
				exterrors.CodeInvalidServiceConfig,
				fmt.Sprintf("invalid service path for %s: %s", svc.GetName(), err),
				"update azure.yaml so the agent service path stays within the project directory",
			)
		}
		if _, err := os.Stat(defPath); err != nil {
			continue
		}
		return agent_yaml.ContainerAgent{}, false, AgentDefinitionSourceDisk, exterrors.Validation(
			exterrors.CodeAgentDefinitionNotFound,
			fmt.Sprintf("service %q has no runtime definition in azure.yaml; found legacy file %s",
				svc.GetName(), legacy.name),
			legacy.suggestion,
		)
	}

	return agent_yaml.ContainerAgent{}, false, AgentDefinitionSourceDisk, exterrors.Dependency(
		exterrors.CodeAgentDefinitionNotFound,
		fmt.Sprintf("agent definition not found for service %q", svc.GetName()),
		"add the direct agent definition to the azure.ai.agent service in azure.yaml, "+
			"or add an explicit root $ref on the service entry to a direct agent definition",
	)
}

// resolveVoiceAgentForDeploy determines whether the service should deploy a
// prompt-voice agent from its azure.yaml service definition. A non-voice result
// returns found=false so the caller falls through to the container path.
//
// The voice/non-voice decision is delegated to the shared agentkind lookup so
// deploy, Endpoints, and next-step all classify a service identically; this
// function then parses the definition from whichever source agentkind matched.
func resolveVoiceAgentForDeploy(
	svc *azdext.ServiceConfig,
	projectRoot string,
) (agent_yaml.VoiceAgent, bool, error) {
	isVoice, err := agentkind.IsPromptVoice(svc, projectRoot)
	if err != nil {
		return agent_yaml.VoiceAgent{}, false, err
	}
	if !isVoice {
		return agent_yaml.VoiceAgent{}, false, nil
	}
	return VoiceAgentFromResolvedService(svc, projectRoot)
}

// service-level properties (and the `container` CPU/memory config) used by the
// unified azure.ai.agent service entry. The returned struct is merged into the
// service entry's AdditionalProperties at init time.
//
// Note: the agent's prebuilt `image` is NOT included here — it maps onto the core
// [azdext.ServiceConfig.Image] field, which the caller must set from ca.Image so
// it round-trips through azure.yaml.
func AgentDefinitionToServiceProperties(
	ca agent_yaml.ContainerAgent,
	extra *ServiceTargetAgentConfig,
) (*structpb.Struct, error) {
	inline, container, _ := agentDefinitionToInline(ca)

	defStruct, err := MarshalStruct(&inline)
	if err != nil {
		return nil, fmt.Errorf("marshaling agent definition: %w", err)
	}

	cfg := ServiceTargetAgentConfig{}
	if extra != nil {
		cfg = *extra
	}
	if container != nil {
		cfg.Container = container
	}

	cfgStruct, err := MarshalStruct(&cfg)
	if err != nil {
		return nil, fmt.Errorf("marshaling agent service config: %w", err)
	}

	// Merge the deploy/provision config keys onto the definition keys. The two
	// sets are disjoint except `container`, which only the config carries.
	maps.Copy(defStruct.Fields, cfgStruct.GetFields())

	return defStruct, nil
}

// VoiceAgentDefinitionToServiceProperties marshals a VoiceAgent (kind:
// prompt-voice) into the inline service-level properties written to azure.yaml.
// Voice agents carry no container/image/code config, so — unlike the container
// writer — there is no `container` block to merge. The optional extra config is
// still merged so provision-time settings (env, etc.) round-trip.
func VoiceAgentDefinitionToServiceProperties(
	va agent_yaml.VoiceAgent,
	extra *ServiceTargetAgentConfig,
) (*structpb.Struct, error) {
	if err := agent_yaml.ValidateVoiceTelephony(va.Telephony); err != nil {
		return nil, fmt.Errorf("invalid voice telephony definition: %w", err)
	}
	inline := voiceAgentDefinitionToInline(va)

	defStruct, err := MarshalStruct(&inline)
	if err != nil {
		return nil, fmt.Errorf("marshaling voice agent definition: %w", err)
	}

	if extra != nil {
		cfgStruct, err := MarshalStruct(extra)
		if err != nil {
			return nil, fmt.Errorf("marshaling voice agent service config: %w", err)
		}
		maps.Copy(defStruct.Fields, cfgStruct.GetFields())
	}

	return defStruct, nil
}

// VoiceAgentFromResolvedService resolves a prompt-voice agent definition from a
// service entry's direct or root-$ref service-level properties. It returns the
// parsed VoiceAgent and whether a prompt-voice definition was found. Non-voice
// (or absent) definitions return found=false with no error so callers can fall
// through to the container path unchanged.
func VoiceAgentFromResolvedService(
	svc *azdext.ServiceConfig,
	projectRoot string,
) (agent_yaml.VoiceAgent, bool, error) {
	if err := validateRuntimeAgentSources(svc); err != nil {
		return agent_yaml.VoiceAgent{}, false, err
	}
	props := svc.GetAdditionalProperties()
	if props == nil || len(props.GetFields()) == 0 {
		return agent_yaml.VoiceAgent{}, false, nil
	}
	resolved, err := resolveServiceProps(props, svc.GetName(), projectRoot)
	if err != nil {
		return agent_yaml.VoiceAgent{}, false, err
	}
	if !structHasKind(resolved) {
		return agent_yaml.VoiceAgent{}, false, nil
	}
	if err := validateDefinitionOverlayKind(resolved); err != nil {
		return agent_yaml.VoiceAgent{}, false, err
	}
	kind := agent_yaml.AgentKind(resolved.GetFields()["kind"].GetStringValue())
	if !agent_yaml.IsVoiceAgentKind(kind) {
		return agent_yaml.VoiceAgent{}, false, nil
	}
	if err := validateUnsupportedVoiceFields(resolved); err != nil {
		return agent_yaml.VoiceAgent{}, false, err
	}
	if err := validateVoiceRawProperties(resolved); err != nil {
		return agent_yaml.VoiceAgent{}, false, err
	}

	var inline AgentDefinitionInline
	if err := UnmarshalStruct(resolved, &inline); err != nil {
		return agent_yaml.VoiceAgent{}, false, exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("voice agent service config is not valid: %s", err),
			"re-run `azd ai agent init` to regenerate the agent service entry",
		)
	}
	copySnakeDefinitionOverlay(resolved, &inline)
	if err := validateVoiceInlineAgent(inline, resolved); err != nil {
		return agent_yaml.VoiceAgent{}, false, err
	}
	return inline.toVoiceAgent(), true, nil
}

func validateVoiceRawProperties(values *structpb.Struct) error {
	if alias := inlineVoiceSnakeCaseAlias(values.AsMap()); alias != "" {
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("voice agent service config is not valid: %s is not valid inline", alias),
			"use camelCase in inline azure.yaml authoring",
		)
	}
	if validationErrors := agent_yaml.ValidateVoiceRawProperties(values.AsMap()); len(validationErrors) > 0 {
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			"voice agent service config is not valid: "+strings.Join(validationErrors, "; "),
			"fix the voice agent definition in azure.yaml or its root $ref target",
		)
	}
	return nil
}

func inlineVoiceSnakeCaseAlias(values map[string]any) string {
	for _, key := range []string{
		"model_type", "sub_protocol", "target_agent", "conversation_engine", "structured_inputs",
		"output_modalities", "input_schema", "output_schema", "tool_choice", "parallel_tool_calls",
		"max_output_tokens", "code_configuration", "session_configuration", "environment_variables",
	} {
		if _, found := values[key]; found {
			return key
		}
	}
	protocol, _ := values["subProtocol"].(string)
	if protocol != string(agent_yaml.VoiceSubProtocolLive) {
		return ""
	}
	if inputs, ok := values["structuredInputs"].(map[string]any); ok {
		for name, input := range inputs {
			if fields, ok := input.(map[string]any); ok {
				if _, found := fields["default_value"]; found {
					return "structuredInputs." + name + ".default_value"
				}
			}
		}
	}
	delegation, _ := values["delegation"].(map[string]any)
	for _, key := range []string{"agent_name", "agent_version"} {
		if _, found := delegation[key]; found {
			return "delegation." + key
		}
	}
	responses, _ := delegation["responses"].(map[string]any)
	for _, key := range []string{"max_output_tokens", "parallel_tool_calls", "service_tier", "tool_choice"} {
		if _, found := responses[key]; found {
			return "delegation.responses." + key
		}
	}
	choice, _ := responses["toolChoice"].(map[string]any)
	if _, found := choice["server_label"]; found {
		return "delegation.responses.toolChoice.server_label"
	}
	return ""
}

func rejectRootStyleVoiceOverlayAliases(values map[string]any) (map[string]any, error) {
	if alias := inlineVoiceSnakeCaseAlias(values); alias != "" {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("voice agent $ref sibling overlay contains root-style property %q", alias),
			"use camelCase for $ref sibling overlays",
		)
	}
	return values, nil
}

func normalizeRootVoiceDefinitionMap(values map[string]any) (map[string]any, error) {
	aliases := map[string]string{
		"model_type": "modelType", "sub_protocol": "subProtocol",
		"target_agent": "targetAgent", "conversation_engine": "conversationEngine",
		"structured_inputs": "structuredInputs", "output_modalities": "outputModalities",
		"tool_choice": "toolChoice", "parallel_tool_calls": "parallelToolCalls",
		"max_output_tokens": "maxOutputTokens", "code_configuration": "codeConfiguration",
		"session_configuration": "sessionConfiguration", "environment_variables": "environmentVariables",
	}
	for source, target := range aliases {
		if value, found := values[source]; found {
			if _, conflict := values[target]; conflict {
				return nil, exterrors.Validation(
					exterrors.CodeInvalidAgentManifest,
					fmt.Sprintf("voice agent definition contains both %q and %q", source, target),
					"use snake_case in a root $ref definition and camelCase in inline azure.yaml authoring",
				)
			}
			values[target] = value
			delete(values, source)
		}
	}
	if delegation, ok := values["delegation"].(map[string]any); ok {
		for source, target := range map[string]string{"agent_name": "agentName", "agent_version": "agentVersion"} {
			if value, found := delegation[source]; found {
				if _, conflict := delegation[target]; conflict {
					return nil, exterrors.Validation(
						exterrors.CodeInvalidAgentManifest,
						fmt.Sprintf("voice delegation contains both %q and %q", source, target),
						"use snake_case in a root $ref definition",
					)
				}
				delegation[target] = value
				delete(delegation, source)
			}
		}
		if responses, ok := delegation["responses"].(map[string]any); ok {
			for source, target := range map[string]string{
				"max_output_tokens": "maxOutputTokens", "parallel_tool_calls": "parallelToolCalls",
				"service_tier": "serviceTier", "tool_choice": "toolChoice",
			} {
				if value, found := responses[source]; found {
					if _, conflict := responses[target]; conflict {
						return nil, exterrors.Validation(
							exterrors.CodeInvalidAgentManifest,
							fmt.Sprintf("voice responses delegation contains both %q and %q", source, target),
							"use snake_case in a root $ref definition",
						)
					}
					responses[target] = value
					delete(responses, source)
				}
			}
			if choice, ok := responses["toolChoice"].(map[string]any); ok {
				if value, found := choice["server_label"]; found {
					if _, conflict := choice["serverLabel"]; conflict {
						return nil, exterrors.Validation(
							exterrors.CodeInvalidAgentManifest,
							"voice tool choice contains both server_label and serverLabel",
							"use snake_case in a root $ref definition",
						)
					}
					choice["serverLabel"] = value
					delete(choice, "server_label")
				}
			}
		}
	}
	if inputs, ok := values["structuredInputs"].(map[string]any); ok {
		for name, entry := range inputs {
			input, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			if value, found := input["default_value"]; found {
				if _, conflict := input["defaultValue"]; conflict {
					return nil, exterrors.Validation(
						exterrors.CodeInvalidAgentManifest,
						fmt.Sprintf("voice structured input %q contains both default_value and defaultValue", name),
						"use snake_case in a root $ref definition",
					)
				}
				input["defaultValue"] = value
				delete(input, "default_value")
			}
		}
	}
	if policies, ok := values["policies"].([]any); ok {
		for _, entry := range policies {
			policy, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			for source, target := range map[string]string{
				"rai_policy_name": "raiPolicyName", "invocations_moderation": "invocationsModeration",
			} {
				if value, found := policy[source]; found {
					if _, conflict := policy[target]; conflict {
						return nil, exterrors.Validation(
							exterrors.CodeInvalidAgentManifest,
							fmt.Sprintf("voice policy contains both %q and %q", source, target),
							"use snake_case in a root $ref definition",
						)
					}
					policy[target] = value
					delete(policy, source)
				}
			}
		}
	}
	return values, nil
}
