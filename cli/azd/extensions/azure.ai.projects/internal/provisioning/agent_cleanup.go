// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package provisioning

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"azure.ai.projects/synthesis"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cognitiveservices/armcognitiveservices/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeployments"
	"github.com/azure/azure-dev/cli/azd/pkg/grpcbroker"
	"github.com/azure/azure-dev/cli/shared/foundry/agents"
	"github.com/google/uuid"
)

const (
	agentCleanupTimeout = 2 * time.Minute
	entraCleanupGuide   = "https://learn.microsoft.com/en-us/entra/agent-id/howto-delete-agent-identity"
	voiceCleanupGuide   = "https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/" +
		"azure.ai.agents/README.md#prompt-voice-telephony-bindings"
)

// cleanupProjectAgents runs only on the confirmed resource-group deletion path.
// Foundry failures don't prevent infrastructure teardown; cancellation of down still does.
func (p *FoundryProvisioningProvider) cleanupProjectAgents(
	ctx context.Context, accounts []*armcognitiveservices.Account, progress grpcbroker.ProgressFunc,
) {
	if p.brownfieldEndpoint != "" || !slices.ContainsFunc(accounts, isFoundryCleanupAccount) {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, agentCleanupTimeout)
	defer cancel()

	progress("Checking Foundry agents before deleting the project...")
	projectID, err := p.deployedAgentCleanupProject(cleanupCtx)
	if err != nil {
		if ctx.Err() == nil {
			warnAgentCleanup(progress, "Could not verify which Foundry project to clean up", err, nil)
		}
		return
	}
	if !slices.ContainsFunc(accounts, func(account *armcognitiveservices.Account) bool {
		return isFoundryCleanupAccount(account) && strings.EqualFold(*account.ID, projectID.Parent.String())
	}) {
		warnAgentCleanup(progress, "The deployed Foundry project is not in an account selected for deletion", nil, nil)
		return
	}
	metadata, err := synthesis.LookupFoundryProject(cleanupCtx, projectID, p.credential, p.armClientOptions)
	if isNotFound(err) {
		return // The project or its account is already gone.
	}
	if err != nil || metadata.Project.ID == nil || !strings.EqualFold(*metadata.Project.ID, projectID.String()) {
		if ctx.Err() == nil {
			warnAgentCleanup(progress, "Could not verify the deployed Foundry project endpoint", err, nil)
		}
		return
	}

	var options *policy.ClientOptions
	if p.armClientOptions != nil {
		options = &p.armClientOptions.ClientOptions
	}
	client, err := agents.NewClient(metadata.Endpoint, p.credential, options)
	if err != nil {
		warnAgentCleanup(progress, "Could not connect to the deployed Foundry project", err, nil)
		return
	}
	if err := deleteEligibleProjectAgents(cleanupCtx, client, progress); err != nil && ctx.Err() == nil {
		warnAgentCleanup(progress, "Could not complete Foundry agent cleanup", err, p.savedAgentIdentityIDs(metadata.Endpoint))
	}
}

func isFoundryCleanupAccount(account *armcognitiveservices.Account) bool {
	return account != nil && account.ID != nil && account.Kind != nil && strings.EqualFold(*account.Kind, "AIServices")
}

