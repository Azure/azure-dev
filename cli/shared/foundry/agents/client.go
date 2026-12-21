// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Package agents provides the Foundry project data-plane operations used to
// discover and delete agents. It does not call Microsoft Graph or delete
// identities directly.
package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

// APIVersion is the Foundry project data-plane version for agent operations.
const APIVersion = "v1"

// DigitalWorkerPreviewFeature requests Digital Worker metadata on an agent read.
const DigitalWorkerPreviewFeature = "DigitalWorker=V1Preview"

const (
	foundryScope             = "https://ai.azure.com/.default"
	foundryProjectHostSuffix = ".services.ai.azure.com"
)

var (
	agentNamePattern        = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	foundryHostLabelPattern = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	serviceErrorCodePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)
	// Identify the SDK's private cache type from an empty body.
	cachedResponseBodyType = func() reflect.Type {
		resp := &http.Response{Body: http.NoBody}
		if _, err := runtime.Payload(resp); err != nil {
			panic(fmt.Sprintf("identify SDK cached response body: %v", err))
		}
		return reflect.TypeOf(resp.Body)
	}()
)

// Client performs agent operations against one Foundry project endpoint.
type Client struct {
	endpoint *url.URL
	pipeline runtime.Pipeline
}

// NewClient creates a client for an HTTPS Foundry project endpoint:
// https://<subdomain>.services.ai.azure.com/api/projects/<project>
// or /projects/<project>. The caller can provide transport, retry,
// logging, and other policies. Request and response bodies are never
// logged. HTTP redirects are disabled for the default transport and
// supplied *http.Client values; other transports must not follow
// redirects themselves.
func NewClient(endpoint string, credential azcore.TokenCredential, options *policy.ClientOptions) (*Client, error) {
	u, err := parseEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if credential == nil {
		return nil, errors.New("a Foundry token credential is required")
	}

	clientOptions := policy.ClientOptions{}
	if options != nil {
		clientOptions = *options
		clientOptions.PerCallPolicies = slices.Clone(options.PerCallPolicies)
		clientOptions.PerRetryPolicies = slices.Clone(options.PerRetryPolicies)
	}
	clientOptions.Logging.IncludeBody = false
	// Capture caller failures before bearer auth discards responses.
	clientOptions.PerCallPolicies = append([]policy.Policy{
		runtime.NewBearerTokenPolicy(credential, []string{foundryScope}, nil),
		captureFailedResponse{},
	}, clientOptions.PerCallPolicies...)
	// Capture failures that caller retry policies may discard.
	clientOptions.PerRetryPolicies = append(clientOptions.PerRetryPolicies, captureFailedResponse{})
	clientOptions.Transport = responseBodyTransport{next: withoutRedirects(clientOptions.Transport)}

	return &Client{
		endpoint: u,
		pipeline: runtime.NewPipeline("azd-foundry-agents", "v0.3.0", runtime.PipelineOptions{
			PerRetry: []policy.Policy{captureFailedResponse{}},
		}, &clientOptions),
	}, nil
}

