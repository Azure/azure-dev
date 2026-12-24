// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package doctor

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/require"
)

// foundryProbeStub builds a Dependencies whose probeFoundryEndpoint
// seam returns a fixed foundryProbeResult and an AgentAPIVersion of
// `v1`. Centralised so every status-code test reads
// at the same level of abstraction.
func foundryProbeStub(res foundryProbeResult) Dependencies {
	return Dependencies{
		AgentAPIVersion: "v1",
		probeFoundryEndpoint: func(_ context.Context, _ string) foundryProbeResult {
			return res
		},
	}
}

// passingPriors returns the upstream prior results that the foundry-
// endpoint check requires to actually run: a Pass for both
// `local.project-endpoint-set` (with the endpoint string in Details)
// and `remote.auth`.
func passingPriors(endpoint string) []Result {
	return []Result{
		{ID: "local.environment-selected", Status: StatusPass},
		{
			ID:     "local.project-endpoint-set",
			Status: StatusPass,
			Details: map[string]any{
				"projectEndpoint": endpoint,
			},
		},
		{ID: "remote.auth", Status: StatusPass},
	}
}

// ---- Skip-cascade contract ----

func TestCheckFoundryEndpoint_SkipsWhenProjectEndpointSetFailed(t *testing.T) {
	t.Parallel()

	check := newCheckFoundryEndpoint(foundryProbeStub(foundryProbeResult{
		err: errors.New("probe should not have been called"),
	}))
	prior := []Result{
		{ID: "local.project-endpoint-set", Status: StatusFail},
		{ID: "remote.auth", Status: StatusPass},
	}

	got := check.Fn(t.Context(), Options{}, prior)

	require.Equal(t, StatusSkip, got.Status)
	require.Contains(t, got.Message, "FOUNDRY_PROJECT_ENDPOINT")
	require.Contains(t, got.Message, "local.project-endpoint-set")
}

func TestCheckFoundryEndpoint_SkipsWhenAuthFailed(t *testing.T) {
	t.Parallel()

	check := newCheckFoundryEndpoint(foundryProbeStub(foundryProbeResult{
		err: errors.New("probe should not have been called"),
	}))
	prior := []Result{
		{
			ID:     "local.project-endpoint-set",
			Status: StatusPass,
			Details: map[string]any{
				"projectEndpoint": "https://acct.services.ai.azure.com/api/projects/proj",
			},
		},
		{ID: "remote.auth", Status: StatusFail},
	}

	got := check.Fn(t.Context(), Options{}, prior)

	require.Equal(t, StatusSkip, got.Status)
	require.Contains(t, got.Message, "auth probe")
	require.Contains(t, got.Message, "remote.auth")
}

func TestCheckFoundryEndpoint_SkipsWhenEndpointMissingFromDetails(t *testing.T) {
	t.Parallel()

	check := newCheckFoundryEndpoint(foundryProbeStub(foundryProbeResult{
		err: errors.New("probe should not have been called"),
	}))
	prior := []Result{
		{
			ID:      "local.project-endpoint-set",
			Status:  StatusPass,
			Details: map[string]any{}, // missing projectEndpoint key
		},
		{ID: "remote.auth", Status: StatusPass},
	}

	got := check.Fn(t.Context(), Options{}, prior)

	require.Equal(t, StatusSkip, got.Status,
		"defensive skip — must not guess endpoint values")
	require.Contains(t, got.Message, "Details")
}

func TestCheckFoundryEndpoint_SkipsWhenAPIVersionMissing(t *testing.T) {
	t.Parallel()

	// No AgentAPIVersion populated on Dependencies — wiring bug.
	check := newCheckFoundryEndpoint(Dependencies{
		probeFoundryEndpoint: func(_ context.Context, _ string) foundryProbeResult {
			return foundryProbeResult{err: errors.New("probe should not have been called")}
		},
	})

	got := check.Fn(t.Context(), Options{}, passingPriors("https://x.services.ai.azure.com/api/projects/p"))

	require.Equal(t, StatusSkip, got.Status)
	require.Contains(t, got.Message, "agent API version")
}

// ---- Status-code → Result mapping (the heart of the check) ----

