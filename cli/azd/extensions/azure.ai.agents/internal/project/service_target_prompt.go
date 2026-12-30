// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"azure.ai.projects/synthesis"
	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/phasetelemetry"
	"azureaiagent/internal/pkg/agents/agent_api"
	"azureaiagent/internal/pkg/agents/agent_yaml"
	"azureaiagent/internal/pkg/envkey"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

// ServiceIsPromptAgent reports whether the service config describes a prompt
// (kind=prompt) agent.
//
// The definition is carried inline on the service entry, so `kind` names the
// flavor directly. A `$ref:` include is merged onto the entry by
// resolveServiceConfig before this runs, so a definition that lives in its own
// file is classified the same way.
func ServiceIsPromptAgent(serviceConfig *azdext.ServiceConfig) bool {
	if serviceConfig == nil {
		return false
	}
	if kind := structKind(serviceConfig.GetAdditionalProperties()); kind != "" {
		return strings.EqualFold(kind, string(agent_yaml.AgentKindPrompt))
	}
	return false
}

// isPromptAgentService reports whether the provider's current service is a
// prompt agent.
func (p *AgentServiceTargetProvider) isPromptAgentService() bool {
	return ServiceIsPromptAgent(p.serviceConfig)
}

// promptAgentSettings resolves prompt-agent routing from the azd environment.
func (p *AgentServiceTargetProvider) promptAgentSettings(env map[string]string) (*PromptAgentSettings, error) {
	return ResolvePromptAgentSettings(env)
}

// ResolvePromptAgentSettings produces the settings that address the harness.
//
// The Foundry target is read from the azd environment, which is the only thing
// that knows it: `azd provision` writes the subscription, resource group,
// workspace, and project endpoint there, and they change per environment. That
// keeps environment-specific routing values out of azure.yaml.
func ResolvePromptAgentSettings(env map[string]string) (*PromptAgentSettings, error) {
	settings := DefaultPromptAgentSettings()
	settings.overlay(promptAgentSettingsFromEnv(env))
	if _, err := ResolvePromptTargetFromEnv(&settings, env); err != nil {
		return nil, err
	}
	if err := settings.Validate(); err != nil {
		return nil, err
	}
	return &settings, nil
}

// promptAgentSettingsFromEnv reads the Foundry target out of the azd
// environment using the standard variable names `azd provision` records.
//
// Only the fields the environment actually knows are returned; an unset
// variable is left empty so overlay() keeps the default in place, which is what
// lets a project be cloned and inspected before it has been provisioned.
func promptAgentSettingsFromEnv(env map[string]string) *PromptAgentSettings {
	if env == nil {
		return nil
	}
	return &PromptAgentSettings{
		SubscriptionID:  strings.TrimSpace(env["AZURE_SUBSCRIPTION_ID"]),
		ResourceGroup:   strings.TrimSpace(env["AZURE_RESOURCE_GROUP"]),
		ProjectEndpoint: strings.TrimSpace(env["FOUNDRY_PROJECT_ENDPOINT"]),
	}
}

// expandPromptAgentPolicies resolves ${VAR} references in the agent's
// policies[].raiPolicyName against the azd environment.
//
// A Responsible AI policy is addressed by its full ARM resource ID, which
// embeds a subscription, resource group and account. `azd ai agent init` writes
// ${RAI_POLICY_ID} rather than that ID so the scaffold can be copied to another
// subscription unchanged, and the generated `rai` infrastructure layer exports
// the concrete value at provision time.
//
// An unresolved reference is fatal rather than silently empty: dropping the
// policy would publish an agent without the guardrails its manifest declares.
func expandPromptAgentPolicies(managed *agent_yaml.PromptAgent, env map[string]string) error {
	expanded, err := expandAgentPolicies(managed.Policies, env)
	if err != nil {
		return err
	}
	managed.Policies = expanded
	return nil
}

// expandAgentPolicies returns a copy of policies with `${VAR}` references in
// raiPolicyName resolved. Copying keeps the caller's loaded manifest unchanged
// when only the generated deploy or preview request should carry expanded values.
func expandAgentPolicies(
	policies []agent_yaml.Policy,
	env map[string]string,
) ([]agent_yaml.Policy, error) {
	expandedPolicies := slices.Clone(policies)
	lookup := func(name string) string {
		if value, ok := env[name]; ok {
			return value
		}
		value, _ := os.LookupEnv(name)
		return value
	}

	for i := range expandedPolicies {
		policy := &expandedPolicies[i]
		if policy.Type != agent_yaml.PolicyTypeRai {
			continue
		}
		raw := strings.TrimSpace(policy.RaiPolicyName)
		if raw == "" {
			continue
		}
		expanded, err := ExpandEnv(raw, lookup)
		if err != nil {
			return nil, exterrors.Validation(
				exterrors.CodeInvalidAgentManifest,
				fmt.Sprintf("failed to expand policies[%d].raiPolicyName: %s", i, err),
				"check the ${VAR} references in the agent definition's policies block",
			)
		}
		expanded = strings.TrimSpace(expanded)
		if expanded == "" {
			return nil, exterrors.Dependency(
				exterrors.CodeRaiPolicyNotFound,
				fmt.Sprintf("policies[%d].raiPolicyName is %q, but that value is not set in the azd environment",
					i, raw),
				"run `azd provision` to create the policy declared by your infrastructure, or set the "+
					"variable to the policy's full ARM resource ID with `azd env set "+
					raiPolicyEnvVarName+" <resource id>`",
			)
		}
		policy.RaiPolicyName = expanded
	}
	return expandedPolicies, nil
}

