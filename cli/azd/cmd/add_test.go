// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Masterminds/semver/v3"
	"github.com/azure/azure-dev/cli/azd/cmd/actions"
	"github.com/azure/azure-dev/cli/azd/internal"
	v1beta "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
	"github.com/azure/azure-dev/cli/azd/pkg/config"
	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/extensions"
	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/azure/azure-dev/cli/azd/pkg/ioc"
	"github.com/azure/azure-dev/cli/azd/test/mocks"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

type addTestConsole struct {
	input.Console
	handles input.ConsoleHandles
}

func (c addTestConsole) Handles() input.ConsoleHandles {
	return c.handles
}

func TestAddListsAvailableProvidersWithoutCheckingProjectCompatibility(t *testing.T) {
	t.Setenv("AZD_ALPHA_ENABLE_ADD_PROVIDER", "true")
	configDir := t.TempDir()
	t.Setenv("AZD_CONFIG_DIR", configDir)
	t.Setenv("AZURE_DEV_COLLECT_TELEMETRY", "no")
	t.Setenv("NO_COLOR", "1")
	projectDir := t.TempDir()
	t.Chdir(projectDir)
	require.NoError(t, os.WriteFile("azure.yaml", []byte("name: test-add\n"), 0o600))
	require.NoError(t, os.Mkdir("infra", 0o700))
	require.NoError(t, os.WriteFile(filepath.Join("infra", "main.bicep"), []byte("// template\n"), 0o600))

	registry := filepath.Join(t.TempDir(), "registry.json")
	require.NoError(t, os.WriteFile(registry, []byte(`{
		"schemaVersion": "1.0",
		"extensions": [
			{"id": "test.add", "versions": [{"version": "1.0.0", "capabilities": ["add-provider"]}]},
			{"id": "test.other", "versions": [{"version": "1.0.0", "capabilities": ["custom-commands"]}]}
		]
	}`), 0o600))
	userConfig := fmt.Sprintf(`{"extension":{"sources":{"local":{"name":"local","type":"file","location":%q}}}}`, registry)
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.json"), []byte(userConfig), 0o600))

	mockCtx := mocks.NewMockContext(t.Context())
	args := []string{"add", "--no-prompt"}
	options := &internal.GlobalCommandOptions{}
	require.NoError(t, ParseGlobalFlags(args, options))
	ioc.RegisterInstance(mockCtx.Container, options)
	root := NewRootCmd(false, nil, mockCtx.Container)
	mockCtx.Container.MustRegisterScoped(func() input.Console { return mockCtx.Console })
	root.SetArgs(args)
	err := root.ExecuteContext(t.Context())

	require.ErrorContains(t, err, "no extension that supports azd add is installed")
	rendered := strings.Join(mockCtx.Console.Output(), "\n")
	require.NotContains(t, rendered, "incompatible project")
	require.Contains(t, rendered, "Available extensions that support \"azd add\":")
	require.Contains(t, rendered, "test.add (source: local)")
	require.Contains(t, rendered, "azd extension install <id> --source <source>")
	require.NotContains(t, rendered, "test.other")
	require.NoDirExists(t, filepath.Join(projectDir, ".azure"))
}

