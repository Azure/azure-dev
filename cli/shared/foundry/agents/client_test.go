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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/log"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/stretchr/testify/require"
)

const testEndpoint = "https://account.services.ai.azure.com/api/projects/project"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) Do(req *http.Request) (*http.Response, error) {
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

type trackedBody struct {
	io.Reader
	closer         io.Closer
	closeErr       error
	closes         atomic.Int32
	readAfterClose atomic.Bool
}

func (b *trackedBody) Read(p []byte) (int, error) {
	if b.closes.Load() > 0 {
		b.readAfterClose.Store(true)
	}
	return b.Reader.Read(p)
}

func (b *trackedBody) Close() error {
	b.closes.Add(1)
	if b.closer != nil {
		return b.closer.Close()
	}
	return b.closeErr
}

type closeFunc func() error

func (f closeFunc) Close() error {
	return f()
}

func bodyWithReadError(t *testing.T, prefix string, readErr error) *trackedBody {
	t.Helper()
	reader, writer := io.Pipe()
	require.NoError(t, writer.CloseWithError(readErr))
	return &trackedBody{Reader: io.MultiReader(strings.NewReader(prefix), reader), closer: reader}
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
				require.Equal(t, "/api/projects/project/agents/my-agent-1", req.URL.Path)
				require.Equal(t, urlValues("v1"), req.URL.Query())
				require.Equal(t, "Bearer test-token", req.Header.Get("Authorization"))
				if include {
					require.Equal(t, DigitalWorkerPreviewFeature, req.Header.Get("Foundry-Features"))
				} else {
					require.Empty(t, req.Header.Get("Foundry-Features"))
				}
				return response(req, http.StatusOK, `{
					"id":"agent-id","name":"my-agent-1","kind":"hosted","digital_worker_type":"m365",
					"instance_identity":{"client_id":"instance","principal_id":"instance-principal"},
					"blueprint":{"client_id":"blueprint","principal_id":"blueprint-principal"},
					"blueprint_reference":{"type":"ManagedAgentIdentityBlueprint","blueprint_id":"blueprint-id"},
					"versions":{"latest":{"definition":{"kind":"voice","instructions":"private-data"},
						"digital_worker_type":"m365","instance_identity":{"client_id":"version-instance"},
						"blueprint":{"client_id":"version-blueprint"},
						"blueprint_reference":{"type":"shared","blueprint_id":"version-blueprint-id"}}}
				}`), nil
			})
			agent, err := client.Get(t.Context(), "my-agent-1", GetOptions{IncludeDigitalWorker: include})
			require.NoError(t, err)
			require.Equal(t, 1, requests)
			require.Equal(t, []string{foundryScope}, credential.scopes)
			require.Equal(t, "agent-id", agent.ID)
			require.Equal(t, "my-agent-1", agent.Name)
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

	for _, name := range []string{
		"", ".", "..", "a/b", `a\b`, "a%2fb", "a?b", "a#b", "a b",
		"my_agent", "my.agent", "-agent", "agent-", strings.Repeat("a", 64),
	} {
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

func TestGetAcceptsValidAgentNames(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"a", strings.Repeat("a", 63), "My-Agent-1"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
				return response(req, http.StatusOK, fmt.Sprintf(`{"name":%q}`, name)), nil
			})
			agent, err := client.Get(t.Context(), name, GetOptions{})
			require.NoError(t, err)
			require.Equal(t, name, agent.Name)
		})
	}
}