// expandPromptAgentTools resolves ${VAR} references in pass-through tool
// definitions while preserving Foundry server-side ${{...}} expressions.
func expandPromptAgentTools(managed *agent_yaml.PromptAgent, env map[string]string) error {
	for i, tool := range managed.Tools {
		expanded, err := expandPromptAgentToolValue(tool, env, fmt.Sprintf("tools[%d]", i))
		if err != nil {
			return exterrors.Validation(
				exterrors.CodeInvalidAgentManifest,
				err.Error(),
				"set the referenced value with `azd env set <name> <value>`, or replace it with a literal",
			)
		}
		managed.Tools[i] = expanded
	}
	return nil
}

func promptToolEnvironment(projectEnv, serviceEnv map[string]string) map[string]string {
	return mergeAgentEnvironment(projectEnv, serviceEnv)
}

func mergeAgentEnvironment(projectEnv, serviceEnv map[string]string) map[string]string {
	merged := make(map[string]string, len(projectEnv)+len(serviceEnv))
	maps.Copy(merged, projectEnv)
	maps.Copy(merged, serviceEnv)
	return merged
}

func expandPromptAgentToolValue(value any, env map[string]string, path string) (any, error) {
	switch typed := value.(type) {
	case string:
		expanded, err := synthesis.ResolveEnvironmentValue(typed, env)
		if err != nil {
			return nil, fmt.Errorf("failed to expand %s: %w", path, err)
		}
		return expanded, nil
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			expanded, err := expandPromptAgentToolValue(item, env, path+"."+key)
			if err != nil {
				return nil, err
			}
			out[key] = expanded
		}
		return out, nil
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			expanded, err := expandPromptAgentToolValue(item, env, fmt.Sprintf("%s[%d]", path, i))
			if err != nil {
				return nil, err
			}
			out[i] = expanded
		}
		return out, nil
	default:
		return value, nil
	}
}

// raiPolicyEnvVarName is the variable `azd ai agent init` records the resolved
// Responsible AI policy ID under. Named here so the deploy-time suggestion
// above points at the same variable the scaffold writes.
const raiPolicyEnvVarName = "RAI_POLICY_ID"

// promptCreateError converts a failed agent create or update into an actionable
// error while returning already-structured errors (such as preflight GET
// failures) unchanged.
//
// Guardrails get a suggestion of their own. The managed harness has been
// observed to reject rai_config outright while the same policy is accepted by a
// plain prompt agent, and the service returns a generic bad request that names
// neither rai_config nor the policy. Without this, the only visible difference
// between "your policy is wrong" and "this harness does not take policies yet"
// is a message that mentions neither.
func promptCreateError(err error, managed *agent_yaml.PromptAgent, serviceAndProject ...string) error {
	if err == nil {
		return nil
	}
	if serviceErr, ok := errors.AsType[*azdext.ServiceError](err); ok {
		return serviceErr
	}
	if localErr, ok := errors.AsType[*azdext.LocalError](err); ok {
		return localErr
	}

	var svcName, projID string
	if len(serviceAndProject) >= 1 {
		svcName = strings.TrimSpace(serviceAndProject[0])
	}
	if len(serviceAndProject) >= 2 {
		projID = strings.TrimSpace(serviceAndProject[1])
	}
	if svcName == "" && managed != nil {
		svcName = managed.Name
	}
	if policyErr, ok := TryClassifyRuntimePolicyError(err, svcName, projID); ok {
		return policyErr
	}

	converted := exterrors.ServiceFromAzure(err, exterrors.OpCreateAgent)

	if !declaresRaiPolicy(managed) {
		return converted
	}

	suggestion := "This agent declares a Responsible AI policy. Verify the policy ID is correct and " +
		"reachable from this account, then re-run. If the policy is valid, the harness may not accept " +
		"policies yet — remove the policies block from the agent definition to confirm, and deploy without " +
		"'harness:' to apply the policy as a plain prompt agent."
	if managed.HarnessType() == "" {
		suggestion = "This agent declares a Responsible AI policy. Verify the policy ID is correct and " +
			"reachable from this account, then re-run."
	}
	if local, ok := errors.AsType[*azdext.LocalError](converted); ok {
		if local.Suggestion != "" {
			suggestion = local.Suggestion + " " + suggestion
		}
		local.Suggestion = suggestion
		return local
	}
	if service, ok := errors.AsType[*azdext.ServiceError](converted); ok {
		if service.Suggestion != "" {
			suggestion = service.Suggestion + " " + suggestion
		}
		service.Suggestion = suggestion
		return service
	}
	return converted
}