func TestCheckFoundryEndpoint_PassesOn200(t *testing.T) {
	t.Parallel()

	endpoint := "https://acct.services.ai.azure.com/api/projects/proj"
	check := newCheckFoundryEndpoint(foundryProbeStub(foundryProbeResult{
		statusCode:   http.StatusOK,
		requestedURL: endpoint + "/agents?api-version=v1&limit=1",
	}))

	got := check.Fn(t.Context(), Options{}, passingPriors(endpoint))

	require.Equal(t, StatusPass, got.Status)
	require.Contains(t, got.Message, "endpoint reachable")
	require.Contains(t, got.Message, "HTTP 200")
	require.Equal(t, endpoint, got.Details["endpoint"])
	require.Equal(t, http.StatusOK, got.Details["statusCode"])
}

func TestCheckFoundryEndpoint_FailsOn401WithAzdAuthLogin(t *testing.T) {
	t.Parallel()

	endpoint := "https://acct.services.ai.azure.com/api/projects/proj"
	check := newCheckFoundryEndpoint(foundryProbeStub(foundryProbeResult{
		statusCode: http.StatusUnauthorized,
	}))

	got := check.Fn(t.Context(), Options{}, passingPriors(endpoint))

	require.Equal(t, StatusFail, got.Status)
	require.Contains(t, got.Message, "401")
	require.Contains(t, got.Message, "token expired")
	require.Contains(t, got.Suggestion, "azd auth login")
	require.NotEmpty(t, got.Links)
}

func TestCheckFoundryEndpoint_FailsOn403WithTenantOrRBAC(t *testing.T) {
	t.Parallel()

	endpoint := "https://acct.services.ai.azure.com/api/projects/proj"
	check := newCheckFoundryEndpoint(foundryProbeStub(foundryProbeResult{
		statusCode: http.StatusForbidden,
	}))

	got := check.Fn(t.Context(), Options{}, passingPriors(endpoint))

	require.Equal(t, StatusFail, got.Status)
	require.Contains(t, got.Message, "403")
	require.Contains(t, got.Message, "wrong tenant")
	require.Contains(t, got.Message, "insufficient RBAC")
	require.Contains(t, got.Suggestion, "tenant")
	require.Contains(t, got.Suggestion, "remote.rbac")
	require.NotContains(t, got.Suggestion, "azd auth login",
		"403 must NOT recommend `azd auth login` — that's the 401 path")
	require.NotEmpty(t, got.Links,
		"403 must carry a docs Link so users have somewhere to start "+
			"acting on the suggestion (mirrors the C11 convention)")
}

func TestCheckFoundryEndpoint_FailsOn404WithProvisionFix(t *testing.T) {
	t.Parallel()

	endpoint := "https://acct.services.ai.azure.com/api/projects/proj"
	check := newCheckFoundryEndpoint(foundryProbeStub(foundryProbeResult{
		statusCode: http.StatusNotFound,
	}))

	got := check.Fn(t.Context(), Options{}, passingPriors(endpoint))

	require.Equal(t, StatusFail, got.Status)
	require.Contains(t, got.Message, "404")
	require.Contains(t, got.Message, "endpoint is wrong")
	require.Contains(t, got.Suggestion, "azd provision")
	require.Contains(t, got.Suggestion, "azd env set FOUNDRY_PROJECT_ENDPOINT")
}

func TestCheckFoundryEndpoint_FailsOnServerError(t *testing.T) {
	t.Parallel()

	cases := []int{500, 502, 503, 504, 599}
	for _, code := range cases {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()
			endpoint := "https://acct.services.ai.azure.com/api/projects/proj"
			check := newCheckFoundryEndpoint(foundryProbeStub(foundryProbeResult{
				statusCode: code,
			}))

			got := check.Fn(t.Context(), Options{}, passingPriors(endpoint))

			require.Equal(t, StatusFail, got.Status)
			require.Contains(t, got.Message, "service-side error")
			require.Contains(t, got.Suggestion, "Retry")
		})
	}
}