func TestListSendsOpaqueCursorAndOptions(t *testing.T) {
	t.Parallel()

	client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, "/api/projects/project/agents", req.URL.Path)
		require.Equal(t, urlValues("v1", "kind", KindVoice, "limit", "100", "after", "opaque+/= &cursor"),
			req.URL.Query())
		require.Empty(t, req.Header.Get("Foundry-Features"))
		return response(req, http.StatusOK, `{
			"data":[{"id":"voice-id","name":"voice","versions":{"latest":{"definition":{"kind":"voice"}}}}],
			"first_id":"first","last_id":"opaque+/= &cursor","has_more":true
		}`), nil
	})
	page, err := client.List(t.Context(), ListOptions{Kind: KindVoice, Limit: 100, After: "opaque+/= &cursor"})
	require.NoError(t, err)
	require.Equal(t, "first", page.FirstID)
	require.Equal(t, "opaque+/= &cursor", page.LastID)
	require.True(t, page.HasMore)
	require.Len(t, page.Data, 1)
	require.Equal(t, KindVoice, page.Data[0].EffectiveKind())
	require.Equal(t, "voice-id", page.Data[0].ID)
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
			return response(req, http.StatusOK, `{"data":[{"name":"first","id":"same"},{"name":"second","id":"second-id"}],
				"last_id":"cursor2","has_more":true}`), nil
		case 3:
			require.Equal(t, "cursor2", cursor)
			return response(req, http.StatusOK, `{"data":[{"name":"third","id":"third-id"}],
				"last_id":"cursor3","has_more":false}`), nil
		default:
			t.Fatal("unexpected request")
			return nil, nil
		}
	})

	options := ListOptions{Kind: KindHosted, Limit: 7}
	agents, err := client.ListAll(t.Context(), options)
	require.NoError(t, err)
	require.Equal(t, []string{"first", "second", "third"}, []string{agents[0].Name, agents[1].Name, agents[2].Name})
	require.Equal(t, []string{"same", "second-id", "third-id"}, []string{agents[0].ID, agents[1].ID, agents[2].ID})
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
		{"missing cursor", `{"data":[{"name":"agent","id":"id"}],"has_more":true}`, "missing last_id"},
		{"invalid name", `{"data":[{"name":"../other","id":"id"}],"has_more":false}`, "invalid Foundry agent list response"},
		{"missing id", `{"data":[{"name":"agent"}],"has_more":false}`, "missing id"},
		{"empty id", `{"data":[{"name":"agent","id":""}],"has_more":false}`, "missing id"},
		{"null id", `{"data":[{"name":"agent","id":null}],"has_more":false}`, "missing id"},
		{"blank id", `{"data":[{"name":"agent","id":" \t"}],"has_more":false}`, "missing id"},
		{"invalid JSON", `not-json`, "decode Foundry agent list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
				return response(req, http.StatusOK, tc.body), nil
			})
			page, err := client.List(t.Context(), ListOptions{})
			require.Nil(t, page)
			require.ErrorContains(t, err, tc.message)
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
				body := fmt.Sprintf(`{"data":[{"name":"agent","id":"id"}],"last_id":%q,"has_more":true}`, tc.cursor)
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

	t.Run("missing ID after valid page returns no partial inventory", func(t *testing.T) {
		t.Parallel()
		calls := 0
		client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return response(req, http.StatusOK, `{"data":[{"name":"first","id":"first-id"}],
					"last_id":"next","has_more":true}`), nil
			}
			require.Equal(t, "next", req.URL.Query().Get("after"))
			return response(req, http.StatusOK, `{"data":[{"name":"second"}],"has_more":false}`), nil
		})
		agents, err := client.ListAll(t.Context(), ListOptions{})
		require.Nil(t, agents)
		require.ErrorContains(t, err, "missing id")
		require.Equal(t, 2, calls)
	})

	t.Run("out-of-range limit", func(t *testing.T) {
		t.Parallel()
		client, _ := testClient(t, func(*http.Request) (*http.Response, error) {
			t.Fatal("invalid options must not reach the service")
			return nil, nil
		})
		for _, limit := range []int{-1, 101} {
			_, err := client.List(t.Context(), ListOptions{Limit: limit})
			require.ErrorContains(t, err, "limit must be between 1 and 100, or omitted", "limit %d", limit)
		}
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
		{"name and object omitted", `{"deleted":true}`, http.StatusOK, true},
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
		{"unexpected object", `{"object":"agent.version.deleted","name":"agent","deleted":true}`,
			"deletion response has an unexpected object", http.StatusOK},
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
	require.Equal(t, "Forbidden", responseErr.ErrorCode)
}

func TestServiceErrorsOmitBodiesFromLogsAndPreserveCodes(t *testing.T) {
	var mu sync.Mutex
	var entries []string
	log.SetEvents(log.EventRequest, log.EventResponse, log.EventResponseError)
	log.SetListener(func(event log.Event, message string) {
		mu.Lock()
		defer mu.Unlock()
		entries = append(entries, string(event)+": "+message)
	})
	t.Cleanup(func() {
		log.SetListener(nil)
		log.SetEvents()
	})

	operations := map[string]func(context.Context, *Client) error{
		"get": func(ctx context.Context, c *Client) error {
			_, err := c.Get(ctx, "agent", GetOptions{})
			return err
		},
		"list": func(ctx context.Context, c *Client) error {
			_, err := c.List(ctx, ListOptions{})
			return err
		},
		"delete": func(ctx context.Context, c *Client) error {
			_, err := c.Delete(ctx, "agent", true)
			return err
		},
	}
	for _, tc := range []struct {
		name, header, body, code, operation string
		status                              int
	}{
		{"header takes precedence", "HeaderCode", `{"error":{"code":"BodyCode","message":"private response marker"}}`,
			"HeaderCode", "get", http.StatusForbidden},
		{"nested JSON", "", `{"error":{"code":"NotFound","message":"private response marker"}}`,
			"NotFound", "delete", http.StatusNotFound},
		{"top-level JSON", "", `{"code":"Conflict","message":"private response marker"}`,
			"Conflict", "list", http.StatusConflict},
		{"XML", "", `<Error><Code>XmlCode</Code><Message>private response marker</Message></Error>`,
			"XmlCode", "get", http.StatusBadRequest},
		{"non-JSON", "", "private response marker",
			"", "get", http.StatusBadGateway},
		{"unsafe code", "private response marker", `{"error":{"code":"private response marker"}}`,
			"", "get", http.StatusInternalServerError},
		{"invalid header falls back to body", "private response marker", `{"error":{"code":"Forbidden"}}`,
			"Forbidden", "get", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := NewClient(testEndpoint, &testCredential{}, &policy.ClientOptions{
				Transport: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					resp := response(req, tc.status, tc.body)
					resp.Status = http.StatusText(tc.status)
					resp.Header.Set("X-Ms-Request-Id", "safe-request-id")
					resp.Trailer = http.Header{"X-Test-Trailer": {"private metadata"}}
					if tc.header != "" {
						resp.Header.Set("X-Ms-Error-Code", tc.header)
					}
					return resp, nil
				})},
				Retry:   policy.RetryOptions{MaxRetries: -1},
				Logging: policy.LogOptions{IncludeBody: true},
			})
			require.NoError(t, err)
			err = operations[tc.operation](t.Context(), client)
			require.Error(t, err)
			responseErr, ok := errors.AsType[*azcore.ResponseError](err)
			require.True(t, ok)
			require.Equal(t, tc.status, responseErr.StatusCode)
			require.Equal(t, tc.code, responseErr.ErrorCode)
			require.Equal(t, "safe-request-id", responseErr.RawResponse.Header.Get("X-Ms-Request-Id"))
			require.Nil(t, responseErr.RawResponse.Request)
			require.Nil(t, responseErr.RawResponse.Trailer)
			require.Equal(t, tc.status == http.StatusNotFound, IsNotFound(err))
			body, err := io.ReadAll(responseErr.RawResponse.Body)
			require.NoError(t, err)
			require.Empty(t, body)
			require.NotContains(t, responseErr.Error(), "private response marker")
		})
	}

	t.Run("failed 404 body", func(t *testing.T) {
		readErr := errors.New("error body read failed")
		client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
			resp := response(req, http.StatusNotFound, "")
			resp.Status = http.StatusText(http.StatusNotFound)
			resp.Header.Set("X-Ms-Error-Code", "FailedNotFound")
			resp.Body = bodyWithReadError(t, "private response marker", readErr)
			return resp, nil
		})
		_, err := client.Delete(t.Context(), "agent", true)
		require.ErrorIs(t, err, readErr)
		require.True(t, IsNotFound(err))
		require.NotContains(t, err.Error(), "private response marker")
	})

	mu.Lock()
	defer mu.Unlock()
	output := strings.Join(entries, "\n")
	require.Contains(t, output, "ResponseError:")
	require.Contains(t, output, "RESPONSE 403")
	require.Contains(t, output, "ERROR CODE: HeaderCode")
	require.Contains(t, output, "ERROR CODE: NotFound")
	require.Contains(t, output, "ERROR CODE: FailedNotFound")
	require.NotContains(t, output, "private response marker")
}

