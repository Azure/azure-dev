// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package middleware

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/azure/azure-dev/cli/azd/cmd/actions"
	"github.com/azure/azure-dev/cli/azd/internal"
	"github.com/azure/azure-dev/cli/azd/internal/grpcserver"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	contracts "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/extensions"
	"github.com/azure/azure-dev/cli/azd/pkg/infra/provisioning"
	"github.com/azure/azure-dev/cli/azd/pkg/ioc"
	"github.com/azure/azure-dev/cli/azd/pkg/project"
	"github.com/azure/azure-dev/cli/azd/test/mocks"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/propagation"
)

type listenerCancellationCommandRunner struct {
	started chan struct{}
	stopped chan struct{}
	ready   chan struct{}
}

func (r *listenerCancellationCommandRunner) Run(
	ctx context.Context,
	args exec.RunArgs,
) (exec.RunResult, error) {
	close(r.started)
	if r.ready != nil {
		client, auth, err := listenerClient(ctx, args)
		if err != nil {
			return exec.RunResult{}, err
		}
		defer client.Close()
		if _, err := client.Extension().Ready(auth, &azdext.ReadyRequest{}); err != nil {
			return exec.RunResult{}, err
		}
		close(r.ready)
	}
	<-ctx.Done()
	close(r.stopped)
	return exec.NewRunResult(0, "", ""), nil
}

func (r *listenerCancellationCommandRunner) RunList(
	context.Context,
	[]string,
	exec.RunArgs,
) (exec.RunResult, error) {
	panic("unexpected RunList call")
}

func (r *listenerCancellationCommandRunner) ToolInPath(string) error {
	return nil
}

func newExtensionsMiddlewareTestServer(service azdext.ExtensionServiceServer) *grpcserver.Server {
	return newExtensionsMiddlewareTestServerWithProviders(
		service, azdext.UnimplementedProvisioningServiceServer{}, contracts.UnimplementedInfraGenerationServiceServer{},
	)
}

func newExtensionsMiddlewareTestServerWithProviders(
	service azdext.ExtensionServiceServer,
	provisioningService azdext.ProvisioningServiceServer,
	generatorService contracts.InfraGenerationServiceServer,
) *grpcserver.Server {
	return newExtensionsMiddlewareWorkflowTestServer(
		service, provisioningService, generatorService, azdext.UnimplementedWorkflowServiceServer{},
	)
}

func newExtensionsMiddlewareWorkflowTestServer(
	service azdext.ExtensionServiceServer,
	provisioningService azdext.ProvisioningServiceServer,
	generatorService contracts.InfraGenerationServiceServer,
	workflowService azdext.WorkflowServiceServer,
) *grpcserver.Server {
	return grpcserver.NewServer(
		azdext.UnimplementedProjectServiceServer{},
		azdext.UnimplementedEnvironmentServiceServer{},
		azdext.UnimplementedPromptServiceServer{},
		azdext.UnimplementedUserConfigServiceServer{},
		azdext.UnimplementedDeploymentServiceServer{},
		azdext.UnimplementedEventServiceServer{},
		contracts.UnimplementedComposeServiceServer{},
		workflowService,
		service,
		azdext.UnimplementedServiceTargetServiceServer{},
		azdext.UnimplementedFrameworkServiceServer{},
		azdext.UnimplementedContainerServiceServer{},
		azdext.UnimplementedAccountServiceServer{},
		azdext.UnimplementedAiModelServiceServer{},
		contracts.UnimplementedCopilotServiceServer{},
		provisioningService,
		azdext.UnimplementedValidationServiceServer{},
		azdext.UnimplementedTelemetryServiceServer{},
		contracts.UnimplementedCommandResultServiceServer{},
		generatorService,
	)
}

func listenerClient(ctx context.Context, args exec.RunArgs) (*azdext.AzdClient, context.Context, error) {
	var address, token string
	for _, entry := range args.Env {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "AZD_SERVER":
			address = value
		case "AZD_ACCESS_TOKEN":
			token = value
		}
	}
	client, err := azdext.NewAzdClient(azdext.WithAddress(address))
	return client, azdext.WithAccessToken(ctx, token), err
}