func TestCheckFoundryEndpoint_FailsOnUnexpectedStatus(t *testing.T) {
	t.Parallel()

	endpoint := "https://acct.services.ai.azure.com/api/projects/proj"
	check := newCheckFoundryEndpoint(foundryProbeStub(foundryProbeResult{
		statusCode: http.StatusTeapot,
	}))

	got := check.Fn(t.Context(), Options{}, passingPriors(endpoint))

	require.Equal(t, StatusFail, got.Status)
	require.Contains(t, got.Message, "unexpected HTTP 418")
	require.Contains(t, got.Suggestion, "FOUNDRY_PROJECT_ENDPOINT")
}

func TestCheckFoundryEndpoint_DiagnosesProbeFailuresByStage(t *testing.T) {
	t.Parallel()

	const endpoint = "https://acct.services.ai.azure.com/api/projects/proj"
	// Use the same typed DNS error for both stages: credential acquisition can
	// fail reaching the token provider, not the Foundry project endpoint.
	dnsErr := &net.DNSError{Err: "no such host", Name: "synthetic-private-dns.test"}
	cases := []struct {
		name          string
		credentialErr error
		tokenErr      error
		transportErr  error
		wantMessage   string
		wantFix       string
	}{
		{
			name: "credential creation", credentialErr: errors.New("synthetic-credential-error"),
			wantMessage: "acquire a Foundry token", wantFix: "azd auth login",
		},
		{
			name: "token acquisition", tokenErr: dnsErr,
			wantMessage: "acquire a Foundry token", wantFix: "azd auth login",
		},
		{
			name: "token acquisition deadline", tokenErr: context.DeadlineExceeded,
			wantMessage: "Token acquisition timed out", wantFix: "remote.auth",
		},
		{
			name: "endpoint DNS failure", transportErr: dnsErr,
			wantMessage: "DNS lookup failed", wantFix: "FOUNDRY_PROJECT_ENDPOINT",
		},
		{
			name: "endpoint TLS failure", transportErr: tls.RecordHeaderError{Msg: "synthetic-tls-error"},
			wantMessage: "TLS connection", wantFix: "TLS proxy",
		},
		{
			name:         "endpoint network failure",
			transportErr: &net.OpError{Op: "dial", Err: errors.New("synthetic-dial-error")},
			wantMessage:  "Network error", wantFix: "firewall",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requests := 0
			client := newFoundryProbeHTTPClient()
			client.Transport = foundryProbeRoundTripFunc(func(*http.Request) (*http.Response, error) {
				requests++
				require.Error(t, tc.transportErr, "no request should be sent after an auth failure")
				return nil, tc.transportErr
			})
			probe := makeFoundryEndpointProbe("v1", func() (azcore.TokenCredential, error) {
				if tc.credentialErr != nil {
					return nil, tc.credentialErr
				}
				return foundryProbeTokenFunc(func(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
					return azcore.AccessToken{Token: "synthetic-token"}, tc.tokenErr
				}), nil
			}, client)
			check := newCheckFoundryEndpoint(Dependencies{AgentAPIVersion: "v1", probeFoundryEndpoint: probe})

			got := check.Fn(t.Context(), Options{}, passingPriors(endpoint))

			require.Equal(t, StatusFail, got.Status)
			require.Contains(t, got.Message, tc.wantMessage)
			require.Contains(t, got.Suggestion, tc.wantFix)
			require.NotContains(t, got.Details, "statusCode")
			if tc.transportErr != nil {
				require.Equal(t, 1, requests)
				require.NotContains(t, got.Suggestion, "azd auth login")
			} else {
				require.Zero(t, requests)
			}
			encoded, err := json.Marshal(got)
			require.NoError(t, err)
			for _, secret := range []string{
				"synthetic-private-dns.test", "synthetic-credential-error", "synthetic-tls-error", "synthetic-dial-error",
			} {
				require.NotContains(t, string(encoded), secret)
			}
		})
	}
}