// declaresRaiPolicy reports whether the agent binds a Responsible AI policy.
func declaresRaiPolicy(managed *agent_yaml.PromptAgent) bool {
	if managed == nil {
		return false
	}
	for _, policy := range managed.Policies {
		if policy.Type == agent_yaml.PolicyTypeRai && strings.TrimSpace(policy.RaiPolicyName) != "" {
			return true
		}
	}
	return false
}

// loadPromptAgentDefinition returns the service's prompt-agent definition.
//
// The effective definition comes from the resolved azure.yaml service entry.
// agentDefinitionPath is set only when a service-level `$ref:` supplies the
// definition; it anchors the skills/ and vector-assets/ convention folders but
// is never decoded separately from the effective service properties.
func (p *AgentServiceTargetProvider) loadPromptAgentDefinition() (agent_yaml.PromptAgent, error) {
	promptDef, found, err := PromptAgentFromResolvedService(p.serviceConfig, p.projectPath)
	if err != nil {
		return agent_yaml.PromptAgent{}, err
	}
	if found {
		return promptDef, nil
	}

	effective, resolveErr := ResolveServiceConfigProps(p.serviceConfig, p.projectPath)
	if resolveErr != nil {
		return agent_yaml.PromptAgent{}, resolveErr
	}
	if kind := structKind(effective); kind != "" {
		return agent_yaml.PromptAgent{}, exterrors.Validation(
			exterrors.CodeUnsupportedAgentKind,
			fmt.Sprintf("service %q declares kind %q, expected prompt", p.serviceConfig.GetName(), kind),
			"use kind: prompt for prompt agents",
		)
	}

	return agent_yaml.PromptAgent{}, exterrors.Validation(
		exterrors.CodeInvalidAgentManifest,
		fmt.Sprintf("service %q carries no prompt agent definition", p.serviceConfig.GetName()),
		"add the agent definition to the service entry in azure.yaml, "+
			"or re-run `azd ai agent init`",
	)
}

// deployPromptAgent creates (or updates) the prompt agent on the managed
// harness and registers the resulting agent identity in the azd environment.
// It is the prompt-agent analogue of deployHostedAgent, dispatched from
// Deploy() when the service is a prompt agent.
func (p *AgentServiceTargetProvider) deployPromptAgent(
	ctx context.Context,
	serviceConfig *azdext.ServiceConfig,
	progress azdext.ProgressReporter,
) (result *azdext.ServiceDeployResult, err error) {
	// Convert an unexpected panic into a deploy error. Deploy handlers are
	// expected to return errors to azd; re-panicking would tear down the whole
	// extension process and azd would surface a transport failure instead of an
	// actionable deploy error.
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic in deployPromptAgent: %v\n%s", r, debug.Stack())
			result = nil
			err = fmt.Errorf("unexpected error deploying prompt agent: %v", r)
		}
	}()

	managed, err := p.loadPromptAgentDefinition()
	if err != nil {
		return nil, err
	}
	if err := applyPromptAgentServiceName(&managed, p.serviceConfig.GetName()); err != nil {
		return nil, err
	}

	// The Foundry target is resolved from the azd environment.
	// A failed env read is fatal because the provisioned Foundry project endpoint
	// is resolved from this environment.
	env, err := p.azdEnvValues(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the azd environment: %w", err)
	}
	if rawEndpoint := env[promptProjectEndpointEnvKey]; strings.TrimSpace(rawEndpoint) != "" {
		normalizedEndpoint, err := validateDeployProjectEndpoint(rawEndpoint)
		if err != nil {
			return nil, err
		}
		env[promptProjectEndpointEnvKey] = normalizedEndpoint
	}
	toolEnv := promptToolEnvironment(env, serviceConfig.GetEnvironment())

	settings, err := p.promptAgentSettings(env)
	if err != nil {
		return nil, err
	}

	// Guardrails are stated as ${RAI_POLICY_ID} so the project stays portable;
	// resolve them against the azd environment before anything validates the
	// shape of the value.
	if err := expandPromptAgentPolicies(&managed, env); err != nil {
		return nil, err
	}
	if err := expandPromptAgentTools(&managed, toolEnv); err != nil {
		return nil, err
	}
	model, err := ResolvePromptAgentModel(
		managed.Model, p.serviceConfig, p.projectServices, p.projectPath, env,
	)
	if err != nil {
		return nil, err
	}
	if model != strings.TrimSpace(managed.Model) && progress != nil {
		progress(fmt.Sprintf("Using model deployment %q for %q", model, managed.Model))
	}
	managed.Model = model
	if err := resolvePromptMemoryModels(
		managed.Memory, p.serviceConfig, p.projectServices, p.projectPath, env,
	); err != nil {
		return nil, err
	}

	if _, mapErr := ResolvePromptTargetFromEnv(settings, env); mapErr != nil {
		return nil, mapErr
	}
	if strings.TrimSpace(settings.ProjectEndpoint) == "" {
		return nil, exterrors.Dependency(
			exterrors.CodeMissingAiProjectEndpoint,
			"a Foundry project endpoint is required to deploy a prompt agent",
			"run `azd provision` to create the Foundry project",
		)
	}
	if err := p.ensurePromptCredential(ctx, settings); err != nil {
		return nil, err
	}

	// Resolve the prompt agent's dependency graph. This validates the whole
	// graph (model + instructions, and — as later stages land — folders,
	// connections, and skills) and resolves convention-based dependencies,
	// enriching the definition before the create request is built.
	bindings, err := p.resolvePromptAgentGraph(ctx, &managed, settings, env, progress)
	if err != nil {
		return nil, err
	}

	request, err := agent_yaml.CreatePromptAgentAPIRequest(
		managed,
		&agent_yaml.AgentBuildConfig{EnvironmentVariables: serviceConfig.GetEnvironment()},
	)
	if err != nil {
		return nil, exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("the agent definition is not a valid prompt agent: %s", err),
			"ensure the agent definition declares a non-empty model and instructions",
		)
	}

	client, err := NewPromptAgentClient(settings, p.credential)
	if err != nil {
		return nil, err
	}

	if progress != nil {
		progress("Creating prompt agent on the harness")
	}
	headers := promptAgentRequestHeaders(&managed, settings)
	agent, err := p.createOrUpdatePromptAgent(ctx, client, request, settings, headers)
	if err != nil {
		return nil, promptCreateError(err, &managed, serviceConfig.GetName(), env["AZURE_AI_PROJECT_ID"])
	}

	latest := agent.Versions.Latest
	if latest.Status != "active" {
		polled, pollErr := p.waitForPromptAgentActive(ctx, client, request.Name, settings, headers, progress)
		if pollErr != nil {
			return nil, pollErr
		}
		latest = *polled
	} else {
		fmt.Fprintf(os.Stderr, "Prompt agent %q version %s is already active.\n", request.Name, latest.Version)
	}

	if err := p.registerPromptAgentEnvVars(
		ctx,
		serviceConfig,
		request.Name,
		latest.Version,
		settings,
		managed.HarnessType() != "",
		bindings,
	); err != nil {
		return nil, err
	}

	if progress != nil {
		progress("Prompt agent deployed")
	}
	return &azdext.ServiceDeployResult{}, nil
}

