// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"time"

	"azure.ai.projects/internal/azure"
	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/internal/phasetelemetry"
	"azure.ai.projects/internal/provisioning"
	"azure.ai.projects/synthesis"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	armresources "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources/v4"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/osutil"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/types/known/structpb"
)

type projectAddFlags struct {
	deployedBinding    *synthesis.ACRBinding
	preserveProjectID  string
	acrResourceID      string
	acrResourceIDSet   bool
	projectIDSet       bool
	projectEndpointSet bool
	projectID          string
	projectEndpoint    string
	newProject         bool
	infra              string
	force              bool
	forceSet           bool
	noPrompt           bool
	output             string
}

type resolvedProject struct {
	ACRResourceID       string
	PreserveDeployed    bool
	Mode                projectMode
	ResourceId          string
	SubscriptionId      string
	UserTenantId        string
	ResourceGroupName   string
	AccountName         string
	ProjectName         string
	Location            string
	Endpoint            string
	OpenAIEndpoint      string
	EndpointPathWarning bool
}

var projectResourceIDPattern = regexp.MustCompile(
	`(?i)^/subscriptions/([^/]+)/resourceGroups/([^/]+)/providers/` +
		`Microsoft\.CognitiveServices/accounts/([^/]+)/projects/([^/]+)$`,
)

const foundryProjectResourceType = "Microsoft.CognitiveServices/accounts/projects"

const (
	foundryEjectionMarker         = ".azd-foundry"
	foundryTerraformMarkerVersion = "terraform-v1\n"
	foundryBicepMarkerVersion     = "bicep-v1\n"
)

// ProjectAddAction implements project add.
type ProjectAddAction struct {
	client          *azdext.AzdClient
	flags           *projectAddFlags
	extCtx          *azdext.ExtensionContext
	stdout          io.Writer
	stderr          io.Writer
	acrSubscription *azdext.AzureScope
}

func newProjectAddCommand(extCtx *azdext.ExtensionContext) *cobra.Command {
	extCtx = ensureExtensionContext(extCtx)
	flags := &projectAddFlags{}
	cmd := &cobra.Command{
		Use:   "add",
		Short: "Add or update a Microsoft Foundry project.",
		Long: "Add or update a Microsoft Foundry project.\n\n" +
			projectACRHelp,
		Example: `  # Configure a Foundry project interactively
  azd ai project add

  # Connect an existing project by its ARM resource ID
  azd ai project add --project-id "<project-resource-id>"

` + projectACRExample + `  # Eject the configured infrastructure as Bicep
  azd ai project add --infra=bicep`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) (runErr error) {
			reporter, closeReporter := phasetelemetry.HostReporter()
			defer closeReporter()
			ctx, timing := phasetelemetry.Begin(cmd.Context(), phasetelemetry.ProjectAuthoring, phasetelemetry.Command, reporter)
			defer func() { timing.End(ctx, runErr) }()
			flags.output = extCtx.OutputFormat
			flags.noPrompt = extCtx.NoPrompt
			flags.forceSet = cmd.Flags().Changed("force")
			flags.acrResourceIDSet = cmd.Flags().Changed("acr-resource-id")
			flags.projectIDSet = cmd.Flags().Changed("project-id")
			flags.projectEndpointSet = cmd.Flags().Changed("project-endpoint")
			action := &ProjectAddAction{
				flags: flags, extCtx: extCtx,
				stdout: cmd.OutOrStdout(), stderr: cmd.ErrOrStderr(),
			}
			return action.Run(ctx)
		},
	}
	cmd.Flags().StringVar(&flags.projectID, "project-id", "", "Existing Foundry project ARM resource ID")
	cmd.Flags().StringVar(&flags.projectEndpoint, "project-endpoint", "", "Existing Foundry project endpoint")
	cmd.Flags().BoolVar(&flags.newProject, "new-project", false, "Create a new Foundry project")
	cmd.Flags().StringVar(
		&flags.acrResourceID, "acr-resource-id", "",
		"External registry ARM resource ID for --new-project source builds (same subscription; Bicep only; no migration)",
	)
	cmd.Flags().StringVar(
		&flags.infra, "infra", "", "Eject Bicep or Terraform infrastructure (optional value; BYO AKS requires Bicep)",
	)
	_ = cmd.Flags().Lookup("infra").NoOptDefVal
	cmd.Flags().Lookup("infra").NoOptDefVal = provisioning.BicepProviderName
	cmd.Flags().BoolVar(&flags.force, "force", false, "Replace a different configured project")
	azdext.RegisterFlagOptions(cmd, azdext.FlagOptions{
		Name:          "output",
		AllowedValues: []string{"default", "json", "none"},
		Default:       "default",
		Usage:         "The output format",
	})
	return cmd
}

