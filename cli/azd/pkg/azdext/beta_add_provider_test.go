// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package azdext

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	v1beta "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
	"github.com/azure/azure-dev/cli/azd/pkg/errorhandler"
	"github.com/azure/azure-dev/cli/azd/pkg/grpcbroker"
)

func TestAddProviderEnvelopeToolErrorRoundTrip(t *testing.T) {
	tests := []struct {
		name     string
		kind     ToolErrorKind
		exitCode *int
	}{
		{name: "missing", kind: ToolErrorKindMissing},
		{name: "failed", kind: ToolErrorKindFailed, exitCode: new(2)},
	}

	envelope := &BetaAddProviderEnvelope{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toolErr := &ToolError{
				Message:    "could not run docker",
				ToolName:   "docker",
				Kind:       tt.kind,
				ExitCode:   tt.exitCode,
				Suggestion: "Check your Docker installation.",
			}
			msg := &v1beta.AddProviderMessage{}
			envelope.SetError(msg, fmt.Errorf("adding item: %w", toolErr))

			require.Equal(t, toolErr, envelope.GetError(msg))
		})
	}
}

func TestAddProviderEnvelopeLocalErrorRoundTrip(t *testing.T) {
	envelope := &BetaAddProviderEnvelope{}
	msg := &v1beta.AddProviderMessage{}
	localErr := &LocalError{
		Message:    "this item is unavailable",
		Code:       BetaAddItemUnavailableCode,
		Category:   LocalErrorCategoryValidation,
		Suggestion: "Select a different item.",
	}
	envelope.SetError(msg, localErr)
	require.Equal(t, localErr, envelope.GetError(msg))
}

func TestAddProviderEnvelopeCancellation(t *testing.T) {
	envelope := &BetaAddProviderEnvelope{}
	request := &v1beta.AddProviderMessage{RequestId: "add-item"}

	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			err := &ToolError{Message: "docker interrupted", ToolName: "docker", Err: cause}
			msg := envelope.CreateCancellationMessage(t.Context(), request, err)
			require.ErrorIs(t, envelope.GetCancellationError(msg), cause)
			require.Nil(t, msg.GetError().GetToolError())
		})
	}

	msg := envelope.CreateCancellationMessage(t.Context(), request, nil)
	require.Nil(t, msg.GetError())
	require.ErrorIs(t, envelope.GetCancellationError(msg), context.Canceled)
}

func TestAddProviderValidatesServiceEventsBeforeConnecting(t *testing.T) {
	var dialed atomic.Bool
	conn, err := grpc.NewClient(
		"passthrough:///add-provider",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			dialed.Store(true)
			return nil, status.Error(codes.Unavailable, "unexpected connection attempt")
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	host := NewExtensionHost(&AzdClient{connection: conn}).
		WithBetaAddProvider("Test", []*v1beta.AddItem{{Id: "test-item"}}, func(context.Context, string) error {
			return nil
		}).
		WithServiceEventResponseHandler("predeploy", nil, nil)

	err = host.Run(t.Context())
	require.ErrorContains(t, err, `service event response handler for "predeploy" is nil`)
	require.False(t, dialed.Load(), "invalid service events must prevent the add provider from connecting")
}

func TestAddProviderFallsBackWhenHostDoesNotImplementAdd(t *testing.T) {
	client := newTestAzdClient()
	client.connection = newAddProviderTestConnection(t, nil)
	events := &MockExtensionEventManager{}
	events.On("Receive", mock.Anything).Return(nil).Once()
	events.On("Ready", mock.Anything).Return(nil).Once()
	events.On("AddProjectEventHandler", mock.Anything, "preprovision", mock.Anything).Return(nil).Once()
	events.On("Close").Return(nil).Once()
	host := NewExtensionHost(client).
		WithBetaAddProvider("Test", nil, func(context.Context, string) error { return nil }).
		WithProjectEventHandler("preprovision", func(context.Context, *ProjectEventArgs) error { return nil })
	host.eventManager = events

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, host.Run(ctx))
	events.AssertExpectations(t)
}

func TestAddProviderReturnsRegistrationError(t *testing.T) {
	client := &AzdClient{connection: newAddProviderTestConnection(t, &addProviderHandshakeTestHost{
		registrationError: status.Error(codes.PermissionDenied, "add provider installation is not authorized"),
	})}
	host := NewExtensionHost(client).
		WithBetaAddProvider("Test", nil, func(context.Context, string) error { return nil })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := host.Run(ctx)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.ErrorContains(t, err, "registering add provider")
}

