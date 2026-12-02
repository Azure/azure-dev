// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore Chdir

package cmd

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"azureaiagent/internal/exterrors"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	armClientPolicy "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm/policy"
	armruntime "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm/runtime"
	azcorelog "github.com/Azure/azure-sdk-for-go/sdk/azcore/log"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSanitizeDebugLogMessage(t *testing.T) {
	t.Run("general response log redacts connection strings and URLs", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for redaction test.
		input := "RESPONSE 400 Bad Request\n" +
			"x-ms-request-id: req-12345\n" +
			`{"CONNECTION_STRING": "Endpoint=sb://upper", ` +
			`"connectionString": "Endpoint=sb://camel;SharedAccessKey=camel-secret", ` +
			`"connection_string": "Endpoint=sb://snake;SharedAccessKey=snake-secret", ` +
			`"db_connection_string": "Endpoint=sb://quoted;EntityPath=\"q\";SharedAccessKey=quoted-secret", ` +
			`"primaryConnectionString": "Endpoint=sb://prefixed;SharedAccessKey=prefixed-secret", ` +
			`"error": {"code": "BadRequest", ` +
			`"message": "failed https://acct:fake-pw@host1.test/a, ` +
			`hTtPs://acct.blob.core.windows.net/c/b?sig=fake%2B-sig%3D%3D#frag-token, ` +
			`https:\/\/acct:fake-pw@host2.test\/pkg\u003F` + `sig=esc-sig\u0023esc-frag, ` +
			`and \u0068` + `tt` + `ps:\/\/acct:scheme-pw@host3.test\/path\u003F` + `sig=scheme-sig"}}`

		got := sanitizeDebugLogMessage(azcorelog.EventResponse, input)

		assert.Contains(t, got, "RESPONSE 400 Bad Request")
		assert.Contains(t, got, "x-ms-request-id: req-12345")
		assert.Contains(t, got, `"CONNECTION_STRING": "REDACTED"`)
		assert.Contains(t, got, `"connectionString": "REDACTED"`)
		assert.Contains(t, got, `"connection_string": "REDACTED"`)
		assert.Contains(t, got, `"db_connection_string": "REDACTED"`)
		assert.Contains(t, got, `"primaryConnectionString": "REDACTED"`)
		assert.Contains(t, got, "https://host1.test/a")
		assert.Contains(t, got, "https://acct.blob.core.windows.net/c/b")
		assert.Contains(t, got, "https://host2.test/pkg")
		assert.Contains(t, got, "https://host3.test/path")
		for _, secret := range []string{
			"Endpoint=sb://upper", "Endpoint=sb://camel", "camel-secret",
			"Endpoint=sb://snake", "snake-secret", "Endpoint=sb://quoted",
			"quoted-secret", "Endpoint=sb://prefixed",
			"prefixed-secret", "fake-pw", "scheme-pw", "sig=",
			"fake%2B-sig%3D%3D", "frag-token", "esc-sig", "esc-frag", "scheme-sig",
		} {
			assert.NotContains(t, got, secret)
		}
	})

	t.Run("general non-JSON log redacts raw connection strings", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for raw connection-string redaction test.
		input := "INFO dial failed for " +
			"Endpoint=sb://namespace.servicebus.windows.net/;" +
			"SharedAccessKeyName=RootManageSharedAccessKey;" +
			"SharedAccessKey=abc123secret+/value= (retrying)\n" +
			"WARN storage " +
			"DefaultEndpointsProtocol=https;AccountName=acct;AccountKey=fake-account-key==;" +
			"EndpointSuffix=core.windows.net and sas " +
			"Endpoint=sb://events.servicebus.windows.net/;" +
			"SharedAccessSignature=SharedAccessSignature sr=sb%3A%2F%2Fevents.servicebus.windows.net%2F&" +
			"sig=fake-sas-sig%3D&se=1700000000&skn=Root\n" +
			"WARN db Server=tcp:db.database.windows.net,1433; Database=app; User=admin; " +
			"Password=fake-sql-pass; Encrypt=True;\n" +
			"WARN spaced Server = db2.database.windows.net; Password = fake spaced-pass; Encrypt = True\n" +
			"WARN cred {\"credentials\":{\"type\":\"ApiKey\",\"key\":\"fake-cred-key\"}}\n" +
			"Content-Type: application/json; charset=utf-8\n" +
			"status=400; retry=false and Password=required"

		got := sanitizeDebugLogMessage(azcorelog.EventResponse, input)

		assert.Contains(t, got, "INFO dial failed for [redacted-connection-string] (retrying)")
		assert.Contains(t, got, "WARN storage [redacted-connection-string] and sas [redacted-connection-string]")
		assert.Contains(t, got, "WARN db [redacted-connection-string]")
		assert.Contains(t, got, "WARN spaced [redacted-connection-string]")
		assert.Contains(t, got, `WARN cred {"credentials":"REDACTED"}`)
		assert.Contains(t, got, "Content-Type: application/json; charset=utf-8")
		assert.Contains(t, got, "status=400; retry=false and Password=required")
		for _, secret := range []string{
			"Endpoint=sb://",
			"namespace.servicebus.windows.net",
			"RootManageSharedAccessKey",
			"abc123secret+/value=",
			"fake-account-key==",
			"core.windows.net",
			"events.servicebus.windows.net",
			"fake-sas-sig%3D",
			"db.database.windows.net",
			"fake-sql-pass",
			"db2.database.windows.net",
			"spaced-pass",
			"fake-cred-key",
		} {
			assert.NotContains(t, got, secret)
		}
	})

	t.Run("general non-JSON log preserves semicolon-separated spans without secret keys", func(t *testing.T) {
		input := "INFO routing Endpoint=sb://ns/;EntityPath=queue (ready)"

		got := sanitizeDebugLogMessage(azcorelog.EventRequest, input)

		assert.Equal(t, input, got)
		assert.NotContains(t, got, redactedConnectionStringPlaceholder)
	})

	t.Run("quoted and multi-word connection strings and echoed URL secrets are redacted", func(t *testing.T) {
		//nolint:gosec // Synthetic test credentials.
		input := "WARN sql Server=db.example.test;Password='single;quoted''secret';Encrypt=True\n" +
			"WARN conn Data Source=db.example.test;User ID=sa;" +
			`Password="double;quoted ""secret"" value";Trust Server Certificate=True` + "\n" +
			"WARN url https://acct.blob.core.windows.net/c/b?sig=echoed-debug-sig " +
			"failed: invalid signature echoed-debug-sig"

		got := sanitizeDebugLogMessage(azcorelog.EventRequest, input)

		assert.Contains(t, got, "WARN sql [redacted-connection-string]")
		assert.Contains(t, got, "WARN conn [redacted-connection-string]")
		assert.Contains(t, got, "https://acct.blob.core.windows.net/c/b")
		assert.Contains(t, got, "invalid signature [redacted]")
		for _, secret := range []string{
			"single;quoted",
			"double;quoted",
			"echoed-debug-sig",
		} {
			assert.NotContains(t, got, secret)
		}
	})

	t.Run("retry policy auth error with separators omits raw body", func(t *testing.T) {
		//nolint:gosec // Synthetic test credentials.
		input := "error AzureDeveloperCLICredential authentication failed\n" +
			"POST https://svc:pw@login.microsoftonline.com/tenant/oauth2/v2.0/token?client_secret=retry-secret\n" +
			responseErrorSeparator + "\n" +
			"RESPONSE 401: 401 Unauthorized\n" +
			"ERROR CODE: invalid_client retry-secret\n" +
			responseErrorSeparator + "\n" +
			"<html>raw auth body secret-from-idp</html>\n" +
			responseErrorSeparator

		got := sanitizeDebugLogMessage(azcorelog.EventRetryPolicy, input)

		assert.Contains(t, got, "error AzureDeveloperCLICredential authentication failed")
		assert.Contains(t, got, "POST https://login.microsoftonline.com/tenant/oauth2/v2.0/token")
		assert.Contains(t, got, "RESPONSE 401: 401 Unauthorized")
		assert.Contains(t, got, "[response body omitted]")
		for _, secret := range []string{
			"svc", "pw", "retry-secret", "secret-from-idp", "<html>",
		} {
			assert.NotContains(t, got, secret)
		}
	})

	t.Run("response error fallback omits body without separators", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for fallback test.
		input := "RESPONSE 400: 400 Bad Request\n" +
			"x-ms-request-id: req-fallback-1\n" +
			`{"error":{"message":"https:\/\/acct:fake-pw@host.test\/p\u003f` + `sig=secret"}}`

		got := sanitizeDebugLogMessage(azcorelog.EventResponseError, input)

		assert.Contains(t, got, "RESPONSE 400: 400 Bad Request")
		assert.Contains(t, got, "x-ms-request-id: req-fallback-1")
		assert.Contains(t, got, "[response body omitted]")
		for _, leaked := range []string{"fake-pw", "secret", "host.test"} {
			assert.NotContains(t, got, leaked)
		}
	})

	t.Run("general log sanitizes punctuation-separated adjacent URLs", func(t *testing.T) {
		//nolint:gosec // Synthetic credentials for adjacent URL debug log test.
		input := "endpoints https://one.test/a,https://u:fake-pass@two.test/b?sig=fake-sig"
		got := sanitizeDebugLogMessage(azcorelog.EventRequest, input)
		assert.Equal(t, "endpoints https://one.test/a,https://two.test/b", got)
		for _, secret := range []string{"fake-pass", "sig=", "fake-sig"} {
			assert.NotContains(t, got, secret)
		}
	})
}