func (a *ProjectAddAction) Run(ctx context.Context) error {
	endValidation := phasetelemetry.Start(ctx, phasetelemetry.Validation)
	defer endValidation()

	if a.stdout == nil {
		a.stdout = os.Stdout
	}
	if a.stderr == nil {
		a.stderr = os.Stderr
	}
	if a.flags == nil {
		a.flags = &projectAddFlags{}
	}
	if a.flags.newProject &&
		(a.flags.projectID != "" || a.flags.projectEndpoint != "") {
		return exterrors.Validation(
			exterrors.CodeConflictingArguments,
			"--new-project cannot be combined with --project-id or --project-endpoint",
			"specify a new project or an existing project target",
		)
	}
	if a.flags.projectID != "" && a.flags.projectEndpoint != "" {
		return exterrors.Validation(
			exterrors.CodeInvalidParameter,
			"--project-id and --project-endpoint are mutually exclusive",
			"specify only one project target",
		)
	}
	if a.flags.forceSet &&
		a.flags.projectID == "" && a.flags.projectEndpoint == "" {
		return exterrors.Validation(
			exterrors.CodeConflictingArguments,
			"--force requires --project-id or --project-endpoint",
			"specify an explicit project target or remove --force",
		)
	}
	var err error
	if a.flags.infra != "" {
		if a.flags.infra, err = parseInfraProvider(a.flags.infra); err != nil {
			return err
		}
	}
	if err := validateProjectACRFlags(a.flags); err != nil {
		return err
	}
	projectRoot := projectRootPath()
	if a.flags.acrResourceIDSet {
		raw, err := readProjectACRManifest(projectRoot)
		if err != nil {
			return err
		}
		if len(raw) > 0 {
			if err := validateProjectACRInfrastructure(raw, projectRoot); err != nil {
				return err
			}
		}
		if err := synthesis.RequireACRReuse(); err != nil {
			return err
		}
	}

	client := a.client
	if client == nil {
		client, err = azdext.NewAzdClient()
		if err != nil {
			return exterrors.Dependency(
				exterrors.CodeAzdClientFailed,
				"could not connect to the azd daemon",
				"run this command from an azd extension host",
			)
		}
		defer client.Close()
	}
	a.client = client
	endValidation()

	if err := a.preflightProjectACR(ctx, projectRoot); err != nil {
		return err
	}
	project, _, err := ensureProjectWithEnvironment(
		ctx,
		client,
		projectRoot,
		a.environmentName(),
	)
	if err != nil {
		return err
	}
	projectRoot = project.GetPath()
	if projectRoot == "" {
		projectRoot = projectRootPath()
	}
	envName, err := resolveProjectEnvironmentName(ctx, client, a.environmentName(), projectRoot)
	if err != nil {
		return err
	}
	oldValues, err := currentProjectEnvironment(ctx, client, envName)
	if err != nil {
		return err
	}
	reconciler := &projectServiceReconciler{
		client:            client,
		projectRoot:       projectRoot,
		environmentValues: oldValues,
	}
	service, projectConfig, err := reconciler.discoverProjectService(ctx)
	if err != nil {
		return err
	}
	if a.flags.infra == provisioning.TerraformProviderName && service != nil && service.Unexpanded["agentHosting"] != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidParameter,
			"Terraform ejection does not support BYO AKS",
			"keep embedded microsoft.foundry provisioning or retry with --infra=bicep",
		)
	}
	if service != nil && service.Legacy {
		if err := validateLegacyProjectNetwork(service.Resolved); err != nil {
			return err
		}
	}

	target, err := resolveProjectTarget(
		ctx, client, projectConfig, service, oldValues, a.flags,
	)
	if err != nil {
		return err
	}
	if a.flags.acrResourceIDSet {
		target.ACRResourceID = a.flags.acrResourceID
	}
	if a.flags.preserveProjectID != "" && target.Mode == projectModeNew {
		preserved, err := projectFromResourceID(a.flags.preserveProjectID)
		if err != nil {
			return err
		}
		if saved := strings.TrimSpace(oldValues["AZURE_SUBSCRIPTION_ID"]); saved != "" &&
			!strings.EqualFold(saved, preserved.SubscriptionId) {
			return exterrors.Validation(
				exterrors.CodeInvalidParameter,
				"AZURE_SUBSCRIPTION_ID conflicts with the deployed project binding",
				fmt.Sprintf("restore AZURE_SUBSCRIPTION_ID to %q to match the deployed project, "+
					"or use a new azd environment", preserved.SubscriptionId),
			)
		}
		target.PreserveDeployed = true
		target.ResourceId = a.flags.preserveProjectID
		target.SubscriptionId = preserved.SubscriptionId
	}
	if err := confirmExplicitProjectReplacement(
		ctx, client, target, service, oldValues, a.flags,
	); err != nil {
		return err
	}
	if target.Mode == projectModeNew && a.acrSubscription != nil {
		target.SubscriptionId = a.acrSubscription.SubscriptionId
		target.UserTenantId = a.acrSubscription.TenantId
	}
	if err := resolveAzureContext(
		ctx, client, target, oldValues, a.flags.noPrompt,
	); err != nil {
		return err
	}
	if target.Mode == projectModeNew {
		raw, err := readProjectACRManifest(projectRoot)
		if err != nil {
			return err
		}
		target.ACRResourceID, err = projectACRSelection(
			raw, projectRoot, envName, oldValues, target, a.flags.deployedBinding,
		)
		if err != nil {
			return err
		}
	}
	if target.Mode == projectModeExistingEndpoint {
		if err := validateExistingEndpointMode(
			service,
			target.Endpoint,
			a.flags.infra,
			oldValues,
		); err != nil {
			return err
		}
		if err := validateExistingEndpointAgentAcr(
			projectRoot,
			service,
			oldValues,
		); err != nil {
			return err
		}
	} else if a.flags.infra != "" {
		if err := validateFoundryProvider(projectConfig); err != nil {
			return err
		}
	} else if err := validateProjectInfraForAdd(projectConfig); err != nil {
		return err
	}
	serviceProjectName := target.ProjectName
	if serviceProjectName == "" {
		serviceProjectName = projectConfig.GetName()
	}
	if err := validateProjectServiceMutation(
		service,
		target.Endpoint,
		a.flags.infra,
	); err != nil {
		return err
	}
	oldEndpoint := serviceEndpoint(nil)
	if service != nil {
		oldEndpoint = serviceEndpoint(service.Resolved)
	}
	projectReplaced := projectIdentityChanged(oldValues, oldEndpoint, target)
	oldProvider, oldPath := projectInfraConfig(projectConfig)
	infraDeclaration, err := readProjectInfraDeclaration(projectConfig)
	if err != nil {
		return err
	}
	configuredInfra := true
	if target.Mode != projectModeExistingEndpoint {
		configuredInfra, err = hasConfiguredProjectInfra(projectConfig, infraDeclaration)
		if err != nil {
			return err
		}
	}
	providerChanged := target.Mode != projectModeExistingEndpoint && !configuredInfra
	if providerChanged {
		if err := writeFoundryProvider(ctx, client, projectConfig); err != nil {
			return err
		}
	}
	restoreProvider := func() error {
		if !providerChanged {
			return nil
		}
		return withProjectRollbackContext(ctx, func(rollbackCtx context.Context) error {
			return restoreProjectInfraConfig(
				rollbackCtx, client, oldProvider, oldPath,
			)
		})
	}
	restoreInfra := func() error {
		return withProjectRollbackContext(ctx, func(rollbackCtx context.Context) error {
			var restoreErrs []error
			if infra := a.flags.infra; infra != "" {
				if err := restoreProjectInfraConfig(
					rollbackCtx, client, oldProvider, oldPath,
				); err != nil {
					restoreErrs = append(restoreErrs, err)
				}
				if infraDeclaration.layerCount > 0 {
					if err := restoreProjectInfraLayers(
						rollbackCtx, client, infraDeclaration.layers,
					); err != nil {
						restoreErrs = append(restoreErrs, err)
					}
				}
			}
			return errors.Join(restoreErrs...)
		})
	}
	serviceName, mutation, restoreService, err := reconciler.reconcileEndpoint(
		ctx, serviceProjectName, target.Endpoint, target.Mode,
	)
	if err != nil {
		return rollbackProjectAdd(err, restoreProvider)
	}
	restoreEnvironment, effectiveValues, err := reconcileProjectEnvironmentWithRollback(
		ctx, client, envName, target.Mode, target, projectReplaced,
	)
	if err != nil {
		return rollbackProjectAdd(err, restoreService, restoreProvider)
	}
	reconciledDefault, reconciledChanged, restoreReconciled, err := reconcileAdoptedDeploymentsWithWriter(
		ctx,
		client,
		projectRoot,
		envName,
		target,
		serviceName,
		a.flags.noPrompt,
		policyWarningWriterForOutput(a.stderr, a.flags),
	)
	if err != nil {
		return rollbackProjectAdd(err, restoreEnvironment, restoreService, restoreProvider)
	}
	if reconciledDefault != "" {
		effectiveValues["AZURE_AI_MODEL_DEPLOYMENT_NAME"] = reconciledDefault
	}
	if reconciledChanged {
		refreshedValues, readErr := currentProjectEnvironment(ctx, client, envName)
		if readErr != nil {
			return rollbackProjectAdd(
				readErr, restoreReconciled, restoreEnvironment, restoreService, restoreProvider,
			)
		}
		effectiveValues = refreshedValues
	}
	restoreDeploymentDefault := func() error { return nil }
	reconciledService, _, discoverErr := reconciler.discoverProjectService(ctx)
	if discoverErr != nil {
		return rollbackProjectAdd(
			discoverErr,
			restoreReconciled,
			restoreEnvironment,
			restoreService,
			restoreProvider,
		)
	}
	if reconciledService != nil &&
		strings.TrimSpace(effectiveValues["AZURE_AI_MODEL_DEPLOYMENT_NAME"]) == "" {
		defaultName, nameErr := defaultModelDeploymentName(
			effectiveValues[projectDeploymentsEnvKey],
			reconciledService.Resolved,
		)
		if nameErr != nil {
			return rollbackProjectAdd(
				nameErr,
				restoreReconciled,
				restoreEnvironment,
				restoreService,
				restoreProvider,
			)
		}
		if defaultName != "" {
			if _, err := client.Environment().SetValue(ctx, &azdext.SetEnvRequest{
				EnvName: envName,
				Key:     "AZURE_AI_MODEL_DEPLOYMENT_NAME",
				Value:   defaultName,
			}); err != nil {
				return rollbackProjectAdd(
					fmt.Errorf(
						"set default project deployment: %w",
						err,
					),
					restoreReconciled,
					restoreEnvironment,
					restoreService,
					restoreProvider,
				)
			}
			effectiveValues["AZURE_AI_MODEL_DEPLOYMENT_NAME"] = defaultName
			restoreDeploymentDefault = func() error {
				return withProjectRollbackContext(ctx, func(rollbackCtx context.Context) error {
					_, err := client.Environment().SetValue(
						rollbackCtx,
						&azdext.SetEnvRequest{
							EnvName: envName,
							Key:     "AZURE_AI_MODEL_DEPLOYMENT_NAME",
							Value:   "",
						},
					)
					return err
				})
			}
		}
	}
	if infra := a.flags.infra; infra != "" {
		ejectValues := maps.Clone(effectiveValues)
		ejectValues["AZURE_ENV_NAME"] = envName
		if err := ejectProjectInfraWithTarget(
			ctx,
			client,
			projectRoot,
			serviceName,
			infra,
			target,
			ejectValues,
		); err != nil {
			return rollbackProjectAdd(
				err,
				restoreDeploymentDefault,
				restoreReconciled,
				restoreEnvironment,
				restoreService,
				restoreInfra,
			)
		}
	}

	result := projectAddOutput{
		SchemaVersion:   projectOutputSchemaVersion,
		ProducerVersion: projectOutputProducerVersion(),
		ServiceName:     serviceName,
		Mode:            string(target.Mode),
		Mutation:        mutation,
		Endpoint:        target.Endpoint,
		ResourceID:      target.ResourceId,
	}
	registryID := effectiveValues["AZURE_CONTAINER_REGISTRY_RESOURCE_ID"]
	mode := effectiveValues["AZD_FOUNDRY_ACR_MODE"]
	if a.flags.deployedBinding != nil {
		if registryID == "" {
			registryID = a.flags.deployedBinding.RegistryResourceID
		}
		if mode == "" {
			mode = a.flags.deployedBinding.Mode
		}
	}
	if registryID != "" {
		result.ContainerRegistry = &projectRegistryOutput{
			ResourceID: registryID,
			ExternallyOwned: mode == "reuse-connect" || mode == "already-connected" ||
				mode == "" && target.Mode != projectModeNew,
		}
	}
	registryChanged := target.ACRResourceID != "" &&
		(!strings.EqualFold(oldValues["AZURE_CONTAINER_REGISTRY_RESOURCE_ID"], target.ACRResourceID) ||
			oldValues["AZD_FOUNDRY_ACR_MODE"] != "reuse-connect")
	result.Mutation = projectAddMutation(mutation, reconciledChanged || registryChanged)
	writeProjectEndpointWarning(
		a.stderr,
		target.EndpointPathWarning,
		a.flags.output,
		a.flags.noPrompt,
	)

	return writeProjectAddOutput(a.stdout, a.flags.output, result)
}

func projectAddMutation(mutation string, reconciledChanged bool) string {
	if mutation == "unchanged" && reconciledChanged {
		return "updated"
	}
	return mutation
}

func rollbackProjectAdd(
	operationErr error,
	rollbacks ...func() error,
) error {
	var rollbackErrs []error
	for _, rollback := range rollbacks {
		if err := rollback(); err != nil {
			rollbackErrs = append(
				rollbackErrs,
				fmt.Errorf("rollback project add: %w", err),
			)
		}
	}
	if len(rollbackErrs) == 0 {
		return operationErr
	}
	return errors.Join(append([]error{operationErr}, rollbackErrs...)...)
}

const projectRollbackTimeout = 30 * time.Second

func withProjectRollbackContext(
	ctx context.Context,
	rollback func(context.Context) error,
) error {
	rollbackCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		projectRollbackTimeout,
	)
	defer cancel()
	return rollback(rollbackCtx)
}

func policyWarningWriterForOutput(stderr io.Writer, flags *projectAddFlags) io.Writer {
	if flags != nil && (flags.output == "json" || flags.output == "none") {
		return nil
	}
	return stderr
}

func writeProjectEndpointWarning(
	writer io.Writer,
	pathWarning bool,
	output string,
	noPrompt bool,
) {
	if !pathWarning || noPrompt || output == "json" || output == "none" {
		return
	}
	_, _ = fmt.Fprintln(
		writer,
		"warning: the endpoint path does not look like /api/projects/<project>; "+
			"verify this is the correct Foundry project endpoint.",
	)
}

func (a *ProjectAddAction) environmentName() string {
	if a.extCtx != nil {
		return a.extCtx.Environment
	}
	return ""
}