func TestStartAndWaitExtension_PropagatesTraceContext(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("AZD_CONFIG_DIR", configDir)

	extensionPath := filepath.Join("extensions", "test-ext", "bin", "test-ext")
	fullPath := filepath.Join(configDir, extensionPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
	require.NoError(t, os.WriteFile(fullPath, []byte("test"), 0o600))

	mockCtx := mocks.NewMockContext(t.Context())
	var captured exec.RunArgs
	listenErr := errors.New("listen failed")
	mockCtx.CommandRunner.When(func(args exec.RunArgs, _ string) bool {
		captured = args
		return true
	}).SetError(listenErr)

	traceparent := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	ctx := propagation.TraceContext{}.Extract(t.Context(), propagation.MapCarrier{
		"traceparent": traceparent,
		"tracestate":  "vendor=value",
	})
	extension := &extensions.Extension{
		Id:   "test-ext",
		Path: extensionPath,
	}
	serverInfo := &grpcserver.ServerInfo{
		Address:    "127.0.0.1:1234",
		SigningKey: []byte("01234567890123456789012345678901"),
	}

	process, err := startAndWaitExtension(
		ctx,
		ctx,
		extension,
		extensions.NewRunner(mockCtx.CommandRunner),
		serverInfo,
		extensionStartOptions{
			debug:       true,
			cwd:         "work",
			environment: "test",
			forceColor:  true,
			noPrompt:    true,
		},
	)

	require.ErrorIs(t, err, listenErr)
	require.NotNil(t, process)
	<-process.done
	require.Equal(t, fullPath, captured.Cmd)
	require.Equal(t, []string{"listen", "--debug"}, captured.Args)
	require.Contains(t, captured.Env, "AZD_SERVER=127.0.0.1:1234")
	require.Contains(t, captured.Env, "FORCE_COLOR=1")
	require.Contains(t, captured.Env, "TRACEPARENT="+traceparent)
	require.Contains(t, captured.Env, "TRACESTATE=vendor=value")
	require.Contains(t, captured.Env, "AZD_DEBUG=true")
	require.Contains(t, captured.Env, "AZD_NO_PROMPT=true")
	require.Contains(t, captured.Env, "AZD_CWD=work")
	require.Contains(t, captured.Env, "AZD_ENVIRONMENT=test")
}

func TestExtensionsMiddleware_Run_ContinuesAfterExtensionStartFailure(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("AZD_CONFIG_DIR", configDir)

	extensionPath := filepath.Join("extensions", "test-ext", "bin", "test-ext")
	fullPath := filepath.Join(configDir, extensionPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
	require.NoError(t, os.WriteFile(fullPath, []byte("test"), 0o600))

	mockCtx := mocks.NewMockContext(t.Context())
	extension := &extensions.Extension{
		Id:           "test-ext",
		Path:         extensionPath,
		Capabilities: []extensions.CapabilityType{extensions.LifecycleEventsCapability},
	}
	manager := createExtensionsManager(
		t,
		mockCtx,
		map[string]*extensions.Extension{extension.Id: extension},
	)
	startErr := errors.New("listen failed")
	mockCtx.CommandRunner.When(func(exec.RunArgs, string) bool {
		return true
	}).SetError(startErr)
	ioc.RegisterInstance[*grpcserver.Server](
		mockCtx.Container,
		newExtensionsMiddlewareTestServer(grpcserver.NewExtensionService(manager)),
	)

	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.Bool("debug", true, "")
	flags.String("cwd", "work", "")
	flags.String("environment", "test", "")
	middleware := &ExtensionsMiddleware{
		extensionManager: manager,
		extensionRunner:  extensions.NewRunner(mockCtx.CommandRunner),
		serviceLocator:   mockCtx.Container,
		console:          mockCtx.Console,
		options:          &Options{Flags: flags},
		globalOptions:    &internal.GlobalCommandOptions{NoPrompt: true},
	}
	next, calls := nextCounter()

	result, err := middleware.Run(t.Context(), next)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 1, *calls)
}

type nestedAddTestProvider struct {
	azdext.ProvisioningProvider
	listener int32
}

func (p nestedAddTestProvider) Initialize(context.Context, string, *azdext.ProvisioningOptions) error {
	if p.listener != 1 {
		return errors.New("expected the parent provisioning provider")
	}
	return nil
}

func (p nestedAddTestProvider) Generate(
	context.Context, *contracts.InfraGenerateRequest,
) (*contracts.InfraGenerateResponse, error) {
	if p.listener != 1 {
		return nil, errors.New("expected the parent infrastructure generator")
	}
	return &contracts.InfraGenerateResponse{Entry: &contracts.ProvisioningOptions{Provider: "bicep"}}, nil
}

func TestExtensionsMiddleware_NestedAddPreservesParentProviders(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("AZD_CONFIG_DIR", configDir)
	extensionPath := filepath.Join("extensions", "test-ext")
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(configDir, extensionPath)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, extensionPath), []byte("test"), 0o600))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	mockCtx := mocks.NewMockContext(ctx)
	manager := createExtensionsManager(t, mockCtx, map[string]*extensions.Extension{
		"azure.resources": {
			Id:   "azure.resources",
			Path: extensionPath,
			Capabilities: []extensions.CapabilityType{
				extensions.LifecycleEventsCapability,
				extensions.ProvisioningProviderCapability,
				extensions.InfraGenerationProviderCapability,
				extensions.AddProviderCapability,
			},
			Providers: []extensions.Provider{
				{Name: "resources", Type: extensions.ProvisioningProviderType},
				{Name: "resources", Type: extensions.InfraGenerationProviderType},
			},
		},
	})
	installed, err := manager.ListInstalled()
	require.NoError(t, err)
	lifecycleOutput := installed["azure.resources"].StdOut()
	extensionService := grpcserver.NewExtensionService(manager)
	// Command scopes have different gRPC servers but share provider services and their registrations.
	provisioningService := grpcserver.NewProvisioningService(mockCtx.Container, manager)
	generatorService := grpcserver.NewInfraGenerationService(mockCtx.Container, manager)
	ioc.RegisterInstance(mockCtx.Container, newExtensionsMiddlewareTestServerWithProviders(
		extensionService, provisioningService, generatorService,
	))
	addContainer, err := mockCtx.Container.NewScope()
	require.NoError(t, err)
	addServer := newExtensionsMiddlewareTestServerWithProviders(extensionService, provisioningService, generatorService)
	registry := grpcserver.NewAddProviderRegistry()
	addServer.WithOptions(grpcserver.WithAddProviderRegistry(registry))
	ioc.RegisterInstance(addContainer, addServer)

	var started atomic.Int32
	parentStarted := make(chan exec.RunArgs, 1)
	addDone := make(chan error, 1)
	mockCtx.CommandRunner.When(func(exec.RunArgs, string) bool { return true }).
		RespondContextFn(func(ctx context.Context, args exec.RunArgs) (exec.RunResult, error) {
			client, auth, err := listenerClient(ctx, args)
			if err != nil {
				return exec.RunResult{}, err
			}
			defer client.Close()
			p := nestedAddTestProvider{listener: started.Add(1)}
			if p.listener == 1 {
				parentStarted <- args
			}
			host := azdext.NewExtensionHost(client).
				WithProvisioningProvider("resources", func() azdext.ProvisioningProvider { return p }).
				WithBetaInfraGenerationProvider("resources", p).
				WithBetaAddProvider(
					"Resources", []*contracts.AddItem{{Id: "resource", DisplayName: "Resource"}},
					func(context.Context, string) error {
						_, outErr := io.WriteString(args.StdOut, "child stdout\n")
						_, errErr := io.WriteString(args.Stderr, "child stderr\n")
						return errors.Join(outErr, errErr)
					},
				)
			err = host.Run(auth)
			if p.listener == 2 {
				addDone <- err
			}
			return exec.RunResult{}, err
		})
	runner := extensions.NewRunner(mockCtx.CommandRunner)
	options := &internal.GlobalCommandOptions{NoPrompt: true}
	middleware := NewExtensionsMiddleware(
		&Options{Flags: pflag.NewFlagSet("up", pflag.ContinueOnError)},
		mockCtx.Container, manager, runner, mockCtx.Console, options,
	)
	activator := NewExtensionActivator(addContainer, manager, runner, options)

	assertParentProviders := func() {
		var provider provisioning.Provider
		require.NoError(t, mockCtx.Container.ResolveNamed("resources", &provider))
		require.NoError(t, provider.Initialize(ctx, configDir, provisioning.Options{Provider: "resources"}))
		var generator project.InfrastructureGenerator
		require.NoError(t, mockCtx.Container.ResolveNamed(project.InfraGenerationProviderKey("resources"), &generator))
		_, err := generator.Generate(ctx, &contracts.InfraGenerateRequest{
			Entry:   &contracts.ProvisioningOptions{Provider: "resources"},
			Options: &contracts.InfraGenerateOptions{},
		})
		require.NoError(t, err)
	}

	_, err = middleware.Run(ctx, func(ctx context.Context) (*actions.ActionResult, error) {
		assertParentProviders()
		parentArgs := <-parentStarted
		var lifecyclePreview bytes.Buffer
		lifecycleOutput.AddWriter(&lifecyclePreview)
		defer lifecycleOutput.RemoveWriter(&lifecyclePreview)

		items, cleanup, err := activator.StartAddProviders(WithChildAction(ctx), "", registry, func(error) {})
		defer cleanup()
		if err != nil {
			return nil, err
		}
		require.Len(t, items, 1)
		require.Equal(t, "resource", items[0].ID())
		var stdout, stderr bytes.Buffer
		defer items[0].AttachOutput(&stdout, &stderr)()
		_, err = io.WriteString(parentArgs.StdOut, "parent stdout\n")
		require.NoError(t, err)
		_, err = io.WriteString(parentArgs.Stderr, "parent stderr\n")
		require.NoError(t, err)
		require.NoError(t, items[0].Run(ctx))
		assertParentProviders()

		cleanup()
		select {
		case err := <-addDone:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal("add listener did not stop after its stream closed")
		}
		require.Equal(t, "child stdout\n", stdout.String())
		require.Equal(t, "child stderr\n", stderr.String())
		require.Equal(t, "parent stdout\n", lifecyclePreview.String())
		assertParentProviders()
		return nil, nil
	})
	require.NoError(t, err)
	require.EqualValues(t, 2, started.Load())
}