func TestServiceErrorPreservesStatusOnBodyReadFailure(t *testing.T) {
	t.Parallel()

	readErr := errors.New("error body read failed")
	reader, writer := io.Pipe()
	require.NoError(t, writer.CloseWithError(readErr))
	resp := response(nil, http.StatusNotFound, "")
	resp.Body = reader
	err := serviceError(t.Context(), resp, nil, nil)
	require.ErrorIs(t, err, readErr)
	require.True(t, IsNotFound(err))
	responseErr, ok := errors.AsType[*azcore.ResponseError](err)
	require.True(t, ok)
	require.Equal(t, http.StatusNotFound, responseErr.StatusCode)
	body, err := io.ReadAll(responseErr.RawResponse.Body)
	require.NoError(t, err)
	require.Empty(t, body)
}

func TestPipelinePreservesServiceStatusOnBodyReadFailure(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		operation func(context.Context, *Client) error
		status    int
		code      string
	}{
		{"get", func(ctx context.Context, c *Client) error {
			_, err := c.Get(ctx, "agent", GetOptions{})
			return err
		}, http.StatusNotFound, "NotFound"},
		{"list", func(ctx context.Context, c *Client) error {
			_, err := c.List(ctx, ListOptions{})
			return err
		}, http.StatusForbidden, "Forbidden"},
		{"delete", func(ctx context.Context, c *Client) error {
			_, err := c.Delete(ctx, "agent", true)
			return err
		}, http.StatusNotFound, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			readErr := errors.New("error body read failed")
			var body *trackedBody
			client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
				resp := response(req, tc.status, "")
				resp.Status = http.StatusText(tc.status)
				resp.Header.Set("X-Ms-Request-Id", "safe-request-id")
				if tc.code != "" {
					resp.Header.Set("X-Ms-Error-Code", tc.code)
				}
				body = bodyWithReadError(t, "private response marker", readErr)
				resp.Body = body
				return resp, nil
			})

			err := tc.operation(t.Context(), client)
			require.Equal(t, int32(1), body.closes.Load())
			require.ErrorIs(t, err, readErr)
			require.ErrorContains(t, err, "read Foundry agent error response")
			require.NotContains(t, err.Error(), "private response marker")
			require.Equal(t, tc.status == http.StatusNotFound, IsNotFound(err))
			responseErr, ok := errors.AsType[*azcore.ResponseError](err)
			require.True(t, ok)
			require.Equal(t, tc.status, responseErr.StatusCode)
			require.Equal(t, tc.code, responseErr.ErrorCode)
			require.Equal(t, "safe-request-id", responseErr.RawResponse.Header.Get("X-Ms-Request-Id"))
			data, err := io.ReadAll(responseErr.RawResponse.Body)
			require.NoError(t, err)
			require.Empty(t, data)
		})
	}
}

func TestPipelineDoesNotTreatSuccessfulBodyReadFailureAsNotFound(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		operation func(context.Context, *Client) error
		status    int
	}{
		{"get", func(ctx context.Context, c *Client) error {
			_, err := c.Get(ctx, "agent", GetOptions{})
			return err
		}, http.StatusOK},
		{"list", func(ctx context.Context, c *Client) error {
			_, err := c.List(ctx, ListOptions{})
			return err
		}, http.StatusOK},
		{"delete", func(ctx context.Context, c *Client) error {
			_, err := c.Delete(ctx, "agent", true)
			return err
		}, http.StatusOK},
		{"delete with no content", func(ctx context.Context, c *Client) error {
			_, err := c.Delete(ctx, "agent", true)
			return err
		}, http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			readErr := errors.New("success body read failed")
			var body *trackedBody
			client, _ := testClient(t, func(req *http.Request) (*http.Response, error) {
				resp := response(req, tc.status, "")
				body = bodyWithReadError(t, "", readErr)
				resp.Body = body
				return resp, nil
			})

			err := tc.operation(t.Context(), client)
			require.Equal(t, int32(1), body.closes.Load())
			require.ErrorIs(t, err, readErr)
			require.False(t, IsNotFound(err))
			_, ok := errors.AsType[*azcore.ResponseError](err)
			require.False(t, ok)
		})
	}
}

