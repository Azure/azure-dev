// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package exterrors

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/errorhandler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestServiceFromAzure(t *testing.T) {
	responseErr := &azcore.ResponseError{
		StatusCode: http.StatusTooManyRequests,
		ErrorCode:  "TooManyRequests",
		RawResponse: &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Status:     "429 Too Many Requests",
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"TooManyRequests"}}`)),
			Request: &http.Request{
				Method: http.MethodPost,
				URL: &url.URL{
					Scheme: "https",
					Host:   "sample.services.ai.azure.com",
				},
			},
		},
	}

	result := ServiceFromAzure(responseErr, OpCreateAgent)

	var serviceErr *azdext.ServiceError
	require.ErrorAs(t, result, &serviceErr)
	assert.Equal(t, "create_agent.TooManyRequests", serviceErr.ErrorCode)
	assert.Equal(t, http.StatusTooManyRequests, serviceErr.StatusCode)
	assert.Equal(t, "sample.services.ai.azure.com", serviceErr.ServiceName)
}

func TestServiceFromAzureCreateConversation(t *testing.T) {
	responseErr := &azcore.ResponseError{StatusCode: http.StatusBadRequest, ErrorCode: "InvalidRequest"}
	result := ServiceFromAzure(responseErr, OpCreateConversation)

	serviceErr, ok := errors.AsType[*azdext.ServiceError](result)
	require.True(t, ok)
	assert.Equal(t, "create_conversation.InvalidRequest", serviceErr.ErrorCode)
}

func TestServiceFromAzurePreservesStructuredError(t *testing.T) {
	expected := &azdext.LocalError{
		Message:  "invalid input",
		Code:     "invalid_input",
		Category: azdext.LocalErrorCategoryValidation,
	}

	assert.Same(t, expected, ServiceFromAzure(expected, OpCreateAgent))
}

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "i/o timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return true }

func TestServiceFromAzureClassifiesNonResponseFailures(t *testing.T) {
	tests := []struct {
		name                   string
		err                    error
		op                     string
		wantCategory           azdext.LocalErrorCategory
		wantCode               string
		wantSuggestionPart     string
		wantNoSuggestionSubstr string
	}{
		{
			name:               "context deadline exceeded maps to deadline_exceeded",
			err:                fmt.Errorf("HTTP request failed: %w", context.DeadlineExceeded),
			op:                 OpCreateAgent,
			wantCategory:       azdext.LocalErrorCategoryInternal,
			wantCode:           CodeDeadlineExceeded,
			wantSuggestionPart: "retry",
		},
		{
			name:               "net timeout maps to deadline_exceeded",
			err:                &url.Error{Op: "Post", URL: "https://acct.services.ai.azure.com/agents", Err: timeoutNetError{}},
			op:                 OpCreateAgent,
			wantCategory:       azdext.LocalErrorCategoryInternal,
			wantCode:           CodeDeadlineExceeded,
			wantSuggestionPart: "retry",
		},
		{
			name: "DNS timeout maps to deadline_exceeded with DNS suggestion",
			err: &url.Error{
				Op:  "Get",
				URL: "https://acct.services.ai.azure.com/agents",
				Err: &net.OpError{
					Op:  "dial",
					Net: "tcp",
					Err: &net.DNSError{Err: "i/o timeout", Name: "acct.services.ai.azure.com", IsTimeout: true},
				},
			},
			op:                 OpGetAgent,
			wantCategory:       azdext.LocalErrorCategoryInternal,
			wantCode:           CodeDeadlineExceeded,
			wantSuggestionPart: "DNS",
		},
		{
			name:               "azidentity AuthenticationFailedError maps to auth_failed",
			err:                fmt.Errorf("token failed: %w", &azidentity.AuthenticationFailedError{}),
			op:                 OpCreateAgent,
			wantCategory:       azdext.LocalErrorCategoryAuth,
			wantCode:           CodeAuthFailed,
			wantSuggestionPart: "azd auth login",
		},
		{
			name:               "azidentity AuthenticationRequiredError maps to auth_failed",
			err:                fmt.Errorf("token required: %w", &azidentity.AuthenticationRequiredError{}),
			op:                 OpGetAgent,
			wantCategory:       azdext.LocalErrorCategoryAuth,
			wantCode:           CodeAuthFailed,
			wantSuggestionPart: "azd auth login",
		},
		{
			name:               "AzureDeveloperCLICredential exit failure maps to auth_failed",
			err:                errors.New("AzureDeveloperCLICredential: exit status 1"),
			op:                 OpCreateAgent,
			wantCategory:       azdext.LocalErrorCategoryAuth,
			wantCode:           CodeAuthFailed,
			wantSuggestionPart: "azd auth login",
		},
		{
			name:               "AzureDeveloperCLICredential missing executable maps to credential_creation_failed",
			err:                errors.New("AzureDeveloperCLICredential: executable not found on path"),
			op:                 OpCreateAgent,
			wantCategory:       azdext.LocalErrorCategoryAuth,
			wantCode:           CodeCredentialCreationFailed,
			wantSuggestionPart: "on PATH",
		},
		{
			name: "DefaultAzureCredential missing az CLI but present azd maps to auth_failed",
			err: errors.New(
				"DefaultAzureCredential: failed to acquire a token.\nAttempted credentials:\n" +
					"\tAzureCLICredential: executable file not found in $PATH\n" +
					"\tAzureDeveloperCLICredential: exit status 1\n\t\tERROR: not logged in",
			),
			op:                     OpCreateAgent,
			wantCategory:           azdext.LocalErrorCategoryAuth,
			wantCode:               CodeAuthFailed,
			wantSuggestionPart:     "azd auth login",
			wantNoSuggestionSubstr: "on PATH",
		},
		{
			name: "DefaultAzureCredential missing azd executable in chain maps to credential_creation_failed",
			err: errors.New(
				"DefaultAzureCredential: failed to acquire a token.\nAttempted credentials:\n" +
					"\tEnvironmentCredential: AZURE_CLIENT_ID is not set\n" +
					"\tAzureDeveloperCLICredential: exit status 1\n\t\t'azd' is not recognized as an internal or external command",
			),
			op:                 OpCreateAgent,
			wantCategory:       azdext.LocalErrorCategoryAuth,
			wantCode:           CodeCredentialCreationFailed,
			wantSuggestionPart: "on PATH",
		},
		{
			name:         "post-2xx response read error maps to operation_response_read",
			err:          WrapResponseRead(io.ErrUnexpectedEOF, "failed to read response body"),
			op:           OpCreateAgent,
			wantCategory: azdext.LocalErrorCategoryInternal,
			wantCode:     OpCreateAgent + SuffixResponseRead,
		},
		{
			name: "WrapPipelineError post-2xx read error maps to operation_response_read",
			err: WrapPipelineError(
				&http.Response{StatusCode: http.StatusOK, Body: http.NoBody},
				io.ErrUnexpectedEOF,
				"HTTP request failed",
			),
			op:           OpGetAgent,
			wantCategory: azdext.LocalErrorCategoryInternal,
			wantCode:     OpGetAgent + SuffixResponseRead,
		},
		{
			name: "WrapPipelineError post-2xx deadline exceeded still maps to deadline_exceeded",
			err: WrapPipelineError(
				&http.Response{StatusCode: http.StatusOK, Body: http.NoBody},
				context.DeadlineExceeded,
				"HTTP request failed",
			),
			op:           OpGetAgent,
			wantCategory: azdext.LocalErrorCategoryInternal,
			wantCode:     CodeDeadlineExceeded,
		},
		{
			name:         "post-2xx response parse error maps to operation_response_parse",
			err:          WrapResponseParse(errors.New("unexpected end of JSON input"), "failed to parse response"),
			op:           OpGetAgent,
			wantCategory: azdext.LocalErrorCategoryInternal,
			wantCode:     OpGetAgent + SuffixResponseParse,
		},
		{
			name: "DNS failure maps to dependency operation_transport",
			err: &url.Error{
				Op:  "Get",
				URL: "https://acct.services.ai.azure.com/agents/my-agent",
				Err: &net.OpError{
					Op:  "dial",
					Net: "tcp",
					Err: &net.DNSError{Err: "no such host", Name: "acct.services.ai.azure.com"},
				},
			},
			op:                     OpGetAgent,
			wantCategory:           azdext.LocalErrorCategoryDependency,
			wantCode:               OpGetAgent + SuffixTransport,
			wantSuggestionPart:     "DNS",
			wantNoSuggestionSubstr: "and retry",
		},
		{
			name: "DNS failure with credential name in URL path stays dependency transport",
			err: &url.Error{
				Op:  "Get",
				URL: "https://acct.services.ai.azure.com/agents/DefaultAzureCredential",
				Err: &net.OpError{
					Op:  "dial",
					Net: "tcp",
					Err: &net.DNSError{Err: "no such host", Name: "acct.services.ai.azure.com"},
				},
			},
			op:                     OpGetAgent,
			wantCategory:           azdext.LocalErrorCategoryDependency,
			wantCode:               OpGetAgent + SuffixTransport,
			wantSuggestionPart:     "DNS",
			wantNoSuggestionSubstr: "azd auth login",
		},
		{
			name: "TLS certificate failure maps to dependency operation_transport",
			err: &url.Error{
				Op:  "Post",
				URL: "https://acct.services.ai.azure.com/agents",
				Err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}},
			},
			op:                     OpCreateAgent,
			wantCategory:           azdext.LocalErrorCategoryDependency,
			wantCode:               OpCreateAgent + SuffixTransport,
			wantSuggestionPart:     "TLS",
			wantNoSuggestionSubstr: "and retry",
		},
		{
			name: "value-typed tls.RecordHeaderError maps to TLS transport suggestion",
			err: &url.Error{
				Op:  "Post",
				URL: "https://acct.services.ai.azure.com/agents",
				Err: tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"},
			},
			op:                     OpCreateAgent,
			wantCategory:           azdext.LocalErrorCategoryDependency,
			wantCode:               OpCreateAgent + SuffixTransport,
			wantSuggestionPart:     "TLS",
			wantNoSuggestionSubstr: "and retry",
		},
		{
			name: "HTTP connection drop maps to dependency operation_transport",
			err: &url.Error{
				Op:  "Post",
				URL: "https://acct.services.ai.azure.com/agents",
				Err: io.ErrUnexpectedEOF,
			},
			op:                     OpCreateAgent,
			wantCategory:           azdext.LocalErrorCategoryDependency,
			wantCode:               OpCreateAgent + SuffixTransport,
			wantSuggestionPart:     "network connection",
			wantNoSuggestionSubstr: "and retry",
		},
		{
			name:         "untyped error preserves fallback internal operation code",
			err:          errors.New("unexpected SDK failure"),
			op:           OpCreateAgent,
			wantCategory: azdext.LocalErrorCategoryInternal,
			wantCode:     OpCreateAgent,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ServiceFromAzure(tt.err, tt.op)
			localErr, ok := errors.AsType[*azdext.LocalError](got)
			require.True(t, ok, "expected *azdext.LocalError, got %T: %v", got, got)
			assert.Equal(t, tt.wantCategory, localErr.Category)
			assert.Equal(t, tt.wantCode, localErr.Code)
			if tt.wantCode == CodeDeadlineExceeded {
				assert.ErrorIs(t, got, context.DeadlineExceeded)
				assert.Contains(t, localErr.Suggestion, "retry")
			}
			if tt.wantSuggestionPart != "" {
				assert.Contains(t, localErr.Suggestion, tt.wantSuggestionPart)
			}
			if tt.wantNoSuggestionSubstr != "" {
				assert.NotContains(t, localErr.Suggestion, tt.wantNoSuggestionSubstr)
			}
		})
	}
}

type fakeTokenCredential struct{}

func (fakeTokenCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "fake-token"}, nil
}

func TestServiceFromAzureReportsMalformedRequestURL(t *testing.T) {
	t.Run("malformed escape", func(t *testing.T) {
		_, err := runtime.NewRequest(t.Context(), http.MethodGet, "https://example.test/%ZZ?sig=fake-signature")
		require.Error(t, err)

		got := ServiceFromAzure(fmt.Errorf("failed to create request: %w", err), OpGetAgent)
		assertInvalidRequestURL(t, got, "fake-signature")
	})

	t.Run("missing scheme", func(t *testing.T) {
		_, err := runtime.NewRequest(t.Context(), http.MethodGet, "example.test/agents/my-agent")
		require.Error(t, err)

		got := ServiceFromAzure(fmt.Errorf("failed to create request: %w", err), OpGetAgent)
		assertInvalidRequestURL(t, got, "")
	})

	t.Run("unsupported scheme", func(t *testing.T) {
		_, err := runtime.NewRequest(t.Context(), http.MethodGet, "ftp://example.test/agents/my-agent")
		require.Error(t, err)

		got := ServiceFromAzure(fmt.Errorf("failed to create request: %w", err), OpGetAgent)
		assertInvalidRequestURL(t, got, "")
	})

	t.Run("non-TLS HTTP endpoint rejected by bearer policy", func(t *testing.T) {
		req, err := runtime.NewRequest(t.Context(), http.MethodGet, "http://example.test/agents/my-agent?sig=fake-signature")
		require.NoError(t, err)

		pipeline := runtime.NewPipeline(
			"test",
			"v1",
			runtime.PipelineOptions{
				PerCall: []policy.Policy{
					runtime.NewBearerTokenPolicy(fakeTokenCredential{}, []string{"https://ai.azure.com/.default"}, nil),
				},
			},
			&policy.ClientOptions{},
		)
		_, err = pipeline.Do(req)
		require.Error(t, err)

		got := ServiceFromAzure(fmt.Errorf("HTTP request failed: %w", err), OpGetAgent)
		assertInvalidRequestURL(t, got, "fake-signature")
	})
}

func assertInvalidRequestURL(t *testing.T, err error, forbiddenSubstr string) {
	t.Helper()
	var localErr *azdext.LocalError
	require.ErrorAs(t, err, &localErr)
	assert.Equal(t, azdext.LocalErrorCategoryValidation, localErr.Category)
	assert.Equal(t, CodeInvalidParameter, localErr.Code)
	assert.Contains(t, localErr.Message, "invalid request URL")
	assert.Contains(t, localErr.Suggestion, "endpoint")
	if forbiddenSubstr != "" {
		assert.NotContains(t, localErr.Message, forbiddenSubstr)
	}
}

func TestServiceFromAzureRedactsMultipleURLsWithOverlappingParts(t *testing.T) {
	t.Run("earlier URL username overlaps later URL host with encoded SAS", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials test multi-URL redaction.
		err := errors.New(
			"primary https://acct:fake-password@host1.test/a failed for acct; " +
				"fallback https://acct.blob.core.windows.net/c/b?sig=fake%2B-sig%3D%3D&sv=2024-01 failed",
		)

		got := ServiceFromAzure(err, OpCreateAgent)
		msg := azdext.ErrorMessage(got)

		for _, secret := range []string{"fake-password", "sig=", "fake%2B-sig%3D%3D", "fake+-sig==", "sv=2024-01"} {
			assert.NotContains(t, msg, secret, "leaked %q in %q", secret, msg)
		}
		assert.Contains(t, msg, "https://host1.test/a")
		assert.Contains(t, msg, "failed for [redacted];")
		assert.Contains(t, msg, "https://acct.blob.core.windows.net/c/b")
	})

	t.Run("earlier URL username equals scheme before later URL", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials test multi-URL redaction.
		err := &url.Error{
			Op:  "Get",
			URL: "https://https:fake-password@host1.test/a",
			Err: errors.New("redirect https://host2.test/b?sig=fake%2B-sig%3D%3D#frag-secret"),
		}

		got := ServiceFromAzure(err, OpGetAgent)
		msg := azdext.ErrorMessage(got)

		for _, secret := range []string{"fake-password", "sig=", "fake%2B-sig%3D%3D", "frag-secret"} {
			assert.NotContains(t, msg, secret, "leaked %q in %q", secret, msg)
		}
		assert.Contains(t, msg, "https://host1.test/a")
		assert.Contains(t, msg, "https://host2.test/b")
	})

	t.Run("malformed nested URL prefix does not break later URL redaction", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials test multi-URL redaction.
		err := &url.Error{
			Op:  "Get",
			URL: "https://svc-user:fake-cred@host1.test/%ZZ",
			Err: errors.New("see https://svc-user:fake-cred@host1.test/%ZZ?sig=fake%2B-sig%3D%3D"),
		}

		got := ServiceFromAzure(err, OpGetAgent)
		msg := azdext.ErrorMessage(got)

		for _, secret := range []string{"svc-user", "fake-cred", "sig=", "fake%2B-sig%3D%3D"} {
			assert.NotContains(t, msg, secret, "leaked %q in %q", secret, msg)
		}
	})

	t.Run("RedactText redacts multiple URLs in place", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials test RedactText.
		input := `{"error":"see \"https://acct:fake-pw@host1.test/a\" and hTtPs://acct.blob.core.windows.net/c/b?sig=fake%2B-sig%3D%3D."}`
		got := RedactText(input)

		assert.Equal(
			t,
			`{"error":"see \"https://host1.test/a\" and https://acct.blob.core.windows.net/c/b."}`,
			got,
		)
	})
}

func TestServiceFromAzureRedactsMixedCaseURLInResponse(t *testing.T) {
	//nolint:gosec // Synthetic credentials intentionally exercise URL redaction.
	const reportedURL = "hTtPs://test-user:test-password@example.test/source?sig=fake-signature#fake-fragment"
	err := runtime.NewResponseError(&http.Response{
		StatusCode: http.StatusBadRequest,
		Status:     "400 Bad Request",
		Body: io.NopCloser(strings.NewReader(
			`{"error":{"code":"InvalidRequest","message":"Could not access ` + reportedURL + `"}}`,
		)),
	})

	got := ServiceFromAzure(err, OpCreateAgent)

	var serviceErr *azdext.ServiceError
	require.ErrorAs(t, got, &serviceErr)
	assert.Contains(t, serviceErr.Message, "example.test/source")
	for _, value := range []string{"test-user", "test-password", "fake-signature", "fake-fragment"} {
		assert.NotContains(t, serviceErr.Message, value)
	}
}

func TestServiceFromAzureRedactsJSONEscapedAndNonJSONResponses(t *testing.T) {
	t.Run("JSON response with escaped URLs and nested JSON", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for escaped URL test.
		body := `{"error":{"code":"InvalidRequest",` +
			`"message":"primary https:\/\/svc-user:fake-pw1@host1.test\/a\u003fsig=sig-one\u0023frag-one; ` +
			`unicode https:\u002f\u002fsvc-user:fake-pw2\u0040host2.test/b\u003fsig=sig-two\u0026sv=2024; ` +
			`hex-scheme \u0068ttps://svc-user:fake-pw3@host3.test/c?sig=sig-three; ` +
			`fallback https://svc-user.blob.core.windows.net/c/b?sig=sig-four",` +
			`"detail":"upstream {\"url\":\"https:\\/\\/svc-user:fake-pw4@host4.test\\/d\\u003fsig=sig-five\"}"}}`
		err := runtime.NewResponseError(&http.Response{
			StatusCode: http.StatusBadRequest,
			Status:     "400 Bad Request",
			Header:     http.Header{"X-Ms-Request-Id": {"req-json-1"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		})

		got := ServiceFromAzure(err, OpCreateAgent)

		var serviceErr *azdext.ServiceError
		require.ErrorAs(t, got, &serviceErr)
		assert.Contains(t, serviceErr.Message, "REQUEST ID: req-json-1")
		assert.Contains(t, serviceErr.Message, "https://host1.test/a")
		assert.Contains(t, serviceErr.Message, "https://host2.test/b")
		assert.Contains(t, serviceErr.Message, "https://host3.test/c")
		assert.Contains(t, serviceErr.Message, "https://host4.test/d")
		assert.Contains(t, serviceErr.Message, "https://svc-user.blob.core.windows.net/c/b")
		for _, secret := range []string{
			"fake-pw1", "fake-pw2", "fake-pw3", "fake-pw4",
			"sig-one", "sig-two", "sig-three", "sig-four", "sig-five",
			"frag-one", "sv=2024",
		} {
			assert.NotContains(t, serviceErr.Message, secret)
		}
	})

	t.Run("non-JSON response body is omitted with safe metadata", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for non-JSON test.
		body := `{"error":{"message":"truncated https:\/\/acct:fake-pw@example.test\/pkg\u003fsig=leaked-sig`
		err := runtime.NewResponseError(&http.Response{
			StatusCode: http.StatusBadGateway,
			Status:     "502 Bad Gateway",
			Header:     http.Header{"X-Ms-Request-Id": {"req-502-xyz"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		})

		got := ServiceFromAzure(err, OpGetAgent)

		var serviceErr *azdext.ServiceError
		require.ErrorAs(t, got, &serviceErr)
		assert.Contains(t, serviceErr.Message, "RESPONSE 502: 502 Bad Gateway")
		assert.Contains(t, serviceErr.Message, "REQUEST ID: req-502-xyz")
		assert.Contains(t, serviceErr.Message, "Response body omitted (non-JSON)")
		for _, secret := range []string{"fake-pw", "leaked-sig", "example.test"} {
			assert.NotContains(t, serviceErr.Message, secret)
		}
	})

	t.Run("RedactText redacts JSON-escaped URLs and delimiter escapes", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for escaped URL test.
		input := `{"msg":"a https:\/\/u1:p1@h1.test\/p\u003F` + `sig=s1\u0020` +
			`\u0068` + `tt` + `ps:\/\/u2:p2@h2.test\/q\u0023f2\u0020` +
			`\u0048\u0054\u0054\u0050\u0053\u003a\u002f\u002fu3:p3@h3.test/r?sig=s3\n` +
			`\\u0068` + `tt` + `ps:\\/\\/u4:p4@h4.test\\/s\\u003F` + `sig=s4\\nnext"}`
		got := RedactText(input)

		assert.Equal(
			t,
			`{"msg":"a https://h1.test/p\u0020https://h2.test/q\u0020https://h3.test/r\nhttps://h4.test/s\\nnext"}`,
			got,
		)
		for _, secret := range []string{"u1", "p1", "s1", "u2", "p2", "f2", "u3", "p3", "s3", "u4", "p4", "s4"} {
			assert.NotContains(t, got, secret)
		}
	})

	t.Run("decodeJSONEscapedURL handles valid escapes and rejects malformed inputs", func(t *testing.T) {
		validCases := []struct {
			name  string
			input string
			want  string
		}{
			{
				name:  "single escaped URL",
				input: `https:\/\/example.test\/a\u003Fb=1`,
				want:  `https://example.test/a?b=1`,
			},
			{
				name:  "double escaped URL",
				input: `https:\\/\\/example.test\\/a\\u003Fb=1`,
				want:  `https://example.test/a?b=1`,
			},
			{
				name:  "UTF-16 surrogate pair",
				input: `https:\/\/example.test\/\uD83D\uDE00`,
				want:  "https://example.test/\U0001F600",
			},
		}
		for _, tc := range validCases {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := decodeJSONEscapedURL(tc.input)
				require.True(t, ok)
				assert.Equal(t, tc.want, got)
			})
		}

		invalidCases := []struct {
			name  string
			input string
		}{
			{name: "unescaped quote", input: `https://example.test/"\/a`},
			{name: "escaped quote", input: `https:\/\/example.test\/\"a`},
			{name: "double escaped quote", input: `https:\/\/example.test\/\u005cu0022a`},
			{name: "unescaped control char", input: "https:\\/\\/example.test/\x01"},
			{name: "trailing backslash", input: `https://example.test/\`},
			{name: "unknown escape", input: `https://example.test/\x20`},
			{name: "short unicode escape", input: `https://example.test/\u003`},
			{name: "invalid hex digit", input: `https://example.test/\u003G`},
			{name: "lone high surrogate", input: `https://example.test/\uD83D`},
			{name: "lone low surrogate", input: `https://example.test/\uDE00`},
			{name: "high surrogate without low pair", input: `https://example.test/\uD83D\u0041`},
			{name: "leftover backslash after two passes", input: `https://example.test/\\\\\\a`},
		}
		for _, tc := range invalidCases {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := decodeJSONEscapedURL(tc.input)
				assert.False(t, ok)
				assert.Empty(t, got)
			})
		}
	})

	t.Run("punctuation-separated URLs are sanitized independently", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for punctuation-separated URL regression.
		cases := []struct {
			name    string
			input   string
			want    string
			secrets []string
		}{
			{
				name:    "comma separated",
				input:   "see https://one.test/a,https://u:fake-pass@two.test/b?sig=fake-sig",
				want:    "see https://one.test/a,https://two.test/b",
				secrets: []string{"fake-pass", "sig=", "fake-sig"},
			},
			{
				name:    "semicolon separated with fragment",
				input:   "see https://one.test/a;https://u:fake-pass@two.test/b?sig=fake-sig#frag-secret",
				want:    "see https://one.test/a;https://two.test/b",
				secrets: []string{"fake-pass", "sig=", "fake-sig", "frag-secret"},
			},
			{
				name:    "first URL has query before comma-separated second URL",
				input:   "see https://one.test/a?k=first-secret,https://u:fake-pass@two.test/b?sig=fake-sig",
				want:    "see https://one.test/a,https://two.test/b",
				secrets: []string{"first-secret", "fake-pass", "sig=", "fake-sig"},
			},
			{
				name:    "JSON-escaped comma-separated URLs",
				input:   `see https:\/\/one.test\/a,https:\/\/u:fake-pass@two.test\/b\u003fsig=fake-sig`,
				want:    "see https://one.test/a,https://two.test/b",
				secrets: []string{"fake-pass", "sig=", "fake-sig"},
			},
			{
				name:    "query parameter holding nested URL strips entire query",
				input:   "see https://one.test/a?next=https://u:fake-pass@two.test/b?sig=fake-sig",
				want:    "see https://one.test/a",
				secrets: []string{"fake-pass", "sig=", "fake-sig", "two.test"},
			},
		}

		for _, tt := range cases {
			t.Run(tt.name, func(t *testing.T) {
				got := RedactText(tt.input)
				assert.Equal(t, tt.want, got)
				for _, secret := range tt.secrets {
					assert.NotContains(t, got, secret)
				}

				classified := ServiceFromAzure(
					errors.New(tt.input+" failed for fake-pass and fake-sig"),
					OpCreateAgent,
				)
				msg := azdext.ErrorMessage(classified)
				for _, secret := range tt.secrets {
					assert.NotContains(t, msg, secret, "leaked %q in %q", secret, msg)
				}
			})
		}
	})

	t.Run("literal and escaped apostrophes inside URLs do not leak credentials or queries", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for apostrophe URL regression.
		cases := []struct {
			name    string
			input   string
			want    string
			secrets []string
		}{
			{
				name:    "literal apostrophe in path with query",
				input:   "fetch https://host.test/o'brien?sig=fake-secret failed",
				want:    "fetch https://host.test/o'brien failed",
				secrets: []string{"sig=", "fake-secret"},
			},
			{
				name:    "literal apostrophe in userinfo",
				input:   "fetch https://o'brien:fake-password@host.test/ failed",
				want:    "fetch https://host.test/ failed",
				secrets: []string{"o'brien", "fake-password"},
			},
			{
				name:    "escaped apostrophe in path with query",
				input:   `fetch https:\/\/host.test\/o\u0027brien\u003fsig=fake-secret failed`,
				want:    "fetch https://host.test/o'brien failed",
				secrets: []string{"sig=", "fake-secret"},
			},
			{
				name:    "escaped apostrophe in userinfo",
				input:   `fetch https:\/\/o\u0027brien:fake-password@host.test\/ failed`,
				want:    "fetch https://host.test/ failed",
				secrets: []string{"o'brien", "fake-password"},
			},
			{
				name:    "single-quoted URL preserves outer quotes and strips query",
				input:   "fetch 'https://host.test/o'brien?sig=fake-secret' failed",
				want:    "fetch 'https://host.test/o'brien' failed",
				secrets: []string{"sig=", "fake-secret"},
			},
		}

		for _, tt := range cases {
			t.Run(tt.name, func(t *testing.T) {
				got := RedactText(tt.input)
				assert.Equal(t, tt.want, got)
				for _, secret := range tt.secrets {
					assert.NotContains(t, got, secret)
				}

				classified := ServiceFromAzure(errors.New(tt.input), OpGetAgent)
				msg := azdext.ErrorMessage(classified)
				for _, secret := range tt.secrets {
					assert.NotContains(t, msg, secret, "leaked %q in %q", secret, msg)
				}
			})
		}

		// Also verify through JSON response error decoding.
		//nolint:gosec // Synthetic credentials for apostrophe test.
		body := `{"error":{"code":"InvalidRequest","message":` +
			`"failed https:\/\/host.test\/o\u0027brien\u003fsig=fake-secret and ` +
			`https:\/\/d\u0027angelo:fake-password@host.test\/"}}`
		respErr := runtime.NewResponseError(&http.Response{
			StatusCode: http.StatusBadRequest,
			Status:     "400 Bad Request",
			Body:       io.NopCloser(strings.NewReader(body)),
		})
		msg := azdext.ErrorMessage(ServiceFromAzure(respErr, OpCreateAgent))
		assert.Contains(t, msg, "https://host.test/o'brien")
		assert.Contains(t, msg, "https://host.test/")
		for _, secret := range []string{"sig=", "fake-secret", "d'angelo", "fake-password"} {
			assert.NotContains(t, msg, secret)
		}
	})

	t.Run("JSON credentials fields are masked across auth types", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for JSON masking test.
		body := `{"error":{"code":"InvalidCredentials","message":"rejected my-sas-sig",` +
			`"credentialType":"ApiKey",` +
			`"credentials":{"type":"ApiKey","key":"fake-api-key"},` +
			`"customCredentials":{"type":"CustomKeys","my-key":"fake-custom-secret"},` +
			`"sasCredentials":{"type":"SAS","sas":"https://acct.blob.core.windows.net/c?sig=my-sas-sig"},` +
			`"emptyCredentials":null}}`
		respErr := runtime.NewResponseError(&http.Response{
			StatusCode: http.StatusBadRequest,
			Status:     "400 Bad Request",
			Body:       io.NopCloser(strings.NewReader(body)),
		})
		msg := azdext.ErrorMessage(ServiceFromAzure(respErr, OpListFoundryConnections))
		assert.Contains(t, msg, `"code": "InvalidCredentials"`)
		assert.Contains(t, msg, `"credentialType": "ApiKey"`)
		assert.Contains(t, msg, `"credentials": "REDACTED"`)
		assert.Contains(t, msg, `"customCredentials": "REDACTED"`)
		assert.Contains(t, msg, `"sasCredentials": "REDACTED"`)
		assert.Contains(t, msg, `"emptyCredentials": null`)
		for _, secret := range []string{"fake-api-key", "fake-custom-secret", "my-key", "my-sas-sig"} {
			assert.NotContains(t, msg, secret)
		}
	})

	t.Run("clean first URL followed by JSON delimiter escape still redacts trailing URL", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for clean-first-URL delimiter escape regression.
		cases := []struct {
			name  string
			input string
			want  string
		}{
			{
				name:  "newline escape",
				input: `https://ok.test/a\nhttps://user:fake-pw@h2.test/b?sig=fake-secret`,
				want:  `https://ok.test/a\nhttps://h2.test/b`,
			},
			{
				name:  "unicode space escape",
				input: `https://ok.test/a\u0020https://user:fake-pw@h2.test/b?sig=fake-secret`,
				want:  `https://ok.test/a\u0020https://h2.test/b`,
			},
			{
				name:  "double-escaped newline",
				input: `https://ok.test/a\\nhttps://user:fake-pw@h2.test/b?sig=fake-secret`,
				want:  `https://ok.test/a\\nhttps://h2.test/b`,
			},
		}

		for _, tt := range cases {
			t.Run(tt.name, func(t *testing.T) {
				got := RedactText(tt.input)
				assert.Equal(t, tt.want, got)
				for _, secret := range []string{"user", "fake-pw", "sig=", "fake-secret"} {
					assert.NotContains(t, got, secret)
				}

				classified := ServiceFromAzure(errors.New(tt.input), OpGetAgent)
				msg := azdext.ErrorMessage(classified)
				assert.Contains(t, msg, tt.want)
				for _, secret := range []string{"user", "fake-pw", "sig=", "fake-secret"} {
					assert.NotContains(t, msg, secret)
				}
			})
		}
	})

	t.Run("JSON response body masks connection-string properties and scrubs connection strings in text", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for JSON connection-string regression.
		body := `{"connectionString":"Endpoint=sb://top.servicebus.windows.net/;SharedAccessKey=top-secret-key",` +
			`"CONNECTION_STRING":"Endpoint=sb://upper.servicebus.windows.net/",` +
			`"primary_connection_string":"DefaultEndpointsProtocol=https;AccountName=a;AccountKey=acct-secret==",` +
			`"error":{"code":"InvalidConfig",` +
			`"message":"failed Endpoint=sb://msg.servicebus.windows.net/;SharedAccessKeyName=Root;SharedAccessKey=msg-secret-key== and ` +
			`Server=tcp:db.database.windows.net,1433;Database=app;User=admin;Password=sql-secret-pass; ` +
			`(keeping Content-Type: application/json; charset=utf-8 and Endpoint=sb://ns/;EntityPath=queue)",` +
			`"details":[{"secondaryConnectionString":"Endpoint=sb://nested.servicebus.windows.net/;SharedAccessKey=nested-secret",` +
			`"nestedJson":"{\"connectionString\":\"Endpoint=sb://inner.servicebus.windows.net/;SharedAccessKey=inner-secret\"}"}]}}`

		respErr := runtime.NewResponseError(&http.Response{
			StatusCode: http.StatusBadRequest,
			Status:     "400 Bad Request",
			Header:     http.Header{"X-Ms-Request-Id": {"req-conn-1"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		})

		got := ServiceFromAzure(respErr, OpCreateAgent)

		var serviceErr *azdext.ServiceError
		require.ErrorAs(t, got, &serviceErr)
		assert.Contains(t, serviceErr.Message, `"connectionString": "REDACTED"`)
		assert.Contains(t, serviceErr.Message, `"CONNECTION_STRING": "REDACTED"`)
		assert.Contains(t, serviceErr.Message, `"primary_connection_string": "REDACTED"`)
		assert.Contains(t, serviceErr.Message, `"secondaryConnectionString": "REDACTED"`)
		assert.Contains(t, serviceErr.Message, "[redacted-connection-string]")
		assert.Contains(t, serviceErr.Message, "Content-Type: application/json; charset=utf-8")
		assert.Contains(t, serviceErr.Message, "Endpoint=sb://ns/;EntityPath=queue")
		for _, secret := range []string{
			"top.servicebus.windows.net", "top-secret-key",
			"upper.servicebus.windows.net",
			"acct-secret==",
			"msg.servicebus.windows.net", "msg-secret-key==",
			"db.database.windows.net", "sql-secret-pass",
			"nested.servicebus.windows.net", "nested-secret",
			"inner.servicebus.windows.net", "inner-secret",
		} {
			assert.NotContains(t, serviceErr.Message, secret, "leaked %q in %q", secret, serviceErr.Message)
		}
	})

	t.Run("residual scrub removes short and percent-encoded secrets", func(t *testing.T) {
		//nolint:gosec // Synthetic test credentials.
		err := errors.New(
			"fetch https://svc%40u:p%40w@host.test/fabric/fragment" +
				"?sig=abc&tok=fake%2b-sig%3d%3d&api-version=v1#xy%2fz " +
				"failed: invalid sig=abc, token abc, raw fake%2b-sig%3d%3d, " +
				"canonical fake%2B-sig%3D%3D, decoded fake+-sig==, " +
				"user svc%40u / p%40w, frag #xy%2fz and xy/z in fabric fragment v1",
		)

		got := ServiceFromAzure(err, OpCreateAgent)
		msg := azdext.ErrorMessage(got)

		assert.Contains(t, msg, "https://host.test/fabric/fragment")
		assert.Contains(t, msg, "in fabric fragment v1")
		for _, secret := range []string{
			"sig=abc", "token abc", "fake%2b-sig%3d%3d", "fake%2B-sig%3D%3D",
			"fake+-sig==", "svc%40u", "svc@u", "p%40w", "p@w",
			"#xy%2fz", "xy%2fz", "xy/z",
		} {
			assert.NotContains(t, msg, secret, "leaked %q in %q", secret, msg)
		}
	})

	t.Run("ResponseError scrubs request URL secrets echoed in JSON body", func(t *testing.T) {
		req, reqErr := http.NewRequest(
			http.MethodGet,
			"https://acct.blob.core.windows.net/c/b?sig=abc&tok=fake%2b-sig%3d%3d&api-version=2025-05-15",
			nil,
		)
		require.NoError(t, reqErr)

		//nolint:gosec // Synthetic test credentials.
		body := `{"error":{"code":"AuthenticationFailed","message":` +
			`"invalid sig=abc or token abc and raw fake%2b-sig%3d%3d in fabric"}}`
		respErr := runtime.NewResponseError(&http.Response{
			StatusCode: http.StatusForbidden,
			Status:     "403 Forbidden",
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		})

		got := ServiceFromAzure(respErr, OpGetAgent)
		msg := azdext.ErrorMessage(got)

		assert.Contains(t, msg, "GET https://acct.blob.core.windows.net/c/b")
		assert.Contains(t, msg, "in fabric")
		for _, secret := range []string{"sig=abc", "token abc", "fake%2b-sig%3d%3d", "fake+-sig=="} {
			assert.NotContains(t, msg, secret, "leaked %q in %q", secret, msg)
		}
	})
}

