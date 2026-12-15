// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Package telemetry reports best-effort usage events from Microsoft Foundry extensions.
package telemetry

import (
	"context"
	"maps"
	"time"
)

const defaultReportTimeout = time.Second

// Event is an extension-owned usage event.
type Event struct {
	Name       string
	Attributes map[string]string
}

// Reporter records usage events without affecting the caller's command result.
type Reporter interface {
	// Report uses a background context when ctx is nil.
	Report(ctx context.Context, event Event)
}

// SendFunc sends one event using the caller's transport. It must honor context
// cancellation. A host that declines an event normally should not return an error.
type SendFunc func(ctx context.Context, event Event) error

// Options configures a Reporter.
type Options struct {
	// Timeout bounds a send. Non-positive values use the one-second default.
	Timeout time.Duration
	// Debug logs failures without attribute values or transport error details.
	// An adapter that needs to log a bounded transport status code should do so
	// in SendFunc and leave Debug nil to avoid duplicate logs.
	Debug func(message string, args ...any)
}

type reporter struct {
	send    SendFunc
	timeout time.Duration
	debug   func(string, ...any)
}

// NewReporter creates a best-effort usage reporter. A nil send disables reporting.
// For concurrent use, send and the optional debug function must be concurrency-safe.
func NewReporter(send SendFunc, options *Options) Reporter {
	result := &reporter{send: send, timeout: defaultReportTimeout}
	if options != nil {
		if options.Timeout > 0 {
			result.timeout = options.Timeout
		}
		result.debug = options.Debug
	}
	return result
}

func (r *reporter) Report(ctx context.Context, event Event) {
	if r.send == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	reportCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	event.Attributes = maps.Clone(event.Attributes)
	if err := r.send(reportCtx, event); err != nil && r.debug != nil {
		r.debug("telemetry event was not reported", "event", event.Name)
	}
}