func TestPipelinePreservesCapturedResponsePayloads(t *testing.T) {
	t.Parallel()

	for _, source := range []string{"transport", "caller policy"} {
		for _, tc := range []struct {
			name, payload string
			operation     func(context.Context, *Client) error
		}{
			{"get", `{"id":"id","name":"agent"}`, func(ctx context.Context, c *Client) error {
				_, err := c.Get(ctx, "agent", GetOptions{})
				return err
			}},
			{"list", `{"data":[{"id":"id","name":"agent"}],"has_more":false}`, func(ctx context.Context, c *Client) error {
				_, err := c.List(ctx, ListOptions{})
				return err
			}},
			{"delete", `{"name":"agent","deleted":true}`, func(ctx context.Context, c *Client) error {
				_, err := c.Delete(ctx, "agent", true)
				return err
			}},
			{"empty delete", "", func(ctx context.Context, c *Client) error {
				_, err := c.Delete(ctx, "agent", true)
				return err
			}},
		} {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				var body *trackedBody
				makeResponse := func(req *http.Request) *http.Response {
					resp := response(req, http.StatusOK, "")
					body = &trackedBody{Reader: strings.NewReader(tc.payload)}
					resp.Body = body
					return resp
				}
				options := &policy.ClientOptions{
					Transport: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						require.Equal(t, "transport", source)
						return makeResponse(req), nil
					})},
					Retry: policy.RetryOptions{MaxRetries: -1},
				}
				if source == "caller policy" {
					options.PerRetryPolicies = []policy.Policy{policyFunc(func(req *policy.Request) (*http.Response, error) {
						return makeResponse(req.Raw()), nil
					})}
				}
				client, err := NewClient(testEndpoint, &testCredential{}, options)
				require.NoError(t, err)

				var captured *http.Response
				ctx := policy.WithCaptureResponse(t.Context(), &captured)
				require.NoError(t, tc.operation(ctx, client))
				require.NotNil(t, captured)
				for range 2 {
					payload, err := runtime.Payload(captured)
					require.NoError(t, err)
					require.Equal(t, tc.payload, string(payload))
				}
				require.Equal(t, int32(1), body.closes.Load())
			})
		}
	}
}

func TestPipelineNormalizesNilBodyBeforeRetryTimeout(t *testing.T) {
	t.Parallel()

	for _, source := range []string{"transport", "caller policy"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			makeResponse := func(req *http.Request) *http.Response {
				return &http.Response{
					StatusCode: http.StatusNoContent,
					Status:     "204 No Content",
					Header:     http.Header{},
					Request:    req,
				}
			}
			options := &policy.ClientOptions{
				Retry: policy.RetryOptions{
					MaxRetries: -1,
					TryTimeout: time.Second,
				},
			}
			if source == "transport" {
				options.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
					return makeResponse(req), nil
				})
			} else {
				options.Transport = transportFunc(func(*http.Request) (*http.Response, error) {
					t.Fatal("caller policy must not reach the transport")
					return nil, nil
				})
				options.PerRetryPolicies = []policy.Policy{policyFunc(
					func(req *policy.Request) (*http.Response, error) {
						return makeResponse(req.Raw()), nil
					},
				)}
			}
			client, err := NewClient(testEndpoint, &testCredential{}, options)
			require.NoError(t, err)

			var captured *http.Response
			ctx := policy.WithCaptureResponse(t.Context(), &captured)
			result, err := client.Delete(ctx, "agent", true)
			require.NoError(t, err)
			require.True(t, result.Deleted)
			require.NotNil(t, captured)
			require.NotNil(t, captured.Body)
			payload, err := runtime.Payload(captured)
			require.NoError(t, err)
			require.Empty(t, payload)
		})
	}
}

func TestPipelineLeavesSDKCachedBodyIntactForCallerPolicy(t *testing.T) {
	t.Parallel()

	const payload = `{"id":"id","name":"agent"}`
	observed := false
	client, err := NewClient(testEndpoint, &testCredential{}, &policy.ClientOptions{
		Transport: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return response(req, http.StatusOK, payload), nil
		})},
		PerCallPolicies: []policy.Policy{policyFunc(func(req *policy.Request) (*http.Response, error) {
			resp, err := req.Next()
			require.NoError(t, err)
			data, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, payload, string(data))
			data, err = runtime.Payload(resp)
			require.NoError(t, err)
			require.Equal(t, payload, string(data))
			observed = true
			return resp, nil
		})},
		Retry: policy.RetryOptions{MaxRetries: -1},
	})
	require.NoError(t, err)

	_, err = client.Get(t.Context(), "agent", GetOptions{})
	require.NoError(t, err)
	require.True(t, observed)
}

func TestPipelineClosesSyntheticServiceErrorOnce(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, code string }{
		{"missing header", ""},
		{"header", "NotFound"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := &trackedBody{Reader: strings.NewReader(`{"error":{"code":"NotFound"}}`)}
			client, err := NewClient(testEndpoint, &testCredential{}, &policy.ClientOptions{
				Transport: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					t.Fatal("caller policy must not reach the transport")
					return nil, nil
				})},
				PerRetryPolicies: []policy.Policy{policyFunc(func(req *policy.Request) (*http.Response, error) {
					resp := response(req.Raw(), http.StatusNotFound, "")
					resp.Header.Set("X-Ms-Error-Code", tc.code)
					resp.Body = body
					return resp, nil
				})},
				Retry: policy.RetryOptions{MaxRetries: -1},
			})
			require.NoError(t, err)

			_, err = client.Get(t.Context(), "agent", GetOptions{})
			require.True(t, IsNotFound(err))
			responseErr, ok := errors.AsType[*azcore.ResponseError](err)
			require.True(t, ok)
			require.Equal(t, "NotFound", responseErr.ErrorCode)
			require.Equal(t, int32(1), body.closes.Load())
		})
	}
}

func TestPipelineDoesNotReuseFailedResponseAfterRetry(t *testing.T) {
	t.Parallel()

	for _, shortCircuit := range []bool{false, true} {
		t.Run(fmt.Sprint(shortCircuit), func(t *testing.T) {
			t.Parallel()
			readErr := errors.New("error body read failed")
			transportErr := errors.New("transport failed")
			calls, attempts := 0, 0
			var body *trackedBody
			client, err := NewClient(testEndpoint, &testCredential{}, &policy.ClientOptions{
				Transport: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						resp := response(req, http.StatusNotFound, "")
						body = bodyWithReadError(t, "", readErr)
						resp.Body = body
						return resp, nil
					}
					return nil, transportErr
				})},
				PerRetryPolicies: []policy.Policy{policyFunc(func(req *policy.Request) (*http.Response, error) {
					attempts++
					if shortCircuit && attempts > 1 {
						return nil, transportErr
					}
					return req.Next()
				})},
				Retry: policy.RetryOptions{
					MaxRetries:    1,
					RetryDelay:    time.Millisecond,
					MaxRetryDelay: time.Millisecond,
				},
			})
			require.NoError(t, err)

			_, err = client.Delete(t.Context(), "agent", true)
			require.Equal(t, int32(1), body.closes.Load())
			require.False(t, body.readAfterClose.Load())
			require.ErrorIs(t, err, transportErr)
			require.NotErrorIs(t, err, readErr)
			require.False(t, IsNotFound(err))
			_, ok := errors.AsType[*azcore.ResponseError](err)
			require.False(t, ok)
			require.Equal(t, 2, attempts)
			if shortCircuit {
				require.Equal(t, 1, calls)
			} else {
				require.Equal(t, 2, calls)
			}
		})
	}
}

