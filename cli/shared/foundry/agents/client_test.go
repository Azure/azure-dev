// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package agents

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/require"
)

const testEndpoint = "https://account.services.ai.azure.com/api/projects/project"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type testCredential struct {
	scopes []string
}

func (c *testCredential) GetToken(_ context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
	c.scopes = slices.Clone(opts.Scopes)
	return azcore.AccessToken{Token: "test-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func response(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func testClient(t *testing.T, handler roundTripFunc) (*Client, *testCredential) {
	t.Helper()
	credential := &testCredential{}
	client, err := NewClient(testEndpoint, credential, &policy.ClientOptions{
		Transport: &http.Client{Transport: handler},
		Retry:     policy.RetryOptions{MaxRetries: -1},
	})
	require.NoError(t, err)
	return client, credential
}

func TestNewClientValidatesEndpointAndCredential(t *testing.T) {
	t.Parallel()

	for _, endpoint := range []string{
		"",
		"account.services.ai.azure.com/api/projects/project",
		"http://account.services.ai.azure.com/api/projects/project",
		"https://user:password@account.services.ai.azure.com/api/projects/project",
		"https://account.services.ai.azure.com/api/projects/project?token=secret",
		"https://account.services.ai.azure.com/api/projects/project?",
		"https://account.services.ai.azure.com/api/projects/project#fragment",
		"https://account.services.ai.azure.com/api/projects/project#",
		"https://account.services.ai.azure.com/api/projects/../other",
		"https://account.services.ai.azure.com/api/projects/%2e%2e/other",
		"https://account.services.ai.azure.com/api/projects/a%2fb",
		"https://account.services.ai.azure.com/api/projects/a%5cb",
		"https://account.services.ai.azure.com/api/projects/a\\b",
		"https://evil.example/api/projects/project",
		"https://account.services.ai.azure.com.evil.example/api/projects/project",
		"https://services.ai.azure.com/api/projects/project",
		"https://account.services.ai.azure.com:443/api/projects/project",
		"https://-bad.services.ai.azure.com/api/projects/project",
		"https://account.services.ai.azure.com",
		"https://account.services.ai.azure.com/api/projects",
		"https://account.services.ai.azure.com/projects",
		"https://account.services.ai.azure.com/api/projects/project/agents",
		"https://account.services.ai.azure.com/other/project",
	} {
		t.Run(endpoint, func(t *testing.T) {
			t.Parallel()
			client, err := NewClient(endpoint, &testCredential{}, nil)
			require.Nil(t, client)
			require.EqualError(t, err, "invalid Foundry project endpoint: "+
				"use an absolute HTTPS URL with host <subdomain>.services.ai.azure.com "+
				"and path /api/projects/<project> or /projects/<project>, "+
				"without credentials, query, or fragment")
		})
	}

	client, err := NewClient(testEndpoint+"/", &testCredential{}, nil)
	require.NoError(t, err)
	require.Equal(t, testEndpoint, client.endpoint.String())
	client, err = NewClient("https://account.privatelink.services.ai.azure.com/api/projects/project", &testCredential{}, nil)
	require.NoError(t, err)
	require.NotNil(t, client)
	client, err = NewClient("https://account.services.ai.azure.com/projects/project", &testCredential{}, nil)
	require.NoError(t, err)
	require.NotNil(t, client)
	require.Equal(t, "https://account.services.ai.azure.com/projects/project", client.endpoint.String())

	_, err = NewClient(testEndpoint, nil, nil)
	require.EqualError(t, err, "a Foundry token credential is required")
}

func TestGetUsesProjectRouteAndOptionalDigitalWorkerPreview(t *testing.T) {
	t.Parallel()

	for _, include := range []bool{false, true} {
		t.Run(fmt.Sprint(include), func(t *testing.T) {
			t.Parallel()
			requests := 0
			client, credential := testClient(t, func(req *http.Request) (*http.Response, error) {
				requests++
				require.Equal(t, http.MethodGet, req.Method)
				require.Equal(t, "/api/projects/project/agents/my-agent_1", req.URL.Path)
				require.Equal(t, urlValues("v1"), req.URL.Query())
				require.Equal(t, "Bearer test-token", req.Header.Get("Authorization"))
				if include {
					require.Equal(t, DigitalWorkerPreviewFeature, req.Header.Get("Foundry-Features"))
				} else {
					require.Empty(t, req.Header.Get("Foundry-Features"))
				}
				return response(req, http.StatusOK, `{
					"id":"agent-id","name":"my-agent_1","kind":"hosted","digital_worker_type":"m365",
					"instance_identity":{"client_id":"instance","principal_id":"instance-principal"},
					"blueprint":{"client_id":"blueprint","principal_id":"blueprint-principal"},
					"blueprint_reference":{"type":"ManagedAgentIdentityBlueprint","blueprint_id":"blueprint-id"},
					"versions":{"latest":{"definition":{"kind":"voice","instructions":"private-data"},
						"digital_worker_type":"m365","instance_identity":{"client_id":"version-instance"},
						"blueprint":{"client_id":"version-blueprint"},
						"blueprint_reference":{"type":"shared","blueprint_id":"version-blueprint-id"}}}
				}`), nil
			})
			agent, err := client.Get(t.Context(), "my-agent_1", GetOptions{IncludeDigitalWorker: include})
			require.NoError(t, err)
			require.Equal(t, 1, requests)
			require.Equal(t, []string{foundryScope}, credential.scopes)
			require.Equal(t, "agent-id", agent.ID)
			require.Equal(t, "my-agent_1", agent.Name)
			require.Equal(t, KindVoice, agent.EffectiveKind())
			require.True(t, agent.IsDigitalWorker())
			require.Equal(t, &Identity{ClientID: "instance", PrincipalID: "instance-principal"}, agent.InstanceIdentity)
			require.Equal(t, &Identity{ClientID: "blueprint", PrincipalID: "blueprint-principal"}, agent.Blueprint)
			require.Equal(t, &BlueprintReference{Type: "ManagedAgentIdentityBlueprint", BlueprintID: "blueprint-id"},
				agent.BlueprintReference)
			require.Equal(t, &Identity{ClientID: "version-instance"}, agent.Versions.Latest.InstanceIdentity)
			require.Equal(t, &Identity{ClientID: "version-blueprint"}, agent.Versions.Latest.Blueprint)
			require.Equal(t, &BlueprintReference{Type: "shared", BlueprintID: "version-blueprint-id"},
				agent.Versions.Latest.BlueprintReference)
		})
	}
}

func TestGetValidatesAgentNameAndResponse(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"", ".", "..", "a/b", `a\b`, "a%2fb", "a?b", "a#b", "a b"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, _ := testClient(t, func(*http.Request) (*http.Response, error) {
				t.Fatal("invalid names must not reach the service")
				return nil, nil
			})
			_, err := client.Get(t.Context(), name, GetOptions{})
			require.ErrorContains(t, err, "invalid Foundry agent name")
			_, err = client.Delete(t.Context(), name, true)
			require.ErrorContains(t, err, "invalid Foundry agent name")
		})
	}

	for _, tc := range []struct{ name, body, message string }{
		{"invalid JSON", `not-json`, "decode Foundry agent"},
		{"missing name", `{}`, "invalid Foundry agent response"},
		{"other agent", `{"name":"other"}`, "does not match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
				return response(req, http.StatusOK, tc.body), nil
			})
			_, err := client.Get(t.Context(), "agent", GetOptions{})
			require.ErrorContains(t, err, tc.message)
		})
	}
}

