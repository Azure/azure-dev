// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"

	"azure.ai.models/internal/preflight"
)

const (
	assessTimeout      = 5 * time.Minute
	maxValidationReply = 4 * 1024 * 1024
)

var validationVersionPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}-preview$`)

// NewValidationClient configures the project client with the approved preflight API version.
func NewValidationClient(endpoint, apiVersion string, credential azcore.TokenCredential) (*FoundryClient, error) {
	if !validationVersionPattern.MatchString(apiVersion) {
		return nil, errors.New("validation requires a canary build configured with the Foundry gateway's preview API version")
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || strings.Contains(endpoint, "#") {
		return nil, errors.New("invalid project endpoint URL; use the HTTPS project URL without credentials, query, or fragment")
	}
	c, err := NewFoundryClient(endpoint, credential)
	if err != nil {
		return nil, err
	}
	project := strings.TrimPrefix(c.subPath, "/api/projects/")
	if project == "." || project == ".." {
		return nil, errors.New("invalid project name in project endpoint")
	}
	c.apiVersion = apiVersion
	// Never forward customer evidence or credentials to a redirect target.
	c.httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c, nil
}

// PrepareModelValidation resolves the claimed base and requests tokenizer evidence selection.
func (c *FoundryClient) PrepareModelValidation(
	ctx context.Context, input preflight.PrepareRequest,
) (preflight.PrepareResponse, error) {
	var result preflight.PrepareResponse
	body, err := json.Marshal(input)
	if err != nil {
		return result, fmt.Errorf("encode Prepare request: %w", err)
	}
	err = c.postValidation(ctx, c.httpClient, "resolve", "application/json", body, &result)
	return result, err
}

// AssessModelValidation submits one metadata-only multipart body, with an Assess-specific deadline.
func (c *FoundryClient) AssessModelValidation(
	ctx context.Context, payload preflight.Payload,
) (preflight.AssessResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, assessTimeout)
	defer cancel()
	httpClient := *c.httpClient
	httpClient.Timeout = assessTimeout
	var result preflight.AssessResponse
	err := c.postValidation(ctx, &httpClient, "compare", payload.ContentType, payload.Body, &result)
	return result, err
}

func (c *FoundryClient) postValidation(
	ctx context.Context, httpClient *http.Client, action, contentType string, body []byte, result any,
) error {
	endpoint, err := url.Parse(c.baseURL)
	if err != nil {
		return errors.New("invalid project endpoint URL")
	}
	endpoint.Path = c.subPath + "/models/validation/" + action
	endpoint.RawQuery = url.Values{"api-version": {c.apiVersion}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create validation %s request: %w", action, err)
	}
	if err := c.addAuth(ctx, req); err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient.Do(req) //nolint:gosec // HTTPS project endpoint; redirects are disabled for validation
	if err != nil {
		return fmt.Errorf("validation %s request failed: %w", action, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return validationHTTPError(action, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxValidationReply+1))
	if err != nil {
		return fmt.Errorf("read validation %s response: %w", action, err)
	}
	if len(data) > maxValidationReply {
		return fmt.Errorf("validation %s response exceeds the supported size", action)
	}
	if err := json.Unmarshal(data, result); err != nil {
		return fmt.Errorf("invalid validation %s response: %w", action, err)
	}
	return nil
}

func validationHTTPError(action string, status int) error {
	var hint string
	switch status {
	case http.StatusUnauthorized:
		hint = "sign in again with azd auth login"
	case http.StatusForbidden:
		hint = "check project model-write permissions and access to the base registry"
	case http.StatusNotFound:
		hint = "check the project endpoint, base model, and canary API availability"
	case http.StatusRequestEntityTooLarge:
		hint = "the project endpoint rejected the metadata body; check the request size and gateway limit"
	default:
		return fmt.Errorf("validation %s failed (HTTP %d)", action, status)
	}
	return fmt.Errorf("validation %s failed (HTTP %d): %s", action, status, hint)
}
