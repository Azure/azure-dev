// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"azureaiagent/internal/exterrors"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	v1beta "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type initBetaProjectServer struct {
	v1beta.UnimplementedProjectServiceServer
	stable azdext.ProjectServiceServer
}

func (s initBetaProjectServer) Get(ctx context.Context, _ *v1beta.EmptyRequest) (*v1beta.GetProjectResponse, error) {
	response, err := s.stable.Get(ctx, &azdext.EmptyRequest{})
	if err != nil {
		return nil, err
	}
	data, err := proto.Marshal(response)
	if err != nil {
		return nil, err
	}
	betaResponse := new(v1beta.GetProjectResponse)
	if err := proto.Unmarshal(data, betaResponse); err != nil {
		return nil, err
	}
	return betaResponse, nil
}

func registerInitBetaProject(server *grpc.Server, project azdext.ProjectServiceServer) {
	v1beta.RegisterProjectServiceServer(server, initBetaProjectServer{stable: project})
}

func initTestProjectError(t *testing.T, code codes.Code, message, reason string) error {
	t.Helper()
	st := status.New(code, message)
	if reason != "" {
		var err error
		st, err = st.WithDetails(&errdetails.ErrorInfo{Domain: "azd.project", Reason: reason})
		require.NoError(t, err)
	}
	return st.Err()
}

func TestInitProjectDiscoveryDoesNotScaffoldOnReadFailure(t *testing.T) {
	for _, tt := range []struct {
		name        string
		projectFile bool
		code        codes.Code
		reason      string
		scaffold    bool
	}{
		{name: "typed absent project", code: codes.Unknown, reason: "PROJECT_NOT_FOUND", scaffold: true},
		{name: "typed read failure in an empty directory", code: codes.Unknown, reason: "PROJECT_READ_FAILED"},
		{name: "legacy fresh project", code: codes.Unknown},
		{name: "not found without project reason", code: codes.NotFound},
		{name: "unknown project reason", code: codes.Unknown, reason: "PROJECT_FUTURE_REASON"},
		{name: "legacy unreadable parent manifest", projectFile: true, code: codes.Unknown},
		{name: "unavailable on empty directory", code: codes.Unavailable},
		{name: "deadline", code: codes.DeadlineExceeded},
		{name: "canceled", code: codes.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			source := filepath.Join(root, "src")
			require.NoError(t, os.Mkdir(source, 0o700))
			t.Chdir(source)
			t.Setenv("AZD_EXEC_PROJECT_DIR", "")
			if tt.projectFile {
				require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yml"), []byte("name: ["), 0o600))
			}
			host := &initScopeHost{project: helpersProjectServer{
				err: initTestProjectError(t, tt.code, "project discovery failed", tt.reason),
			}}
			host.start(t)
			client, err := azdext.NewAzdClient()
			require.NoError(t, err)
			t.Cleanup(client.Close)
			for _, target := range []string{"", "image-agent"} {
				action := &InitFromCodeAction{azdClient: client, flags: &initFlags{}, projectTargetDir: target}
				_, err := action.ensureProject(t.Context())
				if tt.scaffold {
					require.ErrorContains(t, err, "fixture stopped before init writes")
				} else {
					require.Equal(t, tt.code, status.Code(err))
					require.ErrorContains(t, err, "project discovery failed")
				}
			}
			require.Equal(t, tt.scaffold, host.called("/Run"))
			require.True(t, host.called(v1beta.ProjectService_Get_FullMethodName))
			require.False(t, host.called("/SetValue"))
			require.NoFileExists(t, filepath.Join(source, "azure.yaml"))
		})
	}
}

func TestInitScaffoldErrorPreservesKnownWorkflowOutcome(t *testing.T) {
	t.Parallel()
	deadline := status.Error(codes.DeadlineExceeded, "workflow timed out")
	require.ErrorIs(t, initScaffoldError(deadline), deadline)
	for _, tt := range []struct {
		code codes.Code
		want string
	}{
		{codes.Canceled, exterrors.CodeCancelled},
		{codes.AlreadyExists, exterrors.CodeEnvironmentCreationFailed},
		{codes.Internal, exterrors.CodeProjectInitFailed},
	} {
		err := initScaffoldError(status.Error(tt.code, "workflow stopped"))
		local, ok := errors.AsType[*azdext.LocalError](err)
		require.True(t, ok, "%v", err)
		require.Equal(t, tt.want, local.Code)
	}
}
