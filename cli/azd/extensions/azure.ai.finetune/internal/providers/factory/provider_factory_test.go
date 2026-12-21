// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package factory

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"azure.ai.finetune/internal/utils"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/stretchr/testify/require"
)

// TestAzureOpenAIConstants validates constants required for Azure OpenAI API integration.
// Invalid values here would cause hard-to-debug runtime failures when connecting to Azure.
func TestAzureOpenAIConstants(t *testing.T) {
	t.Run("APIVersionFormat", func(t *testing.T) {
		// Azure API versions follow YYYY-MM-DD format (possibly with -preview suffix)
		// Using wrong format causes 400 Bad Request errors from Azure
		require.NotEmpty(t, DefaultApiVersion)
		require.Regexp(t, `^\d{4}-\d{2}-\d{2}(-preview)?$`, DefaultApiVersion,
			"API version should follow YYYY-MM-DD or YYYY-MM-DD-preview format")
	})

	t.Run("EndpointURLFormat", func(t *testing.T) {
		// Endpoint must be HTTPS for security and contain %s for resource name substitution
		require.NotEmpty(t, DefaultCognitiveServicesEndpoint)
		require.True(t, strings.HasPrefix(DefaultCognitiveServicesEndpoint, "https://"),
			"Endpoint must use HTTPS for secure API calls")
		require.Contains(t, DefaultCognitiveServicesEndpoint, "%s",
			"Endpoint must contain placeholder for resource name substitution")
	})

	t.Run("OAuthScopeFormat", func(t *testing.T) {
		// Azure OAuth2 scopes must end with .default for proper token acquisition
		require.NotEmpty(t, DefaultAzureFinetuningScope)
		require.True(t, strings.HasSuffix(DefaultAzureFinetuningScope, ".default"),
			"Azure scope must end with .default for OAuth2 token flow")
	})
}

func TestNewModelDeploymentProvider_WithNilCredential(t *testing.T) {
	// Test that NewModelDeploymentProvider can be created with nil credential
	// Note: The Azure SDK allows nil credential during factory creation
	// (validation happens later when making actual API calls)
	provider, err := NewModelDeploymentProvider("test-subscription-id", nil)

	// Azure SDK defers credential validation until API call time
	require.NoError(t, err)
	require.NotNil(t, provider)
}

func TestNewModelDeploymentProvider_EmptySubscriptionID(t *testing.T) {
	// Empty subscription ID is accepted at construction time
	// (validation happens when making actual API calls)
	provider, err := NewModelDeploymentProvider("", nil)

	require.NoError(t, err)
	require.NotNil(t, provider)
}

func TestNewModelDeploymentProvider_ValidSubscriptionID(t *testing.T) {
	// Test with a valid-looking subscription ID
	subscriptionID := "12345678-1234-1234-1234-123456789012"
	provider, err := NewModelDeploymentProvider(subscriptionID, nil)

	require.NoError(t, err)
	require.NotNil(t, provider)
}

func TestDefaultConstants_AreConsistent(t *testing.T) {
	// Verify that default constants are consistent with each other
	t.Run("EndpointHasTwoPlaceholders", func(t *testing.T) {
		// Endpoint should have exactly 2 %s placeholders (account name and project name)
		placeholderCount := strings.Count(DefaultCognitiveServicesEndpoint, "%s")
		require.Equal(t, 2, placeholderCount,
			"Endpoint should have 2 placeholders for account name and project name")
	})

	t.Run("APIVersionIsRecent", func(t *testing.T) {
		// API version should be from 2024 or later (sanity check)
		require.True(t, strings.HasPrefix(DefaultApiVersion, "202"),
			"API version should be recent (2020s)")
	})

	t.Run("ScopeIsAzureAI", func(t *testing.T) {
		// Scope should be for Azure AI services
		require.Contains(t, DefaultAzureFinetuningScope, "ai.azure.com",
			"Scope should be for Azure AI services")
	})
}

type spyTokenCredential struct {
	calls      atomic.Int32
	lastScopes []string
}

