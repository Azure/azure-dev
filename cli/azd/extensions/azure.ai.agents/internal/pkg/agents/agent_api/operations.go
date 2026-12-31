// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package agent_api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/streaming"

	"github.com/azure/azure-dev/cli/azd/pkg/azsdk"

	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/pkg/recordproxy"
	"azureaiagent/internal/pkg/useragent"
)

// AgentClient provides methods for interacting with the Azure AI Agents API
type AgentClient struct {
	endpoint          string
	pipeline          runtime.Pipeline
	telephonyPipeline runtime.Pipeline
	tasksPipeline     runtime.Pipeline
	credential        azcore.TokenCredential
}

const (
	// UserIdentityHeader is the user identity header for remote (Foundry) requests.
	UserIdentityHeader = "x-ms-user-identity"
	// AgentUserIDHeader is the user identity header for local agent invocations.
	AgentUserIDHeader = "x-agent-user-id"
	// AgentFoundryCallIDHeader is the call ID header for local agent invocations.
	AgentFoundryCallIDHeader = "x-agent-foundry-call-id"
)

// SessionRequestOptions holds optional headers shared by session-level agent operations.
// These options target remote (Foundry) requests, so the user identity is emitted as the
// remote UserIdentityHeader.
type SessionRequestOptions struct {
	UserIdentity string
}

// ApplyHeaders applies non-empty session-level request headers.
func (o *SessionRequestOptions) ApplyHeaders(headers http.Header) {
	if o == nil {
		return
	}
	if o.UserIdentity != "" {
		headers.Set(UserIdentityHeader, o.UserIdentity)
	}
}

// NewAgentClient creates a new AgentClient.
func NewAgentClient(endpoint string, cred azcore.TokenCredential) *AgentClient {
	return NewAgentClientWithHTTPClient(endpoint, cred, nil)
}

// NewAgentClientWithHTTPClient creates an AgentClient with an explicit HTTP client.
// A nil HTTP client keeps the defaults used by NewAgentClient.
func NewAgentClientWithHTTPClient(
	endpoint string, cred azcore.TokenCredential, httpClient *http.Client,
) *AgentClient {
	clientOptions := &policy.ClientOptions{
		Logging: policy.LogOptions{
			AllowedHeaders: []string{"X-Ms-Correlation-Request-Id", "X-Request-Id"},
			// Agent bodies contain customer-authored instructions, tool inputs, and
			// model output. Keep them out of debug logs.
			IncludeBody: false,
		},
		PerCallPolicies: []policy.Policy{
			runtime.NewBearerTokenPolicy(cred, []string{"https://ai.azure.com/.default"}, nil),
			azsdk.NewMsCorrelationPolicy(),
			azsdk.NewUserAgentPolicy(useragent.Default()),
		},
		PerRetryPolicies: []policy.Policy{
			exterrors.NewResponseReadClassificationPolicy(),
		},
	}
	if httpClient != nil {
		clientOptions.Transport = httpClient
	} else if recordproxy.Transport != nil {
		clientOptions.Transport = &http.Client{Transport: recordproxy.Transport}
	}

	pipeline := runtime.NewPipeline(
		"azure-ai-agents",
		"v1.0.0",
		runtime.PipelineOptions{},
		clientOptions,
	)
	telephonyOptions := *clientOptions
	transport := telephonyOptions.Transport
	if transport == nil {
		transport = &http.Client{
			Transport: http.DefaultTransport.(*http.Transport).Clone(),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	} else if client, ok := transport.(*http.Client); ok {
		clone := *client
		clone.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		transport = &clone
	}
	telephonyOptions.Transport = &telephonyResponseLimitTransport{next: transport}
	telephonyPipeline := runtime.NewPipeline(
		"azure-ai-agents",
		"v1.0.0",
		runtime.PipelineOptions{},
		&telephonyOptions,
	)

	return &AgentClient{
		endpoint:          endpoint,
		pipeline:          pipeline,
		telephonyPipeline: telephonyPipeline,
		tasksPipeline:     newTaskPipeline(clientOptions, transport),
		credential:        cred,
	}
}

// DigitalWorkerPreviewFeature opts agent definition operations into the
// preview Digital Worker contract.
const DigitalWorkerPreviewFeature = "DigitalWorker=V1Preview"

// MicrosoftCopilotPreviewFeature opts managed prompt agent operations into the
// preview Microsoft Copilot harness contract, including legacy Copilot values.
const MicrosoftCopilotPreviewFeature = "MicrosoftCopilot=V1Preview"

// SkillsPreviewFeature opts prompt agent operations into the preview skills contract.
const SkillsPreviewFeature = "Skills=V1Preview"

func setDigitalWorkerPreviewFeature(req *policy.Request) {
	addPreviewFeature(req, DigitalWorkerPreviewFeature)
}

func addPreviewFeature(req *policy.Request, feature string) {
	current := req.Raw().Header.Get("Foundry-Features")
	for value := range strings.SplitSeq(current, ",") {
		if strings.TrimSpace(value) == feature {
			return
		}
	}
	if current != "" {
		feature = current + "," + feature
	}
	req.Raw().Header.Set("Foundry-Features", feature)
}

// Set the opt-in from the wire payload so typed, map, and ZIP metadata follow
// exactly the same rule, without changing ordinary requests.
func setCredentialRulesPreview(req *policy.Request, payload []byte) {
	var envelope struct {
		Definition struct {
			Kind         string                     `json:"kind"`
			EgressPolicy map[string]json.RawMessage `json:"egress_policy"`
		} `json:"definition"`
	}
	if json.Unmarshal(payload, &envelope) == nil && envelope.Definition.Kind == "hosted" &&
		envelope.Definition.EgressPolicy != nil {
		addPreviewFeature(req, "EgressCredentialRules=V1Preview")
	}
}

// marshalAgentWrite rejects removed inline enforcement and omits empty rules-only policies.
// Keep raw JSON fields intact so map-backed read/modify/write flows do not lose
// forward-compatible definition properties or numeric precision.
func marshalAgentWrite(value any) ([]byte, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(payload, &envelope) != nil {
		return payload, nil
	}
	var definition map[string]json.RawMessage
	if json.Unmarshal(envelope["definition"], &definition) != nil || string(definition["kind"]) != `"hosted"` {
		return payload, nil
	}
	var egress map[string]json.RawMessage
	if json.Unmarshal(definition["egress_policy"], &egress) != nil || egress == nil {
		return payload, nil
	}
	for key := range egress {
		if strings.EqualFold(key, "mode") {
			return nil, fmt.Errorf("%s", InlineEgressModeUnsupportedMessage)
		}
	}
	for key := range egress {
		if key != "credential_rules" {
			return payload, nil
		}
	}
	if rules, exists := egress["credential_rules"]; exists {
		var items []json.RawMessage
		if json.Unmarshal(rules, &items) != nil || len(items) != 0 {
			return payload, nil
		}
	}
	delete(definition, "egress_policy")
	envelope["definition"], err = json.Marshal(definition)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope)
}