func resolveProjectTarget(
	ctx context.Context,
	client *azdext.AzdClient,
	project *azdext.ProjectConfig,
	service *projectServiceInfo,
	values map[string]string,
	flags *projectAddFlags,
) (*resolvedProject, error) {
	defer phasetelemetry.Start(ctx, phasetelemetry.ProjectResolution)()

	projectID, endpoint := flags.projectID, flags.projectEndpoint
	if flags.newProject || flags.preserveProjectID != "" && !explicitProjectTarget(flags) {
		return &resolvedProject{Mode: projectModeNew}, nil
	}
	if projectID != "" {
		return lookupResolvedProject(ctx, client, projectID)
	}
	if endpoint != "" {
		return resolvedProjectFromEndpoint(endpoint)
	}
	serviceEndpointValue := ""
	if service != nil {
		serviceEndpointValue = serviceEndpoint(service.Resolved)
	}
	envProjectID := values["AZURE_AI_PROJECT_ID"]
	if serviceEndpointValue != "" && envProjectID != "" {
		inferred, err := lookupResolvedProject(ctx, client, envProjectID)
		if err != nil {
			return nil, err
		}
		if !projectEndpointMatchesTarget(serviceEndpointValue, inferred) {
			if flags.noPrompt {
				return nil, exterrors.Validation(
					"project_target_mismatch",
					"the configured project endpoint and AZURE_AI_PROJECT_ID identify different projects",
					"rerun with --project-id or --project-endpoint to select the intended project",
				)
			}
			choice, promptErr := client.Prompt().Select(ctx, &azdext.SelectRequest{
				Options: &azdext.SelectOptions{
					Message: "The project service and environment identify different projects. Which should be used?",
					Choices: []*azdext.SelectChoice{
						{Label: "Use the environment project", Value: "environment"},
						{Label: "Keep the configured endpoint", Value: "endpoint"},
					},
				},
			})
			if promptErr != nil {
				return nil, fmt.Errorf("resolve project target mismatch: %w", promptErr)
			}
			if choice.GetValue() == 1 {
				return resolvedProjectFromEndpoint(serviceEndpointValue)
			}
		}
		return inferred, nil
	}
	if envProjectID != "" {
		return lookupResolvedProject(ctx, client, envProjectID)
	}
	if serviceEndpointValue != "" {
		return resolvedProjectFromEndpoint(serviceEndpointValue)
	}
	if flags.noPrompt {
		return &resolvedProject{Mode: projectModeNew}, nil
	}
	return promptProjectTarget(ctx, client, values)
}

func promptProjectTarget(
	ctx context.Context,
	client *azdext.AzdClient,
	values map[string]string,
) (*resolvedProject, error) {
	choices := []*azdext.SelectChoice{
		{Label: "Create a new Foundry project", Value: "new"},
		{Label: "Use an existing Foundry project", Value: "existing"},
	}
	response, err := client.Prompt().Select(ctx, &azdext.SelectRequest{
		Options: &azdext.SelectOptions{
			Message: "Select a Foundry project configuration",
			Choices: choices,
		},
	})
	if err != nil {
		if exterrors.IsCancellation(err) {
			return nil, exterrors.Cancelled("project selection was cancelled")
		}
		return nil, fmt.Errorf("select Foundry project configuration: %w", err)
	}
	index := int(response.GetValue())
	if index < 0 || index >= len(choices) {
		return nil, exterrors.Validation(
			"project_selection_invalid",
			"the project selection response was invalid",
			"retry `azd ai project add`",
		)
	}
	if choices[index].GetValue() == "new" {
		return &resolvedProject{Mode: projectModeNew}, nil
	}

	subscriptionID, userTenantID, err := resolveInteractiveSubscription(
		ctx, client, values,
	)
	if err != nil {
		return nil, err
	}
	projects, err := listFoundryProjects(
		ctx, subscriptionID, userTenantID,
	)
	if err != nil {
		return nil, err
	}
	if len(projects) == 0 {
		return nil, exterrors.Validation(
			"project_not_found",
			"no Foundry projects were found in the selected subscription",
			"choose a different subscription or create a new project",
		)
	}
	projectChoices := make([]*azdext.SelectChoice, len(projects))
	for i := range projects {
		projectChoices[i] = &azdext.SelectChoice{
			Label: fmt.Sprintf(
				"%s (%s, %s)",
				projects[i].ProjectName,
				projects[i].AccountName,
				projects[i].Location,
			),
			Value: projects[i].ResourceId,
		}
	}
	response, err = client.Prompt().Select(ctx, &azdext.SelectRequest{
		Options: &azdext.SelectOptions{
			Message: "Select an existing Foundry project",
			Choices: projectChoices,
		},
	})
	if err != nil {
		if exterrors.IsCancellation(err) {
			return nil, exterrors.Cancelled("Foundry project selection was cancelled")
		}
		return nil, fmt.Errorf("select existing Foundry project: %w", err)
	}
	index = int(response.GetValue())
	if index < 0 || index >= len(projects) {
		return nil, exterrors.Validation(
			"project_selection_invalid",
			"the Foundry project selection response was invalid",
			"retry `azd ai project add`",
		)
	}
	return lookupResolvedProject(ctx, client, projects[index].ResourceId)
}

func resolveInteractiveSubscription(
	ctx context.Context,
	client *azdext.AzdClient,
	values map[string]string,
) (string, string, error) {
	defer phasetelemetry.Start(ctx, phasetelemetry.SubscriptionSelection)()

	subscriptionID := strings.TrimSpace(values["AZURE_SUBSCRIPTION_ID"])
	userTenantID := strings.TrimSpace(values["AZURE_TENANT_ID"])
	if subscriptionID == "" {
		response, err := client.Prompt().PromptSubscription(
			ctx, &azdext.PromptSubscriptionRequest{},
		)
		if err != nil {
			return "", "", fmt.Errorf("select Azure subscription: %w", err)
		}
		if response.GetSubscription() == nil ||
			strings.TrimSpace(response.Subscription.GetId()) == "" {
			return "", "", exterrors.Dependency(
				exterrors.CodeMissingAzureSubscription,
				"no Azure subscription was selected",
				"select an Azure subscription and retry",
			)
		}
		subscriptionID = response.Subscription.GetId()
		userTenantID = response.Subscription.GetUserTenantId()
	} else {
		tenantResponse, err := client.Account().LookupTenant(
			ctx, &azdext.LookupTenantRequest{SubscriptionId: subscriptionID},
		)
		if err != nil {
			return "", "", exterrors.Auth(
				exterrors.CodeTenantLookupFailed,
				fmt.Sprintf(
					"failed to lookup tenant for subscription %s: %s",
					subscriptionID,
					err,
				),
				"verify your Azure login with `azd auth login`",
			)
		}
		if tenantResponse.GetTenantId() != "" {
			userTenantID = tenantResponse.GetTenantId()
		}
	}
	return subscriptionID, userTenantID, nil
}

func listFoundryProjects(
	ctx context.Context,
	subscriptionID, userTenantID string,
) ([]resolvedProject, error) {
	defer phasetelemetry.Start(ctx, phasetelemetry.AzureQuery)()

	credential, err := azidentity.NewAzureDeveloperCLICredential(
		&azidentity.AzureDeveloperCLICredentialOptions{
			TenantID:                   userTenantID,
			AdditionallyAllowedTenants: []string{"*"},
		},
	)
	if err != nil {
		return nil, exterrors.Auth(
			exterrors.CodeCredentialCreationFailed,
			fmt.Sprintf("failed to create Azure credential: %s", err),
			"run `azd auth login` and retry",
		)
	}
	resourcesClient, err := armresources.NewClient(
		subscriptionID, credential, azure.NewArmClientOptions(),
	)
	if err != nil {
		return nil, fmt.Errorf("create Azure resources client: %w", err)
	}
	pager := resourcesClient.NewListPager(&armresources.ClientListOptions{
		Filter: new(fmt.Sprintf("resourceType eq '%s'", foundryProjectResourceType)),
	})
	var projects []resolvedProject
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, exterrors.ServiceFromAzure(
				err, exterrors.OpCognitiveAccountList,
			)
		}
		for _, resource := range page.Value {
			if resource == nil || resource.ID == nil {
				continue
			}
			project, err := projectFromResourceID(*resource.ID)
			if err != nil {
				continue
			}
			project.UserTenantId = userTenantID
			if resource.Location != nil {
				project.Location = *resource.Location
			}
			projects = append(projects, *project)
		}
	}
	slices.SortFunc(projects, func(left, right resolvedProject) int {
		return strings.Compare(
			strings.ToLower(left.ResourceId),
			strings.ToLower(right.ResourceId),
		)
	})
	return projects, nil
}

func confirmExplicitProjectReplacement(
	ctx context.Context,
	client *azdext.AzdClient,
	target *resolvedProject,
	service *projectServiceInfo,
	values map[string]string,
	flags *projectAddFlags,
) error {
	if target == nil || !explicitProjectTarget(flags) || flags.force {
		return nil
	}
	oldEndpoint := serviceEndpoint(nil)
	if service != nil {
		oldEndpoint = serviceEndpoint(service.Resolved)
	}
	if oldEndpoint == "" {
		oldEndpoint = strings.TrimSpace(values["FOUNDRY_PROJECT_ENDPOINT"])
	}
	oldID := strings.TrimSpace(values["AZURE_AI_PROJECT_ID"])
	if (oldEndpoint == "" && oldID == "") ||
		(oldEndpoint == "" || projectEndpointMatchesTarget(oldEndpoint, target)) &&
			(oldID == "" || strings.EqualFold(oldID, target.ResourceId)) {
		return nil
	}
	if flags.noPrompt {
		return exterrors.Validation(
			"project_replacement_requires_force",
			"the explicit project target differs from the configured project",
			"rerun with --force to replace the configured project in --no-prompt mode",
		)
	}
	choices := []*azdext.SelectChoice{
		{
			Label: "Update the project configuration",
			Value: "update",
		},
		{
			Label: "Cancel",
			Value: "cancel",
		},
	}
	response, err := client.Prompt().Select(ctx, &azdext.SelectRequest{
		Options: &azdext.SelectOptions{
			Message: fmt.Sprintf(
				"Replace the configured project %q with %q?",
				redactProjectEndpoint(firstNonEmpty(oldEndpoint, oldID)),
				redactProjectEndpoint(
					firstNonEmpty(target.Endpoint, target.ResourceId),
				),
			),
			Choices: choices,
		},
	})
	if err != nil {
		if exterrors.IsCancellation(err) {
			return exterrors.Cancelled("project replacement was cancelled")
		}
		return fmt.Errorf("confirm project replacement: %w", err)
	}
	if response.GetValue() != 0 {
		return exterrors.Cancelled("project replacement was cancelled")
	}
	return nil
}

