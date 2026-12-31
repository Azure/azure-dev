// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"azure.ai.models/pkg/models"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

const (
	DefaultAPIVersion = "2025-11-15-preview"
	TokenScope        = "https://ai.azure.com/.default" //nolint:gosec // not credentials, OAuth scope URL
)

// FoundryClient is an HTTP client for Azure AI Foundry project APIs.
type FoundryClient struct {
	baseURL    string
	subPath    string
	apiVersion string
	credential azcore.TokenCredential
	httpClient *http.Client
}

// NewFoundryClient creates a new client from a project endpoint URL.
// Endpoint format: https://{account}.services.ai.azure.com/api/projects/{project}
func NewFoundryClient(projectEndpoint string, credential azcore.TokenCredential) (*FoundryClient, error) {
	parsedURL, err := url.Parse(projectEndpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid project endpoint URL: %w", err)
	}

	// Enforce HTTPS to prevent sending bearer tokens over plaintext
	if !strings.EqualFold(parsedURL.Scheme, "https") {
		return nil, fmt.Errorf("invalid project endpoint URL: scheme must be https")
	}

	// Reject URLs with embedded credentials
	if parsedURL.User != nil {
		return nil, fmt.Errorf("invalid project endpoint URL: userinfo is not allowed")
	}

	// Validate the URL structure
	hostname := parsedURL.Hostname()
	if hostname == "" {
		return nil, fmt.Errorf("invalid project endpoint URL: missing hostname")
	}

	pathParts := strings.Split(strings.Trim(parsedURL.Path, "/"), "/")
	if len(pathParts) != 3 || pathParts[0] != "api" || pathParts[1] != "projects" || pathParts[2] == "" {
		return nil, fmt.Errorf("invalid project endpoint URL: expected format https://{account}.services.ai.azure.com/api/projects/{project}")
	}

	baseURL := fmt.Sprintf("%s://%s", parsedURL.Scheme, parsedURL.Host)
	subPath := "/" + strings.Join(pathParts[:3], "/")

	return &FoundryClient{
		baseURL:    baseURL,
		subPath:    subPath,
		apiVersion: DefaultAPIVersion,
		credential: credential,
		httpClient: &http.Client{Timeout: 30 * time.Second, CheckRedirect: sameHostHTTPSRedirect},
	}, nil
}

// sameHostHTTPSRedirect stops a redirect that leaves HTTPS or the original host, because the client
// forwards the bearer token on redirects and must never send it in plaintext or to another host.
func sameHostHTTPSRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if !strings.EqualFold(req.URL.Scheme, "https") || !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
		return errors.New("refusing to follow a redirect off the project's HTTPS host")
	}
	return nil
}

// listModelsOptions holds optional parameters for ListModels.
type listModelsOptions struct {
	sourceJobID string
}

// ListModelsOption configures the ListModels call.
type ListModelsOption func(*listModelsOptions)

// WithSourceJobID filters models by the training job that created them.
func WithSourceJobID(jobID string) ListModelsOption {
	return func(o *listModelsOptions) {
		o.sourceJobID = jobID
	}
}

// maxListModelsPages bounds how many continuation pages ListModels follows.
const maxListModelsPages = 1000

// ListModels lists all custom models in the project, following every continuation page.
func (c *FoundryClient) ListModels(ctx context.Context, opts ...ListModelsOption) (*models.ListModelsResponse, error) {
	options := &listModelsOptions{}
	for _, opt := range opts {
		opt(options)
	}

	reqURL := fmt.Sprintf("%s%s/models?api-version=%s", c.baseURL, c.subPath, c.apiVersion)
	if options.sourceJobID != "" {
		reqURL += "&source.jobId=" + url.QueryEscape(options.sourceJobID)
	}

	// Start with an empty slice so an empty project serializes as [] rather than null.
	all := &models.ListModelsResponse{Value: []models.CustomModel{}}
	seen := map[string]bool{}
	for page := 0; reqURL != ""; page++ {
		if page >= maxListModelsPages || seen[reqURL] {
			return nil, fmt.Errorf("failed to list models: too many or repeated continuation pages")
		}
		seen[reqURL] = true

		// Only the first page's URL is built here; continuation links come from the service.
		result, err := c.listModelsPage(ctx, reqURL, page > 0)
		if err != nil {
			return nil, err
		}
		all.Value = append(all.Value, result.Value...)

		next := ""
		if result.NextLink != "" {
			if next, err = c.validateNextLink(reqURL, result.NextLink); err != nil {
				return nil, err
			}
		}
		reqURL = next
	}

	return all, nil
}

