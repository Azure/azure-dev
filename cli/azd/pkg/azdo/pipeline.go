// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package azdo

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/azure/azure-dev/cli/azd/pkg/entraid"
	"github.com/azure/azure-dev/cli/azd/pkg/environment"
	"github.com/azure/azure-dev/cli/azd/pkg/infra/provisioning"
	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/microsoft/azure-devops-go-api/azuredevops/v7"
	"github.com/microsoft/azure-devops-go-api/azuredevops/v7/build"
	"github.com/microsoft/azure-devops-go-api/azuredevops/v7/taskagent"
)

// Creates a variable to be associated with a Pipeline
func createBuildDefinitionVariable(value string, isSecret bool, allowOverride bool) build.BuildDefinitionVariable {
	return build.BuildDefinitionVariable{
		AllowOverride: &allowOverride,
		IsSecret:      &isSecret,
		Value:         &value,
	}
}

// selectAgentQueue picks the agent queue to use from the provided list.
// Auto-selects if only one queue exists, prompts the user if multiple.
// Queues with nil IDs or nil/empty names are filtered out.
func selectAgentQueue(
	ctx context.Context,
	projectId string,
	queues []taskagent.TaskAgentQueue,
	console input.Console,
) (*taskagent.TaskAgentQueue, error) {
	// Filter out queues with nil IDs or nil/empty names
	valid := make([]taskagent.TaskAgentQueue, 0, len(queues))
	for _, q := range queues {
		if q.Id != nil && q.Name != nil && *q.Name != "" {
			valid = append(valid, q)
		}
	}

	if len(valid) == 0 {
		return nil, fmt.Errorf("no agent queues available in project %s", projectId)
	}

	if len(valid) == 1 {
		console.Message(ctx, fmt.Sprintf("Using agent queue: %s", *valid[0].Name))
		return &valid[0], nil
	}

	options := make([]string, 0, len(valid))
	for _, q := range valid {
		options = append(options, *q.Name)
	}

	idx, err := console.Select(ctx, input.ConsoleOptions{
		Message:      "Choose an agent queue for the pipeline",
		Options:      options,
		DefaultValue: options[0],
	})
	if err != nil {
		return nil, fmt.Errorf("selecting agent queue: %w", err)
	}

	if idx < 0 || idx >= len(valid) {
		return nil, fmt.Errorf("selecting agent queue: invalid queue index %d for %d queues", idx, len(valid))
	}

	return &valid[idx], nil
}

// getAgentQueue returns the agent queue to associate with the pipeline.
// It queries all usable queues and auto-selects if only one is available,
// or prompts the user to choose if multiple queues exist.
func getAgentQueue(
	ctx context.Context,
	projectId string,
	connection *azuredevops.Connection,
	console input.Console,
) (*taskagent.TaskAgentQueue, error) {
	client, err := taskagent.NewClient(ctx, connection)
	if err != nil {
		return nil, err
	}

	actionFilter := taskagent.TaskAgentQueueActionFilterValues.Use
	queues, err := client.GetAgentQueues(ctx, taskagent.GetAgentQueuesArgs{
		Project:      &projectId,
		ActionFilter: &actionFilter,
	})
	if err != nil {
		return nil, fmt.Errorf("listing agent queues: %w", err)
	}

	if queues == nil {
		return nil, fmt.Errorf("no agent queues available in project %s", projectId)
	}

	return selectAgentQueue(ctx, projectId, *queues, console)
}

// find pipeline by name
func getPipelineDefinition(
	ctx context.Context,
	client build.Client,
	projectId *string,
	pipelineName *string,
) (*build.BuildDefinition, error) {

	// GetDefinitions return just the first page (it could be more)
	// using pager to iterate pages
	definitionsPager := getDefinitionsPager(client, projectId, pipelineName)

	for definitionsPager.More() {
		page, err := definitionsPager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("getting next page of definitions: %w", err)
		}
		for _, definition := range page.Value {
			if *definition.Name == *pipelineName {
				return client.GetDefinition(ctx, build.GetDefinitionArgs{
					Project:      projectId,
					DefinitionId: definition.Id,
				})
			}
		}
	}

	return nil, nil
}