func TestListSendsOpaqueCursorAndOptions(t *testing.T) {
	t.Parallel()

	client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, "/api/projects/project/agents", req.URL.Path)
		require.Equal(t, urlValues("v1", "kind", KindVoice, "limit", "17", "after", "opaque+/= &cursor"),
			req.URL.Query())
		require.Empty(t, req.Header.Get("Foundry-Features"))
		return response(req, http.StatusOK, `{
			"data":[{"name":"voice","versions":{"latest":{"definition":{"kind":"voice"}}}}],
			"first_id":"first","last_id":"opaque+/= &cursor","has_more":true
		}`), nil
	})
	page, err := client.List(t.Context(), ListOptions{Kind: KindVoice, Limit: 17, After: "opaque+/= &cursor"})
	require.NoError(t, err)
	require.Equal(t, "first", page.FirstID)
	require.Equal(t, "opaque+/= &cursor", page.LastID)
	require.True(t, page.HasMore)
	require.Len(t, page.Data, 1)
	require.Equal(t, KindVoice, page.Data[0].EffectiveKind())
}

func TestListAllFollowsCursorsAndDoesNotMutateOptions(t *testing.T) {
	t.Parallel()

	var cursors []string
	client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, req.Method)
		cursor := req.URL.Query().Get("after")
		cursors = append(cursors, cursor)
		require.Equal(t, "7", req.URL.Query().Get("limit"))
		require.Equal(t, KindHosted, req.URL.Query().Get("kind"))
		switch len(cursors) {
		case 1:
			require.Empty(t, cursor)
			return response(req, http.StatusOK, `{"data":[{"name":"first","id":"same"}],
				"last_id":"cursor+/= &1","has_more":true}`), nil
		case 2:
			require.Equal(t, "cursor+/= &1", cursor)
			return response(req, http.StatusOK, `{"data":[{"name":"first","id":"same"},{"name":"second"}],
				"last_id":"cursor2","has_more":true}`), nil
		case 3:
			require.Equal(t, "cursor2", cursor)
			return response(req, http.StatusOK, `{"data":[{"name":"third"}],"last_id":"cursor3","has_more":false}`), nil
		default:
			t.Fatal("unexpected request")
			return nil, nil
		}
	})

	options := ListOptions{Kind: KindHosted, Limit: 7}
	agents, err := client.ListAll(t.Context(), options)
	require.NoError(t, err)
	require.Equal(t, []string{"first", "second", "third"}, []string{agents[0].Name, agents[1].Name, agents[2].Name})
	require.Len(t, agents, 3)
	require.Equal(t, []string{"", "cursor+/= &1", "cursor2"}, cursors)
	require.Equal(t, ListOptions{Kind: KindHosted, Limit: 7}, options)
}

