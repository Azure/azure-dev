// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"

	"azure.ai.models/internal/client"
	"azure.ai.models/internal/utils"
	"azure.ai.models/pkg/models"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cognitiveservices/armcognitiveservices/v4"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/spf13/cobra"
)

// deploymentAPI is the subset of client.DeploymentsClient used by the deployments commands.
type deploymentAPI interface {
	CreateDeployment(
		ctx context.Context, name string, deployment armcognitiveservices.ManagedComputeDeployment,
	) (*armcognitiveservices.ManagedComputeDeployment, error)
	GetDeployment(ctx context.Context, name string) (*armcognitiveservices.ManagedComputeDeployment, error)
	ListDeployments(ctx context.Context) ([]*armcognitiveservices.ManagedComputeDeployment, error)
	DeleteDeployment(ctx context.Context, name string) error
}

// deploymentScope identifies the Foundry account that owns managed compute deployments.
type deploymentScope struct {
	SubscriptionID  string
	ResourceGroup   string
	AccountName     string
	ProjectName     string
	AccountEndpoint string
}

// newDeploymentsCommand creates the "deployments" command group for custom model deployments.
func newDeploymentsCommand() *cobra.Command {
	flags := &customFlags{}

	cmd := &cobra.Command{
		Use:   "deployments",
		Short: "Manage deployments of custom models on Foundry managed compute",
		Long: "Create, list, show, and delete deployments of custom models on Foundry managed compute.\n\n" +
			"Deployments belong to the Foundry account that hosts the project. The subscription and\n" +
			"resource group are read from the azd environment created by 'azd ai models init', or\n" +
			"looked up from --subscription and --project-endpoint.",
	}

	cmd.PersistentFlags().StringVarP(&flags.subscriptionId, "subscription", "s", "",
		"Azure subscription ID")
	cmd.PersistentFlags().StringVar(&flags.projectEndpoint, "project-endpoint", "",
		"Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)")

	cmd.AddCommand(newDeploymentsCreateCommand(flags))
	cmd.AddCommand(newDeploymentsListCommand(flags))
	cmd.AddCommand(newDeploymentsShowCommand(flags))
	cmd.AddCommand(newDeploymentsDeleteCommand(flags))

	return cmd
}

// promptsAllowed reports whether the command may prompt, honoring --no-prompt and AZD_NO_PROMPT.
func promptsAllowed() bool {
	hostNoPrompt, _ := strconv.ParseBool(os.Getenv("AZD_NO_PROMPT"))
	return !rootFlags.NoPrompt && !hostNoPrompt
}

// validateNotEmptyIfChanged rejects explicitly supplied flags whose value is blank.
func validateNotEmptyIfChanged(cmd *cobra.Command, names ...string) error {
	for _, name := range names {
		f := cmd.Flags().Lookup(name)
		if f == nil {
			continue
		}
		if cmd.Flags().Changed(name) && strings.TrimSpace(f.Value.String()) == "" {
			return fmt.Errorf("--%s cannot be empty", name)
		}
	}
	return nil
}

// validateDeploymentName checks a deployment name locally before any service call.
func validateDeploymentName(name string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("--deployment-name is required")
	}
	if strings.ContainsAny(name, "/\\?#% \t") {
		return fmt.Errorf("--deployment-name '%s' must not contain spaces or the characters / \\ ? # %%", name)
	}
	return nil
}

// validateOutputFormat checks the --output flag value.
func validateOutputFormat(output string) error {
	if output != "table" && output != "json" {
		return fmt.Errorf("unsupported output format: %s (supported: table, json)", output)
	}
	return nil
}

