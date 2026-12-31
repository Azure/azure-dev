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
	"regexp"
	"slices"
	"strconv"
	"strings"

	"azure.ai.models/internal/client"
	"azure.ai.models/internal/utils"
	"azure.ai.models/pkg/models"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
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
	TenantID        string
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
	if !deploymentNamePattern.MatchString(name) {
		return fmt.Errorf(
			"--deployment-name '%s' must start with a letter or digit and contain only letters, digits, '.', '_' or '-'",
			name)
	}
	return nil
}

// deploymentNamePattern also rules out "." and "..", which path joining would normalize to the account itself.
var deploymentNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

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

	scope, credential, err := resolveDeploymentScope(ctx, parentFlags)
	if err != nil {
		return nil, nil, nil, err
	}

	api, err := client.NewDeploymentsClient(scope.SubscriptionID, scope.ResourceGroup, scope.AccountName, credential, nil)
	if err != nil {
		return nil, nil, nil, err
	}

	return api, scope, credential, nil
}

// resolveDeploymentScope finds the subscription, tenant, resource group, and ARM account for the project
// endpoint and returns a credential for the subscription's user access tenant. It reuses the azd
// environment written by 'azd ai models init' only when both its subscription and account match;
// otherwise it finds the account whose endpoint metadata matches the project endpoint host.
func resolveDeploymentScope(ctx context.Context, flags *customFlags) (*deploymentScope, azcore.TokenCredential, error) {
	_, projectName, err := parseProjectEndpoint(flags.projectEndpoint)
	if err != nil {
		return nil, nil, err
	}
	accountEndpoint, err := accountEndpointFromProjectEndpoint(flags.projectEndpoint)
	if err != nil {
		return nil, nil, err
	}
	host := strings.TrimPrefix(accountEndpoint, "https://")

	envMap := map[string]string{}
	azdClient, azdErr := azdext.NewAzdClient()
	if azdErr == nil {
		defer azdClient.Close()
		envMap = currentEnvironmentValues(ctx, azdClient)
	}

	scope := &deploymentScope{
		SubscriptionID:  flags.subscriptionId,
		ProjectName:     projectName,
		AccountEndpoint: accountEndpoint,
	}
	if scope.SubscriptionID == "" {
		scope.SubscriptionID = envMap["AZURE_SUBSCRIPTION_ID"]
	}
	if scope.SubscriptionID == "" {
		return nil, nil, errors.New("--subscription is required to manage deployments when the azd environment does not set " +
			"AZURE_SUBSCRIPTION_ID.\n\nRun 'azd ai models init' to save the Foundry project, or pass --subscription")
	}

	// Use the subscription's user access tenant so guest and multi-tenant users get a token for the right tenant.
	if azdErr == nil {
		tenantResp, err := azdClient.Account().LookupTenant(ctx, &azdext.LookupTenantRequest{
			SubscriptionId: scope.SubscriptionID,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get tenant ID for subscription '%s': %w", scope.SubscriptionID, err)
		}
		scope.TenantID = tenantResp.TenantId
	}

	credential, err := azidentity.NewAzureDeveloperCLICredential(&azidentity.AzureDeveloperCLICredentialOptions{
		TenantID:                   scope.TenantID,
		AdditionallyAllowedTenants: []string{"*"},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create Azure credential: %w", err)
	}

	if account, group, ok := accountFromEnvironment(envMap, scope.SubscriptionID, host); ok {
		scope.AccountName, scope.ResourceGroup = account, group
		return scope, credential, nil
	}

	account, group, err := findAccountByEndpointHost(ctx, scope.SubscriptionID, host, credential)
	if err != nil {
		return nil, nil, err
	}
	scope.AccountName, scope.ResourceGroup = account, group
	return scope, credential, nil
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

// accountFromEnvironment returns the account name and resource group saved by 'azd ai models init'
// only when the saved subscription is the one being used and the saved project endpoint (or account)
// points at the same host, so stale values are never combined with another subscription or account.
func accountFromEnvironment(envMap map[string]string, subscriptionID, host string) (account, group string, ok bool) {
	account, group = envMap["AZURE_ACCOUNT_NAME"], envMap["AZURE_RESOURCE_GROUP_NAME"]
	if account == "" || group == "" || !strings.EqualFold(envMap["AZURE_SUBSCRIPTION_ID"], subscriptionID) {
		return "", "", false
	}

	// Only reuse saved values for a host under a Foundry domain, so a tampered saved endpoint can never
	// direct a token elsewhere.
	hostLabel, ok := foundryHostLabel(host)
	if !ok {
		return "", "", false
	}
	// A saved endpoint must match the host. The account-name fallback applies only when no endpoint
	// was saved, because account names and custom subdomains can differ.
	if endpoint := envMap["AZURE_PROJECT_ENDPOINT"]; endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil || !strings.EqualFold(u.Host, host) {
			return "", "", false
		}
		return account, group, true
	}
	if !strings.EqualFold(account, hostLabel) {
		return "", "", false
	}
	return account, group, true
}

// findAccountByEndpointHost lists the Cognitive Services accounts in the subscription and returns the
// name and resource group of the account whose custom subdomain or endpoints match host.
func findAccountByEndpointHost(
	ctx context.Context, subscriptionID, host string, credential azcore.TokenCredential,
) (account, group string, err error) {
	accountsClient, err := armcognitiveservices.NewAccountsClient(subscriptionID, credential, nil)
	if err != nil {
		return "", "", fmt.Errorf("failed to create Cognitive Services client: %w", err)
	}

	pager := accountsClient.NewListPager(nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return "", "", fmt.Errorf("failed to list accounts: %w", err)
		}
		for _, a := range page.Value {
			if !accountMatchesHost(a, host) || a.ID == nil {
				continue
			}
			id, err := arm.ParseResourceID(*a.ID)
			if err != nil {
				return "", "", fmt.Errorf("failed to parse account resource ID: %w", err)
			}
			return id.Name, id.ResourceGroupName, nil
		}
	}

	return "", "", fmt.Errorf("no Foundry account with endpoint host '%s' was found in subscription '%s'", host, subscriptionID)
}

// accountMatchesHost reports whether an account serves host, comparing it with the account's
// endpoints and its custom subdomain. The account name is only a fallback when the account has neither.
func accountMatchesHost(a *armcognitiveservices.Account, host string) bool {
	if a == nil {
		return false
	}
	hostLabel, ok := foundryHostLabel(host)

	if p := a.Properties; p != nil {
		hasMetadata := false
		if p.Endpoint != nil && *p.Endpoint != "" {
			hasMetadata = true
			if endpointHostEquals(*p.Endpoint, host) {
				return true
			}
		}
		for _, e := range p.Endpoints {
			if e != nil && endpointHostEquals(*e, host) {
				return true
			}
		}
		if p.CustomSubDomainName != nil && *p.CustomSubDomainName != "" {
			return ok && strings.EqualFold(*p.CustomSubDomainName, hostLabel)
		}
		if hasMetadata || len(p.Endpoints) > 0 {
			return false
		}
	}

	return ok && a.Name != nil && strings.EqualFold(*a.Name, hostLabel)
}

// foundryDomains are the Azure domains under which an account's custom subdomain (or name) serves requests.
var foundryDomains = []string{"services.ai.azure.com", "cognitiveservices.azure.com", "openai.azure.com"}

// foundryHostLabel returns the first label of host when the rest of host is exactly a Foundry domain, so
// a label match never accepts an unrelated host such as contoso.example.com.
func foundryHostLabel(host string) (string, bool) {
	label, rest, found := strings.Cut(strings.ToLower(host), ".")
	if !found || label == "" {
		return "", false
	}
	if slices.Contains(foundryDomains, rest) {
		return label, true
	}
	return "", false
}

func endpointHostEquals(endpoint, host string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && strings.EqualFold(u.Host, host)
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
	// Tokens are only ever sent to Foundry hosts, whether the endpoint came from a flag or the saved environment.
	if _, ok := foundryHostLabel(u.Host); !ok {
		return "", fmt.Errorf("project endpoint host '%s' is not a Foundry endpoint (expected {account}.%s)",
			u.Host, strings.Join(foundryDomains, ", {account}."))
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
// report a route, it falls back to the account's OpenAI-compatible chat completions URL, which is called
// with the deployment name as the model.
func inferenceEndpoint(accountEndpoint, chatCompletionsPath string) string {
	if accountEndpoint == "" {
		return ""
	}
	if chatCompletionsPath == "" {
		return accountEndpoint + "/openai/v1/chat/completions"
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
