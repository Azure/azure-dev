// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package factory

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"azure.ai.finetune/internal/providers"
	azureprovider "azure.ai.finetune/internal/providers/azure"
	openaiprovider "azure.ai.finetune/internal/providers/openai"
	"azure.ai.finetune/internal/utils"
	"azure.ai.finetune/internal/version"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cognitiveservices/armcognitiveservices/v3"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/azsdk"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

const (
	// OpenAI API version for Azure cognitive services
	DefaultApiVersion = "2025-11-15-preview"
	// Azure cognitive services endpoint URL pattern
	DefaultCognitiveServicesEndpoint = "https://%s.services.ai.azure.com/api/projects/%s"
	DefaultAzureFinetuningScope      = "https://ai.azure.com/.default"
	CognitiveServicesScope           = "https://cognitiveservices.azure.com/.default"
)

var (
	// allowedFineTuningHostPattern restricts fine-tuning endpoints to single-label
	// Azure AI resource hosts in the public Azure cloud.
	allowedFineTuningHostPattern = regexp.MustCompile(
		`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.(?:services\.ai\.azure\.com|openai\.azure\.com|cognitiveservices\.azure\.com)$`,
	)
	// accountNamePattern matches a single DNS-safe Azure Cognitive Services account label.
	accountNamePattern = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	// projectNamePattern matches a single path-safe Azure Foundry project identifier.
	// Azure Foundry allows trailing '-', '_', and '.' characters; ValidateProjectName separately rejects "..".
	projectNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
)

// userAgent is the user agent string included in all HTTP calls
var userAgent = fmt.Sprintf("azd-ext-azure-ai-finetune/%s", version.Version)

