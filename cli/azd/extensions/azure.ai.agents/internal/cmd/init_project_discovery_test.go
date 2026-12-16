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
		name          string
		code          codes.Code
		reason        string
		message       string
		scaffold      bool
		compatibility bool
	}{
		{name: "empty directory does not query the host", scaffold: true},
		{name: "host not found with local manifest", code: codes.Unknown, reason: "PROJECT_NOT_FOUND"},
		{name: "typed read failure", code: codes.Unknown, reason: "PROJECT_READ_FAILED"},
		{name: "legacy unknown without reason", code: codes.Unknown},
		{
			name: "legacy missing project without reason", code: codes.Unknown,
			message: initScopeNoProject, compatibility: true,
		},
		{name: "not found without project reason", code: codes.NotFound},
		{name: "unknown project reason", code: codes.Unknown, reason: "PROJECT_FUTURE_REASON"},
		{name: "unsupported beta discovery", code: codes.Unimplemented, compatibility: true},
		{name: "unavailable", code: codes.Unavailable},
		{name: "deadline", code: codes.DeadlineExceeded},
		{name: "canceled", code: codes.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			source := filepath.Join(root, "src")
			require.NoError(t, os.Mkdir(source, 0o700))
			t.Chdir(source)
			t.Setenv("AZD_EXEC_PROJECT_DIR", "")
			if !tt.scaffold {
				require.NoError(t, os.WriteFile(filepath.Join(source, "azure.yml"), []byte("name: ["), 0o600))
			}
			message := valueOrDefault(tt.message, "project discovery failed")
			host := &initScopeHost{project: helpersProjectServer{
				err: initTestProjectError(t, tt.code, message, tt.reason),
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
				} else if tt.compatibility {
					local, ok := errors.AsType[*azdext.LocalError](err)
					require.True(t, ok, "%v", err)
					require.Equal(t, azdext.LocalErrorCategoryCompatibility, local.Category)
					require.Equal(t, exterrors.CodeIncompatibleAzdVersion, local.Code)
					require.Contains(t, local.Message, message)
					require.Contains(t, local.Suggestion, "https://aka.ms/azd/upgrade")
				} else {
					require.Equal(t, tt.code, status.Code(err))
					require.ErrorContains(t, err, message)
				}
			}
			require.Equal(t, tt.scaffold, host.called("/Run"))
			require.Equal(t, !tt.scaffold, host.called(v1beta.ProjectService_Get_FullMethodName))
			require.False(t, host.called("/SetValue"))
			require.NoFileExists(t, filepath.Join(source, "azure.yaml"))
		})
	}
}

func TestInitScaffoldRejectsManifestInActualDestination(t *testing.T) {
	for _, tt := range []struct {
		name   string
		target string
	}{
		{name: "from code with different discovery directory"},
		{name: "image with existing nested target", target: "image-agent"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			t.Setenv("AZD_EXEC_PROJECT_DIR", "")
			if tt.target == "" {
				t.Setenv("AZD_EXEC_PROJECT_DIR", filepath.Join(root, "missing"))
			} else {
				require.NoError(t, os.Mkdir(tt.target, 0o700))
			}
			destination := filepath.Join(root, tt.target)
			path := filepath.Join(destination, "azure.yml")
			invalidManifest := []byte("name: [")
			require.NoError(t, os.WriteFile(path, invalidManifest, 0o600))

			host := &initScopeHost{}
			host.start(t)
			client, err := azdext.NewAzdClient()
			require.NoError(t, err)
			t.Cleanup(client.Close)
			action := &InitFromCodeAction{azdClient: client, flags: &initFlags{}, projectTargetDir: tt.target}
			_, err = action.ensureProject(t.Context())
			require.ErrorContains(t, err, "cannot scaffold over existing project manifest")
			require.ErrorContains(t, err, "azure.yml")
			require.False(t, host.called("/Run"))
			require.False(t, host.called(v1beta.ProjectService_Get_FullMethodName))
			require.NoFileExists(t, filepath.Join(destination, "azure.yaml"))
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, invalidManifest, content)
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