// newDeploymentAPI resolves the project endpoint and Foundry account, then returns a deployments client.
func newDeploymentAPI(
	ctx context.Context, parentFlags *customFlags, progress io.Writer,
) (deploymentAPI, *deploymentScope, azcore.TokenCredential, error) {
	if err := resolveProjectEndpointWithOptions(ctx, parentFlags, promptsAllowed(), progress); err != nil {
		return nil, nil, nil, err
	}
	if parentFlags.projectEndpoint == "" {
		return nil, nil, nil, errors.New("no project endpoint was selected; supply --project-endpoint")
	}

	credential, err := azidentity.NewAzureDeveloperCLICredential(&azidentity.AzureDeveloperCLICredentialOptions{
		AdditionallyAllowedTenants: []string{"*"},
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create Azure credential: %w", err)
	}

	scope, err := resolveDeploymentScope(ctx, parentFlags, credential)
	if err != nil {
		return nil, nil, nil, err
	}

	api, err := client.NewDeploymentsClient(scope.SubscriptionID, scope.ResourceGroup, scope.AccountName, credential, nil)
	if err != nil {
		return nil, nil, nil, err
	}

	return api, scope, credential, nil
}

// resolveDeploymentScope finds the subscription, resource group, and account for the project endpoint.
// It uses azd environment values written by 'azd ai models init' when they match the endpoint's account,
// and otherwise looks the account up in the subscription.
func resolveDeploymentScope(
	ctx context.Context, flags *customFlags, credential azcore.TokenCredential,
) (*deploymentScope, error) {
	accountName, projectName, err := parseProjectEndpoint(flags.projectEndpoint)
	if err != nil {
		return nil, err
	}
	accountEndpoint, err := accountEndpointFromProjectEndpoint(flags.projectEndpoint)
	if err != nil {
		return nil, err
	}

	envMap := map[string]string{}
	if azdClient, err := azdext.NewAzdClient(); err == nil {
		envMap = currentEnvironmentValues(ctx, azdClient)
		azdClient.Close()
	}

	scope := &deploymentScope{
		SubscriptionID:  flags.subscriptionId,
		ResourceGroup:   resourceGroupFromEnvironment(envMap, accountName),
		AccountName:     accountName,
		ProjectName:     projectName,
		AccountEndpoint: accountEndpoint,
	}
	if scope.SubscriptionID == "" {
		scope.SubscriptionID = envMap["AZURE_SUBSCRIPTION_ID"]
	}
	if scope.SubscriptionID == "" {
		return nil, errors.New("--subscription is required to manage deployments when the azd environment does not set " +
			"AZURE_SUBSCRIPTION_ID.\n\nRun 'azd ai models init' to save the Foundry project, or pass --subscription")
	}

	if scope.ResourceGroup == "" {
		project, err := findProjectByEndpoint(ctx, scope.SubscriptionID, accountName, projectName, credential)
		if err != nil {
			return nil, err
		}
		scope.ResourceGroup = project.ResourceGroupName
	}

	return scope, nil
}

// currentEnvironmentValues returns the key/value pairs of the current azd environment, or an empty map.
func currentEnvironmentValues(ctx context.Context, azdClient *azdext.AzdClient) map[string]string {
	envMap := map[string]string{}

	envResp, err := azdClient.Environment().GetCurrent(ctx, &azdext.EmptyRequest{})
	if err != nil || envResp.Environment == nil {
		return envMap
	}

	valuesResp, err := azdClient.Environment().GetValues(ctx, &azdext.GetEnvironmentRequest{
		Name: envResp.Environment.Name,
	})
	if err != nil {
		return envMap
	}

	for _, kv := range valuesResp.KeyValues {
		envMap[kv.Key] = kv.Value
	}
	return envMap
}

// resourceGroupFromEnvironment returns AZURE_RESOURCE_GROUP_NAME only when the environment's
// account matches the account being targeted, so a stale environment is never used for another account.
func resourceGroupFromEnvironment(envMap map[string]string, accountName string) string {
	if envMap["AZURE_RESOURCE_GROUP_NAME"] == "" || !strings.EqualFold(envMap["AZURE_ACCOUNT_NAME"], accountName) {
		return ""
	}
	return envMap["AZURE_RESOURCE_GROUP_NAME"]
}

// accountEndpointFromProjectEndpoint returns the scheme and host of a project endpoint,
// for example https://account.services.ai.azure.com.
func accountEndpointFromProjectEndpoint(projectEndpoint string) (string, error) {
	u, err := url.Parse(projectEndpoint)
	if err != nil {
		return "", fmt.Errorf("invalid project endpoint URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return "", errors.New("invalid project endpoint URL: expected https://{account}.services.ai.azure.com/api/projects/{project}")
	}
	return "https://" + u.Host, nil
}

// toDeploymentView converts an ARM managed compute deployment to the output view.
// accountEndpoint is used to turn the relative inference routes into full URLs.
func toDeploymentView(d *armcognitiveservices.ManagedComputeDeployment, accountEndpoint string) models.Deployment {
	view := models.Deployment{
		Name: deref(d.Name),
		ID:   deref(d.ID),
	}

	if d.SKU != nil {
		view.SKU = deref(d.SKU.Name)
		if d.SKU.Capacity != nil {
			view.Capacity = *d.SKU.Capacity
		}
	}

	if p := d.Properties; p != nil {
		view.Model = deref(p.Model)
		view.DeploymentTemplate = deref(p.DeploymentTemplate)
		view.AcceleratorType = deref(p.AcceleratorType)
		if p.ProvisioningState != nil {
			view.ProvisioningState = string(*p.ProvisioningState)
		}
		if p.ProvisioningDetails != nil {
			view.StatusMessage = deref(p.ProvisioningDetails.Message)
		}
		if p.Routes != nil {
			view.ChatCompletionsPath = deref(p.Routes.ChatCompletionsScoringPath)
			view.MessagesPath = deref(p.Routes.MessagesAPIScoringPath)
		}
	}

	view.Endpoint = inferenceEndpoint(accountEndpoint, view.ChatCompletionsPath)
	return view
}

// inferenceEndpoint returns the full chat completions URL for a deployment. When the service does not
// report a route, it falls back to the account's OpenAI-compatible endpoint, which is called with the
// deployment name as the model.
func inferenceEndpoint(accountEndpoint, chatCompletionsPath string) string {
	if accountEndpoint == "" {
		return ""
	}
	if chatCompletionsPath == "" {
		return accountEndpoint + "/openai/v1"
	}
	return accountEndpoint + "/" + strings.TrimPrefix(chatCompletionsPath, "/")
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// writeDeployment prints a single deployment in table or JSON format.
func writeDeployment(out io.Writer, view models.Deployment, output string) error {
	if output == "json" {
		return utils.FprintObject(out, view, utils.FormatJSON)
	}
	return utils.FprintObject(out, view, utils.FormatTable)
}

// ---------------------------------------------------------------------------
// list
// ---------------------------------------------------------------------------

type deploymentsListFlags struct {
	Output string
}

func newDeploymentsListCommand(parentFlags *customFlags) *cobra.Command {
	flags := &deploymentsListFlags{}

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List custom model deployments",
		Long:  "List the managed compute deployments in the Foundry account that hosts the project.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateOutputFormat(flags.Output); err != nil {
				return err
			}
			if err := validateNotEmptyIfChanged(cmd, "subscription", "project-endpoint"); err != nil {
				return err
			}
			ctx := azdext.WithAccessToken(cmd.Context())
			api, scope, _, err := newDeploymentAPI(ctx, parentFlags, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			return runDeploymentsList(ctx, cmd.OutOrStdout(), api, scope.AccountEndpoint, flags)
		},
	}

	cmd.Flags().StringVarP(&flags.Output, "output", "o", "table", "Output format (table, json)")

	return cmd
}

func runDeploymentsList(
	ctx context.Context, out io.Writer, api deploymentAPI, accountEndpoint string, flags *deploymentsListFlags,
) error {
	deployments, err := api.ListDeployments(ctx)
	if err != nil {
		return err
	}

	views := make([]models.Deployment, 0, len(deployments))
	for _, d := range deployments {
		views = append(views, toDeploymentView(d, accountEndpoint))
	}

	if flags.Output == "json" {
		return utils.FprintObject(out, views, utils.FormatJSON)
	}

	listViews := make([]models.DeploymentListView, len(views))
	for i := range views {
		listViews[i] = views[i].ToListView()
	}
	if err := utils.FprintObject(out, listViews, utils.FormatTable); err != nil {
		return err
	}
	fmt.Fprintf(out, "\n%d deployment(s) found\n", len(views))
	return nil
}

// ---------------------------------------------------------------------------
// show
// ---------------------------------------------------------------------------

type deploymentsShowFlags struct {
	DeploymentName string
	Output         string
}

func newDeploymentsShowCommand(parentFlags *customFlags) *cobra.Command {
	flags := &deploymentsShowFlags{}

	cmd := &cobra.Command{
		Use:   "show",
		Short: "Show details of a custom model deployment",
		Long:  "Show the model, template, accelerator, SKU, status, and inference endpoint of a managed compute deployment.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateDeploymentName(flags.DeploymentName); err != nil {
				return err
			}
			if err := validateOutputFormat(flags.Output); err != nil {
				return err
			}
			if err := validateNotEmptyIfChanged(cmd, "subscription", "project-endpoint"); err != nil {
				return err
			}
			ctx := azdext.WithAccessToken(cmd.Context())
			api, scope, _, err := newDeploymentAPI(ctx, parentFlags, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			return runDeploymentsShow(ctx, cmd.OutOrStdout(), api, scope.AccountEndpoint, flags)
		},
	}

	cmd.Flags().StringVarP(&flags.DeploymentName, "deployment-name", "d", "", "Deployment name (required)")
	cmd.Flags().StringVarP(&flags.Output, "output", "o", "table", "Output format (table, json)")

	_ = cmd.MarkFlagRequired("deployment-name")

	return cmd
}

func runDeploymentsShow(
	ctx context.Context, out io.Writer, api deploymentAPI, accountEndpoint string, flags *deploymentsShowFlags,
) error {
	d, err := api.GetDeployment(ctx, flags.DeploymentName)
	if err != nil {
		return err
	}
	return writeDeployment(out, toDeploymentView(d, accountEndpoint), flags.Output)
}