// create a new Azure DevOps pipeline
func CreatePipeline(
	ctx context.Context,
	projectId string,
	name string,
	repoName string,
	connection *azuredevops.Connection,
	credentials *entraid.AzureCredentials,
	env *environment.Environment,
	console input.Console,
	provisioningProvider provisioning.Options,
	additionalSecrets map[string]string,
	additionalVariables map[string]string) (*build.BuildDefinition, error) {

	client, err := build.NewClient(ctx, connection)
	if err != nil {
		return nil, err
	}

	// Add the name of the repo as part of the Pipeline name
	name = fmt.Sprintf("%s (%s)", name, repoName)
	definition, err := getPipelineDefinition(ctx, client, &projectId, &name)
	if err != nil {
		return nil, fmt.Errorf("creating pipeline: validate name: %w", err)
	}
	if definition != nil {
		// Pipeline is already created. It uses the same connection but
		// we need to update the variables and secrets as they
		// might have been updated
		buildDefinitionVariables, err := getDefinitionVariables(
			env, credentials, provisioningProvider, additionalSecrets, additionalVariables)
		if err != nil {
			return nil, err
		}
		definition.Variables = buildDefinitionVariables
		definition, err := client.UpdateDefinition(ctx, build.UpdateDefinitionArgs{
			Definition:   definition,
			Project:      &projectId,
			DefinitionId: definition.Id,
		})
		if err != nil {
			return definition, fmt.Errorf("updating existing pipeline: %w", err)
		}
		return definition, nil
	}

	queue, err := getAgentQueue(ctx, projectId, connection, console)
	if err != nil {
		return nil, err
	}

	createDefinitionArgs, err := createAzureDevPipelineArgs(
		projectId, name, repoName, credentials, env, queue,
		provisioningProvider, additionalSecrets, additionalVariables)
	if err != nil {
		return nil, err
	}

	newBuildDefinition, err := client.CreateDefinition(ctx, *createDefinitionArgs)
	if err != nil {
		return nil, err
	}

	return newBuildDefinition, nil
}

func getDefinitionVariables(
	env *environment.Environment,
	credentials *entraid.AzureCredentials,
	provisioningProvider provisioning.Options,
	additionalSecrets map[string]string,
	additionalVariables map[string]string) (*map[string]build.BuildDefinitionVariable, error) {
	variables := map[string]build.BuildDefinitionVariable{
		"AZURE_LOCATION":           createBuildDefinitionVariable(env.GetLocation(), false, false),
		"AZURE_ENV_NAME":           createBuildDefinitionVariable(env.Name(), false, false),
		"AZURE_SERVICE_CONNECTION": createBuildDefinitionVariable(ServiceConnectionName, false, false),
	}

	if credentials != nil {
		variables["AZURE_SUBSCRIPTION_ID"] = createBuildDefinitionVariable(credentials.SubscriptionId, false, false)
	}

	if provisioningProvider.Provider == provisioning.Bicep {
		if rgName, has := env.LookupEnv(environment.ResourceGroupEnvVarName); has {
			variables[environment.ResourceGroupEnvVarName] = createBuildDefinitionVariable(rgName, false, false)
		}
	}

	if provisioningProvider.Provider == provisioning.Terraform {
		if credentials != nil {
			variables["ARM_TENANT_ID"] = createBuildDefinitionVariable(credentials.TenantId, false, false)
			variables["ARM_CLIENT_ID"] = createBuildDefinitionVariable(credentials.ClientId, true, false)
			variables["ARM_CLIENT_SECRET"] = createBuildDefinitionVariable(credentials.ClientSecret, true, false)
		}

		// Sets the terraform remote state environment variables in azure devops
		remoteStateKeys := []string{"RS_RESOURCE_GROUP", "RS_STORAGE_ACCOUNT", "RS_CONTAINER_NAME"}
		for _, key := range remoteStateKeys {
			value, ok := env.LookupEnv(key)
			if !ok || strings.TrimSpace(value) == "" {
				return nil, fmt.Errorf(`terraform remote state is not correctly configured,
Visit %s for more information on configuring Terraform remote state`,
					output.WithLinkFormat("https://aka.ms/azure-dev/terraform"))
			}
			variables[key] = createBuildDefinitionVariable(value, false, true)
		}
	}

	for key, value := range additionalSecrets {
		variables[key] = createBuildDefinitionVariable(value, true, false)
	}

	for key, value := range additionalVariables {
		variables[key] = createBuildDefinitionVariable(value, false, true)
	}

	return &variables, nil
}

