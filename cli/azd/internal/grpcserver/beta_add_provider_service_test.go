// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package grpcserver

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	v1beta "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
	"github.com/azure/azure-dev/cli/azd/pkg/extensions"
	"github.com/azure/azure-dev/cli/azd/pkg/grpcbroker"
	"github.com/azure/azure-dev/cli/azd/pkg/ioc"
	"github.com/azure/azure-dev/cli/azd/pkg/project"
)

func TestAddProviderRequiresCapability(t *testing.T) {
	// The extension is installed and authenticated, but it only advertises infrastructure generation.
	extension := generationExtension()
	manager := newStreamTestExtensionManager(t, extension)
	registry := NewAddProviderRegistry()
	service := &addProviderService{registry: registry, getInstalled: manager.GetInstalled}
	stream := newRegisterStream(
		extensionClaimsContext(t.Context(), extension.Id),
		addProviderRegistration(&v1beta.RegisterAddProviderRequest{}),
	)

	err := service.Stream(stream)

	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.Nil(t, stream.response)
	require.Empty(t, registry.providers)
}

func TestAddProviderStreamValidatesClaimsAndInitialReceive(t *testing.T) {
	extension := generationExtension()
	extension.Capabilities = append(extension.Capabilities, extensions.AddProviderCapability)
	manager := newStreamTestExtensionManager(t, extension)
	service := &addProviderService{registry: NewAddProviderRegistry(), getInstalled: manager.GetInstalled}

	t.Run("missing claims", func(t *testing.T) {
		stream := newFailingStream[v1beta.AddProviderMessage](t.Context(), io.EOF)

		require.ErrorContains(t, service.Stream(stream), "no validated extension claims found in context")
	})

	t.Run("installed extension lookup failure", func(t *testing.T) {
		service := &addProviderService{
			registry: NewAddProviderRegistry(),
			getInstalled: func(extensions.FilterOptions) (*extensions.Extension, error) {
				return nil, errors.New("extension store unavailable")
			},
		}
		ctx := extensionClaimsContext(t.Context(), extension.Id)
		stream := newFailingStream[v1beta.AddProviderMessage](ctx, io.EOF)

		require.Equal(t, codes.FailedPrecondition, status.Code(service.Stream(stream)))
	})

	t.Run("EOF before registration", func(t *testing.T) {
		// An extension can close the stream cleanly without registering.
		ctx := extensionClaimsContext(t.Context(), extension.Id)
		stream := newFailingStream[v1beta.AddProviderMessage](ctx, io.EOF)

		require.NoError(t, service.Stream(stream))
	})

	t.Run("receive failure before registration", func(t *testing.T) {
		receiveErr := errors.New("stream receive failed")
		ctx := extensionClaimsContext(t.Context(), extension.Id)
		stream := newFailingStream[v1beta.AddProviderMessage](ctx, receiveErr)

		require.ErrorIs(t, service.Stream(stream), receiveErr)
	})
}