func TestSuggestAddExtensionsReportsOnlyActionableCompatibility(t *testing.T) {
	t.Setenv("AZD_CONFIG_DIR", t.TempDir())
	t.Setenv("NO_COLOR", "1")

	for _, tt := range []struct {
		name               string
		blockedInstalled   *extensions.Extension
		hasCompatibleOlder bool
		hasAlternative     bool
		installedOther     *extensions.Extension
		wantCompatibility  bool
		wantSuggestion     string
	}{
		{name: "all installs incompatible", wantCompatibility: true},
		{
			name: "compatible install takes precedence", hasAlternative: true,
			wantSuggestion: "test.other (source: azd)",
		},
		{
			name: "compatible update takes precedence", hasAlternative: true,
			installedOther: &extensions.Extension{Id: "test.other", Version: "1.0.0"},
			wantSuggestion: "azd extension update test.other --source azd --version 2.0.0",
		},
		{
			name: "same-source update incompatible", hasCompatibleOlder: true,
			blockedInstalled:  &extensions.Extension{Id: "test.blocked", Version: "1.0.0"},
			wantCompatibility: true,
		},
		{
			name:             "incompatible release from another source is not an update",
			blockedInstalled: &extensions.Extension{Id: "test.blocked", Version: "1.0.0", Source: "other"},
			wantSuggestion:   "are available to install or update",
		},
		{
			name:             "incompatible release older than installed is not an update",
			blockedInstalled: &extensions.Extension{Id: "test.blocked", Version: "3.0.0"},
			wantSuggestion:   "are available to install or update",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			mockCtx := mocks.NewMockContext(ctx)
			userConfigManager := config.NewUserConfigManager(mockCtx.ConfigManager)
			sourceManager := extensions.NewSourceManager(mockCtx.Container, userConfigManager, mockCtx.HttpClient)
			manager, err := extensions.NewManagerWithOptions(
				userConfigManager, sourceManager, nil, mockCtx.HttpClient,
				extensions.ManagerOptions{AzdVersion: semver.MustParse("1.0.0")},
			)
			require.NoError(t, err)
			installed, err := manager.ListInstalled()
			require.NoError(t, err)
			for _, extension := range []*extensions.Extension{tt.blockedInstalled, tt.installedOther} {
				if extension != nil {
					installed[extension.Id] = extension
				}
			}

			addCapability := []extensions.CapabilityType{extensions.AddProviderCapability}
			blocked := &extensions.ExtensionMetadata{Id: "test.blocked", Versions: []extensions.ExtensionVersion{{
				Version: "2.0.0", Capabilities: addCapability, RequiredAzdVersion: ">= 2.0.0",
			}}}
			if tt.hasCompatibleOlder {
				blocked.Versions = append(blocked.Versions, extensions.ExtensionVersion{
					Version: "1.0.0", Capabilities: addCapability,
				})
			}
			catalogue := []*extensions.ExtensionMetadata{blocked}
			if tt.hasAlternative {
				catalogue = append(catalogue, &extensions.ExtensionMetadata{
					Id: "test.other", Versions: []extensions.ExtensionVersion{{Version: "2.0.0", Capabilities: addCapability}},
				})
			}
			mockCtx.HttpClient.When(func(req *http.Request) bool {
				return req.URL.String() == "https://aka.ms/azd/extensions/registry"
			}).RespondFn(func(req *http.Request) (*http.Response, error) {
				return mocks.CreateHttpResponseWithBody(req, http.StatusOK, extensions.Registry{
					SchemaVersion: extensions.CurrentRegistrySchemaVersion, Extensions: catalogue,
				})
			})

			err = internal.WrapErrorWithSuggestion(suggestAddExtensions(ctx, manager))
			suggestion, ok := errors.AsType[*internal.ErrorWithSuggestion](err)
			require.True(t, ok, "%v", err)
			_, incompatible := errors.AsType[*extensions.ExtensionAzdVersionIncompatibleError](err)
			require.Equal(t, tt.wantCompatibility, incompatible)
			if tt.wantCompatibility {
				require.ErrorContains(t, err, "not compatible with azd 1.0.0")
				require.Contains(t, suggestion.Suggestion, `">= 2.0.0"`)
			} else {
				require.Contains(t, suggestion.Suggestion, tt.wantSuggestion)
				require.NotContains(t, suggestion.Suggestion, "test.blocked")
			}
		})
	}
}