func TestPipelineCapturesResponseDiscardedByCallerPolicy(t *testing.T) {
	t.Parallel()

	for _, scope := range []string{"per retry", "per call"} {
		for _, readFails := range []bool{false, true} {
			t.Run(scope+"/"+fmt.Sprint(readFails), func(t *testing.T) {
				t.Parallel()
				readErr := errors.New("error body read failed")
				policyErr := errors.New("caller policy failed")
				body := &trackedBody{Reader: strings.NewReader(`{"code":"NotFound"}`)}
				if readFails {
					body = bodyWithReadError(t, "", readErr)
				}
				caller := policyFunc(func(req *policy.Request) (*http.Response, error) {
					_, err := req.Next()
					if err == nil {
						err = policyErr
					}
					return nil, err
				})
				options := &policy.ClientOptions{
					Transport: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						resp := response(req, http.StatusNotFound, "")
						resp.Body = body
						return resp, nil
					})},
					Retry: policy.RetryOptions{MaxRetries: -1},
				}
				if scope == "per call" {
					options.PerCallPolicies = []policy.Policy{caller}
				} else {
					options.PerRetryPolicies = []policy.Policy{caller}
				}
				client, err := NewClient(testEndpoint, &testCredential{}, options)
				require.NoError(t, err)

				_, err = client.Delete(t.Context(), "agent", true)
				require.True(t, IsNotFound(err))
				responseErr, ok := errors.AsType[*azcore.ResponseError](err)
				require.True(t, ok)
				if readFails {
					require.ErrorIs(t, err, readErr)
					require.Empty(t, responseErr.ErrorCode)
				} else {
					require.ErrorIs(t, err, policyErr)
					require.Equal(t, "NotFound", responseErr.ErrorCode)
				}
				require.Equal(t, int32(1), body.closes.Load())
				require.False(t, body.readAfterClose.Load())
			})
		}
	}
}

func TestPipelinePreservesResponseReturnedByCallerPolicy(t *testing.T) {
	t.Parallel()

	policyErr := errors.New("caller policy failed")
	for _, scope := range []string{"per retry", "per call"} {
		for _, tc := range []struct {
			name      string
			status    int
			readFails bool
			policyErr error
		}{
			{"404", http.StatusNotFound, false, policyErr},
			{"404 read failure", http.StatusNotFound, true, policyErr},
			{"404 with policy cancellation", http.StatusNotFound, false, context.Canceled},
			{"404 with policy deadline", http.StatusNotFound, false, context.DeadlineExceeded},
			{"200", http.StatusOK, false, policyErr},
		} {
			t.Run(scope+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				readErr := errors.New("error body read failed")
				const payload = `{"error":{"code":"NotFound","message":"private response marker"}}`
				body := &trackedBody{Reader: strings.NewReader(payload)}
				if tc.readFails {
					body = bodyWithReadError(t, payload, readErr)
				}
				caller := policyFunc(func(req *policy.Request) (*http.Response, error) {
					require.NoError(t, req.Raw().Context().Err())
					resp := response(req.Raw(), tc.status, "")
					resp.Body = body
					return resp, tc.policyErr
				})
				options := &policy.ClientOptions{
					Transport: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
						t.Fatal("caller policy must not reach the transport")
						return nil, nil
					})},
					Retry: policy.RetryOptions{MaxRetries: -1},
				}
				if scope == "per call" {
					options.PerCallPolicies = []policy.Policy{caller}
				} else {
					options.PerRetryPolicies = []policy.Policy{caller}
				}
				client, err := NewClient(testEndpoint, &testCredential{}, options)
				require.NoError(t, err)

				_, err = client.Delete(t.Context(), "agent", true)
				require.Equal(t, int32(1), body.closes.Load())
				require.False(t, body.readAfterClose.Load())
				require.ErrorIs(t, err, tc.policyErr)
				require.Equal(t, tc.status == http.StatusNotFound, IsNotFound(err))
				require.NotContains(t, err.Error(), "private response marker")
				if tc.readFails {
					require.ErrorIs(t, err, readErr)
					require.ErrorContains(t, err, "read Foundry agent error response")
				} else {
					require.NotContains(t, err.Error(), "read Foundry agent error response")
				}
				responseErr, ok := errors.AsType[*azcore.ResponseError](err)
				require.Equal(t, tc.status == http.StatusNotFound, ok)
				if ok {
					require.Equal(t, tc.status, responseErr.StatusCode)
					if tc.readFails {
						require.Empty(t, responseErr.ErrorCode)
					} else {
						require.Equal(t, "NotFound", responseErr.ErrorCode)
					}
				}
			})
		}
	}
}