func TestAddProviderRejectsMalformedRegistration(t *testing.T) {
	tests := []struct {
		name   string
		change func(*v1beta.AddProviderMessage)
	}{
		{"missing correlation", func(message *v1beta.AddProviderMessage) {
			message.RequestId = ""
		}},
		{"error in registration", func(message *v1beta.AddProviderMessage) {
			message.Error = &v1beta.ExtensionError{}
		}},
		{"wrong payload", func(message *v1beta.AddProviderMessage) {
			message.MessageType = &v1beta.AddProviderMessage_AddResponse{AddResponse: &v1beta.AddItemResponse{}}
		}},
		{"blank item ID", func(message *v1beta.AddProviderMessage) {
			message.GetRegisterRequest().Items[1].Id = " \t"
		}},
		{"blank item display name", func(message *v1beta.AddProviderMessage) {
			message.GetRegisterRequest().Items[1].DisplayName = " \t"
		}},
		{"duplicate item ID", func(message *v1beta.AddProviderMessage) {
			items := message.GetRegisterRequest().Items
			items[1].Id = items[0].Id
		}},
	}
	extension := generationExtension()
	extension.Capabilities = append(extension.Capabilities, extensions.AddProviderCapability)
	manager := newStreamTestExtensionManager(t, extension)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry := NewAddProviderRegistry()
			service := &addProviderService{registry: registry, getInstalled: manager.GetInstalled}
			// Keep the first item valid so we can catch a registration that leaves it behind
			// after rejecting the second item.
			message := addProviderRegistration(&v1beta.RegisterAddProviderRequest{
				Items: []*v1beta.AddItem{
					{Id: "first", DisplayName: "First"},
					{Id: "second", DisplayName: "Second"},
				},
			})
			tt.change(message)
			stream := newRegisterStream(extensionClaimsContext(t.Context(), extension.Id), message)

			err := service.Stream(stream)

			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.Nil(t, stream.response)
			require.Empty(t, registry.providers)
		})
	}
}

func TestAddProviderDefaultsBlankCategoryToOther(t *testing.T) {
	extension := generationExtension()
	extension.Capabilities = append(extension.Capabilities, extensions.AddProviderCapability)
	manager := newStreamTestExtensionManager(t, extension)
	registry := NewAddProviderRegistry()
	service := &addProviderService{registry: registry, getInstalled: manager.GetInstalled}
	stream := &addProviderRegistrationStream{
		registerStream: newRegisterStream(
			extensionClaimsContext(t.Context(), extension.Id),
			addProviderRegistration(&v1beta.RegisterAddProviderRequest{
				Category: " \t",
				Items:    []*v1beta.AddItem{{Id: "resource", DisplayName: "Resource"}},
			}),
		),
		registry: registry,
	}

	require.NoError(t, service.Stream(stream))

	require.NotNil(t, stream.response.GetRegisterResponse())
	require.Len(t, stream.itemsAtAck, 1)
	require.Equal(t, "Other", stream.itemsAtAck[0].Category)
}

// addProviderRegistrationStream lets the test see what azd put in the registry
// before the stream closes and the server unregisters the provider.
type addProviderRegistrationStream struct {
	// registerStream supplies the registration request and records the acknowledgment.
	*registerStream[v1beta.AddProviderMessage]
	// registry is the same registry the server writes to.
	registry *AddProviderRegistry
	// itemsAtAck holds the menu items just before the acknowledgment is sent.
	itemsAtAck []AddProviderItem
}

func (s *addProviderRegistrationStream) Send(response *v1beta.AddProviderMessage) error {
	s.itemsAtAck = registeredAddItems(s.registry)
	return s.registerStream.Send(response)
}

// registeredAddItems snapshots the registry for test assertions without exposing a production API.
// Items from each provider retain their registration order. Provider order is unspecified.
func registeredAddItems(registry *AddProviderRegistry) []AddProviderItem {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	var items []AddProviderItem
	for _, provider := range registry.providers {
		items = append(items, provider.items...)
	}
	return items
}

func TestAddProviderPreCanceledInvocationDoesNotDispatch(t *testing.T) {
	extension := generationExtension()
	stream := &MockBidiStreamingServer[*v1beta.AddProviderMessage, *v1beta.AddProviderMessage]{}
	// Fail any unexpected send immediately so the test can report the call without waiting for a reply.
	stream.On("Send", mock.Anything).Return(errors.New("unexpected Add dispatch"))

	broker := grpcbroker.NewMessageBroker(stream, &azdext.BetaAddProviderEnvelope{}, extension.Id, nil)
	t.Cleanup(broker.Close)

	provider := &addProvider{
		streamCtx: t.Context(),
		broker:    broker,
		readyCh:   make(chan struct{}),
		extension: extension,
	}
	registry := NewAddProviderRegistry()
	service := &addProviderService{registry: registry}
	require.NoError(t, service.register(provider, &v1beta.RegisterAddProviderRequest{
		Items: []*v1beta.AddItem{{Id: "resource", DisplayName: "Resource"}},
	}))

	// Simulate a completed registration so readiness and cancellation are both selectable.
	close(provider.readyCh)

	items := registry.Items()
	require.Len(t, items, 1)

	precancelledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err := items[0].Run(precancelledCtx)

	stream.AssertNotCalled(t, "Send", mock.Anything)
	require.ErrorIs(t, err, context.Canceled)
}

