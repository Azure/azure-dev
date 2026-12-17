// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package azdext

import (
	"sync"
	"testing"

	v1beta "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"
)

const (
	testTraceId = "68f1c4f4ef5346e69d7f196761d10c68"
	testSpanId  = "7fbdc197a52f4825"
)

func testTraceparent() string {
	return "00-" + testTraceId + "-" + testSpanId + "-01"
}

func Test_WithAccessToken_PropagatesEnvTraceContext(t *testing.T) {
	t.Setenv(TraceparentEnv, testTraceparent())
	t.Setenv(TracestateEnv, "vendor=value")

	md, ok := metadata.FromOutgoingContext(WithAccessToken(t.Context(), "token"))

	require.True(t, ok)
	require.Equal(t, []string{"token"}, md.Get("authorization"))
	require.Equal(t, []string{testTraceparent()}, md.Get(TraceparentKey))
	require.Equal(t, []string{"vendor=value"}, md.Get(TracestateKey))
}

func Test_WithAccessToken_PrefersContextSpan(t *testing.T) {
	t.Setenv(TraceparentEnv, testTraceparent())

	traceId, err := trace.TraceIDFromHex("11111111111111111111111111111111")
	require.NoError(t, err)
	spanId, err := trace.SpanIDFromHex("2222222222222222")
	require.NoError(t, err)

	ctx := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceId,
		SpanID:     spanId,
		TraceFlags: trace.FlagsSampled,
	}))

	md, ok := metadata.FromOutgoingContext(WithAccessToken(ctx, "token"))

	require.True(t, ok)
	require.Equal(t, []string{
		"00-11111111111111111111111111111111-2222222222222222-01",
	}, md.Get(TraceparentKey))
}

func Test_WithAccessToken_OmitsMissingTraceContext(t *testing.T) {
	t.Setenv(TraceparentEnv, "")
	t.Setenv(TracestateEnv, "")

	md, ok := metadata.FromOutgoingContext(WithAccessToken(t.Context(), "token"))

	require.True(t, ok)
	require.Equal(t, []string{"token"}, md.Get("authorization"))
	require.Empty(t, md.Get(TraceparentKey))
	require.Empty(t, md.Get(TracestateKey))
}

func Test_WithAccessToken_DropsMalformedEnvTraceparent(t *testing.T) {
	// A trailing newline is easy to pick up from a shell such as
	// `export TRACEPARENT=$(cat file)`, and gRPC rejects metadata
	// holding non-printable bytes for every call on the client.
	t.Setenv(TraceparentEnv, testTraceparent()+"\n")
	t.Setenv(TracestateEnv, "vendor=value")

	md, ok := metadata.FromOutgoingContext(WithAccessToken(t.Context(), "token"))

	require.True(t, ok)
	require.Equal(t, []string{"token"}, md.Get("authorization"))
	require.Empty(t, md.Get(TraceparentKey))
	require.Empty(t, md.Get(TracestateKey))
	requirePrintableMetadata(t, md)
}

func Test_WithAccessToken_DropsMalformedEnvTracestate(t *testing.T) {
	t.Setenv(TraceparentEnv, testTraceparent())
	t.Setenv(TracestateEnv, "vendor=value\n")

	md, ok := metadata.FromOutgoingContext(WithAccessToken(t.Context(), "token"))

	require.True(t, ok)
	require.Equal(t, []string{testTraceparent()}, md.Get(TraceparentKey))
	require.Empty(t, md.Get(TracestateKey))
	requirePrintableMetadata(t, md)
}

// requirePrintableMetadata asserts every metadata value is printable
// ASCII, which is what gRPC requires of outgoing headers.
func requirePrintableMetadata(t *testing.T, md metadata.MD) {
	t.Helper()

	for key, values := range md {
		for _, value := range values {
			for i := range len(value) {
				require.Truef(t, value[i] >= 0x20 && value[i] <= 0x7e,
					"metadata %q holds non-printable byte %#x", key, value[i])
			}
		}
	}
}

func Test_IsLocalhostAddress(t *testing.T) {
	tests := []struct {
		name     string
		address  string
		expected bool
	}{
		{"localhost with port", "localhost:8080", true},
		{"127.0.0.1 with port", "127.0.0.1:3000", true},
		{"ipv6 loopback with port", "[::1]:8080", true},
		{"localhost without port", "localhost", true},
		{"127.0.0.1 without port", "127.0.0.1", true},
		{"external hostname", "example.com:8080", false},
		{"external IP", "192.168.1.1:8080", false},
		{"empty string", "", false},
		{"loopback IP 127.0.0.2", "127.0.0.2:8080", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isLocalhostAddress(tt.address)
			require.Equal(t, tt.expected, result)
		})
	}
}