func applyPromptAgentServiceName(agent *agent_yaml.PromptAgent, serviceName string) error {
	if strings.TrimSpace(agent.Name) == "" {
		agent.Name = serviceName
	}
	if err := agent_yaml.ValidateAgentName(agent.Name); err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAgentManifest,
			fmt.Sprintf("prompt agent name %q is invalid: %s", agent.Name, err),
			"set a valid name in the agent definition or use a valid azure.yaml service name",
		)
	}
	return nil
}

func (p *AgentServiceTargetProvider) ensurePromptCredential(
	ctx context.Context,
	settings *PromptAgentSettings,
) error {
	if p.credential != nil {
		return nil
	}
	defer phasetelemetry.Start(ctx, phasetelemetry.CredentialAcquisition)()
	credential, err := ResolvePromptCredential(ctx, p.azdClient, settings)
	if err != nil {
		return err
	}
	p.credential = credential
	return nil
}

func promptAgentRequestHeaders(
	managed *agent_yaml.PromptAgent,
	settings *PromptAgentSettings,
) map[string]string {
	headers := map[string]string{"x-model-endpoint": settings.EffectiveModelEndpoint()}
	var features []string
	if managed != nil && agent_api.IsCopilotHarness(managed.HarnessType()) {
		features = append(features, agent_api.MicrosoftCopilotPreviewFeature)
	}
	if managed != nil && len(agent_yaml.PromptAgentSkillReferences(*managed)) > 0 {
		features = append(features, agent_api.SkillsPreviewFeature)
	}
	if len(features) > 0 {
		headers["Foundry-Features"] = strings.Join(features, ",")
	}
	return headers
}

// ProjectEndpointAPIVersion is the api-version used by the Foundry project
// data-plane managed agent endpoints
// (https://<account>.services.ai.azure.com/api/projects/<project>/agents?api-version=v1).
const ProjectEndpointAPIVersion = "v1"

// promptProjectEndpointEnvKey is the canonical azd environment key carrying
// the Foundry project data-plane endpoint.
const promptProjectEndpointEnvKey = "FOUNDRY_PROJECT_ENDPOINT"