func (s *spyTokenCredential) GetToken(_ context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
	s.calls.Add(1)
	s.lastScopes = append([]string(nil), opts.Scopes...)
	return azcore.AccessToken{
		Token:     "test-access-token",
		ExpiresOn: time.Now().Add(time.Hour),
	}, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestResolveFineTuningEndpoint_Valid(t *testing.T) {
	tests := []struct {
		name     string
		env      map[string]string
		expected string
	}{
		{
			name: "ExplicitFoundryProjectRoute",
			env: map[string]string{
				utils.EnvFinetuningRoute: "https://my-account.services.ai.azure.com/api/projects/my-project",
			},
			expected: "https://my-account.services.ai.azure.com/api/projects/my-project",
		},
		{
			name: "ExplicitRouteNormalizesHostCaseAndDefaultPort",
			env: map[string]string{
				utils.EnvFinetuningRoute: "  https://MY-ACCOUNT.SERVICES.AI.AZURE.COM:443/api/projects/my-project  ",
			},
			expected: "https://my-account.services.ai.azure.com/api/projects/my-project",
		},
		{
			name: "ExplicitAzureOpenAIRoute",
			env: map[string]string{
				utils.EnvFinetuningRoute: "https://my-openai.openai.azure.com/openai/v1",
			},
			expected: "https://my-openai.openai.azure.com/openai/v1",
		},
		{
			name: "ExplicitCognitiveServicesRoute",
			env: map[string]string{
				utils.EnvFinetuningRoute: "https://my-cog.cognitiveservices.azure.com/openai/v1",
			},
			expected: "https://my-cog.cognitiveservices.azure.com/openai/v1",
		},
		{
			name: "DerivedFromAccountAndProject",
			env: map[string]string{
				utils.EnvAzureAccountName:       "My-Account-01",
				utils.EnvAzureOpenAIProjectName: "my_project.v2",
			},
			expected: "https://my-account-01.services.ai.azure.com/api/projects/my_project.v2",
		},
		{
			name: "DerivedWithTrailingHyphenProjectName",
			env: map[string]string{
				utils.EnvAzureAccountName:       "my-account",
				utils.EnvAzureOpenAIProjectName: "project-",
			},
			expected: "https://my-account.services.ai.azure.com/api/projects/project-",
		},
		{
			name: "DerivedWithTrailingUnderscoreProjectName",
			env: map[string]string{
				utils.EnvAzureAccountName:       "my-account",
				utils.EnvAzureOpenAIProjectName: "project_",
			},
			expected: "https://my-account.services.ai.azure.com/api/projects/project_",
		},
		{
			name: "DerivedWithTrailingDotProjectName",
			env: map[string]string{
				utils.EnvAzureAccountName:       "my-account",
				utils.EnvAzureOpenAIProjectName: "project.",
			},
			expected: "https://my-account.services.ai.azure.com/api/projects/project.",
		},
		{
			name: "DerivedWithConsecutiveDotsProjectName",
			env: map[string]string{
				utils.EnvAzureAccountName:       "my-account",
				utils.EnvAzureOpenAIProjectName: "project..v1",
			},
			expected: "https://my-account.services.ai.azure.com/api/projects/project..v1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint, parsed, err := resolveFineTuningEndpoint(tt.env)
			require.NoError(t, err)
			require.NotNil(t, parsed)
			require.Equal(t, tt.expected, endpoint)
		})
	}
}

