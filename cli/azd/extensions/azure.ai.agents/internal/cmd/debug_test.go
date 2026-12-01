// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore Chdir

package cmd

import (
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	azcorelog "github.com/Azure/azure-sdk-for-go/sdk/azcore/log"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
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
			"Content-Type: application/json; charset=utf-8\n" +
			"status=400; retry=false and Password=required"

		got := sanitizeDebugLogMessage(azcorelog.EventResponse, input)

		assert.Contains(t, got, "INFO dial failed for [redacted-connection-string] (retrying)")
		assert.Contains(t, got, "WARN storage [redacted-connection-string] and sas [redacted-connection-string]")
		assert.Contains(t, got, "WARN db [redacted-connection-string]")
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