// Use the environment's actual ARM deployment to distinguish its project from
// an existing project or a different project in the same account or group.
func (p *FoundryProvisioningProvider) deployedAgentCleanupProject(ctx context.Context) (*arm.ResourceID, error) {
	client, err := p.deploymentsClient(ctx)
	if err != nil {
		return nil, err
	}
	deployment, err := client.GetAtSubscriptionScope(ctx, p.deploymentName(), nil)
	if err != nil {
		return nil, err
	}
	properties := deployment.Properties
	if properties == nil || properties.ProvisioningState == nil ||
		*properties.ProvisioningState != armdeployments.ProvisioningStateSucceeded {
		return nil, errors.New("no successful Foundry deployment to verify project ownership")
	}
	if parameters, ok := properties.Parameters.(map[string]any); ok {
		for key := range parameters {
			if strings.EqualFold(key, "projectResourceId") {
				if id, parsed := armStringParameter(parameters, key); !parsed || strings.TrimSpace(id) != "" {
					return nil, errors.New("the deployment references an existing Foundry project")
				}
			}
		}
	}
	const projectIDKey = "AZURE_AI_PROJECT_ID"
	outputs, _ := properties.Outputs.(map[string]any)
	var deployedID string
	for key := range outputs {
		if strings.EqualFold(key, projectIDKey) {
			value, ok := armStringParameter(outputs, key)
			if !ok || value == "" || (deployedID != "" && !strings.EqualFold(deployedID, value)) {
				return nil, errors.New("ambiguous Foundry project output in the deployment record")
			}
			deployedID = value
		}
	}
	projectID, err := arm.ParseResourceID(deployedID)
	if err != nil || projectID.Parent == nil || strings.ContainsAny(projectID.Parent.Name+projectID.Name, `/\?#%`) ||
		!strings.EqualFold(projectID.ResourceType.String(), "Microsoft.CognitiveServices/accounts/projects") ||
		!strings.EqualFold(projectID.SubscriptionID, p.subID) || !strings.EqualFold(projectID.ResourceGroupName, p.rgName) {
		return nil, errors.New("no Foundry project output in the target subscription and resource group")
	}
	if saved := strings.TrimSpace(p.synthesisEnv[projectIDKey]); saved != "" && !strings.EqualFold(saved, deployedID) {
		return nil, errors.New("the deployed Foundry project does not match the current environment's project")
	}
	// A deployment can output the ID of an existing project. Require ARM to
	// also identify the exact project as a resource provisioned by the deployment.
	if !slices.ContainsFunc(deploymentResources(properties), func(resource *armdeployments.ResourceReference) bool {
		return resource != nil && resource.ID != nil && strings.EqualFold(*resource.ID, projectID.String())
	}) {
		return nil, errors.New("the Foundry project is not listed among the resources provisioned by this deployment")
	}
	return projectID, nil
}

func deleteEligibleProjectAgents(ctx context.Context, client *agents.Client, progress grpcbroker.ProgressFunc) error {
	inventory, err := client.ListAll(ctx, agents.ListOptions{})
	if err != nil {
		return err
	}
	blueprintOwners := map[string]string{}
	for _, agent := range inventory {
		recordBlueprintOwners(blueprintOwners, agent)
	}

	// Read the opt-in metadata before any deletes. The list can omit the
	// Digital Worker marker and different agents can refer to one blueprint.
	var candidates []agents.Agent
	listed := make(map[string]agents.Agent, len(inventory))
	var hasVoiceAgent bool
	for _, agent := range inventory {
		if err := ctx.Err(); err != nil {
			return err
		}
		hasVoiceAgent = hasVoiceAgent || strings.EqualFold(agent.EffectiveKind(), agents.KindVoice)
		detail, err := client.Get(ctx, agent.Name, agents.GetOptions{IncludeDigitalWorker: true})
		if agents.IsNotFound(err) {
			continue
		}
		if err != nil || detail.ID != agent.ID {
			if err := ctx.Err(); err != nil {
				return err
			}
			warnAgentCleanup(progress, fmt.Sprintf("Could not verify agent %q for deletion", agent.Name), err,
				agentIdentityIDs(agent))
			continue
		}
		detail.Name = agent.Name
		// If either read identifies a voice agent, keep voice teardown first.
		if strings.EqualFold(agent.EffectiveKind(), agents.KindVoice) {
			detail.Versions.Latest.Definition.Kind = agents.KindVoice
		} else if detail.EffectiveKind() == "" {
			detail.Kind = agent.EffectiveKind()
		}
		hasVoiceAgent = hasVoiceAgent || strings.EqualFold(detail.EffectiveKind(), agents.KindVoice)
		recordBlueprintOwners(blueprintOwners, *detail)
		listed[agent.Name] = agent
		candidates = append(candidates, *detail)
	}

	if hasVoiceAgent && ctx.Err() == nil {
		progress("Warning: azd does not remove voice agent telephony bindings. See " + voiceCleanupGuide)
	}
	for _, agent := range agents.DeletionOrder(candidates) {
		if err := ctx.Err(); err != nil {
			return err
		}
		listEntry := listed[agent.Name]
		if reason := skipProjectAgent(agent, listEntry, blueprintOwners); reason != "" {
			progress(fmt.Sprintf("Warning: Skipped agent %q: %s.", agent.Name, reason))
			continue
		}
		if _, err := client.Delete(ctx, agent.Name, true); err != nil && !agents.IsNotFound(err) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			warnAgentCleanup(progress, fmt.Sprintf("Could not delete agent %q", agent.Name), err,
				agentIdentityIDs(agent, listEntry))
		}
	}
	return ctx.Err()
}

