// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package grpcserver

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	v1beta "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
	"github.com/azure/azure-dev/cli/azd/pkg/extensions"
	"github.com/azure/azure-dev/cli/azd/pkg/grpcbroker"
)

// AddProviderRegistry tracks add items on live extension streams.
type AddProviderRegistry struct {
	mu        sync.RWMutex            // protects providers
	providers map[string]*addProvider // keyed by authenticated extension ID (ex: azure.ai.agents)
}

// NewAddProviderRegistry creates an empty registry.
func NewAddProviderRegistry() *AddProviderRegistry {
	return &AddProviderRegistry{providers: make(map[string]*addProvider)}
}

// Items returns a sorted snapshot of items on live streams.
func (r *AddProviderRegistry) Items() []AddProviderItem {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var items []AddProviderItem
	for _, provider := range r.providers {
		if provider.streamErr() == nil {
			items = append(items, provider.items...)
		}
	}
	slices.SortFunc(items, func(a, b AddProviderItem) int {
		if c := strings.Compare(a.Provider, b.Provider); c != 0 {
			return c
		}
		return strings.Compare(a.ID(), b.ID())
	})
	return items
}

// HasProvider reports whether the extension has a live Add provider stream.
func (r *AddProviderRegistry) HasProvider(extensionID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	provider := r.providers[extensionID]
	return provider != nil && provider.streamErr() == nil
}

// AddProviderItem is an add action offered by an extension.
type AddProviderItem struct {
	DisplayName string // label shown in the Add menu
	Provider    string // ID of the extension that advertised this item
	Category    string // menu group, defaulting to "Other"

	owner          *addProvider // stream that advertised and can invoke this item
	id             string       // item ID within the provider
	disabledReason string       // reason the item can't run, or empty when enabled
}

// ID returns the item ID advertised by the provider.
func (i AddProviderItem) ID() string {
	return i.id
}

// DisabledReason returns the reason the item cannot run, or an empty string if it can run.
func (i AddProviderItem) DisabledReason() string {
	return i.disabledReason
}

// AttachOutput forwards the owning listener's output and returns a function that detaches it.
func (i AddProviderItem) AttachOutput(stdout, stderr io.Writer) func() {
	if i.owner == nil || i.owner.invocation == nil {
		return func() {}
	}

	listenerOut, listenerErr := i.owner.invocation.OutputWriters()
	// The CLI can send both streams to the same writer.
	mu := new(sync.Mutex)
	out := &addOutputWriter{writer: stdout, mu: mu}
	errOut := &addOutputWriter{writer: stderr, mu: mu}
	listenerOut.AddWriter(out)
	listenerErr.AddWriter(errOut)
	return func() {
		listenerOut.RemoveWriter(out)
		listenerErr.RemoveWriter(errOut)
	}
}

type addOutputWriter struct {
	writer io.Writer
	mu     *sync.Mutex // serializes writes from both listener streams
}

func (w *addOutputWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writer.Write(p)
}

// Run invokes this item on the stream that advertised it and waits for completion.
func (i AddProviderItem) Run(ctx context.Context) error {
	if reason := i.DisabledReason(); reason != "" {
		return status.Error(codes.FailedPrecondition, reason)
	}
	if i.owner == nil {
		return status.Error(codes.FailedPrecondition, "add item is not registered")
	}
	return i.owner.run(ctx, &v1beta.AddItemRequest{Id: i.ID()})
}

type addProvider struct {
	items      []AddProviderItem                                    // validated before publication and unchanged afterward
	streamCtx  context.Context                                      // tracks the RPC lifetime, not an invocation
	broker     *grpcbroker.MessageBroker[v1beta.AddProviderMessage] // routes Add invocation messages
	readyCh    chan struct{}                                        // closed after the registration acknowledgment is sent
	extension  *extensions.Extension                                // identity for registration and error reporting
	invocation *ExtensionInvocation
}

// streamErr reports why the Add stream is no longer usable, or nil if it is live.
func (p *addProvider) streamErr() error {
	if err := p.streamCtx.Err(); err != nil {
		return err
	}
	select {
	case <-p.broker.Done():
	default:
		return nil
	}
	return status.Error(codes.Unavailable, "add provider stream closed")
}

// register publishes a live provider if the extension has no live registration.
func (r *AddProviderRegistry) register(extensionID string, provider *addProvider) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := provider.streamErr(); err != nil {
		return err
	}
	if current := r.providers[extensionID]; current != nil && current.streamErr() == nil {
		return status.Error(codes.AlreadyExists, "extension already has an add provider")
	}
	r.providers[extensionID] = provider
	return nil
}

// release removes the provider only if it still owns the registry entry.
func (r *AddProviderRegistry) release(extensionID string, provider *addProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.providers[extensionID] == provider {
		delete(r.providers, extensionID)
	}
}