func explicitProjectTarget(flags *projectAddFlags) bool {
	return strings.TrimSpace(flags.projectID) != "" ||
		strings.TrimSpace(flags.projectEndpoint) != ""
}

func resolveAzureContext(
	ctx context.Context,
	client *azdext.AzdClient,
	target *resolvedProject,
	values map[string]string,
	noPrompt bool,
) error {
	if target == nil || target.Mode == projectModeExistingEndpoint {
		return nil
	}
	targetSubscriptionID := strings.TrimSpace(target.SubscriptionId)
	needSubscription := targetSubscriptionID == "" &&
		strings.TrimSpace(values["AZURE_SUBSCRIPTION_ID"]) == ""
	needLocation := strings.TrimSpace(target.Location) == "" &&
		strings.TrimSpace(values["AZURE_LOCATION"]) == ""
	if noPrompt || (!needSubscription && !needLocation) {
		return nil
	}
	if needSubscription || (needLocation && targetSubscriptionID == "") {
		subscriptionID, userTenantID, err := resolveInteractiveSubscription(
			ctx, client, values,
		)
		if err != nil {
			return err
		}
		target.SubscriptionId = subscriptionID
		target.UserTenantId = userTenantID
	}
	if needLocation {
		defer phasetelemetry.Start(ctx, phasetelemetry.LocationSelection)()

		azureContext := &azdext.AzureContext{
			Scope: &azdext.AzureScope{
				SubscriptionId: target.SubscriptionId,
				TenantId:       target.UserTenantId,
			},
		}
		response, err := client.Prompt().PromptLocation(ctx, &azdext.PromptLocationRequest{
			AzureContext: azureContext,
		})
		if err != nil {
			return fmt.Errorf("select Azure location: %w", err)
		}
		if response.GetLocation() == nil || response.Location.GetName() == "" {
			return exterrors.Validation(
				"project_location_required",
				"an Azure location is required to create a Foundry project",
				"select an Azure location and retry",
			)
		}
		target.Location = response.Location.GetName()
	}
	return nil
}

func projectFromResourceID(resourceID string) (*resolvedProject, error) {
	resourceID = strings.TrimSpace(resourceID)
	matches := projectResourceIDPattern.FindStringSubmatch(resourceID)
	if len(matches) != 5 {
		return nil, exterrors.Validation(
			"invalid_project_id",
			"the project ID must be a Microsoft.CognitiveServices project resource ID",
			"provide /subscriptions/<id>/resourceGroups/<rg>/providers/"+
				"Microsoft.CognitiveServices/accounts/<account>/projects/<project>",
		)
	}
	canonicalID := fmt.Sprintf(
		"/subscriptions/%s/resourceGroups/%s/providers/Microsoft.CognitiveServices/accounts/%s/projects/%s",
		matches[1], matches[2], matches[3], matches[4],
	)
	return &resolvedProject{
		Mode:              projectModeExistingID,
		ResourceId:        canonicalID,
		SubscriptionId:    matches[1],
		ResourceGroupName: matches[2],
		AccountName:       matches[3],
		ProjectName:       matches[4],
		Endpoint:          fmt.Sprintf("https://%s.services.ai.azure.com/api/projects/%s", matches[3], matches[4]),
		OpenAIEndpoint:    fmt.Sprintf("https://%s.openai.azure.com/", matches[3]),
	}, nil
}

func resolvedProjectFromEndpoint(endpoint string) (*resolvedProject, error) {
	normalized, pathWarning, err := validateProjectEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	parsed := strings.TrimPrefix(normalized, "https://")
	host, path, _ := strings.Cut(parsed, "/")
	account := strings.TrimSuffix(host, ".services.ai.azure.com")
	projectName := ""
	projectPath := "/" + path
	if index := strings.Index(projectPath, projectEndpointPathPrefix); index >= 0 {
		projectName = strings.Trim(
			strings.TrimPrefix(projectPath[index:], projectEndpointPathPrefix),
			"/",
		)
	}
	return &resolvedProject{
		Mode:                projectModeExistingEndpoint,
		AccountName:         account,
		ProjectName:         projectName,
		Endpoint:            normalized,
		EndpointPathWarning: pathWarning,
	}, nil
}

func lookupResolvedProject(
	ctx context.Context,
	client *azdext.AzdClient,
	resourceID string,
) (*resolvedProject, error) {
	project, err := projectFromResourceID(resourceID)
	if err != nil {
		return nil, err
	}
	defer phasetelemetry.Start(ctx, phasetelemetry.AzureQuery)()

	tenantResponse, err := client.Account().LookupTenant(ctx,
		&azdext.LookupTenantRequest{SubscriptionId: project.SubscriptionId})
	if err != nil {
		return nil, exterrors.Auth(
			exterrors.CodeTenantLookupFailed,
			fmt.Sprintf("failed to lookup tenant for subscription %s: %s", project.SubscriptionId, err),
			"verify your Azure login with `azd auth login`",
		)
	}
	project.UserTenantId = tenantResponse.GetTenantId()
	credential, err := azidentity.NewAzureDeveloperCLICredential(
		&azidentity.AzureDeveloperCLICredentialOptions{
			TenantID:                   project.UserTenantId,
			AdditionallyAllowedTenants: []string{"*"},
		},
	)
	if err != nil {
		return nil, exterrors.Auth(
			exterrors.CodeCredentialCreationFailed,
			fmt.Sprintf("failed to create Azure credential: %s", err),
			"run `azd auth login` and retry",
		)
	}
	return hydrateResolvedProject(ctx, project, credential, azure.NewArmClientOptions())
}

func hydrateResolvedProject(
	ctx context.Context,
	project *resolvedProject,
	credential azcore.TokenCredential,
	options *arm.ClientOptions,
) (*resolvedProject, error) {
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
		return nil, exterrors.ServiceFromAzure(err, exterrors.OpCognitiveAccountList)
	}
	project.Endpoint = metadata.Endpoint
	project.OpenAIEndpoint = metadata.OpenAIEndpoint
	if metadata.Project.Location != nil {
		project.Location = *metadata.Project.Location
	}
	return project, nil
}