func TestServiceFromAzureSanitizesAuthenticationFailedRawResponse(t *testing.T) {
	t.Run("non-JSON raw response omits body and does not leak secrets", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for AuthenticationFailedError redaction test.
		req, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			"https://svc-user:req-pw@login.microsoftonline.com/tenant/oauth2/v2.0/token?client_secret=req-secret",
			nil,
		)
		require.NoError(t, err)

		//nolint:gosec // Synthetic credentials for AuthenticationFailedError redaction test.
		authErr := fmt.Errorf("token acquisition failed: %w", &azidentity.AuthenticationFailedError{
			RawResponse: &http.Response{
				StatusCode: http.StatusUnauthorized,
				Status:     "401 Unauthorized",
				Header:     http.Header{"X-Ms-Request-Id": {"req-auth-1"}},
				Body: io.NopCloser(strings.NewReader(
					"<html>auth failed: leaked-auth-secret and client_secret=body-secret</html>",
				)),
				Request: req,
			},
		})

		got := ServiceFromAzure(authErr, OpCreateAgent)

		localErr, ok := errors.AsType[*azdext.LocalError](got)
		require.True(t, ok, "expected *azdext.LocalError, got %T: %v", got, got)
		assert.Equal(t, azdext.LocalErrorCategoryAuth, localErr.Category)
		assert.Equal(t, CodeAuthFailed, localErr.Code)
		assert.Contains(t, localErr.Suggestion, "azd auth login")
		assert.Contains(t, localErr.Message, "POST https://login.microsoftonline.com/tenant/oauth2/v2.0/token")
		assert.Contains(t, localErr.Message, "RESPONSE 401: 401 Unauthorized")
		assert.Contains(t, localErr.Message, "REQUEST ID: req-auth-1")
		assert.Contains(t, localErr.Message, "Response body omitted (non-JSON)")
		for _, secret := range []string{
			"svc-user", "req-pw", "req-secret", "leaked-auth-secret", "body-secret", "<html>",
		} {
			assert.NotContains(t, localErr.Message, secret)
		}
	})

	t.Run("JSON raw response redacts secret URLs and echoed request secrets", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for AuthenticationFailedError redaction test.
		req, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			"https://login.microsoftonline.com/tenant/oauth2/v2.0/token?sig=req-sas-secret",
			nil,
		)
		require.NoError(t, err)

		//nolint:gosec // Synthetic credentials for AuthenticationFailedError redaction test.
		body := `{"error":"invalid_grant","error_description":"cannot reach ` +
			`https:\/\/svc-user:fake-pw@login.example.test\/tok\u003fsig=body-sas-sig#frag-secret ` +
			`for req-sas-secret"}`
		authErr := &azidentity.AuthenticationFailedError{
			RawResponse: &http.Response{
				StatusCode: http.StatusBadRequest,
				Status:     "400 Bad Request",
				Header:     http.Header{"X-Ms-Request-Id": {"req-auth-2"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			},
		}

		got := ServiceFromAzure(authErr, OpGetAgent)

		localErr, ok := errors.AsType[*azdext.LocalError](got)
		require.True(t, ok, "expected *azdext.LocalError, got %T: %v", got, got)
		assert.Equal(t, azdext.LocalErrorCategoryAuth, localErr.Category)
		assert.Equal(t, CodeAuthFailed, localErr.Code)
		assert.Contains(t, localErr.Suggestion, "azd auth login")
		assert.Contains(t, localErr.Message, "POST https://login.microsoftonline.com/tenant/oauth2/v2.0/token")
		assert.Contains(t, localErr.Message, "RESPONSE 400: 400 Bad Request")
		assert.Contains(t, localErr.Message, "REQUEST ID: req-auth-2")
		assert.Contains(t, localErr.Message, `"error": "invalid_grant"`)
		assert.Contains(t, localErr.Message, "https://login.example.test/tok")
		for _, secret := range []string{
			"svc-user", "fake-pw", "sig=", "body-sas-sig", "frag-secret", "req-sas-secret",
		} {
			assert.NotContains(t, localErr.Message, secret)
		}
	})

	t.Run("nil raw response keeps sanitized error message", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for nil RawResponse test.
		authErr := fmt.Errorf(
			"token failed for https://svc-user:fake-pw@login.example.test/tok?sig=url-sig: %w",
			&azidentity.AuthenticationFailedError{},
		)

		got := ServiceFromAzure(authErr, OpCreateAgent)

		localErr, ok := errors.AsType[*azdext.LocalError](got)
		require.True(t, ok, "expected *azdext.LocalError, got %T: %v", got, got)
		assert.Equal(t, azdext.LocalErrorCategoryAuth, localErr.Category)
		assert.Equal(t, CodeAuthFailed, localErr.Code)
		assert.Contains(t, localErr.Suggestion, "azd auth login")
		assert.Contains(t, localErr.Message, "https://login.example.test/tok")
		for _, secret := range []string{"svc-user", "fake-pw", "url-sig"} {
			assert.NotContains(t, localErr.Message, secret)
		}
	})
}

