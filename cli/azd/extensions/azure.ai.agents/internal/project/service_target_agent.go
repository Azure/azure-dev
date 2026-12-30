// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"azure.ai.projects/synthesis"
	"azureaiagent/internal/cmd/nextstep"
	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/phasetelemetry"
	"azureaiagent/internal/pkg/agents"
	"azureaiagent/internal/pkg/agents/agent_api"
	"azureaiagent/internal/pkg/agents/agent_yaml"
	"azureaiagent/internal/pkg/azure"
	"azureaiagent/internal/pkg/botservice"
	"azureaiagent/internal/pkg/containerref"
	"azureaiagent/internal/pkg/envkey"
	"azureaiagent/internal/pkg/paths"
	"azureaiagent/internal/shellcmd"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cognitiveservices/armcognitiveservices/v3"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/fatih/color"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// Reference implementation

// displayableProtocolEntry defines a protocol that produces user-visible invocation endpoints.
type displayableProtocolEntry struct {
	Protocol  agent_api.AgentProtocol
	URLPath   string // path suffix in the invocation URL (empty when BuildURL is set)
	EnvSuffix string // suffix used in AGENT_{KEY}_{SUFFIX}_ENDPOINT env vars
	// BuildURL optionally builds a custom invocation URL for this protocol.
	// When set, it overrides the generic URL template that uses URLPath.
	// projectEndpoint is the Foundry project root
	// (https://<account>.services.ai.azure.com/api/projects/<project>).
	BuildURL func(projectEndpoint, agentName string) string
}

// displayableProtocols is the single source of truth for protocols that produce
// user-facing invocation endpoints and env vars.
var displayableProtocols = []displayableProtocolEntry{
	{
		Protocol:  agent_api.AgentProtocolResponses,
		EnvSuffix: "RESPONSES",
		BuildURL:  buildResponsesProtocolURL,
	},
	{
		Protocol:  agent_api.AgentProtocolInvocations,
		EnvSuffix: "INVOCATIONS",
		BuildURL:  buildInvocationsProtocolURL,
	},
	{
		Protocol:  agent_api.AgentProtocolA2A,
		EnvSuffix: "A2A",
		URLPath:   "a2a",
	},
	{
		Protocol:  agent_api.AgentProtocolInvocationsWS,
		EnvSuffix: "INVOCATIONS_WS",
		BuildURL:  buildInvocationsWSProtocolURL,
	},
	{
		Protocol:  agent_api.AgentProtocolVoiceConversationEngine,
		EnvSuffix: "VOICE_CONVERSATION_ENGINE",
		BuildURL:  buildVoiceConversationEngineProtocolURL,
	},
}

// buildResponsesProtocolURL builds the per-agent HTTPS URL for the "responses" protocol.
func buildResponsesProtocolURL(projectEndpoint, agentName string) string {
	return fmt.Sprintf(
		"%s/agents/%s/endpoint/protocols/openai/responses?api-version=%s",
		projectEndpoint, agentName, agent_api.AgentEndpointAPIVersion,
	)
}

func endpointHost(endpoint string) string {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// buildInvocationsProtocolURL builds the per-agent HTTPS URL for the "invocations" protocol.
func buildInvocationsProtocolURL(projectEndpoint, agentName string) string {
	return fmt.Sprintf(
		"%s/agents/%s/endpoint/protocols/invocations?api-version=%s",
		projectEndpoint, agentName, agent_api.AgentEndpointAPIVersion,
	)
}

// buildInvocationsWSProtocolURL builds the Foundry data-plane WebSocket URL for the
// "invocations_ws" protocol. The route is path-based and mirrors the HTTP "invocations" shape:
// the project and agent are carried as path segments under
// /api/projects/<project>/agents/<agent>/endpoint/protocols/invocations_ws, differing only in the
// wss:// scheme and the trailing invocations_ws segment. The only WebSocket query parameters are
// the required api-version and an optional agent_session_id; callers must add their own
// agent_session_id when establishing a session.
//
// Returns "" if projectEndpoint cannot be parsed into a URL with a host: the route requires a host
// (for the wss:// authority) to be callable, so emitting a partial URL would only register a
// non-callable endpoint. Callers (agentInvocationEndpoints) filter out empty results.
func buildInvocationsWSProtocolURL(projectEndpoint, agentName string) string {
	return buildHostedWSProtocolURL(projectEndpoint, agentName, agent_api.AgentProtocolInvocationsWS)
}

func buildVoiceConversationEngineProtocolURL(projectEndpoint, agentName string) string {
	return buildHostedWSProtocolURL(projectEndpoint, agentName, agent_api.AgentProtocolVoiceConversationEngine)
}

func buildHostedWSProtocolURL(projectEndpoint, agentName string, protocol agent_api.AgentProtocol) string {
	projectEndpoint = strings.TrimSpace(projectEndpoint)
	u, err := url.Parse(projectEndpoint)
	if err != nil || u.Host == "" {
		return ""
	}

	return fmt.Sprintf(
		"wss://%s%s/agents/%s/endpoint/protocols/%s?api-version=%s",
		u.Host, strings.TrimRight(u.Path, "/"), agentName, protocol, agent_api.AgentEndpointAPIVersion,
	)
}

func buildVoiceWSProtocolURL(projectEndpoint, agentName string) string {
	projectEndpoint = strings.TrimSpace(projectEndpoint)
	u, err := url.Parse(projectEndpoint)
	if err != nil || u.Host == "" {
		return ""
	}

	return fmt.Sprintf(
		"wss://%s%s/agents/%s/endpoint/protocols/voice?api-version=%s",
		u.Host, strings.TrimRight(u.Path, "/"), agentName, agent_api.AgentEndpointAPIVersion,
	)
}

func buildGPTLiveWSProtocolURL(projectEndpoint, agentName string) string {
	projectEndpoint = strings.TrimSpace(projectEndpoint)
	u, err := url.Parse(projectEndpoint)
	if err != nil || u.Host == "" {
		return ""
	}
	return fmt.Sprintf(
		"wss://%s%s/agents/%s/endpoint/protocols/voice/live/sessions?api-version=%s",
		u.Host, strings.TrimRight(u.Path, "/"), agentName, agent_api.AgentEndpointAPIVersion,
	)
}

func buildVoiceAgentWSProtocolURL(projectEndpoint, agentName string, subProtocol agent_yaml.VoiceSubProtocol) string {
	if subProtocol == agent_yaml.VoiceSubProtocolLive {
		return buildGPTLiveWSProtocolURL(projectEndpoint, agentName)
	}
	return buildVoiceWSProtocolURL(projectEndpoint, agentName)
}

// ProtocolEnvSuffix pairs a user-facing label with the env var suffix
// used in AGENT_{KEY}_{SUFFIX}_ENDPOINT variables.
type ProtocolEnvSuffix struct {
	Label  string // e.g. "Responses"
	Suffix string // e.g. "RESPONSES"
}

// DisplayableProtocolEnvSuffixes returns the label/suffix pairs for all
// displayable protocols. This is the single source of truth shared by
// deployment (registerAgentEnvironmentVariables) and the show command.
func DisplayableProtocolEnvSuffixes() []ProtocolEnvSuffix {
	result := make([]ProtocolEnvSuffix, len(displayableProtocols))
	for i, dp := range displayableProtocols {
		result[i] = ProtocolEnvSuffix{
			Label:  string(dp.Protocol),
			Suffix: dp.EnvSuffix,
		}
	}
	return result
}

// Ensure AgentServiceTargetProvider implements ServiceTargetProvider interface
var _ azdext.ServiceTargetProvider = &AgentServiceTargetProvider{}

// AgentServiceTargetProvider is a minimal implementation of ServiceTargetProvider for demonstration
type AgentServiceTargetProvider struct {
	azdClient           *azdext.AzdClient
	serviceConfig       *azdext.ServiceConfig
	agentDefinitionPath string
	agentDefinitionRef  string
	projectPath         string
	servicePath         string
	// deployContextReady is set by every successful ensureDeployContext path;
	// agentDefinitionPath is only set for the file-based and env-override paths
	// (not the inline unified shape), so both are checked as the idempotency guard.
	deployContextReady         bool
	credential                 azcore.TokenCredential
	tenantId                   string
	env                        *azdext.Environment
	foundryProject             *arm.ResourceID
	projectServices            map[string]*azdext.ServiceConfig
	dependencyEnabled          dependencyEnabled
	dependencyEnv              map[string]string
	promptAgentVersionResolver PromptAgentVersionResolver
	previewReader              func(endpoint, tenantID string) (agentPreviewReader, error)
}

const (
	preBuiltImageArtifactSourceKey = "azure.ai.agents.imageSource"
	// Keep the legacy metadata value for consumers that identify this artifact
	// source; definitions now come from direct/root-$ref azure.yaml services.
	preBuiltImageArtifactSource = "agent.yaml"
	evaluationServiceHost       = "azure.ai.eval"
)

// NewAgentServiceTargetProvider creates a new AgentServiceTargetProvider instance
func NewAgentServiceTargetProvider(azdClient *azdext.AzdClient) azdext.ServiceTargetProvider {
	return &AgentServiceTargetProvider{
		azdClient: azdClient,
	}
}

// Initialize stores and validates the service config. Heavy work such as
// resolving the agent definition, tenant lookup, and credential creation
// remains deferred to deploy-time entrypoints; an explicit $ref is resolved
// here for validation.
func (p *AgentServiceTargetProvider) Initialize(ctx context.Context, serviceConfig *azdext.ServiceConfig) error {
	// Reject unsupported inline references before project lifecycle hooks can
	// resolve them and replace this diagnostic with a missing-file error.
	if err := agent_yaml.ValidateEgressReferenceShape(ServiceConfigProps(serviceConfig).AsMap()["egressPolicy"]); err != nil {
		return exterrors.Validation(exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("agent service %q in %q: %s", serviceConfig.GetName(), "azure.yaml", err),
			"declare egressPolicy inline; only service-root references are supported")
	}
	if err := p.adoptAndResolveServiceConfig(ctx, serviceConfig); err != nil {
		return err
	}
	return validateRegistryConnectionServiceConfig(p.serviceConfig)
}

func validateRegistryConnectionServiceConfig(serviceConfig *azdext.ServiceConfig) error {
	props := ServiceConfigProps(serviceConfig)
	if props == nil || props.GetFields()["registryConnectionId"] == nil {
		return nil
	}

	dockerOptions := serviceConfig.GetDocker()
	if !dockerOptions.GetImagePassthrough() {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"registryConnectionId requires docker.imagePassthrough: true",
			"enable docker.imagePassthrough for the private pre-built image",
		)
	}
	if dockerOptions.GetRemoteBuild() {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"registryConnectionId cannot be combined with docker.remoteBuild",
			"remove docker.remoteBuild and use image passthrough",
		)
	}

	agentDef, _, found, _, err := AgentDefinitionFromService(serviceConfig)
	if err != nil {
		return err
	}
	if found {
		return validateRegistryConnectionDefinition(agentDef)
	}

	return nil
}

// adoptServiceConfig stores the service config azd core supplied
// for the current call. Core re-expands ${VAR} references against
// the environment on every request, so a deploy-time config can
// carry values the Initialize-time snapshot lacked, for example a
// location the user was prompted for during provision. Keeping the
// newest config avoids deploying with the empty strings that unset
// variables expand to.
func (p *AgentServiceTargetProvider) adoptServiceConfig(serviceConfig *azdext.ServiceConfig) {
	if serviceConfig == nil || serviceConfig == p.serviceConfig {
		return
	}
	p.serviceConfig = serviceConfig
	p.agentDefinitionRef = declaredAgentDefinitionRef(serviceConfig)
}

func serviceConfigHasRef(serviceConfig *azdext.ServiceConfig) bool {
	if serviceConfig == nil {
		return false
	}
	props := serviceConfig.GetAdditionalProperties()
	return props != nil && props.GetFields()[AgentDefinitionRefKey] != nil
}

// adoptAndResolveServiceConfig expands a freshly supplied service config before
// lifecycle methods decide whether to use the prompt or hosted agent path.
func (p *AgentServiceTargetProvider) adoptAndResolveServiceConfig(
	ctx context.Context,
	serviceConfig *azdext.ServiceConfig,
) error {
	p.adoptServiceConfig(serviceConfig)
	if err := validateRuntimeAgentSources(p.serviceConfig); err != nil {
		return err
	}
	if !serviceConfigHasRef(p.serviceConfig) {
		return nil
	}
	if err := p.loadProjectPath(ctx); err != nil {
		return err
	}
	return p.resolveServiceConfig()
}

func (p *AgentServiceTargetProvider) validateDeploymentServiceConfig(
	ctx context.Context, serviceConfig *azdext.ServiceConfig,
) error {
	if err := p.adoptAndResolveServiceConfig(ctx, serviceConfig); err != nil {
		return err
	}
	if container := ServiceConfigProps(p.serviceConfig).GetFields()["container"]; container != nil &&
		containsFileRef(container.AsInterface()) {
		if err := p.loadProjectPath(ctx); err != nil {
			return err
		}
		if err := ResolveAgentContainerSettings(p.serviceConfig, p.projectPath); err != nil {
			return err
		}
	}
	return validateHostedAgentContainerSettings(p.serviceConfig.GetName(), ServiceConfigProps(p.serviceConfig))
}

func (p *AgentServiceTargetProvider) loadProjectPath(ctx context.Context) error {
	if p.projectPath != "" {
		return nil
	}
	proj, err := p.azdClient.Project().Get(ctx, nil)
	if err != nil {
		return exterrors.Dependency(
			exterrors.CodeProjectNotFound,
			fmt.Sprintf("failed to get project while resolving agent service: %s", err),
			"run 'azd init' to initialize your project",
		)
	}
	p.projectPath = proj.GetProject().GetPath()
	p.projectServices = proj.GetProject().GetServices()
	return nil
}

func (p *AgentServiceTargetProvider) agentDefinitionValidationServiceConfig() *azdext.ServiceConfig {
	if p.serviceConfig == nil ||
		p.agentDefinitionRef == "" ||
		serviceConfigHasRef(p.serviceConfig) {
		return p.serviceConfig
	}

	validationConfig := proto.Clone(p.serviceConfig).(*azdext.ServiceConfig)
	fields := maps.Clone(p.serviceConfig.GetAdditionalProperties().GetFields())
	fields[AgentDefinitionRefKey] = structpb.NewStringValue(p.agentDefinitionRef)
	validationConfig.AdditionalProperties = &structpb.Struct{
		Fields: fields,
	}
	return validationConfig
}

// resolveServiceConfig expands local $ref includes on the current service
// config. Successful expansion removes the $ref, making repeat calls no-ops.
func (p *AgentServiceTargetProvider) resolveServiceConfig() error {
	if p.serviceConfig == nil || p.projectPath == "" || !serviceConfigHasRef(p.serviceConfig) {
		return nil
	}
	if err := ResolveServiceConfigInPlace(p.serviceConfig, p.projectPath); err != nil {
		if localErr, ok := errors.AsType[*azdext.LocalError](err); ok {
			return localErr
		}
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf(
				"failed to resolve service config for %s: %s",
				p.serviceConfig.Name,
				err,
			),
			"fix the agent service configuration in azure.yaml",
		)
	}
	return nil
}

// ensureDeployContext lazily resolves the agent definition file, the azd
// environment, the tenant, and the credential. Idempotent via
// deployContextReady and agentDefinitionPath. The short-circuit still resolves
// a newer service config before consumers read it.
func (p *AgentServiceTargetProvider) ensureDeployContext(ctx context.Context) error {
	if p.deployContextReady || p.agentDefinitionPath != "" {
		return p.resolveServiceConfig()
	}
	defer phasetelemetry.Start(ctx, phasetelemetry.DeployContextResolution)()
	if p.serviceConfig == nil {
		return exterrors.Internal(
			exterrors.CodeInvalidServiceConfig,
			"service-target Initialize was not called before ensureDeployContext",
		)
	}

	proj, err := p.azdClient.Project().Get(ctx, nil)
	if err != nil {
		return exterrors.Dependency(
			exterrors.CodeProjectNotFound,
			fmt.Sprintf("failed to get project: %s", err),
			"run 'azd init' to initialize your project",
		)
	}
	// adoptServiceConfig records the include before resolution removes it.
	declaredRef := p.agentDefinitionRef
	p.projectPath = proj.Project.Path
	p.projectServices = proj.GetProject().GetServices()
	p.dependencyEnabled = p.isDependencyEnabled
	if err := p.resolveServiceConfig(); err != nil {
		return err
	}
	servicePath := p.serviceConfig.GetRelativePath()
	fullPath, err := paths.JoinAllowRoot(proj.Project.Path, servicePath)
	if err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("invalid service path for %s: %s", p.serviceConfig.Name, err),
			"update azure.yaml so the agent service path stays within the project directory",
		)
	}

	if err := p.ensureEnv(ctx); err != nil {
		return err
	}

	// Recorded before the prompt-agent branch below returns: with the definition
	// carried inline there is no referenced definition file to anchor the skills/ and
	// vector-assets/ convention folders, so the service directory is what locates
	// them.
	p.servicePath = fullPath

	// Prompt (kind=prompt) agents target the managed harness, not an ARM
	// Foundry project. They self-authenticate via the harness client and carry
	// their entire deploy target in the service config, so skip the
	// subscription/tenant/credential resolution the hosted path needs.
	if ServiceIsPromptAgent(p.serviceConfig) {
		return p.resolveAgentDefinitionPath(proj.Project.Path, servicePath, fullPath, declaredRef)
	}

	// Get subscription ID from environment
	azdEnvClient := p.azdClient.Environment()
	resp, err := azdEnvClient.GetValue(ctx, &azdext.GetEnvRequest{
		EnvName: p.env.Name,
		Key:     "AZURE_SUBSCRIPTION_ID",
	})
	if err != nil {
		return fmt.Errorf("failed to get AZURE_SUBSCRIPTION_ID: %w", err)
	}

	subscriptionId := resp.Value
	if subscriptionId == "" {
		return exterrors.Dependency(
			exterrors.CodeMissingAzureSubscription,
			"AZURE_SUBSCRIPTION_ID is required: environment variable was not found in the current azd environment",
			"run 'azd env get-values' to verify environment values, or initialize/project-bind "+
				"with 'azd ai agent init --project-id ...'",
		)
	}

	// Get the tenant ID
	endCredential := phasetelemetry.Start(ctx, phasetelemetry.CredentialAcquisition)
	defer endCredential()
	tenantResponse, err := p.azdClient.Account().LookupTenant(ctx, &azdext.LookupTenantRequest{
		SubscriptionId: subscriptionId,
	})
	if err != nil {
		return exterrors.Auth(
			exterrors.CodeTenantLookupFailed,
			fmt.Sprintf("failed to get tenant ID for subscription %s: %s", subscriptionId, err),
			"verify your Azure login with 'azd auth login' and that you have access to this subscription",
		)
	}
	p.tenantId = tenantResponse.TenantId

	// Create Azure credential
	cred, err := azidentity.NewAzureDeveloperCLICredential(&azidentity.AzureDeveloperCLICredentialOptions{
		TenantID:                   p.tenantId,
		AdditionallyAllowedTenants: []string{"*"},
	})
	if err != nil {
		return exterrors.Auth(
			exterrors.CodeCredentialCreationFailed,
			fmt.Sprintf("failed to create Azure credential: %s", err),
			"run 'azd auth login' to authenticate",
		)
	}
	p.credential = cred
	endCredential()

	return p.resolveAgentDefinitionPath(proj.Project.Path, servicePath, fullPath, declaredRef)
}

// resolveAgentDefinitionPath validates the service definition and records the
// raw target path for prompt-agent root $refs.
//
// declaredRef is the root `$ref` the service entry carried in azure.yaml before
// the include machinery expanded it, or "" when the service declares none.
func (p *AgentServiceTargetProvider) resolveAgentDefinitionPath(
	projectPath, servicePath, fullPath string,
	declaredRef string,
) error {
	if err := validateRuntimeAgentSources(p.serviceConfig); err != nil {
		return err
	}

	// A root $ref supplies the definition through the shared resolver.
	// Prompt agents also anchor skills/ and vector-assets/ next to the
	// referenced YAML or JSON file, so record where it lives.
	if declaredRef != "" && ServiceIsPromptAgent(p.serviceConfig) {
		resolved, err := resolveDeclaredRefPath(projectPath, declaredRef, p.serviceConfig.Name)
		if err != nil {
			return err
		}
		if _, statErr := os.Stat(resolved); statErr != nil {
			// A declared-but-missing target is a typo, not an opt-out. Falling
			// back to the convention here would deploy a different file than the
			// one azure.yaml names.
			return exterrors.Dependency(
				exterrors.CodeAgentDefinitionNotFound,
				fmt.Sprintf("agent definition %q referenced by service %q does not exist",
					declaredRef, p.serviceConfig.Name),
				"correct the $ref: path in azure.yaml",
			)
		}
		p.agentDefinitionPath = resolved
		fmt.Printf("Using agent definition: %s\n", color.New(color.FgHiGreen).Sprint(resolved))
		p.deployContextReady = true
		return nil
	}

	// Unified shape: the agent definition is carried inline on the service entry,
	// so no referenced definition file is required.
	if _, _, found, _, defErr := AgentDefinitionFromResolvedService(
		p.serviceConfig,
		projectPath,
	); defErr != nil {
		return defErr
	} else if found {
		p.deployContextReady = true
		return nil
	}

	// The call above answers for hosted agents only: it reports found=false when
	// the entry declares a different kind. Ask the prompt resolver as well, so an
	// inline prompt agent is not sent looking for a file it does not have.
	if _, found, promptErr := PromptAgentFromResolvedService(
		p.serviceConfig,
		projectPath,
	); promptErr != nil {
		return promptErr
	} else if found {
		p.deployContextReady = true
		return nil
	}

	_, _, _, err := agentDefinitionFromDisk(p.serviceConfig, projectPath)
	return err
}

// AgentDefinitionRefKey is the azure.yaml service key that points at the file
// supplying the agent definition, relative to the project directory.
//
// It is the standard Foundry file-include directive rather than a key azd
// invents: the same `$ref` every other Foundry resource uses, resolved by the
// same machinery (see [foundry.ResolveFileRefs]). Reusing it means one spelling,
// one set of path rules, and one schema for "this entry lives in another file".
const AgentDefinitionRefKey = "$ref"

// declaredAgentDefinitionRef returns the root `$ref` declared on the service
// entry in azure.yaml, or "" when the service carries its definition inline.
//
// It must be called before [ResolveServiceConfigInPlace], which expands the
// directive and removes the key.
//
// Service-level properties are checked before the nested config block so the
// unified shape wins, matching how the inline agent definition is resolved.
func declaredAgentDefinitionRef(svc *azdext.ServiceConfig) string {
	if svc == nil {
		return ""
	}
	props := svc.GetAdditionalProperties()
	if props == nil {
		return ""
	}
	value, ok := props.GetFields()[AgentDefinitionRefKey]
	if ok {
		return strings.TrimSpace(value.GetStringValue())
	}
	return ""
}