func TestAddRoutesProjectsWithTopLevelResourcesToBuiltInFlow(t *testing.T) {
	t.Setenv("AZD_ALPHA_ENABLE_ADD_PROVIDER", "true")
	t.Setenv("AZD_CONFIG_DIR", t.TempDir())
	t.Setenv("AZURE_DEV_COLLECT_TELEMETRY", "no")
	t.Setenv("AZD_NON_INTERACTIVE", "false")
	projectDir := t.TempDir()
	t.Chdir(projectDir)
	require.NoError(t, os.WriteFile("azure.yaml", []byte("name: test-add\nresources:\n  db:\n    type: db.postgres\n"), 0o600))

	mockCtx := mocks.NewMockContext(t.Context())
	args := []string{"add"}
	options := &internal.GlobalCommandOptions{}
	require.NoError(t, ParseGlobalFlags(args, options))
	ioc.RegisterInstance(mockCtx.Container, options)
	root := NewRootCmd(false, nil, mockCtx.Container)
	mockCtx.Container.MustRegisterScoped(func() input.Console { return mockCtx.Console })
	ranLegacy := false
	mockCtx.Container.MustRegisterNamedScoped(legacyAddActionName, func() actions.Action {
		return actions.ActionFunc(func(context.Context) (*actions.ActionResult, error) {
			ranLegacy = true
			return nil, nil
		})
	})
	root.SetArgs(args)

	require.NoError(t, root.ExecuteContext(t.Context()))
	require.True(t, ranLegacy)
	require.NoDirExists(t, filepath.Join(projectDir, ".azure"))
}

func TestAddUsesBuiltInFlowByDefault(t *testing.T) {
	t.Setenv("AZD_CONFIG_DIR", t.TempDir())
	t.Setenv("AZD_NON_INTERACTIVE", "false")
	t.Setenv("AZD_ALPHA_ENABLE_ADD_PROVIDER", "")
	t.Setenv("AZD_ALPHA_ENABLE_ADD.PROVIDER", "")
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("azure.yaml", []byte("name: test-add\n"), 0o600))

	mockCtx := mocks.NewMockContext(t.Context())
	args := []string{"add"}
	options := &internal.GlobalCommandOptions{}
	require.NoError(t, ParseGlobalFlags(args, options))
	ioc.RegisterInstance(mockCtx.Container, options)
	root := NewRootCmd(false, nil, mockCtx.Container)
	legacyErr := errors.New("built-in add ran")
	mockCtx.Container.MustRegisterNamedScoped(legacyAddActionName, func() actions.Action {
		return actions.ActionFunc(func(context.Context) (*actions.ActionResult, error) {
			return nil, legacyErr
		})
	})
	root.SetArgs(args)

	require.ErrorIs(t, root.ExecuteContext(t.Context()), legacyErr)
}

