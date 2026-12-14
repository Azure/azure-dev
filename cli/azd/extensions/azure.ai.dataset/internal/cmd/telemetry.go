// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"

	"google.golang.org/grpc/status"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	foundryTelemetry "github.com/azure/azure-dev/cli/shared/foundry/telemetry"
)

// reportUsage records one usage event and never changes the command result.
//
// The connection is opened per event rather than held for the process, because
// commands here open an azd connection only where they need one, and a run that
// reports nothing should not open one at all.
func reportUsage(ctx context.Context, event foundryTelemetry.Event) {
	azdClient, err := azdext.NewAzdClient()
	if err != nil {
		azdext.NewLogger("dataset.telemetry").Debug("telemetry client unavailable", "event", event.Name)
		return
	}
	defer azdClient.Close()

	client := azdClient.Telemetry()
	if client == nil {
		return
	}
	logger := azdext.NewLogger("foundry.telemetry")
	reporter := foundryTelemetry.NewReporter(func(ctx context.Context, event foundryTelemetry.Event) error {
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
	reporter.Report(ctx, event)
}