func Test_AzdClient_Telemetry(t *testing.T) {
	client := &AzdClient{}

	var first TelemetryServiceClient = client.Telemetry()
	second := client.Telemetry()

	require.NotNil(t, first)
	require.NotNil(t, second)
	require.NotSame(t, first, second)
}

func Test_AzdClient_EventsBetaIsExplicit(t *testing.T) {
	client := &AzdClient{}

	var stableClient EventServiceClient = client.Events()
	var betaClient v1beta.EventServiceClient = client.EventsBeta()

	require.NotNil(t, stableClient)
	require.NotNil(t, betaClient)
	require.Nil(t, (&EventMessage{}).ProtoReflect().Descriptor().
		Fields().ByName("handler_output"))
	require.Nil(t, (&v1beta.EventMessage{}).ProtoReflect().Descriptor().
		Fields().ByName("handler_output"))
	require.NotNil(t, (&ServiceHandlerStatus{}).ProtoReflect().Descriptor().
		Fields().ByName("messages"))
	require.Nil(t, (&EventMessage{}).ProtoReflect().Descriptor().
		Fields().ByName("request_id"))
}

func Test_AzdClient_CommandResult_ReturnsSameClient(t *testing.T) {
	client := &AzdClient{}

	first := client.CommandResult()
	second := client.CommandResult()

	require.NotNil(t, first)
	require.Same(t, first, second)
}

func Test_AzdClient_EventsBeta_ReturnsSameClient(t *testing.T) {
	client := &AzdClient{}

	first := client.EventsBeta()
	second := client.EventsBeta()

	require.NotNil(t, first)
	require.Same(t, first, second)
}

func Test_AzdClient_CommandResult_IsStableAcrossConcurrentCalls(t *testing.T) {
	client := &AzdClient{}
	clients := make([]v1beta.CommandResultServiceClient, 100)
	var wg sync.WaitGroup

	for i := range clients {
		wg.Go(func() {
			clients[i] = client.CommandResult()
		})
	}
	wg.Wait()

	for _, commandResultClient := range clients {
		require.NotNil(t, commandResultClient)
		require.Same(t, clients[0], commandResultClient)
	}
}

func Test_AzdClient_ProjectBeta(t *testing.T) {
	client := &AzdClient{}

	first := client.ProjectBeta()
	second := client.ProjectBeta()

	require.NotNil(t, first)
	require.NotNil(t, second)
	require.NotSame(t, first, second)
}

// Run with -race: extensions call these accessors from several goroutines, including on first use.
func Test_AzdClient_CachedAccessorsAreSafeForConcurrentFirstUse(t *testing.T) {
	t.Parallel()

	accessors := map[string]func(*AzdClient) any{
		"Account":       func(c *AzdClient) any { return c.Account() },
		"Ai":            func(c *AzdClient) any { return c.Ai() },
		"CommandResult": func(c *AzdClient) any { return c.CommandResult() },
		"Compose":       func(c *AzdClient) any { return c.Compose() },
		"Container":     func(c *AzdClient) any { return c.Container() },
		"Copilot":       func(c *AzdClient) any { return c.Copilot() },
		"Deployment":    func(c *AzdClient) any { return c.Deployment() },
		"Environment":   func(c *AzdClient) any { return c.Environment() },
		"Events":        func(c *AzdClient) any { return c.Events() },
		"EventsBeta":    func(c *AzdClient) any { return c.EventsBeta() },
		"Extension":     func(c *AzdClient) any { return c.Extension() },
		"Project":       func(c *AzdClient) any { return c.Project() },
		"Prompt":        func(c *AzdClient) any { return c.Prompt() },
		"Provisioning":  func(c *AzdClient) any { return c.Provisioning() },
		"ServiceTarget": func(c *AzdClient) any { return c.ServiceTarget() },
		"UserConfig":    func(c *AzdClient) any { return c.UserConfig() },
		"Validation":    func(c *AzdClient) any { return c.Validation() },
		"Workflow":      func(c *AzdClient) any { return c.Workflow() },
	}

	for name, get := range accessors {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := &AzdClient{}
			results := make([]any, 50)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range results {
				wg.Go(func() {
					<-start
					results[i] = get(client)
				})
			}
			close(start)
			wg.Wait()

			for _, result := range results {
				require.Same(t, results[0], result)
			}
		})
	}
}