func TestCheckFoundryEndpoint_ReportsRedirectsWithoutDisclosingLocations(t *testing.T) {
	t.Parallel()

	const endpoint = "https://acct.services.ai.azure.com/api/projects/proj"
	//nolint:gosec // Synthetic credentials exercise redirect redaction.
	const location = "https://sample-user:sample-password@redirect.test/location-path"
	const locationParameters = "?key=location-value#location-fragment"
	cases := []struct {
		name        string
		location    string
		wantMessage string
		wantStatus  bool
	}{
		{
			name: "valid", location: location + locationParameters,
			wantMessage: "does not follow redirects", wantStatus: true,
		},
		{
			name: "malformed", location: location + "%zz" + locationParameters,
			wantMessage: "No usable HTTP response",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := newFoundryProbeHTTPClient()
			requests := 0
			client.Transport = foundryProbeRoundTripFunc(func(*http.Request) (*http.Response, error) {
				requests++
				require.Equal(t, 1, requests, "must not send a follow-up request")
				return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {tc.location}}}, nil
			})
			probe := makeFoundryEndpointProbe("v1", func() (azcore.TokenCredential, error) {
				return foundryProbeTokenFunc(func(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
					return azcore.AccessToken{Token: "synthetic-token"}, nil
				}), nil
			}, client)
			check := newCheckFoundryEndpoint(Dependencies{AgentAPIVersion: "v1", probeFoundryEndpoint: probe})

			got := check.Fn(t.Context(), Options{}, passingPriors(endpoint+"?key=endpoint-value#endpoint-fragment"))

			require.Equal(t, 1, requests)
			require.Equal(t, StatusFail, got.Status)
			require.Contains(t, got.Message, tc.wantMessage)
			if tc.wantStatus {
				require.Contains(t, got.Message, "HTTP 302")
				require.Equal(t, http.StatusFound, got.Details["statusCode"])
			} else {
				require.NotContains(t, got.Details, "statusCode")
			}
			require.Equal(t, endpoint, got.Details["endpoint"])
			require.Equal(t, endpoint+"/agents", got.Details["requestedURL"])
			encoded, err := json.Marshal(got)
			require.NoError(t, err)
			for _, secret := range []string{
				"sample-user", "sample-password", "redirect.test", "location-path", "location-value", "location-fragment",
				"endpoint-value", "endpoint-fragment", "api-version=", "limit=",
			} {
				require.NotContains(t, string(encoded), secret)
			}
		})
	}
}

// ---- Cancellation / timeout ----

func TestCheckFoundryEndpoint_SkipsOnUserCancellation(t *testing.T) {
	t.Parallel()

	endpoint := "https://acct.services.ai.azure.com/api/projects/proj"
	check := newCheckFoundryEndpoint(Dependencies{
		AgentAPIVersion: "v1",
		probeFoundryEndpoint: func(ctx context.Context, _ string) foundryProbeResult {
			<-ctx.Done()
			return foundryProbeResult{err: ctx.Err()}
		},
	})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got := check.Fn(ctx, Options{}, passingPriors(endpoint))

	require.Equal(t, StatusSkip, got.Status)
	require.Contains(t, got.Message, "cancelled")
}

func TestCheckFoundryEndpoint_FailsOnProbeTimeout(t *testing.T) {
	t.Parallel()

	endpoint := "https://acct.services.ai.azure.com/api/projects/proj"
	check := newCheckFoundryEndpoint(Dependencies{
		AgentAPIVersion: "v1",
		probeFoundryEndpoint: func(_ context.Context, _ string) foundryProbeResult {
			return foundryProbeResult{err: context.DeadlineExceeded}
		},
	})

	got := check.Fn(t.Context(), Options{}, passingPriors(endpoint))

	require.Equal(t, StatusFail, got.Status)
	require.Contains(t, got.Message, "did not respond within")
	require.Contains(t, got.Suggestion, "retry")
}

type foundryProbeRoundTripFunc func(*http.Request) (*http.Response, error)