func TestListFailsClosedOnMalformedOrRepeatedPagination(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, body, message string
	}{
		{"missing data", `{"has_more":false}`, "must include data and has_more"},
		{"null data", `{"data":null,"has_more":false}`, "must include data and has_more"},
		{"missing has_more", `{"data":[]}`, "must include data and has_more"},
		{"null has_more", `{"data":[],"has_more":null}`, "must include data and has_more"},
		{"missing cursor", `{"data":[{"name":"agent"}],"has_more":true}`, "missing last_id"},
		{"invalid name", `{"data":[{"name":"../other"}],"has_more":false}`, "invalid Foundry agent list response"},
		{"invalid JSON", `not-json`, "decode Foundry agent list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
				return response(req, http.StatusOK, tc.body), nil
			})
			agents, err := client.ListAll(t.Context(), ListOptions{})
			require.Nil(t, agents)
			require.ErrorContains(t, err, tc.message)
		})
	}

	for _, tc := range []struct {
		name, cursor string
		options      ListOptions
	}{
		{name: "repeats earlier cursor", cursor: "same"},
		{name: "repeats supplied cursor", cursor: "start", options: ListOptions{After: "start"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
				calls++
				body := fmt.Sprintf(`{"data":[{"name":"agent"}],"last_id":%q,"has_more":true}`, tc.cursor)
				return response(req, http.StatusOK, body), nil
			})
			agents, err := client.ListAll(t.Context(), tc.options)
			require.Nil(t, agents)
			require.ErrorContains(t, err, "repeated pagination cursor")
			if tc.options.After == "" {
				require.Equal(t, 2, calls)
			} else {
				require.Equal(t, 1, calls)
			}
		})
	}

	t.Run("conflicting IDs for a duplicate name", func(t *testing.T) {
		t.Parallel()
		calls := 0
		client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return response(req, http.StatusOK, `{"data":[{"name":"agent","id":"one"}],
					"last_id":"next","has_more":true}`), nil
			}
			return response(req, http.StatusOK, `{"data":[{"name":"agent","id":"two"}],"has_more":false}`), nil
		})
		agents, err := client.ListAll(t.Context(), ListOptions{})
		require.Nil(t, agents)
		require.ErrorContains(t, err, "conflicting IDs")
	})

	t.Run("negative limit", func(t *testing.T) {
		t.Parallel()
		client, _ := testClient(t, func(*http.Request) (*http.Response, error) {
			t.Fatal("invalid options must not reach the service")
			return nil, nil
		})
		_, err := client.List(t.Context(), ListOptions{Limit: -1})
		require.ErrorContains(t, err, "must not be negative")
	})
}

func TestDeleteForcesAllVersionsAndHandlesEmptySuccess(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, body string
		status     int
		force      bool
	}{
		{"acknowledged", `{"object":"agent.deleted","name":"agent","deleted":true}`, http.StatusOK, true},
		{"empty 200", "", http.StatusOK, false},
		{"whitespace 200", " \n", http.StatusOK, true},
		{"no content", "", http.StatusNoContent, true},
		{"name omitted", `{"deleted":true}`, http.StatusOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requests := 0
			client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
				requests++
				require.Equal(t, http.MethodDelete, req.Method)
				require.Equal(t, "/api/projects/project/agents/agent", req.URL.Path)
				require.Equal(t, urlValues("v1", "force", fmt.Sprint(tc.force)), req.URL.Query())
				require.Equal(t, "Bearer test-token", req.Header.Get("Authorization"))
				return response(req, tc.status, tc.body), nil
			})
			result, err := client.Delete(t.Context(), "agent", tc.force)
			require.NoError(t, err)
			require.True(t, result.Deleted)
			require.Equal(t, "agent", result.Name)
			if tc.name == "acknowledged" {
				require.Equal(t, "agent.deleted", result.Object)
			}
			require.Equal(t, 1, requests)
		})
	}
}

