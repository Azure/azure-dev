// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Package telemetry reports best-effort usage events from Microsoft Foundry extensions.
package telemetry

import (
	"context"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/status"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	contracts "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1"
	foundryTelemetry "github.com/azure/azure-dev/cli/shared/foundry/telemetry"
)

// Event is an extension-owned usage event.
type Event struct {
	Name       string
	Attributes map[string]string
}

// Reporter records usage events without affecting the caller's command result.
type Reporter interface {
	Report(ctx context.Context, event Event)
}

// Client is the telemetry RPC used by Reporter.
type Client interface {
	ReportUsage(
		ctx context.Context,
		request *contracts.ReportUsageRequest,
		options ...grpc.CallOption,
	) (*contracts.ReportUsageResponse, error)
}

// Options configures a Reporter.
type Options struct {
	Timeout time.Duration
	Logger  *azdext.Logger
}

type reporter struct {
	shared foundryTelemetry.Reporter
}

// NewReporter creates a best-effort usage reporter backed by the azd host.
func NewReporter(client Client, options *Options) Reporter {
	if client == nil {
		return &reporter{shared: foundryTelemetry.NewReporter(nil, nil)}
	}

	var timeout time.Duration
	var logger *azdext.Logger
	if options != nil {
		timeout = options.Timeout
		logger = options.Logger
	}
	if logger == nil {
		logger = azdext.NewLogger("foundry.telemetry")
	}

	send := func(ctx context.Context, event foundryTelemetry.Event) error {
		response, err := client.ReportUsage(ctx, &contracts.ReportUsageRequest{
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
	}
	return &reporter{shared: foundryTelemetry.NewReporter(send, &foundryTelemetry.Options{Timeout: timeout})}
}

func (r *reporter) Report(ctx context.Context, event Event) {
	r.shared.Report(ctx, foundryTelemetry.Event(event))
}