func TestServiceFromAzureRedactsSensitiveURLParts(t *testing.T) {
	u := &url.URL{
		Scheme:   "https",
		User:     url.UserPassword("service-user", "placeholder-cred"),
		Host:     "example.services.ai.azure.com",
		Path:     "/api/projects/proj/agents",
		RawQuery: "sig=sas-token-123&api-version=v1",
		Fragment: "fragment-token",
	}
	rawURL := u.String()
	urlErr := fmt.Errorf("HTTP request failed: %w", &url.Error{
		Op:  "Post",
		URL: rawURL,
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection reset by peer")},
	})

	got := ServiceFromAzure(urlErr, OpCreateAgent)
	localErr, ok := errors.AsType[*azdext.LocalError](got)
	require.True(t, ok)
	assert.Contains(t, localErr.Message, "https://example.services.ai.azure.com/api/projects/proj/agents")
	assert.NotContains(t, localErr.Message, "service-user")
	assert.NotContains(t, localErr.Message, "placeholder-cred")
	assert.NotContains(t, localErr.Message, "sas-token-123")
	assert.NotContains(t, localErr.Message, "fragment-token")

	t.Run("malformed, missing-host, opaque, and quoted URLs fail closed", func(t *testing.T) {
		assert.Equal(t, "agent.yaml", RedactURL("agent.yaml"))
		assert.Equal(t, "/api/projects/proj/agents", RedactURL("/api/projects/proj/agents"))
		assert.Equal(
			t,
			"/api/projects/proj/agents",
			RedactURL("/api/projects/proj/agents?sig=secret-sas-token#fragment-secret"),
		)

		cases := []string{
			"https://svc-user:secret-cred@example.services.ai.azure.com/agents/%ZZ?sig=secret-sas-token#fragment-secret",
			"https://svc-user:secret-cred@/agents?sig=secret-sas-token#fragment-secret",
			"https:svc-user:secret-cred@example.services.ai.azure.com?sig=secret-sas-token#fragment-secret",
			"https://svc-user:secret-cred@example.services.ai.azure.com/agents/\"bad\npath?sig=secret-sas-token#fragment-secret",
		}
		for _, raw := range cases {
			assert.Equal(t, redactedURLPlaceholder, RedactURL(raw), "raw=%q", raw)
			wrapped := fmt.Errorf("HTTP request failed: %w", &url.Error{
				Op:  "Get",
				URL: raw,
				Err: errors.New("connection refused"),
			})
			classified := ServiceFromAzure(wrapped, OpGetAgent)
			msg := azdext.ErrorMessage(classified)
			for _, secret := range []string{"svc-user", "secret-cred", "secret-sas-token", "fragment-secret"} {
				assert.NotContains(t, msg, secret, "raw=%q leaked %q in %q", raw, secret, msg)
			}
		}
	})
}

