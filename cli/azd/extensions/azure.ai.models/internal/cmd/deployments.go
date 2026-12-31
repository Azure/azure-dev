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
			"Deployments belong to the Foundry account that hosts the project. The project endpoint and\n" +
			"subscription come from --project-endpoint and --subscription, or from the selected azd\n" +
			"environment created by 'azd ai models init'. The account and its resource group are always\n" +
			"looked up in Azure from the project endpoint host.",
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
// endpoint and returns a credential for the subscription's user access tenant. The subscription may come
// from the selected azd environment; the account and resource group are always resolved from ARM.
func resolveDeploymentScope(ctx context.Context, flags *customFlags) (*deploymentScope, azcore.TokenCredential, error) {
	// Validate with the redacting parser first, so a malformed endpoint never reaches an error that
	// repeats the raw URL (and any query string it carries).
	accountEndpoint, err := accountEndpointFromProjectEndpoint(flags.projectEndpoint)
	if err != nil {
		return nil, nil, err
	}
	_, projectName, err := parseProjectEndpoint(flags.projectEndpoint)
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

	// Always resolve the account from ARM endpoint metadata, so saved values that no longer match the
	// requested host can never select another account.
	account, group, err := findAccountByEndpointHost(ctx, scope.SubscriptionID, host, credential)
	if err != nil {
		return nil, nil, err
	}
	scope.AccountName, scope.ResourceGroup = account, group
	return scope, credential, nil
}

// selectedEnvironmentName returns the environment chosen with -e, which azd forwards as AZD_ENVIRONMENT,
// and falls back to the project's default environment only when none was chosen.
func selectedEnvironmentName(ctx context.Context, azdClient *azdext.AzdClient) string {
	if name := strings.TrimSpace(os.Getenv("AZD_ENVIRONMENT")); name != "" {
		return name
	}
	envResp, err := azdClient.Environment().GetCurrent(ctx, &azdext.EmptyRequest{})
	if err != nil || envResp.Environment == nil {
		return ""
	}
	return envResp.Environment.Name
}

// currentEnvironmentValues returns the key/value pairs of the current azd environment, or an empty map.
func currentEnvironmentValues(ctx context.Context, azdClient *azdext.AzdClient) map[string]string {
	envMap := map[string]string{}

	name := selectedEnvironmentName(ctx, azdClient)
	if name == "" {
		return envMap
	}

	valuesResp, err := azdClient.Environment().GetValues(ctx, &azdext.GetEnvironmentRequest{Name: name})
	if err != nil {
		return envMap
	}

	for _, kv := range valuesResp.KeyValues {
		envMap[kv.Key] = kv.Value
	}
	return envMap
}

// findAccountByEndpointHost lists the Cognitive Services accounts in the subscription and returns the
// name and resource group of the account that serves host. Every page is searched, and only an account
// whose endpoint metadata or custom subdomain matches host is accepted; one matched only by name in the
// list is read in full and checked again. No match, or more than one, is an error rather than a guess.
func findAccountByEndpointHost(
	ctx context.Context, subscriptionID, host string, credential azcore.TokenCredential,
) (account, group string, err error) {
	return findAccountByEndpointHostWithOptions(ctx, subscriptionID, host, credential, nil)
}