func TestPipelinePreservesPerCallCachedBodyOnError(t *testing.T) {
	t.Parallel()

	const payload = `{"code":"NotFound"}`
	for _, source := range []string{"downstream", "caller cache"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			policyErr := errors.New("caller policy failed")
			body := &trackedBody{Reader: strings.NewReader(payload)}
			var observed *http.Response
			calls := 0
			client, err := NewClient(testEndpoint, &testCredential{}, &policy.ClientOptions{
				Transport: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					require.Equal(t, "downstream", source)
					resp := response(req, http.StatusNotFound, "")
					resp.Header.Set("X-Ms-Error-Code", "NotFound")
					resp.Body = body
					return resp, nil
				})},
				PerCallPolicies: []policy.Policy{policyFunc(func(req *policy.Request) (*http.Response, error) {
					var resp *http.Response
					if source == "downstream" {
						var err error
						resp, err = req.Next()
						require.NoError(t, err)
					} else {
						resp = response(req.Raw(), http.StatusNotFound, "")
						resp.Header.Set("X-Ms-Error-Code", "NotFound")
						resp.Body = body
						data, err := runtime.Payload(resp)
						require.NoError(t, err)
						require.Equal(t, payload, string(data))
					}
					observed = resp
					data, err := io.ReadAll(resp.Body)
					require.NoError(t, err)
					require.Equal(t, payload, string(data))
					return resp, policyErr
				})},
				Retry: policy.RetryOptions{MaxRetries: -1},
			})
			require.NoError(t, err)

			_, err = client.Delete(t.Context(), "agent", true)
			require.ErrorIs(t, err, policyErr)
			require.True(t, IsNotFound(err))
			require.NotNil(t, observed)
			for range 2 {
				data, err := runtime.Payload(observed)
				require.NoError(t, err)
				require.Equal(t, payload, string(data))
			}
			require.Equal(t, int32(1), body.closes.Load())
			if source == "downstream" {
				require.Equal(t, 1, calls)
			} else {
				require.Zero(t, calls)
			}
		})
	}
}

func TestPipelinePrefersCallerResponseError(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, scope     string
		returnsResponse bool
		wrap            bool
	}{
		{"per call without response", "per call", false, false},
		{"per call with response", "per call", true, false},
		{"per retry without response", "per retry", false, false},
		{"per retry with response", "per retry", true, false},
		{"wrapped per call", "per call", false, true},
		{"wrapped per retry", "per retry", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := &trackedBody{
				Reader: strings.NewReader(`{"error":{"code":"NotFound"}}`),
			}
			typedErr := &azcore.ResponseError{
				ErrorCode:  "Forbidden",
				StatusCode: http.StatusForbidden,
				RawResponse: &http.Response{
					StatusCode: http.StatusForbidden,
					Status:     "403 Forbidden",
					Header:     http.Header{},
					Body:       http.NoBody,
				},
			}
			caller := policyFunc(func(req *policy.Request) (*http.Response, error) {
				resp, err := req.Next()
				require.NoError(t, err)
				require.Equal(t, http.StatusNotFound, resp.StatusCode)
				var policyErr error = typedErr
				if tc.wrap {
					policyErr = fmt.Errorf("caller policy: %w", policyErr)
				}
				if tc.returnsResponse {
					return resp, policyErr
				}
				return nil, policyErr
			})
			options := &policy.ClientOptions{
				Transport: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					resp := response(req, http.StatusNotFound, "")
					resp.Header.Set("X-Ms-Error-Code", "NotFound")
					resp.Body = body
					return resp, nil
				})},
				Retry: policy.RetryOptions{MaxRetries: -1},
			}
			if tc.scope == "per call" {
				options.PerCallPolicies = []policy.Policy{caller}
			} else {
				options.PerRetryPolicies = []policy.Policy{caller}
			}
			client, err := NewClient(testEndpoint, &testCredential{}, options)
			require.NoError(t, err)

			_, err = client.Delete(t.Context(), "agent", true)
			require.ErrorIs(t, err, typedErr)
			require.False(t, IsNotFound(err))
			responseErr, ok := errors.AsType[*azcore.ResponseError](err)
			require.True(t, ok)
			require.Same(t, typedErr, responseErr)
			require.Equal(t, http.StatusForbidden, responseErr.StatusCode)
			require.Equal(t, int32(1), body.closes.Load())
		})
	}
}

func TestPipelineRedactsCallerResponseErrorsBeforeSDKLogging(t *testing.T) {
	var mu sync.Mutex
	var entries []string
	log.SetEvents(log.EventResponse, log.EventRetryPolicy)
	log.SetListener(func(event log.Event, message string) {
		mu.Lock()
		defer mu.Unlock()
		entries = append(entries, string(event)+": "+message)
	})
	t.Cleanup(func() {
		log.SetListener(nil)
		log.SetEvents()
	})

	for _, scope := range []string{"transport", "per retry", "per call"} {
		for _, wrapped := range []bool{false, true} {
			t.Run(scope+"/"+fmt.Sprint(wrapped), func(t *testing.T) {
				const marker = "private caller response marker"
				req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, testEndpoint, nil)
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer test-token")
				raw := response(req, http.StatusForbidden, marker)
				raw.Header.Set("X-Ms-Request-Id", "safe-request-id")
				raw.Trailer = http.Header{"X-Test-Trailer": {"private metadata"}}
				typed := &azcore.ResponseError{
					StatusCode:  http.StatusForbidden,
					ErrorCode:   "Forbidden",
					RawResponse: raw,
				}
				var callerErr error = typed
				if wrapped {
					callerErr = fmt.Errorf("caller policy: %w", callerErr)
				}
				caller := policyFunc(func(req *policy.Request) (*http.Response, error) {
					resp, err := req.Next()
					require.NoError(t, err)
					require.Equal(t, http.StatusNotFound, resp.StatusCode)
					return resp, callerErr
				})
				options := &policy.ClientOptions{
					Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
						if scope == "transport" {
							return nil, callerErr
						}
						return response(req, http.StatusNotFound, ""), nil
					}),
					Retry: policy.RetryOptions{MaxRetries: -1},
				}
				switch scope {
				case "per call":
					options.PerCallPolicies = []policy.Policy{caller}
				case "per retry":
					options.PerRetryPolicies = []policy.Policy{caller}
				}
				client, err := NewClient(testEndpoint, &testCredential{}, options)
				require.NoError(t, err)

				_, err = client.Delete(t.Context(), "agent", true)
				require.ErrorIs(t, err, typed)
				require.False(t, IsNotFound(err))
				require.NotContains(t, err.Error(), marker)
				if wrapped {
					require.ErrorContains(t, err, "caller policy:")
				}
				safe, ok := errors.AsType[*azcore.ResponseError](err)
				require.True(t, ok)
				require.Equal(t, http.StatusForbidden, safe.StatusCode)
				require.Equal(t, "Forbidden", safe.ErrorCode)
				require.Equal(t, "safe-request-id", safe.RawResponse.Header.Get("X-Ms-Request-Id"))
				require.Nil(t, safe.RawResponse.Request)
				require.Nil(t, safe.RawResponse.Trailer)
				payload, err := runtime.Payload(safe.RawResponse)
				require.NoError(t, err)
				require.Empty(t, payload)
				require.Same(t, raw, typed.RawResponse)
				require.Same(t, req, raw.Request)
				require.Equal(t, "private metadata", raw.Trailer.Get("X-Test-Trailer"))
			})
		}
	}

	mu.Lock()
	defer mu.Unlock()
	output := strings.Join(entries, "\n")
	require.Contains(t, output, string(log.EventRetryPolicy)+":")
	require.Contains(t, output, string(log.EventResponse)+":")
	require.Contains(t, output, "Forbidden")
	require.NotContains(t, output, "private caller response marker")
}