func projectRootPath() string {
	if root, err := azdext.GetProjectDir(); err == nil && root != "" {
		return root
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return "."
}

func ensureProject(
	ctx context.Context,
	client *azdext.AzdClient,
	projectRoot string,
) (*azdext.ProjectConfig, bool, error) {
	return ensureProjectWithEnvironment(ctx, client, projectRoot, "")
}

func ensureProjectWithEnvironment(
	ctx context.Context,
	client *azdext.AzdClient,
	projectRoot string,
	environment string,
) (*azdext.ProjectConfig, bool, error) {
	defer phasetelemetry.Start(ctx, phasetelemetry.ProjectResolution)()

	exists, err := projectFileExists(projectRoot)
	if err != nil {
		return nil, false, err
	}
	if !exists {
		envName := environment
		if envName == "" {
			envName = deriveProjectEnvironmentName(projectRoot)
		}
		if err := scaffoldProject(ctx, client, envName); err != nil {
			return nil, false, err
		}
	}

	response, err := client.Project().Get(ctx, &azdext.EmptyRequest{})
	if err != nil {
		return nil, false, fmt.Errorf("load project configuration: %w", err)
	}
	if response.GetProject() != nil {
		if !exists {
			return response.Project, true, nil
		}
		return response.Project, false, nil
	}
	return nil, false, exterrors.Dependency(
		"project_not_found",
		"the azd host returned no project configuration",
		"create an azure.yaml project and retry",
	)
}

func projectFileExists(projectRoot string) (bool, error) {
	for _, name := range []string{"azure.yaml", "azure.yml"} {
		path := filepath.Join(projectRoot, name)
		info, err := os.Stat(path)
		switch {
		case err == nil:
			if !info.IsDir() {
				return true, nil
			}
		case errors.Is(err, fs.ErrNotExist):
			continue
		default:
			return false, fmt.Errorf("check project file %q: %w", path, err)
		}
	}
	return false, nil
}

func scaffoldProject(
	ctx context.Context,
	client *azdext.AzdClient,
	envName string,
) error {
	workflow := &azdext.Workflow{
		Name: "init",
		Steps: []*azdext.WorkflowStep{{
			Command: &azdext.WorkflowCommand{Args: []string{
				"init", "--minimal", "--no-prompt", "--environment", envName,
			}},
		}},
	}
	if _, err := client.Workflow().Run(ctx, &azdext.RunWorkflowRequest{Workflow: workflow}); err != nil {
		if errors.Is(err, context.Canceled) {
			return exterrors.Cancelled("project initialization was cancelled")
		}
		return exterrors.Dependency(
			"project_init_failed",
			fmt.Sprintf("failed to initialize project: %s", err),
			"check the project directory is writable and retry",
		)
	}
	return nil
}

func writeFoundryProvider(
	ctx context.Context,
	client *azdext.AzdClient,
	project *azdext.ProjectConfig,
) error {
	if err := validateFoundryProvider(project); err != nil {
		return err
	}
	infraDeclaration, err := readProjectInfraDeclaration(project)
	if err != nil {
		return err
	}
	if project != nil && project.GetInfra() != nil &&
		project.GetInfra().GetProvider() != "" {
		return nil
	}
	if infraDeclaration.layerCount > 0 {
		return nil
	}
	oldProvider, oldPath := projectInfraConfig(project)
	if err := setProjectConfigString(
		ctx,
		client,
		"infra.provider",
		provisioning.FoundryProviderName,
	); err != nil {
		return fmt.Errorf("set Foundry infrastructure provider: %w", err)
	}
	if err := unsetProjectConfigValue(ctx, client, "infra.path"); err != nil {
		operationErr := fmt.Errorf("remove starter infrastructure path: %w", err)
		if restoreErr := withProjectRollbackContext(
			ctx,
			func(rollbackCtx context.Context) error {
				return restoreProjectInfraConfig(
					rollbackCtx,
					client,
					oldProvider,
					oldPath,
				)
			},
		); restoreErr != nil {
			return errors.Join(
				operationErr,
				fmt.Errorf("restore project infrastructure config: %w", restoreErr),
			)
		}
		return operationErr
	}
	return nil
}

func projectInfraConfig(project *azdext.ProjectConfig) (provider, path string) {
	if project == nil || project.GetInfra() == nil {
		return "", ""
	}
	return project.GetInfra().GetProvider(), project.GetInfra().GetPath()
}

func setProjectConfigString(
	ctx context.Context,
	client *azdext.AzdClient,
	path, value string,
) error {
	return setProjectConfigValue(ctx, client, path, value)
}

func setProjectConfigValue(
	ctx context.Context,
	client *azdext.AzdClient,
	path string,
	value any,
) error {
	structValue, err := structpb.NewValue(value)
	if err != nil {
		return err
	}
	_, err = client.Project().SetConfigValue(ctx,
		&azdext.SetProjectConfigValueRequest{
			Path:  path,
			Value: structValue,
		})
	return err
}

func unsetProjectConfigValue(
	ctx context.Context,
	client *azdext.AzdClient,
	path string,
) error {
	_, err := client.Project().UnsetConfig(ctx,
		&azdext.UnsetProjectConfigRequest{Path: path})
	return err
}

func restoreProjectInfraConfig(
	ctx context.Context,
	client *azdext.AzdClient,
	provider, path string,
) error {
	var restoreErrs []error
	if provider == "" {
		if err := unsetProjectConfigValue(ctx, client, "infra.provider"); err != nil {
			restoreErrs = append(restoreErrs, err)
		}
	} else if err := setProjectConfigString(
		ctx,
		client,
		"infra.provider",
		provider,
	); err != nil {
		restoreErrs = append(restoreErrs, err)
	}
	if path == "" {
		if err := unsetProjectConfigValue(ctx, client, "infra.path"); err != nil {
			restoreErrs = append(restoreErrs, err)
		}
	} else if err := setProjectConfigString(
		ctx,
		client,
		"infra.path",
		path,
	); err != nil {
		restoreErrs = append(restoreErrs, err)
	}
	return errors.Join(restoreErrs...)
}

func restoreProjectInfraLayers(
	ctx context.Context,
	client *azdext.AzdClient,
	layers []map[string]any,
) error {
	if layers == nil {
		return unsetProjectConfigValue(ctx, client, "infra.layers")
	}
	values := make([]any, len(layers))
	for i := range layers {
		values[i] = layers[i]
	}
	return setProjectConfigValue(ctx, client, "infra.layers", values)
}

func validateFoundryProvider(project *azdext.ProjectConfig) error {
	infraDeclaration, err := readProjectInfraDeclaration(project)
	if err != nil {
		return err
	}
	if infraDeclaration.layerCount > 0 {
		if infraDeclaration.rootProvider == provisioning.FoundryProviderName {
			return exterrors.Validation(
				"infra_provider_conflict",
				fmt.Sprintf(
					"infra.provider is %q while infra.layers is also declared; the root Foundry provider "+
						"cannot be combined with named layers",
					provisioning.FoundryProviderName,
				),
				"keep one named Foundry layer with provider microsoft.foundry "+
					"instead of setting the root provider",
			)
		}
		if infraDeclaration.foundryLayerCount == 0 {
			if infraDeclaration.ejectedTerraformLayerCount == 1 {
				return nil
			}
			return exterrors.Validation(
				"infra_provider_conflict",
				"azure.yaml declares named infrastructure layers without a Foundry layer",
				"configure exactly one layer with provider microsoft.foundry "+
					"before initializing a Foundry project",
			)
		}
		if infraDeclaration.foundryLayerCount != 1 {
			return exterrors.Validation(
				"infra_provider_conflict",
				"azure.yaml declares more than one microsoft.foundry layer",
				"configure exactly one layer with provider microsoft.foundry "+
					"before initializing a Foundry project",
			)
		}
		return nil
	}
	if project != nil && project.GetInfra() != nil &&
		project.GetInfra().GetProvider() != "" &&
		project.GetInfra().GetProvider() != provisioning.FoundryProviderName {
		return exterrors.Validation(
			"infra_provider_conflict",
			fmt.Sprintf(
				"azure.yaml declares incompatible infrastructure provider %q",
				project.GetInfra().GetProvider(),
			),
			"keep the existing provider or remove it before generating Foundry infrastructure",
		)
	}

	if project != nil && project.GetInfra() != nil &&
		project.GetInfra().GetPath() != "" {
		infraPath := filepath.Clean(
			filepath.FromSlash(project.GetInfra().GetPath()),
		)
		if infraPath != filepath.Clean(filepath.FromSlash("infra")) {
			return exterrors.Validation(
				"infra_provider_conflict",
				fmt.Sprintf("azure.yaml uses custom infrastructure path %q", project.GetInfra().GetPath()),
				"remove the custom infrastructure path or keep the existing provider",
			)
		}
	}
	if project != nil && project.GetInfra() != nil &&
		project.GetInfra().GetProvider() != "" {
		return nil
	}
	if project != nil && project.GetPath() != "" {
		if _, err := os.Stat(filepath.Join(project.GetPath(), "infra")); err == nil {
			return exterrors.Validation(
				"infra_provider_conflict",
				"the project already contains user-owned infra/ files",
				"keep the existing infrastructure provider or remove infra/ explicitly",
			)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("check project infrastructure: %w", err)
		}
	}
	return nil
}

type projectInfraDeclaration struct {
	rootProvider               string
	rootPath                   string
	rootModule                 string
	layerCount                 int
	foundryLayerCount          int
	ejectedTerraformLayerCount int
	layers                     []map[string]any
	foundryLayer               *projectInfraLayer
}

type projectInfraLayer struct {
	index    int
	name     string
	path     string
	module   string
	provider string
}

func validateProjectInfraForAdd(project *azdext.ProjectConfig) error {
	infraDeclaration, err := readProjectInfraDeclaration(project)
	if err != nil {
		return err
	}
	if err := validateProjectInfraPathsContained(project, infraDeclaration); err != nil {
		return err
	}

	if infraDeclaration.layerCount > 0 {
		if infraDeclaration.rootProvider == provisioning.FoundryProviderName {
			return exterrors.Validation(
				"infra_provider_conflict",
				fmt.Sprintf(
					"infra.provider is %q while infra.layers is also declared; "+
						"the root Foundry provider cannot be combined with named layers",
					provisioning.FoundryProviderName,
				),
				"keep one named Foundry layer with provider microsoft.foundry "+
					"instead of setting the root provider",
			)
		}
		if infraDeclaration.foundryLayerCount > 1 {
			return exterrors.Validation(
				"infra_provider_conflict",
				"azure.yaml declares more than one microsoft.foundry layer",
				"configure exactly one layer with provider microsoft.foundry "+
					"before initializing a Foundry project",
			)
		}
		return nil
	}

	provider, infraPath, _ := effectiveProjectRootInfra(project, infraDeclaration)
	if infraPath != "" && provider == provisioning.FoundryProviderName && !isDefaultProjectInfraPath(infraPath) {
		return exterrors.Validation(
			"infra_provider_conflict",
			fmt.Sprintf("azure.yaml uses custom infrastructure path %q", infraPath),
			"remove the custom infrastructure path or keep the existing provider",
		)
	}
	return nil
}

func validateProjectInfraPathsContained(
	project *azdext.ProjectConfig,
	declaration projectInfraDeclaration,
) error {
	projectRoot := ""
	if project != nil {
		projectRoot = project.GetPath()
	}
	if declaration.layerCount > 0 {
		for _, layer := range declaration.layers {
			layerPath, _ := layer["path"].(string)
			if strings.TrimSpace(layerPath) == "" {
				continue
			}
			if _, err := resolveContainedProjectInfraPath(projectRoot, layerPath); err != nil {
				return err
			}
		}
		return nil
	}
	_, rawPath, _ := effectiveProjectRootInfra(project, declaration)
	if rawPath != "" {
		_, err := resolveContainedProjectInfraPath(projectRoot, rawPath)
		return err
	}
	return nil
}

func hasConfiguredProjectInfra(
	project *azdext.ProjectConfig,
	declaration projectInfraDeclaration,
) (bool, error) {
	if declaration.layerCount > 0 {
		return true, nil
	}
	provider, infraPath, module := effectiveProjectRootInfra(project, declaration)
	if provider != "" ||
		(infraPath != "" && !isDefaultProjectInfraPath(infraPath)) ||
		(module != "" && normalizeProjectInfraEjectModule(module) != "main") {
		return true, nil
	}
	if project != nil && project.GetPath() != "" {
		if _, err := os.Stat(filepath.Join(project.GetPath(), "infra")); err == nil {
			return true, nil
		} else if !os.IsNotExist(err) {
			return false, fmt.Errorf("check project infrastructure: %w", err)
		}
	}
	return false, nil
}

func effectiveProjectRootInfra(
	project *azdext.ProjectConfig,
	declaration projectInfraDeclaration,
) (provider, path, module string) {
	provider, path = projectInfraConfig(project)
	provider = strings.TrimSpace(provider)
	path = strings.TrimSpace(path)
	if project != nil && project.GetInfra() != nil {
		module = strings.TrimSpace(project.GetInfra().GetModule())
	}
	if provider == "" {
		provider = declaration.rootProvider
	}
	if path == "" {
		path = declaration.rootPath
	}
	if module == "" {
		module = declaration.rootModule
	}
	return provider, path, module
}

func isDefaultProjectInfraPath(path string) bool {
	return filepath.Clean(filepath.FromSlash(path)) == filepath.Clean(filepath.FromSlash("infra"))
}

func invalidProjectInfraPathError(rawPath string) error {
	return exterrors.Validation(
		exterrors.CodeInvalidAzureYaml,
		fmt.Sprintf("infrastructure path %q must be inside the project", rawPath),
		"set the infrastructure path to a directory inside the project",
	)
}

func resolveContainedProjectInfraPath(projectRoot, rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	normalized := strings.ReplaceAll(trimmed, "\\", "/")
	if trimmed == "" || filepath.IsAbs(filepath.FromSlash(trimmed)) ||
		strings.HasPrefix(normalized, "/") || strings.Contains(normalized, ":") ||
		slices.Contains(strings.Split(normalized, "/"), "..") {
		return "", invalidProjectInfraPathError(rawPath)
	}
	cleanPath := filepath.Clean(filepath.FromSlash(trimmed))
	if strings.TrimSpace(projectRoot) == "" {
		return cleanPath, nil
	}
	absRoot, err := filepath.Abs(projectRoot)
	if err != nil {
		return "", fmt.Errorf("resolve project root: %w", err)
	}
	absTarget := filepath.Join(absRoot, cleanPath)
	if !osutil.IsPathContained(absRoot, absTarget) {
		return "", invalidProjectInfraPathError(rawPath)
	}
	rootReal, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf("resolve project root symlinks: %w", err)
	}
	existing := absTarget
	for {
		if _, statErr := os.Lstat(existing); statErr == nil {
			break
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return "", fmt.Errorf("inspect infrastructure path %q: %w", rawPath, statErr)
		}
		if parent := filepath.Dir(existing); parent != existing {
			existing = parent
		} else {
			break
		}
	}
	existingReal, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", fmt.Errorf("resolve infrastructure path symlinks: %w", err)
	}
	if !osutil.IsPathContained(rootReal, existingReal) {
		return "", exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("infrastructure path %q escapes the project through a symbolic link", rawPath),
			"set the infrastructure path to a directory inside the project",
		)
	}
	return absTarget, nil
}