// findAccountByEndpointHostWithOptions is findAccountByEndpointHost with ARM client options, so tests
// can serve account lists and reads from a fake transport.
func findAccountByEndpointHostWithOptions(
	ctx context.Context, subscriptionID, host string, credential azcore.TokenCredential, options *arm.ClientOptions,
) (account, group string, err error) {
	accountsClient, err := armcognitiveservices.NewAccountsClient(subscriptionID, credential, options)
	if err != nil {
		return "", "", fmt.Errorf("failed to create Cognitive Services client: %w", err)
	}

	var verified, nameOnly []*armcognitiveservices.Account
	pager := accountsClient.NewListPager(nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return "", "", fmt.Errorf("failed to list accounts: %w", err)
		}
		for _, a := range page.Value {
			if a == nil || a.ID == nil {
				continue
			}
			switch accountHostMatch(a, host) {
			case hostMatchVerified:
				verified = append(verified, a)
			case hostMatchNameOnly:
				nameOnly = append(nameOnly, a)
			}
		}
	}

	// A list entry matched only by name is not proof that the account serves host. Read each such
	// account in full and keep it only if its endpoint metadata or custom subdomain matches. This runs
	// even when a verified match exists, so a second real match makes the lookup fail as ambiguous.
	for _, a := range nameOnly {
		id, err := arm.ParseResourceID(*a.ID)
		if err != nil {
			return "", "", fmt.Errorf("failed to parse account resource ID: %w", err)
		}
		full, err := accountsClient.Get(ctx, id.ResourceGroupName, id.Name, nil)
		if err != nil {
			return "", "", fmt.Errorf("failed to read account '%s': %w", id.Name, err)
		}
		if accountHostMatch(&full.Account, host) == hostMatchVerified {
			if full.ID == nil {
				full.ID = a.ID
			}
			verified = append(verified, &full.Account)
		}
	}

	chosen, err := pickAccount(verified, host, subscriptionID)
	if err != nil {
		return "", "", err
	}
	id, err := arm.ParseResourceID(*chosen.ID)
	if err != nil {
		return "", "", fmt.Errorf("failed to parse account resource ID: %w", err)
	}
	return id.Name, id.ResourceGroupName, nil
}

// pickAccount returns the only verified candidate, and fails closed when there is none or more than one.
func pickAccount(verified []*armcognitiveservices.Account, host, subscriptionID string) (*armcognitiveservices.Account, error) {
	switch len(verified) {
	case 0:
		return nil, fmt.Errorf("no Foundry account with endpoint host '%s' was found in subscription '%s'.\n\n"+
			"If the project is in another subscription, pass --subscription with that subscription ID", host, subscriptionID)
	case 1:
		return verified[0], nil
	default:
		ids := make([]string, 0, len(verified))
		for _, a := range verified {
			ids = append(ids, *a.ID)
		}
		return nil, fmt.Errorf("more than one Foundry account in subscription '%s' matches endpoint host '%s': %s",
			subscriptionID, host, strings.Join(ids, ", "))
	}
}

type hostMatch int

const (
	hostMatchNone hostMatch = iota
	hostMatchNameOnly
	hostMatchVerified
)

// accountMatchesHost reports whether an account serves host.
func accountMatchesHost(a *armcognitiveservices.Account, host string) bool {
	return accountHostMatch(a, host) != hostMatchNone
}

// accountHostMatch compares host with the account's endpoints and custom subdomain (a verified match).
// The account name is only a fallback when the account has none of that metadata.
func accountHostMatch(a *armcognitiveservices.Account, host string) hostMatch {
	if a == nil {
		return hostMatchNone
	}
	hostLabel, ok := foundryHostLabel(host)

	if p := a.Properties; p != nil {
		hasMetadata := false
		if p.Endpoint != nil && *p.Endpoint != "" {
			hasMetadata = true
			if endpointHostEquals(*p.Endpoint, host) {
				return hostMatchVerified
			}
		}
		for _, e := range p.Endpoints {
			if e != nil && endpointHostEquals(*e, host) {
				return hostMatchVerified
			}
		}
		if p.CustomSubDomainName != nil && *p.CustomSubDomainName != "" {
			if ok && strings.EqualFold(*p.CustomSubDomainName, hostLabel) {
				return hostMatchVerified
			}
			return hostMatchNone
		}
		if hasMetadata || len(p.Endpoints) > 0 {
			return hostMatchNone
		}
	}

	if ok && a.Name != nil && strings.EqualFold(*a.Name, hostLabel) {
		return hostMatchNameOnly
	}
	return hostMatchNone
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
		// The parse error repeats the whole URL, which may carry a query string, so it is not wrapped.
		return "", errors.New("invalid project endpoint URL: expected https://{account}.services.ai.azure.com/api/projects/{project}")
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