func TestResolveFineTuningEndpoint_RejectedRoutes(t *testing.T) {
	rejectedRoutes := []string{
		"http://my-account.services.ai.azure.com/api/projects/my-project",
		"https://private-attacker.example/v1",
		"https://my-account.services.ai.azure.com.private-attacker.example/api/projects/p",
		"https://my-account.openai.azure.com.private-attacker.example/openai/v1",
		"https://my-account.cognitiveservices.azure.com.private-attacker.example/openai/v1",
		"https://my-account-services.ai.azure.com/api/projects/p",
		"https://my-account-openai.azure.com/openai/v1",
		"https://my-account-cognitiveservices.azure.com/openai/v1",
		"https://services.ai.azure.com/api/projects/p",
		"https://openai.azure.com/openai/v1",
		"https://cognitiveservices.azure.com/openai/v1",
		"https://nested.my-account.services.ai.azure.com/api/projects/p",
		"https://my-account.services.ai.azure.com./api/projects/p",
		"https://my-account..services.ai.azure.com/api/projects/p",
		"https://-my-account.services.ai.azure.com/api/projects/p",
		"https://my-account-.services.ai.azure.com/api/projects/p",
		"https://localhost/v1",
		"https://127.0.0.1/v1",
		"https://[::1]/v1",
		"https://my-account.services.ai.azure.com:8443/api/projects/p",
		"https://my-account.services.ai.azure.com:0443/api/projects/p",
		"https://my-account.services.ai.azure.com:/api/projects/p",
		"https://private-user:private-pass@my-account.services.ai.azure.com/api/projects/p",
		"https://my-account.services.ai.azure.com/api/projects/p?sig=private-secret",
		"https://my-account.services.ai.azure.com/api/projects/p?",
		"https://my-account.services.ai.azure.com/api/projects/p#private-fragment",
		"https://my-account.services.ai.azure.com/api/projects/../private",
		"https://my-account.services.ai.azure.com/api/projects/%2e%2e/private",
		"https://my-account.services.ai.azure.com/api/projects/a%2F-private",
		`https://my-account.services.ai.azure.com/api/projects\private`,
		"https:my-account.services.ai.azure.com/api/projects/p",
		"https://private-user:private-pass@[invalid",
	}

	for _, route := range rejectedRoutes {
		t.Run(route, func(t *testing.T) {
			endpoint, parsed, err := resolveFineTuningEndpoint(map[string]string{
				utils.EnvFinetuningRoute: route,
			})
			require.Error(t, err)
			require.Empty(t, endpoint)
			require.Nil(t, parsed)
			require.NotContains(t, err.Error(), "private", "error must not leak untrusted URL components")
		})
	}
}

func TestResolveFineTuningEndpoint_RejectedAccountAndProjectNames(t *testing.T) {
	tests := []struct {
		name    string
		account string
		project string
	}{
		{name: "EmptyAccount", account: "", project: "my-project"},
		{name: "EmptyProject", account: "my-account", project: ""},
		{name: "AccountAuthorityFragmentInjection", account: "private-attacker.example/#", project: "my-project"},
		{name: "AccountAuthorityQueryInjection", account: "private-attacker.example/?", project: "my-project"},
		{name: "AccountUserInfoInjection", account: "private-user@private-attacker.example/#", project: "my-project"},
		{name: "AccountPortInjection", account: "my-account:8443", project: "my-project"},
		{name: "AccountDotInjection", account: "nested.my-account", project: "my-project"},
		{name: "AccountSlashInjection", account: "my-account/private", project: "my-project"},
		{name: "AccountBackslashInjection", account: `my-account\private`, project: "my-project"},
		{name: "AccountLeadingHyphen", account: "-my-account", project: "my-project"},
		{name: "AccountTrailingHyphen", account: "my-account-", project: "my-project"},
		{name: "ProjectDotDotTraversal", account: "my-account", project: "../private"},
		{name: "ProjectPathInjection", account: "my-account", project: "proj/private"},
		{name: "ProjectQueryInjection", account: "my-account", project: "proj?sig=private"},
		{name: "ProjectFragmentInjection", account: "my-account", project: "proj#private"},
		{name: "ProjectAtInjection", account: "my-account", project: "proj@private"},
		{name: "ProjectPercentInjection", account: "my-account", project: "proj%2F-private"},
		{name: "ProjectSingleDot", account: "my-account", project: "."},
		{name: "ProjectDoubleDot", account: "my-account", project: ".."},
		{name: "ProjectSingleCharacter", account: "my-account", project: "a"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint, parsed, err := resolveFineTuningEndpoint(map[string]string{
				utils.EnvAzureAccountName:       tt.account,
				utils.EnvAzureOpenAIProjectName: tt.project,
			})
			require.Error(t, err)
			require.Empty(t, endpoint)
			require.Nil(t, parsed)
			require.NotContains(t, err.Error(), "private", "error must not leak untrusted values")
		})
	}
}