// ResolvePromptTargetFromEnv applies azd environment-derived overrides to the
// prompt settings so both deploy and the lifecycle commands (show/invoke/list/
// delete) target the same managed agent route.
//
// It resolves the Foundry project data-plane endpoint
// (https://<account>.services.ai.azure.com/api/projects/<project>), preferring
// the value already on the settings (set via interactive init) and otherwise
// falling back to the azd environment (covers --no-prompt and the provisioned-
// project path). When a project endpoint is available it becomes the
// authoritative routing target, the api-version is normalized to v1, and the
// model endpoint is derived from the account host.
//
// It returns true when a project-scoped target was resolved.
func ResolvePromptTargetFromEnv(settings *PromptAgentSettings, env map[string]string) (bool, error) {
	if settings == nil || env == nil {
		return false, nil
	}

	// Prefer a pre-populated project endpoint before reading env.
	if strings.TrimSpace(settings.ProjectEndpoint) == "" {
		settings.ProjectEndpoint = strings.TrimSpace(env[promptProjectEndpointEnvKey])
	}
	if strings.TrimSpace(settings.ModelEndpoint) == "" {
		// x-model-endpoint targets the project endpoint origin.
		if u, perr := url.Parse(strings.TrimSpace(settings.ProjectEndpoint)); perr == nil &&
			u.Scheme != "" && u.Host != "" {
			settings.ModelEndpoint = u.Scheme + "://" + u.Host
		}
	}

	settings.OverlayAzdProjectEnv(env)
	mapped, err := overlayPromptSettingsFromProjectResourceID(settings, env)
	if err != nil {
		return false, err
	}

	if strings.TrimSpace(settings.ProjectEndpoint) != "" {
		return true, nil
	}

	return mapped, nil
}

func overlayPromptSettingsFromProjectResourceID(settings *PromptAgentSettings, env map[string]string) (bool, error) {
	if settings == nil || env == nil {
		return false, nil
	}

	projectResourceID := strings.TrimSpace(env["AZURE_AI_PROJECT_ID"])
	if projectResourceID == "" {
		return false, nil
	}

	parsedResource, err := arm.ParseResourceID(projectResourceID)
	if err != nil {
		return false, exterrors.Validation(
			exterrors.CodeInvalidAiProjectId,
			fmt.Sprintf("failed to parse AZURE_AI_PROJECT_ID: %s", err),
			"verify AZURE_AI_PROJECT_ID points to a Foundry project ARM resource ID",
		)
	}

	if parsedResource.Parent == nil || !strings.Contains(string(parsedResource.ResourceType.Type), "/") {
		return false, exterrors.Validation(
			exterrors.CodeInvalidAiProjectId,
			fmt.Sprintf("AZURE_AI_PROJECT_ID is not a Foundry project resource ID: %q", projectResourceID),
			"set AZURE_AI_PROJECT_ID to a Microsoft.CognitiveServices/accounts/projects resource ID",
		)
	}

	settings.SubscriptionID = parsedResource.SubscriptionID
	settings.ResourceGroup = parsedResource.ResourceGroupName

	if parsedResource.Parent != nil {
		accountName := strings.TrimSpace(parsedResource.Parent.Name)
		if accountName != "" {
			if strings.TrimSpace(settings.ModelEndpoint) == "" {
				settings.ModelEndpoint = fmt.Sprintf("https://%s.services.ai.azure.com", accountName)
			}
		}
	}

	return true, nil
}

// waitForPromptAgentActive polls the harness GetAgent endpoint until the
// agent's latest version reaches a terminal status. It returns the active
// version object, or a typed error on failure/timeout.
func (p *AgentServiceTargetProvider) waitForPromptAgentActive(
	ctx context.Context,
	client *agent_api.AgentClient,
	agentName string,
	settings *PromptAgentSettings,
	headers map[string]string,
	progress azdext.ProgressReporter,
) (*agent_api.AgentVersionObject, error) {
	defer phasetelemetry.Start(ctx, phasetelemetry.AgentActivationWait)()

	const pollInterval = 5 * time.Second
	const pollTimeout = 5 * time.Minute

	deadline := time.Now().Add(pollTimeout)
	attempt := 0
	if progress != nil {
		progress("Waiting for prompt agent to become active")
	}

	var lastStatus string
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("deployment cancelled: %w", ctx.Err())
		case <-time.After(pollInterval):
		}

		attempt++
		if progress != nil {
			progress(fmt.Sprintf("Polling prompt agent status (attempt %d)", attempt))
		}

		agent, err := client.GetAgentWithHeaders(ctx, agentName, ProjectEndpointAPIVersion, headers)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  Warning: poll failed: %s\n", err)
			continue
		}
		latest := agent.Versions.Latest
		lastStatus = latest.Status

		switch latest.Status {
		case "active":
			fmt.Fprintf(os.Stderr, "Prompt agent version %s is active!\n", latest.Version)
			return &latest, nil
		case "failed":
			errMsg := "prompt agent deployment failed"
			if latest.Error != nil {
				errMsg = fmt.Sprintf(
					"prompt agent deployment failed: [%s] %s", latest.Error.Code, latest.Error.Message,
				)
			}
			return nil, exterrors.Internal(exterrors.CodeAgentCreateFailed, errMsg)
		default:
			fmt.Fprintf(os.Stderr, "  Status: %s...\n", latest.Status)
		}
	}

	if lastStatus == "" {
		lastStatus = "unknown"
	}
	phasetelemetry.Timeout(ctx)
	return nil, exterrors.Internal(
		exterrors.CodeAgentCreateFailed,
		fmt.Sprintf("prompt agent deployment timed out (last status: %s); check status with 'azd ai agent show'", lastStatus),
	)
}

