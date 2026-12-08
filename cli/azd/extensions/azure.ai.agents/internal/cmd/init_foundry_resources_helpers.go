// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/inittelemetry"
	"azureaiagent/internal/pkg/azure"
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"

	"azure.ai.projects/synthesis"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	armcognitiveservices "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cognitiveservices/armcognitiveservices/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerregistry/armcontainerregistry/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources/v4"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/azure/azure-dev/cli/azd/pkg/ux"
	"github.com/azure/azure-dev/cli/shared/foundry/access"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FoundryProjectInfo holds information about a discovered or parsed Foundry project.
// This is the unified type used by both init flows.
type FoundryProjectInfo struct {
	SubscriptionId    string
	ResourceGroupName string
	AccountName       string
	ProjectName       string
	Location          string // may be empty when parsed from resource ID alone
	ResourceId        string // full ARM resource ID
	ProjectEndpoint   string
	OpenAIEndpoint    string
	// NetworkInjected is true when the owning Foundry account has VNET network
	// injection (agent scenario); used to disable remote build.
	NetworkInjected bool
	PrincipalId     string
}

// Endpoint returns the resolved data-plane endpoint when available.
// Resource IDs without metadata retain name-based compatibility URLs.
func (p *FoundryProjectInfo) Endpoint() string {
	if p != nil && p.ProjectEndpoint != "" {
		return p.ProjectEndpoint
	}
	if p == nil || p.AccountName == "" || p.ProjectName == "" {
		return ""
	}
	return fmt.Sprintf("https://%s.services.ai.azure.com/api/projects/%s", p.AccountName, p.ProjectName)
}

func (p *FoundryProjectInfo) openAIEndpoint() string {
	if p.OpenAIEndpoint != "" {
		return p.OpenAIEndpoint
	}
	return fmt.Sprintf("https://%s.openai.azure.com/", p.AccountName)
}

type foundryConnectionsLoader func(
	context.Context,
	azcore.TokenCredential,
	string,
) ([]azure.Connection, error)

func listFoundryProjectConnections(
	ctx context.Context,
	credential azcore.TokenCredential,
	projectEndpoint string,
) ([]azure.Connection, error) {
	client, err := azure.NewFoundryProjectsClient(projectEndpoint, credential)
	if err != nil {
		return nil, fmt.Errorf("creating Foundry projects client: %w", err)
	}
	conns, err := client.GetAllConnections(ctx)
	if err != nil {
		return nil, exterrors.ServiceFromAzure(err, exterrors.OpListFoundryConnections)
	}
	return conns, nil
}

func verifyFoundryProjectConnection(
	ctx context.Context,
	credential azcore.TokenCredential,
	project FoundryProjectInfo,
	connectionRef string,
	load foundryConnectionsLoader,
) error {
	connections, err := load(ctx, credential, project.Endpoint())
	if err != nil {
		return fmt.Errorf("listing connections on project %q: %w", project.ProjectName, err)
	}
	for _, connection := range connections {
		if connection.Name == connectionRef || connection.ID == connectionRef {
			return nil
		}
	}
	return fmt.Errorf("connection %q was not found on project %q", connectionRef, project.ProjectName)
}

// FoundryDeploymentInfo holds information about an existing model deployment in a Foundry project.
type FoundryDeploymentInfo struct {
	Name        string
	ModelName   string
	ModelFormat string
	Version     string
	SkuName     string
	SkuCapacity int
}

const foundryProjectResourceType = "Microsoft.CognitiveServices/accounts/projects"

const foundryProjectNameEnvKey = "AZURE_AI_PROJECT_NAME"

// setEnvValue sets a single environment variable in the azd environment.
func setEnvValue(ctx context.Context, azdClient *azdext.AzdClient, envName, key, value string) error {
	_, err := azdClient.Environment().SetValue(ctx, &azdext.SetEnvRequest{
		EnvName: envName,
		Key:     key,
		Value:   value,
	})
	if err != nil {
		return fmt.Errorf("failed to set environment variable %s: %w", key, err)
	}

	return nil
}

// getEnvValue retrieves a single environment variable value. Returns empty string if not found.
func getEnvValue(ctx context.Context, azdClient *azdext.AzdClient, envName, key string) (string, error) {
	envValues, err := azdClient.Environment().GetValues(ctx, &azdext.GetEnvironmentRequest{
		Name: envName,
	})
	if err != nil {
		return "", fmt.Errorf("failed to get environment values: %w", err)
	}

	for _, kv := range envValues.KeyValues {
		if kv.Key == key {
			return kv.Value, nil
		}
	}
	return "", nil
}