func (f foundryProbeRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type foundryProbeTokenFunc func(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error)

func (f foundryProbeTokenFunc) GetToken(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return f(ctx, opts)
}

func TestFoundryEndpointProbe_SendsOneRequestWithoutFollowingRedirects(t *testing.T) {
	t.Parallel()

	const endpoint = "https://acct.services.ai.azure.com/api/projects/proj"
	cases := []struct {
		name     string
		status   int
		location string
	}{
		{name: "OK", status: http.StatusOK},
		{name: "same origin", status: http.StatusFound, location: "/elsewhere"},
		{name: "other origin", status: http.StatusTemporaryRedirect, location: "https://example.test/elsewhere"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := newFoundryProbeHTTPClient()
			requests := 0
			client.Transport = foundryProbeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				require.Equal(t, 1, requests, "must not send a follow-up request")
				require.Equal(t, http.MethodGet, req.Method)
				require.Equal(t, endpoint+"/agents?api-version=v1&limit=1", req.URL.String())
				require.Equal(t, "Bearer synthetic-token", req.Header.Get("Authorization"))
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": {tc.location}}}, nil
			})
			probe := makeFoundryEndpointProbe("v1", func() (azcore.TokenCredential, error) {
				return foundryProbeTokenFunc(func(_ context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
					require.Equal(t, []string{authScope}, opts.Scopes)
					return azcore.AccessToken{Token: "synthetic-token"}, nil
				}), nil
			}, client)

			got := probe(t.Context(), endpoint+"/?api-version=ignored#ignored")

			require.NoError(t, got.err)
			require.Equal(t, tc.status, got.statusCode)
			require.Equal(t, 1, requests)
		})
	}
}

// ---- buildFoundryProbeURL ----

func TestBuildFoundryProbeURL(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		endpoint     string
		wantContains []string // substrings that MUST appear
		wantMissing  []string // substrings that MUST NOT appear
	}{
		{
			name:     "no trailing slash",
			endpoint: "https://x.services.ai.azure.com/api/projects/proj",
			wantContains: []string{
				"https://x.services.ai.azure.com/api/projects/proj/agents?",
				"api-version=v1",
				"limit=1",
			},
		},
		{
			name:     "trailing slash tolerated",
			endpoint: "https://x.services.ai.azure.com/api/projects/proj/",
			wantContains: []string{
				"https://x.services.ai.azure.com/api/projects/proj/agents?",
				"limit=1",
			},
		},
		{
			name:     "user-supplied junk query is overridden but path survives",
			endpoint: "https://x.services.ai.azure.com/api/projects/proj?api-version=evil&injected=x",
			wantContains: []string{
				"/api/projects/proj/agents?",
				"api-version=v1",
				"limit=1",
			},
			wantMissing: []string{"api-version=evil", "injected=x"},
		},
		{
			name:     "fragment stripped and path survives",
			endpoint: "https://x.services.ai.azure.com/api/projects/proj#evil/agents",
			wantContains: []string{
				"/api/projects/proj/agents?",
				"api-version=v1",
				"limit=1",
			},
			wantMissing: []string{"#"},
		},
		{
			name:     "whitespace trimmed",
			endpoint: "   https://x.services.ai.azure.com/api/projects/proj   ",
			wantContains: []string{
				"https://x.services.ai.azure.com/api/projects/proj/agents?",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := buildFoundryProbeURL(tc.endpoint, "v1")
			require.NoError(t, err)
			for _, sub := range tc.wantContains {
				require.Containsf(t, got, sub, "URL %q missing substring %q", got, sub)
			}
			for _, sub := range tc.wantMissing {
				require.NotContainsf(t, got, sub,
					"URL %q must not contain %q", got, sub)
			}
			// Universal positive assertion: every successful build
			// must include the literal /agents path segment with
			// the canonical query separator immediately after. This
			// is the regression test for the path-loss bug uncovered
			// by reviewers: a builder that silently dropped /agents
			// (via ?- or #-collision) would have passed every
			// per-case `wantContains` list above before this line
			// existed.
			require.Contains(t, got, "/agents?",
				"every built URL must include `/agents?` — never let "+
					"a user-supplied query/fragment displace the path")
		})
	}
}