// registerPromptAgentEnvVars stores the deployed prompt agent's identity and
// Responses invocation endpoint in the azd environment, mirroring the hosted
// AGENT_{KEY}_* convention so downstream commands (show/invoke) resolve.
// bindings carries ids resolved by the deploy graph that must survive into the
// next deploy (currently the vector store id).
func (p *AgentServiceTargetProvider) registerPromptAgentEnvVars(
	ctx context.Context,
	serviceConfig *azdext.ServiceConfig,
	agentName, version string,
	settings *PromptAgentSettings,
	harnessed bool,
	bindings map[string]any,
) error {
	defer phasetelemetry.Start(ctx, phasetelemetry.EndpointUpdate)()

	if agentName == "" {
		return fmt.Errorf("agent name is empty; cannot register environment variables")
	}
	if version == "" {
		return fmt.Errorf("agent version is empty; cannot register environment variables")
	}

	serviceKey := agentServiceKey(serviceConfig.Name)
	endpoint := PromptAgentResponsesEndpoint(settings, agentName, harnessed)
	versionKey := fmt.Sprintf("AGENT_%s_VERSION", serviceKey)
	endpointVersionKey := envkey.AgentPromptEndpointVersion(serviceConfig.Name)
	envVars := []azdext.SetEnvRequest{
		{EnvName: p.env.Name, Key: versionKey, Value: ""},
		{EnvName: p.env.Name, Key: endpointVersionKey, Value: ""},
		{EnvName: p.env.Name, Key: envkey.AgentProtocolEndpointsVersion(serviceConfig.Name), Value: ""},
		{EnvName: p.env.Name, Key: fmt.Sprintf("AGENT_%s_VOICE_TARGET_NAME", serviceKey), Value: ""},
		{EnvName: p.env.Name, Key: fmt.Sprintf("AGENT_%s_VOICE_TARGET_VERSION", serviceKey), Value: ""},
	}
	for _, protocol := range displayableProtocols {
		envVars = append(envVars, azdext.SetEnvRequest{
			EnvName: p.env.Name,
			Key:     fmt.Sprintf("AGENT_%s_%s_ENDPOINT", serviceKey, protocol.EnvSuffix),
			Value:   "",
		})
	}
	envVars = append(envVars,
		azdext.SetEnvRequest{
			EnvName: p.env.Name,
			Key:     fmt.Sprintf("AGENT_%s_NAME", serviceKey),
			Value:   agentName,
		},
		azdext.SetEnvRequest{
			EnvName: p.env.Name,
			Key:     fmt.Sprintf("AGENT_%s_ENDPOINT", serviceKey),
			Value:   endpoint,
		},
	)
	if storeName, ok := bindings[memoryStoreBindingKey].(string); ok && strings.TrimSpace(storeName) != "" {
		envVars = append(envVars, azdext.SetEnvRequest{
			EnvName: p.env.Name,
			Key:     fmt.Sprintf("AGENT_%s_MEMORY_STORE_NAME", serviceKey),
			Value:   storeName,
		})
	}
	envVars = append(envVars,
		azdext.SetEnvRequest{
			EnvName: p.env.Name,
			Key:     envkey.AgentProjectEndpoint(serviceConfig.Name),
			Value:   strings.TrimRight(settings.ProjectEndpoint, "/"),
		},
		azdext.SetEnvRequest{
			EnvName: p.env.Name,
			Key:     endpointVersionKey,
			Value:   promptEndpointSnapshotVersion,
		},
		azdext.SetEnvRequest{EnvName: p.env.Name, Key: versionKey, Value: version},
	)

	for i := range envVars {
		if _, err := p.azdClient.Environment().SetValue(ctx, &envVars[i]); err != nil {
			return fmt.Errorf("failed to set environment variable %s: %w", envVars[i].Key, err)
		}
	}
	return nil
}

// PromptAgentResponsesEndpoint builds the callable Responses URL for a prompt
// agent. Harnessed agents use an agent-specific route; other prompt agents use
// the project-scoped Responses route.
func PromptAgentResponsesEndpoint(
	settings *PromptAgentSettings,
	agentName string,
	harnessed bool,
) string {
	if pe := strings.TrimSpace(settings.ProjectEndpoint); pe != "" {
		if harnessed {
			return buildResponsesProtocolURL(strings.TrimRight(pe, "/"), strings.TrimSpace(agentName))
		}
		return strings.TrimRight(pe, "/") + "/openai/v1/responses"
	}
	return ""
}

const promptEndpointSnapshotVersion = "1"

// PromptAgentVersionResolver retrieves the deployed prompt definition used to
// repair endpoint snapshots written before kind-aware routing was persisted.
type PromptAgentVersionResolver func(
	context.Context,
	string,
	string,
	string,
) (*agent_api.AgentVersionObject, error)