func skipProjectAgent(agent, listed agents.Agent, blueprintOwners map[string]string) string {
	if agent.IsDigitalWorker() || listed.IsDigitalWorker() {
		return "it is a Digital Worker"
	}
	// A blueprint reference can be used outside this project. Check both
	// snapshots for references and for blueprints shared within this project.
	for _, snapshot := range []agents.Agent{agent, listed} {
		if snapshot.BlueprintReference != nil || snapshot.Versions.Latest.BlueprintReference != nil ||
			slices.ContainsFunc(agentBlueprintIDs(snapshot), func(id string) bool { return blueprintOwners[id] == "" }) {
			return "it uses a shared or explicitly referenced identity blueprint"
		}
	}
	switch strings.ToLower(agent.EffectiveKind()) {
	case agents.KindHosted, agents.KindPrompt, agents.KindVoice, agents.KindWorkflow:
		return ""
	default:
		return "its agent kind is not supported for automatic cleanup"
	}
}

func recordBlueprintOwners(owners map[string]string, agent agents.Agent) {
	for _, id := range agentBlueprintIDs(agent) {
		if owner, found := owners[id]; found && owner != agent.Name {
			owners[id] = "" // More than one agent uses this blueprint.
		} else {
			owners[id] = agent.Name
		}
	}
}

func agentBlueprintIDs(agent agents.Agent) []string {
	var ids []string
	for _, identity := range []*agents.Identity{agent.Blueprint, agent.Versions.Latest.Blueprint} {
		if identity != nil {
			ids = append(ids, identity.ClientID, identity.PrincipalID)
		}
	}
	for _, ref := range []*agents.BlueprintReference{agent.BlueprintReference, agent.Versions.Latest.BlueprintReference} {
		if ref != nil {
			ids = append(ids, ref.BlueprintID)
		}
	}
	for i, id := range ids {
		ids[i] = strings.ToLower(strings.TrimSpace(id))
	}
	return slices.DeleteFunc(ids, func(id string) bool { return id == "" })
}

func agentIdentityIDs(records ...agents.Agent) []string {
	var ids []string
	for _, agent := range records {
		for _, identity := range []*agents.Identity{agent.InstanceIdentity, agent.Versions.Latest.InstanceIdentity} {
			if identity != nil {
				ids = append(ids, identity.ClientID, identity.PrincipalID)
			}
		}
	}
	return ids
}

func (p *FoundryProvisioningProvider) savedAgentIdentityIDs(endpoint string) []string {
	var ids []string
	for key, value := range p.synthesisEnv {
		prefix, found := strings.CutSuffix(key, "_PROJECT_ENDPOINT")
		if found && strings.HasPrefix(prefix, "AGENT_") && sameExistingProjectEndpoint(value, endpoint) {
			ids = append(ids, p.synthesisEnv[prefix+"_INSTANCE_IDENTITY_CLIENT_ID"],
				p.synthesisEnv[prefix+"_INSTANCE_IDENTITY_PRINCIPAL_ID"])
		}
	}
	return ids
}

func warnAgentCleanup(progress grpcbroker.ProgressFunc, message string, err error, ids []string) {
	if response, ok := errors.AsType[*azcore.ResponseError](err); ok {
		message += fmt.Sprintf(" (HTTP %d)", response.StatusCode)
	} else if errors.Is(err, context.DeadlineExceeded) {
		message += " (timed out)"
	}
	// Only render validated Entra IDs, never response bodies or arbitrary saved values.
	var knownIDs []string
	for _, id := range ids {
		if parsed, err := uuid.Parse(strings.TrimSpace(id)); err == nil && parsed != uuid.Nil {
			knownIDs = append(knownIDs, parsed.String())
		}
	}
	if len(knownIDs) > 0 {
		slices.Sort(knownIDs)
		message += ". Known Entra IDs: " + strings.Join(slices.Compact(knownIDs), ", ")
	}
	progress("Warning: " + message + ". Review leftover identities: " + entraCleanupGuide)
}