func GetOpenAIClientFromAzdClient(ctx context.Context, azdClient *azdext.AzdClient) (*openai.Client, error) {
	envValueMap, err := utils.GetEnvironmentValues(ctx, azdClient)
	if err != nil {
		return nil, fmt.Errorf("failed to get environment values: %w", err)
	}

	endpoint, parsedEndpoint, err := resolveFineTuningEndpoint(envValueMap)
	if err != nil {
		return nil, err
	}

	scope, err := resolveFineTuningTokenScope(envValueMap)
	if err != nil {
		return nil, err
	}

	azureContext := &azdext.AzureContext{
		Scope: &azdext.AzureScope{
			TenantId:       envValueMap[utils.EnvAzureTenantID],
			SubscriptionId: envValueMap[utils.EnvAzureSubscriptionID],
			Location:       envValueMap[utils.EnvAzureLocation],
		},
		Resources: []string{},
	}

	credential, err := azidentity.NewAzureDeveloperCLICredential(&azidentity.AzureDeveloperCLICredentialOptions{
		TenantID:                   azureContext.Scope.TenantId,
		AdditionallyAllowedTenants: []string{"*"},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create azure credential: %w", err)
	}

	apiVersion := strings.TrimSpace(envValueMap[utils.EnvAPIVersion])
	if apiVersion == "" {
		apiVersion = DefaultApiVersion
	}

	expectedHost := parsedEndpoint.Hostname()
	httpClient := newFineTuningHTTPClient(expectedHost)

	client := openai.NewClient(
		option.WithHTTPClient(httpClient),
		option.WithBaseURL(endpoint),
		option.WithQuery("api-version", apiVersion),
		withTokenCredentialForHost(credential, scope, expectedHost),
	)
	return &client, nil
}

// ValidateProjectName validates that a Foundry project identifier is a single safe path segment.
func ValidateProjectName(projectName string) error {
	trimmed := strings.TrimSpace(projectName)
	if trimmed == "" || strings.Contains(trimmed, "..") || !projectNamePattern.MatchString(trimmed) {
		return fmt.Errorf(
			"invalid %s: must be a valid Azure AI project name without path or URL delimiters",
			utils.EnvAzureOpenAIProjectName,
		)
	}
	return nil
}

// ValidateFineTuningEndpoint validates and normalizes an explicit fine-tuning base endpoint URL.
func ValidateFineTuningEndpoint(raw string) (string, *url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil, fmt.Errorf("invalid fine-tuning endpoint: URL cannot be empty")
	}
	if strings.ContainsAny(trimmed, " \t\r\n%") {
		return "", nil, fmt.Errorf(
			"invalid fine-tuning endpoint: URL must not contain whitespace or percent-encoded characters",
		)
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", nil, fmt.Errorf("invalid fine-tuning endpoint: must be a valid absolute HTTPS URL")
	}
	if parsed.User != nil {
		return "", nil, fmt.Errorf("invalid fine-tuning endpoint: URL must not contain user credentials")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery {
		return "", nil, fmt.Errorf("invalid fine-tuning endpoint: URL must not contain query parameters")
	}
	if parsed.Fragment != "" {
		return "", nil, fmt.Errorf("invalid fine-tuning endpoint: URL must not contain a fragment")
	}
	if parsed.RawPath != "" || strings.Contains(parsed.Path, "\\") {
		return "", nil, fmt.Errorf("invalid fine-tuning endpoint: URL path contains disallowed characters")
	}
	for segment := range strings.SplitSeq(parsed.Path, "/") {
		if segment == "." || segment == ".." {
			return "", nil, fmt.Errorf("invalid fine-tuning endpoint: URL path must not contain relative segments")
		}
	}

	if err := validateFineTuningRequestURL(parsed); err != nil {
		return "", nil, err
	}

	parsed.Scheme = "https"
	parsed.Host = strings.ToLower(parsed.Hostname())
	return parsed.String(), parsed, nil
}

func resolveFineTuningEndpoint(envValueMap map[string]string) (string, *url.URL, error) {
	if route := strings.TrimSpace(envValueMap[utils.EnvFinetuningRoute]); route != "" {
		return ValidateFineTuningEndpoint(route)
	}

	accountName := strings.TrimSpace(envValueMap[utils.EnvAzureAccountName])
	if !accountNamePattern.MatchString(accountName) {
		return "", nil, fmt.Errorf(
			"invalid %s: must be a valid Azure AI account name (alphanumeric and hyphens only)",
			utils.EnvAzureAccountName,
		)
	}

	projectName := strings.TrimSpace(envValueMap[utils.EnvAzureOpenAIProjectName])
	if err := ValidateProjectName(projectName); err != nil {
		return "", nil, err
	}

	endpoint := fmt.Sprintf(DefaultCognitiveServicesEndpoint, strings.ToLower(accountName), url.PathEscape(projectName))
	return ValidateFineTuningEndpoint(endpoint)
}

func resolveFineTuningTokenScope(envValueMap map[string]string) (string, error) {
	scope := strings.TrimSpace(envValueMap[utils.EnvFinetuningTokenScope])
	if scope == "" {
		return DefaultAzureFinetuningScope, nil
	}
	return validateFineTuningTokenScope(scope)
}

func validateFineTuningTokenScope(scope string) (string, error) {
	trimmed := strings.TrimSpace(scope)
	switch trimmed {
	case DefaultAzureFinetuningScope, CognitiveServicesScope:
		return trimmed, nil
	default:
		return "", fmt.Errorf(
			"invalid fine-tuning token scope: must be %q or %q",
			DefaultAzureFinetuningScope,
			CognitiveServicesScope,
		)
	}
}

func validateFineTuningRequestURL(u *url.URL) error {
	if u == nil || u.Opaque != "" {
		return fmt.Errorf("invalid fine-tuning endpoint: must be an absolute HTTPS URL")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("invalid fine-tuning endpoint: must use HTTPS")
	}
	if u.User != nil {
		return fmt.Errorf("invalid fine-tuning endpoint: URL must not contain user credentials")
	}

	hostname := strings.ToLower(u.Hostname())
	if !allowedFineTuningHostPattern.MatchString(hostname) {
		return fmt.Errorf(
			"invalid fine-tuning endpoint: host must be an Azure AI resource endpoint " +
				"(*.services.ai.azure.com, *.openai.azure.com, or *.cognitiveservices.azure.com)",
		)
	}

	lowerHost := strings.ToLower(u.Host)
	if lowerHost != hostname && lowerHost != hostname+":443" {
		return fmt.Errorf("invalid fine-tuning endpoint: must use default HTTPS port 443")
	}

	return nil
}

func validateFineTuningRequestURLForHost(u *url.URL, expectedHost string) error {
	if err := validateFineTuningRequestURL(u); err != nil {
		return err
	}
	if expectedHost != "" && !strings.EqualFold(u.Hostname(), expectedHost) {
		return fmt.Errorf("invalid fine-tuning endpoint: request host does not match configured endpoint host")
	}
	return nil
}

type fineTuningHTTPClient struct {
	client *http.Client
}

func (c *fineTuningHTTPClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.client.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, sanitizeURLError(err)
	}
	return resp, nil
}