func TestSanitizePolicyErrorRedactsBodylessResponse(t *testing.T) {
	t.Parallel()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, testEndpoint, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer test-token")
	for _, tc := range []struct {
		name    string
		request *http.Request
		trailer http.Header
	}{
		{"request", req, nil},
		{"trailer", nil, http.Header{"X-Test-Trailer": {"private metadata"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			original := &azcore.ResponseError{
				StatusCode: http.StatusForbidden,
				RawResponse: &http.Response{
					StatusCode: http.StatusForbidden,
					Request:    tc.request,
					Trailer:    tc.trailer,
					Body:       http.NoBody,
				},
			}
			safe, changed := sanitizePolicyError(original)
			require.True(t, changed)
			require.ErrorIs(t, safe, original)
			responseErr, ok := errors.AsType[*azcore.ResponseError](safe)
			require.True(t, ok)
			require.Nil(t, responseErr.RawResponse.Request)
			require.Nil(t, responseErr.RawResponse.Trailer)
		})
	}
}

type nonRetriableTestError struct{ error }

func (e nonRetriableTestError) Error() string { return e.error.Error() }
func (e nonRetriableTestError) Unwrap() error { return e.error }
func (nonRetriableTestError) NonRetriable()   {}

func TestSanitizePolicyErrorPreservesErrorChains(t *testing.T) {
	t.Parallel()

	const marker = "private caller response marker"
	typed := &azcore.ResponseError{
		StatusCode:  http.StatusForbidden,
		RawResponse: response(nil, http.StatusForbidden, marker),
	}
	other := errors.New("another error")
	original := errors.Join(nonRetriableTestError{typed}, other)
	safe, changed := sanitizePolicyError(original)
	require.True(t, changed)
	require.ErrorIs(t, safe, original)
	require.ErrorIs(t, safe, typed)
	require.ErrorIs(t, safe, other)
	require.NotContains(t, safe.Error(), marker)
	require.Contains(t, safe.Error(), "another error")
	_, ok := errors.AsType[interface {
		error
		NonRetriable()
	}](safe)
	require.True(t, ok)
	responseErr, ok := errors.AsType[*azcore.ResponseError](safe)
	require.True(t, ok)
	require.NotSame(t, typed, responseErr)
	require.Equal(t, http.StatusForbidden, responseErr.StatusCode)
	again, changed := sanitizePolicyError(safe)
	require.False(t, changed)
	require.Same(t, safe, again)
}

func TestPipelineClosesCallerBodyOnceOnRetryCancellation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		replace   bool
		status    int
		policyErr bool
	}{
		{"short circuit", false, http.StatusNotFound, true},
		{"replace body", true, http.StatusNotFound, true},
		{"short circuit retry status", false, http.StatusInternalServerError, false},
		{"replace retry status body", true, http.StatusInternalServerError, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			body := &trackedBody{
				Reader: strings.NewReader("error payload"),
				closer: closeFunc(func() error {
					cancel()
					return nil
				}),
			}
			attempts := 0
			policyErr := errors.New("caller policy failed")
			client, err := NewClient(testEndpoint, &testCredential{}, &policy.ClientOptions{
				Transport: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					require.True(t, tc.replace)
					return response(req, tc.status, `{"code":"NotFound"}`), nil
				})},
				PerRetryPolicies: []policy.Policy{policyFunc(func(req *policy.Request) (*http.Response, error) {
					attempts++
					resp := response(req.Raw(), tc.status, "")
					if tc.replace {
						var err error
						resp, err = req.Next()
						require.NoError(t, err)
					}
					resp.Body = body
					if tc.policyErr {
						return resp, policyErr
					}
					return resp, nil
				})},
				Retry: policy.RetryOptions{MaxRetries: 1, RetryDelay: time.Second, TryTimeout: time.Second},
			})
			require.NoError(t, err)

			_, err = client.Delete(ctx, "agent", true)
			require.ErrorIs(t, err, context.Canceled)
			require.NotContains(t, err.Error(), "read Foundry agent error response")
			require.Equal(t, tc.status == http.StatusNotFound, IsNotFound(err))
			require.Equal(t, 1, attempts)
			require.Equal(t, int32(1), body.closes.Load())
			require.False(t, body.readAfterClose.Load())
		})
	}
}