func TestAddProviderPreservesRegistrationErrorGuidance(t *testing.T) {
	cause := &LocalError{
		Message:    "add provider registration was rejected",
		Category:   LocalErrorCategoryValidation,
		Code:       "invalid_add_registration",
		Suggestion: "Check the add provider configuration.",
		Links:      []errorhandler.ErrorLink{{Title: "Configuration reference", URL: "https://example.com/config"}},
	}
	client := &AzdClient{connection: newAddProviderTestConnection(t, &addProviderHandshakeTestHost{
		editRegistrationResponse: func(response *v1beta.AddProviderMessage) {
			response.MessageType = nil
			(&BetaAddProviderEnvelope{}).SetError(response, cause)
		},
	})}
	host := NewExtensionHost(client).
		WithBetaAddProvider("Test", nil, func(context.Context, string) error { return nil })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := host.Run(ctx)
	require.ErrorContains(t, err, "registering add provider")
	localErr, ok := errors.AsType[*LocalError](err)
	require.True(t, ok, "expected a structured registration error, got %v", err)
	require.Equal(t, cause, localErr)
}

func TestAddProviderRejectsUnrelatedRegistrationError(t *testing.T) {
	client := &AzdClient{connection: newAddProviderTestConnection(t, &addProviderHandshakeTestHost{
		editRegistrationResponse: func(response *v1beta.AddProviderMessage) {
			response.RequestId = "unrelated"
			response.MessageType = nil
			(&BetaAddProviderEnvelope{}).SetError(response, &LocalError{Message: "unrelated registration failure"})
		},
	})}
	host := NewExtensionHost(client).
		WithBetaAddProvider("Test", nil, func(context.Context, string) error { return nil })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := host.Run(ctx)
	require.EqualError(t, err, "registering add provider: expected a correlated add provider registration response")
}

func TestAddProviderRejectsWrongRegistrationPayload(t *testing.T) {
	client := &AzdClient{connection: newAddProviderTestConnection(t, &addProviderHandshakeTestHost{
		editRegistrationResponse: func(response *v1beta.AddProviderMessage) {
			response.MessageType = &v1beta.AddProviderMessage_AddResponse{AddResponse: &v1beta.AddItemResponse{}}
		},
	})}
	host := NewExtensionHost(client).
		WithBetaAddProvider("Test", nil, func(context.Context, string) error { return nil })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := host.Run(ctx)
	require.EqualError(t, err, "registering add provider: expected an add provider registration response payload")
}

func TestAddProviderListenerAfterRegistration(t *testing.T) {
	tests := []struct {
		name        string
		readyError  error
		streamError error
		wantError   string
	}{
		{name: "clean stream close"},
		{
			name:       "readiness failure",
			readyError: status.Error(codes.Internal, "readiness rejected"),
			wantError:  "failed to signal readiness",
		},
		{
			name:        "stream failure",
			streamError: status.Error(codes.Aborted, "stream interrupted"),
			wantError:   "add provider receiver",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			extension := &MockExtensionServiceClient{}
			extension.On("Ready", mock.Anything, mock.Anything, mock.Anything).
				Return(&ReadyResponse{}, tt.readyError).Once()
			client := &AzdClient{
				connection:      newAddProviderTestConnection(t, &addProviderHandshakeTestHost{streamError: tt.streamError}),
				extensionClient: extension,
			}
			host := NewExtensionHost(client).
				WithBetaAddProvider("Test", nil, func(context.Context, string) error { return nil })

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err := host.Run(ctx)
			if tt.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantError)
			}
			extension.AssertExpectations(t)
		})
	}
}

func TestAddProviderListenerHandlesItemsAlongsideProjectEvents(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	host := &addProviderTestHost{brokers: make(chan *grpcbroker.MessageBroker[v1beta.AddProviderMessage], 1)}
	client := newTestAzdClient()
	client.connection = newAddProviderTestConnection(t, host)
	events := &MockExtensionEventManager{}
	events.On("Receive", mock.Anything).Return(nil).Once()
	events.On("Ready", mock.Anything).Return(nil).Once()
	events.On("AddProjectEventHandler", mock.Anything, "preprovision", mock.Anything).Return(nil).Once()
	events.On("Close").Return(nil).Once()
	cause := &LocalError{
		Message:    "invalid add inputs",
		Category:   LocalErrorCategoryValidation,
		Code:       "invalid_add_inputs",
		Suggestion: "Check the supplied inputs.",
		Links:      []errorhandler.ErrorLink{{Title: "Input reference", URL: "https://example.com/inputs"}},
	}
	extension := NewExtensionHost(client).WithBetaAddProvider(
		"Test", []*v1beta.AddItem{{Id: "test-item"}},
		func(context.Context, string) error {
			return fmt.Errorf("checking inputs: %w", cause)
		},
	).WithProjectEventHandler("preprovision", func(context.Context, *ProjectEventArgs) error { return nil })
	extension.eventManager = events

	providerDone := make(chan error, 1)
	go func() { providerDone <- extension.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-providerDone:
			require.NoError(t, err)
			events.AssertExpectations(t)
		case <-time.After(5 * time.Second):
			require.Fail(t, "add provider listener did not stop")
		}
	})

	response, err := host.waitForBroker(t, ctx).SendAndWait(ctx, testAddProviderRequest())
	require.Nil(t, response)
	var localErr *LocalError
	require.ErrorAs(t, err, &localErr)
	require.Equal(t, cause, localErr)
}