func parseEndpoint(endpoint string) (*url.URL, error) {
	const invalid = "invalid Foundry project endpoint: use an absolute HTTPS URL with host " +
		"<subdomain>.services.ai.azure.com and path /api/projects/<project> or /projects/<project>, " +
		"without credentials, query, or fragment"
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.Host != u.Hostname() ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(endpoint, "#") {
		return nil, errors.New(invalid)
	}
	host := strings.ToLower(u.Hostname())
	if !strings.HasSuffix(host, foundryProjectHostSuffix) {
		return nil, errors.New(invalid)
	}
	subdomain := strings.TrimSuffix(host, foundryProjectHostSuffix)
	if subdomain == "" {
		return nil, errors.New(invalid)
	}
	for label := range strings.SplitSeq(subdomain, ".") {
		if !foundryHostLabelPattern.MatchString(label) {
			return nil, errors.New(invalid)
		}
	}
	if strings.ContainsAny(u.Path, `\`) || strings.Contains(strings.ToLower(u.EscapedPath()), "%2f") ||
		strings.Contains(strings.ToLower(u.EscapedPath()), "%5c") {
		return nil, errors.New(invalid)
	}
	for segment := range strings.SplitSeq(u.Path, "/") {
		if segment == "." || segment == ".." {
			return nil, errors.New(invalid)
		}
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if u.RawPath != "" {
		u.RawPath = strings.TrimRight(u.RawPath, "/")
	}
	segments := strings.Split(u.Path, "/")
	isAPIPath := len(segments) == 4 &&
		segments[0] == "" &&
		strings.EqualFold(segments[1], "api") &&
		strings.EqualFold(segments[2], "projects") &&
		segments[3] != ""
	isLegacyPath := len(segments) == 3 &&
		segments[0] == "" &&
		strings.EqualFold(segments[1], "projects") &&
		segments[2] != ""
	if !isAPIPath && !isLegacyPath {
		return nil, errors.New(invalid)
	}
	return u, nil
}

func withoutRedirects(transport policy.Transporter) policy.Transporter {
	if transport == nil {
		return &http.Client{CheckRedirect: rejectRedirect}
	}
	if client, ok := transport.(*http.Client); ok {
		clone := *client
		clone.CheckRedirect = rejectRedirect
		return &clone
	}
	return transport
}

func rejectRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func (c *Client) agentURL(name string) (string, error) {
	if err := validateAgentName(name); err != nil {
		return "", err
	}
	return c.endpoint.JoinPath("agents", name).String(), nil
}

// Get retrieves an agent by name. IncludeDigitalWorker requests the preview
// field needed to identify Microsoft 365 Digital Workers before teardown.
func (c *Client) Get(ctx context.Context, name string, options GetOptions) (*Agent, error) {
	address, err := c.agentURL(name)
	if err != nil {
		return nil, err
	}
	req, err := c.request(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	if options.IncludeDigitalWorker {
		req.Raw().Header.Set("Foundry-Features", DigitalWorkerPreviewFeature)
	}

	body, err := c.do(req, http.StatusOK)
	if err != nil {
		return nil, fmt.Errorf("get Foundry agent: %w", err)
	}
	var agent Agent
	if err := json.Unmarshal(body, &agent); err != nil {
		return nil, fmt.Errorf("decode Foundry agent: %w", err)
	}
	if err := validateAgentName(agent.Name); err != nil {
		return nil, fmt.Errorf("invalid Foundry agent response: %w", err)
	}
	if !strings.EqualFold(agent.Name, name) {
		return nil, errors.New("foundry agent response name does not match the requested name")
	}
	return &agent, nil
}

// List returns one page of agents. Pass the page's LastID as After to
// fetch the next page when HasMore is true. IDs are required.
func (c *Client) List(ctx context.Context, options ListOptions) (*Page, error) {
	if options.Limit < 0 || options.Limit > 100 {
		return nil, errors.New("foundry agent list limit must be between 1 and 100, or omitted")
	}
	query := url.Values{}
	if options.Kind != "" {
		query.Set("kind", options.Kind)
	}
	if options.Limit > 0 {
		query.Set("limit", strconv.Itoa(options.Limit))
	}
	if options.After != "" {
		query.Set("after", options.After)
	}
	req, err := c.request(ctx, http.MethodGet, c.endpoint.JoinPath("agents").String(), query)
	if err != nil {
		return nil, err
	}
	body, err := c.do(req, http.StatusOK)
	if err != nil {
		return nil, fmt.Errorf("list Foundry agents: %w", err)
	}
	var page struct {
		Data    *[]Agent `json:"data"`
		FirstID string   `json:"first_id"`
		LastID  string   `json:"last_id"`
		HasMore *bool    `json:"has_more"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, fmt.Errorf("decode Foundry agent list: %w", err)
	}
	if page.Data == nil || page.HasMore == nil {
		return nil, errors.New("foundry agent list response must include data and has_more")
	}
	if *page.HasMore && page.LastID == "" {
		return nil, errors.New("foundry agent list has more results but is missing last_id")
	}
	for _, agent := range *page.Data {
		if err := validateAgentName(agent.Name); err != nil {
			return nil, fmt.Errorf("invalid Foundry agent list response: %w", err)
		}
		if strings.TrimSpace(agent.ID) == "" {
			return nil, fmt.Errorf("invalid Foundry agent list response: missing id for agent %q", agent.Name)
		}
	}
	return &Page{Data: *page.Data, FirstID: page.FirstID, LastID: page.LastID, HasMore: *page.HasMore}, nil
}