type addProviderService struct {
	// Supplies the generated gRPC defaults.
	v1beta.UnimplementedAddProviderServiceServer
	registry *AddProviderRegistry // publishes providers for discovery

	// Looks up the authenticated extension's capabilities.
	getInstalled func(extensions.FilterOptions) (*extensions.Extension, error)
}

// Stream registers an extension's Add provider and serves invocations on the same RPC.
func (s *addProviderService) Stream(stream v1beta.AddProviderService_StreamServer) error {
	ctx := stream.Context()
	claims, err := extensions.GetClaimsFromContext(ctx)
	if err != nil {
		return err
	}
	extension, err := s.getInstalled(extensions.FilterOptions{Id: claims.Subject})
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "loading add provider extension: %v", err)
	}
	if !extension.HasCapability(extensions.AddProviderCapability) {
		return status.Error(codes.PermissionDenied, "extension lacks the add-provider capability")
	}

	// Finish registration before the broker can read another message or EOF.
	message, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	request := message.GetRegisterRequest()
	if message.GetRequestId() == "" || message.GetError() != nil || request == nil {
		return status.Error(
			codes.InvalidArgument, "the first add provider message must be a correlated registration",
		)
	}

	broker := grpcbroker.NewMessageBroker(
		&registeredAddProviderStream{AddProviderService_StreamServer: stream},
		&azdext.BetaAddProviderEnvelope{}, extension.Id, nil,
	)

	invocation, _ := ctx.Value(extensionInvocationKey{}).(*ExtensionInvocation)
	provider := &addProvider{
		streamCtx:  ctx,
		broker:     broker,
		readyCh:    make(chan struct{}),
		extension:  extension,
		invocation: invocation,
	}

	defer func() {
		broker.Close()
		s.registry.release(extension.Id, provider)
	}()

	if err := s.register(provider, request); err != nil {
		return err
	}
	if err := stream.Send(&v1beta.AddProviderMessage{
		RequestId: message.GetRequestId(),
		MessageType: &v1beta.AddProviderMessage_RegisterResponse{
			RegisterResponse: &v1beta.RegisterAddProviderResponse{},
		},
	}); err != nil {
		return err
	}
	close(provider.readyCh)

	return broker.Run(ctx)
}

// register validates the advertised items before publishing the provider.
func (s *addProviderService) register(provider *addProvider, request *v1beta.RegisterAddProviderRequest) error {
	category := strings.TrimSpace(request.GetCategory())
	if category == "" {
		category = "Other"
	}
	seen := make(map[string]struct{}, len(request.GetItems()))
	for _, item := range request.GetItems() {
		id, displayName := item.GetId(), item.GetDisplayName()
		if strings.TrimSpace(id) == "" || strings.TrimSpace(displayName) == "" {
			return status.Error(codes.InvalidArgument, "add item ID and display name are required")
		}
		if _, exists := seen[id]; exists {
			return status.Errorf(codes.InvalidArgument, "duplicate add item ID %q", id)
		}
		seen[id] = struct{}{}
		provider.items = append(provider.items, AddProviderItem{
			id: id, DisplayName: displayName, Provider: provider.extension.Id, owner: provider,
			Category:       category,
			disabledReason: strings.TrimSpace(item.GetDisabledReason()),
		})
	}
	return s.registry.register(provider.extension.Id, provider)
}

type registeredAddProviderStream struct {
	// Carries messages between azd and the extension.
	v1beta.AddProviderService_StreamServer
}

// Recv rejects another registration request after the handshake.
func (s *registeredAddProviderStream) Recv() (*v1beta.AddProviderMessage, error) {
	message, err := s.AddProviderService_StreamServer.Recv()
	if err != nil {
		return nil, err
	}
	if message.GetRegisterRequest() != nil {
		return nil, status.Error(codes.AlreadyExists, "extension already registered on this add provider stream")
	}
	return message, nil
}

// run waits for registration to finish, then invokes the item on the provider's stream.
func (p *addProvider) run(ctx context.Context, request *v1beta.AddItemRequest) error {
	// Keep the acknowledgement ahead of any invocation.
	select {
	case <-p.readyCh:
	case <-p.streamCtx.Done():
	case <-ctx.Done():
		return ctx.Err()
	}
	if p.streamErr() != nil {
		return status.Error(codes.Unavailable, "add provider stream closed")
	}
	response, err := p.broker.SendAndWait(ctx, &v1beta.AddProviderMessage{
		RequestId: uuid.NewString(),
		MessageType: &v1beta.AddProviderMessage_AddRequest{
			AddRequest: request,
		},
	})
	if err != nil {
		if grpcbroker.IsCancellationUnacknowledged(err) {
			// The extension's Add handler may still be running. Retire the broker so azd
			// sends no more invocations, and let normal RPC teardown close the stream.
			p.broker.Close()
		}
		return extensions.WrapInvocationError(err, p.extension.Id, p.extension.Version, "")
	}
	if response.GetAddResponse() == nil {
		return status.Error(codes.Internal, "expected add item response")
	}
	return nil
}
