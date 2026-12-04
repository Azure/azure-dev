// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package grpcserver

import (
	"context"
	"sync"

	"github.com/azure/azure-dev/cli/azd/pkg/extensions"
	"github.com/azure/azure-dev/cli/azd/pkg/ioc"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
)

// ExtensionInvocation tracks readiness, errors, and output for one extension process.
type ExtensionInvocation struct {
	extensionID      string
	extensionVersion string
	listenerScope    ExtensionListenerScope

	stdout *output.DynamicMultiWriter
	stderr *output.DynamicMultiWriter

	ready      chan struct{}
	readyOnce  sync.Once
	startupErr error // published by closing ready

	errorMu     sync.Mutex // guards reportedErr
	reportedErr error
}

// OutputWriters returns the stdout and stderr writers for this invocation.
func (i *ExtensionInvocation) OutputWriters() (*output.DynamicMultiWriter, *output.DynamicMultiWriter) {
	return i.stdout, i.stderr
}

func (i *ExtensionInvocation) finishStartup(err error) {
	i.readyOnce.Do(func() {
		i.startupErr = err
		close(i.ready)
	})
}

// FailStartup completes the readiness wait with err unless startup has already completed.
func (i *ExtensionInvocation) FailStartup(err error) {
	i.finishStartup(err)
}

// WaitUntilReady waits for this invocation's readiness, startup failure, or context cancellation.
func (i *ExtensionInvocation) WaitUntilReady(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-i.ready:
		return i.startupErr
	}
}

func (i *ExtensionInvocation) reportError(err error) {
	i.errorMu.Lock()
	defer i.errorMu.Unlock()
	i.reportedErr = extensions.WrapInvocationError(err, i.extensionID, i.extensionVersion, "")
}

// ReportedError returns the structured error reported by this invocation, if any.
func (i *ExtensionInvocation) ReportedError() error {
	i.errorMu.Lock()
	defer i.errorMu.Unlock()
	return i.reportedErr
}

type extensionInvocationKey struct{}

// ExtensionListenerScope describes the listener coverage inherited by an extension workflow.
type ExtensionListenerScope struct {
	// AddOnly means the listener was started for add and no ancestor started full listeners.
	AddOnly bool
	// ProvisioningProviders resolves the provisioning providers registered by an ancestor's full listeners.
	ProvisioningProviders ioc.ServiceLocator
}

type extensionListenerScopeKey struct{}

// WithExtensionListenerScope records which listeners the host has started for descendant commands.
func WithExtensionListenerScope(ctx context.Context, scope ExtensionListenerScope) context.Context {
	return context.WithValue(ctx, extensionListenerScopeKey{}, scope)
}

// ExtensionListenerScopeFromContext returns the local scope or the scope associated with the authenticated invocation.
func ExtensionListenerScopeFromContext(ctx context.Context) ExtensionListenerScope {
	if scope, ok := ctx.Value(extensionListenerScopeKey{}).(ExtensionListenerScope); ok {
		return scope
	}
	if invocation, ok := ctx.Value(extensionInvocationKey{}).(*ExtensionInvocation); ok {
		return invocation.listenerScope
	}
	return ExtensionListenerScope{}
}
