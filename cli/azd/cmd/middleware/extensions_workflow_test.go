// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package middleware

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	"github.com/azure/azure-dev/cli/azd/pkg/workflow"
	"github.com/azure/azure-dev/cli/azd/test/mocks"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

type listenerWorkflowCommandRunner func(context.Context, []string) error

func (r listenerWorkflowCommandRunner) ExecuteContext(ctx context.Context, args []string) error {
	return r(WithChildAction(ctx), args)
}

func TestExtensionsMiddleware_AddProviderWorkflowStartsOrReusesProvisioningListener(t *testing.T) {
	for _, tt := range []struct {
		name     string
		parentUp bool
	}{
		{name: "top-level add"},
		{name: "add nested in up", parentUp: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			configDir := t.TempDir()
			t.Setenv("AZD_CONFIG_DIR", configDir)
			extensionPath := "test-ext"
			require.NoError(t, os.WriteFile(filepath.Join(configDir, extensionPath), []byte("test"), 0o600))

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			mockCtx := mocks.NewMockContext(ctx)
			manager := createExtensionsManager(t, mockCtx, map[string]*extensions.Extension{
				"test.ext": {
					Id:   "test.ext",
					Path: extensionPath,
					Capabilities: []extensions.CapabilityType{
						extensions.AddProviderCapability, extensions.ProvisioningProviderCapability,
					},
					Providers: []extensions.Provider{{Name: "resources", Type: extensions.ProvisioningProviderType}},
				},
			})
			extensionService := grpcserver.NewExtensionService(manager)
			newScope := func(workflowService azdext.WorkflowServiceServer) *ioc.NestedContainer {
				scope, err := mockCtx.Container.NewScope()
				require.NoError(t, err)
				ioc.RegisterInstance(scope, newExtensionsMiddlewareWorkflowTestServer(
					extensionService, grpcserver.NewProvisioningService(scope, manager),
					contracts.UnimplementedInfraGenerationServiceServer{}, workflowService,
				))
				return scope
			}

			var started atomic.Int32
			mockCtx.CommandRunner.When(func(exec.RunArgs, string) bool { return true }).
				RespondContextFn(func(ctx context.Context, args exec.RunArgs) (exec.RunResult, error) {
					started.Add(1)
					client, auth, err := listenerClient(ctx, args)
					if err != nil {
						return exec.RunResult{}, err
					}
					defer client.Close()
					items := []*contracts.AddItem{{Id: "resource", DisplayName: "Resource"}}
					host := azdext.NewExtensionHost(client).
						WithProvisioningProvider("resources", func() azdext.ProvisioningProvider {
							return nestedAddTestProvider{listener: 1}
						}).
						WithBetaAddProvider("Resources", items, func(ctx context.Context, _ string) error {
							step := &azdext.WorkflowStep{Command: &azdext.WorkflowCommand{Args: []string{"provision"}}}
							_, err := client.Workflow().Run(ctx, &azdext.RunWorkflowRequest{
								Workflow: &azdext.Workflow{Steps: []*azdext.WorkflowStep{step}},
							})
							return err
						})
					return exec.RunResult{}, host.Run(auth)
				})
			runner := extensions.NewRunner(mockCtx.CommandRunner)
			options := &internal.GlobalCommandOptions{NoPrompt: true}
			newMiddleware := func(scope *ioc.NestedContainer) Middleware {
				return NewExtensionsMiddleware(
					&Options{Flags: pflag.NewFlagSet("workflow", pflag.ContinueOnError)},
					scope, manager, runner, mockCtx.Console, options,
				)
			}

			provisionScope := newScope(azdext.UnimplementedWorkflowServiceServer{})
			commandRunner := listenerWorkflowCommandRunner(func(ctx context.Context, args []string) error {
				if len(args) != 1 || args[0] != "provision" {
					return errors.New("expected provision workflow step")
				}
				_, err := newMiddleware(provisionScope).Run(ctx, func(ctx context.Context) (*actions.ActionResult, error) {
					manager := provisioning.NewManager(provisionScope, nil, nil, nil, mockCtx.Console, nil, nil, nil)
					return nil, manager.Initialize(ctx, configDir, provisioning.Options{Provider: "resources"})
				})
				return err
			})
			addScope := newScope(grpcserver.NewWorkflowService(workflow.NewRunner(commandRunner, mockCtx.Console)))
			var addServer *grpcserver.Server
			require.NoError(t, addScope.Resolve(&addServer))
			registry := grpcserver.NewAddProviderRegistry()
			addServer.WithOptions(grpcserver.WithAddProviderRegistry(registry))

			runAdd := func(ctx context.Context) (*actions.ActionResult, error) {
				activator := NewExtensionActivator(addScope, manager, runner, options)
				items, cleanup, err := activator.StartAddProviders(ctx, "", registry, nil)
				defer cleanup()
				require.NoError(t, err)
				require.Len(t, items, 1)
				return nil, items[0].Run(ctx)
			}
			if tt.parentUp {
				upScope := newScope(azdext.UnimplementedWorkflowServiceServer{})
				_, err := newMiddleware(upScope).Run(ctx, func(ctx context.Context) (*actions.ActionResult, error) {
					return runAdd(WithChildAction(ctx))
				})
				require.NoError(t, err)
			} else {
				_, err := runAdd(ctx)
				require.NoError(t, err)
			}
			require.EqualValues(t, 2, started.Load(), "expected one full listener and one add-only listener")
		})
	}
}
