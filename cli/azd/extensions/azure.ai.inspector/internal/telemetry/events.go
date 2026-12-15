// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package telemetry

import (
	"context"

	"google.golang.org/grpc/status"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	foundryTelemetry "github.com/azure/azure-dev/cli/shared/foundry/telemetry"
)

// NewReporter creates a shared usage reporter backed by the azd host.
func NewReporter(client azdext.TelemetryServiceClient) foundryTelemetry.Reporter {
	if client == nil {
		return foundryTelemetry.NewReporter(nil, nil)
	}
	logger := azdext.NewLogger("foundry.telemetry")
	return foundryTelemetry.NewReporter(func(ctx context.Context, event foundryTelemetry.Event) error {
		response, err := client.ReportUsage(ctx, &azdext.ReportUsageRequest{
			EventName:  event.Name,
			Attributes: event.Attributes,
		})
		if err != nil {
			logger.Debug("telemetry event was not reported", "event", event.Name, "code", status.Code(err).String())
			return err
		}
		if response == nil {
			logger.Debug("telemetry event returned an empty response", "event", event.Name)
		}
		return nil
	}, nil)
}

const (
	inspectorFunnelStageEvent       = "inspector.funnel.stage"
	inspectorFunnelStageAttribute   = "stage"
	inspectorFunnelOutcomeAttribute = "outcome"

	inspectorFunnelStageUIReady = "ui_ready"
	inspectorFunnelSucceeded    = "succeeded"
)

// InspectorUIReady creates the event emitted after the Inspector UI mounts.
func InspectorUIReady() foundryTelemetry.Event {
	return foundryTelemetry.Event{
		Name: inspectorFunnelStageEvent,
		Attributes: map[string]string{
			inspectorFunnelStageAttribute:   inspectorFunnelStageUIReady,
			inspectorFunnelOutcomeAttribute: inspectorFunnelSucceeded,
		},
	}
}