func TestAddProviderRoutesThroughBetaSDK(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	extension := generationExtension()
	extension.Capabilities = append(extension.Capabilities, extensions.AddProviderCapability)
	manager := newStreamTestExtensionManager(t, extension)
	server := newTestServer(azdext.UnimplementedContainerServiceServer{}, NewExtensionService(manager))
	container := ioc.NewNestedContainer(nil)
	server.infraGenerationService = NewInfraGenerationService(container, manager)
	registry := NewAddProviderRegistry()
	server.addProviderRegistry = registry
	info, err := server.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, server.Stop()) })
	require.NotContains(t, server.grpcServer.GetServiceInfo(), "azd.extensions.v1.AddProviderService")
	token, invocation, err := RegisterExtensionInvocation(ctx, extension, info)
	require.NoError(t, err)
	conn, err := grpc.NewClient(info.Address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	rpc := v1beta.NewAddProviderServiceClient(conn)
	unauthenticated, err := rpc.Stream(ctx)
	require.NoError(t, err)
	_, err = unauthenticated.Recv()
	require.Equal(t, codes.Unauthenticated, status.Code(err))

	auth := azdext.WithAccessToken(ctx, token)
	client, err := azdext.NewAzdClient(azdext.WithAddress(info.Address))
	require.NoError(t, err)
	t.Cleanup(client.Close)
	entered := make(chan string, 1)
	releaseHandler := make(chan struct{})
	defer close(releaseHandler)
	host := azdext.NewExtensionHost(client).
		WithBetaInfraGenerationProvider("resources", &recordingInfrastructureGenerator{}).
		WithBetaAddProvider(
			" Resources ",
			[]*v1beta.AddItem{
				{Id: "wait", DisplayName: "Wait"}, {Id: "fail", DisplayName: "Fail"},
				{Id: "success", DisplayName: "Success"},
				{Id: "blocked", DisplayName: "Blocked", DisabledReason: "This layer already has one."},
				{Id: "unresponsive", DisplayName: "Unresponsive"},
			},
			func(ctx context.Context, itemID string) error {
				entered <- itemID
				switch itemID {
				case "wait":
					<-ctx.Done()
					return ctx.Err()
				case "fail":
					return errors.New("provider failure")
				case "unresponsive":
					<-releaseHandler
					return ctx.Err()
				default:
					return nil
				}
			},
		)
	hostCtx, stopHost := context.WithCancel(auth)
	defer stopHost()
	done := make(chan error, 1)
	go func() { done <- host.Run(hostCtx) }()
	require.NoError(t, invocation.WaitUntilReady(ctx))
	require.True(t, registry.HasProvider(extension.Id))
	var generator project.InfrastructureGenerator
	require.NoError(t, container.ResolveNamed(project.InfraGenerationProviderKey("resources"), &generator))
	items := registry.Items()
	require.Len(t, items, 5)
	itemsByID := make(map[string]AddProviderItem, len(items))
	for _, item := range items {
		itemsByID[item.ID()] = item
	}
	wait, fail, success, blocked := itemsByID["wait"], itemsByID["fail"], itemsByID["success"], itemsByID["blocked"]
	unresponsive := itemsByID["unresponsive"]
	require.Equal(t, "wait", wait.ID())
	require.Equal(t, "Wait", wait.DisplayName)
	require.Equal(t, "Resources", wait.Category)
	require.Equal(t, extension.Id, wait.Provider)
	require.Equal(t, "This layer already has one.", blocked.DisabledReason())
	err = blocked.Run(ctx)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "This layer already has one.")
	require.Empty(t, entered)

	duplicate, err := rpc.Stream(auth)
	require.NoError(t, err)
	sendRegistration(t, duplicate)
	_, err = duplicate.Recv()
	require.Equal(t, codes.AlreadyExists, status.Code(err))

	invokeCtx, stopInvoke := context.WithCancel(ctx)
	defer stopInvoke()
	invoked := make(chan error, 1)
	go func() {
		invoked <- wait.Run(invokeCtx)
	}()
	select {
	case itemID := <-entered:
		require.Equal(t, "wait", itemID)
	case <-ctx.Done():
		t.Fatal("add invocation did not reach provider")
	}
	stopInvoke()
	select {
	case err := <-invoked:
		require.ErrorIs(t, err, context.Canceled)
	case <-ctx.Done():
		t.Fatal("add invocation did not acknowledge cancellation")
	}
	err = fail.Run(ctx)
	require.ErrorContains(t, err, "provider failure")
	require.Equal(t, "fail", <-entered)
	require.NoError(t, success.Run(ctx))
	require.Equal(t, "success", <-entered)

	unresponsiveCtx, cancelUnresponsive := context.WithCancel(ctx)
	defer cancelUnresponsive()
	go func() { invoked <- unresponsive.Run(unresponsiveCtx) }()
	select {
	case itemID := <-entered:
		require.Equal(t, "unresponsive", itemID)
	case <-ctx.Done():
		t.Fatal("add invocation did not reach provider")
	}
	cancelUnresponsive()
	select {
	case err := <-invoked:
		require.True(t, grpcbroker.IsCancellationUnacknowledged(err), "unexpected invocation result: %v", err)
	case <-ctx.Done():
		t.Fatal("add invocation did not return after the cancellation grace period")
	}
	require.Equal(t, codes.Unavailable, status.Code(success.Run(ctx)))
	require.Error(t, success.owner.streamErr())

	stopHost()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("add provider host did not exit while the gRPC server was still running")
	}
	// Stopping the local host does not wait for the server to release its registration.
	require.Eventually(t, func() bool {
		registry.mu.RLock()
		defer registry.mu.RUnlock()
		return registry.providers[extension.Id] == nil
	}, time.Second, time.Millisecond)

	empty, err := rpc.Stream(auth)
	require.NoError(t, err)
	sendRegistration(t, empty)
	ack, err := empty.Recv()
	require.NoError(t, err)
	require.NotNil(t, ack.GetRegisterResponse())
	err = fail.Run(ctx)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.NoError(t, empty.CloseSend())
	_, err = empty.Recv()
	require.ErrorIs(t, err, io.EOF)

	repeated, err := rpc.Stream(auth)
	require.NoError(t, err)
	sendRegistration(t, repeated)
	ack, err = repeated.Recv()
	require.NoError(t, err)
	require.NotNil(t, ack.GetRegisterResponse())

	sendRegistration(t, repeated)
	_, err = repeated.Recv()
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	registry.mu.RLock()
	_, registered := registry.providers[extension.Id]
	registry.mu.RUnlock()
	require.False(t, registered)
}

func sendRegistration(t *testing.T, stream v1beta.AddProviderService_StreamClient) {
	t.Helper()
	require.NoError(t, stream.Send(addProviderRegistration(&v1beta.RegisterAddProviderRequest{})))
}

func addProviderRegistration(request *v1beta.RegisterAddProviderRequest) *v1beta.AddProviderMessage {
	return &v1beta.AddProviderMessage{
		RequestId: "registration",
		MessageType: &v1beta.AddProviderMessage_RegisterRequest{
			RegisterRequest: request,
		},
	}
}