// validateNextLink accepts a continuation link only on the project's own HTTPS host, so the bearer
// token is never sent elsewhere. Relative links, including query-only ones such as "?skip=50", are
// resolved against the page that returned them, which keeps them on the models resource.
func (c *FoundryClient) validateNextLink(currentURL, nextLink string) (string, error) {
	project, err := url.Parse(c.baseURL)
	if err != nil {
		return "", errors.New("invalid project endpoint URL")
	}
	base, err := url.Parse(currentURL)
	if err != nil {
		return "", errors.New("invalid list request URL")
	}
	ref, err := url.Parse(nextLink)
	if err != nil {
		// The parse error echoes the link, which can carry credentials in its query.
		return "", errors.New("invalid continuation link in list response")
	}
	next := base.ResolveReference(ref)
	if !strings.EqualFold(next.Scheme, "https") || !strings.EqualFold(next.Host, project.Host) || next.User != nil {
		return "", fmt.Errorf("refusing to follow continuation link to a different host than the project endpoint")
	}
	return next.String(), nil
}

// listModelsPage fetches one page. For a continuation link, or a request that was redirected, the URL
// came from the service and may carry a signature in its query, so the response body of a failure
// (which could echo that URL in any encoding) is not shown; only the status and error code are.
func (c *FoundryClient) listModelsPage(
	ctx context.Context, reqURL string, continuation bool,
) (*models.ListModelsResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", redactURLError(err))
	}

	if err := c.addAuth(ctx, req); err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	//nolint:gosec // URL is the validated project endpoint or a continuation link on the same host
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", redactURLError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		apiErr := c.handleError(resp)
		redirected := resp.Request != nil && resp.Request.URL.String() != req.URL.String()
		if continuation || redirected {
			return nil, withoutResponseDetails(apiErr)
		}
		return nil, apiErr
	}

	var result models.ListModelsResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &result, nil
}

// StartPendingUpload initiates a pending upload for a custom model version.
// POST {subPath}/models/{modelName}/versions/{version}/startPendingUpload
func (c *FoundryClient) StartPendingUpload(ctx context.Context, modelName, version string) (*models.PendingUploadResponse, error) {
	reqURL := fmt.Sprintf("%s%s/models/%s/versions/%s/startPendingUpload?api-version=%s",
		c.baseURL, c.subPath,
		url.PathEscape(modelName), url.PathEscape(version),
		c.apiVersion,
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL,
		strings.NewReader(`{"pendingUploadType":"TemporaryBlobReference"}`))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if err := c.addAuth(ctx, req); err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	//nolint:gosec // URL is constructed from validated project endpoint
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", redactURLError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, c.handleError(resp)
	}

	var result models.PendingUploadResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &result, nil
}

// RegisterModel registers a custom model version after upload.
// PUT {subPath}/models/{modelName}/versions/{version}
func (c *FoundryClient) RegisterModel(ctx context.Context, modelName, version string, req *models.RegisterModelRequest) (*models.CustomModel, error) {
	reqURL := fmt.Sprintf("%s%s/models/%s/versions/%s?api-version=%s",
		c.baseURL, c.subPath,
		url.PathEscape(modelName), url.PathEscape(version),
		c.apiVersion,
	)

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPut, reqURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if err := c.addAuth(ctx, httpReq); err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	//nolint:gosec // URL is constructed from validated project endpoint
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", redactURLError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, c.handleError(resp)
	}

	var result models.CustomModel
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &result, nil
}