func readProjectInfraDeclaration(
	project *azdext.ProjectConfig,
) (projectInfraDeclaration, error) {
	if project == nil || project.GetPath() == "" {
		return projectInfraDeclaration{}, nil
	}
	projectFile, err := projectFilePath(project.GetPath())
	if err != nil {
		return projectInfraDeclaration{}, err
	}
	// #nosec G304
	raw, err := os.ReadFile(projectFile)
	if err != nil {
		return projectInfraDeclaration{}, fmt.Errorf(
			"read %s for infrastructure configuration: %w",
			projectFile,
			err,
		)
	}
	var document struct {
		Infra struct {
			Provider string           `yaml:"provider"`
			Path     string           `yaml:"path"`
			Module   string           `yaml:"module"`
			Layers   []map[string]any `yaml:"layers"`
		} `yaml:"infra"`
	}
	if err := yaml.Unmarshal(raw, &document); err != nil {
		return projectInfraDeclaration{}, exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("parse %s infrastructure configuration: %s", projectFile, err),
			"verify azure.yaml is valid YAML",
		)
	}
	declaration := projectInfraDeclaration{
		rootProvider: strings.TrimSpace(document.Infra.Provider),
		rootPath:     strings.TrimSpace(document.Infra.Path),
		rootModule:   strings.TrimSpace(document.Infra.Module),
		layerCount:   len(document.Infra.Layers),
		layers:       document.Infra.Layers,
	}
	for index, layer := range document.Infra.Layers {
		name, _ := layer["name"].(string)
		path, _ := layer["path"].(string)
		module, _ := layer["module"].(string)
		provider, _ := layer["provider"].(string)
		provider = strings.TrimSpace(provider)
		if provider == "" {
			provider = declaration.rootProvider
		}
		if provider == provisioning.FoundryProviderName {
			declaration.foundryLayerCount++
			declaration.foundryLayer = &projectInfraLayer{
				index:    index,
				name:     strings.TrimSpace(name),
				path:     strings.TrimSpace(path),
				module:   strings.TrimSpace(module),
				provider: provider,
			}
		}
		if provider == provisioning.TerraformProviderName &&
			isFoundryTerraformLayer(project.GetPath(), path, module) {
			declaration.ejectedTerraformLayerCount++
		}
	}
	return declaration, nil
}

func isFoundryTerraformLayer(projectRoot, path, module string) bool {
	if projectRoot == "" || strings.TrimSpace(path) == "" {
		return false
	}
	if module == "" {
		module = "main"
	}
	infraDir, err := resolveContainedProjectInfraPath(projectRoot, path)
	if err != nil {
		return false
	}
	// #nosec G304 -- infraDir is derived from project config.
	marker, err := os.ReadFile(filepath.Join(infraDir, foundryEjectionMarker))
	if err == nil {
		return string(marker) == foundryTerraformMarkerVersion
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if _, err := os.Stat(filepath.Join(infraDir, module+".tfvars.json")); err != nil {
		return false
	}
	// Support Terraform ejection created before the marker was added.
	// #nosec G304
	main, err := os.ReadFile(filepath.Join(infraDir, "main.tf"))
	if err != nil {
		return false
	}
	source := string(main)
	return strings.Contains(source, `resource "azapi_resource" "foundry_account"`) &&
		strings.Contains(source, `resource "azapi_resource" "project"`)
}

func validateExistingEndpointMode(
	service *projectServiceInfo,
	endpoint string,
	infra string,
	values map[string]string,
) error {
	if infra != "" {
		return exterrors.Dependency(
			exterrors.CodeInfraEjectRequiresProjectID,
			"infrastructure ejection requires a verified Foundry project resource ID",
			"rerun `azd ai project add --project-id <resource-id> --infra`",
		)
	}
	// Split connection services are reconciled by their own provider, not Projects.
	if hasPendingAcrProvision(values) {
		return exterrors.Dependency(
			"project_reconciliation_requires_project_id",
			"endpoint-only setup cannot reconcile a pending container registry",
			"rerun `azd ai project add --project-id <resource-id>` "+
				"before retaining project resources",
		)
	}
	deployments, present, err := provisioning.DecodeProjectDeployments(values[projectDeploymentsEnvKey])
	if err != nil {
		return err
	}
	sameEndpoint := false
	hasDeployments := len(deployments) > 0
	if service != nil {
		sameEndpoint = equalProjectEndpoint(serviceEndpoint(service.Resolved), endpoint)
		if !present {
			hasDeployments = hasManagedDeployments(service.Resolved) ||
				hasManagedDeployments(service.Raw)
		}
	}
	if hasDeployments &&
		(!sameEndpoint || strings.TrimSpace(values["AZURE_AI_PROJECT_ID"]) != "") {
		return exterrors.Dependency(
			"project_reconciliation_requires_project_id",
			"endpoint-only setup cannot retain managed model deployments "+
				"while clearing project identity",
			"rerun `azd ai project add --project-id <resource-id>` "+
				"before managing deployments",
		)
	}
	if service != nil && !sameEndpoint &&
		hasManagedProjectFields(service.Raw) {
		return exterrors.Dependency(
			"project_reconciliation_requires_project_id",
			"changing the project endpoint would move managed project configuration",
			"rerun `azd ai project add --project-id <resource-id>` before changing project identity",
		)
	}
	return nil
}

func validateExistingEndpointAgentAcr(
	projectRoot string,
	service *projectServiceInfo,
	values map[string]string,
) error {
	if service == nil {
		return nil
	}

	projectFile, err := projectFilePath(projectRoot)
	if err != nil {
		return err
	}
	// #nosec G304 -- projectFile is the active project's azure.yaml.
	rawAzureYAML, err := os.ReadFile(projectFile)
	if err != nil {
		return fmt.Errorf("read project file for endpoint-only validation: %w", err)
	}
	result, err := synthesis.SynthesizeExistingProject(synthesis.Input{
		RawAzureYAML:    rawAzureYAML,
		ServiceName:     service.Name,
		AcceptedHosts:   provisioning.FoundryProvisioningServiceHosts,
		Env:             values,
		PreserveVarRefs: true,
		ProjectRoot:     projectRoot,
	})
	if err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf(
				"synthesize Foundry project service %q: %s",
				service.Name,
				err,
			),
			"check the endpoint and agents fields under your Foundry project service",
		)
	}
	includeAcr, _ := result.Parameters["includeAcr"].(bool)
	if !includeAcr {
		return nil
	}

	return exterrors.Dependency(
		"project_reconciliation_requires_project_id",
		"endpoint-only setup cannot retain hosted agents that require a container registry",
		"rerun `azd ai project add --project-id <resource-id>` "+
			"before retaining hosted agents",
	)
}

func hasPendingAcrProvision(values map[string]string) bool {
	if values == nil ||
		strings.TrimSpace(values["AZURE_CONTAINER_REGISTRY_ENDPOINT"]) != "" {
		return false
	}
	for reason := range strings.SplitSeq(values["AI_AGENT_PENDING_PROVISION"], ",") {
		if strings.EqualFold(strings.TrimSpace(reason), "acr") {
			return true
		}
	}
	return false
}

func parseInfraProvider(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case provisioning.BicepProviderName:
		return provisioning.BicepProviderName, nil
	case provisioning.TerraformProviderName:
		return provisioning.TerraformProviderName, nil
	default:
		return "", exterrors.Validation(
			exterrors.CodeInvalidParameter,
			fmt.Sprintf("unsupported --infra value %q", value),
			"pass --infra=bicep or --infra=terraform",
		)
	}
}

type projectInfraEjectTarget struct {
	path   string
	module string
	layer  bool
}

