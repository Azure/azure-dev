// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package telemetry

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReporterForwardsEvent(t *testing.T) {
	t.Parallel()

	attributes := map[string]string{"mode": "declarative"}
	started := time.Now()
	var received Event
	reporter := NewReporter(func(ctx context.Context, event Event) error {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.WithinRange(t, deadline, started.Add(time.Second), time.Now().Add(time.Second))
		received = event
		return nil
	}, nil)

	reporter.Report(t.Context(), Event{Name: "resource.created", Attributes: attributes})
	attributes["mode"] = "changed"

	require.Equal(t, Event{Name: "resource.created", Attributes: map[string]string{"mode": "declarative"}}, received)
}

func TestReporterUsesBackgroundContextWhenNil(t *testing.T) {
	t.Parallel()

	started := time.Now()
	called := false
	reporter := NewReporter(func(ctx context.Context, _ Event) error {
		called = true
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.WithinRange(t, deadline, started.Add(time.Second), time.Now().Add(time.Second))
		return nil
	}, nil)

	var nilContext context.Context
	reporter.Report(nilContext, Event{Name: "resource.created"})
	require.True(t, called)
}

func TestReporterBoundsSendWithoutRetry(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		cancel bool
		want   error
	}{
		{name: "timeout", want: context.DeadlineExceeded},
		{name: "caller cancellation", cancel: true, want: context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.cancel {
				cancel()
			}
			calls := 0
			var sendErr error
			reporter := NewReporter(func(ctx context.Context, _ Event) error {
				calls++
				<-ctx.Done()
				sendErr = ctx.Err()
				return sendErr
			}, &Options{Timeout: time.Millisecond})

			reporter.Report(ctx, Event{Name: "resource.created"})

			require.Equal(t, 1, calls)
			require.ErrorIs(t, sendErr, test.want)
		})
	}
}

func TestReporterLogsOnlyEventOnFailure(t *testing.T) {
	t.Parallel()

	var calls int
	options := &Options{Debug: func(message string, args ...any) {
		calls++
		require.Equal(t, "telemetry event was not reported", message)
		require.Equal(t, []any{"event", "resource.created"}, args)
	}}
	event := Event{Name: "resource.created", Attributes: map[string]string{"key": "customer-secret"}}
	NewReporter(func(context.Context, Event) error { return errors.New("secret transport detail") }, options).
		Report(t.Context(), event)
	NewReporter(func(context.Context, Event) error { return nil }, options).Report(t.Context(), event)
	NewReporter(nil, options).Report(t.Context(), event)
	require.Equal(t, 1, calls)
}

func TestReporterSupportsConcurrentCalls(t *testing.T) {
	t.Parallel()

	var calls atomic.Int64
	reporter := NewReporter(func(context.Context, Event) error {
		calls.Add(1)
		return nil
	}, nil)
	var group sync.WaitGroup
	for range 20 {
		group.Go(func() { reporter.Report(t.Context(), Event{Name: "resource.created"}) })
	}
	group.Wait()
	require.EqualValues(t, 20, calls.Load())
}