func TestIsPreSendTransportError_TLSRecordHeaderDistinction(t *testing.T) {
	preHandshakeCases := []struct {
		name string
		err  error
	}{
		{
			name: "value first record not handshake",
			err:  tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"},
		},
		{
			name: "pointer first record not handshake",
			err:  &tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"},
		},
		{
			name: "unsupported SSLv2 handshake",
			err:  tls.RecordHeaderError{Msg: "unsupported SSLv2 handshake received"},
		},
	}
	for _, tt := range preHandshakeCases {
		t.Run("pre-send/"+tt.name, func(t *testing.T) {
			wrapped := &url.Error{Op: "Put", URL: "https://example.test/item", Err: tt.err}
			assert.True(t, IsPreSendTransportError(wrapped))
			localErr, ok := errors.AsType[*azdext.LocalError](ServiceFromAzure(wrapped, OpCreateAgent))
			require.True(t, ok)
			assert.Contains(t, localErr.Suggestion, "TLS proxy")
		})
	}

	postHandshakeCases := []struct {
		name string
		err  error
	}{
		{
			name: "value oversized record",
			err:  tls.RecordHeaderError{Msg: "oversized record received with length 20527"},
		},
		{
			name: "pointer oversized record",
			err:  &tls.RecordHeaderError{Msg: "oversized record received with length 20527"},
		},
		{
			name: "post-handshake record version mismatch",
			err:  tls.RecordHeaderError{Msg: "received record with version 301 when expecting version 303"},
		},
	}
	for _, tt := range postHandshakeCases {
		t.Run("post-handshake/"+tt.name, func(t *testing.T) {
			wrapped := &url.Error{Op: "Put", URL: "https://example.test/item", Err: tt.err}
			assert.False(t, IsPreSendTransportError(wrapped))
			localErr, ok := errors.AsType[*azdext.LocalError](ServiceFromAzure(wrapped, OpCreateAgent))
			require.True(t, ok)
			assert.Contains(t, localErr.Suggestion, "TLS proxy")
		})
	}
}