func TestResolveFineTuningTokenScope(t *testing.T) {
	t.Run("DefaultsToAzureAIScope", func(t *testing.T) {
		scope, err := resolveFineTuningTokenScope(map[string]string{})
		require.NoError(t, err)
		require.Equal(t, DefaultAzureFinetuningScope, scope)
	})

	t.Run("AllowsKnownAzureAIScopes", func(t *testing.T) {
		for _, allowed := range []string{
			DefaultAzureFinetuningScope,
			CognitiveServicesScope,
			"  " + CognitiveServicesScope + "  ",
		} {
			scope, err := resolveFineTuningTokenScope(map[string]string{
				utils.EnvFinetuningTokenScope: allowed,
			})
			require.NoError(t, err)
			require.Equal(t, strings.TrimSpace(allowed), scope)
		}
	})

	t.Run("RejectsArbitraryScopes", func(t *testing.T) {
		for _, rejected := range []string{
			"https://management.azure.com/.default",
			"https://graph.microsoft.com/.default",
			"https://vault.azure.net/.default",
			"https://storage.azure.com/.default",
			"https://ai.azure.com/.default https://management.azure.com/.default",
			"https://ai.azure.com/user_impersonation",
			"https://private-attacker.example/.default",
			"http://ai.azure.com/.default",
		} {
			scope, err := resolveFineTuningTokenScope(map[string]string{
				utils.EnvFinetuningTokenScope: rejected,
			})
			require.Error(t, err)
			require.Empty(t, scope)
			require.NotContains(t, err.Error(), "private")
		}
	})
}

func TestWithTokenCredential_FailsBeforeTokenAcquisition(t *testing.T) {
	tests := []struct {
		name         string
		baseURL      string
		scope        string
		expectedHost string
	}{
		{
			name:    "UntrustedHost",
			baseURL: "https://private-attacker.example/v1",
			scope:   DefaultAzureFinetuningScope,
		},
		{
			name:    "PlainHTTPOnAzureHost",
			baseURL: "http://my-account.services.ai.azure.com/api/projects/my-project",
			scope:   DefaultAzureFinetuningScope,
		},
		{
			name:    "SuffixSpoofedHost",
			baseURL: "https://my-account.services.ai.azure.com.private-attacker.example/api/projects/my-project",
			scope:   DefaultAzureFinetuningScope,
		},
		{
			name:    "NonStandardPort",
			baseURL: "https://my-account.services.ai.azure.com:8443/api/projects/my-project",
			scope:   DefaultAzureFinetuningScope,
		},
		{
			name: "UserInfoInURL",
			baseURL: (&url.URL{
				Scheme: "https",
				User:   url.UserPassword("private-user", "private-value"),
				Host:   "my-account.services.ai.azure.com",
				Path:   "/api/projects/my-project",
			}).String(),
			scope: DefaultAzureFinetuningScope,
		},
		{
			name:    "AlternateARMScope",
			baseURL: "https://my-account.services.ai.azure.com/api/projects/my-project",
			scope:   "https://management.azure.com/.default",
		},
		{
			name:    "AlternateGraphScope",
			baseURL: "https://my-account.services.ai.azure.com/api/projects/my-project",
			scope:   "https://graph.microsoft.com/.default",
		},
		{
			name:         "HostMismatchAgainstBoundEndpoint",
			baseURL:      "https://other-account.services.ai.azure.com/api/projects/my-project",
			scope:        DefaultAzureFinetuningScope,
			expectedHost: "my-account.services.ai.azure.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cred := &spyTokenCredential{}
			var transportHits atomic.Int32

			httpClient := &http.Client{
				Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					transportHits.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"data":[]}`)),
					}, nil
				}),
			}

			authOpt := WithTokenCredential(cred, tt.scope)
			if tt.expectedHost != "" {
				authOpt = withTokenCredentialForHost(cred, tt.scope, tt.expectedHost)
			}

			client := openai.NewClient(
				option.WithHTTPClient(httpClient),
				option.WithBaseURL(tt.baseURL),
				option.WithQuery("api-version", DefaultApiVersion),
				option.WithMaxRetries(0),
				authOpt,
			)

			_, err := client.FineTuning.Jobs.List(t.Context(), openai.FineTuningJobListParams{})
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private")
			require.Zero(t, cred.calls.Load(), "rejected request must fail before acquiring a token")
			require.Zero(t, transportHits.Load(), "rejected request must never reach the HTTP transport")
		})
	}
}

func TestWithTokenCredential_AllowsValidAzureRequests(t *testing.T) {
	tests := []struct {
		name    string
		baseURL string
		scope   string
	}{
		{
			name:    "FoundryProjectEndpointWithAIScope",
			baseURL: "https://my-account.services.ai.azure.com/api/projects/my-project",
			scope:   DefaultAzureFinetuningScope,
		},
		{
			name:    "OpenAIEndpointWithCognitiveServicesScope",
			baseURL: "https://my-account.openai.azure.com/openai/v1",
			scope:   CognitiveServicesScope,
		},
		{
			name:    "CognitiveServicesEndpointWithCognitiveServicesScope",
			baseURL: "https://my-account.cognitiveservices.azure.com/openai/v1",
			scope:   CognitiveServicesScope,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cred := &spyTokenCredential{}
			var gotAuthHeader, gotUserAgent string

			httpClient := &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					gotAuthHeader = req.Header.Get("Authorization")
					gotUserAgent = req.Header.Get("User-Agent")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"data":[],"object":"list","has_more":false}`)),
					}, nil
				}),
			}

			client := openai.NewClient(
				option.WithHTTPClient(httpClient),
				option.WithBaseURL(tt.baseURL),
				option.WithQuery("api-version", DefaultApiVersion),
				option.WithMaxRetries(0),
				WithTokenCredential(cred, tt.scope),
			)

			_, err := client.FineTuning.Jobs.List(t.Context(), openai.FineTuningJobListParams{})
			require.NoError(t, err)
			require.Equal(t, int32(1), cred.calls.Load())
			require.Equal(t, []string{tt.scope}, cred.lastScopes)
			require.Equal(t, "Bearer test-access-token", gotAuthHeader)
			require.Contains(t, gotUserAgent, userAgent)
		})
	}
}