func sanitizeURLError(err error) error {
	if err == nil {
		return nil
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		urlErr.URL = redactURLString(urlErr.URL)
		urlErr.Err = sanitizeURLError(urlErr.Err)
	}
	return err
}

func redactURLString(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Opaque != "" {
		return "<redacted-url>"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return parsed.String()
}

func newFineTuningHTTPClient(expectedHost string) *fineTuningHTTPClient {
	return &fineTuningHTTPClient{
		client: &http.Client{
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return fmt.Errorf("stopped after 10 redirects")
				}
				if err := validateFineTuningRequestURLForHost(req.URL, expectedHost); err != nil {
					return fmt.Errorf("refusing redirect to untrusted fine-tuning endpoint: %w", err)
				}
				return nil
			},
		},
	}
}

// WithTokenCredential configures this client to authenticate using an [Azure Identity] TokenCredential.
// Requests are validated against allowed Azure AI HTTPS endpoints and token scopes before acquiring tokens.
//
// [Azure Identity]: https://pkg.go.dev/github.com/Azure/azure-sdk-for-go/sdk/azidentity
func WithTokenCredential(tokenCredential azcore.TokenCredential, scope string) option.RequestOption {
	return withTokenCredentialForHost(tokenCredential, scope, "")
}

func withTokenCredentialForHost(
	tokenCredential azcore.TokenCredential,
	scope string,
	expectedHost string,
) option.RequestOption {
	validatedScope, scopeErr := validateFineTuningTokenScope(scope)
	var bearerTokenPolicy policy.Policy
	if scopeErr == nil && tokenCredential != nil {
		bearerTokenPolicy = runtime.NewBearerTokenPolicy(tokenCredential, []string{validatedScope}, nil)
	}

	return option.WithMiddleware(func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		if scopeErr != nil {
			return nil, scopeErr
		}
		if tokenCredential == nil {
			return nil, fmt.Errorf("token credential cannot be nil")
		}
		if req == nil {
			return nil, fmt.Errorf("request cannot be nil")
		}
		if err := validateFineTuningRequestURLForHost(req.URL, expectedHost); err != nil {
			return nil, err
		}

		pipeline := runtime.NewPipeline(
			"finetune-extensions",
			pipelineVersion,
			runtime.PipelineOptions{},
			&policy.ClientOptions{
				PerCallPolicies: []policy.Policy{
					azsdk.NewUserAgentPolicy(userAgent),
					azsdk.NewMsClientRequestIdPolicy(),
				},
				PerRetryPolicies: []policy.Policy{
					bearerTokenPolicy,
					policyAdapter(next),
				},
			},
		)

		req2, err := runtime.NewRequestFromRequest(req)
		if err != nil {
			return nil, err
		}

		return pipeline.Do(req2)
	})
}

// NewFineTuningProvider creates a FineTuningProvider based on provider type
func NewFineTuningProvider(ctx context.Context, azdClient *azdext.AzdClient) (providers.FineTuningProvider, error) {
	client, err := GetOpenAIClientFromAzdClient(ctx, azdClient)
	if err != nil {
		return nil, err
	}
	return openaiprovider.NewOpenAIProvider(client), nil
}

// NewModelDeploymentProvider creates a ModelDeploymentProvider based on provider type
func NewModelDeploymentProvider(subscriptionId string, credential azcore.TokenCredential) (providers.ModelDeploymentProvider, error) {
	clientFactory, err := armcognitiveservices.NewClientFactory(
		subscriptionId,
		credential,
		&arm.ClientOptions{
			PerCallPolicies: []policy.Policy{
				azsdk.NewUserAgentPolicy(userAgent),
				azsdk.NewMsClientRequestIdPolicy(),
			},
		},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create armcognitiveservices client factory: %w", err)
	}
	return azureprovider.NewAzureProvider(clientFactory), err
}

type policyAdapter option.MiddlewareNext

func (mp policyAdapter) Do(req *policy.Request) (*http.Response, error) {
	return (option.MiddlewareNext)(mp)(req.Raw())
}

const pipelineVersion = "v.0.1.0"