func TestRedactConnectionStringsAndResidualTextScrubbing(t *testing.T) {
	t.Run("quoted and multi-word connection strings are redacted", func(t *testing.T) {
		//nolint:gosec // Synthetic test credentials.
		cases := []struct {
			name    string
			input   string
			want    string
			secrets []string
		}{
			{
				name:    "single-quoted password",
				input:   "dial Server=db.example.com;Password='fake-single-secret';Encrypt=True failed",
				want:    "dial [redacted-connection-string] failed",
				secrets: []string{"fake-single-secret", "db.example.com"},
			},
			{
				name:    "single-quoted doubled quote and semicolon",
				input:   "dial Server=db.example.com;Password='it''s;still-secret';Encrypt=True failed",
				want:    "dial [redacted-connection-string] failed",
				secrets: []string{"still-secret", "db.example.com"},
			},
			{
				name:    "double-quoted semicolon space and doubled quote",
				input:   `dial Server=db.example.com;Password="fake; ""secret"" with space";Encrypt=True failed`,
				want:    "dial [redacted-connection-string] failed",
				secrets: []string{"secret", "with space", "db.example.com"},
			},
			{
				name:    "JSON-escaped double-quoted value",
				input:   `dial Server=db.example.com;Password=\"json;escaped-secret\";Encrypt=True failed`,
				want:    "dial [redacted-connection-string] failed",
				secrets: []string{"escaped-secret", "db.example.com"},
			},
			{
				name: "multi-word ADO.NET keys",
				input: "dial Data Source=db.example.com;User ID=sa;" +
					"Password='multi-word;secret';Trust Server Certificate=True failed",
				want:    "dial [redacted-connection-string] failed",
				secrets: []string{"multi-word;secret", "db.example.com"},
			},
			{
				name: "storage multi-word account key",
				input: "storage Account Name=acct;Account Key=\"storage;key==\";" +
					"EndpointSuffix=core.windows.net failed",
				want:    "storage [redacted-connection-string] failed",
				secrets: []string{"storage;key==", "acct"},
			},
			{
				name:    "whitespace around equals",
				input:   "dial Server = db.example.com; Password = fake-secret; Encrypt = True failed",
				want:    "dial [redacted-connection-string] failed",
				secrets: []string{"fake-secret", "db.example.com"},
			},
			{
				name:    "unquoted password with internal space before semicolon",
				input:   "dial Server=db.example.com;Password=fake visible-secret-suffix;Encrypt=True failed",
				want:    "dial [redacted-connection-string] failed",
				secrets: []string{"fake", "visible-secret-suffix", "db.example.com"},
			},
			{
				name:    "trailing unquoted password with internal space fails closed",
				input:   "dial Server=db.example.com;Password=fake visible-secret-suffix",
				want:    "dial [redacted-connection-string]",
				secrets: []string{"fake", "visible-secret-suffix", "db.example.com"},
			},
			{
				name: "Application Name with spaces before password",
				input: "dial Server=db.example.com;Application Name=My App;" +
					"Password=fake secret;Encrypt=True failed",
				want:    "dial [redacted-connection-string] failed",
				secrets: []string{"fake secret", "My App", "db.example.com"},
			},
			{
				name: "named SQL instance with backslash",
				input: `dial Server=myhost\INSTANCE1;Database=app;` +
					`Password=fake-secret;Encrypt=True failed`,
				want:    "dial [redacted-connection-string] failed",
				secrets: []string{"fake-secret", "INSTANCE1"},
			},
			{
				name:    "unterminated quoted password fails closed",
				input:   "dial Server=db.example.com;Password='unterminated secret",
				want:    "dial [redacted-connection-string]",
				secrets: []string{"unterminated secret", "db.example.com"},
			},
		}
		for _, tt := range cases {
			t.Run(tt.name, func(t *testing.T) {
				got := RedactText(tt.input)
				assert.Equal(t, tt.want, got)
				for _, secret := range tt.secrets {
					assert.NotContains(t, got, secret)
				}
			})
		}

		//nolint:gosec // Non-secret connection string fixture.
		nonSecret := "Data Source=db.example.com;Initial Catalog=app;Encrypt=True"
		assert.Equal(t, nonSecret, RedactText(nonSecret))

		// Mask raw JSON credentials while keeping null intact.
		//nolint:gosec // Synthetic credentials for raw text test.
		rawJSONCred := `failed {"credentials":{"type":"ApiKey","key":"raw-api-key"},"emptyCredentials":null}`
		gotCred := RedactText(rawJSONCred)
		assert.Equal(t, `failed {"credentials":"REDACTED","emptyCredentials":null}`, gotCred)
		assert.NotContains(t, gotCred, "raw-api-key")
	})

	t.Run("RedactText scrubs echoed URL secrets in other URL paths", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for path scrubbing.
		input := "GET https://acct.services.ai.azure.com/a?sig=super0secret " +
			"redirected to https://acct.services.ai.azure.com/agents/super0secret " +
			"and encoded https://acct.services.ai.azure.com/agents/super%30secret"

		got := RedactText(input)

		assert.Contains(t, got, "https://acct.services.ai.azure.com/a")
		assert.Contains(t, got, "https://acct.services.ai.azure.com/agents/[redacted]")
		assert.Contains(t, got, redactedURLPlaceholder)
		assert.NotContains(t, got, "super0secret")
		assert.NotContains(t, got, "super%30secret")
	})

	t.Run("RedactText scrubs echoed URL secrets outside URL spans", func(t *testing.T) {
		//nolint:gosec // Synthetic test credentials.
		input := "GET https://acct:user-secret@acct.blob.core.windows.net/c/b" +
			"?sv=2024-01-01&sig=echoed-sas-sig#frag-tok " +
			"failed: sig echoed-sas-sig or user user-secret or frag frag-tok invalid"

		got := RedactText(input)

		assert.Contains(t, got, "https://acct.blob.core.windows.net/c/b")
		for _, secret := range []string{"user-secret", "echoed-sas-sig", "frag-tok"} {
			assert.NotContains(t, got, secret)
		}
	})
}

