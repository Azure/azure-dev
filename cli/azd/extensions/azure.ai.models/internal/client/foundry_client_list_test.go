// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"

	"azure.ai.models/pkg/models"
)

func newTestFoundryClient(t *testing.T, server *httptest.Server) *FoundryClient {
	t.Helper()
	c, err := NewFoundryClient(server.URL+"/api/projects/example-project", &azfake.TokenCredential{})
	if err != nil {
		t.Fatalf("NewFoundryClient() error = %v", err)
	}
	// Keep the client's redirect policy; only borrow the test server's TLS transport.
	c.httpClient.Transport = server.Client().Transport
	return c
}

func TestListModelsFollowsAllPages(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Errorf("request to %s has no Authorization header", r.URL)
		}
		var resp models.ListModelsResponse
		switch r.URL.Query().Get("page") {
		case "":
			resp = models.ListModelsResponse{
				Value:    []models.CustomModel{{Name: "my-model", Version: "1"}},
				NextLink: server.URL + "/api/projects/example-project/models?api-version=x&page=2",
			}
		case "2":
			// A relative continuation link is resolved against the project endpoint.
			resp = models.ListModelsResponse{
				Value:    []models.CustomModel{{Name: "other-model", Version: "1"}},
				NextLink: "models?api-version=x&page=3",
			}
		case "3":
			resp = models.ListModelsResponse{Value: []models.CustomModel{{Name: "my-model", Version: "7"}}}
		default:
			t.Errorf("unexpected page request %s", r.URL)
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	got, err := newTestFoundryClient(t, server).ListModels(t.Context())
	if err != nil {
		t.Fatalf("ListModels() error = %v", err)
	}
	if len(got.Value) != 3 || got.Value[2].Version != "7" {
		t.Errorf("ListModels() = %+v, want models from all three pages", got.Value)
	}
	if got.NextLink != "" {
		t.Errorf("NextLink = %q, want empty after following all pages", got.NextLink)
	}
}

func TestListModelsRejectsForeignContinuationHost(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(models.ListModelsResponse{
			Value:    []models.CustomModel{{Name: "m", Version: "1"}},
			NextLink: "https://attacker.example.com/models?page=2",
		})
	}))
	defer server.Close()

	_, err := newTestFoundryClient(t, server).ListModels(t.Context())
	if err == nil || !strings.Contains(err.Error(), "different host") {
		t.Fatalf("ListModels() error = %v, want a different host error", err)
	}
}

func TestListModelsStopsOnRepeatedContinuation(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(models.ListModelsResponse{
			NextLink: fmt.Sprintf("%s/api/projects/example-project/models?page=loop", server.URL),
		})
	}))
	defer server.Close()

	if _, err := newTestFoundryClient(t, server).ListModels(t.Context()); err == nil {
		t.Fatal("ListModels() should stop on a repeated continuation link")
	}
}

func TestListModelsContinuationErrorsDoNotDiscloseQuery(t *testing.T) {
	const secret = "sig=super-secret-token"
	cases := map[string]string{
		"malformed link":    "https://%zz/models?" + secret,
		"failed connection": "/api/projects/example-project/models?page=2&" + secret,
	}
	for name, link := range cases {
		t.Run(name, func(t *testing.T) {
			var server *httptest.Server
			server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "2" {
					// Drop the connection so the client returns a *url.Error carrying the request URL.
					hj, ok := w.(http.Hijacker)
					if !ok {
						t.Error("server does not support hijacking")
						return
					}
					conn, _, _ := hj.Hijack()
					_ = conn.Close()
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{}, "nextLink": link})
			}))
			defer server.Close()

			_, err := newTestFoundryClient(t, server).ListModels(t.Context())
			if err == nil {
				t.Fatal("ListModels() error = nil, want an error")
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error discloses the continuation query: %v", err)
			}
		})
	}
}

func TestListModelsMalformedRedirectDoesNotDiscloseQuery(t *testing.T) {
	const secret = "sig=super-secret-token"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/%zz?"+secret)
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()

	_, err := newTestFoundryClient(t, server).ListModels(t.Context())
	if err == nil {
		t.Fatal("ListModels() error = nil, want an error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error discloses the redirect query: %v", err)
	}
}

func TestRedactURLErrorKeepsCauseAndHidesQuery(t *testing.T) {
	const secret = "sig=super-secret-token"
	raw := "https://example.services.ai.azure.com/api/projects/p/models?" + secret
	cases := []struct {
		name  string
		cause error
		want  string
	}{
		{name: "canceled", cause: context.Canceled, want: "request canceled"},
		{name: "dns", cause: &net.DNSError{Err: "no such host " + secret, Name: "example.invalid"},
			want: "DNS lookup failed for example.invalid"},
		{name: "connection", cause: &net.OpError{Op: "dial", Err: errors.New("refused " + secret)},
			want: "network error during dial"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			err := redactURLError(&url.Error{Op: "Get", URL: raw, Err: tt.cause})
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error discloses the query: %v", err)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want it to contain %q", err, tt.want)
			}
			if !errors.Is(err, tt.cause) {
				t.Errorf("errors.Is(err, cause) = false for %v", err)
			}
		})
	}
}