func TestSetupDebugLoggingSanitizesStandardLogger(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	// Construct the response error before enabling debug logging so only
	// Go's standard logger writes to the debug file.
	//nolint:gosec // Synthetic credentials for standard logger response-error regression.
	reqURL, err := url.Parse("https://req-user:req-pw@example.test/teams/package?sig=req-sig#req-frag")
	require.NoError(t, err)
	//nolint:gosec // Synthetic credentials for standard logger response-error regression.
	body := `{"error":{"code":"BadRequest","message":"secret body https://acct:fake-pw@example.test/pkg?sig=body-sig"}}`
	respErr := runtime.NewResponseError(&http.Response{
		StatusCode: http.StatusBadRequest,
		Status:     "400 Bad Request",
		Header:     http.Header{"X-Ms-Request-Id": {"req-std-123"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request: &http.Request{
			Method: http.MethodGet,
			URL:    reqURL,
		},
	})

	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.Bool("debug", true, "")

	cleanup := setupDebugLogging(flags)
	t.Cleanup(cleanup)

	log.Printf("postdeploy: Teams app packaging raw failed: %v", respErr)
	log.Printf("postdeploy: Teams app packaging safe failed: %s", exterrors.SafeErrorMessage(respErr))
	//nolint:gosec // Synthetic credentials for standard logger redaction regression.
	log.Printf(
		"connect failed: %s and %s",
		"Endpoint=sb://ns.servicebus.windows.net/;SharedAccessKey=fake-key==",
		"https://one.test/a,https://u:fake-pass@two.test/b?sig=fake-sig",
	)

	cleanup()

	matches, err := filepath.Glob(filepath.Join(tmpDir, "azd-ai-agents-*.log"))
	require.NoError(t, err)
	require.Len(t, matches, 1)

	logBytes, err := os.ReadFile(matches[0])
	require.NoError(t, err)
	logText := string(logBytes)

	assert.Contains(t, logText, "GET https://example.test/teams/package")
	assert.Contains(t, logText, "400 Bad Request")
	assert.Contains(t, logText, "ERROR CODE: BadRequest")
	assert.Contains(t, logText, "REQUEST ID: req-std-123")
	assert.Contains(t, logText, "[response body omitted]")
	assert.Contains(t, logText, "[redacted-connection-string]")
	assert.Contains(t, logText, "https://one.test/a,https://two.test/b")
	for _, secret := range []string{
		"req-user", "req-pw", "req-sig", "req-frag",
		"secret body", "fake-pw", "body-sig",
		"ns.servicebus.windows.net", "fake-key==",
		"fake-pass", "fake-sig", "sig=",
	} {
		assert.NotContains(t, logText, secret)
	}
}

func TestSetupDebugLoggingOmitsResponseErrorBody(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.Bool("debug", true, "")

	cleanup := setupDebugLogging(flags)
	t.Cleanup(cleanup)

	//nolint:gosec // Synthetic credentials test SDK response logging.
	reqURL, err := url.Parse("https://req-user:req-pw@example.test/agents?sig=req-sig#req-frag")
	require.NoError(t, err)
	//nolint:gosec // Synthetic credentials test SDK response logging.
	body := `{"error":{"code":"BadRequest","message":"cannot fetch ` +
		`https:\/\/acct:fake-pw@example.test\/pkg\u003f` + `sig=fake%2B-sig%3D%3D\u0023frag-secret ` +
		`and https:\u002f\u002f` + `acct:fake-pw2@example.test/pkg2?sig=other-sig"}}`
	resp := &http.Response{
		StatusCode: http.StatusBadRequest,
		Status:     "400 Bad Request",
		Header:     http.Header{"X-Ms-Request-Id": {"req-abc-123"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request: &http.Request{
			Method: http.MethodPost,
			URL:    reqURL,
		},
	}
	_ = runtime.NewResponseError(resp)

	cleanup()

	matches, err := filepath.Glob(filepath.Join(tmpDir, "azd-ai-agents-*.log"))
	require.NoError(t, err)
	require.Len(t, matches, 1)

	logBytes, err := os.ReadFile(matches[0])
	require.NoError(t, err)
	logText := string(logBytes)

	assert.Contains(t, logText, "POST https://example.test/agents")
	assert.Contains(t, logText, "400 Bad Request")
	assert.Contains(t, logText, "ERROR CODE: BadRequest")
	assert.Contains(t, logText, "[response body omitted]")
	for _, secret := range []string{
		"req-user", "req-pw", "req-sig", "req-frag",
		"fake-pw", "fake-pw2", "sig=", "fake%2B-sig%3D%3D",
		"other-sig", "frag-secret", "cannot fetch", "example.test/pkg",
	} {
		assert.NotContains(t, logText, secret)
	}
}

type failingAuthCredential struct {
	err error
}

func (f failingAuthCredential) GetToken(
	_ context.Context,
	_ policy.TokenRequestOptions,
) (azcore.AccessToken, error) {
	return azcore.AccessToken{}, f.err
}

func TestSetupDebugLoggingOmitsARMAuthRetryBody(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.Bool("debug", true, "")

	cleanup := setupDebugLogging(flags)
	t.Cleanup(cleanup)

	//nolint:gosec // Synthetic credentials test ARM retry logging.
	tokenURL, err := url.Parse(
		"https://svc-user:svc-pw@login.microsoftonline.com/tenant/oauth2/v2.0/token?client_secret=arm-secret",
	)
	require.NoError(t, err)

	//nolint:gosec // Synthetic HTML body tests raw body omission.
	authResp := &http.Response{
		StatusCode: http.StatusUnauthorized,
		Status:     "401 Unauthorized",
		Header:     http.Header{"X-Ms-Request-Id": {"req-arm-auth-1"}},
		Body: io.NopCloser(strings.NewReader(
			"<html>idp failure with leaked-idp-token</html>",
		)),
		Request: &http.Request{
			Method: http.MethodPost,
			URL:    tokenURL,
		},
	}
	cred := failingAuthCredential{
		err: &azidentity.AuthenticationFailedError{
			RawResponse: authResp,
		},
	}

	pipeline, err := armruntime.NewPipeline(
		"test-module",
		"v0.0.1",
		cred,
		runtime.PipelineOptions{},
		&armClientPolicy.ClientOptions{
			ClientOptions: policy.ClientOptions{
				Retry: policy.RetryOptions{MaxRetries: -1},
			},
		},
	)
	require.NoError(t, err)

	req, err := runtime.NewRequest(
		t.Context(),
		http.MethodGet,
		"https://management.azure.com/subscriptions/sub-1?api-version=2022-12-01",
	)
	require.NoError(t, err)
	_, err = pipeline.Do(req)
	require.Error(t, err)

	cleanup()

	matches, err := filepath.Glob(filepath.Join(tmpDir, "azd-ai-agents-*.log"))
	require.NoError(t, err)
	require.Len(t, matches, 1)

	logBytes, err := os.ReadFile(matches[0])
	require.NoError(t, err)
	logText := string(logBytes)

	assert.Contains(t, logText, "[response body omitted]")
	for _, secret := range []string{
		"svc-user", "svc-pw", "arm-secret", "leaked-idp-token", "<html>",
	} {
		assert.NotContains(t, logText, secret)
	}
}
