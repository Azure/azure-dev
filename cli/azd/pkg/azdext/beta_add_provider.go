// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package azdext

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	v1beta "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
	"github.com/azure/azure-dev/cli/azd/pkg/grpcbroker"
)

// AddItemUnavailableCode tells azd add that the selected item could not be added and no changes were made.
// Return it in a validation LocalError to let the user choose another item.
const AddItemUnavailableCode = "add_item_unavailable"

type addProviderRegistration struct {
	category string
	items    []*v1beta.AddItem
	handler  func(context.Context, string) error
}

// WithBetaAddProvider advertises interactive add items under one menu category.
// Run serves add items alongside the other configured capabilities. If azd returns
// Unimplemented, Run skips Add. Other registration errors stop the listener.
// Correlated registration errors retain structured details returned by azd.
// The handler receives the selected item ID and a context scoped to that invocation.
// The host receives structured details from handler errors such as [LocalError] and [ToolError].
// An empty item list is valid. Calling this method again replaces the registration.
func (er *ExtensionHost) WithBetaAddProvider(
	category string, items []*v1beta.AddItem, handler func(context.Context, string) error,
) *ExtensionHost {
	er.addProvider = &addProviderRegistration{
		category: category, handler: handler, items: make([]*v1beta.AddItem, len(items)),
	}
	for i, item := range items {
		er.addProvider.items[i] = proto.CloneOf(item)
	}
	return er
}

type betaAddProviderManager struct {
	client      v1beta.AddProviderServiceClient
	extensionID string
	logger      *log.Logger
	broker      *grpcbroker.MessageBroker[v1beta.AddProviderMessage]
	cancel      context.CancelFunc
}

func (m *betaAddProviderManager) connect(ctx context.Context, reg *addProviderRegistration) error {
	streamCtx, cancel := context.WithCancel(ctx)
	broker, err := reg.connect(streamCtx, m.client, m.extensionID, m.logger)
	if err != nil {
		cancel()
		return err
	}
	m.broker = broker
	m.cancel = cancel
	return nil
}

func (m *betaAddProviderManager) Receive(ctx context.Context) error {
	if err := m.broker.Run(ctx); err != nil {
		return fmt.Errorf("add provider receiver: %w", err)
	}
	return nil
}

func (m *betaAddProviderManager) Ready(ctx context.Context) error {
	return m.broker.Ready(ctx)
}

func (m *betaAddProviderManager) Close() error {
	m.cancel()
	m.broker.Close()
	return nil
}

func (r *addProviderRegistration) connect(
	ctx context.Context,
	client v1beta.AddProviderServiceClient,
	id string,
	logger *log.Logger,
) (*grpcbroker.MessageBroker[v1beta.AddProviderMessage], error) {
	if r.handler == nil {
		return nil, errors.New("add provider requires a handler")
	}
	stream, err := client.Stream(ctx)
	if err != nil {
		return nil, err
	}
	requestID := uuid.NewString()
	err = stream.Send(&v1beta.AddProviderMessage{
		RequestId: requestID,
		MessageType: &v1beta.AddProviderMessage_RegisterRequest{
			RegisterRequest: &v1beta.RegisterAddProviderRequest{Items: r.items, Category: r.category},
		},
	})
	// Recv exposes the server status even if Send got EOF due to a rejected stream.
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	response, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	if response.GetRequestId() != requestID {
		return nil, errors.New("expected a correlated add provider registration response")
	}
	envelope := &BetaAddProviderEnvelope{}
	if err := envelope.GetError(response); err != nil {
		return nil, err
	}
	if response.GetRegisterResponse() == nil {
		return nil, errors.New("expected an add provider registration response payload")
	}

	broker := grpcbroker.NewMessageBroker(stream, envelope, id, logger)
	items := make(map[string]struct{}, len(r.items))
	for _, item := range r.items {
		items[item.GetId()] = struct{}{}
	}
	err = broker.On(func(ctx context.Context, request *v1beta.AddItemRequest) (*v1beta.AddProviderMessage, error) {
		if _, found := items[request.GetId()]; !found {
			return nil, status.Errorf(codes.InvalidArgument, "unknown add item %q", request.GetId())
		}
		if err := r.handler(ctx, request.GetId()); err != nil {
			return nil, err
		}

		return &v1beta.AddProviderMessage{
			MessageType: &v1beta.AddProviderMessage_AddResponse{AddResponse: &v1beta.AddItemResponse{}},
		}, nil
	})
	if err != nil {
		broker.Close()
		return nil, fmt.Errorf("installing add provider handler: %w", err)
	}
	return broker, nil
}

// BetaAddProviderEnvelope adapts the beta add protocol to the shared stream broker.
type BetaAddProviderEnvelope struct{}

func (*BetaAddProviderEnvelope) GetRequestId(_ context.Context, msg *v1beta.AddProviderMessage) string {
	return msg.GetRequestId()
}

func (*BetaAddProviderEnvelope) SetRequestId(_ context.Context, msg *v1beta.AddProviderMessage, id string) {
	msg.RequestId = id
}

func (*BetaAddProviderEnvelope) GetError(msg *v1beta.AddProviderMessage) error {
	wireErr := msg.GetError()
	if wireErr == nil {
		return nil
	}
	stable := &ExtensionError{}
	if err := transcodeServiceTargetMessage(wireErr, stable); err != nil {
		return fmt.Errorf("decoding add provider error: %w", err)
	}
	return UnwrapError(stable)
}

func (*BetaAddProviderEnvelope) SetError(msg *v1beta.AddProviderMessage, err error) {
	msg.Error = wrapBetaServiceEventError(err)
}

func (*BetaAddProviderEnvelope) GetInnerMessage(msg *v1beta.AddProviderMessage) any {
	switch m := msg.GetMessageType().(type) {
	case *v1beta.AddProviderMessage_AddRequest:
		return m.AddRequest
	case *v1beta.AddProviderMessage_AddResponse:
		return m.AddResponse
	default:
		return nil
	}
}

func (*BetaAddProviderEnvelope) IsProgressMessage(*v1beta.AddProviderMessage) bool { return false }

func (*BetaAddProviderEnvelope) GetProgressMessage(*v1beta.AddProviderMessage) string { return "" }

func (e *BetaAddProviderEnvelope) CreateProgressMessage(id, message string) *v1beta.AddProviderMessage {
	msg := &v1beta.AddProviderMessage{RequestId: id}
	e.SetError(msg, fmt.Errorf("add provider does not support progress messages: %s", message))
	return msg
}

func (e *BetaAddProviderEnvelope) CreateCancellationMessage(
	_ context.Context, request *v1beta.AddProviderMessage, err error,
) *v1beta.AddProviderMessage {
	msg := &v1beta.AddProviderMessage{
		RequestId:   request.GetRequestId(),
		MessageType: &v1beta.AddProviderMessage_Cancel{Cancel: &v1beta.AddItemCancel{}},
	}
	e.SetError(msg, err)
	return msg
}

func (*BetaAddProviderEnvelope) IsCancellationMessage(_ context.Context, msg *v1beta.AddProviderMessage) bool {
	return msg.GetCancel() != nil
}

func (e *BetaAddProviderEnvelope) GetCancellationError(msg *v1beta.AddProviderMessage) error {
	if err := e.GetError(msg); err != nil {
		return err
	}
	return context.Canceled
}