func testAddProviderRequest() *v1beta.AddProviderMessage {
	return &v1beta.AddProviderMessage{
		RequestId: "add-item",
		MessageType: &v1beta.AddProviderMessage_AddRequest{
			AddRequest: &v1beta.AddItemRequest{Id: "test-item"},
		},
	}
}

type addProviderTestHost struct {
	v1beta.UnimplementedAddProviderServiceServer
	brokers chan *grpcbroker.MessageBroker[v1beta.AddProviderMessage]
}

func (h *addProviderTestHost) Stream(stream v1beta.AddProviderService_StreamServer) error {
	if err := acknowledgeAddProviderTestRegistration(stream, nil); err != nil {
		return err
	}
	broker := grpcbroker.NewMessageBroker(stream, &BetaAddProviderEnvelope{}, "host", nil)
	h.brokers <- broker
	return broker.Run(stream.Context())
}

type addProviderHandshakeTestHost struct {
	v1beta.UnimplementedAddProviderServiceServer
	registrationError        error
	editRegistrationResponse func(*v1beta.AddProviderMessage)
	streamError              error
}

func (h *addProviderHandshakeTestHost) Stream(stream v1beta.AddProviderService_StreamServer) error {
	if h.registrationError != nil {
		return h.registrationError
	}
	if err := acknowledgeAddProviderTestRegistration(stream, h.editRegistrationResponse); err != nil {
		return err
	}
	return h.streamError
}

func acknowledgeAddProviderTestRegistration(
	stream v1beta.AddProviderService_StreamServer, editResponse func(*v1beta.AddProviderMessage),
) error {
	registration, err := stream.Recv()
	if err != nil {
		return err
	}
	if registration.GetRegisterRequest() == nil {
		return status.Error(codes.InvalidArgument, "expected add provider registration")
	}
	response := &v1beta.AddProviderMessage{
		RequestId: registration.GetRequestId(),
		MessageType: &v1beta.AddProviderMessage_RegisterResponse{
			RegisterResponse: &v1beta.RegisterAddProviderResponse{},
		},
	}
	if editResponse != nil {
		editResponse(response)
	}
	return stream.Send(response)
}

func (h *addProviderTestHost) waitForBroker(
	t *testing.T, ctx context.Context,
) *grpcbroker.MessageBroker[v1beta.AddProviderMessage] {
	t.Helper()
	select {
	case broker := <-h.brokers:
		require.NoError(t, broker.Ready(ctx))
		return broker
	case <-ctx.Done():
		require.Fail(t, "waiting for add provider broker", "%v", ctx.Err())
		return nil
	}
}