// resolveDeclaredRefPath resolves a `$ref` value against the project root and
// confines it there.
//
// The project root — not the service directory — is the anchor because that is
// what [foundry.ResolveFileRefs] already uses when it expands the same value.
// Anchoring differently here would make the file azd reads for the convention
// folders a different file from the one whose contents were merged onto the
// service entry.
func resolveDeclaredRefPath(projectPath, declared, serviceName string) (string, error) {
	if filepath.IsAbs(declared) || strings.HasPrefix(declared, "/") || strings.HasPrefix(declared, `\`) {
		return "", exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("$ref %q on service %q must be a relative path", declared, serviceName),
			"use a path relative to the directory holding azure.yaml (e.g. $ref: ./agents/triage.yaml)",
		)
	}

	resolved, err := paths.JoinAllowRoot(projectPath, filepath.FromSlash(declared))
	if err != nil {
		return "", exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("invalid $ref path %q on service %q: %s", declared, serviceName, err),
			"update azure.yaml so the $ref stays within the project directory",
		)
	}

	if ext := strings.ToLower(filepath.Ext(resolved)); ext != ".yaml" && ext != ".yml" && ext != ".json" {
		return "", exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("$ref %q on service %q must be a YAML or JSON file (.yaml, .yml, or .json)", declared, serviceName),
			"point $ref: at a .yaml, .yml, or .json file",
		)
	}

	return resolved, nil
}

// ensureEnv lazily populates p.env from the azd host. Idempotent and cheap
// enough for non-deploy entrypoints (Endpoints, registerAgentEnvironmentVariables).
func (p *AgentServiceTargetProvider) ensureEnv(ctx context.Context) error {
	if p.env != nil {
		return nil
	}
	currEnv, err := synthesis.CurrentEnvironment(ctx, p.azdClient)
	if err != nil {
		return exterrors.Dependency(
			exterrors.CodeEnvironmentNotFound,
			fmt.Sprintf("failed to get current environment: %s", err),
			"run 'azd env new' to create an environment",
		)
	}
	p.env = currEnv.Environment
	return nil
}

func (p *AgentServiceTargetProvider) isDependencyEnabled(ctx context.Context, serviceName string) (bool, error) {
	resp, err := p.azdClient.Project().GetServiceConfigValue(ctx, &azdext.GetServiceConfigValueRequest{
		ServiceName: serviceName,
		Path:        "condition",
	})
	if err != nil {
		return false, fmt.Errorf("read deployment condition for service %q: %w", serviceName, err)
	}
	if !resp.GetFound() {
		return true, nil
	}
	conditionValue, err := dependencyConditionValue(resp.GetValue())
	if err != nil {
		return false, fmt.Errorf("read deployment condition for service %q: %w", serviceName, err)
	}
	if strings.TrimSpace(conditionValue) == "" {
		return true, nil
	}
	condition, err := ExpandEnv(conditionValue, func(name string) string {
		return p.dependencyEnvValue(name)
	})
	if err != nil {
		return false, fmt.Errorf("malformed deployment condition for service %q: %w", serviceName, err)
	}
	// Keep this list aligned with pkg/project/service_config.go:isConditionTrue;
	// extensions cannot import that unexported core helper.
	switch condition {
	case "1", "true", "TRUE", "True", "yes", "YES", "Yes":
		return true, nil
	default:
		return false, nil
	}
}

func dependencyConditionValue(value *structpb.Value) (string, error) {
	if value == nil {
		return "", nil
	}
	switch kind := value.Kind.(type) {
	case *structpb.Value_StringValue:
		return kind.StringValue, nil
	case *structpb.Value_BoolValue:
		return strconv.FormatBool(kind.BoolValue), nil
	case *structpb.Value_NumberValue:
		return strconv.FormatFloat(kind.NumberValue, 'g', -1, 64), nil
	case *structpb.Value_NullValue:
		return "", nil
	default:
		return "", fmt.Errorf("condition must be a string, boolean, or number")
	}
}

func (p *AgentServiceTargetProvider) dependencyEnvValue(name string) string {
	if value, ok := p.dependencyEnv[name]; ok {
		return value
	}
	return os.Getenv(name)
}

// agentServiceKey converts a service name into the environment key segment
// shared by agent deployment state.
func agentServiceKey(serviceName string) string {
	serviceKey := strings.ReplaceAll(serviceName, " ", "_")
	serviceKey = strings.ReplaceAll(serviceKey, "-", "_")
	return strings.ToUpper(serviceKey)
}

// Endpoints returns endpoints exposed by the agent service
func (p *AgentServiceTargetProvider) Endpoints(
	ctx context.Context,
	serviceConfig *azdext.ServiceConfig,
	targetResource *azdext.TargetResource,
) ([]string, error) {
	if err := p.adoptAndResolveServiceConfig(ctx, serviceConfig); err != nil {
		return nil, err
	}
	if err := p.loadProjectPath(ctx); err != nil {
		return nil, err
	}

	validation, err := ValidateAgentEndpointOperation(
		p.agentDefinitionValidationServiceConfig(),
		p.projectPath,
		AgentEndpointOperationReport,
	)
	if err != nil {
		return nil, err
	}

	azdEnv, err := p.endpointEnvironmentValues(ctx)
	if err != nil {
		return nil, err
	}

	if validation.Kind == agent_yaml.AgentKindPrompt {
		endpoint, err := ResolvePromptAgentDeploymentEndpoint(
			ctx,
			p.azdClient,
			azdEnv,
			serviceConfig.Name,
			p.promptAgentVersionResolver,
		)
		if err != nil {
			return nil, err
		}
		return []string{endpoint}, nil
	}

	serviceKey := agentServiceKey(serviceConfig.Name)
	agentNameKey := fmt.Sprintf("AGENT_%s_NAME", serviceKey)
	agentVersionKey := fmt.Sprintf("AGENT_%s_VERSION", serviceKey)

	if agent_yaml.IsVoiceAgentKind(validation.Kind) {
		endpoint, err := ResolveVoiceAgentDeploymentEndpoint(azdEnv, serviceConfig.Name)
		if err != nil {
			return nil, err
		}
		return []string{endpoint}, nil
	}

	if azdEnv["FOUNDRY_PROJECT_ENDPOINT"] == "" {
		return nil, exterrors.Dependency(
			exterrors.CodeMissingAiProjectEndpoint,
			"FOUNDRY_PROJECT_ENDPOINT is required: environment variable was not found in the current azd environment",
			"run 'azd provision' or connect to an existing project via 'azd ai agent init --project-id <resource-id>'",
		)
	}

	if azdEnv[agentNameKey] == "" || azdEnv[agentVersionKey] == "" {
		return nil, exterrors.Dependency(
			exterrors.CodeMissingAgentEnvVars,
			fmt.Sprintf("%s and %s environment variables are required", agentNameKey, agentVersionKey),
			"run 'azd deploy' to deploy the agent and set these variables",
		)
	}

	// Collect per-protocol endpoint env vars
	var endpoints []string
	for _, dp := range displayableProtocols {
		key := fmt.Sprintf("AGENT_%s_%s_ENDPOINT", serviceKey, dp.EnvSuffix)
		if val := azdEnv[key]; val != "" {
			endpoints = append(endpoints, val)
		}
	}

	if len(endpoints) == 0 {
		return nil, exterrors.Dependency(
			exterrors.CodeMissingAgentEnvVars,
			fmt.Sprintf("no agent endpoint variables found for service %s", serviceKey),
			"run 'azd deploy' to deploy the agent and set these variables",
		)
	}

	return endpoints, nil
}

// ResolveVoiceAgentDeploymentEndpoint returns a persisted voice WebSocket endpoint
// only when the deployment state has the shape written by a voice deployment.
func ResolveVoiceAgentDeploymentEndpoint(envValues map[string]string, serviceName string) (string, error) {
	endpointKey := fmt.Sprintf("AGENT_%s_ENDPOINT", agentServiceKey(serviceName))
	endpoint := strings.TrimSpace(envValues[endpointKey])
	if endpoint == "" {
		return "", exterrors.Dependency(
			exterrors.CodeMissingAgentEnvVars,
			fmt.Sprintf("%s environment variable is required", endpointKey),
			"run `azd deploy` to deploy the voice agent and set its callable endpoint",
		)
	}

	parsed, err := url.Parse(endpoint)
	if err != nil || parsed == nil ||
		!strings.EqualFold(parsed.Scheme, "wss") || parsed.Hostname() == "" {
		return "", invalidAgentEndpointState(
			serviceName,
			"voice",
			"run `azd deploy` to deploy the voice agent and refresh its callable endpoint",
		)
	}
	path := strings.TrimRight(parsed.Path, "/")
	if !strings.HasSuffix(path, "/endpoint/protocols/voice") &&
		!strings.HasSuffix(path, "/endpoint/protocols/voice/live/sessions") {
		return "", invalidAgentEndpointState(
			serviceName,
			"voice",
			"run `azd deploy` to deploy the voice agent and refresh its callable endpoint",
		)
	}
	return endpoint, nil
}

func invalidAgentEndpointState(serviceName, kind, suggestion string) error {
	return exterrors.Dependency(
		exterrors.CodeMissingAgentEnvVars,
		fmt.Sprintf(
			"persisted deployment state for service %q does not contain a %s agent endpoint",
			serviceName,
			kind,
		),
		suggestion,
	)
}

func (p *AgentServiceTargetProvider) endpointEnvironmentValues(ctx context.Context) (map[string]string, error) {
	if err := p.ensureEnv(ctx); err != nil {
		return nil, err
	}
	resp, err := p.azdClient.Environment().GetValues(ctx, &azdext.GetEnvironmentRequest{
		Name: p.env.Name,
	})
	if err != nil {
		return nil, exterrors.Dependency(
			exterrors.CodeEnvironmentValuesFailed,
			fmt.Sprintf("failed to get environment values: %s", err),
			"run 'azd env get-values' to verify environment state",
		)
	}

	azdEnv := make(map[string]string, len(resp.KeyValues))
	for _, value := range resp.KeyValues {
		if value == nil {
			continue
		}
		azdEnv[value.Key] = value.Value
	}
	return azdEnv, nil
}

// GetTargetResource returns a custom target resource for the agent service
func (p *AgentServiceTargetProvider) GetTargetResource(
	ctx context.Context,
	subscriptionId string,
	serviceConfig *azdext.ServiceConfig,
	defaultResolver func() (*azdext.TargetResource, error),
) (*azdext.TargetResource, error) {
	if err := p.validateDeploymentServiceConfig(ctx, serviceConfig); err != nil {
		return nil, err
	}
	if p.isPromptAgentService() {
		return &azdext.TargetResource{SubscriptionId: subscriptionId}, nil
	}

	if err := p.ensureDeployContext(ctx); err != nil {
		return nil, err
	}
	serviceConfig = p.serviceConfig
	// Ensure Foundry project is loaded
	if err := p.ensureFoundryProject(ctx); err != nil {
		return nil, err
	}

	// Extract account name from parent resource ID
	if p.foundryProject.Parent == nil {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidFoundryResourceId,
			"invalid resource ID: missing parent account",
			"verify the AZURE_AI_PROJECT_ID is a valid Microsoft Foundry project resource ID",
		)
	}

	accountName := p.foundryProject.Parent.Name
	projectName := p.foundryProject.Name

	// Create Cognitive Services Projects client
	projectsClient, err := armcognitiveservices.NewProjectsClient(
		p.foundryProject.SubscriptionID, p.credential, azure.NewArmClientOptions())
	if err != nil {
		return nil, exterrors.Internal(
			exterrors.CodeCognitiveServicesClientFailed,
			fmt.Sprintf("failed to create Cognitive Services Projects client: %s", err))
	}

	// Get the Microsoft Foundry project
	projectResp, err := projectsClient.Get(ctx, p.foundryProject.ResourceGroupName, accountName, projectName, nil)
	if err != nil {
		return nil, exterrors.ServiceFromAzure(err, exterrors.OpGetFoundryProject)
	}

	// Construct the target resource
	targetResource := &azdext.TargetResource{
		SubscriptionId:    p.foundryProject.SubscriptionID,
		ResourceGroupName: p.foundryProject.ResourceGroupName,
		ResourceName:      projectName,
		ResourceType:      "Microsoft.CognitiveServices/accounts/projects",
		Metadata: map[string]string{
			"accountName": accountName,
			"projectName": projectName,
		},
	}

	// Add location if available
	if projectResp.Location != nil {
		targetResource.Metadata["location"] = *projectResp.Location
	}

	return targetResource, nil
}

// Package performs packaging for the agent service
func (p *AgentServiceTargetProvider) Package(
	ctx context.Context,
	serviceConfig *azdext.ServiceConfig,
	serviceContext *azdext.ServiceContext,
	progress azdext.ProgressReporter,
) (phaseResult0 *azdext.ServicePackageResult, phaseErr error) {
	ctx, timing := phasetelemetry.Begin(ctx, phasetelemetry.Package, phasetelemetry.Provider, phasetelemetry.Reporter(p.azdClient))
	defer func() { timing.End(ctx, phaseErr) }()

	if err := p.prepareGatedOperation(ctx, serviceConfig); err != nil {
		return nil, err
	}
	// Prompt agents have no container/code to build — the harness owns the
	// runtime. Skip packaging entirely.
	if p.isPromptAgentService() {
		return &azdext.ServicePackageResult{}, nil
	}

	if err := p.ensureDeployContext(ctx); err != nil {
		return nil, err
	}
	serviceConfig = p.serviceConfig
	agentDef, isContainerAgent, err := p.loadContainerAgentDefinition()
	if err != nil {
		return nil, err
	}
	if !isContainerAgent {
		return &azdext.ServicePackageResult{}, nil
	}
	if err := validateRegistryConnectionDefinition(agentDef); err != nil {
		return nil, err
	}

	// Code deploy takes precedence over stale or mixed image configuration.
	if agentDef.CodeConfiguration != nil {
		progress("Packaging code")
		zipPath, sha256Hex, err := p.packageCodeDeploy(ctx, serviceConfig)
		if err != nil {
			return nil, exterrors.InternalFromError(err, exterrors.OpContainerPackage, "code packaging failed")
		}

		return &azdext.ServicePackageResult{
			Artifacts: []*azdext.Artifact{
				{
					Kind:         azdext.ArtifactKind_ARTIFACT_KIND_ARCHIVE,
					Location:     zipPath,
					LocationKind: azdext.LocationKind_LOCATION_KIND_LOCAL,
					Metadata: map[string]string{
						"type":   "code-zip",
						"sha256": sha256Hex,
					},
				},
			},
		}, nil
	}

	// Core image passthrough owns the artifact lifecycle for all pre-built images,
	// whether the source registry is public or accessed through a Foundry connection.
	if serviceConfig.GetDocker().GetImagePassthrough() {
		// The core Docker framework packages before this target and adds its artifact
		// to the shared context. Do not return it again from the target.
		if findImagePassthroughArtifact(serviceContext.Package) != nil {
			return &azdext.ServicePackageResult{}, nil
		}

		// Keep direct extension callers compatible when core has not packaged first.
		progress("Packaging pre-built container image")
		artifacts, err := p.packageContainer(ctx, serviceConfig, serviceContext)
		if err != nil {
			return nil, err
		}
		return &azdext.ServicePackageResult{Artifacts: artifacts}, nil
	}

	usePreBuiltImage, err := p.shouldUsePreBuiltImage(ctx, agentDef)
	if err != nil {
		return nil, err
	}
	if usePreBuiltImage {
		progress("Using pre-built container image, skipping package")
		return &azdext.ServicePackageResult{
			Artifacts: []*azdext.Artifact{preBuiltImageArtifact(agentDef.Image)},
		}, nil
	}
	var packageArtifact *azdext.Artifact
	var newArtifacts []*azdext.Artifact

	progress("Packaging container")
	for _, artifact := range serviceContext.Package {
		if artifact.Kind == azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER {
			packageArtifact = artifact
			break
		}
	}

	if packageArtifact == nil {
		var buildArtifact *azdext.Artifact
		for _, artifact := range serviceContext.Build {
			if artifact.Kind == azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER {
				buildArtifact = artifact
				break
			}
		}

		if buildArtifact == nil {
			buildRequest := &azdext.ContainerBuildRequest{
				ServiceName:    serviceConfig.Name,
				ServiceContext: serviceContext,
			}
			endBuild := phasetelemetry.Start(ctx, phasetelemetry.ImageBuild)
			buildResponse, err := p.azdClient.
				Container().
				Build(ctx, buildRequest)
			endBuild()
			if err != nil {
				return nil, exterrors.FromHost(err, exterrors.OpContainerBuild, "container build failed")
			}

			serviceContext.Build = append(serviceContext.Build, buildResponse.Result.Artifacts...)
		}

		artifacts, err := p.packageContainer(ctx, serviceConfig, serviceContext)
		if err != nil {
			return nil, err
		}

		newArtifacts = append(newArtifacts, artifacts...)
	}

	return &azdext.ServicePackageResult{
		Artifacts: newArtifacts,
	}, nil
}

func (p *AgentServiceTargetProvider) packageContainer(
	ctx context.Context,
	serviceConfig *azdext.ServiceConfig,
	serviceContext *azdext.ServiceContext,
) ([]*azdext.Artifact, error) {
	defer phasetelemetry.Start(ctx, phasetelemetry.ImagePackaging)()

	packageResponse, err := p.azdClient.Container().Package(ctx, &azdext.ContainerPackageRequest{
		ServiceName:    serviceConfig.Name,
		ServiceContext: serviceContext,
	})
	if err != nil {
		return nil, exterrors.FromHost(err, exterrors.OpContainerPackage, "container package failed")
	}

	return packageResponse.Result.Artifacts, nil
}

// Publish performs the publish operation for the agent service
func (p *AgentServiceTargetProvider) Publish(
	ctx context.Context,
	serviceConfig *azdext.ServiceConfig,
	serviceContext *azdext.ServiceContext,
	targetResource *azdext.TargetResource,
	publishOptions *azdext.PublishOptions,
	progress azdext.ProgressReporter,
) (phaseResult0 *azdext.ServicePublishResult, phaseErr error) {
	ctx, timing := phasetelemetry.Begin(ctx, phasetelemetry.Publish, phasetelemetry.Provider, phasetelemetry.Reporter(p.azdClient))
	defer func() { timing.End(ctx, phaseErr) }()

	if err := p.prepareGatedOperation(ctx, serviceConfig); err != nil {
		return nil, err
	}
	// Prompt agents have no container image to publish.
	if p.isPromptAgentService() {
		return &azdext.ServicePublishResult{}, nil
	}

	if err := p.ensureDeployContext(ctx); err != nil {
		return nil, err
	}
	serviceConfig = p.serviceConfig

	agentDef, isContainerAgent, err := p.loadContainerAgentDefinition()
	if err != nil {
		return nil, err
	}
	if !isContainerAgent || agentDef.CodeConfiguration != nil {
		return &azdext.ServicePublishResult{}, nil
	}

	// A pre-built image does not start a container publish operation. Preserve
	// this fast path; Activity Bot selection still runs in Deploy because the
	// deployed agent identity is required to prefer an already-bound bot.
	if preBuiltArtifact := findPreBuiltImageArtifact(serviceContext.Package); preBuiltArtifact != nil {
		progress("Using pre-built container image, skipping publish")
		return &azdext.ServicePublishResult{
			Artifacts: []*azdext.Artifact{preBuiltArtifact},
		}, nil
	}

	progress("Publishing container")
	publishRequest := &azdext.ContainerPublishRequest{
		ServiceName:    serviceConfig.Name,
		ServiceContext: serviceContext,
	}
	endPush := phasetelemetry.Start(ctx, phasetelemetry.ImagePush)
	publishResponse, err := p.azdClient.
		Container().
		Publish(ctx, publishRequest)
	endPush()

	if err != nil {
		return nil, classifyContainerPublishError(err)
	}

	return &azdext.ServicePublishResult{
		Artifacts: publishResponse.Result.Artifacts,
	}, nil
}

func classifyContainerPublishError(err error) error {
	if isPrivateACRNetworkAccessError(err) {
		return exterrors.Dependency(
			exterrors.CodePrivateACRNetworkAccessFailed,
			fmt.Sprintf(
				"container publish failed because the Azure Container Registry may be blocking network access: %s",
				err,
			),
			"allowlist the public outbound IP/CIDR of the dev environment running `azd deploy` in the ACR "+
				"firewall/network settings. If `docker.remoteBuild: true` is enabled, first set "+
				"`docker.remoteBuild: false` for this service because remote build worker IPs are not predictable. "+
				"Ensure Docker or Podman is installed and running, then run `azd deploy` again.",
		)
	}

	if isACRPermissionError(err) {
		return exterrors.Dependency(
			exterrors.CodeACRPermissionDenied,
			fmt.Sprintf(
				"container publish failed because your identity does not have permission to push "+
					"to the Azure Container Registry: %s",
				err,
			),
			acrPermissionSuggestionFor(err),
		)
	}

	return exterrors.FromHost(err, exterrors.OpContainerPublish, "container publish failed")
}

// acrPermissionSuggestionFor is the user-facing remediation text for
// CodeACRPermissionDenied. It offers a primary RBAC fix and an in-place
// fallback that switches the service to code (zip) deploy without re-running
// `azd ai agent init`.
//
// The recommended role depends on which API was denied:
//   - Remote-build path (docker.remoteBuild: true -- the new container deploy
//     default): the failing action is typically
//     Microsoft.ContainerRegistry/registries/listBuildSourceUploadUrl/action
//     or .../scheduleRun/action. AcrPush is data-plane only and does NOT grant
//     these; the correct role is "Container Registry Tasks Contributor".
//   - Local-push path (docker.remoteBuild: false): the failing action is the
//     docker push itself; AcrPush is sufficient.
//
// The emitted `az role assignment create` command uses the role definition
// GUID (not the display name) for the --role argument. GUIDs are guaranteed
// stable; display names could in principle be renamed by Azure. The human
// role name is still shown in the surrounding prose so the user understands
// what they are assigning.
//
// When the underlying error includes the principal's object id and/or the ACR
// resource scope (typical of ARM 403 responses), those values are substituted
// into the command so the user can paste it as-is. Otherwise placeholders
// are shown. ASCII-only per repo style.
func acrPermissionSuggestionFor(err error) string {
	assignee := "<your-object-id>"
	scope := "<acr-resource-id>"
	msgRaw := ""
	if err != nil {
		msgRaw = err.Error()
		if m := armObjectIDRe.FindStringSubmatch(msgRaw); len(m) == 2 {
			assignee = m[1]
		}
		if m := armACRScopeRe.FindStringSubmatch(msgRaw); len(m) == 2 {
			scope = m[1]
		}
	}

	isRemoteBuildPath := false
	if msgRaw != "" {
		lower := strings.ToLower(msgRaw)
		isRemoteBuildPath = containsAny(lower,
			"listbuildsourceuploadurl",
			"schedulerun",
			"remote build failed",
		)
	}

	// Role identifiers come from developer_rbac_check.go (same package).
	// Names are for prose; IDs are what the `az` command actually uses.
	primaryRoleName := "AcrPush"
	primaryRoleID := roleAcrPush
	pathContext := "data-plane push (used when docker.remoteBuild: false)"
	abacLine := fmt.Sprintf(
		"    - Container Registry Repository Writer   (role ID: %s)   for ABAC-mode registries",
		roleAcrRepositoryWriter,
	)
	if isRemoteBuildPath {
		primaryRoleName = "Container Registry Tasks Contributor"
		primaryRoleID = roleContainerRegistryTasksContributor
		pathContext = "ACR Tasks remote build (used when docker.remoteBuild: true)"
		// For Tasks-based builds on ABAC-mode registries, RepositoryWriter alone
		// does not cover Tasks actions. Owner / Contributor remain the broad
		// options.
		abacLine = "    - For ABAC-mode registries, an Owner or Contributor assignment may also be needed"
	}

	primaryLine := fmt.Sprintf("    - %s   (role ID: %s)", primaryRoleName, primaryRoleID)
	azCommand := fmt.Sprintf(
		`az role assignment create --assignee %s --role %s --scope %s`,
		assignee, primaryRoleID, scope,
	)

	return "Your identity needs permission to push container images to the Azure Container Registry.\n\n" +
		"This deployment failed on the " + pathContext + " path.\n\n" +
		"Recommended fix (keep container deploy):\n" +
		"  Ask a subscription Owner or User Access Administrator to assign one of these roles to your\n" +
		"  identity, then re-run `azd up`:\n" +
		primaryLine + "\n" +
		abacLine + "\n\n" +
		"  Example (run as a subscription Owner or User Access Administrator):\n" +
		"    " + azCommand + "\n\n" +
		"Alternative (switch this service to code (zip) deploy; no ACR push required):\n" +
		"  Code (zip) deploy uploads your source code directly to Foundry Agent Service.\n" +
		"  The service runs your agent in a Microsoft-managed platform container -- you do\n" +
		"  NOT need a Dockerfile or a custom container image. No container is built or\n" +
		"  pushed, so no ACR permissions are needed.\n\n" +
		"  Supported runtimes: python_3_13, python_3_14, dotnet_10\n\n" +
		"  Learn more: https://learn.microsoft.com/azure/foundry/agents/how-to/deploy-hosted-agent-code\n\n" +
		"  To switch (no need to re-run `azd ai agent init`):\n" +
		"  1. Open the service's agent definition in azure.yaml (or its root $ref target)\n" +
		"     and add a `codeConfiguration:` block under\n" +
		"     the hosted agent, for example:\n" +
		"        codeConfiguration:\n" +
		"          runtime: python_3_13          # or dotnet_10\n" +
		"          entryPoint: app.py             # or MyAgent.dll\n" +
		"  2. Run: azd env set AZD_AGENT_SKIP_ACR true\n" +
		"     (subsequent provisioning will skip creating ACR; an already-provisioned\n" +
		"     ACR is not deleted automatically)\n" +
		"  3. Re-run: azd up"
}

func isPrivateACRNetworkAccessError(err error) bool {
	if err == nil {
		return false
	}

	message := strings.ToLower(err.Error())
	hasACRContext := containsAny(message, acrContextSignals...)

	networkSignals := []string{
		"public network access",
		"private endpoint",
		"network rule",
		"firewall",
		"i/o timeout",
		"connection timed out",
		"tls handshake timeout",
		"connection refused",
		"no such host",
	}
	hasNetworkSignal := containsAny(message, networkSignals...)

	// Specific signal: ACR firewall block list. The "client with ip address ...
	// not allowed access" wording is unambiguous so we accept it standalone.
	if strings.Contains(message, "client with ip address") &&
		strings.Contains(message, "not allowed access") {
		return true
	}

	// Remote-build wrapper: require BOTH an explicit network signal AND ACR
	// context. The previous OR variant false-classified RBAC failures whose
	// only "signal" was the word "forbidden" -- those are now handled by
	// isACRPermissionError.
	if strings.Contains(message, "remote build failed") &&
		strings.Contains(message, "local fallback unavailable") {
		return hasNetworkSignal && hasACRContext
	}

	return hasACRContext && hasNetworkSignal
}

// isACRPermissionError reports whether err is an ACR push/build failure caused
// by missing RBAC or auth (as opposed to network access). Predicate is AND:
// the error must reference ACR (by login server, ARM resource type, or
// human-readable name) AND carry an explicit permission signal.
func isACRPermissionError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())

	if !containsAny(message, acrContextSignals...) {
		return false
	}

	permissionSignals := []string{
		"denied: requested access to the resource is denied",
		"unauthorized",
		"authentication required",
		"authorization failed",
		"authorizationfailed", // ARM ErrorCode (no space)
		"does not have authorization",
		"does not have rbac permission",
		"acrpush",
		"insufficient_scope",
		"repository access not allowed",
		"failed to fetch oauth token",
		"acr_token",
		"token exchange",
	}
	if containsAny(message, permissionSignals...) {
		return true
	}

	// Word-bounded 401/403 plus an explicit permission noun nearby. Avoid
	// bare "forbidden" / "token" matches that overlap with other failure modes.
	if has40xRe.MatchString(message) &&
		containsAny(message, "denied", "forbidden", "permission", "not authorized") {
		return true
	}

	return false
}

// acrContextSignals are substrings that indicate the error references an
// Azure Container Registry. ".azurecr.io" covers docker-push errors;
// "microsoft.containerregistry" covers ARM-side errors from the remote-build
// path (e.g. listBuildSourceUploadUrl/scheduleRun) which do NOT include the
// login server in the URL. The human-readable variants catch wrapper text.
var acrContextSignals = []string{
	".azurecr.io",
	"microsoft.containerregistry",
	"azure container registry",
	"container registry",
}

// has40xRe matches a bare 401 or 403 status code with word boundaries to avoid
// false positives on arbitrary digit runs.
var has40xRe = regexp.MustCompile(`(?i)\b40[13]\b`)

// armObjectIDRe extracts the principal object id from an ARM AuthorizationFailed
// error message of the form: ... with object id '<guid>' does not have authorization ...
var armObjectIDRe = regexp.MustCompile(`(?i)with object id '([0-9a-f-]{36})'`)

// armACRScopeRe extracts the ACR resource scope from an ARM AuthorizationFailed
// error message of the form: ... over scope '/subscriptions/.../Microsoft.ContainerRegistry/registries/<name>' ...
// Anchored to Microsoft.ContainerRegistry so we don't match unrelated scopes.
var armACRScopeRe = regexp.MustCompile(
	`(?i)over scope '(/subscriptions/[^']+/providers/Microsoft\.ContainerRegistry/registries/[^']+)'`,
)

func containsAny(s string, values ...string) bool {
	for _, value := range values {
		if strings.Contains(s, value) {
			return true
		}
	}
	return false
}

func preBuiltImageArtifact(imageURL string) *azdext.Artifact {
	return &azdext.Artifact{
		Kind:         azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER,
		Location:     imageURL,
		LocationKind: azdext.LocationKind_LOCATION_KIND_REMOTE,
		Metadata: map[string]string{
			preBuiltImageArtifactSourceKey: preBuiltImageArtifactSource,
		},
	}
}

func findPreBuiltImageArtifact(artifacts []*azdext.Artifact) *azdext.Artifact {
	for _, artifact := range artifacts {
		if artifact.Kind == azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER &&
			artifact.LocationKind == azdext.LocationKind_LOCATION_KIND_REMOTE &&
			artifact.Location != "" &&
			artifact.Metadata[preBuiltImageArtifactSourceKey] == preBuiltImageArtifactSource {
			return artifact
		}
	}

	return nil
}

func findImagePassthroughArtifact(artifacts []*azdext.Artifact) *azdext.Artifact {
	for _, artifact := range artifacts {
		if artifact.Kind == azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER &&
			artifact.LocationKind == azdext.LocationKind_LOCATION_KIND_REMOTE &&
			artifact.Location != "" &&
			artifact.Metadata["imagePassthrough"] == "true" {
			return artifact
		}
	}

	return nil
}

func findPreBuiltImageArtifactInContext(serviceContext *azdext.ServiceContext) *azdext.Artifact {
	if serviceContext == nil {
		return nil
	}

	if artifact := findPreBuiltImageArtifact(serviceContext.Publish); artifact != nil {
		return artifact
	}

	return findPreBuiltImageArtifact(serviceContext.Package)
}

func hasContainerArtifact(artifacts []*azdext.Artifact) bool {
	for _, artifact := range artifacts {
		if artifact.Kind == azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER {
			return true
		}
	}

	return false
}

func (p *AgentServiceTargetProvider) loadContainerAgentDefinition() (agent_yaml.ContainerAgent, bool, error) {
	// Load the direct or explicit root-$ref definition carried by the service.
	if ca, isHosted, found, _, err :=
		AgentDefinitionFromResolvedService(
			p.serviceConfig,
			p.projectPath,
		); found || err != nil {
		return ca, isHosted, err
	}

	return agent_yaml.ContainerAgent{}, false, exterrors.Dependency(
		exterrors.CodeAgentDefinitionNotFound,
		fmt.Sprintf("agent definition not found for service %q", p.serviceConfig.GetName()),
		"re-run `azd ai agent init` to write the agent definition into azure.yaml",
	)
}

func (p *AgentServiceTargetProvider) resolveActivityBotName(
	ctx context.Context,
	botFinder interface {
		FindByMsaAppID(context.Context, string) (*botservice.BotReference, error)
	},
	serviceName string,
	agentName string,
	agentIdentityClientID string,
	defaultResourceGroup string,
	azdEnv map[string]string,
) (string, string, error) {
	if botFinder != nil && strings.TrimSpace(agentIdentityClientID) != "" {
		boundBot, err := botFinder.FindByMsaAppID(ctx, agentIdentityClientID)
		if err != nil {
			if _, ok := errors.AsType[*botservice.MultipleBotsForMsaAppIDError](err); ok {
				return "", "", classifyActivityBotLookupError(err)
			}
			_, _ = fmt.Fprintf(
				os.Stderr,
				"Unable to search for an Azure Bot already bound to the deployed agent identity: %v\n",
				err,
			)
		}
		if boundBot != nil && strings.TrimSpace(boundBot.Name) != "" {
			_, _ = fmt.Fprintf(
				os.Stderr,
				"Using Azure Bot already bound to the deployed agent identity: %q (resource group: %q)\n",
				boundBot.Name,
				boundBot.ResourceGroup,
			)
			return boundBot.Name, strings.TrimSpace(boundBot.ResourceGroup), nil
		}
	}

	key := envkey.AgentBotName(serviceName)
	name := strings.TrimSpace(azdEnv[key])
	if name == "" {
		resourceGroup := strings.TrimSpace(azdEnv["AZURE_RESOURCE_GROUP"])
		if resourceGroup == "" {
			resourceGroup = strings.TrimSpace(defaultResourceGroup)
		}
		name = botservice.BotName(agentName, botservice.BotScopeSalt(azdEnv["AZURE_SUBSCRIPTION_ID"], resourceGroup))
		_, _ = fmt.Fprintf(
			os.Stderr,
			"Azure Bot name was not set in %s; using scope-qualified default %q. Set %s explicitly to use a custom bot name.\n",
			key,
			name,
			key,
		)
	} else {
		_, _ = fmt.Fprintf(
			os.Stderr,
			"Using Azure Bot name from environment key %s: %q\n",
			key,
			name,
		)
	}

	if name == "" {
		return "", "", exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"Azure Bot name is required for Activity agents",
			"provide a Bot name and retry the deployment",
		)
	}

	return name, "", nil
}

// cSpell:ignore msaappid msaapp
func isMsaAppIDAlreadyInUseError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "msaappid is already in use") ||
		strings.Contains(msg, "msaapp id is already in use")
}

func classifyActivityBotError(err error, msaAppID string) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*botservice.TeamsChannelError](err); ok {
		return exterrors.ServiceFromAzure(err, exterrors.OpEnsureTeamsChannel)
	}
	if isMsaAppIDAlreadyInUseError(err) {
		return exterrors.Service(
			exterrors.OpEnsureActivityBot,
			exterrors.CodeMsaAppIDAlreadyInUse,
			fmt.Sprintf("Azure Bot MsaAppID %q is already in use", msaAppID),
			"botservice",
			"configure the Activity Bot name to use the existing Azure Bot bound to this MsaAppID, "+
				"or remove that Bot, then retry",
		)
	}
	return exterrors.ServiceFromAzure(err, exterrors.OpEnsureActivityBot)
}

func classifyActivityBotLookupError(err error) error {
	if _, ok := errors.AsType[*botservice.MultipleBotsForMsaAppIDError](err); ok {
		return exterrors.Service(
			exterrors.OpGetActivityBot,
			exterrors.CodeMultipleBotsForMsaAppID,
			err.Error(),
			"",
			"keep only one Azure Bot bound to this MsaAppID, then retry",
		)
	}
	return exterrors.ServiceFromAzure(err, exterrors.OpGetActivityBot)
}

// Deploy performs the deployment operation for the agent service
func (p *AgentServiceTargetProvider) Deploy(
	ctx context.Context,
	serviceConfig *azdext.ServiceConfig,
	serviceContext *azdext.ServiceContext,
	targetResource *azdext.TargetResource,
	progress azdext.ProgressReporter,
) (phaseResult0 *azdext.ServiceDeployResult, phaseErr error) {
	ctx, timing := phasetelemetry.Begin(ctx, phasetelemetry.Deploy, phasetelemetry.Provider, phasetelemetry.Reporter(p.azdClient))
	defer func() {
		if r := recover(); r != nil {
			timing.End(ctx, errors.New("operation panicked"))
			panic(r)
		}
		timing.End(ctx, phaseErr)
	}()

	if err := p.prepareGatedOperation(ctx, serviceConfig); err != nil {
		return nil, err
	}
	// Prompt agents are created on the managed harness, not the Foundry
	// service. Dispatch to the dedicated harness deploy path before any
	// ARM/Foundry resolution the hosted path requires. The deploy context still
	// has to be resolved first: deployPromptAgent loads the direct/root-$ref definition through
	// p.agentDefinitionPath, which is empty until ensureDeployContext runs.
	if p.isPromptAgentService() {
		if err := p.ensureDeployContext(ctx); err != nil {
			return nil, err
		}
		return p.deployPromptAgent(ctx, p.serviceConfig, progress)
	}

	if err := p.ensureDeployContext(ctx); err != nil {
		return nil, err
	}
	serviceConfig = p.serviceConfig

	voiceAgent, isVoice, err := resolveVoiceAgentForDeploy(
		serviceConfig, p.projectPath,
	)
	if err != nil {
		return nil, err
	}
	var agentDef agent_yaml.ContainerAgent
	if !isVoice {
		var isContainerAgent bool
		agentDef, isContainerAgent, err = p.loadContainerAgentDefinition()
		if err != nil {
			return nil, err
		}
		if !isContainerAgent {
			return nil, exterrors.Validation(
				exterrors.CodeUnsupportedAgentKind,
				"unsupported agent kind in the agent service definition",
				"use a supported kind: 'hosted'",
			)
		}
		timing.MemorySnapshot(agentDef.EnableMemorySnapshot)
		if err := validateEnvironmentVariableNames(
			serviceConfig.GetEnvironment(),
			agentDef.EnvironmentVariables,
		); err != nil {
			return nil, err
		}
		if err := validateRegistryConnectionDefinition(agentDef); err != nil {
			return nil, err
		}
	}

	// Ensure Foundry project is loaded
	progress("Loading Foundry project")
	if err := p.ensureFoundryProject(ctx); err != nil {
		return nil, err
	}

	// Get environment variables from azd
	progress("Loading deployment environment")
	endConfiguration := phasetelemetry.Start(ctx, phasetelemetry.ConfigurationLoading)
	defer endConfiguration()
	resp, err := p.azdClient.Environment().GetValues(ctx, &azdext.GetEnvironmentRequest{
		Name: p.env.Name,
	})
	if err != nil {
		return nil, exterrors.Dependency(
			exterrors.CodeEnvironmentValuesFailed,
			fmt.Sprintf("failed to get environment values: %s", err),
			"run 'azd env get-values' to verify environment state",
		)
	}

	azdEnv := make(map[string]string, len(resp.KeyValues))
	for _, kval := range resp.KeyValues {
		azdEnv[kval.Key] = kval.Value
	}
	if rawEndpoint, ok := azdEnv["FOUNDRY_PROJECT_ENDPOINT"]; ok {
		trimmed := strings.TrimSpace(rawEndpoint)
		if normalized, err := validateDeployProjectEndpoint(trimmed); err == nil {
			azdEnv["FOUNDRY_PROJECT_ENDPOINT"] = normalized
		} else {
			azdEnv["FOUNDRY_PROJECT_ENDPOINT"] = trimmed
		}
	}
	p.dependencyEnv = azdEnv
	endConfiguration()

	activityBotName := ""
	activityBotResourceGroup := ""
	activityBotOwned := false

	serviceTargetConfig, err := LoadServiceTargetAgentConfig(serviceConfig)
	if err != nil {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("failed to parse service target config: %s", err),
			"check the service configuration in azure.yaml",
		)
	}

	if serviceTargetConfig != nil {
		fmt.Println("Loaded custom service target configuration")
	}
	activityProfile, err := ResolveActivityProfileForDeploy(agentDef, serviceTargetConfig.Activity)
	if err != nil {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			fmt.Sprintf("invalid Activity configuration: %s", err),
			"check the activity configuration in azure.yaml",
		)
	}

	if warning := digitalWorkerBotTransitionWarning(serviceConfig.Name, activityProfile, azdEnv); warning != "" {
		fmt.Fprintln(os.Stderr, warning)
	}
	progress("Validating service dependencies")
	endDependencies := phasetelemetry.Start(ctx, phasetelemetry.DependencyValidation)
	defer endDependencies()
	if err := validateRegistryConnectionDependency(
		ctx, serviceConfig, agentDef.RegistryConnectionID, p.projectServices, p.projectPath, p.dependencyEnabled,
	); err != nil {
		return nil, err
	}
	if err := validateFoundryDependencies(
		ctx, serviceConfig, serviceTargetConfig, p.projectServices, azdEnv, p.dependencyEnabled,
	); err != nil {
		return nil, err
	}
	endDependencies()

	warnDeprecatedScaleSettings(ServiceConfigProps(serviceConfig))

	// Provision any declared Foundry memory stores before deploying the agent, since
	// the agent's memory_search tool depends on the store existing at runtime.
	if err := p.provisionMemoryStores(
		ctx, serviceTargetConfig, azdEnv["FOUNDRY_PROJECT_ENDPOINT"], progress,
	); err != nil {
		return nil, err
	}

	// Voice agents (kind: prompt-voice) use a different data-plane contract than
	// hosted/workflow agents. Route voice to an isolated method so the container
	// deploy path below stays unchanged.
	if isVoice {
		return p.deployVoiceAgent(ctx, serviceConfig, voiceAgent, azdEnv, progress)
	}

	// Branch: code deploy vs container deploy
	var result *deployResult
	if agentDef.CodeConfiguration != nil {
		result, err = p.deployHostedCodeAgent(ctx, serviceConfig, serviceContext, progress, agentDef, azdEnv)
	} else {
		result, err = p.deployHostedAgent(ctx, serviceConfig, serviceContext, progress, agentDef, azdEnv)
	}
	if err != nil {
		return nil, err
	}

	projectEndpoint := azdEnv["FOUNDRY_PROJECT_ENDPOINT"]
	agentClient := agent_api.NewAgentClient(
		projectEndpoint,
		p.credential,
	)

	// Poll until agent version is active
	if result.agentVersion.Status != "active" {
		progress("Agent version created; waiting for activation")
		polledVersion, pollErr := p.waitForAgentActive(
			ctx,
			agentClient,
			endpointHost(projectEndpoint),
			result.agentName,
			result.agentVersion.Version,
			10*time.Second,
			agentDeploymentPollTimeout,
			agentDef.EnableMemorySnapshot,
			progress,
		)
		if pollErr != nil {
			return nil, agentDeploymentErrorWithVersion(
				pollErr, azdEnv["AZURE_AI_PROJECT_ID"], result.agentName, result.agentVersion.Version,
			)
		}
		result.agentVersion = polledVersion
	} else {
		_, _ = fmt.Fprintf(os.Stderr, "Agent version %s is already active.\n", result.agentVersion.Version)
	}

	// Read the deployed version so post-deploy behavior uses the service-side
	// Digital Worker classification rather than only the local authoring intent.
	deployedVersion, err := agentClient.GetAgentVersion(
		ctx,
		result.agentName,
		result.agentVersion.Version,
		agent_api.AgentEndpointAPIVersion,
		true,
	)
	if err != nil {
		return nil, exterrors.ServiceFromAzure(err, exterrors.OpGetAgent)
	}
	result.agentVersion = deployedVersion
	activityProfile, err = ResolveDeployedActivityProfile(activityProfile, deployedVersion.DigitalWorkerType)
	if err != nil {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			err.Error(),
			digitalWorkerTypeMismatchSuggestion(),
		)
	}
	ensureActivityEndpointAuthSchemeForProfile(result.request, activityProfile)

	// Patch agent-level endpoint/card fields
	if result.request.AgentEndpoint != nil || result.request.AgentCard != nil {
		progress("Updating agent endpoint settings")
	}
	if err := p.patchAgentEndpointFields(
		ctx, result.agentName, result.request.AgentEndpoint, result.request.AgentCard, azdEnv,
	); err != nil {
		return nil, err
	}

	if activityProfile.IsActivity && activityProfile.UseCase == ActivityUseCaseSimple {
		identity := result.agentVersion.InstanceIdentity
		if identity == nil || identity.ClientID == "" {
			return nil, exterrors.Dependency(
				exterrors.CodeAgentCreateFailed,
				"Activity agent deployment did not return an instance identity",
				"wait for the agent version to become active and retry",
			)
		}
		client, err := botservice.NewClient(azdEnv["AZURE_SUBSCRIPTION_ID"], p.credential, nil)
		if err != nil {
			return nil, err
		}
		progress("Resolving Activity bot configuration")
		activityBotName, activityBotResourceGroup, err = p.resolveActivityBotName(
			ctx,
			client,
			serviceConfig.Name,
			agentDef.Name,
			identity.ClientID,
			p.foundryProject.ResourceGroupName,
			azdEnv,
		)
		if err != nil {
			return nil, err
		}
		botResourceGroup := activityBotResourceGroup
		if strings.TrimSpace(botResourceGroup) == "" {
			botResourceGroup = p.foundryProject.ResourceGroupName
		}
		activityBotResourceGroup = botResourceGroup
		existingBot, err := client.GetBot(ctx, botResourceGroup, activityBotName)
		if err != nil {
			return nil, exterrors.ServiceFromAzure(err, exterrors.OpGetActivityBot)
		}
		var existingTags map[string]*string
		if existingBot != nil {
			existingTags = existingBot.Tags
		}
		var botTags map[string]*string
		activityBotOwned, botTags = activityBotOwnership(
			existingBot != nil,
			existingTags,
		)
		progress("Ensuring Azure Bot resource")
		ensureCfg := botservice.BotConfig{
			ResourceGroup:     botResourceGroup,
			BotName:           activityBotName,
			MsaAppID:          identity.ClientID,
			TenantID:          p.tenantId,
			MessagingEndpoint: botservice.MessagingEndpoint(azdEnv["FOUNDRY_PROJECT_ENDPOINT"], result.agentName),
			DisplayName:       result.agentName,
			Tags:              botTags,
		}
		if err := client.EnsureBot(ctx, ensureCfg); err != nil {
			// Recovery path: BotService enforces MsaAppID uniqueness. If a different
			// bot name is already bound to this identity, switch to that bot and retry.
			if isMsaAppIDAlreadyInUseError(err) {
				boundBot, findErr := client.FindByMsaAppID(ctx, identity.ClientID)
				if findErr != nil {
					return nil, classifyActivityBotLookupError(findErr)
				}
				if boundBot != nil && strings.TrimSpace(boundBot.Name) != "" {
					activityBotName = strings.TrimSpace(boundBot.Name)
					if strings.TrimSpace(boundBot.ResourceGroup) != "" {
						botResourceGroup = strings.TrimSpace(boundBot.ResourceGroup)
						activityBotResourceGroup = botResourceGroup
					}
					_, _ = fmt.Fprintf(
						os.Stderr,
						"Azure Bot name %q conflicts for MsaAppID; reusing already-bound bot %q (resource group: %q).\n",
						ensureCfg.BotName,
						activityBotName,
						botResourceGroup,
					)
					ensureCfg.BotName = activityBotName
					ensureCfg.ResourceGroup = botResourceGroup
					existingBot, getErr := client.GetBot(ctx, botResourceGroup, activityBotName)
					if getErr != nil {
						return nil, exterrors.ServiceFromAzure(getErr, exterrors.OpGetActivityBot)
					}
					var existingTags map[string]*string
					if existingBot != nil {
						existingTags = existingBot.Tags
					}
					activityBotOwned, ensureCfg.Tags = activityBotOwnership(
						existingBot != nil,
						existingTags,
					)
					if retryErr := client.EnsureBot(ctx, ensureCfg); retryErr == nil {
						err = nil
					} else {
						return nil, classifyActivityBotError(retryErr, identity.ClientID)
					}
				}
			}
			if err != nil {
				return nil, classifyActivityBotError(err, identity.ClientID)
			}
		}
	}

	monitoringWarning := ""
	if identity := result.agentVersion.InstanceIdentity; identity != nil && privateMonitoringComponentID(azdEnv) != "" {
		progress("Granting agent identity access to Application Insights")
		monitoringWarning = p.ensureHostedAgentMonitoringPublisher(ctx, azdEnv, identity.PrincipalID)
	}

	deployResult, err := p.finalizeDeploy(
		ctx,
		progress,
		serviceConfig,
		azdEnv,
		result.agentVersion,
		result.protocols,
		activityBotName,
		activityBotResourceGroup,
		activityBotOwned,
		activityProfile,
		serviceTargetConfig.Activity,
	)
	if err != nil {
		return nil, err
	}
	appendDeployWarning(deployResult, privateMonitoringComponentID(azdEnv), monitoringWarning)
	return deployResult, nil
}

func activityBotOwnership(
	botExists bool,
	existingTags map[string]*string,
) (bool, map[string]*string) {
	tags := maps.Clone(existingTags)
	if !botExists {
		if tags == nil {
			tags = make(map[string]*string)
		}
		tags[botservice.OwnershipTag] = new(botservice.OwnershipTagValue)
		return true, tags
	}
	value := tags[botservice.OwnershipTag]
	return value != nil && strings.EqualFold(*value, botservice.OwnershipTagValue), tags
}

func digitalWorkerBotTransitionWarning(
	serviceName string,
	activityProfile ActivityProfile,
	azdEnv map[string]string,
) string {
	if activityProfile.UseCase != ActivityUseCaseDigitalWorker {
		return ""
	}
	botName := strings.TrimSpace(azdEnv[envkey.AgentBotName(serviceName)])
	resourceGroup := strings.TrimSpace(azdEnv[envkey.AgentBotResourceGroup(serviceName)])
	owned := strings.EqualFold(strings.TrimSpace(azdEnv[envkey.AgentBotOwned(serviceName)]), "true")
	if botName == "" || resourceGroup == "" || !owned {
		return ""
	}
	return fmt.Sprintf(
		"Warning: service %q changed to digital_worker and still has the azd-managed Azure Bot %q "+
			"in resource group %q. Digital Worker deployment does not use this Bot; review it and "+
			"delete the legacy Bot manually if it is no longer needed.",
		serviceName,
		botName,
		resourceGroup,
	)
}

// provisionMemoryStores creates any Foundry memory stores declared in the service target
// configuration. Provisioning is idempotent: a store that already exists is left unchanged,
// so deployments are safe to re-run. Because azd never updates an existing store, a warning
// is emitted when a declared definition diverges from the live store so a changed azure.yaml
// value is not silently ignored. ChatModel and EmbeddingModel reference model deployment names
// that must already exist in the Foundry project.
func (p *AgentServiceTargetProvider) provisionMemoryStores(
	ctx context.Context,
	config *ServiceTargetAgentConfig,
	projectEndpoint string,
	progress azdext.ProgressReporter,
) error {
	if config == nil || len(config.MemoryStores) == 0 {
		return nil
	}

	// Validate every declared store up front, before talking to the service, so a bad
	// entry fails fast without half-provisioning the stores that precede it.
	if err := validateMemoryStores(config.MemoryStores); err != nil {
		return err
	}

	if strings.TrimSpace(projectEndpoint) == "" {
		return exterrors.Dependency(
			exterrors.CodeMissingAiProjectEndpoint,
			"cannot provision memory stores: the Foundry project endpoint is not set",
			"run 'azd provision' or connect to an existing project via "+
				"'azd ai agent init --project-id <resource-id>'",
		)
	}
	projectEndpoint, err := validateDeployProjectEndpoint(projectEndpoint)
	if err != nil {
		return err
	}

	client := azure.NewFoundryMemoryStoreClient(projectEndpoint, p.credential)

	for _, store := range config.MemoryStores {
		if progress != nil {
			progress(fmt.Sprintf("Provisioning memory store %q", store.Name))
		}

		request := &azure.CreateMemoryStoreRequest{
			Name:        store.Name,
			Description: store.Description,
			Definition: azure.MemoryStoreDefinition{
				Kind:           azure.MemoryStoreKindDefault,
				ChatModel:      store.ChatModel,
				EmbeddingModel: store.EmbeddingModel,
				Options:        mapMemoryStoreOptions(store.Options),
			},
		}

		existing, created, err := client.EnsureMemoryStore(ctx, request)
		if err != nil {
			return exterrors.ServiceFromAzure(err, exterrors.OpProvisionMemoryStore)
		}

		if created {
			if progress != nil {
				progress(fmt.Sprintf("Created memory store %q", store.Name))
			}
			continue
		}

		// The store already exists. azd does not update existing stores, so surface any
		// azure.yaml changes that were not applied instead of silently ignoring them.
		if drift := memoryStoreDefinitionDrift(request.Definition, existing.Definition); len(drift) > 0 {
			writeMemoryStoreDriftWarning(store.Name, drift)
		} else if progress != nil {
			progress(fmt.Sprintf("Memory store %q already exists; leaving as-is", store.Name))
		}
	}

	return nil
}

// validateMemoryStores checks that every declared memory store has the required fields.
func validateMemoryStores(stores []MemoryStore) error {
	for _, store := range stores {
		if store.Name == "" {
			return exterrors.Validation(
				exterrors.CodeInvalidMemoryStore,
				"a memory store in azure.yaml is missing the required 'name' field",
				"add a 'name' to each entry under the agent service 'memoryStores' list",
			)
		}
		if store.ChatModel == "" || store.EmbeddingModel == "" {
			return exterrors.Validation(
				exterrors.CodeInvalidMemoryStore,
				fmt.Sprintf(
					"memory store '%s' must specify both 'chatModel' and 'embeddingModel'",
					store.Name,
				),
				"set 'chatModel' and 'embeddingModel' to model deployment names "+
					"available in your Foundry project",
			)
		}
	}

	return nil
}

// azureYamlMemoryStoreLabels maps the wire field paths reported by
// diffMemoryStoreDefinition to the camelCase keys used under an agent service's
// memoryStores: list, so a drift warning names the key as authored.
var azureYamlMemoryStoreLabels = map[string]string{
	"chat_model":                        "chatModel",
	"embedding_model":                   "embeddingModel",
	"options.chat_summary_enabled":      "options.chatSummaryEnabled",
	"options.user_profile_enabled":      "options.userProfileEnabled",
	"options.procedural_memory_enabled": "options.proceduralMemoryEnabled",
	"options.default_ttl_seconds":       "options.defaultTtlSeconds",
	"options.user_profile_details":      "options.userProfileDetails",
}

// memoryStoreDefinitionDrift returns a human-readable list of the fields where the declared
// definition diverges from the live store, named with the azure.yaml keys.
func memoryStoreDefinitionDrift(declared, live azure.MemoryStoreDefinition) []string {
	return describeMemoryStoreDrift(
		diffMemoryStoreDefinition(declared, live),
		azureYamlMemoryStoreLabels,
	)
}

// writeMemoryStoreDriftWarning warns that azure.yaml changes were not applied to an existing store.
func writeMemoryStoreDriftWarning(name string, drift []string) {
	_, _ = fmt.Fprintf(os.Stderr, "%s", output.WithWarningFormat(
		"Memory store %q already exists; azd does not update existing memory stores, so the "+
			"following azure.yaml change(s) were NOT applied: %s. To apply them, delete the store "+
			"in the Foundry portal (or give it a new name) and redeploy.\n",
		name, strings.Join(drift, ", "),
	))
}

// mapMemoryStoreOptions converts the azure.yaml memory store options into the API request shape.
// It returns nil when no options are configured (or all fields are unset) so the service applies
// its own defaults.
func mapMemoryStoreOptions(options *MemoryStoreOptions) *azure.MemoryStoreOptions {
	if options == nil {
		return nil
	}

	return memoryStoreOptionsOrNil(&azure.MemoryStoreOptions{
		ChatSummaryEnabled:      options.ChatSummaryEnabled,
		UserProfileEnabled:      options.UserProfileEnabled,
		ProceduralMemoryEnabled: options.ProceduralMemoryEnabled,
		DefaultTTLSeconds:       options.DefaultTtlSeconds,
		UserProfileDetails:      options.UserProfileDetails,
	})
}

func validateRegistryConnectionDefinition(agentDef agent_yaml.ContainerAgent) error {
	rawConnectionRef := agentDef.RegistryConnectionID
	connectionRef := strings.TrimSpace(rawConnectionRef)
	if rawConnectionRef == "" {
		return nil
	}
	if connectionRef == "" {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"registryConnectionId cannot be empty or whitespace",
			"set registryConnectionId to a Foundry project connection name or ID, or remove it",
		)
	}
	if agentDef.CodeConfiguration != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"registryConnectionId cannot be used with codeConfiguration",
			"use registryConnectionId with a pre-built image or remove it for code deploy",
		)
	}
	image := strings.TrimSpace(agentDef.Image)
	if image == "" {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"registryConnectionId requires a pre-built container image",
			"set image on the azure.ai.agent service or remove registryConnectionId",
		)
	}
	if !containerref.IsFullyQualified(image) {
		return exterrors.Validation(
			exterrors.CodeInvalidServiceConfig,
			"registryConnectionId requires an image with an explicit registry host and repository",
			"set image to a fully qualified reference such as registry.example.com/team/agent:v1",
		)
	}
	return nil
}

// shouldUsePreBuiltImage determines whether to use a pre-built image.
//
// Behavior:
//   - A registry connection requires an image and always selects that pre-built image.
//   - If no image is configured in the loaded agent definition, always build from Dockerfile.
//     The image comes from the direct/root-$ref service definition.
//   - In non-interactive mode (--no-prompt), the prompt returns the default
//     selection (index 0 = build from Dockerfile) automatically.
//   - In interactive mode, prompt the user. The default is to build, so users
//     who happen to have an image configured are not silently switched onto
//     the pre-built path.
func (p *AgentServiceTargetProvider) shouldUsePreBuiltImage(
	ctx context.Context,
	agentDef agent_yaml.ContainerAgent,
) (bool, error) {
	imageURL := strings.TrimSpace(agentDef.Image)
	if agentDef.RegistryConnectionID != "" {
		if err := validateRegistryConnectionDefinition(agentDef); err != nil {
			return false, err
		}
		log.Printf("registryConnectionId is configured: using pre-built image from agent definition")
		return true, nil
	}
	if imageURL == "" {
		return false, nil
	}

	// Releases before docker.imagePassthrough represented init --image with a
	// top-level image plus AZD_AGENT_SKIP_ACR=true. The docker property may be
	// absent, so preserve that environment marker as the legacy compatibility
	// contract. New projects use docker.imagePassthrough and do not enter this fallback.
	if !p.serviceConfig.GetDocker().GetImagePassthrough() &&
		p.shouldSkipACRForEnvironment(ctx) {
		log.Printf("legacy pre-built image configuration detected: using configured image")
		return true, nil
	}

	// Default to build so the legacy pre-built path requires an explicit choice.
	// New projects use docker.imagePassthrough and do not enter this fallback.
	choices := []*azdext.SelectChoice{
		{Value: "build", Label: "Build a new image for me"},
		{Value: "prebuilt", Label: fmt.Sprintf("Create hosted agent from %s", imageURL)},
	}
	defaultIndex := int32(0)
	resp, err := p.azdClient.Prompt().Select(ctx, &azdext.SelectRequest{
		Options: &azdext.SelectOptions{
			Message:       "A container image is configured. How would you like to deploy?",
			Choices:       choices,
			SelectedIndex: &defaultIndex,
		},
	})
	if err != nil {
		return false, exterrors.FromPrompt(err, "failed to select hosted agent container image source")
	}

	return resp.Value != nil && choices[*resp.Value].Value == "prebuilt", nil
}

func (p *AgentServiceTargetProvider) shouldSkipACRForEnvironment(ctx context.Context) bool {
	if p.env == nil || p.env.Name == "" {
		return false
	}

	resp, err := p.azdClient.Environment().GetValue(ctx, &azdext.GetEnvRequest{
		EnvName: p.env.Name,
		Key:     "AZD_AGENT_SKIP_ACR",
	})
	if err != nil || resp == nil {
		return false
	}

	return strings.EqualFold(strings.TrimSpace(resp.Value), "true")
}

// deployPrepResult holds the common outputs from prepareDeploy, used by both
// container and code deploy paths.
type deployPrepResult struct {
	projectEndpoint string
	resolvedEnvVars map[string]string
	request         *agent_api.CreateAgentRequest
	protocols       []agent_yaml.ProtocolVersionRecord
}

func writeExistingAgentVersionWarning(agentName string) {
	_, _ = fmt.Fprintf(os.Stderr, "%s", agents.ExistingAgentWarning(agentName))
}

func writeExistingAgentVersionWarningIfPresent(
	ctx context.Context,
	agentChecker agents.AgentChecker,
	agentName string,
) bool {
	exists, err := agents.AgentExists(ctx, agentChecker, agentName, agent_api.AgentEndpointAPIVersion)
	if err != nil {
		log.Printf("existing agent name check skipped for %q: %v", agentName, err)
		return false
	}
	if exists {
		writeExistingAgentVersionWarning(agentName)
		return true
	}

	return false
}

// validateDeployProjectEndpoint checks FOUNDRY_PROJECT_ENDPOINT is
// https:// with a host and strips userinfo, query, fragment, and /.
func validateDeployProjectEndpoint(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Opaque != "" ||
		!strings.EqualFold(parsed.Scheme, "https") ||
		parsed.Hostname() == "" {
		return "", exterrors.Validation(
			exterrors.CodeInvalidParameter,
			"FOUNDRY_PROJECT_ENDPOINT must be a valid https:// URL",
			"check FOUNDRY_PROJECT_ENDPOINT and ensure it starts with https://",
		)
	}
	normalized := &url.URL{
		Scheme: strings.ToLower(parsed.Scheme),
		Host:   strings.ToLower(parsed.Host),
	}
	return normalized.String() + strings.TrimRight(parsed.EscapedPath(), "/"), nil
}

// expandHostedAgentPolicies resolves ${VAR} references in hosted-agent policies
// and validates the resulting policy names before a request is built.
func expandHostedAgentPolicies(agentDef *agent_yaml.ContainerAgent, env map[string]string) error {
	expanded, err := expandAgentPolicies(agentDef.Policies, env)
	if err != nil {
		return err
	}
	for i, policy := range expanded {
		if policy.Type != agent_yaml.PolicyTypeRai {
			continue
		}
		if err := agent_yaml.ValidateRaiPolicyName(policy.RaiPolicyName); err != nil {
			return exterrors.Validation(
				exterrors.CodeInvalidAgentManifest,
				fmt.Sprintf("invalid hosted policies[%d].raiPolicyName after expansion: %s", i, err),
				"set the referenced value to the policy's full ARM resource ID",
			)
		}
	}
	agentDef.Policies = expanded
	return nil
}

// prepareDeploy handles the common pre-deploy logic shared by container and code
// deploy: endpoint validation, environment variable resolution, service config
// parsing, and API request building. The caller provides extra build options
// (e.g. WithImageURL for container, WithCPU/WithMemory for code).
func (p *AgentServiceTargetProvider) prepareDeploy(
	serviceConfig *azdext.ServiceConfig,
	agentDef agent_yaml.ContainerAgent,
	azdEnv map[string]string,
	extraOptions []agent_yaml.AgentBuildOption,
) (*deployPrepResult, error) {
	projectEndpoint := azdEnv["FOUNDRY_PROJECT_ENDPOINT"]
	if strings.TrimSpace(projectEndpoint) == "" {
		return nil, exterrors.Dependency(
			exterrors.CodeMissingAiProjectEndpoint,
			"FOUNDRY_PROJECT_ENDPOINT is required: environment variable was not found in the current azd environment",
			"run 'azd provision' or connect to an existing project via 'azd ai agent init --project-id <resource-id>'",
		)
	}
	projectEndpoint, err := validateDeployProjectEndpoint(projectEndpoint)
	if err != nil {
		return nil, err
	}
	policyEnv := mergeAgentEnvironment(azdEnv, serviceConfig.GetEnvironment())
	if err := expandHostedAgentPolicies(&agentDef, policyEnv); err != nil {
		return nil, err
	}

	if p.agentDefinitionPath != "" {
		_, _ = fmt.Fprintf(os.Stderr, "Loaded configuration from: %s\n", p.agentDefinitionPath)
	}
	_, _ = fmt.Fprintf(os.Stderr, "Using endpoint: %s\n", exterrors.RedactURL(projectEndpoint))
	_, _ = fmt.Fprintf(os.Stderr, "Agent Name: %s\n", agentDef.Name)

	// Seed core-expanded values before resolving legacy variables.
	resolvedEnvVars := maps.Clone(serviceConfig.GetEnvironment())
	if resolvedEnvVars == nil {
		resolvedEnvVars = make(map[string]string)
	}
	if agentDef.EnvironmentVariables != nil {
		for _, envVar := range *agentDef.EnvironmentVariables {
			if _, found := resolvedEnvVars[envVar.Name]; found {
				continue
			}
			resolvedEnvVars[envVar.Name] = p.resolveEnvironmentVariables(
				envVar.Name,
				envVar.Value,
				serviceConfig.GetEnvironment(),
				azdEnv,
			)
		}
	}

	warnDeprecatedScaleSettings(ServiceConfigProps(serviceConfig))
	WarnOrphanedConfigEnv(serviceConfig)
	prep, err := prepareDeployRequest(serviceConfig, agentDef, resolvedEnvVars, extraOptions)
	if err != nil {
		return nil, err
	}
	prep.projectEndpoint = projectEndpoint
	return prep, nil
}

// prepareDeployRequest normalizes the request without output, I/O, or state changes.
func prepareDeployRequest(
	serviceConfig *azdext.ServiceConfig,
	agentDef agent_yaml.ContainerAgent,
	resolvedEnvVars map[string]string,
	extraOptions []agent_yaml.AgentBuildOption,
) (*deployPrepResult, error) {
	// Parse service config for container resource overrides
	foundryAgentConfig, err := LoadServiceTargetAgentConfig(serviceConfig)
	if err != nil {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("failed to parse foundry agent config: %s", err),
			"check the service configuration in azure.yaml",
		)
	}
	var cpu, memory string
	if foundryAgentConfig != nil && foundryAgentConfig.Container != nil && foundryAgentConfig.Container.Resources != nil {
		cpu = foundryAgentConfig.Container.Resources.Cpu
		memory = foundryAgentConfig.Container.Resources.Memory
	}
	// $ref services never persist resolved defaults to azure.yaml,
	// so deploy applies the extension defaults here to keep $ref
	// and inline services consistent.
	if cpu == "" {
		cpu = DefaultCpu
	}
	if memory == "" {
		memory = DefaultMemory
	}

	// Build options: env vars + cpu/memory (if set) + caller-provided extras
	options := []agent_yaml.AgentBuildOption{
		agent_yaml.WithEnvironmentVariables(resolvedEnvVars),
	}
	if cpu != "" {
		options = append(options, agent_yaml.WithCPU(cpu))
	}
	if memory != "" {
		options = append(options, agent_yaml.WithMemory(memory))
	}
	options = append(options, extraOptions...)

	request, err := agent_yaml.CreateAgentAPIRequestFromDefinition(agentDef, options...)
	if err != nil {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidAgentRequest,
			fmt.Sprintf("failed to create agent request from definition: %s", err),
			"verify the agent service definition in azure.yaml or its root $ref target",
		)
	}

	applyAgentMetadata(request)
	if foundryAgentConfig != nil &&
		foundryAgentConfig.Activity != nil &&
		foundryAgentConfig.Activity.DigitalWorkerType == agent_api.DigitalWorkerTypeM365 {
		request.DigitalWorkerType = agent_api.DigitalWorkerTypeM365
	}
	_, err = ResolveActivityProfileForDeploy(agentDef, foundryAgentConfig.Activity)
	if err != nil {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidAgentRequest,
			fmt.Sprintf("failed to resolve Activity configuration: %s", err),
			"check the activity configuration in azure.yaml",
		)
	}

	// Default to "responses" when the direct/root-$ref definition omits protocols.
	protocols := agentDef.Protocols
	if len(protocols) == 0 {
		protocols = []agent_yaml.ProtocolVersionRecord{
			{Protocol: string(agent_api.AgentProtocolResponses), Version: "2.0.0"},
		}
	}

	return &deployPrepResult{
		resolvedEnvVars: resolvedEnvVars,
		request:         request,
		protocols:       protocols,
	}, nil
}

func ensureActivityEndpointAuthSchemeForProfile(
	request *agent_api.CreateAgentRequest,
	profile ActivityProfile,
) {
	if !profile.IsActivity {
		return
	}
	if request.AgentEndpoint == nil {
		return
	}
	EnsureActivityEndpointAuthSchemeForProfile(request.AgentEndpoint, profile)
}

// deployResult holds the intermediate results from a deploy method (code or container)
// before the common post-deploy steps (polling, patching, finalization) are applied.
type deployResult struct {
	agentVersion *agent_api.AgentVersionObject
	agentName    string
	protocols    []agent_yaml.ProtocolVersionRecord
	request      *agent_api.CreateAgentRequest
}

// patchAgentEndpointFields patches agent-level fields (agent_endpoint, agent_card).
// These are agent-level properties, not version-level, so they require a separate PatchAgent call.
func (p *AgentServiceTargetProvider) patchAgentEndpointFields(
	ctx context.Context,
	agentName string,
	agentEndpoint *agent_api.AgentEndpoint,
	agentCard *agent_api.AgentCard,
	azdEnv map[string]string,
) error {
	if agentEndpoint == nil && agentCard == nil {
		return nil
	}

	projectEndpoint, err := validateDeployProjectEndpoint(azdEnv["FOUNDRY_PROJECT_ENDPOINT"])
	if err != nil {
		return err
	}
	agentClient := agent_api.NewAgentClient(
		projectEndpoint,
		p.credential,
	)

	patchRequest := &agent_api.PatchAgentRequest{
		AgentEndpoint: agentEndpoint,
		AgentCard:     agentCard,
	}

	_, err = agentClient.PatchAgent(ctx, agentName, patchRequest, agent_api.AgentEndpointAPIVersion)
	if err != nil {
		return exterrors.ServiceFromAzure(err, exterrors.OpUpdateAgent)
	}

	_, _ = fmt.Fprintf(os.Stderr, "Agent endpoint/card updated.\n")
	return nil
}

// finalizeDeploy handles the common post-deploy logic: registering environment
// variables and building the deploy result artifacts.
func (p *AgentServiceTargetProvider) finalizeDeploy(
	ctx context.Context,
	progress azdext.ProgressReporter,
	serviceConfig *azdext.ServiceConfig,
	azdEnv map[string]string,
	agentVersion *agent_api.AgentVersionObject,
	protocols []agent_yaml.ProtocolVersionRecord,
	activityBotName string,
	activityBotResourceGroup string,
	activityBotOwned bool,
	activityProfile ActivityProfile,
	activitySettings *ActivitySettings,
) (*azdext.ServiceDeployResult, error) {
	progress("Registering agent environment variables")

	err := p.registerAgentEnvironmentVariables(
		ctx,
		azdEnv,
		serviceConfig,
		agentVersion,
		protocols,
		activityBotName,
		activityBotResourceGroup,
		activityBotOwned,
		activityProfile,
		activitySettings,
	)
	if err != nil {
		return nil, err
	}

	artifacts := p.deployArtifacts(
		agentVersion.Name,
		agentVersion.Version,
		azdEnv["AZURE_AI_PROJECT_ID"],
		azdEnv["FOUNDRY_PROJECT_ENDPOINT"],
		activityProfile,
		protocols,
	)

	// Best-effort: enrich the last endpoint artifact's note with a
	// context-aware "Next:" block. Failures are non-fatal — the static
	// aka.ms link emitted by deployArtifacts is preserved when the
	// enrichment is skipped or short-circuits.
	if state, _ := nextstep.AssembleState(ctx, p.azdClient); state != nil {
		// Scope to the service just deployed. ResolveAfterDeploy renders a
		// show/invoke pair per state.Services entry; without this filter a
		// multi-agent project would attach guidance for other services to
		// this artifact's note.
		state.Services = filterServicesByName(state.Services, serviceConfig.Name)

		projectRoot := ""
		if proj, err := p.azdClient.Project().Get(ctx, nil); err == nil && proj.Project != nil {
			projectRoot = proj.Project.Path
		}
		configDir := ""
		if projectRoot != "" && p.env != nil && p.env.Name != "" {
			configDir = filepath.Join(projectRoot, ".azure", p.env.Name)
		}
		augmentDeployNote(state, artifacts, projectRoot, configDir)
	}

	return &azdext.ServiceDeployResult{
		Artifacts: artifacts,
	}, nil
}

// deployHostedAgent deploys a container-based hosted agent to the Foundry service.
func (p *AgentServiceTargetProvider) deployHostedAgent(
	ctx context.Context,
	serviceConfig *azdext.ServiceConfig,
	serviceContext *azdext.ServiceContext,
	progress azdext.ProgressReporter,
	agentDef agent_yaml.ContainerAgent,
	azdEnv map[string]string,
) (*deployResult, error) {
	progress("Deploying hosted agent")

	fullImageURL := ""
	if preBuiltArtifact := findPreBuiltImageArtifactInContext(serviceContext); preBuiltArtifact != nil {
		fullImageURL = preBuiltArtifact.Location
	} else if !hasContainerArtifact(serviceContext.Publish) {
		usePreBuiltImage, err := p.shouldUsePreBuiltImage(ctx, agentDef)
		if err != nil {
			return nil, err
		}
		if usePreBuiltImage {
			fullImageURL = agentDef.Image
		}
	}

	if fullImageURL != "" {
		progress(fmt.Sprintf("Using pre-built container image: %s", fullImageURL))
	} else {
		for _, artifact := range serviceContext.Publish {
			if artifact.Kind == azdext.ArtifactKind_ARTIFACT_KIND_CONTAINER &&
				artifact.LocationKind == azdext.LocationKind_LOCATION_KIND_REMOTE {
				fullImageURL = artifact.Location
				break
			}
		}
		if fullImageURL == "" {
			return nil, exterrors.Dependency(
				exterrors.CodeMissingPublishedContainer,
				"published container artifact not found: no remote container artifact was found in service "+
					"publish artifacts and no pre-built image was specified",
				"either set 'image' on the azure.yaml agent service, "+
					"or run 'azd package' and 'azd publish' to build from a Dockerfile",
			)
		}
	}

	if err := CheckHostedContainerImagePolicy(
		ctx,
		azdEnv["AZURE_AI_PROJECT_ID"],
		p.credential,
		serviceConfig.GetName(),
		fullImageURL,
		azdEnv,
	); err != nil {
		return nil, err
	}

	progress("Preparing hosted agent configuration")
	prep, err := p.prepareDeploy(serviceConfig, agentDef, azdEnv, []agent_yaml.AgentBuildOption{
		agent_yaml.WithImageURL(fullImageURL),
	})
	if err != nil {
		return nil, err
	}

	// Display agent information
	p.displayAgentInfo(prep.request)

	// Create agent
	progress("Submitting agent version creation request")
	agentVersionResponse, err := p.createAgent(ctx, serviceConfig.Name, prep.request, azdEnv)
	if err != nil {
		return nil, err
	}

	return &deployResult{
		agentVersion: agentVersionResponse,
		agentName:    prep.request.Name,
		protocols:    prep.protocols,
		request:      prep.request,
	}, nil
}

// voiceOverriddenHostEnvKey optionally routes prompt voice agent calls directly
// to a regional data-plane host (bypassing the public Foundry APIM when needed).
// When unset, default endpoint routing is used.
//
//nolint:gosec // env var key name, not a credential
const voiceOverriddenHostEnvKey = "AZURE_VOICE_OVERRIDDEN_HOST"

// deployVoiceAgent deploys a declarative (managed) voice agent (kind:
// prompt-voice) to the Foundry service through the unified /agents API. This
// method is intentionally isolated from the container deploy path so the two
// contracts never entangle.
func (p *AgentServiceTargetProvider) deployVoiceAgent(
	ctx context.Context,
	serviceConfig *azdext.ServiceConfig,
	va agent_yaml.VoiceAgent,
	azdEnv map[string]string,
	progress azdext.ProgressReporter,
) (*azdext.ServiceDeployResult, error) {
	progress("Deploying voice agent")

	var request *agent_api.CreateAgentRequest
	var hostedTarget *hostedVoiceTarget
	var err error
	hostedVoiceTargetRef := hostedVoiceTargetReference(va)
	if hostedVoiceTargetRef != nil {
		if p.dependencyEnabled != nil {
			enabled, enabledErr := p.dependencyEnabled(ctx, strings.TrimSpace(hostedVoiceTargetRef.Service))
			if enabledErr != nil {
				return nil, enabledErr
			}
			if !enabled {
				return nil, exterrors.Dependency(
					exterrors.CodeFoundryDependencyNotReady,
					fmt.Sprintf("hosted voice target service %q is disabled", hostedVoiceTargetRef.Service),
					"enable the target hosted agent service or remove the voice wrapper",
				)
			}
		}
		hostedTarget, err = resolveHostedVoiceTarget(
			serviceConfig, hostedVoiceTargetRef, p.projectServices, azdEnv, p.projectPath,
		)
		if err != nil {
			return nil, exterrors.Dependency(
				exterrors.CodeFoundryDependencyNotReady,
				fmt.Sprintf("cannot resolve hosted voice target: %s", err),
				"deploy the target hosted agent in the same project, then retry",
			)
		}
		request, err = agent_yaml.CreateHostedVoiceAgentAPIRequest(va, agent_api.VoiceTargetAgentReference{
			Name: hostedTarget.AgentName, Version: hostedTarget.AgentVersion,
		})
	} else {
		if va.SubProtocol == agent_yaml.VoiceSubProtocolLive {
			managed := agent_yaml.PromptAgent{Policies: append([]agent_yaml.Policy(nil), va.Policies...)}
			if err := expandPromptAgentPolicies(&managed, azdEnv); err != nil {
				return nil, err
			}
			for i, policy := range managed.Policies {
				if err := agent_yaml.ValidateRaiPolicyName(policy.RaiPolicyName); err != nil {
					return nil, exterrors.Validation(
						exterrors.CodeInvalidAgentManifest,
						fmt.Sprintf("invalid GPT Live policies[%d].raiPolicyName after expansion: %s", i, err),
						"set the referenced value to a valid RAI policy name or ARM ID",
					)
				}
			}
			va.Policies = managed.Policies
		}
		request, err = agent_yaml.CreateVoiceAgentAPIRequest(va)
	}
	if err != nil {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("invalid voice agent definition: %s", err),
			"fix the agent definition in azure.yaml and re-run `azd deploy`",
		)
	}
	if err := validateHostedVoiceWrapperName(request.Name, hostedTarget); err != nil {
		return nil, err
	}
	desiredTelephony, err := desiredTelephonyStateForAgent(va)
	if err != nil {
		return nil, err
	}

	projectEndpoint := azdEnv["FOUNDRY_PROJECT_ENDPOINT"]
	if strings.TrimSpace(projectEndpoint) == "" {
		return nil, exterrors.Dependency(
			exterrors.CodeMissingAiProjectEndpoint,
			"cannot deploy voice agent: the Foundry project endpoint is not set",
			"run 'azd provision' or connect to an existing project via "+
				"'azd ai agent init --project-id <resource-id>'",
		)
	}
	projectEndpoint, err = validateDeployProjectEndpoint(projectEndpoint)
	if err != nil {
		return nil, err
	}

	agentClient := agent_api.NewAgentClient(projectEndpoint, p.credential)
	if hostedTarget != nil {
		progress("Validating hosted voice target")
		if err := fetchAndValidateHostedVoiceTarget(ctx, hostedTarget, agentClient.GetAgentVersion); err != nil {
			return nil, err
		}
	}
	overriddenHost := azdEnv[voiceOverriddenHostEnvKey]
	remoteAgent, getErr := agentClient.GetVoiceAgent(
		ctx, request.Name, agent_api.AgentEndpointAPIVersion, overriddenHost,
	)
	shouldUpdate, decisionErr := shouldUpdateVoiceAgent(remoteAgent, getErr)
	if decisionErr != nil {
		return nil, exterrors.ServiceFromAzure(decisionErr, exterrors.OpGetAgent)
	}
	if err := preflightVoiceTelephonyState(
		ctx, agentClient, request.Name, desiredTelephony, !shouldUpdate,
	); err != nil {
		return nil, err
	}

	agentObject, deployOp, err := p.deployVoiceAgentRemote(
		ctx, agentClient, request, azdEnv, progress, shouldUpdate,
	)
	if err != nil {
		if policyErr, ok := TryClassifyRuntimePolicyError(err, serviceConfig.GetName(), azdEnv["AZURE_AI_PROJECT_ID"]); ok {
			return nil, policyErr
		}
		return nil, exterrors.ServiceFromAzure(err, deployOp)
	}
	if err := validateVoiceAgentDeployResponse(agentObject); err != nil {
		return nil, err
	}
	if err := p.deployVoiceTelephonyState(ctx, agentClient, desiredTelephony, agentObject); err != nil {
		return nil, err
	}

	_, _ = fmt.Fprintf(os.Stderr, "Voice agent '%s' deployed successfully!\n", agentObject.Name)

	// Persist NAME first and ENDPOINT last. ENDPOINT is used as the voice deploy
	// completion marker by other commands, so avoid writing it before NAME.
	baseEndpoint := buildVoiceAgentWSProtocolURL(projectEndpoint, agentObject.Name, va.SubProtocol)
	if err := p.registerVoiceAgentEnvironmentVariables(
		ctx,
		serviceConfig,
		projectEndpoint,
		baseEndpoint,
		agentObject,
		hostedTarget,
	); err != nil {
		return nil, err
	}

	artifacts := []*azdext.Artifact{{
		Kind:         azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
		Location:     baseEndpoint,
		LocationKind: azdext.LocationKind_LOCATION_KIND_REMOTE,
		Metadata: map[string]string{
			"agentName": agentObject.Name,
			"label":     "Voice agent endpoint",
			"clickable": "false",
		},
	}}

	return &azdext.ServiceDeployResult{Artifacts: artifacts}, nil
}

func (p *AgentServiceTargetProvider) registerVoiceAgentEnvironmentVariables(
	ctx context.Context,
	serviceConfig *azdext.ServiceConfig,
	projectEndpoint string,
	baseEndpoint string,
	agentObject *agent_api.AgentObject,
	hostedTarget *hostedVoiceTarget,
) error {
	defer phasetelemetry.Start(ctx, phasetelemetry.EndpointUpdate)()

	serviceKey := agentServiceKey(serviceConfig.Name)
	protocolVersionKey := envkey.AgentProtocolEndpointsVersion(serviceConfig.Name)
	endpointKey := fmt.Sprintf("AGENT_%s_ENDPOINT", serviceKey)
	versionKey := fmt.Sprintf("AGENT_%s_VERSION", serviceKey)

	keysToClear := []string{
		protocolVersionKey,
		envkey.AgentPromptEndpointVersion(serviceConfig.Name),
		versionKey,
	}
	for _, dp := range displayableProtocols {
		keysToClear = append(
			keysToClear,
			fmt.Sprintf("AGENT_%s_%s_ENDPOINT", serviceKey, dp.EnvSuffix),
		)
	}
	keysToClear = append(keysToClear, endpointKey)
	for _, key := range keysToClear {
		if _, err := p.azdClient.Environment().SetValue(ctx, &azdext.SetEnvRequest{
			EnvName: p.env.Name,
			Key:     key,
			Value:   "",
		}); err != nil {
			return fmt.Errorf("clearing voice agent environment variable %s: %w", key, err)
		}
	}

	for _, envVar := range []struct{ key, value string }{
		{fmt.Sprintf("AGENT_%s_NAME", serviceKey), agentObject.Name},
		{versionKey, agentObject.Versions.Latest.Version},
		{fmt.Sprintf("AGENT_%s_PROJECT_ENDPOINT", serviceKey), strings.TrimRight(projectEndpoint, "/")},
		{fmt.Sprintf("AGENT_%s_VOICE_TARGET_NAME", serviceKey), hostedVoiceTargetName(hostedTarget)},
		{fmt.Sprintf("AGENT_%s_VOICE_TARGET_VERSION", serviceKey), hostedVoiceTargetVersion(hostedTarget)},
		{endpointKey, baseEndpoint},
	} {
		if _, err := p.azdClient.Environment().SetValue(ctx, &azdext.SetEnvRequest{
			EnvName: p.env.Name,
			Key:     envVar.key,
			Value:   envVar.value,
		}); err != nil {
			return fmt.Errorf("registering voice agent environment variable %s: %w", envVar.key, err)
		}
	}

	if _, err := p.azdClient.Environment().SetValue(ctx, &azdext.SetEnvRequest{
		EnvName: p.env.Name,
		Key:     protocolVersionKey,
		Value:   "1",
	}); err != nil {
		return fmt.Errorf("publishing voice agent protocol metadata: %w", err)
	}
	return nil
}

type telephonyBindingClient interface {
	ListAllTelephonyBindings(
		ctx context.Context,
		agentName string,
		options agent_api.TelephonyBindingListOptions,
	) ([]agent_api.GATelephonyBinding, error)
	CreateGATelephonyBinding(
		ctx context.Context,
		agentName string,
		request agent_api.TelephonyBindingCreateRequest,
		repeatability agent_api.TelephonyRepeatabilityOptions,
	) (*agent_api.GATelephonyBinding, error)
	GetTelephonyTransferTargets(
		ctx context.Context,
		agentName string,
	) (*agent_api.TelephonyTransferTargets, error)
	ReplaceTelephonyTransferTargets(
		ctx context.Context,
		agentName string,
		request agent_api.TelephonyTransferTargets,
		ifMatch string,
	) (*agent_api.TelephonyTransferTargets, error)
}

type desiredTelephonyBinding struct {
	provider       string
	identity       string
	connectionName string
	createRequest  agent_api.TelephonyBindingCreateRequest
}

type desiredTelephonyState struct {
	bindings        []desiredTelephonyBinding
	transferTargets []agent_api.TelephonyTransferTarget
	targetsManaged  bool
}

var errTelephonyAgentNotFound = errors.New("telephony agent not found")

func preflightVoiceTelephonyBindings(
	ctx context.Context,
	client telephonyBindingClient,
	agentName string,
	desired []desiredTelephonyBinding,
	agentMissing ...bool,
) error {
	if len(desired) == 0 {
		return nil
	}
	remote, err := client.ListAllTelephonyBindings(ctx, agentName, agent_api.TelephonyBindingListOptions{})
	if err != nil {
		if len(agentMissing) > 0 && agentMissing[0] && responseErrIsNotFound(err) {
			return errTelephonyAgentNotFound
		}
		return exterrors.ServiceFromAzure(err, exterrors.OpGetTelephonyBinding)
	}
	_, err = telephonyMissingBindings(remote, desired, true)
	return err
}

func preflightVoiceTelephonyState(
	ctx context.Context,
	client telephonyBindingClient,
	agentName string,
	desired desiredTelephonyState,
	agentMissing ...bool,
) error {
	agentDoesNotExist := len(agentMissing) > 0 && agentMissing[0]
	if err := preflightVoiceTelephonyBindings(ctx, client, agentName, desired.bindings, agentDoesNotExist); err != nil {
		if errors.Is(err, errTelephonyAgentNotFound) {
			return nil
		}
		return err
	}
	if !desired.targetsManaged {
		return nil
	}
	current, err := client.GetTelephonyTransferTargets(ctx, agentName)
	if err != nil {
		if agentDoesNotExist && responseErrIsNotFound(err) {
			return nil
		}
		return exterrors.ServiceFromAzure(err, "get_telephony_transfer_targets")
	}
	if telephonyTransferTargetsEqual(current.TransferTargets, desired.transferTargets) {
		return nil
	}
	if len(current.TransferTargets) > 0 {
		return exterrors.Validation(
			exterrors.CodeTelephonyBindingDrift,
			"remote telephony transfer targets differ from the YAML declaration",
			"reconcile the transfer-target singleton manually before deploying again",
		)
	}
	remoteBindings, err := client.ListAllTelephonyBindings(
		ctx, agentName, agent_api.TelephonyBindingListOptions{},
	)
	if err != nil {
		return exterrors.ServiceFromAzure(err, exterrors.OpGetTelephonyBinding)
	}
	missing, err := telephonyMissingBindings(remoteBindings, desired.bindings, true)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return exterrors.Validation(
			exterrors.CodeTelephonyBindingDrift,
			"remote telephony transfer targets differ from the YAML declaration",
			"reconcile the transfer-target singleton manually before deploying again",
		)
	}
	return nil
}

func responseErrIsNotFound(err error) bool {
	var responseErr *azcore.ResponseError
	return errors.As(err, &responseErr) && responseErr.StatusCode == http.StatusNotFound
}

func (p *AgentServiceTargetProvider) deployVoiceTelephonyBindings(
	ctx context.Context,
	agentClient telephonyBindingClient,
	desired []desiredTelephonyBinding,
	agentObject *agent_api.AgentObject,
) error {
	defer phasetelemetry.Start(ctx, phasetelemetry.VoiceTelephonyConfiguration)()

	_, err := p.deployVoiceTelephonyBindingState(ctx, agentClient, desired, agentObject)
	return err
}

func (p *AgentServiceTargetProvider) deployVoiceTelephonyState(
	ctx context.Context,
	agentClient telephonyBindingClient,
	desired desiredTelephonyState,
	agentObject *agent_api.AgentObject,
) error {
	if err := preflightPostDeployTransferTargets(ctx, agentClient, agentObject, desired); err != nil {
		return err
	}
	createdCount, err := p.deployVoiceTelephonyBindingState(ctx, agentClient, desired.bindings, agentObject)
	if err != nil {
		return err
	}
	if !desired.targetsManaged {
		return nil
	}
	err = reconcileTelephonyTransferTargets(
		ctx, agentClient, agentObject.Name, desired.transferTargets, createdCount > 0)
	if err != nil {
		return telephonyPartialCompletionPreserveGuidance(createdCount, err)
	}
	return nil
}

func preflightPostDeployTransferTargets(
	ctx context.Context,
	client telephonyBindingClient,
	agentObject *agent_api.AgentObject,
	desired desiredTelephonyState,
) error {
	if !desired.targetsManaged {
		return nil
	}
	if agentObject == nil || strings.TrimSpace(agentObject.Name) == "" {
		return fmt.Errorf("transfer-target preflight requires a deployed agent name")
	}
	current, err := client.GetTelephonyTransferTargets(ctx, agentObject.Name)
	if err != nil {
		return exterrors.ServiceFromAzure(err, "get_telephony_transfer_targets")
	}
	if telephonyTransferTargetsEqual(current.TransferTargets, desired.transferTargets) ||
		len(current.TransferTargets) == 0 {
		return nil
	}
	return exterrors.Validation(
		exterrors.CodeTelephonyBindingDrift,
		"remote telephony transfer targets changed during deployment",
		"inspect and reconcile the transfer-target singleton manually before deploying again",
	)
}

func (p *AgentServiceTargetProvider) deployVoiceTelephonyBindingState(
	ctx context.Context,
	agentClient telephonyBindingClient,
	desired []desiredTelephonyBinding,
	agentObject *agent_api.AgentObject,
) (int, error) {
	if len(desired) == 0 {
		return 0, nil
	}
	if agentObject == nil || strings.TrimSpace(agentObject.Name) == "" {
		return 0, fmt.Errorf("telephony reconciliation requires a deployed agent name")
	}
	missing, err := currentTelephonyMissingBindings(ctx, agentClient, agentObject.Name, desired)
	if err != nil {
		return 0, err
	}
	createdCount := 0
	for _, binding := range missing {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return createdCount, telephonyPartialCompletionError(createdCount, ctxErr)
		}
		created, createErr := agentClient.CreateGATelephonyBinding(
			ctx,
			agentObject.Name,
			binding.createRequest,
			agent_api.TelephonyRepeatabilityOptions{
				RequestID: uuid.NewString(),
				FirstSent: time.Now().UTC(),
			},
		)
		if createErr == nil {
			if created == nil {
				return createdCount, telephonyPartialCompletionError(createdCount,
					fmt.Errorf("telephony create returned an empty response"))
			}
			if !createdTelephonyBindingConverged(*created, binding) {
				if err := reconcileTelephonyCreate(ctx, agentClient, agentObject.Name, binding,
					fmt.Errorf("telephony create returned a non-converged response")); err != nil {
					return createdCount, telephonyPartialCompletionError(createdCount, err)
				}
			}
			createdCount++
			_, _ = fmt.Fprintln(os.Stderr, "Telephony binding created.")
			continue
		}
		if responseErr, ok := errors.AsType[*azcore.ResponseError](createErr); ok &&
			responseErr.StatusCode == http.StatusConflict {
			if err := reconcileTelephonyCreate(ctx, agentClient, agentObject.Name, binding, createErr); err != nil {
				return createdCount, telephonyPartialCompletionError(createdCount, err)
			}
			continue
		}
		if _, unknown := errors.AsType[*agent_api.TelephonyWriteOutcomeUnknownError](createErr); !unknown {
			return createdCount, telephonyPartialCompletionError(createdCount,
				exterrors.ServiceFromAzure(createErr, exterrors.OpCreateTelephonyBinding))
		}
		if err := reconcileTelephonyCreate(ctx, agentClient, agentObject.Name, binding, createErr); err != nil {
			return createdCount, telephonyPartialCompletionError(createdCount, err)
		}
	}
	if err := confirmAllTelephonyBindings(ctx, agentClient, agentObject.Name, desired); err != nil {
		return createdCount, telephonyPartialCompletionError(createdCount, err)
	}
	return createdCount, nil
}

func desiredTelephonyStateForAgent(voiceAgent agent_yaml.VoiceAgent) (desiredTelephonyState, error) {
	if voiceAgent.Telephony == nil || len(voiceAgent.Telephony.Bindings) == 0 {
		return desiredTelephonyState{}, nil
	}
	bindings, targets, managed, err := desiredTelephonyConfiguration(voiceAgent.Telephony.Bindings)
	return desiredTelephonyState{bindings: bindings, transferTargets: targets, targetsManaged: managed}, err
}

func currentTelephonyMissingBindings(
	ctx context.Context,
	client telephonyBindingClient,
	agentName string,
	desired []desiredTelephonyBinding,
) ([]desiredTelephonyBinding, error) {
	remote, err := client.ListAllTelephonyBindings(ctx, agentName, agent_api.TelephonyBindingListOptions{})
	if err != nil {
		return nil, exterrors.ServiceFromAzure(err, exterrors.OpGetTelephonyBinding)
	}
	return telephonyMissingBindings(remote, desired, true)
}

func telephonyMissingBindings(
	remote []agent_api.GATelephonyBinding,
	desired []desiredTelephonyBinding,
	allowCreating bool,
) ([]desiredTelephonyBinding, error) {
	missing := make([]desiredTelephonyBinding, 0, len(desired))
	for _, binding := range desired {
		matches := matchingGATelephonyBindings(remote, binding)
		switch len(matches) {
		case 0:
			missing = append(missing, binding)
		case 1:
			if strings.TrimSpace(matches[0].ConnectionName) != binding.connectionName ||
				(matches[0].Status != agent_api.TelephonyBindingStatusActive &&
					!(allowCreating && matches[0].Status == "creating")) {
				return nil, telephonyBindingDriftError(binding)
			}
		default:
			return nil, exterrors.Validation(
				exterrors.CodeTelephonyBindingDrift,
				"multiple remote telephony bindings match one declared binding",
				"remove duplicate remote bindings before running azd deploy again",
			)
		}
	}
	return missing, nil
}

func desiredTelephonyBindings(bindings []agent_yaml.VoiceTelephonyBinding) ([]desiredTelephonyBinding, error) {
	desired, _, _, err := desiredTelephonyConfiguration(bindings)
	return desired, err
}

func desiredTelephonyConfiguration(
	bindings []agent_yaml.VoiceTelephonyBinding,
) ([]desiredTelephonyBinding, []agent_api.TelephonyTransferTarget, bool, error) {
	if err := agent_yaml.ValidateVoiceTelephony(&agent_yaml.VoiceTelephony{Bindings: bindings}); err != nil {
		return nil, nil, false, exterrors.Validation(
			exterrors.CodeInvalidAgentManifest, "invalid telephony configuration: "+err.Error(),
			"fix the telephony declaration before deploying",
		)
	}
	desired := make([]desiredTelephonyBinding, 0, len(bindings))
	seen := map[string]struct{}{}
	var transferTargets []agent_api.TelephonyTransferTarget
	targetsManaged := false
	for i, binding := range bindings {
		if binding.TransferTargets != nil {
			convertedTargets, err := transferTargetsFromYAML(binding.TransferTargets)
			if err != nil {
				return nil, nil, false, exterrors.Validation(
					exterrors.CodeInvalidAgentManifest,
					fmt.Sprintf("invalid telephony.bindings[%d].transferTargets: %s", i, err),
					"use unique target names and pstn, teams, or sip destinations with valid values",
				)
			}
			if targetsManaged && !telephonyTransferTargetsEqual(transferTargets, convertedTargets) {
				return nil, nil, false, exterrors.Validation(
					exterrors.CodeInvalidAgentManifest,
					"telephony bindings declare conflicting transfer targets",
					"use one semantically identical transferTargets list on every binding that declares it",
				)
			}
			transferTargets = convertedTargets
			targetsManaged = true
		}
		converted, err := desiredTelephonyBindingFromYAML(binding)
		if err != nil {
			return nil, nil, false, exterrors.Validation(
				exterrors.CodeInvalidAgentManifest,
				fmt.Sprintf("invalid telephony.bindings[%d]: %s", i, err),
				"use provider twilio with +<E.164>, or provider acs with 28:orgid:<uuid>",
			)
		}
		key := converted.provider + ":" + converted.identity
		if _, duplicate := seen[key]; duplicate {
			return nil, nil, false, exterrors.Validation(
				exterrors.CodeInvalidAgentManifest,
				"a telephony binding identity is declared more than once",
				"keep exactly one YAML binding for each phone number or resource account",
			)
		}
		seen[key] = struct{}{}
		desired = append(desired, converted)
	}
	return desired, transferTargets, targetsManaged, nil
}

func transferTargetsFromYAML(raw []map[string]any) ([]agent_api.TelephonyTransferTarget, error) {
	if err := validateTransferTargetYAMLFields(raw); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("cannot encode targets: %w", err)
	}
	targets := []agent_api.TelephonyTransferTarget{}
	if err := json.Unmarshal(payload, &targets); err != nil {
		return nil, fmt.Errorf("cannot convert targets: %w", err)
	}
	if err := agent_api.ValidateTelephonyTransferTargetsForWrite(targets); err != nil {
		return nil, err
	}
	if err := validateTelephonyTransferTargetsForDeployment(targets); err != nil {
		return nil, err
	}
	return targets, nil
}

func validateTelephonyTransferTargetsForDeployment(targets []agent_api.TelephonyTransferTarget) error {
	const teamsPrefix = "28:orgid:"
	for _, target := range targets {
		if target.Destination.Kind != agent_api.TelephonyTransferDestinationTeams {
			continue
		}
		value := target.Destination.Value
		if len(value) >= len(teamsPrefix) && strings.EqualFold(value[:len(teamsPrefix)], teamsPrefix) {
			value = value[len(teamsPrefix):]
		}
		if !canonicalUUIDPattern.MatchString(value) {
			return fmt.Errorf(
				"Teams transfer-target destination must be a canonical object GUID or 28:orgid:<guid>",
			)
		}
		_, err := uuid.Parse(value)
		if err != nil {
			return fmt.Errorf(
				"Teams transfer-target destination must be a canonical object GUID or 28:orgid:<guid>",
			)
		}
	}
	return nil
}

func validateTransferTargetYAMLFields(raw []map[string]any) error {
	for i, target := range raw {
		for key := range target {
			if key != "name" && key != "description" && key != "destination" {
				return fmt.Errorf("transfer target %d contains unsupported field %q", i, key)
			}
		}
		destination, ok := target["destination"].(map[string]any)
		if !ok {
			continue
		}
		for key := range destination {
			if key != "kind" && key != "value" {
				return fmt.Errorf("transfer target %d destination contains unsupported field %q", i, key)
			}
		}
	}
	return nil
}

func telephonyTransferTargetsEqual(a, b []agent_api.TelephonyTransferTarget) bool {
	if len(a) != len(b) {
		return false
	}
	left, right := slices.Clone(a), slices.Clone(b)
	slices.SortFunc(left, func(x, y agent_api.TelephonyTransferTarget) int { return strings.Compare(x.Name, y.Name) })
	slices.SortFunc(right, func(x, y agent_api.TelephonyTransferTarget) int { return strings.Compare(x.Name, y.Name) })
	for i := range left {
		if len(left[i].Destination.RawObject) > 0 || len(right[i].Destination.RawObject) > 0 {
			return false
		}
		if left[i].Name != right[i].Name || left[i].Description != right[i].Description ||
			left[i].Destination.Kind != right[i].Destination.Kind ||
			left[i].Destination.Value != right[i].Destination.Value {
			return false
		}
	}
	return true
}

func reconcileTelephonyTransferTargets(
	ctx context.Context,
	client telephonyBindingClient,
	agentName string,
	desired []agent_api.TelephonyTransferTarget,
	bindingsChanged bool,
) error {
	current, err := client.GetTelephonyTransferTargets(ctx, agentName)
	if err != nil {
		return exterrors.ServiceFromAzure(err, "get_telephony_transfer_targets")
	}
	if telephonyTransferTargetsEqual(current.TransferTargets, desired) {
		return nil
	}
	if len(current.TransferTargets) > 0 {
		return exterrors.Validation(
			exterrors.CodeTelephonyBindingDrift,
			"remote telephony transfer targets cannot be safely replaced automatically",
			"reconcile the transfer-target singleton manually before deploying again",
		)
	}
	if !bindingsChanged {
		return exterrors.Validation(
			exterrors.CodeTelephonyBindingDrift,
			"remote telephony transfer targets differ from the YAML declaration",
			"reconcile the transfer-target singleton manually; azd only migrates it while creating a binding",
		)
	}
	if strings.TrimSpace(current.ETag) == "" {
		return fmt.Errorf("telephony transfer-target reconciliation requires a current ETag")
	}
	replaced, replaceErr := client.ReplaceTelephonyTransferTargets(
		ctx,
		agentName,
		agent_api.TelephonyTransferTargets{TransferTargets: desired},
		current.ETag,
	)
	if replaceErr == nil {
		if replaced != nil && telephonyTransferTargetsEqual(replaced.TransferTargets, desired) {
			return nil
		}
		return confirmTelephonyTransferTargetsAfterWrite(
			ctx, client, agentName, desired,
			fmt.Errorf("telephony transfer-target replacement returned a non-converged response"),
		)
	}
	responseErr, preconditionFailed := errors.AsType[*azcore.ResponseError](replaceErr)
	_, outcomeUnknown := errors.AsType[*agent_api.TelephonyWriteOutcomeUnknownError](replaceErr)
	if !outcomeUnknown && (!preconditionFailed || responseErr.StatusCode != http.StatusPreconditionFailed) {
		return exterrors.ServiceFromAzure(replaceErr, "replace_telephony_transfer_targets")
	}
	return confirmTelephonyTransferTargetsAfterWrite(ctx, client, agentName, desired, replaceErr)
}

func confirmTelephonyTransferTargetsAfterWrite(
	ctx context.Context,
	client telephonyBindingClient,
	agentName string,
	desired []agent_api.TelephonyTransferTarget,
	writeErr error,
) error {
	relistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var lastGetErr error
	for attempt := 0; attempt < telephonyPollMaxAttempts; attempt++ {
		if attempt > 0 && !waitForTelephonyPoll(relistCtx) {
			break
		}
		current, err := client.GetTelephonyTransferTargets(relistCtx, agentName)
		if err != nil {
			lastGetErr = err
			continue
		}
		lastGetErr = nil
		if telephonyTransferTargetsEqual(current.TransferTargets, desired) {
			return nil
		}
	}
	return &telephonyTransferTargetsSafetyError{writeErr: writeErr, getErr: lastGetErr}
}

type telephonyTransferTargetsSafetyError struct {
	writeErr error
	getErr   error
}

func (e *telephonyTransferTargetsSafetyError) Error() string {
	return "telephony transfer-target write outcome could not be safely confirmed; inspect remote targets before retrying"
}

func (e *telephonyTransferTargetsSafetyError) Unwrap() []error {
	errs := []error{e.writeErr}
	if e.getErr != nil {
		errs = append(errs, e.getErr)
	}
	return errs
}

func desiredTelephonyBindingFromYAML(binding agent_yaml.VoiceTelephonyBinding) (desiredTelephonyBinding, error) {
	provider := strings.TrimSpace(binding.Provider)
	identifier := strings.TrimSpace(binding.Identifier)
	connection := strings.TrimSpace(binding.Connection)
	if connection == "" {
		return desiredTelephonyBinding{}, fmt.Errorf("connection is required")
	}
	if !utf8.ValidString(connection) || utf8.RuneCountInString(connection) > 256 {
		return desiredTelephonyBinding{}, fmt.Errorf("connection must be valid UTF-8 and at most 256 characters")
	}
	switch provider {
	case "twilio":
		if !telephonyE164Pattern.MatchString(identifier) {
			return desiredTelephonyBinding{}, fmt.Errorf("Twilio identifier must be a valid +<E.164> phone number")
		}
		return desiredTelephonyBinding{
			provider:       agent_api.TelephonyProviderTwilio,
			identity:       identifier,
			connectionName: connection,
			createRequest: &agent_api.CreateTwilioTelephonyBindingRequest{
				ConnectionName: connection,
				PhoneNumber:    identifier,
			},
		}, nil
	case "acs":
		if strings.HasPrefix(identifier, "4:") {
			return desiredTelephonyBinding{}, fmt.Errorf("legacy ACS purchased-number identifiers are not supported")
		}
		resourceAccountID, ok := strings.CutPrefix(identifier, "28:orgid:")
		if !ok || !canonicalUUIDPattern.MatchString(resourceAccountID) {
			return desiredTelephonyBinding{}, fmt.Errorf("ACS identifier must be 28:orgid:<uuid>")
		}
		parsed, err := uuid.Parse(resourceAccountID)
		if err != nil {
			return desiredTelephonyBinding{}, fmt.Errorf("ACS resource account object ID must be a valid UUID")
		}
		normalizedID := parsed.String()
		return desiredTelephonyBinding{
			provider:       agent_api.TelephonyProviderTeamsPhoneExtensibility,
			identity:       normalizedID,
			connectionName: connection,
			createRequest: &agent_api.CreateTeamsPhoneTelephonyBindingRequest{
				ConnectionName:          connection,
				ResourceAccountObjectID: normalizedID,
			},
		}, nil
	default:
		return desiredTelephonyBinding{}, fmt.Errorf("provider must be acs or twilio")
	}
}

var (
	telephonyE164Pattern = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	canonicalUUIDPattern = regexp.MustCompile(
		`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`,
	)
)

func matchingGATelephonyBindings(
	remote []agent_api.GATelephonyBinding,
	desired desiredTelephonyBinding,
) []agent_api.GATelephonyBinding {
	matches := []agent_api.GATelephonyBinding{}
	for _, binding := range remote {
		if !telephonyProvidersMatch(binding.Provider, desired.provider) {
			continue
		}
		switch desired.provider {
		case agent_api.TelephonyProviderTwilio:
			if strings.TrimSpace(binding.PhoneNumber) == desired.identity {
				matches = append(matches, binding)
			}
		case agent_api.TelephonyProviderTeamsPhoneExtensibility:
			remoteID, err := uuid.Parse(strings.TrimSpace(binding.ResourceAccountObjectID))
			if err == nil && remoteID.String() == desired.identity {
				matches = append(matches, binding)
			}
		}
	}
	return matches
}

func telephonyProvidersMatch(remote, desired string) bool {
	remote = strings.TrimSpace(remote)
	desired = strings.TrimSpace(desired)
	if strings.EqualFold(remote, desired) {
		return true
	}
	return strings.EqualFold(desired, agent_api.TelephonyProviderTeamsPhoneExtensibility) &&
		strings.EqualFold(remote, "teams_phone_extension")
}

func gaTelephonyBindingConverged(remote agent_api.GATelephonyBinding, desired desiredTelephonyBinding) bool {
	return remote.Status == agent_api.TelephonyBindingStatusActive &&
		strings.TrimSpace(remote.ConnectionName) == desired.connectionName
}

func createdTelephonyBindingConverged(
	remote agent_api.GATelephonyBinding,
	desired desiredTelephonyBinding,
) bool {
	matches := matchingGATelephonyBindings([]agent_api.GATelephonyBinding{remote}, desired)
	return len(matches) == 1 && gaTelephonyBindingConverged(remote, desired)
}

func telephonyPartialCompletionError(createdCount int, reason error) error {
	if createdCount == 0 {
		return reason
	}
	message := fmt.Sprintf("telephony reconciliation stopped after confirming %d binding(s)", createdCount)
	suggestion := "rerun azd deploy to reconcile remaining bindings"
	if serviceErr, ok := errors.AsType[*azdext.ServiceError](reason); ok {
		copy := *serviceErr
		copy.Message = message + ": " + serviceErr.Message
		copy.Suggestion = suggestion
		return &copy
	}
	if localErr, ok := errors.AsType[*azdext.LocalError](reason); ok {
		copy := *localErr
		copy.Message = message + ": " + localErr.Message
		copy.Suggestion = suggestion
		return &copy
	}
	return &telephonyPartialCompletionCause{confirmed: createdCount, cause: reason}
}

func telephonyPartialCompletionPreserveGuidance(createdCount int, reason error) error {
	if createdCount == 0 {
		return reason
	}
	message := fmt.Sprintf("telephony reconciliation stopped after confirming %d binding(s)", createdCount)
	if localErr, ok := errors.AsType[*azdext.LocalError](reason); ok {
		copy := *localErr
		copy.Message = message + ": " + localErr.Message
		return &copy
	}
	if serviceErr, ok := errors.AsType[*azdext.ServiceError](reason); ok {
		copy := *serviceErr
		copy.Message = message + ": " + serviceErr.Message
		return &copy
	}
	return &telephonyPartialCompletionCause{confirmed: createdCount, cause: reason}
}

type telephonyPartialCompletionCause struct {
	confirmed int
	cause     error
}

func (e *telephonyPartialCompletionCause) Error() string {
	return fmt.Sprintf(
		"telephony reconciliation stopped after confirming %d binding(s); rerun azd deploy to reconcile remaining bindings",
		e.confirmed,
	)
}

func (e *telephonyPartialCompletionCause) Unwrap() error {
	return e.cause
}

func telephonyBindingDriftError(binding desiredTelephonyBinding) error {
	return exterrors.Validation(
		exterrors.CodeTelephonyBindingDrift,
		"a remote telephony binding exists with different mutable configuration",
		"align the YAML connection with the remote binding or delete the remote binding, then deploy again; "+
			"this deployment does not PATCH telephony bindings",
	)
}

func reconcileTelephonyCreate(
	ctx context.Context,
	client telephonyBindingClient,
	agentName string,
	desired desiredTelephonyBinding,
	createErr error,
) error {
	relistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var lastListErr error
	for attempt := 0; attempt < telephonyPollMaxAttempts; attempt++ {
		if attempt > 0 && !waitForTelephonyPoll(relistCtx) {
			break
		}
		remote, listErr := client.ListAllTelephonyBindings(
			relistCtx, agentName, agent_api.TelephonyBindingListOptions{},
		)
		if listErr != nil {
			lastListErr = listErr
			continue
		}
		lastListErr = nil
		matches := matchingGATelephonyBindings(remote, desired)
		if len(matches) == 1 && gaTelephonyBindingConverged(matches[0], desired) {
			return nil
		}
		if len(matches) > 1 ||
			(len(matches) == 1 && strings.TrimSpace(matches[0].ConnectionName) != desired.connectionName) {
			return fmt.Errorf(
				"telephony create outcome is unknown; safety relist found ambiguous or drifted state: %w",
				createErr,
			)
		}
	}
	if lastListErr != nil {
		return &telephonySafetyRelistError{createErr: createErr, listErr: lastListErr}
	}
	return fmt.Errorf(
		"telephony create outcome is unknown; safety relist could not confirm one active converged binding: %w",
		createErr,
	)
}

func confirmAllTelephonyBindings(
	ctx context.Context,
	client telephonyBindingClient,
	agentName string,
	desired []desiredTelephonyBinding,
) error {
	if len(desired) == 0 {
		return nil
	}
	verifyCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var lastErr error
	for attempt := 0; attempt < telephonyPollMaxAttempts; attempt++ {
		if ctxErr := verifyCtx.Err(); ctxErr != nil {
			return ctxErr
		}
		if attempt > 0 && !waitForTelephonyPoll(verifyCtx) {
			break
		}
		remote, err := client.ListAllTelephonyBindings(
			verifyCtx, agentName, agent_api.TelephonyBindingListOptions{},
		)
		if err != nil {
			lastErr = err
			continue
		}
		lastErr = nil
		allConverged := true
		for _, binding := range desired {
			matches := matchingGATelephonyBindings(remote, binding)
			if len(matches) != 1 || !gaTelephonyBindingConverged(matches[0], binding) {
				allConverged = false
				break
			}
		}
		if allConverged {
			return nil
		}
	}
	if ctxErr := verifyCtx.Err(); ctxErr != nil {
		return ctxErr
	}
	if lastErr != nil {
		return exterrors.ServiceFromAzure(lastErr, exterrors.OpGetTelephonyBinding)
	}
	return fmt.Errorf("final telephony verification did not find one active converged binding")
}

type telephonySafetyRelistError struct {
	createErr error
	listErr   error
}

func (*telephonySafetyRelistError) Error() string {
	return "telephony create outcome is unknown and safety relist failed"
}

func (e *telephonySafetyRelistError) Unwrap() []error {
	return []error{e.createErr, e.listErr}
}

var telephonyPollWait = func(ctx context.Context) bool {
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

var telephonyPollMaxAttempts = 60

func waitForTelephonyPoll(ctx context.Context) bool {
	return telephonyPollWait(ctx)
}

func validateHostedVoiceWrapperName(wrapperName string, target *hostedVoiceTarget) error {
	if target == nil {
		return nil
	}
	return ValidateHostedVoiceWrapperName(wrapperName, target.AgentName)
}

// ValidateHostedVoiceWrapperName rejects identical resource names.
func ValidateHostedVoiceWrapperName(wrapperName, targetName string) error {
	if !strings.EqualFold(wrapperName, targetName) {
		return nil
	}
	return exterrors.Validation(
		exterrors.CodeInvalidAgentManifest,
		fmt.Sprintf("hosted voice wrapper %q cannot use the same Foundry name as its target", wrapperName),
		"choose a distinct name for the voice wrapper service",
	)
}

func hostedVoiceTargetReference(va agent_yaml.VoiceAgent) *agent_yaml.VoiceTargetAgent {
	if va.ConversationEngine != nil &&
		strings.EqualFold(strings.TrimSpace(va.ConversationEngine.Type), "hosted_agent") {
		version := va.ConversationEngine.Version
		if version == "" {
			version = "deployed"
		}
		return &agent_yaml.VoiceTargetAgent{Service: va.ConversationEngine.Name, Version: version}
	}
	return nil
}

type getAgentVersionFunc func(
	context.Context, string, string, string, bool,
) (*agent_api.AgentVersionObject, error)

func fetchAndValidateHostedVoiceTarget(
	ctx context.Context,
	target *hostedVoiceTarget,
	getVersion getAgentVersionFunc,
) error {
	version, err := getVersion(
		ctx, target.AgentName, target.AgentVersion, agent_api.AgentEndpointAPIVersion, false,
	)
	if err != nil {
		return exterrors.ServiceFromAzure(err, "getting hosted voice target version")
	}
	if err := validateHostedVoiceTargetVersion(version); err != nil {
		return exterrors.Dependency(
			exterrors.CodeFoundryDependencyNotReady,
			fmt.Sprintf("hosted voice target is not compatible: %s", err),
			"deploy an active target with voice_conversation_engine/1.0.0, or legacy invocations_ws/1.0.0 "+
				"with voiceLiveCompatible=true and bridgeProtocolVersion=1.0 metadata, then retry",
		)
	}
	return nil
}

func hostedVoiceTargetName(target *hostedVoiceTarget) string {
	if target == nil {
		return ""
	}
	return target.AgentName
}

func hostedVoiceTargetVersion(target *hostedVoiceTarget) string {
	if target == nil {
		return ""
	}
	return target.AgentVersion
}

func validateHostedVoiceTargetVersion(version *agent_api.AgentVersionObject) error {
	if version == nil {
		return fmt.Errorf("target version response is empty")
	}
	if !strings.EqualFold(version.Status, "active") {
		return fmt.Errorf("target %s:%s has status %q, expected active", version.Name, version.Version, version.Status)
	}
	definitionJSON, err := json.Marshal(version.Definition)
	if err != nil {
		return fmt.Errorf("reading target definition: %w", err)
	}
	var definition agent_api.HostedAgentDefinition
	if err := json.Unmarshal(definitionJSON, &definition); err != nil {
		return fmt.Errorf("reading target definition: %w", err)
	}
	if definition.Kind != agent_api.AgentKindHosted {
		return fmt.Errorf("target kind is %q, expected hosted", definition.Kind)
	}
	legacyProtocol := false
	for _, protocol := range definition.ProtocolVersions {
		if protocol.Protocol == agent_api.AgentProtocolVoiceConversationEngine && protocol.Version == "1.0.0" {
			return nil
		}
		if protocol.Protocol == agent_api.AgentProtocolInvocationsWS && protocol.Version == "1.0.0" {
			legacyProtocol = true
		}
	}
	if !legacyProtocol {
		return fmt.Errorf("target must declare voice_conversation_engine/1.0.0 or legacy invocations_ws/1.0.0")
	}
	if !strings.EqualFold(strings.TrimSpace(version.Metadata["voiceLiveCompatible"]), "true") {
		return fmt.Errorf("target metadata voiceLiveCompatible must be true")
	}
	if strings.TrimSpace(version.Metadata["bridgeProtocolVersion"]) != "1.0" {
		return fmt.Errorf("target metadata bridgeProtocolVersion must be 1.0")
	}
	return nil
}

func validateVoiceAgentDeployResponse(agentObject *agent_api.AgentObject) error {
	if agentObject == nil {
		return fmt.Errorf("malformed voice agent service response: missing agent object")
	}
	if strings.TrimSpace(agentObject.Name) == "" {
		return fmt.Errorf("malformed voice agent service response: missing agent name")
	}
	if strings.TrimSpace(agentObject.Versions.Latest.Version) == "" {
		return fmt.Errorf("malformed voice agent service response: missing latest agent version")
	}
	return nil
}

func (p *AgentServiceTargetProvider) deployVoiceAgentRemote(
	ctx context.Context,
	agentClient *agent_api.AgentClient,
	request *agent_api.CreateAgentRequest,
	azdEnv map[string]string,
	progress azdext.ProgressReporter,
	shouldUpdate bool,
) (*agent_api.AgentObject, string, error) {
	defer phasetelemetry.Start(ctx, phasetelemetry.AgentCreateOrUpdate)()

	overriddenHost := azdEnv[voiceOverriddenHostEnvKey]
	if shouldUpdate {
		progress("Updating voice agent using unified API")
		updateRequest := &agent_api.UpdateAgentRequest{
			Description: request.Description,
			Metadata:    request.Metadata,
			Definition:  request.Definition,
		}
		agentObject, err := agentClient.UpdateVoiceAgent(
			ctx, request.Name, updateRequest, agent_api.AgentEndpointAPIVersion, overriddenHost,
		)
		return agentObject, exterrors.OpUpdateAgent, err
	}

	progress("Creating voice agent using unified API")
	agentObject, err := agentClient.CreateVoiceAgent(ctx, request, agent_api.AgentEndpointAPIVersion, overriddenHost)
	return agentObject, exterrors.OpCreateAgent, err
}

func shouldUpdateVoiceAgent(remoteAgent *agent_api.AgentObject, getErr error) (bool, error) {
	if getErr == nil {
		return remoteAgent != nil, nil
	}
	if respErr, ok := errors.AsType[*azcore.ResponseError](getErr); ok && respErr.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return false, getErr
}

// packageCodeDeploy creates a ZIP archive of the agent source code, writes it to a temp file,
// and computes its SHA-256. Returns the temp file path and SHA-256 hex string.
func (p *AgentServiceTargetProvider) packageCodeDeploy(ctx context.Context, serviceConfig *azdext.ServiceConfig) (string, string, error) {
	defer phasetelemetry.Start(ctx, phasetelemetry.CodePackaging)()

	// Source directory is the service's directory.
	srcDir := p.servicePath
	if srcDir == "" {
		srcDir = filepath.Dir(p.agentDefinitionPath)
	}

	// Check runtime and dependency resolution for dotnet bundled mode
	if agentDef, isHosted, err := p.loadContainerAgentDefinition(); err == nil && isHosted &&
		agentDef.CodeConfiguration != nil {
		if isDotnetBundled(agentDef.CodeConfiguration) {
			return p.packageDotnetBundled(srcDir)
		}

		// Python bundled: validate that dependencies are installed in srcDir
		isPython := strings.HasPrefix(agentDef.CodeConfiguration.Runtime, "python_")
		if isPython && isBundled(agentDef.CodeConfiguration) {
			if err := validatePythonBundledDeps(srcDir); err != nil {
				return "", "", err
			}
		}
	}

	return zipSourceDir(ctx, srcDir)
}

// isBundled reports whether code deploy ships dependencies installed locally. The
// default is remote_build (matches promptCodeConfig and deployHostedCodeAgent defaults).
func isBundled(codeConfig *agent_yaml.CodeConfiguration) bool {
	return codeConfig.DependencyResolution != nil && *codeConfig.DependencyResolution == "bundled"
}

// isDotnetBundled reports whether code deploy packages `dotnet publish` output instead
// of the service directory, in which case .agentignore does not apply.
func isDotnetBundled(codeConfig *agent_yaml.CodeConfiguration) bool {
	return strings.HasPrefix(codeConfig.Runtime, "dotnet_") && isBundled(codeConfig)
}

// zipSourceDir creates a ZIP archive of srcDir honoring .agentignore, writes it to a
// temp file, and computes its SHA-256. It returns the temp file path and SHA-256 hex
// string.
func zipSourceDir(ctx context.Context, srcDir string) (string, string, error) {
	// Load .agentignore (or use defaults if no file exists)
	ignoreMatcher, err := newAgentIgnoreMatcher(ctx, srcDir)
	if err != nil {
		return "", "", exterrors.Dependency(
			exterrors.CodeInvalidFilePath,
			fmt.Sprintf("failed to load %s: %s", agentIgnoreFileName, err),
			"check that .agentignore is a valid file with gitignore syntax",
		)
	}

	// Create temp file and write ZIP directly to it while computing SHA-256
	tmpFile, err := os.CreateTemp("", "azd-code-deploy-*.zip")
	if err != nil {
		return "", "", fmt.Errorf("failed to create temp file for ZIP: %w", err)
	}
	tmpPath := tmpFile.Name()

	// Clean up on error
	success := false
	defer func() {
		if !success {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	multiWriter := io.MultiWriter(tmpFile, hasher)
	zipWriter := zip.NewWriter(multiWriter)

	err = walkCodePackageFiles(srcDir, ignoreMatcher, func(path, relPath string) error {
		// Add file to ZIP
		fileData, err := os.ReadFile(path) //nolint:gosec // path is constructed from filepath.WalkDir within the service directory
		if err != nil {
			return fmt.Errorf("failed to read %s: %w", relPath, err)
		}

		writer, err := zipWriter.Create(relPath)
		if err != nil {
			return fmt.Errorf("failed to create ZIP entry %s: %w", relPath, err)
		}

		if _, err := writer.Write(fileData); err != nil {
			return fmt.Errorf("failed to write ZIP entry %s: %w", relPath, err)
		}

		return nil
	})

	if err != nil {
		return "", "", fmt.Errorf("failed to walk source directory: %w", err)
	}

	if err := zipWriter.Close(); err != nil {
		return "", "", fmt.Errorf("failed to close ZIP: %w", err)
	}

	if err := tmpFile.Close(); err != nil {
		return "", "", fmt.Errorf("failed to close temp file: %w", err)
	}

	// Enforce maximum ZIP size (250 MB)
	const maxZipSize = 250 * 1024 * 1024
	fi, err := os.Stat(tmpPath)
	if err != nil {
		return "", "", fmt.Errorf("failed to stat ZIP file: %w", err)
	}
	if fi.Size() > maxZipSize {
		return "", "", fmt.Errorf(
			"code package too large: %d MB (max 250 MB). Reduce package size by excluding unnecessary files or using remote_build for dependency resolution",
			fi.Size()/(1024*1024),
		)
	}

	sha256Hex := hex.EncodeToString(hasher.Sum(nil))
	success = true

	return tmpPath, sha256Hex, nil
}

// packageDotnetBundled runs "dotnet publish" for the .NET project and creates a ZIP of the published output.
func (p *AgentServiceTargetProvider) packageDotnetBundled(srcDir string) (string, string, error) {
	// Find the .csproj file
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return "", "", fmt.Errorf("failed to read source directory: %w", err)
	}

	var csprojPath string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".csproj") {
			csprojPath = filepath.Join(srcDir, e.Name())
			break
		}
	}
	if csprojPath == "" {
		return "", "", fmt.Errorf("no .csproj file found in %s; required for dotnet bundled packaging", srcDir)
	}

	// Create temp directory for publish output
	publishDir, err := os.MkdirTemp("", "azd-dotnet-publish-*")
	if err != nil {
		return "", "", fmt.Errorf("failed to create temp dir for dotnet publish: %w", err)
	}
	defer os.RemoveAll(publishDir)

	// Run dotnet publish targeting linux (hosted agents run on linux)
	_, _ = fmt.Fprintf(os.Stderr, "Running 'dotnet publish' for bundled packaging...\n")
	cmd := exec.Command("dotnet", "publish", csprojPath, //nolint:gosec // csprojPath is derived from user's project directory
		"-c", "Release",
		"-r", "linux-x64",
		"--self-contained", "false",
		"-o", publishDir,
	)
	cmd.Dir = srcDir
	var publishOutput bytes.Buffer
	cmd.Stdout = io.MultiWriter(os.Stderr, &publishOutput)
	cmd.Stderr = io.MultiWriter(os.Stderr, &publishOutput)
	if err := cmd.Run(); err != nil {
		return "", "", fmt.Errorf("dotnet publish failed: %w\nOutput:\n%s", err, publishOutput.String())
	}

	// ZIP the publish output
	tmpFile, err := os.CreateTemp("", "azd-code-deploy-*.zip")
	if err != nil {
		return "", "", fmt.Errorf("failed to create temp file for ZIP: %w", err)
	}
	tmpPath := tmpFile.Name()

	success := false
	defer func() {
		if !success {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	multiWriter := io.MultiWriter(tmpFile, hasher)
	zipWriter := zip.NewWriter(multiWriter)

	err = filepath.WalkDir(publishDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		relPath, relErr := filepath.Rel(publishDir, path)
		if relErr != nil {
			return relErr
		}

		if relPath == "." {
			return nil
		}

		relPath = filepath.ToSlash(relPath)

		if d.IsDir() {
			return nil
		}

		fileData, readErr := os.ReadFile(path) //nolint:gosec // path from WalkDir within temp publish dir
		if readErr != nil {
			return fmt.Errorf("failed to read %s: %w", relPath, readErr)
		}

		w, createErr := zipWriter.Create(relPath)
		if createErr != nil {
			return fmt.Errorf("failed to create ZIP entry %s: %w", relPath, createErr)
		}

		if _, writeErr := w.Write(fileData); writeErr != nil {
			return fmt.Errorf("failed to write ZIP entry %s: %w", relPath, writeErr)
		}

		return nil
	})

	if err != nil {
		return "", "", fmt.Errorf("failed to walk publish directory: %w", err)
	}

	if err := zipWriter.Close(); err != nil {
		return "", "", fmt.Errorf("failed to close ZIP: %w", err)
	}

	if err := tmpFile.Close(); err != nil {
		return "", "", fmt.Errorf("failed to close temp file: %w", err)
	}

	// Enforce maximum ZIP size (250 MB) — same limit as packageCodeDeploy
	const maxZipSizeBundled = 250 * 1024 * 1024
	if fi, statErr := os.Stat(tmpPath); statErr == nil && fi.Size() > maxZipSizeBundled {
		return "", "", fmt.Errorf(
			"bundled package too large: %d MB (max 250 MB). Consider using remote_build for dependency resolution",
			fi.Size()/(1024*1024),
		)
	}

	sha256Hex := hex.EncodeToString(hasher.Sum(nil))
	success = true

	return tmpPath, sha256Hex, nil
}

// validatePythonBundledDeps checks that a Python project in bundled mode has
// installed dependencies in the source directory. It looks for .dist-info
// directories which are always created by pip install --target.
// Only returns an error if requirements.txt exists AND has content AND no
// .dist-info directories are found — this avoids false positives.
func validatePythonBundledDeps(srcDir string) error {
	// Check if requirements.txt exists and has non-empty content
	reqPath := filepath.Join(srcDir, "requirements.txt")
	data, err := os.ReadFile(reqPath) //nolint:gosec // path from internal state
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// No requirements.txt — nothing to validate
			return nil
		}
		return exterrors.Dependency(
			exterrors.CodeInvalidFilePath,
			fmt.Sprintf("failed to read requirements.txt: %s", err),
			"check file permissions for "+reqPath,
		)
	}

	// Check if requirements.txt has any non-comment, non-empty lines
	hasRequirements := false
	for line := range strings.SplitSeq(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			hasRequirements = true
			break
		}
	}
	if !hasRequirements {
		return nil
	}

	// Look for any *.dist-info directory in srcDir (top-level only, which is
	// where pip install --target . places them). Also check one level deep
	// for common patterns like vendor/ or lib/.
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return exterrors.Dependency(
			exterrors.CodeInvalidFilePath,
			fmt.Sprintf("failed to read source directory: %s", err),
			"check that the source directory exists and is readable: "+srcDir,
		)
	}

	for _, e := range entries {
		if e.IsDir() && strings.HasSuffix(e.Name(), ".dist-info") {
			// Found at least one installed package — pass
			return nil
		}
	}

	// Check one level of subdirectories for .dist-info (e.g., vendor/, lib/)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		subEntries, err := os.ReadDir(filepath.Join(srcDir, e.Name()))
		if err != nil {
			continue
		}
		for _, se := range subEntries {
			if se.IsDir() && strings.HasSuffix(se.Name(), ".dist-info") {
				return nil
			}
		}
	}

	return exterrors.Dependency(
		exterrors.CodeBundledDepsNotFound,
		"bundled mode is configured but no installed packages were found in the source directory. "+
			"Dependencies must be installed locally before deploying",
		"run: pip install -r requirements.txt -t \""+srcDir+"\""+
			" --platform manylinux_2_17_x86_64 --platform linux_x86_64 --platform any"+
			" --implementation cp --only-binary=:all:",
	)
}

// deployHostedCodeAgent deploys a code-based hosted agent via multipart ZIP upload.
func (p *AgentServiceTargetProvider) deployHostedCodeAgent(
	ctx context.Context,
	serviceConfig *azdext.ServiceConfig,
	serviceContext *azdext.ServiceContext,
	progress azdext.ProgressReporter,
	agentDef agent_yaml.ContainerAgent,
	azdEnv map[string]string,
) (*deployResult, error) {
	progress("Deploying hosted agent (code deploy)")

	// Validate that AZURE_LOCATION is set (region validation is handled server-side;
	// code deploy is supported in all hosted-agent regions).
	if strings.TrimSpace(p.dependencyEnvValue("AZURE_LOCATION")) == "" {
		return nil, exterrors.Dependency(
			exterrors.CodeAgentCreateFailed,
			"AZURE_LOCATION is not set; the Foundry project region is required for code deploy",
			"run 'azd provision' or 'azd ai agent init' to set the project location",
		)
	}

	// Find the ZIP artifact from Package phase
	var zipPath, sha256Hex string
	for _, artifact := range serviceContext.Package {
		if artifact.Metadata != nil && artifact.Metadata["type"] == "code-zip" {
			zipPath = artifact.Location
			sha256Hex = artifact.Metadata["sha256"]
			break
		}
	}
	if zipPath == "" {
		return nil, exterrors.Dependency(
			exterrors.CodeMissingCodeZipArtifact,
			"code ZIP artifact not found: no code-zip artifact was found in service package artifacts",
			"run 'azd package' to produce the code ZIP artifact",
		)
	}

	progress("Loading code package artifact")
	zipData, err := os.ReadFile(zipPath) //nolint:gosec // zipPath comes from the artifact location set during packaging
	if err != nil {
		return nil, fmt.Errorf("failed to read ZIP artifact: %w", err)
	}
	// Clean up temp file
	defer os.Remove(zipPath)

	progress("Preparing code agent configuration")
	prep, err := p.prepareDeploy(serviceConfig, agentDef, azdEnv, nil)
	if err != nil {
		return nil, err
	}

	if agentDef.CodeConfiguration != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Runtime: %s\n", agentDef.CodeConfiguration.Runtime)
		cmdPrefix := agent_yaml.RuntimeCmdPrefix(agentDef.CodeConfiguration.Runtime)
		_, _ = fmt.Fprintf(os.Stderr, "Entry Point: [\"%s\", \"%s\"]\n", cmdPrefix, agentDef.CodeConfiguration.EntryPoint)
		depRes := "remote_build"
		if agentDef.CodeConfiguration.DependencyResolution != nil {
			depRes = *agentDef.CodeConfiguration.DependencyResolution
		}
		_, _ = fmt.Fprintf(os.Stderr, "Packaging: %s\n", depRes)
	}

	// Display agent information
	p.displayAgentInfo(prep.request)

	// Build the metadata for multipart upload
	versionRequest := &agent_api.CreateAgentVersionRequest{
		Description:       prep.request.Description,
		Metadata:          prep.request.Metadata,
		Definition:        prep.request.Definition,
		DigitalWorkerType: prep.request.DigitalWorkerType,
	}

	// Create agent client
	agentClient := agent_api.NewAgentClient(
		prep.projectEndpoint,
		p.credential,
	)

	// Check if agent already exists (GET /agents/{name})
	progress("Checking existing agent")
	localProfile := ResolveActivityProfile(agentDef)
	if versionRequest.DigitalWorkerType == agent_api.DigitalWorkerTypeM365 {
		localProfile = ActivityProfile{IsActivity: true, UseCase: ActivityUseCaseDigitalWorker}
	}
	existingAgent, getErr := agentClient.GetAgent(
		ctx,
		agentDef.Name,
		agent_api.AgentEndpointAPIVersion,
		localProfile.IsActivity,
	)
	var agentResp *agent_api.AgentObject

	if getErr != nil {
		// Only fall back to create on 404; classify every other service response.
		if respErr, ok := errors.AsType[*azcore.ResponseError](getErr); !ok || respErr.StatusCode != http.StatusNotFound {
			return nil, exterrors.ServiceFromAzure(getErr, exterrors.OpGetAgent)
		}
		// Agent doesn't exist — create
		progress("Creating new agent from code package")
		_, _ = fmt.Fprintf(os.Stderr, "Creating new agent: %s\n", agentDef.Name)
		endUpload := phasetelemetry.Start(ctx, phasetelemetry.ArtifactUpload)
		defer endUpload()
		agentResp, err = agentClient.CreateAgentFromZip(
			ctx, agentDef.Name, versionRequest, zipData, sha256Hex, agent_api.AgentEndpointAPIVersion,
		)
		endUpload()
		if err != nil {
			return nil, hostedAgentCreateError(err, serviceConfig.Name, prep.request, azdEnv["AZURE_AI_PROJECT_ID"])
		}
	} else {
		if localProfile.IsActivity {
			if _, err := ResolveDeployedActivityProfile(localProfile, existingAgent.DigitalWorkerType); err != nil {
				return nil, exterrors.Validation(
					exterrors.CodeInvalidServiceConfig,
					err.Error(),
					"delete and recreate the agent so its immutable digital_worker_type matches "+
						"activity.digitalWorkerType",
				)
			}
		}
		// Agent exists — update
		progress("Updating existing agent from code package")
		writeExistingAgentVersionWarning(agentDef.Name)
		updateVersionRequest := *versionRequest
		updateVersionRequest.DigitalWorkerType = ""
		endUpload := phasetelemetry.Start(ctx, phasetelemetry.ArtifactUpload)
		defer endUpload()
		agentResp, err = agentClient.UpdateAgentFromZip(
			ctx, agentDef.Name, &updateVersionRequest, zipData, sha256Hex, agent_api.AgentEndpointAPIVersion,
		)
		endUpload()
		if err != nil {
			return nil, hostedAgentCreateError(err, serviceConfig.Name, prep.request, azdEnv["AZURE_AI_PROJECT_ID"])
		}
	}

	return &deployResult{
		agentVersion: &agentResp.Versions.Latest,
		agentName:    agentDef.Name,
		protocols:    prep.protocols,
		request:      prep.request,
	}, nil
}

// deployArtifacts constructs the artifacts list for deployment results.
// It produces one endpoint artifact per displayable protocol.
func (p *AgentServiceTargetProvider) deployArtifacts(
	agentName string,
	agentVersion string,
	projectResourceID string,
	projectEndpoint string,
	activityProfile ActivityProfile,
	protocols []agent_yaml.ProtocolVersionRecord,
) []*azdext.Artifact {
	artifacts := []*azdext.Artifact{}

	// Add playground URL only for non-Activity agents.
	if !activityProfile.IsActivity && projectResourceID != "" {
		playgroundUrl, err := AgentPlaygroundURL(projectResourceID, agentName, agentVersion)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "failed to generate agent playground link")
		} else if playgroundUrl != "" {
			artifacts = append(artifacts, &azdext.Artifact{
				Kind:         azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
				Location:     playgroundUrl,
				LocationKind: azdext.LocationKind_LOCATION_KIND_REMOTE,
				Metadata: map[string]string{
					"label": "Agent playground (portal)",
				},
			})
		}
	}

	// Add agent endpoint(s) — one per displayable protocol
	if projectEndpoint != "" {
		endpoints := agentInvocationEndpoints(projectEndpoint, agentName, protocols)
		for _, ep := range endpoints {
			artifacts = append(artifacts, &azdext.Artifact{
				Kind:         azdext.ArtifactKind_ARTIFACT_KIND_ENDPOINT,
				Location:     ep.URL,
				LocationKind: azdext.LocationKind_LOCATION_KIND_REMOTE,
				Metadata: map[string]string{
					"agentName":    agentName,
					"agentVersion": agentVersion,
					"label":        fmt.Sprintf("Agent endpoint (%s)", ep.Protocol),
					"clickable":    "false",
				},
			})
		}

		// Attach the informational note to the last endpoint only, to avoid repetition.
		if len(endpoints) > 0 {
			last := artifacts[len(artifacts)-1]
			note := "For information on invoking the agent, see " + output.WithLinkFormat(
				"https://aka.ms/azd-agents-invoke")
			if !p.projectDeclaresEvaluationService() {
				note += "\n\nInstall the evaluations extension with " +
					output.WithHighLightFormat("azd extension install azure.ai.evaluations") +
					".\nSet up an evaluation suite to measure quality and impact with " +
					output.WithHighLightFormat("azd ai eval init")
			}
			last.Metadata["note"] = note
		}
	}

	return artifacts
}

func (p *AgentServiceTargetProvider) projectDeclaresEvaluationService() bool {
	for service := range maps.Values(p.projectServices) {
		if service.GetHost() == evaluationServiceHost {
			return true
		}
	}
	return false
}

// augmentDeployNote enriches the last endpoint artifact's note with a
// context-aware "Next:" block resolved from the provided state.
//
// Collision rule with the static aka.ms link emitted by deployArtifacts:
//
//   - When the resolved block contains a "see <relPath>/README.md"
//     suggestion (i.e. a local README exists at the service path), the
//     aka.ms paragraph is replaced — the block points at the more-detailed
//     local doc. Independent guidance in subsequent paragraphs is retained.
//   - Otherwise the aka.ms line is preserved and the "Next:" block is
//     appended below, separated by a single blank line — aka.ms remains
//     the fallback doc pointer when no local README is present. The block
//     returned by FormatNextForNote already starts with a newline, so the
//     append joins with a single "\n" to avoid a double blank line.
//
// The function is a no-op when state is nil, no artifact carries a note,
// or the resolver returns no suggestions; this keeps the deploy path
// resilient to partial state (e.g. project metadata unavailable) without
// silencing the original static guidance.
func augmentDeployNote(state *nextstep.State, artifacts []*azdext.Artifact, projectRoot, configDir string) {
	if state == nil {
		return
	}

	target := lastNoteArtifact(artifacts)
	if target == nil {
		return
	}

	cachedPayload := func(serviceName string) string {
		if configDir == "" || serviceName == "" {
			return ""
		}
		spec, err := nextstep.ReadCachedOpenAPISpec(configDir, serviceName, "local")
		if err != nil {
			return ""
		}
		return nextstep.ExtractInvokeExample(spec)
	}

	readmeExists := func(relativePath string) bool {
		if projectRoot == "" {
			return false
		}
		// Only consider the canonical casing — ResolveAfterDeploy emits
		// "see <relPath>/README.md" verbatim. Accepting other casings here
		// would yield a broken pointer on case-sensitive filesystems and,
		// because suggestionsIncludeReadme triggers the replace branch,
		// would silently discard the working aka.ms fallback.
		readmePath, err := paths.JoinAllowRoot(projectRoot, relativePath, "README.md")
		if err != nil {
			return false
		}
		_, err = os.Stat(readmePath)
		return err == nil
	}

	suggestions := nextstep.ResolveAfterDeploy(state, cachedPayload, readmeExists)
	if len(suggestions) == 0 {
		return
	}

	block := nextstep.FormatNextForNote(suggestions)
	if block == "" {
		return
	}

	if suggestionsIncludeReadme(suggestions) {
		_, additional, _ := strings.Cut(target.Metadata["note"], "\n\n")
		target.Metadata["note"] = block
		if additional != "" {
			target.Metadata["note"] += "\n\n" + additional
		}
		return
	}
	existing := target.Metadata["note"]
	if existing == "" {
		target.Metadata["note"] = block
		return
	}
	// FormatNextForNote prefixes block with its own leading newline, so a
	// single "\n" here yields exactly one blank line between the preserved
	// aka.ms note and the "Next:" header.
	target.Metadata["note"] = existing + "\n" + block
}

// lastNoteArtifact returns the last artifact in the slice whose
// Metadata["note"] is non-empty, or nil when none of the artifacts
// carry a note. deployArtifacts attaches its informational note to the
// final endpoint artifact only; scanning from the end keeps this in
// sync should the convention shift to multi-note artifacts in future.
func lastNoteArtifact(artifacts []*azdext.Artifact) *azdext.Artifact {
	for _, a := range slices.Backward(artifacts) {
		if a == nil || a.Metadata == nil {
			continue
		}
		if a.Metadata["note"] != "" {
			return a
		}
	}
	return nil
}

// suggestionsIncludeReadme reports whether any suggestion is a local-README
// pointer (ResolveAfterDeploy emits these as "see <relPath>/README.md").
// Used by augmentDeployNote to decide whether to replace or append to the
// existing static aka.ms note.
func suggestionsIncludeReadme(suggestions []nextstep.Suggestion) bool {
	for _, s := range suggestions {
		if strings.HasPrefix(s.Command, "see ") && strings.HasSuffix(s.Command, "README.md") {
			return true
		}
	}
	return false
}

// filterServicesByName narrows the assembled state's service slice to a
// single entry by name. Used by the deploy hook so the rendered "Next:"
// block reflects only the service whose artifact note is being augmented,
// not every agent service in the project.
func filterServicesByName(services []nextstep.ServiceState, name string) []nextstep.ServiceState {
	if name == "" {
		return services
	}
	for i := range services {
		if services[i].Name == name {
			return services[i : i+1]
		}
	}
	return nil
}

// protocolEndpointInfo holds a displayable protocol label and its invocation URL.
type protocolEndpointInfo struct {
	Protocol string
	URL      string
}

// displayableProtocolFor returns the displayable protocol entry matching the given
// protocol string, or nil if the protocol does not produce a user-visible endpoint.
func displayableProtocolFor(protocol string) *displayableProtocolEntry {
	for i, dp := range displayableProtocols {
		if agent_api.AgentProtocol(protocol) == dp.Protocol {
			return &displayableProtocols[i]
		}
	}
	return nil
}

// agentInvocationEndpoints builds the list of displayable invocation endpoints
// from the agent's protocols.
func agentInvocationEndpoints(
	projectEndpoint string,
	agentName string,
	protocols []agent_yaml.ProtocolVersionRecord,
) []protocolEndpointInfo {
	projectEndpoint = strings.TrimRight(projectEndpoint, "/")
	var endpoints []protocolEndpointInfo
	for _, p := range protocols {
		dp := displayableProtocolFor(p.Protocol)
		if dp == nil {
			continue
		}

		var endpointURL string
		if dp.BuildURL != nil {
			endpointURL = dp.BuildURL(projectEndpoint, agentName)
			if endpointURL == "" {
				// A protocol builder may decline to produce a URL when its inputs
				// cannot yield a callable endpoint (e.g. a malformed projectEndpoint
				// that fails to parse, for invocations_ws). Skip rather than
				// registering a broken URL.
				continue
			}
		} else {
			endpointURL = fmt.Sprintf(
				"%s/agents/%s/endpoint/protocols/%s", projectEndpoint, agentName, dp.URLPath,
			)
			if !strings.HasPrefix(dp.URLPath, "openai/") {
				endpointURL += fmt.Sprintf("?api-version=%s", agent_api.AgentEndpointAPIVersion)
			}
		}

		endpoints = append(endpoints, protocolEndpointInfo{
			Protocol: p.Protocol,
			URL:      endpointURL,
		})
	}
	return endpoints
}

// AgentPlaygroundURL constructs a URL to the agent playground in the Foundry portal.
// It parses the ARM resource ID to extract subscription, resource group, account, and project info.
func AgentPlaygroundURL(projectResourceID, agentName, agentVersion string) (string, error) {
	resourceId, err := arm.ParseResourceID(projectResourceID)
	if err != nil {
		return "", fmt.Errorf("failed to parse project resource ID: %w", err)
	}

	// Encode subscription ID as base64 without padding for URL
	subscriptionId := resourceId.SubscriptionID
	encodedSubscriptionId, err := encodeSubscriptionID(subscriptionId)
	if err != nil {
		return "", fmt.Errorf("failed to encode subscription ID: %w", err)
	}

	resourceGroup := resourceId.ResourceGroupName

	// Validate that the resource ID represents a Foundry project (has a parent account).
	// Account-level IDs (no /projects/ child) would produce malformed playground URLs.
	// For project-level IDs, Parent.Name is the account; for account-level IDs,
	// Parent.Name is the resource group — we distinguish by checking ResourceType.
	if resourceId.Parent == nil ||
		!strings.Contains(string(resourceId.ResourceType.Type), "/") {
		return "", fmt.Errorf(
			"resource ID does not represent a Foundry project (missing parent account): %s",
			projectResourceID,
		)
	}

	accountName := resourceId.Parent.Name
	projectName := resourceId.Name

	url := fmt.Sprintf(
		"https://ai.azure.com/nextgen/r/%s,%s,,%s,%s/build/agents/%s/build?version=%s",
		encodedSubscriptionId, resourceGroup, accountName, projectName,
		agentName, agentVersion,
	)
	return url, nil
}

const agentDeploymentPollTimeout = 8 * time.Minute

type agentVersionStatusReader interface {
	GetAgentVersion(context.Context, string, string, string, bool) (*agent_api.AgentVersionObject, error)
}

// waitForAgentActive polls the agent version until it reaches a confirmed terminal state.
// It requires 2 consecutive polls with the same terminal status ("active" or "failed") to confirm,
// avoiding transient service-side flickers. Returns the final AgentVersionObject or an error.
func (p *AgentServiceTargetProvider) waitForAgentActive(
	ctx context.Context,
	agentClient agentVersionStatusReader,
	serviceName string,
	agentName string,
	version string,
	pollInterval time.Duration,
	pollTimeout time.Duration,
	enableMemorySnapshot *bool,
	progress azdext.ProgressReporter,
) (*agent_api.AgentVersionObject, error) {
	defer phasetelemetry.Start(ctx, phasetelemetry.AgentActivationWait)()

	const confirmCount = 2 // consecutive times a terminal status must be seen

	deadline := time.Now().Add(pollTimeout)
	maxAttempts := int(pollTimeout / pollInterval)
	attempt := 0
	progress("Waiting for agent to become active")

	var consecutiveActive int
	var consecutiveFailed int
	var lastVersion *agent_api.AgentVersionObject
	var lastPollErr error

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("deployment cancelled: %w", ctx.Err())
		case <-time.After(pollInterval):
		}

		attempt++
		progress(fmt.Sprintf("Polling agent status (%d/%d)", attempt, maxAttempts))

		versionResp, err := agentClient.GetAgentVersion(ctx, agentName, version, agent_api.AgentEndpointAPIVersion, false)
		if err != nil {
			lastPollErr = err
			_, _ = fmt.Fprintf(os.Stderr, "  Warning: poll failed: %s\n", err)
			// Reset counters on error — don't count transient failures
			consecutiveActive = 0
			consecutiveFailed = 0
			continue
		}
		lastPollErr = nil
		lastVersion = versionResp

		switch versionResp.Status {
		case "active":
			consecutiveActive++
			consecutiveFailed = 0
			if consecutiveActive >= confirmCount {
				_, _ = fmt.Fprintf(os.Stderr, "Agent version %s is active!\n", version)
				return versionResp, nil
			}
			_, _ = fmt.Fprintf(os.Stderr, "  Status: active (confirming...)\n")
		case "failed":
			consecutiveFailed++
			consecutiveActive = 0
			if consecutiveFailed >= confirmCount {
				return nil, agentDeploymentFailedError(versionResp, serviceName)
			}
			_, _ = fmt.Fprintf(os.Stderr, "  Status: failed (confirming...)\n")
		default:
			consecutiveActive = 0
			consecutiveFailed = 0
			_, _ = fmt.Fprintf(os.Stderr, "  Status: %s...\n", versionResp.Status)
		}
	}

	phasetelemetry.Timeout(ctx)
	if lastPollErr != nil && (enableMemorySnapshot == nil || !*enableMemorySnapshot) {
		return nil, exterrors.ServiceFromAzure(lastPollErr, exterrors.OpCreateAgent)
	}
	return nil, agentDeploymentTimeoutError(lastVersion, serviceName, lastPollErr)
}

func agentDeploymentErrorWithVersion(err error, projectResourceID, agentName, version string) error {
	inspectionSuggestion := fmt.Sprintf("inspect agent %q version %q in the Foundry portal", agentName, version)
	if inspectionURL, linkErr := AgentPlaygroundURL(projectResourceID, agentName, version); linkErr == nil {
		inspectionSuggestion += ": " + inspectionURL
	}
	serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
	if !ok {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%w; %s", err, inspectionSuggestion)
		}
		return err
	}
	if serviceErr.ErrorCode == exterrors.OpCreateAgent+".timeout" {
		serviceErr.Message = fmt.Sprintf("agent %q version %q: %s", agentName, version, serviceErr.Message)
	}
	if serviceErr.Suggestion == "" || serviceErr.Suggestion == "inspect the attempted agent version in the Foundry portal" {
		serviceErr.Suggestion = inspectionSuggestion
	} else {
		serviceErr.Suggestion += "; " + inspectionSuggestion
	}
	return serviceErr
}

func agentDeploymentTimeoutError(
	lastVersion *agent_api.AgentVersionObject, serviceName string, lastPollErr error,
) error {
	lastStatus := "unknown"
	if lastVersion != nil {
		lastStatus = lastVersion.Status
	}
	message := fmt.Sprintf("azd stopped waiting for agent activation (last status: %s); "+
		"this does not mean the deployment failed. The final deployment outcome is unknown, "+
		"and provisioning may still be running in Azure. Check this version's status "+
		"before deploying again; another deploy creates a new version", lastStatus)
	if lastPollErr != nil {
		message += fmt.Sprintf("; last status check failed: %s", lastPollErr)
	}
	return exterrors.Service(
		exterrors.OpCreateAgent,
		"timeout",
		message,
		serviceName,
		"inspect the attempted agent version in the Foundry portal",
	)
}

func agentDeploymentFailedError(versionResp *agent_api.AgentVersionObject, serviceName string) error {
	code := "failed"
	errMsg := "agent deployment failed"
	suggestion := "inspect the attempted agent version in the Foundry portal"
	if versionResp.Error != nil {
		code = versionResp.Error.Code
		errMsg = fmt.Sprintf("agent deployment failed: [%s] %s", code, versionResp.Error.Message)
		if code == "SnapshotCreationError" && versionResp.Error.Target != "" {
			errMsg += fmt.Sprintf(" (stage: %s)", versionResp.Error.Target)
		}
		if code == "SnapshotCreationError" {
			suggestion = "inspect the attempted agent version in the Foundry portal; " +
				"check agent logs for snapshot hook diagnostics and verify your hosting library supports memory snapshots"
		}
		if remediation, ok := nextstep.RemediationForUserErrorCode(nextstep.UserErrorCode(code)); ok {
			suggestion = fmt.Sprintf("run `%s` to %s", remediation.Command, remediation.Description)
		}
	}
	if versionResp.RequestID != "" {
		errMsg += fmt.Sprintf(" (request-id: %s)", versionResp.RequestID)
	}

	return exterrors.Service(exterrors.OpCreateAgent, code, errMsg, serviceName, suggestion)
}

var hostedAgentRetryServiceNamePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_. -]*$`)

func hostedAgentCreateError(
	err error,
	serviceName string,
	request *agent_api.CreateAgentRequest,
	projectResourceID ...string,
) error {
	var projID string
	if len(projectResourceID) > 0 {
		projID = projectResourceID[0]
	}
	if policyErr, ok := TryClassifyRuntimePolicyError(err, serviceName, projID); ok {
		return policyErr
	}

	converted := exterrors.ServiceFromAzure(err, exterrors.OpCreateAgent)
	responseErr, ok := errors.AsType[*azcore.ResponseError](err)
	if !ok || responseErr.StatusCode != http.StatusBadRequest || responseErr.RawResponse == nil || request == nil {
		return converted
	}
	definition, ok := request.Definition.(agent_api.HostedAgentDefinition)
	if !ok {
		return converted
	}

	body, readErr := runtime.Payload(responseErr.RawResponse)
	if readErr != nil {
		return converted
	}
	type validationDetail struct {
		Message string `json:"message"`
		Param   string `json:"param"`
	}
	var payload struct {
		Error struct {
			validationDetail
			Details []validationDetail `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return converted
	}
	details := payload.Error.Details
	if len(details) == 0 {
		details = []validationDetail{payload.Error.validationDetail}
	}

	messages := make([]string, 0, len(details))
	for _, detail := range details {
		message := strings.TrimSpace(detail.Message)
		// Pair validation is reported on the definition, rather than on an individual resource field.
		if message == "" || !isHostedResourceValidation(detail.Param, message) {
			return converted
		}
		if !slices.Contains(messages, message) {
			messages = append(messages, message)
		}
	}

	serviceErr, ok := errors.AsType[*azdext.ServiceError](converted)
	if !ok {
		return converted
	}
	serviceResponse := fmt.Sprintf("Service response: HTTP %d", serviceErr.StatusCode)
	if responseErr.ErrorCode != "" {
		serviceResponse += fmt.Sprintf(" (%s)", serviceErr.ErrorCode)
	}
	serviceErr.Message = fmt.Sprintf(
		"Foundry rejected the resource configuration for service %q (CPU=%q, memory=%q).\n%s\n"+
			"%s.",
		serviceName, definition.CPU, definition.Memory, strings.Join(messages, "\n"), serviceResponse,
	)
	requestID := responseErr.RawResponse.Header.Get("x-request-id")
	if requestID == "" {
		requestID = responseErr.RawResponse.Header.Get("x-ms-request-id")
	}
	if requestID == "" {
		requestID = responseErr.RawResponse.Header.Get("apim-request-id")
	}
	for part := range strings.SplitSeq(requestID, ",") {
		if id := strings.TrimSpace(part); id != "" {
			serviceErr.Message += fmt.Sprintf("\nRequest ID: %s", id)
			break
		}
	}
	retry := "retry deployment, passing this service's name as a shell-escaped argument to azd deploy."
	if hostedAgentRetryServiceNamePattern.MatchString(serviceName) {
		retry = "retry " + shellcmd.Render("azd", "deploy", serviceName).Inline("") + "."
	}
	serviceErr.Suggestion = fmt.Sprintf(
		"Update container.resources.cpu and container.resources.memory for service %q in azure.yaml "+
			"(or its $ref file) to a supported pair, then %s",
		serviceName, retry,
	)
	return serviceErr
}

func isHostedResourceValidation(param, message string) bool {
	switch strings.ToLower(strings.Trim(param, "/")) {
	case "cpu", "memory", "definition.cpu", "definition.memory", "definition/cpu", "definition/memory":
		return true
	case "", "definition":
		message = strings.ToLower(message)
		return strings.HasPrefix(message, "cpu must ") ||
			strings.HasPrefix(message, "memory must ") ||
			strings.HasPrefix(message, "cpu and memory must ")
	default:
		return false
	}
}

// createAgent creates a new version of the agent using the API
func (p *AgentServiceTargetProvider) createAgent(
	ctx context.Context,
	serviceName string,
	request *agent_api.CreateAgentRequest,
	azdEnv map[string]string,
) (*agent_api.AgentVersionObject, error) {
	defer phasetelemetry.Start(ctx, phasetelemetry.AgentCreateOrUpdate)()

	// Create agent client
	projectEndpoint, err := validateDeployProjectEndpoint(azdEnv["FOUNDRY_PROJECT_ENDPOINT"])
	if err != nil {
		return nil, err
	}
	agentClient := agent_api.NewAgentClient(
		projectEndpoint,
		p.credential,
	)

	updatingExisting, err := reconcileCreateRequestWithDeployedDigitalWorkerType(
		ctx,
		agentClient,
		request,
		agent_api.AgentEndpointAPIVersion,
	)
	if err != nil {
		return nil, err
	}
	if updatingExisting {
		writeExistingAgentVersionWarning(request.Name)
	}

	// Extract CreateAgentVersionRequest from CreateAgentRequest
	versionRequest := &agent_api.CreateAgentVersionRequest{
		Description:       request.Description,
		Metadata:          request.Metadata,
		Definition:        request.Definition,
		DigitalWorkerType: request.DigitalWorkerType,
	}

	// Create agent version
	agentVersionResponse, err := agentClient.CreateAgentVersion(
		ctx, request.Name, versionRequest, agent_api.AgentEndpointAPIVersion,
	)
	if err != nil {
		return nil, hostedAgentCreateError(err, serviceName, request, azdEnv["AZURE_AI_PROJECT_ID"])
	}

	_, _ = fmt.Fprintf(os.Stderr, "Agent version '%s' created successfully!\n", agentVersionResponse.Name)

	return agentVersionResponse, nil
}

func reconcileCreateRequestWithDeployedDigitalWorkerType(
	ctx context.Context,
	agentClient *agent_api.AgentClient,
	request *agent_api.CreateAgentRequest,
	apiVersion string,
) (bool, error) {
	localProfile := activityProfileFromCreateRequest(request)
	existingAgent, getErr := agentClient.GetAgent(ctx, request.Name, apiVersion, localProfile.IsActivity)
	if getErr != nil {
		if respErr, ok := errors.AsType[*azcore.ResponseError](getErr); !ok ||
			respErr.StatusCode != http.StatusNotFound {
			return false, exterrors.ServiceFromAzure(getErr, exterrors.OpGetAgent)
		}
		return false, nil
	}

	if localProfile.IsActivity {
		if _, err := ResolveDeployedActivityProfile(localProfile, existingAgent.DigitalWorkerType); err != nil {
			return true, exterrors.Validation(
				exterrors.CodeInvalidServiceConfig,
				err.Error(),
				"delete and recreate the agent so its immutable digital_worker_type matches "+
					"activity.digitalWorkerType",
			)
		}
	}

	request.DigitalWorkerType = ""
	return true, nil
}

func activityProfileFromCreateRequest(request *agent_api.CreateAgentRequest) ActivityProfile {
	if request.DigitalWorkerType == agent_api.DigitalWorkerTypeM365 {
		return ActivityProfile{IsActivity: true, UseCase: ActivityUseCaseDigitalWorker}
	}
	if request.AgentEndpoint != nil &&
		slices.Contains(request.AgentEndpoint.Protocols, agent_api.AgentEndpointProtocolActivity) {
		return ActivityProfile{IsActivity: true, UseCase: ActivityUseCaseSimple}
	}
	return ActivityProfile{}
}

// displayAgentInfo displays information about the agent being deployed
func (p *AgentServiceTargetProvider) displayAgentInfo(request *agent_api.CreateAgentRequest) {
	description := "No description"
	if request.Description != nil {
		desc := *request.Description
		if len(desc) > 50 {
			description = desc[:50] + "..."
		} else {
			description = desc
		}
	}
	_, _ = fmt.Fprintf(os.Stderr, "Description: %s\n", description)

	// Display agent-specific information
	if hostedDef, ok := request.Definition.(agent_api.HostedAgentDefinition); ok {
		if hostedDef.ContainerConfiguration != nil && hostedDef.ContainerConfiguration.Image != "" {
			_, _ = fmt.Fprintf(os.Stderr, "Image: %s\n", hostedDef.ContainerConfiguration.Image)
		}
		_, _ = fmt.Fprintf(os.Stderr, "CPU: %s\n", hostedDef.CPU)
		_, _ = fmt.Fprintf(os.Stderr, "Memory: %s\n", hostedDef.Memory)
		_, _ = fmt.Fprintf(os.Stderr, "Protocol Versions: %+v\n", hostedDef.ProtocolVersions)
	}
	fmt.Fprintln(os.Stderr)
}

// registerAgentEnvironmentVariables registers agent information as azd environment variables.
// Per-protocol endpoint vars are set (e.g. AGENT_{KEY}_RESPONSES_ENDPOINT).
// The base agent endpoint (AGENT_{KEY}_ENDPOINT) is set to <projectEndpoint>/agents/<agentName>
// for session management.
func (p *AgentServiceTargetProvider) registerAgentEnvironmentVariables(
	ctx context.Context,
	azdEnv map[string]string,
	serviceConfig *azdext.ServiceConfig,
	agentVersionResponse *agent_api.AgentVersionObject,
	protocols []agent_yaml.ProtocolVersionRecord,
	activityBotName string,
	activityBotResourceGroup string,
	activityBotOwned bool,
	activityProfile ActivityProfile,
	activitySettings *ActivitySettings,
) error {
	defer phasetelemetry.Start(ctx, phasetelemetry.EndpointUpdate)()

	if agentVersionResponse.Name == "" {
		return fmt.Errorf("agent name is empty; cannot register environment variables")
	}
	if agentVersionResponse.Version == "" {
		return fmt.Errorf("agent version is empty; cannot register environment variables")
	}

	serviceKey := agentServiceKey(serviceConfig.Name)
	versionKey := fmt.Sprintf("AGENT_%s_VERSION", serviceKey)
	identityClientID := ""
	identityPrincipalID := ""
	if agentVersionResponse.InstanceIdentity != nil {
		identityClientID = strings.TrimSpace(agentVersionResponse.InstanceIdentity.ClientID)
		identityPrincipalID = strings.TrimSpace(agentVersionResponse.InstanceIdentity.PrincipalID)
	}
	protocolVersionKey := envkey.AgentProtocolEndpointsVersion(serviceConfig.Name)
	envVars := []azdext.SetEnvRequest{
		{EnvName: p.env.Name, Key: versionKey, Value: ""},
		{EnvName: p.env.Name, Key: protocolVersionKey, Value: ""},
		{EnvName: p.env.Name, Key: envkey.AgentPromptEndpointVersion(serviceConfig.Name), Value: ""},
		{EnvName: p.env.Name, Key: fmt.Sprintf("AGENT_%s_VOICE_TARGET_NAME", serviceKey), Value: ""},
		{EnvName: p.env.Name, Key: fmt.Sprintf("AGENT_%s_VOICE_TARGET_VERSION", serviceKey), Value: ""},
		{EnvName: p.env.Name, Key: fmt.Sprintf("AGENT_%s_NAME", serviceKey), Value: agentVersionResponse.Name},
		{EnvName: p.env.Name, Key: envkey.AgentInstanceIdentityClientID(serviceConfig.Name), Value: identityClientID},
		{EnvName: p.env.Name, Key: envkey.AgentInstanceIdentityPrincipalID(serviceConfig.Name), Value: identityPrincipalID},
	}

	// Set the base agent endpoint used for session management (not protocol-specific).
	baseEndpointKey := fmt.Sprintf("AGENT_%s_ENDPOINT", serviceKey)
	projectEndpoint := strings.TrimRight(azdEnv["FOUNDRY_PROJECT_ENDPOINT"], "/")
	envVars = append(envVars, azdext.SetEnvRequest{EnvName: p.env.Name, Key: baseEndpointKey, Value: fmt.Sprintf(
		"%s/agents/%s/versions/%s", projectEndpoint, agentVersionResponse.Name, agentVersionResponse.Version,
	)})

	endpoints := agentInvocationEndpoints(
		projectEndpoint,
		agentVersionResponse.Name,
		protocols,
	)
	endpointValues := make(map[agent_api.AgentProtocol]string, len(endpoints))
	for _, ep := range endpoints {
		endpointValues[agent_api.AgentProtocol(ep.Protocol)] = ep.URL
	}
	// Set every known protocol key on each deployment. Empty values clear
	// endpoints from a previous deployment when the protocol is removed.
	for _, dp := range displayableProtocols {
		key := fmt.Sprintf("AGENT_%s_%s_ENDPOINT", serviceKey, dp.EnvSuffix)
		envVars = append(envVars, azdext.SetEnvRequest{
			EnvName: p.env.Name,
			Key:     key,
			Value:   endpointValues[dp.Protocol],
		})
	}
	envVars = append(envVars,
		azdext.SetEnvRequest{
			EnvName: p.env.Name,
			Key:     envkey.AgentProjectEndpoint(serviceConfig.Name),
			Value:   projectEndpoint,
		},
		azdext.SetEnvRequest{
			EnvName: p.env.Name,
			Key:     versionKey,
			Value:   agentVersionResponse.Version,
		},
	)
	if activityBotName != "" {
		envVars = append(envVars,
			azdext.SetEnvRequest{
				EnvName: p.env.Name,
				Key:     envkey.AgentBotName(serviceConfig.Name),
				Value:   activityBotName,
			},
			azdext.SetEnvRequest{
				EnvName: p.env.Name,
				Key:     envkey.AgentBotResourceGroup(serviceConfig.Name),
				Value:   activityBotResourceGroup,
			},
			azdext.SetEnvRequest{
				EnvName: p.env.Name,
				Key:     envkey.AgentBotOwned(serviceConfig.Name),
				Value:   strconv.FormatBool(activityBotOwned),
			},
		)
	}
	if activityProfile.UseCase == ActivityUseCaseDigitalWorker {
		blueprint := agentVersionResponse.Blueprint
		if blueprint != nil && strings.TrimSpace(blueprint.ClientID) != "" {
			envVars = append(envVars, azdext.SetEnvRequest{
				EnvName: p.env.Name,
				Key:     envkey.AgentBlueprintClientID(serviceConfig.Name),
				Value:   blueprint.ClientID,
			})
		}
	}
	envVars = append(envVars, azdext.SetEnvRequest{
		EnvName: p.env.Name,
		Key:     protocolVersionKey,
		Value:   "1",
	})

	for i := range envVars {
		_, err := p.azdClient.Environment().SetValue(ctx, &envVars[i])
		if err != nil {
			return fmt.Errorf("failed to set environment variable %s: %w", envVars[i].Key, err)
		}
	}

	return nil
}

// resolveEnvironmentVariables expands legacy inline templates.
func (p *AgentServiceTargetProvider) resolveEnvironmentVariables(
	name string,
	value string,
	serviceEnvironment map[string]string,
	azdEnv map[string]string,
) string {
	resolved, err := ResolveAgentEnvironmentVariable(
		name,
		value,
		serviceEnvironment,
		func(varName string) string {
			return azdEnv[varName]
		},
	)
	if err != nil {
		// If resolution fails, return original value
		return value
	}
	return resolved
}

// ensureFoundryProject ensures the Foundry project resource ID is parsed and stored.
// Checks for AZURE_AI_PROJECT_ID environment variable.
func (p *AgentServiceTargetProvider) ensureFoundryProject(ctx context.Context) error {
	if p.foundryProject != nil {
		return nil
	}
	defer phasetelemetry.Start(ctx, phasetelemetry.ResourceLookup)()
	if err := p.ensureEnv(ctx); err != nil {
		return err
	}

	// Get all environment values
	resp, err := p.azdClient.Environment().GetValue(ctx, &azdext.GetEnvRequest{
		EnvName: p.env.Name,
		Key:     "AZURE_AI_PROJECT_ID",
	})
	if err != nil {
		return exterrors.Dependency(
			exterrors.CodeEnvironmentValuesFailed,
			fmt.Sprintf("failed to get AZURE_AI_PROJECT_ID: %s", err),
			"run 'azd env get-values' to verify environment state",
		)
	}

	// Check for Microsoft Foundry project resource ID (try both env var names)
	foundryResourceID := resp.Value
	if foundryResourceID == "" {
		return exterrors.Dependency(
			exterrors.CodeMissingAiProjectId,
			"Microsoft Foundry project ID is required: AZURE_AI_PROJECT_ID is not set",
			"run 'azd provision' or connect to an existing project via 'azd ai agent init --project-id <resource-id>'",
		)
	}

	// Parse the resource ID
	parsedResource, err := arm.ParseResourceID(foundryResourceID)
	if err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAiProjectId,
			fmt.Sprintf("failed to parse Microsoft Foundry project ID: %s", err),
			"verify the AZURE_AI_PROJECT_ID is a valid ARM resource ID",
		)
	}

	p.foundryProject = parsedResource
	return nil
}

// encodeSubscriptionID encodes a subscription ID GUID as base64 without padding
func encodeSubscriptionID(subscriptionID string) (string, error) {
	guid, err := uuid.Parse(subscriptionID)
	if err != nil {
		return "", fmt.Errorf("invalid subscription ID format: %w", err)
	}

	// Convert GUID to bytes (MarshalBinary never returns an error for uuid.UUID)
	guidBytes, _ := guid.MarshalBinary()

	// Encode as base64 and remove padding
	encoded := base64.URLEncoding.EncodeToString(guidBytes)
	return strings.TrimRight(encoded, "="), nil
}

// applyAgentMetadata sets the enableVnextExperience metadata on the request.
// The "enableVnextExperience" key is a server-side API contract.
func applyAgentMetadata(request *agent_api.CreateAgentRequest) {
	if request.Metadata == nil {
		request.Metadata = make(map[string]string)
	}
	request.Metadata["enableVnextExperience"] = "true"
}

// warnDeprecatedScaleSettings prints a user-visible warning if the raw service config
// contains a container.scale section, which is no longer supported.
func warnDeprecatedScaleSettings(config *structpb.Struct) {
	if config == nil {
		return
	}
	containerVal, ok := config.Fields["container"]
	if !ok || containerVal.GetStructValue() == nil {
		return
	}
	if _, hasScale := containerVal.GetStructValue().Fields["scale"]; hasScale {
		fmt.Printf("%s\n", output.WithWarningFormat(
			"WARNING: container.scale settings (minReplicas/maxReplicas) are no longer supported and will be ignored. "+
				"Remove the container.scale section from your azure.yaml service configuration.",
		))
	}
}