func TestFoundryEndpointProbe_RejectsUntrustedOriginsBeforeAuthOrTransport(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		endpoint string
	}{
		{name: "http scheme", endpoint: "http://x.services.ai.azure.com/api/projects/proj"},
		{name: "no scheme", endpoint: "x.services.ai.azure.com/api/projects/proj"},
		{name: "opaque string", endpoint: "not a url"},
		{name: "empty", endpoint: ""},
		{name: "relative path", endpoint: "/api/projects/proj"},
		{name: "opaque HTTPS", endpoint: "https:x.services.ai.azure.com/api/projects/proj"},
		{name: "other domain", endpoint: "https://example.test/api/projects/proj"},
		{name: "suffix lookalike", endpoint: "https://x.services.ai.azure.com.example.test/api/projects/proj"},
		{name: "suffix without label boundary", endpoint: "https://notservices.ai.azure.com/api/projects/proj"},
		{name: "suffix without account", endpoint: "https://services.ai.azure.com/api/projects/proj"},
		{name: "malformed host", endpoint: "https://x..services.ai.azure.com/api/projects/proj"},
		{name: "explicit default port", endpoint: "https://x.services.ai.azure.com:443/api/projects/proj"},
		{name: "empty port", endpoint: "https://x.services.ai.azure.com:/api/projects/proj"},
		//nolint:gosec // Synthetic credentials exercise URL validation.
		{name: "userinfo", endpoint: "https://sample-user:sample-password@x.services.ai.azure.com/api/projects/proj"},
		{
			name: "malformed URL with credentials",
			endpoint: "https://sample-user:sample-password@x.services.ai.azure.com/%zz" +
				"?key=endpoint-value#endpoint-fragment",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := newFoundryProbeHTTPClient()
			client.Transport = foundryProbeRoundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("transport must not be called for a rejected endpoint")
				return nil, nil
			})
			probe := makeFoundryEndpointProbe("v1", func() (azcore.TokenCredential, error) {
				t.Fatal("credential must not be created for a rejected endpoint")
				return nil, nil
			}, client)

			// Validate even when called directly, without the check's gate.
			res := probe(t.Context(), tc.endpoint)
			require.Error(t, res.err)
			require.Empty(t, res.requestedURL)
			for _, secret := range []string{"sample-user", "sample-password", "endpoint-value", "endpoint-fragment"} {
				require.NotContains(t, res.err.Error(), secret)
			}
		})
	}
}

func TestValidateFoundryEndpoint(t *testing.T) {
	t.Parallel()

	t.Run("accepts well-formed https", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, validateFoundryEndpoint(
			"https://x.services.ai.azure.com/api/projects/proj"))
	})

	t.Run("accepts https with trailing slash", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, validateFoundryEndpoint(
			"https://x.services.ai.azure.com/api/projects/proj/"))
	})

	t.Run("rejects http", func(t *testing.T) {
		t.Parallel()
		err := validateFoundryEndpoint(
			"http://x.services.ai.azure.com/api/projects/proj")
		require.Error(t, err)
		require.Contains(t, strings.ToLower(err.Error()), "https")
	})

	t.Run("rejects empty", func(t *testing.T) {
		t.Parallel()
		err := validateFoundryEndpoint("   ")
		require.Error(t, err)
		require.Contains(t, err.Error(), "empty")
	})

	t.Run("rejects relative URL", func(t *testing.T) {
		t.Parallel()
		err := validateFoundryEndpoint("/api/projects/proj")
		require.Error(t, err)
	})

	t.Run("rejects opaque non-URL string", func(t *testing.T) {
		t.Parallel()
		err := validateFoundryEndpoint("not a url")
		require.Error(t, err)
	})
}

func TestCheckFoundryEndpoint_FailsOnNonHTTPSEndpoint(t *testing.T) {
	t.Parallel()

	// Stub probe that would panic if invoked — the check must fail
	// the request at validation time, BEFORE any token is acquired
	// or any probe is dispatched.
	check := newCheckFoundryEndpoint(Dependencies{
		AgentAPIVersion: "v1",
		probeFoundryEndpoint: func(_ context.Context, _ string) foundryProbeResult {
			t.Fatal("probe must not be invoked for a non-HTTPS endpoint")
			return foundryProbeResult{}
		},
	})

	endpoint := "http://x.services.ai.azure.com/api/projects/proj"
	got := check.Fn(t.Context(), Options{}, passingPriors(endpoint))

	require.Equal(t, StatusFail, got.Status)
	require.Contains(t, got.Message, "invalid")
	require.Contains(t, got.Suggestion, "azd env set FOUNDRY_PROJECT_ENDPOINT")
	require.NotContains(t, got.Details, "endpoint")
	require.NotEmpty(t, got.Details["validationError"])
}