func hasDigitalWorkerType(request any) bool {
	switch request := request.(type) {
	case *CreateAgentRequest:
		return request != nil && request.DigitalWorkerType != ""
	case *CreateAgentVersionRequest:
		return request != nil && request.DigitalWorkerType != ""
	default:
		return false
	}
}

// GetAgent retrieves a specific agent by name.
func (c *AgentClient) GetAgent(
	ctx context.Context,
	agentName string,
	apiVersion string,
	includeDigitalWorkerType bool,
) (*AgentObject, error) {
	return c.getAgent(ctx, agentName, apiVersion, includeDigitalWorkerType, nil)
}

// GetAgentWithHeaders retrieves an agent and applies additional service headers.
func (c *AgentClient) GetAgentWithHeaders(
	ctx context.Context,
	agentName string,
	apiVersion string,
	headers map[string]string,
) (*AgentObject, error) {
	return c.getAgent(ctx, agentName, apiVersion, false, headers)
}

func (c *AgentClient) getAgent(
	ctx context.Context,
	agentName string,
	apiVersion string,
	includeDigitalWorkerType bool,
	headers map[string]string,
) (*AgentObject, error) {
	url := fmt.Sprintf("%s/agents/%s?api-version=%s", c.endpoint, agentName, apiVersion)

	req, err := runtime.NewRequest(ctx, http.MethodGet, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	for key, value := range headers {
		req.Raw().Header.Set(key, value)
	}
	if includeDigitalWorkerType {
		setDigitalWorkerPreviewFeature(req)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var agent AgentObject
	if err := json.Unmarshal(body, &agent); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &agent, nil
}

// CreateAgent creates a new agent
func (c *AgentClient) CreateAgent(ctx context.Context, request *CreateAgentRequest, apiVersion string) (*AgentObject, error) {
	return c.CreateAgentWithHeaders(ctx, request, apiVersion, nil)
}

// CreateAgentWithHeaders creates a new agent and applies additional service headers.
func (c *AgentClient) CreateAgentWithHeaders(
	ctx context.Context,
	request *CreateAgentRequest,
	apiVersion string,
	headers map[string]string,
) (*AgentObject, error) {
	url := fmt.Sprintf("%s/agents?api-version=%s", c.endpoint, apiVersion)

	payload, err := marshalAgentWrite(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := runtime.NewRequest(ctx, http.MethodPost, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	for key, value := range headers {
		req.Raw().Header.Set(key, value)
	}
	if hasDigitalWorkerType(request) {
		setDigitalWorkerPreviewFeature(req)
	}
	setCredentialRulesPreview(req, payload)

	if err := req.SetBody(streaming.NopCloser(bytes.NewReader(payload)), "application/json"); err != nil {
		return nil, fmt.Errorf("failed to set request body: %w", err)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK, http.StatusCreated) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var agent AgentObject
	if err := json.Unmarshal(body, &agent); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &agent, nil
}

// voiceAgentsPreviewFeature is the opt-in token retained by Voice Agent write
// operations and legacy telephony calls. Stable management reads use the shared
// Agents API contract.
const voiceAgentsPreviewFeature = "VoiceAgents=V1Preview"

// TelephonyBindingAPIVersion is the preview API version for voice telephony bindings.
const TelephonyBindingAPIVersion = "2025-11-15-preview"

func (c *AgentClient) doVoiceJSONAgentRequest(
	ctx context.Context,
	method string,
	url string,
	request any,
	overriddenHost string,
) (*AgentObject, error) {
	payload, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := runtime.NewRequest(ctx, method, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Raw().Header.Set("Foundry-Features", voiceAgentsPreviewFeature)
	if overriddenHost != "" {
		req.Raw().Header.Set("x-ms-overridden-host", overriddenHost)
	}

	if err := req.SetBody(streaming.NopCloser(bytes.NewReader(payload)), "application/json"); err != nil {
		return nil, fmt.Errorf("failed to set request body: %w", err)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK, http.StatusCreated) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var agent AgentObject
	if err := json.Unmarshal(body, &agent); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &agent, nil
}

// GetVoiceAgent retrieves a voice agent through the unified /agents endpoint.
// Use this instead of GetAgent when the internal overridden-host diagnostic is needed.
func (c *AgentClient) GetVoiceAgent(
	ctx context.Context,
	agentName string,
	apiVersion string,
	overriddenHost string,
) (*AgentObject, error) {
	url := fmt.Sprintf("%s/agents/%s?api-version=%s", c.endpoint, agentName, apiVersion)
	req, err := runtime.NewRequest(ctx, http.MethodGet, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if overriddenHost != "" {
		req.Raw().Header.Set("x-ms-overridden-host", overriddenHost)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var agent AgentObject
	if err := json.Unmarshal(body, &agent); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &agent, nil
}

// CreateVoiceAgent creates a voice agent through the unified /agents
// collection. Prompt voice deploys use this path by default.
func (c *AgentClient) CreateVoiceAgent(
	ctx context.Context,
	request *CreateAgentRequest,
	apiVersion string,
	overriddenHost string,
) (*AgentObject, error) {
	url := fmt.Sprintf("%s/agents?api-version=%s", c.endpoint, apiVersion)
	return c.doVoiceJSONAgentRequest(ctx, http.MethodPost, url, request, overriddenHost)
}

// UpdateVoiceAgent creates a new version for an existing voice agent
// through the unified /agents/{name} endpoint.
func (c *AgentClient) UpdateVoiceAgent(
	ctx context.Context,
	agentName string,
	request *UpdateAgentRequest,
	apiVersion string,
	overriddenHost string,
) (*AgentObject, error) {
	url := fmt.Sprintf("%s/agents/%s?api-version=%s", c.endpoint, agentName, apiVersion)
	return c.doVoiceJSONAgentRequest(ctx, http.MethodPost, url, request, overriddenHost)
}

// GetTelephonyBinding retrieves one telephony binding for an agent.
func (c *AgentClient) GetTelephonyBinding(
	ctx context.Context,
	agentName string,
	bindingID string,
	apiVersion string,
	overriddenHost string,
) (*TelephonyBinding, error) {
	url := fmt.Sprintf(
		"%s/agents/%s/telephony/%s?api-version=%s",
		c.endpoint,
		url.PathEscape(agentName),
		escapeTelephonyPathSegment(bindingID),
		apiVersion,
	)
	req, err := runtime.NewRequest(ctx, http.MethodGet, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Raw().Header.Set("Foundry-Features", voiceAgentsPreviewFeature)
	if overriddenHost != "" {
		req.Raw().Header.Set("x-ms-overridden-host", overriddenHost)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()
	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}
	var binding TelephonyBinding
	if err := json.Unmarshal(body, &binding); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}
	return &binding, nil
}

func escapeTelephonyPathSegment(value string) string {
	return strings.ReplaceAll(url.PathEscape(value), "+", "%2B")
}

// CreateTelephonyBinding creates a telephony binding for an agent.
func (c *AgentClient) CreateTelephonyBinding(
	ctx context.Context,
	agentName string,
	request *TelephonyBindingRequest,
	apiVersion string,
	overriddenHost string,
) (*TelephonyBinding, error) {
	url := fmt.Sprintf("%s/agents/%s/telephony?api-version=%s", c.endpoint, url.PathEscape(agentName), apiVersion)
	payload, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}
	req, err := runtime.NewRequest(ctx, http.MethodPost, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Raw().Header.Set("Foundry-Features", voiceAgentsPreviewFeature)
	if overriddenHost != "" {
		req.Raw().Header.Set("x-ms-overridden-host", overriddenHost)
	}
	if err := req.SetBody(streaming.NopCloser(bytes.NewReader(payload)), "application/json"); err != nil {
		return nil, fmt.Errorf("failed to set request body: %w", err)
	}
	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()
	if !runtime.HasStatusCode(resp, http.StatusOK, http.StatusCreated) {
		return nil, runtime.NewResponseError(resp)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}
	var binding TelephonyBinding
	if err := json.Unmarshal(body, &binding); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}
	return &binding, nil
}

// UpdateAgent updates an existing agent
func (c *AgentClient) UpdateAgent(ctx context.Context, agentName string, request *UpdateAgentRequest, apiVersion string) (*AgentObject, error) {
	return c.UpdateAgentWithHeaders(ctx, agentName, request, apiVersion, nil)
}

// UpdateAgentWithHeaders updates an agent and applies additional service headers.
func (c *AgentClient) UpdateAgentWithHeaders(
	ctx context.Context,
	agentName string,
	request *UpdateAgentRequest,
	apiVersion string,
	headers map[string]string,
) (*AgentObject, error) {
	url := fmt.Sprintf("%s/agents/%s?api-version=%s", c.endpoint, agentName, apiVersion)

	payload, err := marshalAgentWrite(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := runtime.NewRequest(ctx, http.MethodPost, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	for key, value := range headers {
		req.Raw().Header.Set(key, value)
	}
	setCredentialRulesPreview(req, payload)

	if err := req.SetBody(streaming.NopCloser(bytes.NewReader(payload)), "application/json"); err != nil {
		return nil, fmt.Errorf("failed to set request body: %w", err)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var agent AgentObject
	if err := json.Unmarshal(body, &agent); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &agent, nil
}

// PatchAgent performs a partial update on an agent using HTTP PATCH.
// Only the fields set in the request body are updated.
func (c *AgentClient) PatchAgent(
	ctx context.Context,
	agentName string,
	request *PatchAgentRequest,
	apiVersion string,
) (*AgentObject, error) {
	url := fmt.Sprintf("%s/agents/%s?api-version=%s", c.endpoint, agentName, apiVersion)

	payload, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := runtime.NewRequest(ctx, http.MethodPatch, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if err := req.SetBody(streaming.NopCloser(bytes.NewReader(payload)), "application/json"); err != nil {
		return nil, fmt.Errorf("failed to set request body: %w", err)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var agent AgentObject
	if err := json.Unmarshal(body, &agent); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &agent, nil
}

// DeleteAgent deletes an agent. When force is true, the agent is deleted even
// if it has active sessions.
func (c *AgentClient) DeleteAgent(ctx context.Context, agentName, apiVersion string, force bool) (*DeleteAgentResponse, error) {
	url := fmt.Sprintf("%s/agents/%s?api-version=%s&force=%t", c.endpoint, agentName, apiVersion, force)

	req, err := runtime.NewRequest(ctx, http.MethodDelete, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var deleteResponse DeleteAgentResponse
	if len(body) > 0 {
		if err := json.Unmarshal(body, &deleteResponse); err != nil {
			return nil, exterrors.WrapResponseParse(err, "failed to parse response")
		}
	} else {
		deleteResponse = DeleteAgentResponse{Deleted: true, Name: agentName}
	}

	return &deleteResponse, nil
}

// ListAgents returns a list of all agents
func (c *AgentClient) ListAgents(ctx context.Context, params *ListAgentQueryParameters, apiVersion string) (*AgentList, error) {
	baseURL := fmt.Sprintf("%s/agents", c.endpoint)

	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse base URL: %w", err)
	}

	query := u.Query()
	query.Set("api-version", apiVersion)

	if params != nil {
		if params.Kind != nil {
			query.Set("kind", string(*params.Kind))
		}
		if params.Limit != nil {
			query.Set("limit", strconv.Itoa(int(*params.Limit)))
		}
		if params.After != nil {
			query.Set("after", *params.After)
		}
		if params.Before != nil {
			query.Set("before", *params.Before)
		}
		if params.Order != nil {
			query.Set("order", *params.Order)
		}
	}

	u.RawQuery = query.Encode()

	req, err := runtime.NewRequest(ctx, http.MethodGet, u.String())
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var agentList AgentList
	if err := json.Unmarshal(body, &agentList); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &agentList, nil
}

// CreateAgentVersion creates a new version of an agent
func (c *AgentClient) CreateAgentVersion(
	ctx context.Context,
	agentName string,
	request *CreateAgentVersionRequest,
	apiVersion string,
) (*AgentVersionObject, error) {
	url := fmt.Sprintf("%s/agents/%s/versions?api-version=%s", c.endpoint, agentName, apiVersion)

	payload, err := marshalAgentWrite(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := runtime.NewRequest(ctx, http.MethodPost, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	if hasDigitalWorkerType(request) {
		setDigitalWorkerPreviewFeature(req)
	}
	setCredentialRulesPreview(req, payload)

	if err := req.SetBody(streaming.NopCloser(bytes.NewReader(payload)), "application/json"); err != nil {
		return nil, fmt.Errorf("failed to set request body: %w", err)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK, http.StatusCreated) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var agentVersion AgentVersionObject
	if err := json.Unmarshal(body, &agentVersion); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &agentVersion, nil
}

// CreateAgentFromZip creates a hosted agent via multipart/form-data ZIP code deploy.
// POST /agents?api-version=...
func (c *AgentClient) CreateAgentFromZip(
	ctx context.Context,
	agentName string,
	metadata *CreateAgentVersionRequest,
	zipData []byte,
	sha256Hex string,
	apiVersion string,
) (*AgentObject, error) {
	reqURL := fmt.Sprintf("%s/agents?api-version=%s", c.endpoint, apiVersion)
	// For create, include "name" in the metadata JSON (spec requirement)
	createMeta := &CreateAgentRequest{
		Name:                      agentName,
		CreateAgentVersionRequest: *metadata,
	}
	return c.zipDeployRequest(ctx, reqURL, agentName, createMeta, zipData, sha256Hex)
}

// UpdateAgentFromZip updates an existing hosted agent via multipart/form-data ZIP code deploy.
// POST /agents/{name}?api-version=...
func (c *AgentClient) UpdateAgentFromZip(
	ctx context.Context,
	agentName string,
	metadata *CreateAgentVersionRequest,
	zipData []byte,
	sha256Hex string,
	apiVersion string,
) (*AgentObject, error) {
	reqURL := fmt.Sprintf("%s/agents/%s?api-version=%s", c.endpoint, agentName, apiVersion)
	return c.zipDeployRequest(ctx, reqURL, "", metadata, zipData, sha256Hex)
}

// zipDeployRequest performs the multipart ZIP deploy request (shared by create and update).
// TODO: Stream the ZIP file directly from disk instead of buffering zipData []byte in memory
// to reduce memory usage for large agent projects. The 250MB ZIP limit makes OOM unlikely
// in practice, but streaming would halve peak memory consumption.
func (c *AgentClient) zipDeployRequest(
	ctx context.Context,
	reqURL string,
	agentName string, // if non-empty, sent as x-ms-agent-name header (create only)
	metadata any,
	zipData []byte,
	sha256Hex string,
) (*AgentObject, error) {
	// Build multipart body
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	// Part 1: metadata (JSON)
	metadataJSON, err := marshalAgentWrite(metadata)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal metadata: %w", err)
	}

	metadataPart, err := writer.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="metadata"`},
		"Content-Type":        {"application/json"},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create metadata part: %w", err)
	}
	if _, err := metadataPart.Write(metadataJSON); err != nil {
		return nil, fmt.Errorf("failed to write metadata: %w", err)
	}

	// Part 2: code (ZIP)
	codePart, err := writer.CreateFormFile("code", "agent.zip")
	if err != nil {
		return nil, fmt.Errorf("failed to create code part: %w", err)
	}
	if _, err := codePart.Write(zipData); err != nil {
		return nil, fmt.Errorf("failed to write ZIP data: %w", err)
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close multipart writer: %w", err)
	}

	req, err := runtime.NewRequest(ctx, http.MethodPost, reqURL)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if err := req.SetBody(streaming.NopCloser(bytes.NewReader(body.Bytes())), writer.FormDataContentType()); err != nil {
		return nil, fmt.Errorf("failed to set request body: %w", err)
	}

	// Required headers
	req.Raw().Header.Set("x-ms-code-zip-sha256", sha256Hex)
	if agentName != "" && hasDigitalWorkerType(metadata) {
		setDigitalWorkerPreviewFeature(req)
	}
	setCredentialRulesPreview(req, metadataJSON)
	if agentName != "" {
		req.Raw().Header.Set("x-ms-agent-name", agentName)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK, http.StatusCreated) {
		return nil, runtime.NewResponseError(resp)
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var agentObj AgentObject
	if err := json.Unmarshal(respBody, &agentObj); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &agentObj, nil
}

// GetAgentVersion retrieves a specific version of an agent.
func (c *AgentClient) GetAgentVersion(
	ctx context.Context,
	agentName string,
	agentVersion string,
	apiVersion string,
	includeDigitalWorkerType bool,
) (*AgentVersionObject, error) {
	feature := ""
	if includeDigitalWorkerType {
		feature = DigitalWorkerPreviewFeature
	}
	return c.getAgentVersion(ctx, agentName, agentVersion, apiVersion, feature)
}

// GetPromptAgentVersion retrieves a managed prompt agent version with the
// Microsoft Copilot preview contract enabled so harness metadata is included.
func (c *AgentClient) GetPromptAgentVersion(
	ctx context.Context, agentName, agentVersion, apiVersion string,
) (*AgentVersionObject, error) {
	return c.getAgentVersion(ctx, agentName, agentVersion, apiVersion, MicrosoftCopilotPreviewFeature)
}

func (c *AgentClient) getAgentVersion(
	ctx context.Context, agentName, agentVersion, apiVersion, feature string,
) (*AgentVersionObject, error) {
	url := fmt.Sprintf("%s/agents/%s/versions/%s?api-version=%s", c.endpoint, agentName, agentVersion, apiVersion)

	req, err := runtime.NewRequest(ctx, http.MethodGet, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	if feature != "" {
		req.Raw().Header.Set("Foundry-Features", feature)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var version AgentVersionObject
	if err := json.Unmarshal(body, &version); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	// Capture request ID from response header for diagnostics.
	if reqID := resp.Header.Get("x-request-id"); reqID != "" {
		version.RequestID = reqID
	}

	return &version, nil
}

// DeleteAgentVersion deletes a specific version of an agent
func (c *AgentClient) DeleteAgentVersion(ctx context.Context, agentName, agentVersion, apiVersion string, force bool) (*DeleteAgentVersionResponse, error) {
	url := fmt.Sprintf("%s/agents/%s/versions/%s?api-version=%s&force=%t", c.endpoint, agentName, agentVersion, apiVersion, force)

	req, err := runtime.NewRequest(ctx, http.MethodDelete, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var deleteResponse DeleteAgentVersionResponse
	if len(body) > 0 {
		if err := json.Unmarshal(body, &deleteResponse); err != nil {
			return nil, exterrors.WrapResponseParse(err, "failed to parse response")
		}
	} else {
		deleteResponse = DeleteAgentVersionResponse{Deleted: true, Name: agentName, Version: agentVersion}
	}

	return &deleteResponse, nil
}

// Common query parameters for pagination
type CommonPageQueryParameters struct {
	Limit  *int32  `json:"limit,omitempty"`
	After  *string `json:"after,omitempty"`
	Before *string `json:"before,omitempty"`
	Order  *string `json:"order,omitempty"`
}

// ListAgentVersions returns a list of versions for a specific agent
func (c *AgentClient) ListAgentVersions(ctx context.Context, agentName string, params *CommonPageQueryParameters, apiVersion string) (*AgentVersionList, error) {
	baseURL := fmt.Sprintf("%s/agents/%s/versions", c.endpoint, agentName)

	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse base URL: %w", err)
	}

	query := u.Query()
	query.Set("api-version", apiVersion)

	if params != nil {
		if params.Limit != nil {
			query.Set("limit", strconv.Itoa(int(*params.Limit)))
		}
		if params.After != nil {
			query.Set("after", *params.After)
		}
		if params.Before != nil {
			query.Set("before", *params.Before)
		}
		if params.Order != nil {
			query.Set("order", *params.Order)
		}
	}

	u.RawQuery = query.Encode()

	req, err := runtime.NewRequest(ctx, http.MethodGet, u.String())
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var versionList AgentVersionList
	if err := json.Unmarshal(body, &versionList); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &versionList, nil
}

// Event Handler Operations

// CreateOrUpdateAgentEventHandler creates or updates an event handler for an agent
func (c *AgentClient) CreateOrUpdateAgentEventHandler(ctx context.Context, agentName, eventHandlerName string, request *AgentEventHandlerRequest, apiVersion string) (*AgentEventHandlerObject, error) {
	url := fmt.Sprintf("%s/agents/%s/event_handlers/%s?api-version=%s", c.endpoint, agentName, eventHandlerName, apiVersion)

	payload, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := runtime.NewRequest(ctx, http.MethodPost, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if err := req.SetBody(streaming.NopCloser(bytes.NewReader(payload)), "application/json"); err != nil {
		return nil, fmt.Errorf("failed to set request body: %w", err)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK, http.StatusCreated) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var eventHandler AgentEventHandlerObject
	if err := json.Unmarshal(body, &eventHandler); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &eventHandler, nil
}

// GetAgentEventHandler retrieves a specific event handler
func (c *AgentClient) GetAgentEventHandler(ctx context.Context, agentName, eventHandlerName, apiVersion string) (*AgentEventHandlerObject, error) {
	url := fmt.Sprintf("%s/agents/%s/event_handlers/%s?api-version=%s", c.endpoint, agentName, eventHandlerName, apiVersion)

	req, err := runtime.NewRequest(ctx, http.MethodGet, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var eventHandler AgentEventHandlerObject
	if err := json.Unmarshal(body, &eventHandler); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &eventHandler, nil
}

// DeleteAgentEventHandler deletes an event handler
func (c *AgentClient) DeleteAgentEventHandler(ctx context.Context, agentName, eventHandlerName, apiVersion string) (*DeleteAgentEventHandlerResponse, error) {
	url := fmt.Sprintf("%s/agents/%s/event_handlers/%s?api-version=%s", c.endpoint, agentName, eventHandlerName, apiVersion)

	req, err := runtime.NewRequest(ctx, http.MethodDelete, url)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var deleteResponse DeleteAgentEventHandlerResponse
	if err := json.Unmarshal(body, &deleteResponse); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &deleteResponse, nil
}

// cancelOnCloseReader wraps an io.ReadCloser and calls a cancel function when closed.
type cancelOnCloseReader struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (r *cancelOnCloseReader) Close() error {
	r.cancel()
	return r.ReadCloser.Close()
}

// GetAgentSessionLogStream streams logs from an agent session.
// This uses the session-based logstream endpoint for agent configurations.
// kind should be "console" (stdout/stderr) or "system" (container events).
// tail is the number of trailing lines to fetch (1-300).
// follow controls whether to stream indefinitely (true) or fetch and exit (false).
func (c *AgentClient) GetAgentSessionLogStream(
	ctx context.Context,
	agentName, sessionID, apiVersion string,
	kind string,
	tail int,
	follow bool,
	options *SessionRequestOptions,
) (io.ReadCloser, error) {
	u, err := url.Parse(c.endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint URL: %w", err)
	}

	u.Path += fmt.Sprintf("/agents/%s/sessions/%s:logstream", agentName, sessionID)

	query := u.Query()
	query.Set("api-version", apiVersion)
	query.Set("kind", kind)
	query.Set("tail", strconv.Itoa(tail))
	query.Set("follow", strconv.FormatBool(follow))
	u.RawQuery = query.Encode()

	requestURL := u.String()
	token, err := c.credential.GetToken(ctx, policy.TokenRequestOptions{
		Scopes: []string{"https://ai.azure.com/.default"},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get auth token: %w", err)
	}

	requestCtx := ctx
	var cancel context.CancelFunc
	if !follow {
		requestCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
	}

	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, requestURL, nil)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token.Token)
	req.Header.Set("User-Agent", useragent.Default())
	options.ApplyHeaders(req.Header)

	httpClient := &http.Client{}
	//nolint:gosec // request URL is built from trusted SDK endpoint + path components
	resp, err := httpClient.Do(req)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, fmt.Errorf("HTTP request failed: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		_ = resp.Body.Close()
		if cancel != nil {
			cancel()
		}
		return nil, fmt.Errorf("unexpected status code: %d — %s", resp.StatusCode, string(body))
	}

	if cancel != nil {
		return &cancelOnCloseReader{ReadCloser: resp.Body, cancel: cancel}, nil
	}

	return resp.Body, nil
}

// UploadSessionFile uploads a file to a session's filesystem.
// remotePath is the destination path on the session's filesystem.
// body is the file content to upload.
func (c *AgentClient) UploadSessionFile(
	ctx context.Context,
	agentName, sessionID, remotePath, apiVersion string,
	body io.ReadSeeker,
	options *SessionRequestOptions,
) error {
	u, err := url.Parse(c.endpoint)
	if err != nil {
		return fmt.Errorf("invalid endpoint URL: %w", err)
	}

	u.Path += fmt.Sprintf(
		"/agents/%s/endpoint/sessions/%s/files/content",
		agentName, sessionID,
	)

	query := u.Query()
	query.Set("api-version", apiVersion)
	query.Set("path", remotePath)
	u.RawQuery = query.Encode()

	req, err := runtime.NewRequest(ctx, http.MethodPut, u.String())
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	if err := req.SetBody(streaming.NopCloser(body), "application/octet-stream"); err != nil {
		return fmt.Errorf("failed to set request body: %w", err)
	}

	options.ApplyHeaders(req.Raw().Header)

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK, http.StatusCreated) {
		return runtime.NewResponseError(resp)
	}

	return nil
}

// DownloadSessionFile downloads a file from a session's filesystem.
// remotePath is the source path on the session's filesystem.
// Returns an io.ReadCloser with the file content; the caller must close it.
func (c *AgentClient) DownloadSessionFile(
	ctx context.Context,
	agentName, sessionID, remotePath, apiVersion string,
	options *SessionRequestOptions,
) (io.ReadCloser, error) {
	u, err := url.Parse(c.endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint URL: %w", err)
	}

	u.Path += fmt.Sprintf(
		"/agents/%s/endpoint/sessions/%s/files/content",
		agentName, sessionID,
	)

	query := u.Query()
	query.Set("api-version", apiVersion)
	query.Set("path", remotePath)
	u.RawQuery = query.Encode()

	req, err := runtime.NewRequest(ctx, http.MethodGet, u.String())
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	runtime.SkipBodyDownload(req)

	options.ApplyHeaders(req.Raw().Header)

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		defer resp.Body.Close()
		return nil, runtime.NewResponseError(resp)
	}

	return resp.Body, nil
}

// CodeDownloadResult holds the response metadata from a code download operation.
type CodeDownloadResult struct {
	// Body is the zip content stream. The caller must close it.
	Body io.ReadCloser
	// ContentHash is the SHA-256 hash of the zip content (from x-ms-code-zip-sha256 header).
	ContentHash string
	// AgentVersion is the version that was downloaded (from x-ms-agent-version header).
	AgentVersion string
}

// DownloadAgentCode downloads the source code of a code-based agent as a zip archive.
// If agentVersion is empty, the latest version is downloaded.
func (c *AgentClient) DownloadAgentCode(
	ctx context.Context,
	agentName, apiVersion string,
	agentVersion string,
) (*CodeDownloadResult, error) {
	u, err := url.Parse(c.endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint URL: %w", err)
	}

	u.Path += fmt.Sprintf("/agents/%s/code:download", agentName)

	query := u.Query()
	query.Set("api-version", apiVersion)
	if agentVersion != "" {
		query.Set("agent_version", agentVersion)
	}
	u.RawQuery = query.Encode()

	req, err := runtime.NewRequest(ctx, http.MethodGet, u.String())
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	runtime.SkipBodyDownload(req)

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		defer resp.Body.Close()
		return nil, runtime.NewResponseError(resp)
	}

	return &CodeDownloadResult{
		Body:         resp.Body,
		ContentHash:  resp.Header.Get("x-ms-code-zip-sha256"),
		AgentVersion: resp.Header.Get("x-ms-agent-version"),
	}, nil
}

// ListSessionFiles lists files in a session's filesystem.
// remotePath is the directory path to list (empty string for root).
func (c *AgentClient) ListSessionFiles(
	ctx context.Context,
	agentName, sessionID, remotePath, apiVersion string,
	options *SessionRequestOptions,
) (*SessionFileList, error) {
	u, err := url.Parse(c.endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint URL: %w", err)
	}

	u.Path += fmt.Sprintf(
		"/agents/%s/endpoint/sessions/%s/files",
		agentName, sessionID,
	)

	query := u.Query()
	query.Set("api-version", apiVersion)
	if remotePath != "" {
		query.Set("path", remotePath)
	}
	u.RawQuery = query.Encode()

	req, err := runtime.NewRequest(ctx, http.MethodGet, u.String())
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	options.ApplyHeaders(req.Raw().Header)

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var fileList SessionFileList
	if err := json.Unmarshal(respBody, &fileList); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &fileList, nil
}

// RemoveSessionFile removes a file or directory from a session's filesystem.
// remotePath is the path to remove.
// recursive controls whether to recursively remove directories.
func (c *AgentClient) RemoveSessionFile(
	ctx context.Context,
	agentName, sessionID, remotePath string,
	recursive bool,
	apiVersion string,
	options *SessionRequestOptions,
) error {
	u, err := url.Parse(c.endpoint)
	if err != nil {
		return fmt.Errorf("invalid endpoint URL: %w", err)
	}

	u.Path += fmt.Sprintf(
		"/agents/%s/endpoint/sessions/%s/files",
		agentName, sessionID,
	)

	query := u.Query()
	query.Set("api-version", apiVersion)
	query.Set("path", remotePath)
	query.Set("recursive", strconv.FormatBool(recursive))
	u.RawQuery = query.Encode()

	req, err := runtime.NewRequest(ctx, http.MethodDelete, u.String())
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	options.ApplyHeaders(req.Raw().Header)

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK, http.StatusNoContent) {
		return runtime.NewResponseError(resp)
	}

	return nil
}

// MkdirSessionFile creates a directory in a session's filesystem.
func (c *AgentClient) MkdirSessionFile(
	ctx context.Context,
	agentName, sessionID, remotePath string,
	apiVersion string,
	options *SessionRequestOptions,
) error {
	u, err := url.Parse(c.endpoint)
	if err != nil {
		return fmt.Errorf("invalid endpoint URL: %w", err)
	}

	u.Path += fmt.Sprintf(
		"/agents/%s/endpoint/sessions/%s/files/mkdir",
		agentName, sessionID,
	)

	query := u.Query()
	query.Set("api-version", apiVersion)
	u.RawQuery = query.Encode()

	body, err := json.Marshal(map[string]string{"path": remotePath})
	if err != nil {
		return fmt.Errorf("failed to marshal request body: %w", err)
	}

	req, err := runtime.NewRequest(ctx, http.MethodPost, u.String())
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Raw().Header.Set("Content-Type", "application/json")
	options.ApplyHeaders(req.Raw().Header)

	if err := req.SetBody(streaming.NopCloser(bytes.NewReader(body)), "application/json"); err != nil {
		return fmt.Errorf("failed to set request body: %w", err)
	}

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK, http.StatusCreated, http.StatusNoContent) {
		return runtime.NewResponseError(resp)
	}

	return nil
}

// StatSessionFile returns file/directory metadata from a session's filesystem.
func (c *AgentClient) StatSessionFile(
	ctx context.Context,
	agentName, sessionID, remotePath, apiVersion string,
	options *SessionRequestOptions,
) (*SessionFileInfo, error) {
	u, err := url.Parse(c.endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint URL: %w", err)
	}

	u.Path += fmt.Sprintf(
		"/agents/%s/endpoint/sessions/%s/files/stat",
		agentName, sessionID,
	)

	query := u.Query()
	query.Set("api-version", apiVersion)
	query.Set("path", remotePath)
	u.RawQuery = query.Encode()

	req, err := runtime.NewRequest(ctx, http.MethodGet, u.String())
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	options.ApplyHeaders(req.Raw().Header)

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var fileInfo SessionFileInfo
	if err := json.Unmarshal(respBody, &fileInfo); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &fileInfo, nil
}

// ---------------------------------------------------------------------------
// Session Lifecycle Operations
// ---------------------------------------------------------------------------

// CreateSession creates a new session for an agent endpoint.
func (c *AgentClient) CreateSession(
	ctx context.Context,
	agentName string,
	request *CreateAgentSessionRequest,
	apiVersion string,
	options *SessionRequestOptions,
) (*AgentSessionResource, error) {
	u, err := url.Parse(c.endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint URL: %w", err)
	}

	u.Path += fmt.Sprintf("/agents/%s/endpoint/sessions", agentName)

	query := u.Query()
	query.Set("api-version", apiVersion)
	u.RawQuery = query.Encode()

	if request == nil {
		request = &CreateAgentSessionRequest{}
	}

	payload, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := runtime.NewRequest(ctx, http.MethodPost, u.String())
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if err := req.SetBody(
		streaming.NopCloser(bytes.NewReader(payload)),
		"application/json",
	); err != nil {
		return nil, fmt.Errorf("failed to set request body: %w", err)
	}

	options.ApplyHeaders(req.Raw().Header)

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK, http.StatusCreated) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var session AgentSessionResource
	if err := json.Unmarshal(body, &session); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &session, nil
}

// GetSession retrieves a session by ID.
func (c *AgentClient) GetSession(
	ctx context.Context,
	agentName, sessionID, apiVersion string,
	options *SessionRequestOptions,
) (*AgentSessionResource, error) {
	u, err := url.Parse(c.endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint URL: %w", err)
	}

	u.Path += fmt.Sprintf(
		"/agents/%s/endpoint/sessions/%s",
		agentName, sessionID,
	)

	query := u.Query()
	query.Set("api-version", apiVersion)
	u.RawQuery = query.Encode()

	req, err := runtime.NewRequest(ctx, http.MethodGet, u.String())
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	options.ApplyHeaders(req.Raw().Header)

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var session AgentSessionResource
	if err := json.Unmarshal(body, &session); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &session, nil
}

// DeleteSession deletes a session synchronously.
func (c *AgentClient) DeleteSession(
	ctx context.Context,
	agentName, sessionID, apiVersion string,
	options *SessionRequestOptions,
) error {
	u, err := url.Parse(c.endpoint)
	if err != nil {
		return fmt.Errorf("invalid endpoint URL: %w", err)
	}

	u.Path += fmt.Sprintf(
		"/agents/%s/endpoint/sessions/%s",
		agentName, sessionID,
	)

	query := u.Query()
	query.Set("api-version", apiVersion)
	u.RawQuery = query.Encode()

	req, err := runtime.NewRequest(ctx, http.MethodDelete, u.String())
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	options.ApplyHeaders(req.Raw().Header)

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(
		resp, http.StatusOK, http.StatusNoContent,
	) {
		return runtime.NewResponseError(resp)
	}

	return nil
}

// StopSession stops a running session without deleting its persistent
// filesystem. The session can be resumed by a subsequent invocation.
func (c *AgentClient) StopSession(
	ctx context.Context,
	agentName, sessionID, apiVersion string,
	options *SessionRequestOptions,
) error {
	u, err := url.Parse(c.endpoint)
	if err != nil {
		return fmt.Errorf("invalid endpoint URL: %w", err)
	}

	u.Path += fmt.Sprintf(
		"/agents/%s/endpoint/sessions/%s:stop",
		url.PathEscape(agentName), url.PathEscape(sessionID),
	)

	query := u.Query()
	query.Set("api-version", apiVersion)
	u.RawQuery = query.Encode()

	req, err := runtime.NewRequest(ctx, http.MethodPost, u.String())
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Raw().Header.Set("Foundry-Features", "HostedAgents=V1Preview")
	options.ApplyHeaders(req.Raw().Header)

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(
		resp, http.StatusOK, http.StatusNoContent,
	) {
		return runtime.NewResponseError(resp)
	}

	return nil
}

// ListSessions returns a list of sessions for the specified agent.
func (c *AgentClient) ListSessions(
	ctx context.Context,
	agentName string,
	limit *int32,
	paginationToken *string,
	apiVersion string,
	options *SessionRequestOptions,
) (*SessionListResult, error) {
	u, err := url.Parse(c.endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint URL: %w", err)
	}

	u.Path += fmt.Sprintf("/agents/%s/endpoint/sessions", agentName)

	query := u.Query()
	query.Set("api-version", apiVersion)
	if limit != nil {
		query.Set("limit", strconv.Itoa(int(*limit)))
	}
	if paginationToken != nil && *paginationToken != "" {
		query.Set("pagination_token", *paginationToken)
	}
	u.RawQuery = query.Encode()

	req, err := runtime.NewRequest(ctx, http.MethodGet, u.String())
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	options.ApplyHeaders(req.Raw().Header)

	resp, err := c.pipeline.Do(req)
	if err != nil {
		return nil, exterrors.WrapPipelineError(resp, err, "HTTP request failed")
	}
	defer resp.Body.Close()

	if !runtime.HasStatusCode(resp, http.StatusOK) {
		return nil, runtime.NewResponseError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, exterrors.WrapResponseRead(err, "failed to read response body")
	}

	var result SessionListResult
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, exterrors.WrapResponseParse(err, "failed to parse response")
	}

	return &result, nil
}