// ResolvePromptAgentDeploymentEndpoint returns the Responses endpoint persisted
// by the last completed deployment. VERSION is written last and acts as the
// readiness marker for the endpoint snapshot.
//
// Legacy deployments persisted the project-scoped Responses URL for both plain
// and harnessed prompt agents. When an unversioned snapshot has that ambiguous
// shape, the deployed definition is fetched to determine whether the endpoint
// must be repaired in memory.
func ResolvePromptAgentDeploymentEndpoint(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	envValues map[string]string,
	serviceName string,
	resolveVersion PromptAgentVersionResolver,
) (string, error) {
	serviceKey := agentServiceKey(serviceName)
	endpointKey := fmt.Sprintf("AGENT_%s_ENDPOINT", serviceKey)
	nameKey := fmt.Sprintf("AGENT_%s_NAME", serviceKey)
	versionKey := fmt.Sprintf("AGENT_%s_VERSION", serviceKey)

	var missing []string
	endpoint := strings.TrimSpace(envValues[endpointKey])
	if endpoint == "" {
		missing = append(missing, endpointKey)
	}
	if strings.TrimSpace(envValues[versionKey]) == "" {
		missing = append(missing, versionKey)
	}
	if len(missing) > 0 {
		noun := "environment variable is"
		if len(missing) > 1 {
			noun = "environment variables are"
		}
		return "", exterrors.Dependency(
			exterrors.CodeMissingAgentEnvVars,
			fmt.Sprintf("%s %s required", strings.Join(missing, " and "), noun),
			"run `azd deploy` to deploy the prompt agent and set its callable endpoint",
		)
	}

	projectEndpoint := strings.TrimRight(
		strings.TrimSpace(envValues[envkey.AgentProjectEndpoint(serviceName)]),
		"/",
	)
	legacyEndpoint := projectEndpoint + "/openai/v1/responses"
	agentName := strings.TrimSpace(envValues[nameKey])
	harnessEndpoint := ""
	if projectEndpoint != "" && agentName != "" {
		harnessEndpoint = buildResponsesProtocolURL(projectEndpoint, agentName)
	}

	snapshotVersion := strings.TrimSpace(envValues[envkey.AgentPromptEndpointVersion(serviceName)])
	if snapshotVersion == promptEndpointSnapshotVersion {
		if projectEndpoint != "" && (endpoint == legacyEndpoint || endpoint == harnessEndpoint) {
			return endpoint, nil
		}
		return "", invalidAgentEndpointState(
			serviceName,
			"prompt",
			"run `azd deploy` to deploy the prompt agent and refresh its callable endpoint",
		)
	}
	if snapshotVersion != "" {
		return "", invalidAgentEndpointState(
			serviceName,
			"prompt",
			"run `azd deploy` to refresh the prompt agent deployment state",
		)
	}

	if projectEndpoint == "" || endpoint != legacyEndpoint {
		return "", invalidAgentEndpointState(
			serviceName,
			"prompt",
			"run `azd deploy` to deploy the prompt agent and set its callable endpoint",
		)
	}

	if agentName == "" {
		return "", exterrors.Dependency(
			exterrors.CodeMissingAgentEnvVars,
			fmt.Sprintf("%s environment variable is required to resolve the deployed prompt endpoint", nameKey),
			"run `azd deploy` to refresh the prompt agent deployment state",
		)
	}
	agentVersion := strings.TrimSpace(envValues[versionKey])
	if resolveVersion == nil {
		var err error
		resolveVersion, err = promptAgentVersionResolver(azdClient, envValues)
		if err != nil {
			return "", err
		}
	}
	deployedVersion, err := resolveVersion(ctx, projectEndpoint, agentName, agentVersion)
	if err != nil {
		return "", exterrors.InternalFromError(
			err,
			exterrors.CodeInvalidResponseState,
			fmt.Sprintf(
				"resolving the deployed prompt endpoint for agent %q version %q",
				agentName,
				agentVersion,
			),
		)
	}
	harnessed, err := deployedPromptAgentIsHarnessed(deployedVersion)
	if err != nil {
		return "", err
	}
	if harnessed {
		return buildResponsesProtocolURL(projectEndpoint, agentName), nil
	}
	return endpoint, nil
}

func promptAgentVersionResolver(
	azdClient *azdext.AzdClient,
	envValues map[string]string,
) (PromptAgentVersionResolver, error) {
	if azdClient == nil {
		return nil, exterrors.Internal(
			exterrors.CodeInvalidResponseState,
			"cannot resolve a legacy prompt endpoint without an azd client",
		)
	}
	settings := &PromptAgentSettings{
		SubscriptionID: strings.TrimSpace(envValues["AZURE_SUBSCRIPTION_ID"]),
	}
	return func(
		ctx context.Context,
		projectEndpoint, agentName, agentVersion string,
	) (*agent_api.AgentVersionObject, error) {
		if err := validateAuthenticatedPromptEndpoint(projectEndpoint); err != nil {
			return nil, err
		}
		credential, err := ResolvePromptCredential(ctx, azdClient, settings)
		if err != nil {
			return nil, err
		}
		client := agent_api.NewAgentClient(projectEndpoint, credential)
		version, err := client.GetPromptAgentVersion(
			ctx,
			agentName,
			agentVersion,
			ProjectEndpointAPIVersion,
		)
		if err != nil {
			return nil, exterrors.ServiceFromAzure(err, exterrors.OpGetAgent)
		}
		return version, nil
	}, nil
}