func TestAddProviderDispatch(t *testing.T) {
	t.Setenv("AZD_ALPHA_ENABLE_ADD_PROVIDER", "true")
	tests := []struct {
		name        string
		noProject   bool
		noPrompt    bool
		noItems     bool
		update      bool
		source      string
		partialFail bool
		startupErr  error
		wantErr     string
		wantInvoked bool
	}{
		{name: "select without default environment", wantInvoked: true},
		{name: "select without project", noProject: true, wantInvoked: true},
		{name: "select after another provider fails", partialFail: true, wantInvoked: true},
		{name: "no prompt", noPrompt: true, wantErr: "requires interactive input"},
		{name: "startup failure", startupErr: errors.New("listener failed"), wantErr: "listener failed"},
		{
			name: "empty provider falls back without a project", noItems: true, noProject: true,
			wantErr: "no installed extension offered anything to add",
		},
		{
			name: "empty provider with an available update", noItems: true, update: true,
			wantErr: "no installed extension offered anything to add",
		},
		{
			name: "empty provider with a newer version in a different source", noItems: true, update: true,
			source: "dev", wantErr: "no installed extension offered anything to add",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configDir := t.TempDir()
			t.Setenv("AZD_CONFIG_DIR", configDir)
			t.Setenv("AZURE_DEV_COLLECT_TELEMETRY", "no")
			t.Setenv("AZD_NON_INTERACTIVE", "false")
			t.Setenv("NO_COLOR", "1")
			projectDir := t.TempDir()
			t.Chdir(projectDir)
			if !tt.noProject {
				require.NoError(t, os.WriteFile("azure.yaml", []byte("name: test-add\ninfra:\n  provider: custom\n"), 0o600))
			}

			extensionPath := filepath.Join("extensions", "test.add", "bin", "test-add")
			fullPath := filepath.Join(configDir, extensionPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o700))
			require.NoError(t, os.WriteFile(fullPath, []byte("mock"), 0o600))

			mockCtx := mocks.NewMockContext(t.Context())
			if tt.noItems {
				version := "1.0.0"
				if tt.update {
					version = "2.0.0"
				}
				mockCtx.HttpClient.When(func(req *http.Request) bool {
					return req.URL.String() == "https://aka.ms/azd/extensions/registry"
				}).RespondFn(func(req *http.Request) (*http.Response, error) {
					return mocks.CreateHttpResponseWithBody(req, http.StatusOK, extensions.Registry{
						SchemaVersion: extensions.CurrentRegistrySchemaVersion,
						Extensions: []*extensions.ExtensionMetadata{{
							Id: "test.add",
							Versions: []extensions.ExtensionVersion{{
								Version:      version,
								Capabilities: []extensions.CapabilityType{extensions.AddProviderCapability},
							}},
						}},
					})
				})
			}
			manager := newExtensionActionTestManager(t, mockCtx, &extensions.Extension{
				Id: "test.add", DisplayName: "Test Extension", Path: extensionPath, Version: "1.0.0",
				Capabilities: []extensions.CapabilityType{extensions.AddProviderCapability},
				Source:       tt.source,
			})
			if tt.partialFail {
				failedPath := filepath.Join("extensions", "test.failed", "bin", "test-failed")
				failedFullPath := filepath.Join(configDir, failedPath)
				require.NoError(t, os.MkdirAll(filepath.Dir(failedFullPath), 0o700))
				require.NoError(t, os.WriteFile(failedFullPath, []byte("mock"), 0o600))
				installed, err := manager.ListInstalled()
				require.NoError(t, err)
				installed["test.failed"] = &extensions.Extension{
					Id: "test.failed", Path: failedPath, Capabilities: []extensions.CapabilityType{extensions.AddProviderCapability},
				}
				mockCtx.CommandRunner.When(func(args exec.RunArgs, _ string) bool { return args.Cmd == failedFullPath }).
					RespondContextFn(func(context.Context, exec.RunArgs) (exec.RunResult, error) {
						return exec.RunResult{}, errors.New("other listener failed")
					})
			}
			args := []string{"add"}
			if tt.noPrompt {
				args = append(args, "--no-prompt")
			}
			options := &internal.GlobalCommandOptions{}
			require.NoError(t, ParseGlobalFlags(args, options))
			ioc.RegisterInstance(mockCtx.Container, options)
			root := NewRootCmd(false, nil, mockCtx.Container)
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			ioc.RegisterInstance(mockCtx.Container, manager)
			ioc.RegisterInstance(mockCtx.Container, extensions.NewRunner(mockCtx.CommandRunner))
			mockCtx.Container.MustRegisterScoped(func() input.Console {
				handles := mockCtx.Console.Handles()
				handles.Stdout = root.OutOrStdout()
				handles.Stderr = root.ErrOrStderr()
				return addTestConsole{Console: mockCtx.Console, handles: handles}
			})

			var prompted bool
			mockCtx.Console.WhenSelect(func(options input.ConsoleOptions) bool {
				return options.Message == "What would you like to add?"
			}).RespondFn(func(options input.ConsoleOptions) (any, error) {
				prompted = true
				require.Equal(t, []string{
					"(Resources) Same (test.add: a)", "(Resources) Same (test.add: b)",
				}, options.Options)
				require.Nil(t, options.DefaultValue)
				return 1, nil
			})

			invoked := make(chan *v1beta.AddItemRequest, 1)
			stopped := make(chan struct{})
			var listenerArgs exec.RunArgs
			items := []*v1beta.AddItem{
				{Id: "b", DisplayName: "Same"},
				{Id: "a", DisplayName: "Same"},
			}
			if tt.noItems {
				items = nil
			}
			mockCtx.CommandRunner.When(func(args exec.RunArgs, _ string) bool { return args.Cmd == fullPath }).
				RespondContextFn(func(ctx context.Context, args exec.RunArgs) (exec.RunResult, error) {
					defer close(stopped)
					listenerArgs = args
					if tt.startupErr != nil {
						return exec.RunResult{}, tt.startupErr
					}
					return exec.RunResult{}, fakeAddListener(ctx, args, items, invoked)
				})

			root.SetArgs(args)
			err := root.ExecuteContext(t.Context())
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
			if tt.noItems {
				suggestion, ok := errors.AsType[*internal.ErrorWithSuggestion](err)
				require.True(t, ok)
				require.NotContains(t, suggestion.Suggestion, "azd extension install")
				if tt.update && tt.source == "" {
					require.Contains(t, suggestion.Suggestion, "azd extension update test.add --source azd --version 2.0.0")
				} else {
					require.Contains(t, suggestion.Suggestion, "are available to install or update")
					require.NotContains(t, suggestion.Suggestion, "test.add")
				}
			}
			if tt.partialFail {
				rendered := strings.Join(mockCtx.Console.Output(), "\n")
				require.Contains(t, rendered, "Warning: extension 'test.failed' failed to start:")
				require.Contains(t, rendered, "other listener failed")
			}
			require.Equal(t, tt.wantInvoked, prompted)
			if tt.wantInvoked {
				require.Len(t, invoked, 1)
				request := <-invoked
				require.Equal(t, "b", request.GetId())
			} else {
				require.Empty(t, invoked)
			}
			select {
			case <-stopped:
			default:
				t.Fatal("extension listener was not stopped")
			}
			if tt.wantInvoked {
				require.Equal(t, "Saved resources configuration\nRun azd provision\n", stdout.String())
				require.Equal(t, "Resource name is invalid\n", stderr.String())

				for _, writer := range []io.Writer{listenerArgs.StdOut, listenerArgs.Stderr} {
					_, err := io.WriteString(writer, "after cleanup\n")
					require.NoError(t, err)
				}
				require.NotContains(t, stdout.String(), "after cleanup")
				require.NotContains(t, stderr.String(), "after cleanup")
			} else {
				require.NotContains(t, stdout.String(), "listener startup")
				require.NotContains(t, stderr.String(), "listener startup")
			}
			require.NoDirExists(t, filepath.Join(projectDir, ".azure"))
		})
	}
}