// RegisterModelAsync starts an async model creation with server-side validation.
// POST {subPath}/models/{modelName}/versions/{version}/createAsync
// Returns the polling Location URL from the 202 Accepted response.
func (c *FoundryClient) RegisterModelAsync(ctx context.Context, modelName, version string, req *models.RegisterModelRequest) (string, error) {
	reqURL := fmt.Sprintf("%s%s/models/%s/versions/%s/createAsync?api-version=%s",
		c.baseURL, c.subPath,
		url.PathEscape(modelName), url.PathEscape(version),
		c.apiVersion,
	)

	body, err := json.Marshal(req)
	if err != nil {
		return "", fmt.Errorf("failed to marshal request: %w", err)
	}

	// Disable redirects so we can capture the 202 + Location header
	noRedirectClient := &http.Client{
		Timeout: c.httpClient.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	if err := c.addAuth(ctx, httpReq); err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	//nolint:gosec // URL is constructed from validated project endpoint
	resp, err := noRedirectClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("request failed: %w", redactURLError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		return "", c.handleError(resp)
	}

	location := resp.Header.Get("Location")
	if location == "" {
		// Fall back to parsing Location from JSON body
		var asyncResp models.CreateAsyncResponse
		if err := json.NewDecoder(resp.Body).Decode(&asyncResp); err == nil && asyncResp.Location != "" {
			location = asyncResp.Location
		}
	}

	if location == "" {
		return "", fmt.Errorf("server returned 202 but no Location header or body for polling")
	}

	return location, nil
}

// PollOperation polls the given operation URL until it completes or the context is cancelled.
// The operation URL uses ARM-style auth, so a separate credential with ARM scope is required.
// Returns the completed CustomModel on success.
func (c *FoundryClient) PollOperation(ctx context.Context, operationURL string, pollInterval time.Duration) (*models.CustomModel, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, operationURL, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create poll request: %w", err)
		}

		// The operations endpoint on api.azureml.ms accepts the same AI scope as the data plane
		token, err := c.credential.GetToken(ctx, policy.TokenRequestOptions{
			Scopes: []string{TokenScope},
		})
		if err != nil {
			return nil, fmt.Errorf("failed to get ARM access token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token.Token)

		//nolint:gosec // URL is constructed from validated project endpoint
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("poll request failed: %w", redactURLError(err))
		}

		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close() //nolint:gosec // body already read, close is best-effort
		if err != nil {
			return nil, fmt.Errorf("failed to read poll response: %w", err)
		}

		if resp.StatusCode == http.StatusAccepted {
			// Still in progress
			if newLocation := resp.Header.Get("Location"); newLocation != "" {
				operationURL = newLocation
			}
			continue
		}

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("poll error (%d): %s", resp.StatusCode, string(body))
		}

		// 200 OK — check if it's an async status response or the final model
		var asyncStatus struct {
			Status string `json:"status"`
			Error  *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &asyncStatus) == nil && asyncStatus.Status != "" {
			switch asyncStatus.Status {
			case "InProgress", "NotStarted":
				continue
			case "Failed":
				if asyncStatus.Error != nil {
					return nil, fmt.Errorf("operation failed: %s - %s", asyncStatus.Error.Code, asyncStatus.Error.Message)
				}
				return nil, fmt.Errorf("operation failed without details")
			case "Succeeded":
				// For succeeded, the body is the FoundryModelDto directly — fall through to decode
				// But the server may return the status wrapper; try to get the model via GET
				var model models.CustomModel
				if json.Unmarshal(body, &model) == nil && model.Name != "" {
					return &model, nil
				}
				// Model not in the body — fetch it using the data-plane API
				return c.GetModel(ctx, c.extractModelName(operationURL), c.extractModelVersion(operationURL))
			}
		}

		// Direct model response (succeeded case from GetFoundryModelResponseObject)
		var result models.CustomModel
		if err := json.Unmarshal(body, &result); err != nil {
			return nil, fmt.Errorf("failed to decode completed operation: %w", err)
		}

		return &result, nil
	}
}