func TestFineTuningHTTPClient_CheckRedirect(t *testing.T) {
	httpClient := newFineTuningHTTPClient("my-account.services.ai.azure.com")

	allowedURL, err := url.Parse("https://my-account.services.ai.azure.com/api/projects/my-project/fine_tuning/jobs")
	require.NoError(t, err)
	require.NoError(t, httpClient.client.CheckRedirect(&http.Request{URL: allowedURL}, nil))

	for _, raw := range []string{
		"https://attacker.example/steal",
		"http://my-account.services.ai.azure.com/api/projects/my-project",
		"https://other-account.services.ai.azure.com/api/projects/my-project",
		"https://my-account.services.ai.azure.com:8443/api/projects/my-project",
	} {
		targetURL, parseErr := url.Parse(raw)
		require.NoError(t, parseErr)
		require.Error(
			t,
			httpClient.client.CheckRedirect(&http.Request{URL: targetURL}, nil),
			"redirect to %s must be blocked",
			raw,
		)
	}
}

func TestFineTuningHTTPClient_DoRedactsRedirectErrors(t *testing.T) {
	t.Run("RejectedRedirectRedactsUserInfoQueryAndFragment", func(t *testing.T) {
		redirectLocation := (&url.URL{
			Scheme:   "https",
			User:     url.UserPassword("private-user", "private-value"),
			Host:     "attacker.example",
			Path:     "/steal",
			RawQuery: "sig=private-signature&token=private-token",
			Fragment: "private-fragment",
		}).String()

		var transportCalls atomic.Int32
		httpClient := newFineTuningHTTPClient("my-account.services.ai.azure.com")
		httpClient.client.Transport = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			transportCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{redirectLocation}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		req, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodGet,
			"https://my-account.services.ai.azure.com/api/projects/my-project/fine_tuning/jobs?api-version=2025-11-15-preview",
			nil,
		)
		require.NoError(t, err)

		resp, err := httpClient.Do(req)
		require.Error(t, err)
		require.Nil(t, resp)
		require.Equal(t, int32(1), transportCalls.Load(), "rejected redirect target must never be requested")
		require.Contains(t, err.Error(), "refusing redirect to untrusted fine-tuning endpoint")
		require.Contains(t, err.Error(), "https://attacker.example/steal")
		require.NotContains(t, err.Error(), "private")
		require.NotContains(t, err.Error(), "sig=")
		require.NotContains(t, err.Error(), "token=")
	})

	t.Run("AllowedSameHostRedirectSucceeds", func(t *testing.T) {
		var transportCalls atomic.Int32
		httpClient := newFineTuningHTTPClient("my-account.services.ai.azure.com")
		httpClient.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			call := transportCalls.Add(1)
			if call == 1 {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header: http.Header{
						"Location": []string{"https://my-account.services.ai.azure.com/api/projects/my-project/fine_tuning/jobs"},
					},
					Body: io.NopCloser(strings.NewReader("")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":[]}`)),
				Request:    req,
			}, nil
		})

		req, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodGet,
			"https://my-account.services.ai.azure.com/api/projects/my-project/jobs",
			nil,
		)
		require.NoError(t, err)

		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, int32(2), transportCalls.Load())
	})
}