func TestCheckFoundryEndpoint_FailsOnMalformedEndpoint(t *testing.T) {
	t.Parallel()

	check := newCheckFoundryEndpoint(Dependencies{
		AgentAPIVersion: "v1",
		probeFoundryEndpoint: func(_ context.Context, _ string) foundryProbeResult {
			t.Fatal("probe must not be invoked for a malformed endpoint")
			return foundryProbeResult{}
		},
	})

	//nolint:gosec // Synthetic credentials exercise URL redaction.
	endpoint := "https://sample-user:sample-password@x.services.ai.azure.com/%zz?key=endpoint-value#endpoint-fragment"
	got := check.Fn(t.Context(), Options{}, passingPriors(endpoint))

	require.Equal(t, StatusFail, got.Status)
	require.Contains(t, got.Message, "invalid")
	encoded, err := json.Marshal(got)
	require.NoError(t, err)
	for _, secret := range []string{"sample-user", "sample-password", "endpoint-value", "endpoint-fragment"} {
		require.NotContains(t, string(encoded), secret)
	}
}

// ---- endpointHost / readProjectEndpoint helpers ----

func TestEndpointHost(t *testing.T) {
	t.Parallel()

	require.Equal(t, "x.services.ai.azure.com",
		endpointHost("https://x.services.ai.azure.com/api/projects/proj"))
	require.Equal(t, "the Foundry endpoint", endpointHost("not a url"))
	require.Equal(t, "the Foundry endpoint", endpointHost(""))
}

func TestReadProjectEndpoint(t *testing.T) {
	t.Parallel()

	t.Run("returns trimmed value from Details", func(t *testing.T) {
		t.Parallel()
		got := readProjectEndpoint([]Result{
			{
				ID:      "local.project-endpoint-set",
				Details: map[string]any{"projectEndpoint": "  https://x.services.ai.azure.com  "},
			},
		})
		require.Equal(t, "https://x.services.ai.azure.com", got)
	})

	t.Run("returns empty when result missing", func(t *testing.T) {
		t.Parallel()
		got := readProjectEndpoint([]Result{
			{ID: "remote.auth"},
		})
		require.Empty(t, got)
	})

	t.Run("returns empty when value not a string", func(t *testing.T) {
		t.Parallel()
		got := readProjectEndpoint([]Result{
			{
				ID:      "local.project-endpoint-set",
				Details: map[string]any{"projectEndpoint": 12345},
			},
		})
		require.Empty(t, got)
	})

	t.Run("returns empty when Details nil", func(t *testing.T) {
		t.Parallel()
		got := readProjectEndpoint([]Result{
			{ID: "local.project-endpoint-set"},
		})
		require.Empty(t, got)
	})
}

// ---- foundryDetails ----

func TestFoundryDetails_OmitsZeroStatusAndEmptyURL(t *testing.T) {
	t.Parallel()

	d := foundryDetails("https://x.services.ai.azure.com", foundryProbeResult{})
	require.Equal(t, "https://x.services.ai.azure.com", d["endpoint"])
	_, hasStatus := d["statusCode"]
	require.False(t, hasStatus, "zero statusCode should not appear in Details")
	_, hasURL := d["requestedURL"]
	require.False(t, hasURL, "empty requestedURL should not appear in Details")
}

func TestFoundryDetails_IncludesStatusAndURLWhenSet(t *testing.T) {
	t.Parallel()

	d := foundryDetails("https://x.services.ai.azure.com", foundryProbeResult{
		statusCode:   200,
		requestedURL: "https://x.services.ai.azure.com/agents?api-version=v1&limit=1",
	})
	require.Equal(t, 200, d["statusCode"])
	require.Contains(t, d["requestedURL"], "/agents")
}

// ---- Sanity check: token must not leak via Details ----

func TestFoundryDetails_NeverContainsToken(t *testing.T) {
	t.Parallel()

	// The probe surface is intentionally narrow — there is no token
	// field on foundryProbeResult. This test pins that contract: if
	// someone adds one in the future, foundryDetails must still
	// refuse to surface it.
	d := foundryDetails("https://x.services.ai.azure.com", foundryProbeResult{
		statusCode:   200,
		requestedURL: "https://x.services.ai.azure.com/agents?api-version=v1",
	})
	for k, v := range d {
		require.NotContains(t, strings.ToLower(k), "token",
			"Details key %q looks token-related", k)
		if s, ok := v.(string); ok {
			require.NotContains(t, strings.ToLower(s), "bearer ",
				"Details value contains what looks like a bearer token")
		}
	}
}