func TestPipelinePreservesCallerBodyStateOnChildContextCancellation(t *testing.T) {
	t.Parallel()

	for _, source := range []string{"short circuit", "replace body"} {
		for _, status := range []int{http.StatusNotFound, http.StatusServiceUnavailable} {
			t.Run(source+"/"+fmt.Sprint(status), func(t *testing.T) {
				t.Parallel()
				type childContextKey struct{}
				parent := context.WithValue(t.Context(), childContextKey{}, "child")
				ctx, cancel := context.WithCancel(parent)
				defer cancel()
				body := &trackedBody{
					Reader: strings.NewReader("private response marker"),
					closer: closeFunc(func() error {
						cancel()
						return nil
					}),
				}
				attempts := 0
				client, err := NewClient(testEndpoint, &testCredential{}, &policy.ClientOptions{
					Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
						require.Equal(t, "replace body", source)
						return response(req, status, `{"code":"NotFound"}`), nil
					}),
					PerCallPolicies: []policy.Policy{policyFunc(func(req *policy.Request) (*http.Response, error) {
						return req.WithContext(ctx).Next()
					})},
					PerRetryPolicies: []policy.Policy{policyFunc(func(req *policy.Request) (*http.Response, error) {
						attempts++
						require.Equal(t, "child", req.Raw().Context().Value(childContextKey{}))
						var resp *http.Response
						if source == "replace body" {
							var err error
							resp, err = req.Next()
							require.NoError(t, err)
						} else {
							resp = response(req.Raw(), status, "")
						}
						if source == "replace body" && status == http.StatusNotFound {
							resp.Header.Set("X-Ms-Error-Code", "NotFound")
						}
						resp.Body = body
						return resp, nil
					})},
					Retry: policy.RetryOptions{
						MaxRetries: 1, RetryDelay: time.Second, TryTimeout: time.Second,
						ShouldRetry: func(resp *http.Response, err error) bool {
							require.NoError(t, err)
							return resp != nil && resp.StatusCode == status
						},
					},
				})
				require.NoError(t, err)

				_, err = client.Delete(t.Context(), "agent", true)
				require.NoError(t, t.Context().Err())
				require.ErrorIs(t, err, context.Canceled)
				require.NotContains(t, err.Error(), "read Foundry agent error response")
				require.NotContains(t, err.Error(), "private response marker")
				require.Equal(t, status == http.StatusNotFound, IsNotFound(err))
				responseErr, ok := errors.AsType[*azcore.ResponseError](err)
				require.True(t, ok)
				require.Equal(t, status, responseErr.StatusCode)
				if source == "replace body" && status == http.StatusNotFound {
					require.Equal(t, "NotFound", responseErr.ErrorCode)
				} else {
					require.Empty(t, responseErr.ErrorCode)
				}
				require.Equal(t, 1, attempts)
				require.Equal(t, int32(1), body.closes.Load())
				require.False(t, body.readAfterClose.Load())
			})
		}
	}
}

func TestPipelinePreservesCachedBodyWhenCallerPolicyReturnsError(t *testing.T) {
	t.Parallel()

	const payload = `{"code":"NotFound"}`
	for _, source := range []string{"downstream", "replace body", "new response", "short circuit"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			policyErr := errors.New("caller policy failed")
			var observed *http.Response
			body := &trackedBody{Reader: strings.NewReader(payload)}
			client, err := NewClient(testEndpoint, &testCredential{}, &policy.ClientOptions{
				Transport: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					require.NotEqual(t, "short circuit", source)
					return response(req, http.StatusNotFound, payload), nil
				})},
				PerRetryPolicies: []policy.Policy{policyFunc(func(req *policy.Request) (*http.Response, error) {
					var resp *http.Response
					if source != "short circuit" {
						var err error
						resp, err = req.Next()
						require.NoError(t, err)
					}
					if source == "new response" || source == "short circuit" {
						resp = response(req.Raw(), http.StatusNotFound, "")
					}
					if source != "downstream" {
						resp.Body = body
						data, err := runtime.Payload(resp)
						require.NoError(t, err)
						require.Equal(t, payload, string(data))
					}
					data, err := io.ReadAll(resp.Body)
					require.NoError(t, err)
					require.Equal(t, payload, string(data))
					return resp, policyErr
				})},
				Retry: policy.RetryOptions{
					MaxRetries: -1,
					ShouldRetry: func(resp *http.Response, err error) bool {
						require.ErrorIs(t, err, policyErr)
						data, err := runtime.Payload(resp)
						require.NoError(t, err)
						require.Equal(t, payload, string(data))
						observed = resp
						return false
					},
				},
			})
			require.NoError(t, err)

			_, err = client.Delete(t.Context(), "agent", true)
			require.ErrorIs(t, err, policyErr)
			require.NotContains(t, err.Error(), "read Foundry agent error response")
			responseErr, ok := errors.AsType[*azcore.ResponseError](err)
			require.True(t, ok)
			require.Equal(t, "NotFound", responseErr.ErrorCode)
			require.NotNil(t, observed)
			for range 2 {
				data, err := runtime.Payload(observed)
				require.NoError(t, err)
				require.Equal(t, payload, string(data))
			}
			if source != "downstream" {
				require.Equal(t, int32(1), body.closes.Load())
			}
		})
	}
}

func TestTrackResponseBodyPreservesWriterAndCloseError(t *testing.T) {
	t.Parallel()

	closeErr := errors.New("close failed")
	raw := &trackedBody{Reader: strings.NewReader(""), closeErr: closeErr}
	var output strings.Builder
	resp := &http.Response{Body: struct {
		io.ReadCloser
		io.Writer
	}{raw, &output}}
	trackResponseBody(resp)
	trackResponseBody(resp)

	writer, ok := resp.Body.(io.Writer)
	require.True(t, ok)
	_, err := writer.Write([]byte("data"))
	require.NoError(t, err)
	require.Equal(t, "data", output.String())
	require.ErrorIs(t, resp.Body.Close(), closeErr)
	require.ErrorIs(t, resp.Body.Close(), closeErr)
	require.Equal(t, int32(1), raw.closes.Load())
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