func TestListModelsQueryOnlyNextLinkStaysOnModels(t *testing.T) {
	var paths []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path+"?"+r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("skip") == "" {
			_, _ = w.Write([]byte(`{"value":[{"name":"a"}],"nextLink":"?api-version=v&skip=1"}`))
			return
		}
		_, _ = w.Write([]byte(`{"value":[{"name":"b"}]}`))
	}))
	defer server.Close()

	got, err := newTestFoundryClient(t, server).ListModels(t.Context())
	if err != nil {
		t.Fatalf("ListModels() error = %v", err)
	}
	if len(got.Value) != 2 {
		t.Fatalf("ListModels() returned %d models, want 2", len(got.Value))
	}
	if len(paths) != 2 || !strings.HasSuffix(strings.SplitN(paths[1], "?", 2)[0], "/models") {
		t.Errorf("second request went to %v, want the models resource", paths)
	}
}

func TestListModelsEmptyIsNotNull(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"value":[]}`))
	}))
	defer server.Close()

	got, err := newTestFoundryClient(t, server).ListModels(t.Context())
	if err != nil {
		t.Fatalf("ListModels() error = %v", err)
	}
	b, _ := json.Marshal(got)
	if !strings.Contains(string(b), `"value":[]`) {
		t.Errorf("empty list serialized as %s, want value []", b)
	}
}

func TestListModelsDoesNotFollowRedirectToHTTP(t *testing.T) {
	plainHits := 0
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits++
		if r.Header.Get("Authorization") != "" {
			t.Error("bearer token sent over plain HTTP")
		}
		_, _ = w.Write([]byte(`{"value":[]}`))
	}))
	defer plain.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/models", http.StatusFound)
	}))
	defer server.Close()

	if _, err := newTestFoundryClient(t, server).ListModels(t.Context()); err == nil {
		t.Fatal("ListModels() error = nil, want the redirect to be refused")
	}
	if plainHits != 0 {
		t.Errorf("plain HTTP server received %d requests, want 0", plainHits)
	}
}

func TestSameHostHTTPSRedirect(t *testing.T) {
	origin, _ := http.NewRequest(http.MethodGet, "https://example.services.ai.azure.com/a", nil)
	for _, tt := range []struct {
		target string
		ok     bool
	}{
		{"https://example.services.ai.azure.com/b", true},
		{"http://example.services.ai.azure.com/b", false},
		{"https://attacker.example/b", false},
	} {
		next, _ := http.NewRequest(http.MethodGet, tt.target, nil)
		if err := sameHostHTTPSRedirect(next, []*http.Request{origin}); (err == nil) != tt.ok {
			t.Errorf("sameHostHTTPSRedirect(%s) error = %v, want ok %v", tt.target, err, tt.ok)
		}
	}
}

func TestGetModelMalformedRedirectDoesNotDiscloseQuery(t *testing.T) {
	const secret = "sig=super-secret-token"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/%zz?"+secret)
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()

	_, err := newTestFoundryClient(t, server).GetModel(t.Context(), "m", "1")
	if err == nil {
		t.Fatal("GetModel() error = nil, want an error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error discloses the redirect query: %v", err)
	}
}

func TestListModelsErrorBodyDoesNotEchoContinuationQuery(t *testing.T) {
	const secret = "sig=super-secret-token"
	for _, body := range []string{
		`{"error":{"code":"Forbidden","message":"denied for %s"}}`,
		`proxy error for %s`,
		`<html><a href="%s">retry</a></html>`,
	} {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("sig") == "" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"value":[],"nextLink":"?api-version=v&` + secret + `"}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			// Echo the requested URL, raw and HTML-escaped, as a service or proxy error page might.
			echoed := r.URL.String() + " " + html.EscapeString(r.URL.String())
			_, _ = w.Write([]byte(fmt.Sprintf(body, echoed))) //nolint:gosec // test server echoes the URL on purpose
		}))

		_, err := newTestFoundryClient(t, server).ListModels(t.Context())
		server.Close()
		if err == nil {
			t.Fatal("ListModels() error = nil, want an error")
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "super-secret-token") {
			t.Errorf("error discloses the continuation query: %v", err)
		}
	}
}

func TestListModelsRedirectedErrorDoesNotEchoQuery(t *testing.T) {
	const secret = "sig=redirect-secret" //nolint:gosec // test value, not a credential
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sig") == "" {
			http.Redirect(w, r, "/redirected?"+secret, http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"Forbidden","message":"denied for ` + secret + `"}}`))
	}))
	defer server.Close()

	_, err := newTestFoundryClient(t, server).ListModels(t.Context())
	if err == nil {
		t.Fatal("ListModels() error = nil, want an error")
	}
	if strings.Contains(err.Error(), "redirect-secret") {
		t.Errorf("error discloses the redirected query: %v", err)
	}
	if !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "Forbidden") {
		t.Errorf("error %q should keep the status and code", err)
	}
}

func TestListModelsFirstPageKeepsServiceMessage(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"AuthorizationFailed","message":"missing role"}}`))
	}))
	defer server.Close()

	_, err := newTestFoundryClient(t, server).ListModels(t.Context())
	if err == nil || !strings.Contains(err.Error(), "missing role") {
		t.Errorf("ListModels() error = %v, want the service message on the first page", err)
	}
}