func resolveProjectInfraEjectTarget(
	projectRoot string,
	declaration projectInfraDeclaration,
) (projectInfraEjectTarget, error) {
	target := projectInfraEjectTarget{
		path:   "infra",
		module: "main",
	}
	if declaration.layerCount == 0 {
		target.module = normalizeProjectInfraEjectModule(declaration.rootModule)
		if err := validateProjectInfraEjectModule(target.module); err != nil {
			return target, err
		}
		return target, nil
	}
	if declaration.foundryLayerCount != 1 {
		return target, exterrors.Validation(
			"infra_provider_conflict",
			"azure.yaml must declare exactly one microsoft.foundry layer",
			"configure exactly one layer with provider microsoft.foundry "+
				"before ejecting Foundry infrastructure",
		)
	}
	if declaration.foundryLayer == nil {
		return target, exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			"azure.yaml does not declare a Foundry infrastructure layer",
			"configure exactly one infra.layers[] entry with "+
				"provider microsoft.foundry",
		)
	}
	target.layer = true
	target.path = declaration.foundryLayer.path
	if target.path == "" {
		return target, exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			"the Foundry infrastructure layer must declare a path",
			"set infra.layers[].path to a project-relative directory",
		)
	}
	target.module = normalizeProjectInfraEjectModule(
		declaration.foundryLayer.module,
	)
	if filepath.IsAbs(filepath.FromSlash(target.path)) {
		return target, exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("Foundry infrastructure path %q must be project-relative",
				target.path),
			"set infra.layers[].path to a directory inside the project",
		)
	}
	cleanPath := filepath.Clean(filepath.FromSlash(target.path))
	if cleanPath == "." || cleanPath == ".." ||
		strings.HasPrefix(cleanPath, ".."+string(filepath.Separator)) {
		return target, exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("Foundry infrastructure path %q must be inside the project",
				target.path),
			"set infra.layers[].path to a directory inside the project",
		)
	}
	absRoot, err := filepath.Abs(projectRoot)
	if err != nil {
		return target, fmt.Errorf("resolve project root for infrastructure ejection: %w", err)
	}
	absTarget, err := filepath.Abs(filepath.Join(absRoot, cleanPath))
	if err != nil {
		return target, fmt.Errorf("resolve Foundry infrastructure path: %w", err)
	}
	relative, err := filepath.Rel(absRoot, absTarget)
	if err != nil || relative == "." || relative == ".." ||
		strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return target, exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("Foundry infrastructure path %q must be inside the project",
				target.path),
			"set infra.layers[].path to a directory inside the project",
		)
	}
	rootReal, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return target, fmt.Errorf("resolve project root symlinks: %w", err)
	}
	existingPath := absTarget
	for {
		if _, statErr := os.Lstat(existingPath); statErr == nil {
			break
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return target, fmt.Errorf(
				"inspect Foundry infrastructure path %q: %w",
				target.path,
				statErr,
			)
		}
		parent := filepath.Dir(existingPath)
		if parent == existingPath {
			break
		}
		existingPath = parent
	}
	existingReal, err := filepath.EvalSymlinks(existingPath)
	if err != nil {
		return target, fmt.Errorf("resolve Foundry infrastructure path: %w", err)
	}
	relative, err = filepath.Rel(rootReal, existingReal)
	if err != nil || relative == ".." ||
		strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return target, exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf(
				"Foundry infrastructure path %q escapes the project through a symbolic link",
				target.path,
			),
			"set infra.layers[].path to a directory inside the project",
		)
	}
	if err := validateProjectInfraEjectModule(target.module); err != nil {
		return target, err
	}
	return target, nil
}

func normalizeProjectInfraEjectModule(module string) string {
	if module == "" || filepath.ToSlash(module) == "./main" {
		return "main"
	}
	return module
}

func validateProjectInfraEjectModule(module string) error {
	if module == "" || module == "." || module == ".." ||
		filepath.Base(module) != module ||
		strings.ContainsAny(module, `/\\`) ||
		filepath.Ext(module) != "" {
		return exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("Foundry infrastructure module %q must be a file name "+
				"without an extension", module),
			"set infra.layers[].module to a file name such as main",
		)
	}
	return nil
}

func updateFoundryLayerProvider(
	declaration projectInfraDeclaration,
	provider string,
) ([]map[string]any, error) {
	if declaration.foundryLayer == nil || declaration.layers == nil {
		return nil, fmt.Errorf("Foundry infrastructure layer is not declared")
	}
	updated := make([]map[string]any, len(declaration.layers))
	for index, layer := range declaration.layers {
		cloned, err := cloneMap(layer)
		if err != nil {
			return nil, fmt.Errorf("copy infrastructure layer %d: %w", index, err)
		}
		if index == declaration.foundryLayer.index {
			cloned["provider"] = provider
		}
		updated[index] = cloned
	}
	return updated, nil
}

func ejectProjectInfra(
	ctx context.Context,
	client *azdext.AzdClient,
	projectRoot, serviceName, provider string,
	environments ...map[string]string,
) error {
	projectResponse, projectErr := client.Project().Get(ctx, &azdext.EmptyRequest{})
	if projectErr != nil {
		return fmt.Errorf("read project configuration before infrastructure ejection: %w", projectErr)
	}
	declaration, err := readProjectInfraDeclaration(projectResponse.GetProject())
	if err != nil {
		return err
	}
	if projectResponse.GetProject() != nil &&
		declaration.layerCount == 0 &&
		projectResponse.Project.GetInfra() != nil &&
		projectResponse.Project.Infra.GetProvider() != "" &&
		projectResponse.Project.Infra.GetProvider() != provisioning.FoundryProviderName {
		return exterrors.Validation(
			"infra_provider_conflict",
			fmt.Sprintf(
				"azure.yaml declares incompatible infrastructure provider %q",
				projectResponse.Project.Infra.GetProvider(),
			),
			"remove --infra or change the project to microsoft.foundry explicitly",
		)
	}
	target, err := resolveProjectInfraEjectTarget(projectRoot, declaration)
	if err != nil {
		return err
	}
	oldProvider, oldPath := projectInfraConfig(projectResponse.GetProject())
	projectFile, err := projectFilePath(projectRoot)
	if err != nil {
		return err
	}
	// #nosec G304
	raw, err := os.ReadFile(projectFile)
	if err != nil {
		return fmt.Errorf("read %s for infrastructure ejection: %w", projectFile, err)
	}
	infraDir := filepath.Join(projectRoot, filepath.FromSlash(target.path))
	if _, err := os.Stat(infraDir); err == nil {
		location := "infra/"
		if target.layer {
			location = filepath.ToSlash(target.path)
		}
		return exterrors.Validation(
			"infra_eject_exists",
			fmt.Sprintf(
				"cannot eject Foundry infrastructure because %s already exists",
				location,
			),
			"remove or rename the existing infrastructure directory and retry",
		)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("check infrastructure directory: %w", err)
	}
	var environment map[string]string
	if len(environments) > 0 {
		environment = environments[0]
	}
	environment = maps.Clone(environment)
	if environment == nil {
		environment = map[string]string{}
	}
	groupKey := "AZURE_RESOURCE_GROUP"
	if target.layer {
		groupKey = "AZURE_FOUNDRY_RESOURCE_GROUP"
	}
	group := environment[groupKey]
	if group == "" && environment["AZURE_ENV_NAME"] != "" {
		group = "rg-" + environment["AZURE_ENV_NAME"]
		if target.layer {
			group += "-foundry"
		}
	}
	binding, err := readProjectACRBinding(ctx, client, environment["AZURE_ENV_NAME"])
	if err != nil {
		return err
	}
	input := synthesis.Input{
		RawAzureYAML:      raw,
		ServiceName:       serviceName,
		AcceptedHosts:     provisioning.FoundryProvisioningServiceHosts,
		Env:               environment,
		ResourceGroupName: group,
		ProjectRoot:       projectRoot,
		PreserveVarRefs:   true,
		ACRBinding:        binding,
	}
	mode, err := synthesis.GreenfieldACRMode(input)
	if err != nil {
		return projectACRValidation(err.Error())
	}
	environment["AZD_FOUNDRY_ACR_MODE"] = mode
	if provider == provisioning.TerraformProviderName && mode == "reuse-connect" {
		return projectACRValidation(
			"external registry reuse mode with AZURE_CONTAINER_REGISTRY_RESOURCE_ID is not supported with Terraform eject",
		)
	}
	result, err := synthesis.Synthesize(input)
	if err != nil {
		return exterrors.Validation(
			exterrors.CodeInvalidAzureYaml,
			fmt.Sprintf("cannot synthesize Foundry infrastructure: %s", err),
			"fix the project service configuration and retry",
		)
	}
	if err := applyProjectEjectDeployments(result, environment); err != nil {
		return err
	}
	// #nosec G301
	if err := os.MkdirAll(infraDir, 0755); err != nil {
		return fmt.Errorf("create infra directory: %w", err)
	}
	cleanup := func(operationErr error) error {
		if cleanupErr := os.RemoveAll(infraDir); cleanupErr != nil {
			return errors.Join(
				operationErr,
				fmt.Errorf("remove generated infrastructure: %w", cleanupErr),
			)
		}
		return operationErr
	}
	oldLayers := declaration.layers
	var updatedLayers []map[string]any
	layersChanged := target.layer && provider == provisioning.TerraformProviderName
	if layersChanged {
		updatedLayers, err = updateFoundryLayerProvider(
			declaration,
			provisioning.TerraformProviderName,
		)
		if err != nil {
			return cleanup(err)
		}
	}
	rollback := func(operationErr error) error {
		operationErr = cleanup(operationErr)
		restoreErr := withProjectRollbackContext(
			ctx,
			func(rollbackCtx context.Context) error {
				switch {
				case layersChanged:
					return restoreProjectInfraLayers(
						rollbackCtx,
						client,
						oldLayers,
					)
				case !target.layer:
					return restoreProjectInfraConfig(
						rollbackCtx,
						client,
						oldProvider,
						oldPath,
					)
				default:
					return nil
				}
			},
		)
		if restoreErr != nil {
			return errors.Join(
				operationErr,
				fmt.Errorf("restore project infrastructure config: %w", restoreErr),
			)
		}
		return operationErr
	}
	if provider == provisioning.TerraformProviderName {
		if result.NetworkMode != synthesis.NetworkModeNone {
			return cleanup(exterrors.Validation(
				"infra_eject_network_unsupported",
				"Terraform ejection does not support the project's network block",
				"eject Bicep instead",
			))
		}
		if err := writeTerraformEjectedInfraAt(
			infraDir,
			result.Parameters,
			target.layer,
			target.module,
		); err != nil {
			return cleanup(err)
		}
		if target.layer {
			if err := setProjectConfigValue(
				ctx,
				client,
				"infra.layers",
				mapsToValues(updatedLayers),
			); err != nil {
				return rollback(fmt.Errorf("stamp Terraform layer provider: %w", err))
			}
		} else {
			if err := setProjectConfigString(
				ctx,
				client,
				"infra.provider",
				provisioning.TerraformProviderName,
			); err != nil {
				return rollback(fmt.Errorf("stamp Terraform provider: %w", err))
			}
			if err := unsetProjectConfigValue(ctx, client, "infra.path"); err != nil {
				return rollback(fmt.Errorf("remove infra.path: %w", err))
			}
		}
	} else {
		_, byoAks := result.Parameters["agentHosting"]
		if err := copyEmbeddedBicep(infraDir, target.module, byoAks); err != nil {
			return cleanup(err)
		}
		parameters := map[string]any{"parameters": map[string]any{}}
		for key, value := range result.Parameters {
			parameters["parameters"].(map[string]any)[key] = map[string]any{"value": value}
		}
		if err := writeJSONFile(
			filepath.Join(infraDir, target.module+".parameters.json"),
			parameters,
		); err != nil {
			return cleanup(err)
		}
		if err := writeBicepEjectionMarker(infraDir); err != nil {
			return cleanup(err)
		}
		if !target.layer {
			if err := unsetProjectConfigValue(ctx, client, "infra.path"); err != nil {
				return rollback(fmt.Errorf("remove infra.path: %w", err))
			}
		}
	}
	if envName := environment["AZURE_ENV_NAME"]; client != nil && envName != "" {
		mode := result.ACRMode
		if mode == "none" {
			if binding != nil {
				mode = binding.Mode
			} else if environment["AZD_FOUNDRY_ACR_MODE"] == "reuse-connect" {
				mode = "reuse-connect"
			}
		}
		if _, err := client.Environment().SetValue(ctx, &azdext.SetEnvRequest{
			EnvName: envName,
			Key:     "AZD_FOUNDRY_ACR_MODE",
			Value:   mode,
		}); err != nil {
			return rollback(fmt.Errorf("persist ACR mode after infrastructure ejection: %w", err))
		}
	}
	return nil
}