// create Azure Deploy Pipeline parameters
func createAzureDevPipelineArgs(
	projectId string,
	name string,
	repoName string,
	credentials *entraid.AzureCredentials,
	env *environment.Environment,
	queue *taskagent.TaskAgentQueue,
	provisioningProvider provisioning.Options,
	additionalSecrets map[string]string,
	additionalVariables map[string]string,
) (*build.CreateDefinitionArgs, error) {

	repoType := "tfsgit"
	buildDefinitionType := build.DefinitionType("build")
	definitionQueueStatus := build.DefinitionQueueStatus("enabled")
	defaultBranch := fmt.Sprintf("refs/heads/%s", DefaultBranch)
	buildRepository := &build.BuildRepository{
		Type:          &repoType,
		Name:          &repoName,
		DefaultBranch: &defaultBranch,
	}

	process := map[string]any{
		"type":         2,
		"yamlFilename": AzurePipelineYamlPath,
	}

	agentPoolQueue := &build.AgentPoolQueue{
		Id:   queue.Id,
		Name: queue.Name,
	}

	trigger := map[string]any{
		"batchChanges":                    false,
		"maxConcurrentBuildsPerBranch":    1,
		"pollingInterval":                 0,
		"isSettingsSourceOptionSupported": true,
		"defaultSettingsSourceType":       2,
		"settingsSourceType":              2,
		"triggerType":                     2,
	}

	triggers := []any{
		trigger,
	}

	buildDefinitionVariables, err := getDefinitionVariables(
		env, credentials, provisioningProvider, additionalSecrets, additionalVariables)
	if err != nil {
		return nil, err
	}
	buildDefinition := &build.BuildDefinition{
		Name:        &name,
		Type:        &buildDefinitionType,
		QueueStatus: &definitionQueueStatus,
		Repository:  buildRepository,
		Process:     process,
		Queue:       agentPoolQueue,
		Variables:   buildDefinitionVariables,
		Triggers:    &triggers,
	}

	createDefinitionArgs := &build.CreateDefinitionArgs{
		Project:    &projectId,
		Definition: buildDefinition,
	}
	return createDefinitionArgs, nil
}

// run a pipeline. This is used to invoke the deploy pipeline after a successful push of the code
func QueueBuild(
	ctx context.Context,
	connection *azuredevops.Connection,
	projectId string,
	buildDefinition *build.BuildDefinition,
	branchName string) error {
	client, err := build.NewClient(ctx, connection)
	if err != nil {
		return err
	}
	definitionReference := &build.DefinitionReference{
		Id: buildDefinition.Id,
	}

	newBuild := &build.Build{
		Definition:   definitionReference,
		SourceBranch: &branchName,
	}
	queueBuildArgs := build.QueueBuildArgs{
		Project: &projectId,
		Build:   newBuild,
	}

	_, err = client.QueueBuild(ctx, queueBuildArgs)
	if err != nil {
		return withQueueValidationDetails(err)
	}

	return nil
}

// queueValidationMessages returns the messages of the "ValidationResults" custom property that Azure DevOps sends
// with a rejected queue request. The top-level message only says there were validation errors; the reason (for
// example a missing task) is in these messages.
func queueValidationMessages(err error) []string {
	var wrapped *azuredevops.WrappedError
	if value, ok := errors.AsType[azuredevops.WrappedError](err); ok {
		wrapped = &value
	} else if ptr, ok := errors.AsType[*azuredevops.WrappedError](err); ok {
		wrapped = ptr
	}
	if wrapped == nil || wrapped.CustomProperties == nil {
		return nil
	}

	var results []any
	for key, value := range *wrapped.CustomProperties {
		if strings.EqualFold(key, "ValidationResults") {
			results, _ = value.([]any)
		}
	}

	var messages []string
	for _, result := range results {
		entry, ok := result.(map[string]any)
		if !ok {
			continue
		}
		message, _ := entry["message"].(string)
		if message = strings.TrimSpace(message); message != "" {
			messages = append(messages, message)
		}
	}
	return messages
}

// IsQueueRejected reports whether Azure DevOps rejected the queue request and returned validation results for it.
func IsQueueRejected(err error) bool {
	return len(queueValidationMessages(err)) > 0
}

// IsMissingSetupAzdTask identifies the missing task in Azure DevOps validation results.
func IsMissingSetupAzdTask(err error) bool {
	for _, message := range queueValidationMessages(err) {
		if strings.Contains(message, "A task is missing") && strings.Contains(message, "'setup-azd'") {
			return true
		}
	}
	return false
}

// withQueueValidationDetails appends the validation messages to a queue error, one per line. When the response has
// no such details, err is returned unchanged.
func withQueueValidationDetails(err error) error {
	messages := queueValidationMessages(err)
	if len(messages) == 0 {
		return err
	}
	return fmt.Errorf("%w\n%s", err, strings.Join(messages, "\n"))
}
