// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Package telemetry holds the usage events this extension is approved to report.
//
// Values are closed sets, normalized by the builders here rather than trusted
// from the call site, because the host does not review what an attribute means
// and a value that can be anything is both unusable for aggregation and the way
// customer content escapes.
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
	datasetPublishedEvent = "dataset.published"
	operationAttribute    = "operation"
)

// Operation identifies the write that published a dataset version.
type Operation string

const (
	OperationCreate Operation = "create"
	OperationUpdate Operation = "update"
	// OperationUnknown keeps an unrecognized verb from widening the
	// attribute into an open set.
	OperationUnknown Operation = "unknown"
)

// NewOperation maps a command verb onto the reportable set.
func NewOperation(verb string) Operation {
	switch Operation(verb) {
	case OperationCreate:
		return OperationCreate
	case OperationUpdate:
		return OperationUpdate
	default:
		return OperationUnknown
	}
}

// DatasetPublished creates the event emitted once a dataset version is written.
//
// The verb is normalized here rather than taken on trust. Operation is a string
// type, so DatasetPublished("anything") compiles; a closed set that holds only
// while every call site remembers NewOperation is not closed, and this is the
// boundary the privacy review is about.
func DatasetPublished(verb string) foundryTelemetry.Event {
	return foundryTelemetry.Event{
		Name: datasetPublishedEvent,
		Attributes: map[string]string{
			operationAttribute: string(NewOperation(verb)),
		},
	}
}