// extractModelName extracts the model name from an operation URL path.
func (c *FoundryClient) extractModelName(operationURL string) string {
	// URL format: .../models/{name}/versions/{version}/createAsync/operations/{id}
	parsed, err := url.Parse(operationURL)
	if err != nil {
		return ""
	}
	parts := strings.Split(parsed.Path, "/")
	for i, p := range parts {
		if p == "models" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

// extractModelVersion extracts the model version from an operation URL path.
func (c *FoundryClient) extractModelVersion(operationURL string) string {
	parsed, err := url.Parse(operationURL)
	if err != nil {
		return ""
	}
	parts := strings.Split(parsed.Path, "/")
	for i, p := range parts {
		if p == "versions" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

// DeleteModel deletes a custom model version.
// DELETE {subPath}/models/{modelName}/versions/{version}
func (c *FoundryClient) DeleteModel(ctx context.Context, modelName, version string) error {
	reqURL := fmt.Sprintf("%s%s/models/%s/versions/%s?api-version=%s",
		c.baseURL, c.subPath,
		url.PathEscape(modelName), url.PathEscape(version),
		c.apiVersion,
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, reqURL, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	if err := c.addAuth(ctx, req); err != nil {
		return err
	}

	//nolint:gosec // URL is constructed from validated project endpoint
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", redactURLError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return c.handleError(resp)
	}

	return nil
}

// GetModel retrieves details of a specific custom model version.
// GET {subPath}/models/{modelName}/versions/{version}
func (c *FoundryClient) GetModel(ctx context.Context, modelName, version string) (*models.CustomModel, error) {
	reqURL := fmt.Sprintf("%s%s/models/%s/versions/%s?api-version=%s",
		c.baseURL, c.subPath,
		url.PathEscape(modelName), url.PathEscape(version),
		c.apiVersion,
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if err := c.addAuth(ctx, req); err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	//nolint:gosec // URL is constructed from validated project endpoint
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", redactURLError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, c.handleError(resp)
	}

	var result models.CustomModel
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &result, nil
}

// UpdateModel applies a JSON Merge Patch (RFC 7396) to an existing model version.
// PATCH {subPath}/models/{modelName}/versions/{version}
func (c *FoundryClient) UpdateModel(
	ctx context.Context, modelName, version string, req *models.UpdateModelRequest,
) (*models.CustomModel, error) {
	reqURL := fmt.Sprintf("%s%s/models/%s/versions/%s?api-version=%s",
		c.baseURL, c.subPath,
		url.PathEscape(modelName), url.PathEscape(version),
		c.apiVersion,
	)

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, reqURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if err := c.addAuth(ctx, httpReq); err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/merge-patch+json")

	//nolint:gosec // URL is constructed from validated project endpoint
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", redactURLError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, c.handleError(resp)
	}

	var result models.CustomModel
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &result, nil
}

func (c *FoundryClient) addAuth(ctx context.Context, req *http.Request) error {
	token, err := c.credential.GetToken(ctx, policy.TokenRequestOptions{
		Scopes: []string{TokenScope},
	})
	if err != nil {
		return fmt.Errorf("failed to get access token: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token.Token)
	return nil
}

// APIError represents an error response from the Foundry API with a status code.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("API error (%d): %s - %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("API error (%d): %s", e.StatusCode, e.Code)
}

// handleError reads the error body and returns an *APIError.
func (c *FoundryClient) handleError(resp *http.Response) error {
	body, _ := io.ReadAll(resp.Body)

	var apiErr struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}

	if json.Unmarshal(body, &apiErr) == nil && apiErr.Error.Message != "" {
		return &APIError{
			StatusCode: resp.StatusCode,
			Code:       apiErr.Error.Code,
			Message:    apiErr.Error.Message,
		}
	}

	return &APIError{
		StatusCode: resp.StatusCode,
		Code:       string(body),
	}
}

// redactURLError wraps a *url.Error so its message shows only the operation, the scheme, host and path
// of the URL, and a sanitized cause. Query parameters, user info and nested error text (which can embed
// raw URLs, for example a malformed redirect Location) never reach error output, while errors.Is and
// errors.As still see the original cause (for example context.Canceled).
func redactURLError(err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	return &redactedURLError{op: urlErr.Op, url: redactURL(urlErr.URL), cause: urlErr.Err, timeout: urlErr.Timeout()}
}

type redactedURLError struct {
	op, url string
	cause   error
	timeout bool
}

func (e *redactedURLError) Error() string {
	return fmt.Sprintf("%s %s: %s", e.op, e.url, describeCause(e.cause, e.timeout))
}

func (e *redactedURLError) Unwrap() error { return e.cause }

func (e *redactedURLError) Timeout() bool { return e.timeout }

// describeCause names the kind of failure without repeating the cause's own text.
func describeCause(cause error, timeout bool) string {
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var hostErr x509.HostnameError
	var authErr x509.UnknownAuthorityError
	var opErr *net.OpError
	switch {
	case errors.Is(cause, context.Canceled):
		return "request canceled"
	case errors.Is(cause, context.DeadlineExceeded) || timeout:
		return "request timed out"
	case errors.As(cause, &dnsErr):
		return fmt.Sprintf("DNS lookup failed for %s", dnsErr.Name)
	case errors.As(cause, &certErr), errors.As(cause, &hostErr), errors.As(cause, &authErr):
		return "TLS certificate verification failed"
	case errors.As(cause, &opErr):
		return fmt.Sprintf("network error during %s", opErr.Op)
	default:
		return "request could not be completed"
	}
}

// withoutResponseDetails keeps an API error's status and a code that looks like an identifier, and drops
// the message and any other response text.
func withoutResponseDetails(err error) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	code := apiErr.Code
	if !errorCodePattern.MatchString(code) {
		code = "RequestFailed"
	}
	return &APIError{StatusCode: apiErr.StatusCode, Code: code,
		Message: "response details are hidden because the request URL came from the service"}
}

var errorCodePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.]{0,63}$`)

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<redacted>"
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}