func deployedPromptAgentIsHarnessed(version *agent_api.AgentVersionObject) (bool, error) {
	if version == nil || version.Definition == nil {
		return false, exterrors.Internal(
			exterrors.CodeInvalidResponseState,
			"deployed prompt agent version did not include a definition",
		)
	}
	definitionJSON, err := json.Marshal(version.Definition)
	if err != nil {
		return false, exterrors.Internal(
			exterrors.CodeInvalidResponseState,
			fmt.Sprintf("failed to read the deployed prompt agent definition: %s", err),
		)
	}
	var definition agent_api.ManagedAgentDefinition
	if err := json.Unmarshal(definitionJSON, &definition); err != nil {
		return false, exterrors.Internal(
			exterrors.CodeInvalidResponseState,
			fmt.Sprintf("failed to read the deployed prompt agent definition: %s", err),
		)
	}
	return definition.Harness != nil && strings.TrimSpace(definition.Harness.Type) != "", nil
}

// azdEnvValues returns the current azd environment as a key/value map. Used to
// overlay provisioned Foundry project values onto the prompt settings at
// deploy time.
//
// It calls ensureEnv first: the prompt-agent branches of Endpoints and
// GetTargetResource return before ensureDeployContext runs, so p.env would
// otherwise still be nil and dereferencing it would panic the handler.
func (p *AgentServiceTargetProvider) azdEnvValues(ctx context.Context) (map[string]string, error) {
	defer phasetelemetry.Start(ctx, phasetelemetry.ConfigurationLoading)()

	if err := p.ensureEnv(ctx); err != nil {
		return nil, err
	}
	resp, err := p.azdClient.Environment().GetValues(ctx, &azdext.GetEnvironmentRequest{
		Name: p.env.Name,
	})
	if err != nil {
		return nil, err
	}
	values := make(map[string]string, len(resp.KeyValues))
	for _, kv := range resp.KeyValues {
		values[kv.Key] = kv.Value
	}
	return values, nil
}

// isAgentConflictError reports whether err is a 409 Conflict from the managed
// agent create endpoint, which the harness returns when an agent with the same
// name already exists.
func isAgentConflictError(err error) bool {
	if err == nil {
		return false
	}
	if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok {
		if respErr.StatusCode == http.StatusConflict {
			return true
		}
		if strings.EqualFold(strings.TrimSpace(respErr.ErrorCode), "conflict") {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already exists")
}

// createOrUpdatePromptAgent publishes the agent definition, creating the agent
// on first deploy and publishing a new version on subsequent deploys.
//
// Managed (prompt) agents are versioned: the create endpoint (POST /agents)
// only succeeds for a brand-new agent and returns 409 Conflict once the agent
// exists. To avoid an unnecessary 409 on every re-deploy, it checks whether the
// agent already exists via GET /agents/{name} first:
//   - If GET succeeds, it updates the agent directly via POST /agents/{name}.
//   - If GET returns 404 NotFound, it creates the agent via POST /agents and
//     still falls back to POST /agents/{name} on 409 Conflict in case the agent
//     was created concurrently between the GET and POST calls.
//   - Any non-404 error from GET is classified under OpGetAgent and returned
//     immediately without attempting to create or update the agent.
func (p *AgentServiceTargetProvider) createOrUpdatePromptAgent(
	ctx context.Context,
	client *agent_api.AgentClient,
	request *agent_api.CreateAgentRequest,
	settings *PromptAgentSettings,
	headers map[string]string,
) (*agent_api.AgentObject, error) {
	defer phasetelemetry.Start(ctx, phasetelemetry.AgentCreateOrUpdate)()

	apiVersion := ProjectEndpointAPIVersion
	updateReq := &agent_api.UpdateAgentRequest{
		Description: request.Description,
		Metadata:    request.Metadata,
		Definition:  request.Definition,
	}

	if _, getErr := client.GetAgentWithHeaders(ctx, request.Name, apiVersion, headers); getErr == nil {
		fmt.Fprintf(os.Stderr, "Agent %q already exists; publishing a new version.\n", request.Name)
		return client.UpdateAgentWithHeaders(ctx, request.Name, updateReq, apiVersion, headers)
	} else if respErr, ok := errors.AsType[*azcore.ResponseError](getErr); !ok ||
		respErr.StatusCode != http.StatusNotFound {
		return nil, exterrors.ServiceFromAzure(getErr, exterrors.OpGetAgent)
	}

	agent, err := client.CreateAgentWithHeaders(ctx, request, apiVersion, headers)
	if err == nil {
		return agent, nil
	}
	if !isAgentConflictError(err) {
		return nil, err
	}

	// The agent was created concurrently between GET and POST — publish a new version instead.
	fmt.Fprintf(os.Stderr, "Agent %q already exists; publishing a new version.\n", request.Name)
	return client.UpdateAgentWithHeaders(ctx, request.Name, updateReq, apiVersion, headers)
}