func TestStartAndWaitExtension_StopsListenerThatNeverBecomesReady(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("AZD_CONFIG_DIR", configDir)
	extensionPath := filepath.Join("extensions", "test-ext", "bin", "test-ext")
	fullPath := filepath.Join(configDir, extensionPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
	require.NoError(t, os.WriteFile(fullPath, []byte("test"), 0o600))

	runner := &listenerCancellationCommandRunner{
		started: make(chan struct{}),
		stopped: make(chan struct{}),
	}
	extension := &extensions.Extension{
		Id:   "test-ext",
		Path: extensionPath,
	}
	serverInfo := &grpcserver.ServerInfo{
		Address:    "127.0.0.1:1234",
		SigningKey: []byte("01234567890123456789012345678901"),
	}

	// The readiness deadline comes from this parent, standing in for AZD_EXT_TIMEOUT.
	readyParentCtx, cancelReady := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancelReady()

	processCtx, cancelProcesses := context.WithCancel(context.WithoutCancel(t.Context()))
	defer cancelProcesses()

	process, err := startAndWaitExtension(
		readyParentCtx,
		processCtx,
		extension,
		extensions.NewRunner(runner),
		serverInfo,
		extensionStartOptions{},
	)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotNil(t, process)

	select {
	case <-process.done:
	default:
		t.Fatal("listener was still running after it failed to become ready")
	}

	// Only the failed listener is stopped. Other extensions share processCtx and must keep running.
	require.NoError(t, processCtx.Err())
}

func TestShutdownExtensionProcesses_AutomaticallyCancelsUnresponsiveListener(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("AZD_CONFIG_DIR", configDir)
	extensionPath := filepath.Join("extensions", "test-ext", "bin", "test-ext")
	fullPath := filepath.Join(configDir, extensionPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
	require.NoError(t, os.WriteFile(fullPath, []byte("test"), 0o600))

	runner := &listenerCancellationCommandRunner{
		started: make(chan struct{}),
		stopped: make(chan struct{}),
		ready:   make(chan struct{}),
	}
	extension := &extensions.Extension{
		Id:   "test-ext",
		Path: extensionPath,
	}
	mockCtx := mocks.NewMockContext(t.Context())
	manager := createExtensionsManager(t, mockCtx, map[string]*extensions.Extension{extension.Id: extension})
	server := newExtensionsMiddlewareTestServer(grpcserver.NewExtensionService(manager))
	serverInfo, err := server.Start()
	require.NoError(t, err)

	processCtx, cancelProcess := context.WithCancel(context.WithoutCancel(t.Context()))
	defer cancelProcess()
	process, err := startAndWaitExtension(
		t.Context(),
		processCtx,
		extension,
		extensions.NewRunner(runner),
		serverInfo,
		extensionStartOptions{},
	)
	require.NoError(t, err)
	require.NotNil(t, process)

	select {
	case <-runner.ready:
	case <-time.After(time.Second):
		t.Fatal("listener process did not receive the readiness acknowledgement")
	}

	shutdownExtensionProcessesWithGracePeriod(
		server,
		cancelProcess,
		[]*extensionProcess{process},
		20*time.Millisecond,
	)

	select {
	case <-runner.stopped:
	case <-time.After(time.Second):
		t.Fatal("listener process was not canceled after the shutdown grace period")
	}
}