func fakeAddListener(
	ctx context.Context, args exec.RunArgs, items []*v1beta.AddItem, invoked chan<- *v1beta.AddItemRequest,
) error {
	for _, writer := range []io.Writer{args.StdOut, args.Stderr} {
		if _, err := io.WriteString(writer, "listener startup\n"); err != nil {
			return err
		}
	}
	env := map[string]string{}
	for _, value := range args.Env {
		key, value, _ := strings.Cut(value, "=")
		env[key] = value
	}
	conn, err := grpc.NewClient(env["AZD_SERVER"], grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", env["AZD_ACCESS_TOKEN"])
	stream, err := v1beta.NewAddProviderServiceClient(conn).Stream(ctx)
	if err != nil {
		return err
	}
	err = stream.Send(&v1beta.AddProviderMessage{
		RequestId: "register",
		MessageType: &v1beta.AddProviderMessage_RegisterRequest{
			RegisterRequest: &v1beta.RegisterAddProviderRequest{Items: items, Category: "Resources"},
		},
	})
	if err != nil {
		return err
	}
	if ack, err := stream.Recv(); err != nil || ack.GetRegisterResponse() == nil {
		return fmt.Errorf("receiving add provider registration acknowledgement: %w", err)
	}
	if _, err := v1beta.NewExtensionServiceClient(conn).Ready(ctx, &v1beta.ReadyRequest{}); err != nil {
		return err
	}
	msg, err := stream.Recv()
	if err != nil {
		return nil // The host may shut down without a selection.
	}

	invoked <- msg.GetAddRequest()
	if _, err := io.WriteString(args.Stderr, "Resource name is invalid\n"); err != nil {
		return err
	}
	if _, err := io.WriteString(args.StdOut, "Saved resources configuration\n"); err != nil {
		return err
	}
	if err := stream.Send(&v1beta.AddProviderMessage{
		RequestId: msg.GetRequestId(),
		MessageType: &v1beta.AddProviderMessage_AddResponse{
			AddResponse: &v1beta.AddItemResponse{},
		},
	}); err != nil {
		return err
	}
	// Simulate the process IO copy delivering the last bytes after the gRPC response.
	_, _ = stream.Recv()
	_, err = io.WriteString(args.StdOut, "Run azd provision\n")
	return err
}
