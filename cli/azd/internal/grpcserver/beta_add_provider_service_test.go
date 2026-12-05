// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package grpcserver

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	v1beta "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
	"github.com/azure/azure-dev/cli/azd/pkg/extensions"
	"github.com/azure/azure-dev/cli/azd/pkg/ioc"
	"github.com/azure/azure-dev/cli/azd/pkg/project"
)

func TestAddProviderRoutesThroughBetaSDK(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	extension := generationExtension()
	extension.Capabilities = append(extension.Capabilities, extensions.AddProviderCapability)
	manager := newStreamTestExtensionManager(t, extension)
	installed, err := manager.GetInstalled(extensions.FilterOptions{Id: extension.Id})
	require.NoError(t, err)
	server := newTestServer(azdext.UnimplementedContainerServiceServer{}, NewExtensionService(manager))
	container := ioc.NewNestedContainer(nil)
	server.infraGenerationService = NewInfraGenerationService(container, manager)
	registry := NewAddProviderRegistry()
	server.SetAddProviderRegistry(registry)
	info, err := server.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, server.Stop()) })
	require.NotContains(t, server.grpcServer.GetServiceInfo(), "azd.extensions.v1.AddProviderService")
	token, err := GenerateExtensionTokenWithContext(ctx, extension, info)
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
	host := azdext.NewExtensionHost(client).
		WithBetaInfraGenerationProvider("resources", &recordingInfrastructureGenerator{}).
		WithBetaAddProvider(
			" Resources ",
			[]*v1beta.AddItem{
				{Id: "wait", DisplayName: "Wait"}, {Id: "fail", DisplayName: "Fail"},
				{Id: "success", DisplayName: "Success"},
				{Id: "blocked", DisplayName: "Blocked", DisabledReason: "This layer already has one."},
			},
			func(ctx context.Context, itemID string) error {
				entered <- itemID
				switch itemID {
				case "wait":
					<-ctx.Done()
					return ctx.Err()
				case "fail":
					return errors.New("provider failure")
				default:
					return nil
				}
			},
		)
	hostCtx, stopHost := context.WithCancel(auth)
	defer stopHost()
	done := make(chan error, 1)
	go func() { done <- host.Run(hostCtx) }()
	require.NoError(t, installed.WaitUntilReady(ctx))
	require.True(t, registry.HasProvider(extension.Id))
	var generator project.InfrastructureGenerator
	require.NoError(t, container.ResolveNamed(project.InfraGenerationProviderKey("resources"), &generator))
	items := registry.Items()
	require.Len(t, items, 4)
	blocked, fail, success, wait := items[0], items[1], items[2], items[3]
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

	registry.CloseStreams()
	require.False(t, registry.HasProvider(extension.Id))
	stopHost()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("add provider host did not exit while the gRPC server was still running")
	}
	empty, err := rpc.Stream(auth)
	require.NoError(t, err)
	sendRegistration(t, empty)
	ack, err := empty.Recv()
	require.NoError(t, err)
	require.NotNil(t, ack.GetRegisterResponse())
	require.True(t, registry.HasProvider(extension.Id))
	require.Empty(t, registry.Items())
	err = fail.Run(ctx)
	require.Equal(t, codes.Unavailable, status.Code(err))
	registry.CloseStreams()
	_, err = empty.Recv()
	require.ErrorIs(t, err, io.EOF)
}

func sendRegistration(t *testing.T, stream v1beta.AddProviderService_StreamClient) {
	t.Helper()
	require.NoError(t, stream.Send(&v1beta.AddProviderMessage{
		RequestId: "registration",
		MessageType: &v1beta.AddProviderMessage_RegisterRequest{
			RegisterRequest: &v1beta.RegisterAddProviderRequest{},
		},
	}))
}