func writeBicepEjectionMarker(infraDir string) error {
	// #nosec G306
	if err := os.WriteFile(
		filepath.Join(infraDir, foundryEjectionMarker),
		[]byte(foundryBicepMarkerVersion),
		0644,
	); err != nil {
		return fmt.Errorf("write Bicep ownership marker: %w", err)
	}
	return nil
}

func mapsToValues(maps []map[string]any) []any {
	values := make([]any, len(maps))
	for i := range maps {
		values[i] = maps[i]
	}
	return values
}

func projectFilePath(projectRoot string) (string, error) {
	for _, name := range []string{"azure.yaml", "azure.yml"} {
		path := filepath.Join(projectRoot, name)
		info, err := os.Stat(path)
		switch {
		case err == nil && !info.IsDir():
			return path, nil
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return "", fmt.Errorf("check project file %q: %w", path, err)
		}
	}
	return "", exterrors.Dependency(
		"project_file_not_found",
		"no azure.yaml or azure.yml project file was found",
		"create an azd project before ejecting infrastructure",
	)
}

func copyEmbeddedBicep(destination, module string, byoAks bool) error {
	const root = "templates"
	files := synthesis.TemplatesFS()
	// #nosec G301
	if err := os.MkdirAll(destination, 0755); err != nil {
		return err
	}
	if err := fs.WalkDir(files, root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		relative, err := filepath.Rel(root, filepath.FromSlash(path))
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			// #nosec G301
			return os.MkdirAll(target, 0755)
		}
		base := filepath.Base(path)
		if strings.HasSuffix(base, ".tmpl") || !byoAks && strings.HasPrefix(base, "byo-") ||
			strings.HasPrefix(base, "container-registry-") {
			return nil
		}
		switch base {
		case "main.arm.json", "existing-project.bicep",
			"existing-project-eject.bicep", "existing-project.arm.json":
			return nil
		}
		var data []byte
		switch path {
		case "templates/main.bicep", "templates/modules/resources.bicep", "templates/modules/acr.bicep":
			data, err = synthesis.RenderBicepTemplate(path, byoAks)
		default:
			data, err = fs.ReadFile(files, path)
		}
		if err != nil {
			return err
		}
		// #nosec G306
		return os.WriteFile(target, data, 0644)
	}); err != nil {
		return err
	}
	if module == "" || module == "main" {
		return nil
	}
	return os.Rename(
		filepath.Join(destination, "main.bicep"),
		filepath.Join(destination, module+".bicep"),
	)
}

func writeTerraformEjectedInfra(infraDir string, parameters map[string]any) error {
	return writeTerraformEjectedInfraAt(infraDir, parameters, false, "main")
}

func writeTerraformEjectedInfraAt(
	infraDir string,
	parameters map[string]any,
	layer bool,
	module string,
) error {
	variables, includeAcr, err := terraformEjectionVariables(parameters, layer)
	if err != nil {
		return err
	}
	monitoring, err := synthesis.RenderTerraformMonitoring(parameters, false)
	if err != nil {
		return err
	}
	maps.Copy(variables, monitoring.Variables)
	if err := copyEmbeddedTerraform(infraDir, includeAcr); err != nil {
		return fmt.Errorf("copy Terraform templates: %w", err)
	}
	if err := writeTerraformMonitoring(infraDir, monitoring); err != nil {
		return err
	}
	if err := renderTerraformOutputs(infraDir, includeAcr, layer); err != nil {
		return fmt.Errorf("render Terraform outputs: %w", err)
	}
	if err := writeJSONFile(filepath.Join(infraDir, module+".tfvars.json"), variables); err != nil {
		return fmt.Errorf("write Terraform variables: %w", err)
	}
	// #nosec G306
	if err := os.WriteFile(
		filepath.Join(infraDir, foundryEjectionMarker),
		[]byte(foundryTerraformMarkerVersion),
		0644,
	); err != nil {
		return fmt.Errorf("write Terraform ownership marker: %w", err)
	}
	return nil
}

func terraformEjectionVariables(
	parameters map[string]any,
	layer bool,
) (map[string]any, bool, error) {
	includeAcr, ok := parameters["includeAcr"].(bool)
	if !ok {
		return nil, false, fmt.Errorf(
			"includeAcr parameter has unexpected type %T",
			parameters["includeAcr"],
		)
	}
	deployments, ok := parameters["deployments"].([]synthesis.Deployment)
	if !ok {
		return nil, false, fmt.Errorf(
			"deployments parameter has unexpected type %T",
			parameters["deployments"],
		)
	}
	resourceGroupName := "${AZURE_RESOURCE_GROUP}"
	if layer {
		resourceGroupName = "${AZURE_FOUNDRY_RESOURCE_GROUP=rg-${AZURE_ENV_NAME}-foundry}"
	}
	// #nosec G101
	return map[string]any{
		"subscription_id":      "${AZURE_SUBSCRIPTION_ID}",
		"location":             "${AZURE_LOCATION}",
		"resource_group_name":  resourceGroupName,
		"environment_name":     "${AZURE_ENV_NAME}",
		"foundry_project_name": "${AZURE_AI_PROJECT_NAME}",
		"resource_token_salt":  "${AZD_RESOURCE_TOKEN_SALT}",
		"deployments":          deployments,
	}, includeAcr, nil
}

func copyEmbeddedTerraform(destination string, includeAcr bool) error {
	skip := map[string]struct{}{
		"outputs.tf.tmpl": {}, "monitoring.tf.tmpl": {}, "provider-monitoring.tf.tmpl": {},
	}
	if !includeAcr {
		skip["container-registry.tf"] = struct{}{}
	}
	return copyEmbeddedTree(synthesis.TerraformTemplatesFS(), "templates/terraform", destination,
		skip)
}

func writeTerraformMonitoring(destination string, monitoring synthesis.TerraformMonitoring) error {
	for name, data := range monitoring.Files {
		// #nosec G306 -- generated infrastructure is intended to be human-readable.
		if err := os.WriteFile(filepath.Join(destination, name), data, 0644); err != nil {
			return fmt.Errorf("write monitoring infrastructure %s: %w", name, err)
		}
	}
	return nil
}

func renderTerraformOutputs(destination string, includeAcr, layer bool) error {
	const templatePath = "templates/terraform/outputs.tf.tmpl"
	source, err := fs.ReadFile(synthesis.TerraformTemplatesFS(), templatePath)
	if err != nil {
		return fmt.Errorf("read Terraform outputs template: %w", err)
	}
	tmpl, err := template.New("outputs.tf").Parse(string(source))
	if err != nil {
		return fmt.Errorf("parse Terraform outputs template: %w", err)
	}
	var output bytes.Buffer
	if err := tmpl.Execute(&output, struct {
		IncludeAcr bool
		Layer      bool
	}{IncludeAcr: includeAcr, Layer: layer}); err != nil {
		return fmt.Errorf("render Terraform outputs template: %w", err)
	}
	// #nosec G306
	return os.WriteFile(filepath.Join(destination, "outputs.tf"), output.Bytes(), 0644)
}

func copyEmbeddedTree(files fs.FS, root, destination string, skip map[string]struct{}) error {
	// #nosec G301
	if err := os.MkdirAll(destination, 0755); err != nil {
		return err
	}
	return fs.WalkDir(files, root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		relative, err := filepath.Rel(root, filepath.FromSlash(path))
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			// #nosec G301
			return os.MkdirAll(target, 0755)
		}
		if _, excluded := skip[filepath.Base(path)]; excluded {
			return nil
		}
		data, err := fs.ReadFile(files, path)
		if err != nil {
			return err
		}
		// #nosec G306
		return os.WriteFile(target, data, 0644)
	})
}

func writeJSONFile(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	// #nosec G306
	return os.WriteFile(path, append(data, '\n'), 0644)
}