type trackingReadCloser struct {
	r         io.Reader
	bytesRead int
	readCalls int
	err       error
}

func (t *trackingReadCloser) Read(p []byte) (int, error) {
	t.readCalls++
	if t.err != nil {
		return 0, t.err
	}
	n, err := t.r.Read(p)
	t.bytesRead += n
	return n, err
}

func (t *trackingReadCloser) Close() error {
	return nil
}

type lazyWrappedError struct {
	prefix string
	err    error
}

func (e lazyWrappedError) Error() string {
	return e.prefix + e.err.Error()
}

func (e lazyWrappedError) Unwrap() error {
	return e.err
}

func TestRedactionBoundsFailClosed(t *testing.T) {
	t.Run("oversized JSON response body is omitted without draining tail", func(t *testing.T) {
		padding := strings.Repeat("x", maxRedactJSONBodyBytes+4096)
		//nolint:gosec // Synthetic test secret.
		body := `{"error":{"code":"BadRequest","message":"leaked-oversized-secret ` + padding + `"}}`

		cases := []struct {
			name string
			wrap func(body io.ReadCloser) error
		}{
			{
				name: "direct ResponseError",
				wrap: func(body io.ReadCloser) error {
					return &azcore.ResponseError{
						ErrorCode:  "BadRequest",
						StatusCode: http.StatusBadRequest,
						RawResponse: &http.Response{
							StatusCode: http.StatusBadRequest,
							Status:     "400 Bad Request",
							Body:       body,
						},
					}
				},
			},
			{
				name: "wrapped ResponseError",
				wrap: func(body io.ReadCloser) error {
					return lazyWrappedError{
						prefix: "creating agent: ",
						err: &azcore.ResponseError{
							ErrorCode:  "BadRequest",
							StatusCode: http.StatusBadRequest,
							RawResponse: &http.Response{
								StatusCode: http.StatusBadRequest,
								Status:     "400 Bad Request",
								Body:       body,
							},
						},
					}
				},
			},
			{
				name: "direct AuthenticationFailedError",
				wrap: func(body io.ReadCloser) error {
					return &azidentity.AuthenticationFailedError{
						RawResponse: &http.Response{
							StatusCode: http.StatusBadRequest,
							Status:     "400 Bad Request",
							Body:       body,
						},
					}
				},
			},
			{
				name: "wrapped AuthenticationFailedError",
				wrap: func(body io.ReadCloser) error {
					return lazyWrappedError{
						prefix: "acquiring token: ",
						err: &azidentity.AuthenticationFailedError{
							RawResponse: &http.Response{
								StatusCode: http.StatusBadRequest,
								Status:     "400 Bad Request",
								Body:       body,
							},
						},
					}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tracker := &trackingReadCloser{r: strings.NewReader(body)}
				msg := SafeErrorMessage(tc.wrap(tracker))

				assert.Contains(t, msg, "RESPONSE 400: 400 Bad Request")
				assert.Contains(t, msg, "Response body omitted (exceeds redaction limit)")
				assert.NotContains(t, msg, "leaked-oversized-secret")
				assert.Equal(t, maxRedactJSONBodyBytes+1, tracker.bytesRead)
			})
		}
	})

	t.Run("failed response body read is not retried by SafeErrorMessage", func(t *testing.T) {
		for _, name := range []string{"ResponseError", "AuthenticationFailedError"} {
			t.Run(name, func(t *testing.T) {
				tracker := &trackingReadCloser{err: errors.New("stream broken")}
				resp := &http.Response{
					StatusCode: http.StatusBadGateway,
					Status:     "502 Bad Gateway",
					Body:       tracker,
				}
				var err error
				if name == "ResponseError" {
					err = lazyWrappedError{
						prefix: "calling service: ",
						err: &azcore.ResponseError{
							ErrorCode:   "BadGateway",
							StatusCode:  http.StatusBadGateway,
							RawResponse: resp,
						},
					}
				} else {
					err = lazyWrappedError{
						prefix: "acquiring token: ",
						err:    &azidentity.AuthenticationFailedError{RawResponse: resp},
					}
				}

				msg := SafeErrorMessage(err)

				assert.Contains(t, msg, "RESPONSE 502: 502 Bad Gateway")
				assert.Contains(t, msg, "Error reading response body")
				assert.Equal(t, 1, tracker.readCalls)
			})
		}
	})

	t.Run("wrapped bounded ResponseError preserves redacted prefix", func(t *testing.T) {
		//nolint:gosec // Synthetic URL secret for test.
		prefix := "calling https://acct.test/x?sig=prefix-secret: "
		respErr := &azcore.ResponseError{
			ErrorCode:  "BadRequest",
			StatusCode: http.StatusBadRequest,
			RawResponse: &http.Response{
				StatusCode: http.StatusBadRequest,
				Status:     "400 Bad Request",
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"BadRequest"}}`)),
			},
		}

		msg := SafeErrorMessage(fmt.Errorf("%s%w", prefix, respErr))

		assert.Contains(t, msg, "calling https://acct.test/x: ")
		assert.Contains(t, msg, "RESPONSE 400: 400 Bad Request")
		assert.NotContains(t, msg, "prefix-secret")
	})

	t.Run("excessive URL query parameters fail closed without leaking echoed secret", func(t *testing.T) {
		var params []string
		for i := range maxURLQueryParams + 10 {
			params = append(params, fmt.Sprintf("p%d=val-%03d-secret", i, i))
		}
		lateSecret := fmt.Sprintf("val-%03d-secret", maxURLQueryParams+5)
		rawURL := "https://acct.services.ai.azure.com/agents?" + strings.Join(params, "&")

		textOut := RedactText("GET " + rawURL + " echoed " + lateSecret)
		assert.Equal(t, redactedLimitPlaceholder, textOut)
		assert.NotContains(t, textOut, lateSecret)

		urlErr := &url.Error{
			Op:  "Get",
			URL: rawURL,
			Err: errors.New("server rejected " + lateSecret),
		}
		safeMsg := SafeErrorMessage(urlErr)
		assert.Equal(t, redactedLimitPlaceholder, safeMsg)
		assert.NotContains(t, safeMsg, lateSecret)

		req, err := http.NewRequest(http.MethodGet, rawURL, nil)
		require.NoError(t, err)
		respErr := &azcore.ResponseError{
			ErrorCode:  "BadRequest",
			StatusCode: http.StatusBadRequest,
			RawResponse: &http.Response{
				StatusCode: http.StatusBadRequest,
				Status:     "400 Bad Request",
				Request:    req,
				Body: io.NopCloser(strings.NewReader(
					`{"error":{"message":"invalid parameter ` + lateSecret + `"}}`,
				)),
			},
		}
		respMsg := SafeErrorMessage(respErr)
		assert.Contains(t, respMsg, "Response body omitted (exceeds redaction limit)")
		assert.NotContains(t, respMsg, lateSecret)
	})

	t.Run("excessive adjacent clean URLs fail closed iteratively", func(t *testing.T) {
		manyCleanURLs := strings.Repeat("https://a,", 25_000)

		assert.Equal(t, redactedLimitPlaceholder, RedactText(manyCleanURLs))
		assert.Equal(t, redactedLimitPlaceholder, SafeErrorMessage(errors.New(manyCleanURLs)))

		body := `{"error":{"message":"` + manyCleanURLs + `"}}`
		respErr := &azcore.ResponseError{
			ErrorCode:  "BadRequest",
			StatusCode: http.StatusBadRequest,
			RawResponse: &http.Response{
				StatusCode: http.StatusBadRequest,
				Status:     "400 Bad Request",
				Body:       io.NopCloser(strings.NewReader(body)),
			},
		}
		assert.Contains(t, SafeErrorMessage(respErr), "Response body omitted (exceeds redaction limit)")
	})
}

func TestDependencyFromError(t *testing.T) {
	t.Run("preserves wrapped ServiceError", func(t *testing.T) {
		src := &azdext.ServiceError{
			Message:    "list_foundry_connections: 502",
			ErrorCode:  "list_foundry_connections.502",
			StatusCode: http.StatusBadGateway,
		}
		got := DependencyFromError(
			fmt.Errorf("listing connections: %w", src),
			CodeFoundryDependencyNotReady,
			"failed to verify connection",
			"create connection",
		)
		assert.Same(t, src, got)
	})

	t.Run("preserves wrapped LocalError", func(t *testing.T) {
		src := Auth(CodeAuthFailed, "auth failed", "run azd auth login")
		got := DependencyFromError(
			fmt.Errorf("listing connections: %w", src),
			CodeFoundryDependencyNotReady,
			"failed to verify connection",
			"create connection",
		)
		assert.Same(t, src, got)
	})

	t.Run("classifies plain error as dependency with redacted message", func(t *testing.T) {
		//nolint:gosec // Synthetic URL secret for redaction test.
		plain := errors.New("missing at https://acct.test/x?sig=secret-val")
		got := DependencyFromError(
			plain,
			CodeFoundryDependencyNotReady,
			"failed to verify connection",
			"create connection",
		)
		localErr, ok := errors.AsType[*azdext.LocalError](got)
		require.True(t, ok)
		assert.Equal(t, azdext.LocalErrorCategoryDependency, localErr.Category)
		assert.Equal(t, CodeFoundryDependencyNotReady, localErr.Code)
		assert.Equal(t, "create connection", localErr.Suggestion)
		assert.NotContains(t, localErr.Message, "secret-val")
	})
}

func TestFromHostPreservesServiceDetails(t *testing.T) {
	st := status.New(codes.Unknown, "request failed")
	withDetails, err := st.WithDetails(
		&azdext.ServiceErrorDetail{
			ErrorCode:   "AuthorizationFailed",
			StatusCode:  http.StatusForbidden,
			ServiceName: "management.azure.com",
		},
		&azdext.ActionableErrorDetail{
			Suggestion: "request the required role and retry",
		},
	)
	require.NoError(t, err)

	result := FromHost(withDetails.Err(), OpContainerPublish, "container publish failed")

	var serviceErr *azdext.ServiceError
	require.ErrorAs(t, result, &serviceErr)
	assert.Equal(t, "container_publish.AuthorizationFailed", serviceErr.ErrorCode)
	assert.Equal(t, http.StatusForbidden, serviceErr.StatusCode)
	assert.Equal(t, "management.azure.com", serviceErr.ServiceName)
	assert.Equal(t, "request the required role and retry", serviceErr.Suggestion)
	assert.Contains(t, serviceErr.Message, "container publish failed")
}

func TestFromHostPreservesRelayedServiceError(t *testing.T) {
	source := &azdext.ServiceError{
		Message:     "could not get Foundry project",
		ErrorCode:   "get_foundry_project.AuthorizationFailed",
		StatusCode:  http.StatusForbidden,
		ServiceName: "management.azure.com",
		Suggestion:  "request the required role",
		Links: []errorhandler.ErrorLink{{
			URL:   "https://aka.ms/foundry-project-access",
			Title: "Foundry project access",
		}},
	}
	st, err := status.New(codes.Unknown, "container publish failed").WithDetails(azdext.WrapError(source))
	require.NoError(t, err)

	result := FromHost(st.Err(), OpContainerPublish, "container publish failed")

	var serviceErr *azdext.ServiceError
	require.ErrorAs(t, result, &serviceErr)
	assert.Equal(t, source.Message, serviceErr.Message)
	assert.Equal(t, source.ErrorCode, serviceErr.ErrorCode)
	assert.Equal(t, source.StatusCode, serviceErr.StatusCode)
	assert.Equal(t, source.ServiceName, serviceErr.ServiceName)
	assert.Equal(t, source.Suggestion, serviceErr.Suggestion)
	assert.Equal(t, source.Links, serviceErr.Links)
}

func TestFromHostPreservesRelayedLocalError(t *testing.T) {
	source := &azdext.LocalError{
		Message:    "invalid Foundry project resource ID",
		Code:       "invalid_ai_project_id",
		Category:   azdext.LocalErrorCategoryValidation,
		Suggestion: "verify AZURE_AI_PROJECT_ID",
		Links: []errorhandler.ErrorLink{{
			URL:   "https://aka.ms/azd-ai-project-id",
			Title: "Foundry project configuration",
		}},
	}
	st, err := status.New(codes.Unknown, "container publish failed").WithDetails(azdext.WrapError(source))
	require.NoError(t, err)

	result := FromHost(st.Err(), OpContainerPublish, "container publish failed")

	var localErr *azdext.LocalError
	require.ErrorAs(t, result, &localErr)
	assert.Equal(t, source.Message, localErr.Message)
	assert.Equal(t, source.Code, localErr.Code)
	assert.Equal(t, source.Category, localErr.Category)
	assert.Equal(t, source.Suggestion, localErr.Suggestion)
	assert.Equal(t, source.Links, localErr.Links)
}

func TestFromHost_RelayedErrorUsesOuterActionableGuidance(t *testing.T) {
	source := &azdext.ServiceError{
		Message:     "could not get Foundry project",
		ErrorCode:   "get_foundry_project.AuthorizationFailed",
		StatusCode:  http.StatusForbidden,
		ServiceName: "management.azure.com",
		Suggestion:  "request the required role",
		Links: []errorhandler.ErrorLink{{
			URL:   "https://aka.ms/foundry-project-access",
			Title: "Foundry project access",
		}},
	}
	st, err := status.New(codes.Unknown, "container publish failed").WithDetails(
		azdext.WrapError(source),
		&azdext.ActionableErrorDetail{
			Suggestion: "refresh the environment and retry",
			Links: []*azdext.ErrorLink{{
				Url:   "https://aka.ms/azd-env-refresh",
				Title: "Environment refresh",
			}},
		},
	)
	require.NoError(t, err)

	result := FromHost(st.Err(), OpContainerPublish, "container publish failed")

	var serviceErr *azdext.ServiceError
	require.ErrorAs(t, result, &serviceErr)
	assert.Equal(t, source.ErrorCode, serviceErr.ErrorCode)
	assert.Equal(t, "refresh the environment and retry", serviceErr.Suggestion)
	assert.Equal(t, []errorhandler.ErrorLink{{
		URL:   "https://aka.ms/azd-env-refresh",
		Title: "Environment refresh",
	}}, serviceErr.Links)
}

func TestFromHost_PrioritizesCancellationAndAuthentication(t *testing.T) {
	relayed := azdext.WrapError(&azdext.LocalError{
		Message:  "invalid project",
		Code:     "invalid_ai_project_id",
		Category: azdext.LocalErrorCategoryValidation,
	})

	t.Run("cancellation", func(t *testing.T) {
		st, err := status.New(codes.Canceled, "cancelled").WithDetails(relayed)
		require.NoError(t, err)

		result := FromHost(st.Err(), OpContainerPublish, "container publish failed")

		var localErr *azdext.LocalError
		require.ErrorAs(t, result, &localErr)
		assert.Equal(t, azdext.LocalErrorCategoryUser, localErr.Category)
		assert.Equal(t, CodeCancelled, localErr.Code)
	})

	t.Run("authentication", func(t *testing.T) {
		st, err := status.New(codes.Unauthenticated, "not logged in").WithDetails(relayed)
		require.NoError(t, err)

		result := FromHost(st.Err(), OpContainerPublish, "container publish failed")

		var localErr *azdext.LocalError
		require.ErrorAs(t, result, &localErr)
		assert.Equal(t, azdext.LocalErrorCategoryAuth, localErr.Category)
		assert.Equal(t, CodeNotLoggedIn, localErr.Code)
	})
}

func TestInternalFromErrorPreservesStructuredError(t *testing.T) {
	expected := &azdext.LocalError{
		Message:  "missing dependency",
		Code:     "missing_dependency",
		Category: azdext.LocalErrorCategoryDependency,
	}

	assert.Same(t, expected, InternalFromError(expected, OpContainerPackage, "code packaging failed"))
}

func TestFromAiService(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		fallbackCode string
		wantCategory azdext.LocalErrorCategory
		wantCode     string
	}{
		{
			name:         "Unauthenticated returns Auth with not_logged_in",
			err:          status.Error(codes.Unauthenticated, "not logged in, run `azd auth login` to login"),
			fallbackCode: "model_catalog_failed",
			wantCategory: azdext.LocalErrorCategoryAuth,
			wantCode:     CodeNotLoggedIn,
		},
		{
			name:         "Unauthenticated returns Auth with login_expired",
			err:          status.Error(codes.Unauthenticated, "AADSTS70043: token expired\nlogin expired, run `azd auth login`"),
			fallbackCode: "model_catalog_failed",
			wantCategory: azdext.LocalErrorCategoryAuth,
			wantCode:     CodeLoginExpired,
		},
		{
			name:         "Unauthenticated returns Auth with generic auth_failed",
			err:          status.Error(codes.Unauthenticated, "insufficient permissions for this operation"),
			fallbackCode: "model_catalog_failed",
			wantCategory: azdext.LocalErrorCategoryAuth,
			wantCode:     CodeAuthFailed,
		},
		{
			name:         "Other gRPC error returns Internal",
			err:          status.Error(codes.InvalidArgument, "missing subscription"),
			fallbackCode: "model_catalog_failed",
			wantCategory: azdext.LocalErrorCategoryInternal,
			wantCode:     "model_catalog_failed",
		},
		{
			name:         "Canceled returns User cancellation",
			err:          status.Error(codes.Canceled, "cancelled"),
			fallbackCode: "model_catalog_failed",
			wantCategory: azdext.LocalErrorCategoryUser,
			wantCode:     CodeCancelled,
		},
		{
			name:         "Nil returns nil",
			err:          nil,
			fallbackCode: "test",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := FromAiService(tt.err, tt.fallbackCode)
			if tt.err == nil {
				assert.Nil(t, result)
				return
			}

			var localErr *azdext.LocalError
			require.ErrorAs(t, result, &localErr)
			assert.Equal(t, tt.wantCategory, localErr.Category)
			assert.Equal(t, tt.wantCode, localErr.Code)
		})
	}
}

func TestFromPrompt(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		contextMsg   string
		wantCategory azdext.LocalErrorCategory
		wantCode     string
		wantContain  string
	}{
		{
			name:         "Auth error returns structured Auth error with context",
			err:          status.Error(codes.Unauthenticated, "not logged in, run `azd auth login` to login"),
			contextMsg:   "failed to prompt for subscription",
			wantCategory: azdext.LocalErrorCategoryAuth,
			wantCode:     CodeNotLoggedIn,
			wantContain:  "failed to prompt for subscription",
		},
		{
			name:         "Login expired returns structured Auth error with context",
			err:          status.Error(codes.Unauthenticated, "AADSTS70043: token expired"),
			contextMsg:   "failed to prompt for location",
			wantCategory: azdext.LocalErrorCategoryAuth,
			wantCode:     CodeLoginExpired,
			wantContain:  "failed to prompt for location",
		},
		{
			name:         "Cancellation returns User error",
			err:          context.Canceled,
			contextMsg:   "subscription selection was cancelled",
			wantCategory: azdext.LocalErrorCategoryUser,
			wantCode:     CodeCancelled,
		},
		{
			name:        "Non-auth error returns wrapped error",
			err:         status.Error(codes.Internal, "server error"),
			contextMsg:  "failed to prompt for subscription",
			wantContain: "failed to prompt for subscription",
		},
		{
			name: "Nil returns nil",
			err:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := FromPrompt(tt.err, tt.contextMsg)
			if tt.err == nil {
				assert.Nil(t, result)
				return
			}

			if tt.wantCategory != "" {
				var localErr *azdext.LocalError
				require.ErrorAs(t, result, &localErr)
				assert.Equal(t, tt.wantCategory, localErr.Category)
				assert.Equal(t, tt.wantCode, localErr.Code)
			}
			if tt.wantContain != "" {
				assert.Contains(t, result.Error(), tt.wantContain)
			}
		})
	}
}

func TestIsPromptRequired(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
		{
			name: "gRPC status with prompt required message",
			err:  status.Error(codes.Unknown, "prompt required"),
			want: true,
		},
		{
			name: "gRPC status with prompt required mixed case",
			err:  status.Error(codes.Unknown, "Prompt Required"),
			want: true,
		},
		{
			name: "plain error wrapping prompt required text",
			err:  errors.New("rpc error: prompt required: Select subscription"),
			want: true,
		},
		{
			name: "unrelated transport error",
			err:  status.Error(codes.Unavailable, "connection refused"),
			want: false,
		},
		{
			name: "auth error",
			err:  status.Error(codes.Unauthenticated, "not logged in"),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsPromptRequired(tt.err))
		})
	}
}