func TestDeleteRejectsUnexpectedResponses(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, body, message string
		status              int
	}{
		{"explicit false", `{"name":"agent","deleted":false}`, "did not delete", http.StatusOK},
		{"missing flag", `{"name":"agent"}`, "missing deleted", http.StatusOK},
		{"wrong name", `{"name":"other","deleted":true}`, "does not match", http.StatusOK},
		{"invalid JSON", `not-json`, "decode Foundry agent deletion", http.StatusOK},
		{"not found", `{"error":{"code":"NotFound","message":"missing"}}`, "delete Foundry agent", http.StatusNotFound},
		{"forbidden", `{"error":{"code":"Forbidden","message":"no access"}}`, "delete Foundry agent", http.StatusForbidden},
		{"conflict", `{"error":{"code":"Conflict","message":"active sessions"}}`,
			"delete Foundry agent", http.StatusConflict},
		{"server failure", `{"error":{"code":"Internal","message":"failed"}}`,
			"delete Foundry agent", http.StatusInternalServerError},
		{"not a completed delete", `{"status":"accepted"}`, "delete Foundry agent", http.StatusAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
				return response(req, tc.status, tc.body), nil
			})
			result, err := client.Delete(t.Context(), "agent", true)
			require.ErrorContains(t, err, tc.message)
			if tc.name == "explicit false" {
				require.NotNil(t, result)
				require.False(t, result.Deleted)
			}
			if tc.status != http.StatusOK {
				responseErr, ok := errors.AsType[*azcore.ResponseError](err)
				require.True(t, ok)
				require.Equal(t, tc.status, responseErr.StatusCode)
				require.Equal(t, tc.status == http.StatusNotFound, IsNotFound(err))
			}
		})
	}

	require.False(t, IsNotFound(nil))
	require.False(t, IsNotFound(errors.New("not found")))
}

func TestListAndGetPreserveServiceErrors(t *testing.T) {
	t.Parallel()

	client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
		return response(req, http.StatusForbidden, `{"error":{"code":"Forbidden","message":"no access"}}`), nil
	})
	_, err := client.Get(t.Context(), "agent", GetOptions{})
	require.ErrorContains(t, err, "get Foundry agent")
	responseErr, ok := errors.AsType[*azcore.ResponseError](err)
	require.True(t, ok)
	require.Equal(t, http.StatusForbidden, responseErr.StatusCode)

	_, err = client.ListAll(t.Context(), ListOptions{})
	require.ErrorContains(t, err, "list Foundry agents")
	responseErr, ok = errors.AsType[*azcore.ResponseError](err)
	require.True(t, ok)
	require.Equal(t, http.StatusForbidden, responseErr.StatusCode)
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()

	calls := 0
	client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
		calls++
		resp := response(req, http.StatusFound, "")
		resp.Header.Set("Location", "https://untrusted.example/agents/agent")
		return resp, nil
	})
	_, err := client.Get(t.Context(), "agent", GetOptions{})
	require.Error(t, err)
	responseErr, ok := errors.AsType[*azcore.ResponseError](err)
	require.True(t, ok)
	require.Equal(t, http.StatusFound, responseErr.StatusCode)
	require.Equal(t, 1, calls)
}

func TestCallerOptionsAreNotMutated(t *testing.T) {
	t.Parallel()

	calls := 0
	custom := policyFunc(func(req *policy.Request) (*http.Response, error) {
		calls++
		req.Raw().Header.Set("X-Test", "test-value")
		require.Equal(t, "test-value", req.Raw().Header.Get("X-Test"))
		return req.Next()
	})
	transport := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return response(req, http.StatusOK, `{"name":"agent"}`), nil
	})}
	options := &policy.ClientOptions{
		Transport: transport, PerCallPolicies: []policy.Policy{custom},
		Retry: policy.RetryOptions{MaxRetries: -1}, Logging: policy.LogOptions{IncludeBody: true},
	}
	client, err := NewClient(testEndpoint, &testCredential{}, options)
	require.NoError(t, err)
	_, err = client.Get(t.Context(), "agent", GetOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.True(t, options.Logging.IncludeBody)
	require.Len(t, options.PerCallPolicies, 1)
	require.Same(t, transport, options.Transport)
	require.Nil(t, transport.CheckRedirect)
}

type policyFunc func(*policy.Request) (*http.Response, error)

func (f policyFunc) Do(req *policy.Request) (*http.Response, error) {
	return f(req)
}

func TestCallerCancellationIsPreserved(t *testing.T) {
	t.Parallel()

	client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
		return nil, req.Context().Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := client.List(ctx, ListOptions{})
	require.ErrorIs(t, err, context.Canceled)
}

func urlValues(apiVersion string, other ...string) url.Values {
	result := url.Values{"api-version": {apiVersion}}
	for i := 0; i+1 < len(other); i += 2 {
		result[other[i]] = []string{other[i+1]}
	}
	return result
}