var foundryProjectNameRegex = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{2,31}$`)

func validateNewFoundryProjectName(name string) error {
	if foundryProjectNameRegex.MatchString(name) {
		return nil
	}

	return exterrors.Validation(
		exterrors.CodeInvalidParameter,
		fmt.Sprintf(
			"invalid Foundry project name %q: use 3-32 letters, "+
				"numbers, or hyphens, starting with a letter or number",
			name,
		),
		"enter a valid Foundry project name and retry",
	)
}

func ensureNewFoundryProjectName(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	envName string,
) error {
	configuredName, err := getEnvValue(ctx, azdClient, envName, foundryProjectNameEnvKey)
	if err != nil {
		return err
	}

	defaultName := ""
	if foundryProjectNameRegex.MatchString(configuredName) {
		defaultName = configuredName
	} else if foundryProjectNameRegex.MatchString(envName) {
		defaultName = envName
	}

	request := &azdext.PromptRequest{
		Options: &azdext.PromptOptions{
			Message: "Enter a name for the new Foundry project",
			HelpMessage: "Use 3-32 letters, numbers, or hyphens. " +
				"The name must start with a letter or number.",
			Required:        true,
			RequiredMessage: "A Foundry project name is required.",
			ValidationMessage: "Use 3-32 letters, numbers, or hyphens, " +
				"starting with a letter or number.",
			DefaultValue: defaultName,
		},
	}

	for {
		response, err := azdClient.Prompt().Prompt(ctx, request)
		if err != nil {
			if exterrors.IsCancellation(err) {
				return exterrors.Cancelled("Foundry project name prompt was cancelled")
			}
			return exterrors.FromPrompt(err, "failed to prompt for Foundry project name")
		}

		if err := validateNewFoundryProjectName(response.Value); err == nil {
			return setEnvValue(
				ctx,
				azdClient,
				envName,
				foundryProjectNameEnvKey,
				response.Value,
			)
		} else {
			writeValidationRetryError(err)
		}

		request.Options.DefaultValue = ""
		request.Options.Message = "Enter a valid name for the new Foundry project"
	}
}

// projectResourceIdRegex is the precompiled regex for parsing Foundry project ARM resource IDs.
var projectResourceIdRegex = regexp.MustCompile(
	`^/subscriptions/([^/]+)/resourceGroups/([^/]+)/providers/Microsoft\.CognitiveServices/accounts/([^/]+)/projects/([^/]+)$`,
)

// extractProjectDetails parses an ARM resource ID into a FoundryProjectInfo.
func extractProjectDetails(projectResourceId string) (*FoundryProjectInfo, error) {
	matches := projectResourceIdRegex.FindStringSubmatch(projectResourceId)
	if matches == nil || len(matches) != 5 {
		return nil, fmt.Errorf(
			"the given Microsoft Foundry project ID does not match expected format: " +
				"/subscriptions/[SUBSCRIPTION_ID]/resourceGroups/[RESOURCE_GROUP]/providers/" +
				"Microsoft.CognitiveServices/accounts/[ACCOUNT_NAME]/projects/[PROJECT_NAME]",
		)
	}

	return &FoundryProjectInfo{
		SubscriptionId:    matches[1],
		ResourceGroupName: matches[2],
		AccountName:       matches[3],
		ProjectName:       matches[4],
		ResourceId:        projectResourceId,
	}, nil
}

// extractSubscriptionId extracts the subscription ID from an Azure resource ID.
func extractSubscriptionId(resourceId string) string {
	parts := strings.Split(resourceId, "/")
	for i, part := range parts {
		if strings.EqualFold(part, "subscriptions") && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

// extractResourceGroup extracts the resource group name from an Azure resource ID.
func extractResourceGroup(resourceId string) string {
	parts := strings.Split(resourceId, "/")
	for i, part := range parts {
		if strings.EqualFold(part, "resourceGroups") && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

func foundryProjectInfoFromResource(resource *armresources.GenericResourceExpanded) (*FoundryProjectInfo, bool) {
	if resource == nil || resource.ID == nil || *resource.ID == "" {
		return nil, false
	}

	project, err := extractProjectDetails(*resource.ID)
	if err != nil {
		return nil, false
	}

	if resource.Location != nil {
		project.Location = *resource.Location
	}

	return project, true
}

func updateFoundryProjectInfo(project *FoundryProjectInfo, resource *armcognitiveservices.Project) {
	if project == nil || resource == nil {
		return
	}

	if resource.ID != nil && *resource.ID != "" {
		project.ResourceId = *resource.ID
	}

	if resource.Name != nil && *resource.Name != "" {
		if idx := strings.LastIndex(*resource.Name, "/"); idx != -1 {
			project.ProjectName = (*resource.Name)[idx+1:]
		} else {
			project.ProjectName = *resource.Name
		}
	}

	if resource.Location != nil {
		project.Location = *resource.Location
	}
	if resource.Identity != nil && resource.Identity.PrincipalID != nil {
		project.PrincipalId = *resource.Identity.PrincipalID
	}
}

// listFoundryProjects enumerates all Foundry projects in a subscription by listing
// subscription resources filtered to Foundry projects.
func listFoundryProjects(
	ctx context.Context,
	credential azcore.TokenCredential,
	subscriptionId string,
) ([]FoundryProjectInfo, error) {
	resourcesClient, err := armresources.NewClient(subscriptionId, credential, azure.NewArmClientOptions())
	if err != nil {
		return nil, fmt.Errorf("failed to create resources client: %w", err)
	}

	var results []FoundryProjectInfo

	pager := resourcesClient.NewListPager(&armresources.ClientListOptions{
		Filter: new(fmt.Sprintf("resourceType eq '%s'", foundryProjectResourceType)),
	})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list Foundry projects: %w", err)
		}

		for _, resource := range page.Value {
			if project, ok := foundryProjectInfoFromResource(resource); ok {
				results = append(results, *project)
			}
		}
	}

	return results, nil
}

func getFoundryProject(
	ctx context.Context,
	credential azcore.TokenCredential,
	subscriptionId string,
	projectResourceId string,
) (*FoundryProjectInfo, error) {
	project, err := extractProjectDetails(projectResourceId)
	if err != nil {
		return nil, err
	}

	if !strings.EqualFold(project.SubscriptionId, subscriptionId) {
		return nil, fmt.Errorf("provided project resource ID does not match the selected subscription")
	}

	return hydrateFoundryProject(ctx, credential, project, azure.NewArmClientOptions())
}

func hydrateFoundryProject(
	ctx context.Context,
	credential azcore.TokenCredential,
	project *FoundryProjectInfo,
	options *arm.ClientOptions,
) (*FoundryProjectInfo, error) {
	id, err := arm.ParseResourceID(project.ResourceId)
	if err != nil {
		return nil, fmt.Errorf("parse Foundry project resource ID: %w", err)
	}
	metadata, err := synthesis.LookupFoundryProject(ctx, id, credential, options)
	if err != nil {
		if synthesis.IsFoundryProjectMetadataValidationError(err) {
			return nil, exterrors.Validation(
				exterrors.CodeInvalidParameter,
				err.Error(),
				"verify the selected Foundry project metadata and retry",
			)
		}
		return nil, exterrors.ServiceFromAzure(err, exterrors.OpGetFoundryProject)
	}
	updateFoundryProjectInfo(project, &metadata.Project)
	project.ProjectEndpoint = metadata.Endpoint
	project.OpenAIEndpoint = metadata.OpenAIEndpoint
	if props := metadata.Account.Properties; props != nil {
		for _, injection := range props.NetworkInjections {
			if injection != nil && injection.Scenario != nil &&
				*injection.Scenario == armcognitiveservices.ScenarioTypeAgent {
				project.NetworkInjected = true
				break
			}
		}
	}
	return project, nil
}

// listProjectDeployments lists all model deployments in a Foundry account.
func listProjectDeployments(
	ctx context.Context,
	credential azcore.TokenCredential,
	subscriptionId, resourceGroup, accountName string,
) ([]FoundryDeploymentInfo, error) {
	deploymentsClient, err := armcognitiveservices.NewDeploymentsClient(subscriptionId, credential, azure.NewArmClientOptions())
	if err != nil {
		return nil, fmt.Errorf("failed to create deployments client: %w", err)
	}

	pager := deploymentsClient.NewListPager(resourceGroup, accountName, nil)
	var results []FoundryDeploymentInfo
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list deployments: %w", err)
		}
		for _, deployment := range page.Value {
			info := FoundryDeploymentInfo{}
			if deployment.Name != nil {
				info.Name = *deployment.Name
			}
			if deployment.Properties != nil && deployment.Properties.Model != nil {
				m := deployment.Properties.Model
				if m.Name != nil {
					info.ModelName = *m.Name
				}
				if m.Format != nil {
					info.ModelFormat = *m.Format
				}
				if m.Version != nil {
					info.Version = *m.Version
				}
			}
			if deployment.SKU != nil {
				if deployment.SKU.Name != nil {
					info.SkuName = *deployment.SKU.Name
				}
				if deployment.SKU.Capacity != nil {
					info.SkuCapacity = int(*deployment.SKU.Capacity)
				}
			}
			results = append(results, info)
		}
	}
	return results, nil
}

// normalizeLoginServer strips any scheme (https://, http://) and trailing slash,
// then lowercases a container registry endpoint for consistent comparison.
func normalizeLoginServer(endpoint string) string {
	for _, prefix := range []string{"https://", "http://"} {
		if len(endpoint) >= len(prefix) && strings.EqualFold(endpoint[:len(prefix)], prefix) {
			endpoint = endpoint[len(prefix):]
			break
		}
	}
	return strings.ToLower(strings.TrimRight(endpoint, "/"))
}

// listAcrResourceIds returns ARM resource IDs keyed by normalized ACR login server.
func listAcrResourceIds(
	ctx context.Context,
	credential azcore.TokenCredential,
	subscriptionId string,
) (map[string]string, error) {
	client, err := armcontainerregistry.NewRegistriesClient(subscriptionId, credential, azure.NewArmClientOptions())
	if err != nil {
		return nil, fmt.Errorf("failed to create container registry client: %w", err)
	}

	resourceIds := map[string]string{}
	pager := client.NewListPager(nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list registries: %w", err)
		}
		for _, registry := range page.Value {
			if registry.Properties != nil && registry.Properties.LoginServer != nil && registry.ID != nil {
				loginServer := strings.ToLower(normalizeLoginServer(*registry.Properties.LoginServer))
				resourceIds[loginServer] = *registry.ID
			}
		}
	}

	return resourceIds, nil
}

const acrPullRoleDefinitionID = "7f951dda-4ed3-4680-a7ca-43fe172d538d"

func hasAcrPullAssignment(
	ctx context.Context,
	credential azcore.TokenCredential,
	resourceID string,
	principalID string,
) (bool, error) {
	return access.HasAnyRoleAssignment(
		ctx,
		credential,
		principalID,
		[]string{acrPullRoleDefinitionID},
		resourceID,
		azure.NewArmClientOptions(),
	)
}

// configureFoundryProjectEnv sets all Foundry project environment variables and discovers
// ACR and AppInsights connections. This is the shared implementation used by both init flows.
// When skipACR is true, ACR connection discovery and configuration is skipped (used for code deploy).
// When bicepless is true, AppInsights is left to the provisioning provider; ACR is still configured
// for a container agent (skipACR false) so its endpoint is wired here when the project already has a
// registry connection, or the provider is signaled to create one on provision (the create-new path).
func configureFoundryProjectEnv(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	credential azcore.TokenCredential,
	envName string,
	project FoundryProjectInfo,
	subscriptionId string,
	acrConnection string,
	skipACR bool,
	bicepless bool,
) error {
	if err := validateAcrConnectionInput(acrConnection, skipACR, false); err != nil {
		return err
	}

	resourceId := project.ResourceId
	if resourceId == "" {
		resourceId = fmt.Sprintf(
			"/subscriptions/%s/resourceGroups/%s/providers/Microsoft.CognitiveServices/accounts/%s/projects/%s",
			project.SubscriptionId, project.ResourceGroupName, project.AccountName, project.ProjectName)
	}

	if err := setEnvValue(ctx, azdClient, envName, "AZURE_AI_PROJECT_ID", resourceId); err != nil {
		return err
	}

	if err := setEnvValue(ctx, azdClient, envName, "AZURE_RESOURCE_GROUP", project.ResourceGroupName); err != nil {
		return err
	}

	if err := setEnvValue(ctx, azdClient, envName, "AZURE_AI_ACCOUNT_NAME", project.AccountName); err != nil {
		return err
	}

	if err := setEnvValue(ctx, azdClient, envName, foundryProjectNameEnvKey, project.ProjectName); err != nil {
		return err
	}

	aiFoundryEndpoint := project.Endpoint()
	if err := setEnvValue(ctx, azdClient, envName, "FOUNDRY_PROJECT_ENDPOINT", aiFoundryEndpoint); err != nil {
		return err
	}

	if err := setEnvValue(ctx, azdClient, envName, "AZURE_OPENAI_ENDPOINT", project.openAIEndpoint()); err != nil {
		return err
	}

	if bicepless {
		// The provisioning provider owns ACR/AppInsights for a new project, but a
		// container agent on an existing project needs a registry it won't create.
		if skipACR {
			return setEnvValue(ctx, azdClient, envName, "AZD_FOUNDRY_ACR_MODE", "none")
		}
		return configureExistingProjectAcr(
			ctx, azdClient, credential, envName, project, subscriptionId, acrConnection,
		)
	}

	// Discover and configure connections (ACR, AppInsights)
	foundryClient, err := azure.NewFoundryProjectsClient(project.Endpoint(), credential)
	if err != nil {
		return fmt.Errorf("creating Foundry client: %w", err)
	}
	connections, err := foundryClient.GetAllConnections(ctx)
	if err != nil {
		fmt.Printf(
			"Could not get Microsoft Foundry project connections: %s. Please set connection environment variables manually.\n",
			exterrors.SafeErrorMessage(err),
		)
		return nil
	}

	var acrConnections []azure.Connection
	var appInsightsConnections []azure.Connection
	for _, conn := range connections {
		switch conn.Type {
		case azure.ConnectionTypeContainerRegistry:
			if !skipACR {
				acrConnections = append(acrConnections, conn)
			}
		case azure.ConnectionTypeAppInsights:
			connWithCreds, err := foundryClient.GetConnectionWithCredentials(ctx, conn.Name)
			if err != nil {
				fmt.Printf(
					"Could not get full details for Application Insights connection '%s': %s\n",
					conn.Name,
					exterrors.SafeErrorMessage(err),
				)
				continue
			}
			if connWithCreds != nil {
				conn = *connWithCreds
			}
			appInsightsConnections = append(appInsightsConnections, conn)
		}
	}

	if !skipACR {
		if err := configureAcrConnection(
			ctx, azdClient, credential, envName, subscriptionId, acrConnections, acrConnection,
		); err != nil {
			return err
		}
	} else if err := setEnvValue(ctx, azdClient, envName, "AZD_FOUNDRY_ACR_MODE", "none"); err != nil {
		return err
	}

	if err := configureAppInsightsConnection(ctx, azdClient, envName, appInsightsConnections); err != nil {
		return err
	}

	return nil
}

// configureExistingProjectAcr discovers the ACR connections on an existing
// Foundry project and runs the ACR selection/question for a container agent in
// the bicepless flow.
func configureExistingProjectAcr(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	credential azcore.TokenCredential,
	envName string,
	project FoundryProjectInfo,
	subscriptionId string,
	acrConnection string,
) error {
	return configureExistingProjectAcrWithConnectionsLoader(
		ctx, azdClient, credential, envName, project, subscriptionId, acrConnection, listFoundryProjectConnections,
	)
}

func configureExistingProjectAcrWithConnectionsLoader(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	credential azcore.TokenCredential,
	envName string,
	project FoundryProjectInfo,
	subscriptionId string,
	acrConnection string,
	loadConnections foundryConnectionsLoader,
) error {
	var acrConnections []azure.Connection
	connections, err := loadConnections(ctx, credential, project.Endpoint())
	if err != nil {
		return fmt.Errorf("listing connections on project %q: %w", project.ProjectName, err)
	}
	for _, conn := range connections {
		if conn.Type == azure.ConnectionTypeContainerRegistry {
			acrConnections = append(acrConnections, conn)
		}
	}

	return configureAcrConnectionWithPrincipal(
		ctx, azdClient, credential, envName, subscriptionId, acrConnections, acrConnection, project.PrincipalId,
	)
}

// configureAcrConnection handles ACR connection selection and env var setting.
func configureAcrConnection(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	credential azcore.TokenCredential,
	envName string,
	subscriptionId string,
	acrConnections []azure.Connection,
	acrConnection string,
) error {
	return configureAcrConnectionWithPrincipal(
		ctx, azdClient, credential, envName, subscriptionId, acrConnections, acrConnection, "",
	)
}

func configureAcrConnectionWithPrincipal(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	credential azcore.TokenCredential,
	envName string,
	subscriptionId string,
	acrConnections []azure.Connection,
	acrConnection string,
	projectPrincipalID string,
) error {
	return configureAcrConnectionWithRegistryLoader(
		ctx, azdClient, credential, envName, subscriptionId, acrConnections, acrConnection, listAcrResourceIds,
		projectPrincipalID,
	)
}

type acrRegistryLoader func(context.Context, azcore.TokenCredential, string) (map[string]string, error)

type validatedAcrConnection struct {
	connection azure.Connection
	resourceId string
}

func configureAcrConnectionWithRegistryLoader(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	credential azcore.TokenCredential,
	envName string,
	subscriptionId string,
	acrConnections []azure.Connection,
	acrConnection string,
	loadRegistries acrRegistryLoader,
	projectPrincipalIDs ...string,
) error {
	previousValues, err := azdClient.Environment().GetValues(ctx, &azdext.GetEnvironmentRequest{Name: envName})
	if err != nil {
		return fmt.Errorf("reading existing ACR ownership state: %w", err)
	}
	previous := make(map[string]string, len(previousValues.KeyValues))
	for _, value := range previousValues.KeyValues {
		previous[value.Key] = strings.TrimSpace(value.Value)
	}
	resourceIds, err := loadRegistries(ctx, credential, subscriptionId)
	if err != nil {
		return fmt.Errorf("listing container registries for connection validation: %w", err)
	}

	validatedConnections := make([]validatedAcrConnection, 0, len(acrConnections))
	for _, connection := range acrConnections {
		loginServer := normalizeLoginServer(connection.Target)
		resourceId, found := resourceIds[strings.ToLower(loginServer)]
		if !found {
			fmt.Printf(
				"Skipping container registry connection %s because %s does not reference an existing registry "+
					"in the selected subscription.\n",
				connection.Name, connection.Target,
			)
			continue
		}
		validatedConnections = append(validatedConnections, validatedAcrConnection{
			connection: connection,
			resourceId: resourceId,
		})
	}
	slices.SortFunc(validatedConnections, func(a, b validatedAcrConnection) int {
		if result := strings.Compare(
			strings.ToLower(a.connection.Name),
			strings.ToLower(b.connection.Name),
		); result != 0 {
			return result
		}
		if result := strings.Compare(a.connection.Name, b.connection.Name); result != 0 {
			return result
		}
		return strings.Compare(
			normalizeLoginServer(a.connection.Target),
			normalizeLoginServer(b.connection.Target),
		)
	})

	persistedConnection, err := getEnvValue(
		ctx, azdClient, envName, "AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
	)
	if err != nil {
		return err
	}
	persistedEndpoint, err := getEnvValue(
		ctx, azdClient, envName, "AZURE_CONTAINER_REGISTRY_ENDPOINT",
	)
	if err != nil {
		return err
	}
	persistedResourceId, err := getEnvValue(
		ctx, azdClient, envName, "AZURE_CONTAINER_REGISTRY_RESOURCE_ID",
	)
	if err != nil {
		return err
	}

	var selectedConnection *validatedAcrConnection
	if acrConnection != "" {
		selectedConnection = findValidatedAcrConnectionByName(validatedConnections, acrConnection)
		if selectedConnection == nil {
			return exterrors.Validation(
				exterrors.CodeInvalidParameter,
				fmt.Sprintf("container registry connection %q was not found or is not valid", acrConnection),
				"pass --acr-connection with the name of a valid Foundry Azure Container Registry connection",
			)
		}
	} else if persistedConnection != "" {
		selectedConnection = findValidatedAcrConnectionByName(validatedConnections, persistedConnection)
	}
	if selectedConnection == nil && persistedEndpoint != "" {
		selectedConnection = findValidatedAcrConnectionByEndpoint(validatedConnections, persistedEndpoint)
	}
	if selectedConnection == nil && persistedResourceId != "" {
		for i := range validatedConnections {
			if strings.EqualFold(validatedConnections[i].resourceId, persistedResourceId) {
				selectedConnection = &validatedConnections[i]
				break
			}
		}
	}

	if selectedConnection == nil && acrConnection == "" {
		loginServer := normalizeLoginServer(persistedEndpoint)
		resourceId, found := resourceIds[strings.ToLower(loginServer)]
		if !found && persistedResourceId != "" {
			for candidate, candidateResourceId := range resourceIds {
				if strings.EqualFold(candidateResourceId, persistedResourceId) {
					loginServer = candidate
					resourceId = candidateResourceId
					found = true
					break
				}
			}
		}
		if found {
			fmt.Printf("Using configured container registry: %s\n", loginServer)
			if err := setEnvValue(
				ctx, azdClient, envName, "AZURE_AI_PROJECT_ACR_CONNECTION_NAME", "",
			); err != nil {
				return err
			}
			if err := setEnvValue(
				ctx, azdClient, envName, "AZURE_CONTAINER_REGISTRY_ENDPOINT", loginServer,
			); err != nil {
				return err
			}
			if err := setEnvValue(
				ctx, azdClient, envName, "AZURE_CONTAINER_REGISTRY_RESOURCE_ID", resourceId,
			); err != nil {
				return err
			}
			assigned := false
			if len(projectPrincipalIDs) > 0 && projectPrincipalIDs[0] != "" {
				assigned, err = hasAcrPullAssignment(ctx, credential, resourceId, projectPrincipalIDs[0])
				if err != nil {
					return fmt.Errorf("check existing AcrPull assignment: %w", err)
				}
			}
			mode := "reuse-connect"
			previousConnection := validatedAcrConnection{
				connection: azure.Connection{Name: persistedConnection},
				resourceId: resourceId,
			}
			if shouldPreserveCreatedAcrMode(previous, previousConnection) {
				mode = "create"
			}
			if err := setEnvValue(
				ctx, azdClient, envName, "AZD_FOUNDRY_ACR_PULL_ASSIGNED", fmt.Sprint(assigned),
			); err != nil {
				return err
			}
			if err := setEnvValue(ctx, azdClient, envName, "AZD_FOUNDRY_ACR_MODE", mode); err != nil {
				return err
			}
			if err := updatePendingACRSignal(ctx, azdClient, envName, true); err != nil {
				log.Printf("warning: failed to update acr provision signal: %v", err)
			}
			return nil
		}
	}

	if len(validatedConnections) == 0 {
		fmt.Println("\n" +
			"An Azure Container Registry (ACR) is required\n\n" +
			"Foundry Hosted Agents need an Azure Container Registry to store container images before deployment.\n\n" +
			"You can:\n" +
			"  • Use an existing ACR\n" +
			"  • Or create a new one from the template during 'azd up'\n\n" +
			"Learn more: " + output.WithLinkFormat("https://aka.ms/azdaiagent/docs"))

		if azdext.DetectInteractive().NoPrompt {
			fmt.Println("No prompt mode enabled; a new container registry will be created during provisioning.")
			for _, key := range []string{
				"AZURE_CONTAINER_REGISTRY_ENDPOINT",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID",
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
			} {
				if err := setEnvValue(ctx, azdClient, envName, key, ""); err != nil {
					return err
				}
			}
			if err := updatePendingACRSignal(ctx, azdClient, envName, false); err != nil {
				log.Printf("warning: failed to update acr provision signal: %v", err)
			}
			if err := setEnvValue(ctx, azdClient, envName, "AZD_FOUNDRY_ACR_MODE", "create"); err != nil {
				return err
			}
			if err := setEnvValue(ctx, azdClient, envName, "AZD_FOUNDRY_ACR_PULL_ASSIGNED", "false"); err != nil {
				return err
			}
			return nil
		}

		resp, err := azdClient.Prompt().Prompt(ctx, &azdext.PromptRequest{
			Options: &azdext.PromptOptions{
				Message:        "Enter your ACR login server (e.g., myregistry.azurecr.io), or leave blank to create a new one",
				IgnoreHintKeys: true,
			},
		})
		if err != nil {
			return fmt.Errorf("prompting for ACR endpoint: %w", err)
		}

		if resp.Value != "" {
			loginServer := normalizeLoginServer(resp.Value)
			resourceId, found := resourceIds[strings.ToLower(loginServer)]
			if !found {
				return fmt.Errorf("container registry with login server %q not found in subscription", loginServer)
			}

			if err := setEnvValue(ctx, azdClient, envName, "AZURE_CONTAINER_REGISTRY_ENDPOINT", loginServer); err != nil {
				return err
			}
			if err := setEnvValue(ctx, azdClient, envName, "AZURE_CONTAINER_REGISTRY_RESOURCE_ID", resourceId); err != nil {
				return err
			}
			if err := setEnvValue(ctx, azdClient, envName, "AZURE_AI_PROJECT_ACR_CONNECTION_NAME", ""); err != nil {
				return err
			}
			assigned := false
			if len(projectPrincipalIDs) > 0 && projectPrincipalIDs[0] != "" {
				assigned, err = hasAcrPullAssignment(ctx, credential, resourceId, projectPrincipalIDs[0])
				if err != nil {
					return fmt.Errorf("check existing AcrPull assignment: %w", err)
				}
			}
			if err := setEnvValue(ctx, azdClient, envName, "AZD_FOUNDRY_ACR_PULL_ASSIGNED", fmt.Sprint(assigned)); err != nil {
				return err
			}
			if err := updatePendingACRSignal(ctx, azdClient, envName, true); err != nil {
				log.Printf("warning: failed to update acr provision signal: %v", err)
			}
			if err := setEnvValue(ctx, azdClient, envName, "AZD_FOUNDRY_ACR_MODE", "reuse-connect"); err != nil {
				return err
			}
		} else {
			for _, key := range []string{
				"AZURE_CONTAINER_REGISTRY_ENDPOINT",
				"AZURE_CONTAINER_REGISTRY_RESOURCE_ID",
				"AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
			} {
				if err := setEnvValue(ctx, azdClient, envName, key, ""); err != nil {
					return err
				}
			}
			if err := updatePendingACRSignal(ctx, azdClient, envName, false); err != nil {
				log.Printf("warning: failed to update acr provision signal: %v", err)
			}
			if err := setEnvValue(ctx, azdClient, envName, "AZD_FOUNDRY_ACR_MODE", "create"); err != nil {
				return err
			}
			if err := setEnvValue(ctx, azdClient, envName, "AZD_FOUNDRY_ACR_PULL_ASSIGNED", "false"); err != nil {
				return err
			}
		}
		return nil
	}

	if selectedConnection != nil {
		fmt.Printf(
			"Using container registry connection: %s (%s)\n",
			selectedConnection.connection.Name,
			selectedConnection.connection.Target,
		)
	} else if len(validatedConnections) == 1 {
		selectedConnection = &validatedConnections[0]
		fmt.Printf(
			"Using container registry connection: %s (%s)\n",
			selectedConnection.connection.Name,
			selectedConnection.connection.Target,
		)
	} else if azdext.DetectInteractive().NoPrompt {
		selectedConnection = &validatedConnections[0]
		fmt.Printf(
			"No prompt mode enabled; using the first container registry connection by name: %s (%s)\n",
			selectedConnection.connection.Name,
			selectedConnection.connection.Target,
		)
	} else {
		fmt.Printf("Found %d container registry connections:\n", len(validatedConnections))

		choices := make([]*azdext.SelectChoice, len(validatedConnections))
		for i, validated := range validatedConnections {
			choices[i] = &azdext.SelectChoice{
				Label: validated.connection.Name,
				Value: fmt.Sprintf("%d", i),
			}
		}

		defaultIndex := int32(0)
		selectResp, err := azdClient.Prompt().Select(ctx, &azdext.SelectRequest{
			Options: &azdext.SelectOptions{
				Message:       "Select a container registry connection to use for this agent",
				Choices:       choices,
				SelectedIndex: &defaultIndex,
			},
		})
		if err != nil {
			return fmt.Errorf("failed to prompt for connection selection: %w", err)
		}
		if selectResp.Value == nil ||
			int(*selectResp.Value) < 0 ||
			int(*selectResp.Value) >= len(validatedConnections) {
			return fmt.Errorf("container registry selection returned an invalid index")
		}
		selectedConnection = &validatedConnections[int(*selectResp.Value)]
	}

	if err := setEnvValue(
		ctx,
		azdClient,
		envName,
		"AZURE_AI_PROJECT_ACR_CONNECTION_NAME",
		selectedConnection.connection.Name,
	); err != nil {
		return err
	}
	if err := setEnvValue(
		ctx,
		azdClient,
		envName,
		"AZURE_CONTAINER_REGISTRY_ENDPOINT",
		normalizeLoginServer(selectedConnection.connection.Target),
	); err != nil {
		return err
	}
	if err := setEnvValue(
		ctx,
		azdClient,
		envName,
		"AZURE_CONTAINER_REGISTRY_RESOURCE_ID",
		selectedConnection.resourceId,
	); err != nil {
		return err
	}
	if err := updatePendingACRSignal(ctx, azdClient, envName, true); err != nil {
		log.Printf("warning: failed to update acr provision signal: %v", err)
	}
	if err := setEnvValue(ctx, azdClient, envName, "AZD_FOUNDRY_ACR_MODE", "already-connected"); err != nil {
		return err
	}
	if shouldPreserveCreatedAcrMode(previous, *selectedConnection) {
		if err := setEnvValue(ctx, azdClient, envName, "AZD_FOUNDRY_ACR_MODE", "create"); err != nil {
			return err
		}
	}
	if err := setEnvValue(ctx, azdClient, envName, "AZD_FOUNDRY_ACR_PULL_ASSIGNED", "true"); err != nil {
		return err
	}

	return nil
}

func findValidatedAcrConnectionByName(
	connections []validatedAcrConnection,
	name string,
) *validatedAcrConnection {
	for i := range connections {
		if strings.EqualFold(connections[i].connection.Name, name) {
			return &connections[i]
		}
	}
	return nil
}

func findValidatedAcrConnectionByEndpoint(
	connections []validatedAcrConnection,
	endpoint string,
) *validatedAcrConnection {
	normalized := normalizeLoginServer(endpoint)
	for i := range connections {
		if strings.EqualFold(normalizeLoginServer(connections[i].connection.Target), normalized) {
			return &connections[i]
		}
	}
	return nil
}

func shouldPreserveCreatedAcrMode(previous map[string]string, selected validatedAcrConnection) bool {
	if previous["AZD_FOUNDRY_ACR_MODE"] != "create" {
		return false
	}
	resourceID := strings.TrimSuffix(strings.TrimSpace(selected.resourceId), "/")
	previousResourceID := strings.TrimSuffix(previous["AZURE_CONTAINER_REGISTRY_RESOURCE_ID"], "/")
	if resourceID == "" || !strings.EqualFold(resourceID, previousResourceID) {
		return false
	}
	registry, err := arm.ParseResourceID(resourceID)
	if err != nil || registry.ResourceType.String() != "Microsoft.ContainerRegistry/registries" {
		return false
	}
	if !resourceGroupIDMatches(
		previous["AZD_FOUNDRY_RESOURCE_GROUP_ID"], registry.SubscriptionID, registry.ResourceGroupName) {
		return false
	}
	return registry.Name != "" && strings.EqualFold(selected.connection.Name, registry.Name+"-conn")
}

func resourceGroupIDMatches(resourceID, subscriptionID, resourceGroup string) bool {
	wanted := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s", subscriptionID, resourceGroup)
	return resourceID != "" && strings.EqualFold(strings.TrimSuffix(resourceID, "/"), wanted)
}

// tracingOverviewURL points to an overview of agent tracing/telemetry behavior.
const tracingOverviewURL = "https://aka.ms/tracing-overview"

// disableTracingURL points to guidance on disabling agent tracing/telemetry.
const disableTracingURL = "https://aka.ms/disable-tracing"

// tracingDisclaimer returns the telemetry/tracing disclaimer shown during init
// wherever Application Insights is connected or added. The body is rendered in a
// muted (gray) style. The "Learn more" label renders as a clickable hyperlink to
// tracingOverviewURL (and as the plain URL in non-terminal output), and
// disableTracingURL renders as a clickable hyperlink in a terminal and as the
// plain URL in non-terminal output.
func tracingDisclaimer() string {
	return output.WithGrayFormat(
		"When using Hosted Agents apply appropriate safeguards. "+
			"You are responsible for managing all data that may flow outside "+
			"your organization's compliance and geographic boundaries. "+
			"Use third-party systems at your own risk. ") +
		output.WithHyperlink(tracingOverviewURL, "Learn more") +
		output.WithGrayFormat(
			". When AppInsights is enabled, this project logs traces to help "+
				"you monitor your agents. Certain project members may be able to "+
				"view user data. See ") +
		output.WithHyperlink(disableTracingURL, disableTracingURL) +
		output.WithGrayFormat(".")
}

// configureAppInsightsConnection handles AppInsights connection selection and env var setting.
func configureAppInsightsConnection(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	envName string,
	appInsightsConnections []azure.Connection,
) error {
	// Show the tracing/telemetry disclaimer once, before any branch, since each
	// path below connects or adds an Application Insights resource.
	fmt.Println(tracingDisclaimer())
	fmt.Println()

	if len(appInsightsConnections) == 0 {
		fmt.Println(
			"Application Insights (optional)\n\n" +
				"Enable telemetry to collect logs, traces, and diagnostics for this agent.\n\n" +
				"You can:\n" +
				"  • Use an existing Application Insights resource\n" +
				"  • Or create a new one during 'azd up'\n\n" +
				"Docs: " + output.WithLinkFormat("https://aka.ms/azdaiagent/docs"))

		resourceIdResp, err := azdClient.Prompt().Prompt(ctx, &azdext.PromptRequest{
			Options: &azdext.PromptOptions{
				Message:        "Enter your Application Insights resource ID, or leave blank to create a new one",
				IgnoreHintKeys: true,
			},
		})
		if err != nil {
			return fmt.Errorf("prompting for Application Insights resource ID: %w", err)
		}

		if resourceIdResp.Value != "" {
			if err := setEnvValue(ctx, azdClient, envName, "APPLICATIONINSIGHTS_RESOURCE_ID", resourceIdResp.Value); err != nil {
				return err
			}

			connStrResp, err := azdClient.Prompt().Prompt(ctx, &azdext.PromptRequest{
				Options: &azdext.PromptOptions{
					Message:        "Enter your Application Insights connection string",
					IgnoreHintKeys: true,
				},
			})
			if err != nil {
				return fmt.Errorf("prompting for Application Insights connection string: %w", err)
			}

			if connStrResp.Value != "" {
				if err := setEnvValue(ctx, azdClient, envName, "APPLICATIONINSIGHTS_CONNECTION_STRING", connStrResp.Value); err != nil {
					return err
				}
			}
			if err := updatePendingAppInsightsSignal(ctx, azdClient, envName, true); err != nil {
				log.Printf("warning: failed to update app_insights provision signal: %v", err)
			}
		} else {
			if err := updatePendingAppInsightsSignal(ctx, azdClient, envName, false); err != nil {
				log.Printf("warning: failed to update app_insights provision signal: %v", err)
			}
		}
		return nil
	}

	var selectedConnection *azure.Connection

	if len(appInsightsConnections) == 1 {
		selectedConnection = &appInsightsConnections[0]
		fmt.Printf("Using Application Insights connection: %s (%s)\n", selectedConnection.Name, selectedConnection.Target)
	} else {
		fmt.Printf("Found %d Application Insights connections:\n", len(appInsightsConnections))

		choices := make([]*azdext.SelectChoice, len(appInsightsConnections))
		for i, conn := range appInsightsConnections {
			choices[i] = &azdext.SelectChoice{
				Label: conn.Name,
				Value: fmt.Sprintf("%d", i),
			}
		}

		defaultIndex := int32(0)
		selectResp, err := azdClient.Prompt().Select(ctx, &azdext.SelectRequest{
			Options: &azdext.SelectOptions{
				Message:       "Select an Application Insights connection to use for this agent",
				Choices:       choices,
				SelectedIndex: &defaultIndex,
			},
		})
		if err != nil {
			return fmt.Errorf("failed to prompt for connection selection: %w", err)
		}
		selectedConnection = &appInsightsConnections[int(*selectResp.Value)]
	}

	if selectedConnection != nil {
		if err := setEnvValue(ctx, azdClient, envName, "APPLICATIONINSIGHTS_CONNECTION_NAME", selectedConnection.Name); err != nil {
			return err
		}
		if err := setEnvValue(
			ctx, azdClient, envName, "APPLICATIONINSIGHTS_CONNECTION_STRING", selectedConnection.Credentials.Key,
		); err != nil {
			return err
		}
		if err := updatePendingAppInsightsSignal(ctx, azdClient, envName, true); err != nil {
			log.Printf("warning: failed to update app_insights provision signal: %v", err)
		}
	}

	return nil
}

// --- Shared project/environment/context setup helpers ---

// createNewEnvironment creates a new azd environment with the given name via the azd workflow,
// then fetches and returns it. Both init flows use this same mechanism.
func createNewEnvironment(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	envName string,
) (*azdext.Environment, error) {
	if envName != "" {
		if existingEnv := getExistingEnvironment(ctx, envName, azdClient); existingEnv != nil {
			return existingEnv, nil
		}
	}

	envArgs := []string{"env", "new"}
	if envName != "" {
		envArgs = append(envArgs, envName)
	}

	workflow := &azdext.Workflow{
		Name: "env new",
		Steps: []*azdext.WorkflowStep{
			{Command: &azdext.WorkflowCommand{Args: envArgs}},
		},
	}

	_, err := azdClient.Workflow().Run(ctx, &azdext.RunWorkflowRequest{
		Workflow: workflow,
	})
	if err != nil {
		if exterrors.IsCancellation(err) {
			return nil, exterrors.Cancelled("environment creation was cancelled")
		}
		// The workflow may have created the environment on disk before returning
		// an "already exists" error (e.g. a concurrent process raced, or a previous
		// partial run left env files behind). Re-fetch so we can reuse it.
		if envName != "" && status.Code(err) == codes.AlreadyExists {
			if existingEnv := getExistingEnvironment(ctx, envName, azdClient); existingEnv != nil {
				return existingEnv, nil
			}
		}
		return nil, exterrors.Dependency(
			exterrors.CodeEnvironmentCreationFailed,
			fmt.Sprintf("failed to create new azd environment: %s", err),
			"run 'azd env new' manually to create an environment",
		)
	}

	// Re-fetch the environment after creation
	env := getExistingEnvironment(ctx, envName, azdClient)
	if env == nil {
		return nil, exterrors.Dependency(
			exterrors.CodeEnvironmentNotFound,
			"azd environment not found after creation",
			"run 'azd env new' to create an environment and try again",
		)
	}

	return env, nil
}

// loadAzureContext reads the current Azure context values (tenant, subscription, location)
// from the azd environment and returns a populated AzureContext. Missing values are left empty.
func loadAzureContext(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	envName string,
) (*azdext.AzureContext, error) {
	envValues, err := azdClient.Environment().GetValues(ctx, &azdext.GetEnvironmentRequest{
		Name: envName,
	})
	if err != nil {
		return nil, exterrors.Dependency(
			exterrors.CodeEnvironmentValuesFailed,
			fmt.Sprintf("failed to get environment values: %s", err),
			"run 'azd env get-values' to verify environment state",
		)
	}

	envValueMap := make(map[string]string)
	for _, value := range envValues.KeyValues {
		envValueMap[value.Key] = value.Value
	}

	// Prefer AZURE_AI_DEPLOYMENTS_LOCATION for model/project operations;
	// fall back to AZURE_LOCATION for backward compatibility.
	location := envValueMap["AZURE_AI_DEPLOYMENTS_LOCATION"]
	if location == "" {
		location = envValueMap["AZURE_LOCATION"]
	}

	return &azdext.AzureContext{
		Scope: &azdext.AzureScope{
			TenantId:       envValueMap["AZURE_TENANT_ID"],
			SubscriptionId: envValueMap["AZURE_SUBSCRIPTION_ID"],
			Location:       location,
		},
		Resources: []string{},
	}, nil
}

func missingInitAzureContextValues(azureContext *azdext.AzureContext) []string {
	var missing []string
	if azureContext == nil || azureContext.Scope == nil {
		return []string{"AZURE_SUBSCRIPTION_ID", "AZURE_LOCATION"}
	}
	if strings.TrimSpace(azureContext.Scope.SubscriptionId) == "" {
		missing = append(missing, "AZURE_SUBSCRIPTION_ID")
	}
	if strings.TrimSpace(azureContext.Scope.Location) == "" {
		missing = append(missing, "AZURE_LOCATION")
	}
	return missing
}

func shouldDeferInitAzureContext(noPrompt bool, azureContext *azdext.AzureContext) bool {
	return noPrompt && len(missingInitAzureContextValues(azureContext)) > 0
}

func configureDeferredInitAzureContext(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	envName string,
	azureContext *azdext.AzureContext,
	hasModelResources bool,
	preserveProjectState bool,
) error {
	missing := missingInitAzureContextValues(azureContext)
	fmt.Printf("%s", output.WithWarningFormat(
		"Missing Azure environment values: %s. Continuing because --no-prompt was specified.\n",
		strings.Join(missing, ", "),
	))
	fmt.Println(output.WithGrayFormat("Set the missing values before running azd provision or azd deploy:"))
	if slices.Contains(missing, "AZURE_SUBSCRIPTION_ID") {
		fmt.Println(output.WithGrayFormat("  azd env set AZURE_SUBSCRIPTION_ID <subscription-id>"))
	}
	if slices.Contains(missing, "AZURE_LOCATION") {
		fmt.Println(output.WithGrayFormat("  azd env set AZURE_LOCATION <region>"))
		fmt.Println(output.WithGrayFormat(
			"  # Optional: azd env set AZURE_AI_DEPLOYMENTS_LOCATION <region>",
		))
	}
	if hasModelResources {
		fmt.Printf("%s", output.WithWarningFormat(
			"Model resource configuration was deferred because model lookup requires the missing Azure values.\n",
		))
		fmt.Println(output.WithGrayFormat(
			"Set the missing values, then re-run init to resolve model deployments automatically.",
		))
		fmt.Println(output.WithGrayFormat(
			"To configure deployments manually, add a deployment under the " +
				"azure.ai.project service in azure.yaml, for example:",
		))
		fmt.Println(output.WithGrayFormat("  deployments:"))
		fmt.Println(output.WithGrayFormat("    - name: <deployment-name>"))
		fmt.Println(output.WithGrayFormat("      model:"))
		fmt.Println(output.WithGrayFormat("        name: <model-name>"))
		fmt.Println(output.WithGrayFormat("        format: OpenAI"))
		fmt.Println(output.WithGrayFormat("        version: <model-version>"))
		fmt.Println(output.WithGrayFormat("      sku:"))
		fmt.Println(output.WithGrayFormat("        name: GlobalStandard"))
		fmt.Println(output.WithGrayFormat("        capacity: 1"))
	}

	if preserveProjectState {
		if err := setEnvValue(
			ctx, azdClient, envName, "USE_EXISTING_AI_PROJECT", "true",
		); err != nil {
			return fmt.Errorf("failed to preserve existing project state: %w", err)
		}
		if err := updatePendingProjectSignal(ctx, azdClient, envName, true); err != nil {
			log.Printf("warning: failed to clear project provision signal: %v", err)
		}
	} else {
		if err := setEnvValue(ctx, azdClient, envName, "USE_EXISTING_AI_PROJECT", "false"); err != nil {
			return fmt.Errorf("failed to set USE_EXISTING_AI_PROJECT: %w", err)
		}
		if err := updatePendingProjectSignal(ctx, azdClient, envName, false); err != nil {
			log.Printf("warning: failed to update project provision signal: %v", err)
		}
	}

	return nil
}

func configureNewProjectForNoPrompt(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	envName string,
	azureContext *azdext.AzureContext,
	acrResourceID string,
) (azcore.TokenCredential, error) {
	newCred, err := ensureInitACRSubscription(ctx, azdClient, azureContext, envName, acrResourceID)
	if err != nil {
		return nil, err
	}
	if err := ensureLocation(ctx, azdClient, azureContext, envName); err != nil {
		return nil, err
	}

	if err := setEnvValue(ctx, azdClient, envName, "USE_EXISTING_AI_PROJECT", "false"); err != nil {
		return nil, fmt.Errorf("failed to set USE_EXISTING_AI_PROJECT: %w", err)
	}
	if err := updatePendingProjectSignal(ctx, azdClient, envName, false); err != nil {
		log.Printf("warning: failed to update project provision signal: %v", err)
	}

	return newCred, nil
}

// --- Shared subscription/location helpers ---

// ensureSubscription prompts for a subscription if not already set in the AzureContext.
// If a subscription is already set, looks up the tenant for it. Returns the (possibly refreshed)
// credential scoped to the resolved tenant. Both init flows use this.
//
// When the prompt fails (e.g. running under `--no-prompt` without
// `AZURE_SUBSCRIPTION_ID` set), the error is wrapped with a structured
// suggestion naming the env var to set so headless callers get an actionable
// message instead of a generic "prompt required".
func ensureSubscription(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	azureContext *azdext.AzureContext,
	envName string,
	promptMessage string,
) (azcore.TokenCredential, error) {
	if err := resolveSubscription(ctx, azdClient, azureContext, promptMessage); err != nil {
		return nil, err
	}
	return persistSubscription(ctx, azdClient, azureContext, envName)
}

// resolveSubscription selects a subscription without persisting it.
func resolveSubscription(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	azureContext *azdext.AzureContext,
	promptMessage string,
) error {
	defer inittelemetry.Start(ctx, inittelemetry.SubscriptionSelection)()

	if azureContext.Scope.SubscriptionId == "" {
		fmt.Println(promptMessage)

		subscriptionResponse, err := azdClient.Prompt().PromptSubscription(ctx, &azdext.PromptSubscriptionRequest{})
		if err != nil {
			if exterrors.IsCancellation(err) {
				return exterrors.Cancelled("subscription selection was cancelled")
			}
			// Only attach the AZURE_SUBSCRIPTION_ID-specific guidance when the
			// failure is the no-prompt / "prompt required" path. Other prompt
			// failures (e.g. host transport errors) get a generic message so we
			// don't mislead the user into setting an env var that wouldn't have
			// helped.
			if exterrors.IsPromptRequired(err) {
				return exterrors.Dependency(
					exterrors.CodeMissingAzureSubscription,
					fmt.Sprintf("failed to select an Azure subscription: %s", err),
					"set AZURE_SUBSCRIPTION_ID in your azd environment "+
						"(run `azd env set AZURE_SUBSCRIPTION_ID <id>`), or run interactively to pick one",
				)
			}
			return exterrors.Dependency(
				exterrors.CodeMissingAzureSubscription,
				fmt.Sprintf("failed to select an Azure subscription: %s", err),
				"retry, or run interactively to pick one",
			)
		}

		azureContext.Scope.SubscriptionId = subscriptionResponse.Subscription.Id
		azureContext.Scope.TenantId = subscriptionResponse.Subscription.UserTenantId
	} else {
		tenantResponse, err := azdClient.Account().LookupTenant(ctx, &azdext.LookupTenantRequest{
			SubscriptionId: azureContext.Scope.SubscriptionId,
		})
		if err != nil {
			return exterrors.Auth(
				exterrors.CodeTenantLookupFailed,
				fmt.Sprintf("failed to lookup tenant for subscription %s: %s", azureContext.Scope.SubscriptionId, err),
				"verify your Azure login with 'azd auth login'",
			)
		}
		azureContext.Scope.TenantId = tenantResponse.TenantId
	}
	return nil
}

func persistSubscription(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	azureContext *azdext.AzureContext,
	envName string,
) (azcore.TokenCredential, error) {
	// Persist to environment
	if err := setEnvValue(ctx, azdClient, envName, "AZURE_SUBSCRIPTION_ID", azureContext.Scope.SubscriptionId); err != nil {
		return nil, err
	}
	if err := setEnvValue(ctx, azdClient, envName, "AZURE_TENANT_ID", azureContext.Scope.TenantId); err != nil {
		return nil, err
	}

	// Refresh credential with the resolved tenant
	newCredential, err := azidentity.NewAzureDeveloperCLICredential(&azidentity.AzureDeveloperCLICredentialOptions{
		TenantID:                   azureContext.Scope.TenantId,
		AdditionallyAllowedTenants: []string{"*"},
	})
	if err != nil {
		return nil, exterrors.Auth(
			exterrors.CodeCredentialCreationFailed,
			fmt.Sprintf("failed to create Azure credential: %s", err),
			"run 'azd auth login' to authenticate",
		)
	}

	return newCredential, nil
}

// ensureLocation prompts for an Azure location if not already set in the AzureContext.
// Both init flows use this.
func ensureLocation(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	azureContext *azdext.AzureContext,
	envName string,
) error {
	defer inittelemetry.Start(ctx, inittelemetry.LocationSelection)()

	allowedLocations, err := supportedRegionsForInit(ctx)
	if err != nil {
		return err
	}
	return resolveLocationWithAllowedLocations(ctx, azdClient, azureContext, envName, allowedLocations)
}

func ensureLocationWithAllowedLocations(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	azureContext *azdext.AzureContext,
	envName string,
	allowedLocations []string,
) error {
	defer inittelemetry.Start(ctx, inittelemetry.LocationSelection)()

	return resolveLocationWithAllowedLocations(ctx, azdClient, azureContext, envName, allowedLocations)
}

func resolveLocationWithAllowedLocations(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	azureContext *azdext.AzureContext,
	envName string,
	allowedLocations []string,
) error {
	if azureContext.Scope.Location != "" && initLocationAllowed(ctx, azureContext.Scope.Location, allowedLocations) {
		if err := setEnvValue(ctx, azdClient, envName, "AZURE_AI_DEPLOYMENTS_LOCATION", azureContext.Scope.Location); err != nil {
			return err
		}
		// Defensively seed AZURE_LOCATION (resource group location) if not already set,
		// so that downstream provisioning always has a valid location.
		if existing, _ := getEnvValue(ctx, azdClient, envName, "AZURE_LOCATION"); existing == "" {
			return setEnvValue(ctx, azdClient, envName, "AZURE_LOCATION", azureContext.Scope.Location)
		}
		return nil
	}
	if azureContext.Scope.Location != "" {
		fmt.Printf("%s", output.WithWarningFormat(
			"The current location '%s' is not supported for this agent setup. Please choose a different location.\n",
			azureContext.Scope.Location,
		))
		azureContext.Scope.Location = ""
	}

	fmt.Println("Select an Azure location. This determines which models are available and where your Foundry project resources will be deployed.")

	locationName, err := promptLocationForInit(ctx, azdClient, azureContext, allowedLocations)
	if err != nil {
		return err
	}

	azureContext.Scope.Location = locationName

	// Set both AZURE_LOCATION (resource group) and AZURE_AI_DEPLOYMENTS_LOCATION (model/project resources)
	// to the same value by default. AZURE_AI_DEPLOYMENTS_LOCATION can be changed independently later
	// (e.g. during model selection) without affecting the resource group location.
	if err := setEnvValue(ctx, azdClient, envName, "AZURE_LOCATION", azureContext.Scope.Location); err != nil {
		return err
	}
	return setEnvValue(ctx, azdClient, envName, "AZURE_AI_DEPLOYMENTS_LOCATION", azureContext.Scope.Location)
}

// ensureSubscriptionAndLocation ensures both subscription and location are set.
// Returns the (possibly refreshed) credential.
func ensureSubscriptionAndLocation(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	azureContext *azdext.AzureContext,
	envName string,
	subscriptionMessage string,
) (azcore.TokenCredential, error) {
	newCredential, err := ensureSubscription(ctx, azdClient, azureContext, envName, subscriptionMessage)
	if err != nil {
		return nil, err
	}

	if err := ensureLocation(ctx, azdClient, azureContext, envName); err != nil {
		return nil, err
	}

	return newCredential, nil
}

func normalizeLocationName(location string) string {
	return strings.TrimSpace(strings.ToLower(location))
}

func locationAllowed(location string, allowedLocations []string) bool {
	if len(allowedLocations) == 0 {
		return true
	}

	normalized := normalizeLocationName(location)
	return slices.ContainsFunc(allowedLocations, func(allowed string) bool {
		return normalized == normalizeLocationName(allowed)
	})
}

func promptLocationForInit(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	azureContext *azdext.AzureContext,
	allowedLocations []string,
) (string, error) {
	locationResponse, err := azdClient.Prompt().PromptLocation(ctx, &azdext.PromptLocationRequest{
		AzureContext:     azureContext,
		AllowedLocations: allowedLocations,
	})
	if err != nil {
		if exterrors.IsCancellation(err) {
			return "", exterrors.Cancelled("location selection was cancelled")
		}
		// Wrap with an actionable suggestion so headless callers (--no-prompt)
		// learn how to supply the value instead of getting a generic
		// "prompt required" propagated from the azd host.
		return "", exterrors.Dependency(
			exterrors.CodeLocationMismatch,
			fmt.Sprintf("failed to select an Azure location: %s", err),
			"set AZURE_LOCATION in your azd environment "+
				"(`azd env set AZURE_LOCATION <region>`) or run interactively to pick one",
		)
	}

	return locationResponse.Location.Name, nil
}

func agentModelFilter(locations []string, excludeModelNames []string) *azdext.AiModelFilterOptions {
	filter := &azdext.AiModelFilterOptions{
		Capabilities: []string{agentsV2ModelCapability},
	}

	if len(locations) > 0 {
		filter.Locations = locations
	}

	if len(excludeModelNames) > 0 {
		filter.ExcludeModelNames = excludeModelNames
	}

	return filter
}

// --- Shared model helpers ---

// selectNewModel prompts the user to select a model from the AI catalog, filtered by location.
// Both init flows use this for the "deploy new model" path.
func selectNewModel(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	azureContext *azdext.AzureContext,
	modelFlag string,
) (*azdext.AiModel, error) {
	defer inittelemetry.Start(ctx, inittelemetry.ModelSelection)()

	defaultModel := defaultAgentModel
	if modelFlag != "" {
		defaultModel = modelFlag
	}

	promptReq := &azdext.PromptAiModelRequest{
		AzureContext: azureContext,
		Filter:       agentModelFilter([]string{azureContext.Scope.Location}, nil),
		SelectOptions: &azdext.SelectOptions{
			Message: "Select a model",
		},
		Quota: &azdext.QuotaCheckOptions{
			MinRemainingCapacity: 1,
		},
		DefaultValue: defaultModel,
	}

	modelResp, err := azdClient.Prompt().PromptAiModel(ctx, promptReq)
	if err != nil {
		if exterrors.IsCancellation(err) {
			return nil, exterrors.Cancelled("model selection was cancelled")
		}
		return nil, exterrors.Dependency(
			exterrors.CodeModelResolutionFailed,
			fmt.Sprintf("failed to select an AI model: %s", err),
			fmt.Sprintf(
				"to run non-interactively, pass --no-prompt with --model <name> "+
					"(e.g. --model %s), or --no-prompt with --project-id <id> "+
					"and --model-deployment <name>",
				defaultAgentModel,
			),
		)
	}

	return modelResp.Model, nil
}

// resolveAgentModelDeployments resolves model deployments without prompting,
// filtering out asynchronous batch SKUs that cannot serve real-time agent calls.
// hadOnlyBatch is true when the host returned at least one non-nil candidate and
// every non-nil candidate was a batch SKU.
func resolveAgentModelDeployments(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	azureContext *azdext.AzureContext,
	model *azdext.AiModel,
	location string,
) ([]*azdext.AiModelDeployment, bool, error) {
	resolveResp, err := azdClient.Ai().ResolveModelDeployments(ctx, &azdext.ResolveModelDeploymentsRequest{
		AzureContext: azureContext,
		ModelName:    model.Name,
		Options: &azdext.AiModelDeploymentOptions{
			Locations: []string{location},
		},
		Quota: &azdext.QuotaCheckOptions{
			MinRemainingCapacity: 1,
		},
	})
	if err != nil {
		return nil, false, err
	}

	rawDeployments := resolveResp.GetDeployments()
	deployments := make([]*azdext.AiModelDeployment, 0, len(rawDeployments))
	sawBatch := false
	for _, candidate := range rawDeployments {
		if candidate == nil {
			continue
		}
		if isBatchModelSku(candidate.GetSku()) {
			sawBatch = true
			continue
		}
		deployments = append(deployments, cloneDeploymentWithCapacity(candidate, 0))
	}

	return deployments, sawBatch && len(deployments) == 0, nil
}

// resolveModelDeployments resolves real-time model deployments without prompting, returning all
// non-batch candidates filtered by location and quota. Both init flows use this for deployment resolution.
func resolveModelDeployments(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	azureContext *azdext.AzureContext,
	model *azdext.AiModel,
	location string,
) ([]*azdext.AiModelDeployment, error) {
	deployments, _, err := resolveAgentModelDeployments(ctx, azdClient, azureContext, model, location)
	return deployments, err
}

func selectBestModelDeploymentCandidate(
	model *azdext.AiModel,
	deployments []*azdext.AiModelDeployment,
) *azdext.AiModelDeployment {
	if len(deployments) == 0 {
		return nil
	}

	orderedCandidates := make([]*azdext.AiModelDeployment, 0, len(deployments))
	for _, candidate := range deployments {
		if candidate == nil || isBatchModelSku(candidate.GetSku()) {
			continue
		}
		orderedCandidates = append(orderedCandidates, candidate)
	}
	if len(orderedCandidates) == 0 {
		return nil
	}

	var versions []*azdext.AiModelVersion
	if model != nil {
		versions = model.Versions
	}
	defaultVersions := make(map[string]struct{}, len(versions))
	for _, version := range versions {
		if version != nil && version.IsDefault {
			defaultVersions[version.Version] = struct{}{}
		}
	}

	sortModelDeploymentCandidates(orderedCandidates, defaultVersions)

	for _, candidate := range orderedCandidates {
		capacity, ok := resolveNoPromptCapacity(candidate)
		if !ok {
			continue
		}

		return cloneDeploymentWithCapacity(candidate, capacity)
	}

	return nil
}

func resolveModelDeployment(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	azureContext *azdext.AzureContext,
	model *azdext.AiModel,
	location string,
) (*azdext.AiModelDeployment, error) {
	deployments, err := resolveModelDeployments(ctx, azdClient, azureContext, model, location)
	if err != nil {
		return nil, exterrors.FromAiService(err, exterrors.CodeModelResolutionFailed)
	}

	if len(deployments) == 0 {
		return nil, exterrors.Dependency(
			exterrors.CodeModelResolutionFailed,
			fmt.Sprintf("no deployment candidates found for model '%s' in location '%s'", model.Name, location),
			"",
		)
	}

	if candidate := selectBestModelDeploymentCandidate(model, deployments); candidate != nil {
		return candidate, nil
	}

	return nil, fmt.Errorf("no deployment candidates found for model '%s' with a valid non-interactive capacity", model.Name)
}

// sortModelDeploymentCandidates sorts deployment candidates by preference:
// default versions first, then by SKU priority, version, SKU name, usage name.
func sortModelDeploymentCandidates(candidates []*azdext.AiModelDeployment, defaultVersions map[string]struct{}) {
	for i := range len(candidates) {
		for j := i + 1; j < len(candidates); j++ {
			a, b := candidates[i], candidates[j]
			_, aDefault := defaultVersions[a.GetVersion()]
			_, bDefault := defaultVersions[b.GetVersion()]
			aSkuName, bSkuName := a.GetSku().GetName(), b.GetSku().GetName()
			aUsageName, bUsageName := a.GetSku().GetUsageName(), b.GetSku().GetUsageName()

			swap := false
			if aDefault != bDefault {
				swap = !aDefault
			} else if skuPriority(aSkuName) != skuPriority(bSkuName) {
				swap = skuPriority(aSkuName) > skuPriority(bSkuName)
			} else if a.GetVersion() != b.GetVersion() {
				swap = a.GetVersion() > b.GetVersion()
			} else if aSkuName != bSkuName {
				swap = aSkuName > bSkuName
			} else {
				swap = aUsageName > bUsageName
			}

			if swap {
				candidates[i], candidates[j] = candidates[j], candidates[i]
			}
		}
	}
}

// --- Shared "select Foundry project" flow ---

// selectFoundryProject lists Foundry projects in the subscription and prompts
// the user to select one. If projectResourceId is provided (from --project-id flag),
// finds the matching project without prompting. Returns nil if user chose
// "Create a new Foundry project" or no projects exist.
// When a project is selected, configures all project-related environment variables.
// skipACR skips ACR connection discovery (used for code deploy);
// filterHostedRegions restricts the project list to regions that support hosted
// agents (code deploy or --image). These are separate decisions: a prompt-voice
// (managed) agent skips ACR but is not hosted, so it must not be region-filtered.
// bicepless skips both ACR and AppInsights prompts (see
// configureFoundryProjectEnv).
func selectFoundryProject(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	credential azcore.TokenCredential,
	azureContext *azdext.AzureContext,
	envName string,
	subscriptionId string,
	projectResourceId string,
	acrConnection string,
	skipACR bool,
	filterHostedRegions bool,
	bicepless bool,
	allowedLocations []string,
) (*FoundryProjectInfo, error) {
	defer inittelemetry.Start(ctx, inittelemetry.FoundryProjectSelection)()

	spinnerText := "Searching for Foundry projects in your subscription..."
	if projectResourceId != "" {
		spinnerText = "Getting details on the provided Foundry project..."
	}

	spinner := ux.NewSpinner(&ux.SpinnerOptions{
		Text:        spinnerText,
		ClearOnStop: true,
	})
	if err := spinner.Start(ctx); err != nil {
		return nil, fmt.Errorf("failed to start spinner: %w", err)
	}

	var (
		projects []FoundryProjectInfo
		err      error
	)
	if projectResourceId != "" {
		var project *FoundryProjectInfo
		project, err = getFoundryProject(ctx, credential, subscriptionId, projectResourceId)
		if err == nil {
			projects = append(projects, *project)
		}
	} else {
		projects, err = listFoundryProjects(ctx, credential, subscriptionId)
	}
	if stopErr := spinner.Stop(ctx); stopErr != nil {
		return nil, stopErr
	}
	if err != nil {
		if projectResourceId != "" {
			return nil, err
		}
		return nil, fmt.Errorf("failed to list Foundry projects: %w", err)
	}

	if projectResourceId != "" && len(projects) > 0 {
		if err := validateInitLocation(ctx, projects[0].Location, allowedLocations); err != nil {
			return nil, err
		}
	}
	projects = slices.DeleteFunc(projects, func(p FoundryProjectInfo) bool {
		return !initLocationAllowed(ctx, p.Location, allowedLocations)
	})

	// Hosted agents (code deploy or a pre-built --image) must run in a region that
	// supports hosted agents, so restrict the project list to those regions. This
	// is intentionally gated on filterHostedRegions rather than skipACR: a managed
	// prompt-voice agent also skips ACR but is not hosted and must not be filtered.
	if filterHostedRegions {
		supportedRegions, regErr := supportedRegionsForInit(ctx)
		if regErr != nil {
			// Propagate context cancellation/timeout — these are not recoverable fetch failures.
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			log.Printf("warning: failed to fetch supported regions, skipping code-deploy region filter: %v", regErr)
		} else if len(supportedRegions) > 0 {
			projects = slices.DeleteFunc(projects, func(p FoundryProjectInfo) bool {
				return !locationAllowed(p.Location, supportedRegions)
			})
		}
	}

	if len(projects) == 0 {
		return nil, nil
	}

	var selectedIdx int32 = -1

	if projectResourceId != "" {
		selectedIdx = 0
	} else {
		// Sort projects alphabetically by account/project name for display
		slices.SortFunc(projects, func(a, b FoundryProjectInfo) int {
			labelA := fmt.Sprintf("%s / %s", a.AccountName, a.ProjectName)
			labelB := fmt.Sprintf("%s / %s", b.AccountName, b.ProjectName)
			return strings.Compare(labelA, labelB)
		})

		// Interactive prompt
		projectChoices := make([]*azdext.SelectChoice, 0, len(projects)+1)
		for i, p := range projects {
			projectChoices = append(projectChoices, &azdext.SelectChoice{
				Label: fmt.Sprintf("%s / %s (%s)", p.AccountName, p.ProjectName, p.Location),
				Value: fmt.Sprintf("%d", i),
			})
		}
		projectChoices = append(projectChoices, &azdext.SelectChoice{
			Label: "Create a new Foundry project",
			Value: "__create_new__",
		})

		projectResp, err := azdClient.Prompt().Select(ctx, &azdext.SelectRequest{
			Options: &azdext.SelectOptions{
				Message: "Select a Foundry project",
				Choices: projectChoices,
			},
		})
		if err != nil {
			if exterrors.IsCancellation(err) {
				return nil, exterrors.Cancelled("project selection was cancelled")
			}
			return nil, exterrors.Dependency(
				exterrors.CodeMissingAiProjectId,
				fmt.Sprintf("failed to select a Foundry project: %s", err),
				"pass --project-id <full resource id> to skip interactive project selection, "+
					"or run interactively to choose from the discovered projects",
			)
		}

		selectedIdx = *projectResp.Value
	}

	if selectedIdx < 0 || int(selectedIdx) >= len(projects) {
		// User chose "Create a new Foundry project"
		return nil, nil
	}

	selectedProject := projects[selectedIdx]

	if projectResourceId == "" {
		hydrated, err := getFoundryProject(ctx, credential, subscriptionId, selectedProject.ResourceId)
		if err != nil {
			return nil, err
		}
		selectedProject = *hydrated
	}

	// Set location from the selected project
	azureContext.Scope.Location = selectedProject.Location
	if err := setEnvValue(ctx, azdClient, envName, "AZURE_AI_DEPLOYMENTS_LOCATION", selectedProject.Location); err != nil {
		return nil, fmt.Errorf("failed to set AZURE_AI_DEPLOYMENTS_LOCATION: %w", err)
	}
	// Seed AZURE_LOCATION (used for resource group) only if not already set.
	// If the user already has an existing RG in a different region, we must not
	// overwrite it — ARM cannot change the location of an existing resource group.
	currentLocation, _ := getEnvValue(ctx, azdClient, envName, "AZURE_LOCATION")
	if currentLocation == "" {
		if err := setEnvValue(ctx, azdClient, envName, "AZURE_LOCATION", selectedProject.Location); err != nil {
			return nil, fmt.Errorf("failed to set AZURE_LOCATION: %w", err)
		}
	}

	// Configure all Foundry project environment variables
	if err := configureFoundryProjectEnv(
		ctx, azdClient, credential, envName, selectedProject, subscriptionId, acrConnection, skipACR, bicepless,
	); err != nil {
		return nil, fmt.Errorf("failed to configure Foundry project environment: %w", err)
	}

	return &selectedProject, nil
}

// --- Shared "select model deployment" flow ---

type modelDeploymentSelectionAction int

const (
	modelDeploymentSelected modelDeploymentSelectionAction = iota
	modelDeploymentCreateNew
	modelDeploymentEmpty
	modelDeploymentSkipped
)

type foundryDeploymentsLoader func(
	ctx context.Context,
	credential azcore.TokenCredential,
	subscriptionId, resourceGroup, accountName string,
) ([]FoundryDeploymentInfo, error)

// formatFoundryDeploymentLabel formats an existing deployment label consistently,
// omitting empty model, version, or SKU fields cleanly.
func formatFoundryDeploymentLabel(d FoundryDeploymentInfo) string {
	var details []string
	if d.ModelName != "" {
		modelPart := d.ModelName
		if d.Version != "" {
			modelPart = fmt.Sprintf("%s v%s", d.ModelName, d.Version)
		}
		details = append(details, modelPart)
	}
	if d.SkuName != "" {
		details = append(details, d.SkuName)
	}
	if len(details) == 0 {
		return d.Name
	}
	return fmt.Sprintf("%s (%s)", d.Name, strings.Join(details, ", "))
}

// selectModelDeployment lists model deployments in a Foundry project and prompts
// the user to select one. If modelDeploymentFlag is provided, finds the matching
// deployment by name without prompting. modelFilter optionally restricts to deployments
// matching a specific model ID.
func selectModelDeployment(
	ctx context.Context,
	azdClient *azdext.AzdClient,
	credential azcore.TokenCredential,
	project FoundryProjectInfo,
	modelDeploymentFlag string,
	modelFilter string,
	allowSkip bool,
	loadDeployments foundryDeploymentsLoader,
) (*FoundryDeploymentInfo, modelDeploymentSelectionAction, error) {
	defer inittelemetry.Start(ctx, inittelemetry.ModelDeploymentSelection)()

	if loadDeployments == nil {
		loadDeployments = listProjectDeployments
	}

	spinner := ux.NewSpinner(&ux.SpinnerOptions{
		Text:        "Searching for model deployments in your Foundry Project...",
		ClearOnStop: true,
	})
	if err := spinner.Start(ctx); err != nil {
		return nil, modelDeploymentEmpty, fmt.Errorf("failed to start spinner: %w", err)
	}

	requested := strings.TrimSpace(modelDeploymentFlag)

	deployments, err := loadDeployments(
		ctx, credential, project.SubscriptionId, project.ResourceGroupName, project.AccountName,
	)
	if stopErr := spinner.Stop(ctx); stopErr != nil {
		return nil, modelDeploymentEmpty, stopErr
	}
	if err != nil {
		if exterrors.IsCancellation(err) {
			return nil, modelDeploymentEmpty, exterrors.Cancelled("model deployment selection was cancelled")
		}
		if ctx.Err() != nil {
			return nil, modelDeploymentEmpty, ctx.Err()
		}
		if requested != "" {
			return nil, modelDeploymentEmpty, fmt.Errorf("failed to list deployments: %w", err)
		}
		fmt.Printf("%s", output.WithWarningFormat("Could not list existing model deployments: %s.\n", err))
		return nil, modelDeploymentEmpty, nil
	}

	// Filter by model if specified
	if modelFilter != "" {
		filtered := make([]FoundryDeploymentInfo, 0, len(deployments))
		for _, d := range deployments {
			if strings.EqualFold(d.ModelName, modelFilter) {
				filtered = append(filtered, d)
			}
		}
		deployments = filtered
	}

	if requested != "" {
		// Flag provided: find matching deployment by name before checking empty list
		// so nonexistent names against empty projects fail rather than falling through.
		for i := range deployments {
			if strings.EqualFold(deployments[i].Name, requested) {
				return &deployments[i], modelDeploymentSelected, nil
			}
		}
		suggestion := "verify the deployment name or omit --model-deployment to select interactively"
		if len(deployments) > 0 {
			available := make([]string, 0, len(deployments))
			for _, d := range deployments {
				available = append(available, d.Name)
			}
			suggestion = fmt.Sprintf(
				"deployments in this project: %s. %s",
				strings.Join(available, ", "),
				suggestion,
			)
		}
		return nil, modelDeploymentEmpty, exterrors.Validation(
			exterrors.CodeModelDeploymentNotFound,
			fmt.Sprintf("model deployment %q not found in Foundry project", requested),
			suggestion,
		)
	}

	if len(deployments) == 0 {
		if modelFilter != "" {
			fmt.Printf("No existing deployments found matching model '%s'.\n", modelFilter)
		} else {
			fmt.Println("No existing deployments found. You can create a new model deployment.")
		}
		return nil, modelDeploymentEmpty, nil
	}

	// Interactive flattened 1-step prompt
	capacity := len(deployments) + 1
	if allowSkip {
		capacity++
	}
	deployChoices := make([]*azdext.SelectChoice, 0, capacity)
	for i, d := range deployments {
		deployChoices = append(deployChoices, &azdext.SelectChoice{
			Label: formatFoundryDeploymentLabel(d),
			Value: fmt.Sprintf("%d", i),
		})
	}
	deployChoices = append(deployChoices, &azdext.SelectChoice{
		Label: "Deploy a new model from the catalog",
		Value: "new",
	})
	if allowSkip {
		deployChoices = append(deployChoices, &azdext.SelectChoice{
			Label: "Skip model configuration",
			Value: "skip",
		})
	}

	deployResp, err := azdClient.Prompt().Select(ctx, &azdext.SelectRequest{
		Options: &azdext.SelectOptions{
			Message:       "Select a model deployment",
			Choices:       deployChoices,
			SelectedIndex: new(int32(0)),
		},
	})
	if err != nil {
		if exterrors.IsCancellation(err) {
			return nil, modelDeploymentEmpty, exterrors.Cancelled("model deployment selection was cancelled")
		}
		return nil, modelDeploymentEmpty, exterrors.Dependency(
			exterrors.CodePromptFailed,
			fmt.Sprintf("failed to prompt for deployment selection: %v", err),
			"use --model-deployment to specify a deployment name in non-interactive mode",
		)
	}

	deploymentIdx := int(*deployResp.Value)
	if deploymentIdx < 0 || deploymentIdx >= len(deployChoices) {
		return nil, modelDeploymentEmpty, exterrors.Internal(
			exterrors.CodePromptFailed,
			"model deployment selection returned an invalid index",
		)
	}
	if deploymentIdx < len(deployments) {
		d := deployments[deploymentIdx]
		fmt.Printf("Model deployment name: %s\n", d.Name)
		return &d, modelDeploymentSelected, nil
	}
	if deployChoices[deploymentIdx].Value == "skip" {
		return nil, modelDeploymentSkipped, nil
	}

	return nil, modelDeploymentCreateNew, nil
}
