// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package telemetry

import (
	"bytes"
	"context"
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	foundryTelemetry "github.com/azure/azure-dev/cli/shared/foundry/telemetry"
)

type usageClient struct {
	response *azdext.ReportUsageResponse
	err      error
	requests []*azdext.ReportUsageRequest
}

func (client *usageClient) ReportUsage(
	_ context.Context,
	request *azdext.ReportUsageRequest,
	_ ...grpc.CallOption,
) (*azdext.ReportUsageResponse, error) {
	client.requests = append(client.requests, request)
	return client.response, client.err
}

func TestReporterLogsStatusWithoutSensitiveDetails(t *testing.T) {
	t.Parallel()

	const attributeValue = "synthetic private attribute"
	const errorDetail = "synthetic private RPC error"
	event := foundryTelemetry.Event{
		Name:       "local_client.route.selected",
		Attributes: map[string]string{"route": attributeValue},
	}
	for _, test := range []struct {
		name     string
		response *azdext.ReportUsageResponse
		err      error
		message  string
		code     string
	}{
		{
			name:    "RPC failure",
			err:     status.Error(codes.InvalidArgument, errorDetail),
			message: "telemetry event was not reported",
			code:    "code=InvalidArgument",
		},
		{name: "empty response", message: "telemetry event returned an empty response"},
		{name: "not accepted", response: &azdext.ReportUsageResponse{Accepted: false}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			client := &usageClient{response: test.response, err: test.err}
			logger := azdext.NewLogger("test", azdext.LoggerOptions{Debug: true, Writer: &logs})
			newReporter(client, logger).Report(t.Context(), event)

			require.Len(t, client.requests, 1)
			require.Equal(t, event.Name, client.requests[0].GetEventName())
			require.Equal(t, event.Attributes, client.requests[0].GetAttributes())
			output := logs.String()
			if test.message == "" {
				require.Empty(t, output)
				return
			}
			require.Contains(t, output, test.message)
			require.Contains(t, output, event.Name)
			if test.code != "" {
				require.Contains(t, output, test.code)
			} else {
				require.NotContains(t, output, "code=")
			}
			require.NotContains(t, output, attributeValue)
			require.NotContains(t, output, errorDetail)
		})
	}
}

func TestAgentInvokeSelectedWireContract(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		protocol    string
		longRunning bool
		noWait      bool
		want        map[string]string
	}{
		{"responses foreground", "responses", false, false,
			map[string]string{
				"agent.invoke.protocol": "responses", "agent.invoke.long_running": "false",
				"agent.invoke.no_wait": "false",
			}},
		{"responses attached", "responses", true, false,
			map[string]string{
				"agent.invoke.protocol": "responses", "agent.invoke.long_running": "true",
				"agent.invoke.no_wait": "false",
			}},
		{"responses detached", "responses", true, true,
			map[string]string{
				"agent.invoke.protocol": "responses", "agent.invoke.long_running": "true",
				"agent.invoke.no_wait": "true",
			}},
		{"invocations", "invocations", false, false,
			map[string]string{
				"agent.invoke.protocol": "invocations", "agent.invoke.long_running": "false",
				"agent.invoke.no_wait": "false",
			}},
		{"a2a", "a2a", false, false,
			map[string]string{
				"agent.invoke.protocol": "a2a", "agent.invoke.long_running": "false",
				"agent.invoke.no_wait": "false",
			}},
		{"future invocable protocol", "future_protocol", false, false,
			map[string]string{
				"agent.invoke.protocol": "future_protocol", "agent.invoke.long_running": "false",
				"agent.invoke.no_wait": "false",
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			event := AgentInvokeSelected(tt.protocol, tt.longRunning, tt.noWait)
			if event.Name != "agent.invoke.selected" {
				t.Fatalf("event name = %q, want agent.invoke.selected", event.Name)
			}
			if !maps.Equal(event.Attributes, tt.want) {
				t.Fatalf("event attributes = %#v, want %#v", event.Attributes, tt.want)
			}
		})
	}
}

func TestLocalClientRouteSelectedWireContract(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		route     LocalClientRoute
		wantValue string
	}{
		{
			name:      "inspector",
			route:     LocalClientRouteInspector,
			wantValue: "inspector",
		},
		{
			name:      "playground",
			route:     LocalClientRoutePlayground,
			wantValue: "playground",
		},
		{
			name:      "suppressed",
			route:     LocalClientRouteSuppressed,
			wantValue: "suppressed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			event := LocalClientRouteSelected(tt.route)
			if event.Name != "local_client.route.selected" {
				t.Fatalf("event name = %q, want %q", event.Name, "local_client.route.selected")
			}

			wantAttributes := map[string]string{"route": tt.wantValue}
			if !maps.Equal(event.Attributes, wantAttributes) {
				t.Fatalf("event attributes = %#v, want %#v", event.Attributes, wantAttributes)
			}
		})
	}
}