func TestAddProviderRegistrationValidation(t *testing.T) {
	streamErr := errors.New("stream open failed")
	receiveErr := errors.New("registration receive failed")
	tests := []struct {
		name         string
		registration *addProviderRegistration
		client       *addProviderClientStub
		wantErr      string
	}{
		{
			name:         "nil handler",
			registration: &addProviderRegistration{},
			wantErr:      "add provider requires a handler",
		},
		{
			name: "stream open failure",
			registration: &addProviderRegistration{
				handler: func(context.Context, string) error { return nil },
			},
			client:  &addProviderClientStub{openErr: streamErr},
			wantErr: streamErr.Error(),
		},
		{
			name: "registration receive failure",
			registration: &addProviderRegistration{
				handler: func(context.Context, string) error { return nil },
			},
			client: &addProviderClientStub{stream: &addProviderClientStream{
				ctx: t.Context(), received: make(chan *v1beta.AddProviderMessage, 1),
				recvErr: receiveErr, sent: make(chan *v1beta.AddProviderMessage, 1),
			}},
			wantErr: receiveErr.Error(),
		},
		{
			name:         "receive status after send EOF",
			registration: &addProviderRegistration{handler: func(context.Context, string) error { return nil }},
			client: &addProviderClientStub{stream: &addProviderClientStream{
				sendErr: io.EOF,
				recvErr: status.Error(codes.Unimplemented, "Add is not supported"),
			}},
			wantErr: "Add is not supported",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := &betaAddProviderManager{client: tt.client, extensionID: "extension"}
			err := manager.Register(t.Context(), tt.registration)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestAddProviderRegistrationHandler(t *testing.T) {
	handlerErr := &LocalError{
		Message:  "item cannot be added",
		Category: LocalErrorCategoryValidation,
		Code:     BetaAddItemUnavailableCode,
	}
	tests := []struct {
		name        string
		requestID   string
		handlerErr  error
		wantMessage string
		wantErr     error
	}{
		{name: "unknown item", requestID: "unknown", wantMessage: "unknown add item"},
		{name: "handler error", requestID: "known", handlerErr: handlerErr, wantErr: handlerErr},
		{name: "success", requestID: "known"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			stream := newAddProviderClientStream(t.Context())
			registration := &addProviderRegistration{
				items: []*v1beta.AddItem{{Id: "known"}},
				handler: func(context.Context, string) error {
					calls.Add(1)
					return tt.handlerErr
				},
			}
			runCtx, stop := context.WithCancel(t.Context())
			defer stop()
			manager := &betaAddProviderManager{
				client: &addProviderClientStub{stream: stream}, extensionID: "extension",
			}
			require.NoError(t, manager.Register(runCtx, registration))
			defer func() { require.NoError(t, manager.Close()) }()

			registerRequest := <-stream.sent
			require.NotEmpty(t, registerRequest.GetRequestId())
			require.NotNil(t, registerRequest.GetRegisterRequest())

			runDone := make(chan error, 1)
			go func() { runDone <- manager.Receive(runCtx) }()
			require.NoError(t, manager.Ready(t.Context()))
			stream.received <- &v1beta.AddProviderMessage{
				RequestId: "add-request",
				MessageType: &v1beta.AddProviderMessage_AddRequest{
					AddRequest: &v1beta.AddItemRequest{Id: tt.requestID},
				},
			}
			response := <-stream.sent

			if tt.wantErr != nil {
				responseErr := (&BetaAddProviderEnvelope{}).GetError(response)
				var localErr *LocalError
				require.ErrorAs(t, responseErr, &localErr)
				require.Equal(t, tt.wantErr, localErr)
				require.Nil(t, response.GetAddResponse())
			} else if tt.wantMessage != "" {
				require.ErrorContains(t, (&BetaAddProviderEnvelope{}).GetError(response), tt.wantMessage)
				require.Nil(t, response.GetAddResponse())
			} else {
				require.NotNil(t, response.GetAddResponse())
				require.Nil(t, response.GetError())
			}
			if tt.requestID == "known" {
				require.EqualValues(t, 1, calls.Load())
			} else {
				require.Zero(t, calls.Load())
			}

			stop()
			require.ErrorIs(t, <-runDone, context.Canceled)
		})
	}
}

type addProviderClientStub struct {
	v1beta.AddProviderServiceClient
	stream  *addProviderClientStream
	openErr error
}

func (c *addProviderClientStub) Stream(
	ctx context.Context, _ ...grpc.CallOption,
) (v1beta.AddProviderService_StreamClient, error) {
	if c.openErr != nil {
		return nil, c.openErr
	}
	c.stream.ctx = ctx
	return c.stream, nil
}

type addProviderClientStream struct {
	v1beta.AddProviderService_StreamClient
	ctx      context.Context
	received chan *v1beta.AddProviderMessage
	recvErr  error
	sent     chan *v1beta.AddProviderMessage
	sendErr  error
}

func newAddProviderClientStream(ctx context.Context) *addProviderClientStream {
	return &addProviderClientStream{
		ctx: ctx, received: make(chan *v1beta.AddProviderMessage, 2), sent: make(chan *v1beta.AddProviderMessage, 2),
	}
}

func (s *addProviderClientStream) Send(message *v1beta.AddProviderMessage) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.sent <- message
	if message.GetRegisterRequest() != nil {
		s.received <- &v1beta.AddProviderMessage{
			RequestId: message.GetRequestId(),
			MessageType: &v1beta.AddProviderMessage_RegisterResponse{
				RegisterResponse: &v1beta.RegisterAddProviderResponse{},
			},
		}
	}
	return nil
}

func (s *addProviderClientStream) Recv() (*v1beta.AddProviderMessage, error) {
	if s.recvErr != nil {
		return nil, s.recvErr
	}
	select {
	case message := <-s.received:
		return message, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func newAddProviderTestConnection(t *testing.T, provider v1beta.AddProviderServiceServer) *grpc.ClientConn {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	if provider != nil {
		v1beta.RegisterAddProviderServiceServer(server, provider)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	return conn
}