// ListAll follows opaque pagination cursors until the project inventory is
// complete. It returns no partial inventory on error and keeps the first copy
// of each agent name. It does not perform any deletion.
func (c *Client) ListAll(ctx context.Context, options ListOptions) ([]Agent, error) {
	seenCursors := map[string]bool{}
	if options.After != "" {
		seenCursors[options.After] = true
	}
	seenAgents := map[string]int{}
	agents := []Agent{}
	for {
		page, err := c.List(ctx, options)
		if err != nil {
			return nil, err
		}
		for _, agent := range page.Data {
			if index, ok := seenAgents[agent.Name]; ok {
				if agent.ID != agents[index].ID {
					return nil, fmt.Errorf("foundry agent list returned conflicting IDs for %q", agent.Name)
				}
				continue
			}
			seenAgents[agent.Name] = len(agents)
			agents = append(agents, agent)
		}
		if !page.HasMore {
			return agents, nil
		}
		if seenCursors[page.LastID] {
			return nil, errors.New("foundry agent list returned a repeated pagination cursor")
		}
		seenCursors[page.LastID] = true
		options.After = page.LastID
	}
}

// Delete deletes an agent and all its versions.
// Force ends active sessions only for hosted agents.
// A 404 is returned as an azcore.ResponseError so callers can choose
// whether an already-deleted agent is acceptable. A 200/204 means
// the agent delete was acknowledged; it does not prove that identity
// cleanup has finished.
func (c *Client) Delete(ctx context.Context, name string, force bool) (*DeleteResult, error) {
	address, err := c.agentURL(name)
	if err != nil {
		return nil, err
	}
	query := url.Values{"force": {strconv.FormatBool(force)}}
	req, err := c.request(ctx, http.MethodDelete, address, query)
	if err != nil {
		return nil, err
	}
	body, err := c.do(req, http.StatusOK, http.StatusNoContent)
	if err != nil {
		return nil, fmt.Errorf("delete Foundry agent: %w", err)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return &DeleteResult{Name: name, Deleted: true}, nil
	}
	var result struct {
		Object  string `json:"object"`
		Name    string `json:"name"`
		Deleted *bool  `json:"deleted"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode Foundry agent deletion: %w", err)
	}
	if result.Object != "" && result.Object != "agent.deleted" {
		return nil, errors.New("foundry agent deletion response has an unexpected object")
	}
	if result.Deleted == nil {
		return nil, errors.New("foundry agent deletion response is missing deleted")
	}
	if result.Name != "" && !strings.EqualFold(result.Name, name) {
		return nil, errors.New("foundry agent deletion response name does not match the requested name")
	}
	if result.Name == "" {
		result.Name = name
	}
	deletion := &DeleteResult{Object: result.Object, Name: result.Name, Deleted: *result.Deleted}
	if !deletion.Deleted {
		return deletion, errors.New("foundry did not delete the requested agent")
	}
	return deletion, nil
}

// IsNotFound reports HTTP 404, including wrapped errors, body read
// failures, and caller policy errors. It does not prove identity
// removal.
func IsNotFound(err error) bool {
	responseErr, ok := errors.AsType[*azcore.ResponseError](err)
	return ok && responseErr != nil && responseErr.StatusCode == http.StatusNotFound
}

func (c *Client) request(ctx context.Context, method, address string, query url.Values) (*policy.Request, error) {
	u, err := url.Parse(address)
	if err != nil {
		return nil, fmt.Errorf("build Foundry agent request: %w", err)
	}
	if query == nil {
		query = url.Values{}
	}
	query.Set("api-version", APIVersion)
	u.RawQuery = query.Encode()
	req, err := runtime.NewRequest(ctx, method, u.String())
	if err != nil {
		return nil, fmt.Errorf("create Foundry agent request: %w", err)
	}
	return req, nil
}

type failedResponse struct {
	response *http.Response
}

type responseBodyTransport struct {
	next policy.Transporter
}

func (t responseBodyTransport) Do(req *http.Request) (*http.Response, error) {
	resp, err := t.next.Do(req)
	trackResponseBody(resp)
	return resp, err
}

type onceReadCloser struct {
	io.ReadCloser
	once sync.Once
	err  error
}

func (b *onceReadCloser) Close() error {
	b.once.Do(func() { b.err = b.ReadCloser.Close() })
	return b.err
}

type onceReadWriteCloser struct {
	*onceReadCloser
	io.Writer
}

// Track raw bodies before the SDK can close or cache them.
func trackResponseBody(resp *http.Response) {
	if resp == nil || resp.Body == nil || reflect.TypeOf(resp.Body) == cachedResponseBodyType {
		return
	}
	switch resp.Body.(type) {
	case *onceReadCloser, *onceReadWriteCloser:
		return
	}
	body := &onceReadCloser{ReadCloser: resp.Body}
	if writer, ok := resp.Body.(io.Writer); ok {
		resp.Body = &onceReadWriteCloser{onceReadCloser: body, Writer: writer}
	} else {
		resp.Body = body
	}
}

type captureFailedResponse struct{}

// Capture responses callers may discard and protect raw bodies.
func (captureFailedResponse) Do(req *policy.Request) (*http.Response, error) {
	var failed *failedResponse
	if req.OperationValue(&failed) && failed != nil {
		failed.response = nil
	}
	resp, err := req.Next()
	trackResponseBody(resp)
	if resp != nil && failed != nil {
		failed.response = resp
	}
	return resp, err
}

func (c *Client) do(req *policy.Request, statuses ...int) ([]byte, error) {
	failed := &failedResponse{}
	req.SetOperationValue(failed)
	resp, err := c.pipeline.Do(req)
	if err != nil && resp == nil {
		resp = failed.response
	}
	if err != nil {
		if resp != nil && resp.Body != nil {
			defer resp.Body.Close()
		}
		if resp != nil && !runtime.HasStatusCode(resp, statuses...) {
			return nil, serviceError(resp, err)
		}
		return nil, err
	}
	if resp.Body == nil {
		resp.Body = http.NoBody
	}
	if !runtime.HasStatusCode(resp, statuses...) {
		return nil, serviceError(resp, nil)
	}
	body, err := runtime.Payload(resp)
	if err != nil {
		return nil, fmt.Errorf("read Foundry agent response: %w", err)
	}
	return body, nil
}

func serviceError(resp *http.Response, readErr error) error {
	code := resp.Header.Get("x-ms-error-code")
	if !serviceErrorCodePattern.MatchString(code) {
		code = ""
		if readErr == nil {
			var body []byte
			body, readErr = runtime.Payload(resp)
			if readErr == nil {
				code = responseErrorCode(body)
			}
		}
	} else if readErr == nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if !serviceErrorCodePattern.MatchString(code) {
		code = ""
	}
	// Keep status and headers; never send the body to SDK logs.
	safe := *resp
	safe.Header = resp.Header.Clone()
	safe.Body = http.NoBody
	safe.ContentLength = 0
	result := runtime.NewResponseErrorWithErrorCode(&safe, code)
	if readErr != nil {
		return errors.Join(result, fmt.Errorf("read Foundry agent error response: %w", readErr))
	}
	return result
}

func responseErrorCode(body []byte) string {
	var object map[string]json.RawMessage
	if json.Unmarshal(body, &object) == nil {
		wrapped, ok := object["error"]
		if !ok {
			wrapped, ok = object["odata.error"]
		}
		if ok {
			var inner map[string]json.RawMessage
			if json.Unmarshal(wrapped, &inner) != nil {
				return ""
			}
			object = inner
		}
		var code string
		if json.Unmarshal(object["code"], &code) == nil {
			return code
		}
		return ""
	}
	decoder := xml.NewDecoder(bytes.NewReader(body))
	for {
		token, err := decoder.Token()
		if err != nil {
			return ""
		}
		if start, ok := token.(xml.StartElement); ok && strings.EqualFold(start.Name.Local, "code") {
			var code string
			if decoder.DecodeElement(&code, &start) == nil {
				return strings.TrimSpace(code)
			}
			return ""
		}
	}
}

func validateAgentName(name string) error {
	if name == "." || name == ".." || !agentNamePattern.MatchString(name) {
		return errors.New("invalid Foundry agent name: expected a single URL-safe name segment")
	}
	return nil
}
