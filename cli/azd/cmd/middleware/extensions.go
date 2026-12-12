// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package middleware

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/azure/azure-dev/cli/azd/cmd/actions"
	"github.com/azure/azure-dev/cli/azd/internal"
	"github.com/azure/azure-dev/cli/azd/internal/grpcserver"
	"github.com/azure/azure-dev/cli/azd/internal/tracing"
	"github.com/azure/azure-dev/cli/azd/pkg/extensions"
	"github.com/azure/azure-dev/cli/azd/pkg/infra/provisioning"
	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/azure/azure-dev/cli/azd/pkg/ioc"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/fatih/color"
)

var (
	// listenCapabilities determines which extensions [ExtensionsMiddleware] starts via `listen`.
	// Only commands that register the middleware start these extensions, whether or not the
	// command uses them. Reserve this list for capabilities used by multiple commands, such as
	// lifecycle events. For a command-specific capability, use [ExtensionActivator] instead,
	// as `azd infra generate` does for InfraGenerationProviderCapability.
	listenCapabilities = []extensions.CapabilityType{
		extensions.LifecycleEventsCapability,
		extensions.ServiceTargetProviderCapability,
		extensions.FrameworkServiceProviderCapability,
		extensions.ProvisioningProviderCapability,
		extensions.ValidationProviderCapability,
	}
)

const extensionListenerShutdownGracePeriod = 2 * time.Second

// extensionFailure tracks a failed extension and its startup error.
type extensionFailure struct {
	extension *extensions.Extension
	err       error
	timedOut  bool
}

type ExtensionsMiddleware struct {
	extensionManager *extensions.Manager
	extensionRunner  *extensions.Runner
	serviceLocator   ioc.ServiceLocator
	console          input.Console
	options          *Options
	globalOptions    *internal.GlobalCommandOptions
}

func NewExtensionsMiddleware(
	options *Options,
	serviceLocator ioc.ServiceLocator,
	extensionsManager *extensions.Manager,
	extensionRunner *extensions.Runner,
	console input.Console,
	globalOptions *internal.GlobalCommandOptions,
) Middleware {
	return &ExtensionsMiddleware{
		options:          options,
		serviceLocator:   serviceLocator,
		extensionManager: extensionsManager,
		extensionRunner:  extensionRunner,
		console:          console,
		globalOptions:    globalOptions,
	}
}

func (m *ExtensionsMiddleware) Run(ctx context.Context, next NextFn) (*actions.ActionResult, error) {
	// Workflow children reuse inherited providers. Add-only listeners without inherited providers
	// must start their own listeners to fulfill the workflow.
	scope := grpcserver.ExtensionListenerScopeFromContext(ctx)
	if IsChildAction(ctx) {
		if scope.ProvisioningProviders != nil {
			ctx = provisioning.WithInheritedProviders(ctx, scope.ProvisioningProviders)
			return next(ctx)
		}
		if !scope.AddOnly {
			return next(ctx)
		}
	}

	installedExtensions, err := m.extensionManager.ListInstalled()
	if err != nil {
		return nil, err
	}

	requireLifecycleEvents := false
	extensionList := []*extensions.Extension{}

	// Find extensions that require listen capabilities
	for _, extension := range installedExtensions {
		for _, cap := range listenCapabilities {
			if slices.Contains(extension.Capabilities, cap) {
				extensionList = append(extensionList, extension)
				requireLifecycleEvents = true
				break
			}
		}
	}

	if !requireLifecycleEvents {
		return next(ctx)
	}

	var grpcServer *grpcserver.Server
	if err := m.serviceLocator.Resolve(&grpcServer); err != nil {
		return nil, err
	}

	serverInfo, err := grpcServer.Start()
	if err != nil {
		return nil, err
	}

	ctx = grpcserver.WithExtensionListenerScope(ctx, grpcserver.ExtensionListenerScope{
		ProvisioningProviders: m.serviceLocator,
	})
	processCtx, cancelProcesses := context.WithCancel(context.WithoutCancel(ctx))
	var processes []*extensionProcess

	defer func() {
		shutdownExtensionProcesses(grpcServer, cancelProcesses, processes)
	}()

	forceColor := !color.NoColor
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failedExtensions []extensionFailure

	// Read global flags once for propagation to every extension's `listen` process.
	debugEnabled, _ := m.options.Flags.GetBool("debug")
	cwd, _ := m.options.Flags.GetString("cwd")
	envName, _ := m.options.Flags.GetString("environment")
	startOpts := extensionStartOptions{
		debug:       debugEnabled,
		cwd:         cwd,
		environment: envName,
		// Use globalOptions.NoPrompt, which includes CI and non-interactive agent detection.
		noPrompt:   m.globalOptions.NoPrompt,
		forceColor: forceColor,
	}

	// Track total time for all extensions to become ready
	allExtensionsStartTime := time.Now()
	log.Printf("Starting %d extensions...\n", len(extensionList))

	// Single loop: start goroutines for each extension
	for _, extension := range extensionList {
		ext := extension
		wg.Go(func() {
			startTime := time.Now()
			process, err := startAndWaitExtension(ctx, processCtx, ext, m.extensionRunner, serverInfo, startOpts)
			if process != nil {
				mu.Lock()
				processes = append(processes, process)
				mu.Unlock()
			}

			if err != nil {
				elapsed := time.Since(startTime)
				log.Printf("'%s' extension failed to become ready after %v: %v\n", ext.Id, elapsed, err)
				if reportedErr := process.reportedError(); reportedErr != nil {
					log.Printf("'%s' extension reported error: %v\n", ext.Id, reportedErr)
				}

				// Track failed extensions for warning display
				mu.Lock()
				failedExtensions = append(failedExtensions, extensionFailure{
					extension: ext,
					err:       err,
					timedOut:  errors.Is(err, context.DeadlineExceeded),
				})
				mu.Unlock()
			} else {
				elapsed := time.Since(startTime)
				log.Printf("'%s' extension became ready in %v\n", ext.Id, elapsed)
			}
		})
	}

	// Wait for all extensions to reach a terminal state (ready or failed)
	wg.Wait()

	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}

	// Check for failed extensions and display categorized warnings
	if len(failedExtensions) > 0 {
		type upgradeInfo struct {
			ext    *extensions.Extension
			result *extensions.UpdateCheckResult
		}

		var needsUpdate []upgradeInfo
		var timedOut []extensionFailure
		var otherFailures []extensionFailure

		cacheManager, cacheErr := extensions.NewRegistryCacheManager()
		var upgradeChecker *extensions.UpdateChecker
		if cacheErr != nil {
			log.Printf("skipping upgrade check for failed extensions (cache unavailable): %v", cacheErr)
		} else {
			upgradeChecker = extensions.NewUpdateChecker(cacheManager)
		}

		for _, failure := range failedExtensions {
			hasUpdate := false
			var upgradeResult *extensions.UpdateCheckResult

			if upgradeChecker != nil {
				result, err := upgradeChecker.CheckForUpdate(ctx, failure.extension)
				if err != nil {
					log.Printf("failed to check for upgrade for '%s': %v", failure.extension.Id, err)
				} else if result != nil && result.HasUpdate {
					hasUpdate = true
					upgradeResult = result
				}
			}

			if hasUpdate {
				needsUpdate = append(needsUpdate, upgradeInfo{failure.extension, upgradeResult})
			} else if failure.timedOut {
				timedOut = append(timedOut, failure)
			} else {
				otherFailures = append(otherFailures, failure)
			}
		}

		// Display upgrade warnings (single vs multiple)
		if len(needsUpdate) == 1 {
			info := needsUpdate[0]
			m.console.Message(ctx, output.WithWarningFormat(
				"WARNING: Extension %s did not start. An update is available (%s \u2192 %s) that may resolve this.",
				info.ext.Id, info.result.InstalledVersion, info.result.LatestVersion,
			))
			m.console.Message(ctx, fmt.Sprintf(
				"To update the extension, run %s", output.WithHighLightFormat("azd extension update %s", info.ext.Id),
			))
			m.console.Message(ctx, "")
		} else if len(needsUpdate) > 1 {
			m.console.Message(ctx, output.WithWarningFormat(
				"WARNING: The following extensions did not start. Updates are available that may resolve these issues.",
			))
			for _, info := range needsUpdate {
				m.console.Message(ctx, output.WithWarningFormat(
					fmt.Sprintf("- %s (%s \u2192 %s)", info.ext.Id,
						info.result.InstalledVersion, info.result.LatestVersion),
				))
			}
			m.console.Message(ctx, fmt.Sprintf(
				"Run %s to update a specific extension, or %s to update all extensions.",
				output.WithHighLightFormat("azd extension update <extension-id>"),
				output.WithHighLightFormat("azd extension update --all"),
			))
			m.console.Message(ctx, "")
		}

		// Display timeout warnings (single vs multiple)
		if len(timedOut) == 1 {
			m.console.Message(ctx, output.WithWarningFormat(
				"WARNING: Extension %s didn't start due to timeout.",
				timedOut[0].extension.Id,
			))
			m.console.Message(ctx, "")
		} else if len(timedOut) > 1 {
			m.console.Message(ctx, output.WithWarningFormat(
				"WARNING: The following extensions didn't start due to timeout.",
			))
			for _, failure := range timedOut {
				m.console.Message(ctx, output.WithWarningFormat(
					"- %s", failure.extension.Id,
				))
			}
			m.console.Message(ctx, "")
		}

		if len(otherFailures) > 0 {
			for _, failure := range otherFailures {
				log.Printf("%v", failure.err)
			}
		}

		if len(failedExtensions) == 1 {
			m.console.Message(ctx, output.WithWarningFormat(
				"WARNING: 1 extension did not start. Its features will be unavailable.",
			))
		} else {
			m.console.Message(ctx, output.WithWarningFormat(
				"WARNING: %d extensions did not start. Their features will be unavailable.",
				len(failedExtensions),
			))
		}
		m.console.Message(ctx, "")
		m.console.Message(ctx, fmt.Sprintf("Run with %s for details.", output.WithHighLightFormat("--debug")))
		m.console.Message(ctx, "")
	}

	// Log total time for all extensions to complete startup
	totalElapsed := time.Since(allExtensionsStartTime)
	log.Printf("All %d extensions completed startup in %v\n", len(extensionList), totalElapsed)

	return next(ctx)
}

// isDebug checks if AZD_EXT_DEBUG environment variable is set to a truthy value
func isDebug() bool {
	debugValue := os.Getenv("AZD_EXT_DEBUG")
	if debugValue == "" {
		return false
	}

	isDebug, err := strconv.ParseBool(debugValue)
	return err == nil && isDebug
}

// getReadyContext returns a context with timeout for normal operation or without timeout for debugging
func getReadyContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if isDebug() {
		return context.WithCancel(ctx)
	}

	// Use custom timeout from environment variable or default to 15 seconds.
	// 15s accommodates Windows cold-start overhead (Defender scanning, process creation).
	timeout := 15 * time.Second
	if timeoutValue := os.Getenv("AZD_EXT_TIMEOUT"); timeoutValue != "" {
		if seconds, err := strconv.Atoi(timeoutValue); err == nil && seconds > 0 {
			timeout = time.Duration(seconds) * time.Second
		}
	}

	return context.WithTimeout(ctx, timeout)
}

// extensionStartOptions carries the flag/context values propagated to an extension's `listen`
// process. They mirror the values ExtensionsMiddleware reads from the command flags.
type extensionStartOptions struct {
	debug       bool
	cwd         string
	environment string
	noPrompt    bool
	forceColor  bool
	addOnly     bool
}

type extensionProcess struct {
	extension  *extensions.Extension
	invocation *grpcserver.ExtensionInvocation
	done       chan struct{}
}

func (p *extensionProcess) reportedError() error {
	if p == nil {
		return nil
	}
	return p.invocation.ReportedError()
}

// startAndWaitExtension launches an extension's `listen` process against the gRPC server described
// by serverInfo and blocks until the extension signals readiness or fails. It is the per-extension
// startup shared by ExtensionsMiddleware (every listen-capable extension) and ExtensionActivator
// (a targeted subset). If the extension fails to become ready, its process is stopped before returning.
func startAndWaitExtension(
	readyParentCtx context.Context,
	processCtx context.Context,
	ext *extensions.Extension,
	runner *extensions.Runner,
	serverInfo *grpcserver.ServerInfo,
	opts extensionStartOptions,
) (*extensionProcess, error) {
	jwtToken, invocation, err := grpcserver.RegisterExtensionInvocation(readyParentCtx, ext, serverInfo)
	if err != nil {
		return nil, fmt.Errorf("generating extension token for '%s': %w", ext.Id, err)
	}

	stdout, stderr := invocation.OutputWriters()
	if !opts.addOnly && ext.HasCapability(extensions.LifecycleEventsCapability) {
		// Lifecycle previews subscribe to the installed extension's stdout, which is shared
		// with the parent command. Add-only listeners should only use their invocation's writers.
		stdout.AddWriter(ext.StdOut())
	}
	process := &extensionProcess{
		extension:  ext,
		invocation: invocation,
		done:       make(chan struct{}),
	}

	// processCtx is shared by every extension and lives until the command exits, so a per-extension
	// context lets us stop just this process if it never becomes ready.
	extensionCtx, stopExtension := context.WithCancel(processCtx)

	// Start the extension process in a separate goroutine
	go func() {
		defer close(process.done)
		defer stopExtension()

		allEnv := []string{
			fmt.Sprintf("AZD_SERVER=%s", serverInfo.Address),
			fmt.Sprintf("AZD_ACCESS_TOKEN=%s", jwtToken),
		}

		if opts.forceColor {
			allEnv = append(allEnv, "FORCE_COLOR=1")
		}

		// Propagate trace context to the extension process
		if traceEnv := tracing.Environ(extensionCtx); len(traceEnv) > 0 {
			allEnv = append(allEnv, traceEnv...)
		}

		args := []string{"listen"}
		if opts.debug {
			args = append(args, "--debug")
		}

		invokeOptions := &extensions.InvokeOptions{
			Args:        args,
			Env:         allEnv,
			StdOut:      stdout,
			StdErr:      stderr,
			Debug:       opts.debug,
			NoPrompt:    opts.noPrompt,
			Cwd:         opts.cwd,
			Environment: opts.environment,
		}

		if _, err := runner.Invoke(extensionCtx, ext, invokeOptions); err != nil {
			if !errors.Is(err, context.Canceled) {
				log.Printf("%v", err)
			}
			invocation.FailStartup(err)
			return
		}

		invocation.FailStartup(fmt.Errorf("extension '%s' exited before signaling readiness", ext.Id))
	}()

	// Wait for the extension to signal readiness or failure.
	// If AZD_EXT_DEBUG is set to a truthy value, wait indefinitely for debugger attachment.
	// If AZD_EXT_TIMEOUT is set to a number (seconds), use that as the timeout (default: 15 seconds).
	readyCtx, cancel := getReadyContext(readyParentCtx)
	defer cancel()

	if err := invocation.WaitUntilReady(readyCtx); err != nil {
		// The command reports this extension as failed and continues without it, so stop it now rather
		// than let it register providers or handle requests partway through the command.
		stopExtension()
		if !waitForExtensionProcesses([]*extensionProcess{process}, extensionListenerShutdownGracePeriod) {
			log.Printf("extension '%s' did not stop after failing to become ready", ext.Id)
		}

		return process, err
	}

	return process, nil
}

func shutdownExtensionProcesses(
	grpcServer *grpcserver.Server,
	cancelProcesses context.CancelFunc,
	processes []*extensionProcess,
) {
	shutdownExtensionProcessesWithGracePeriod(
		grpcServer,
		cancelProcesses,
		processes,
		extensionListenerShutdownGracePeriod,
	)
}

func shutdownExtensionProcessesWithGracePeriod(
	grpcServer *grpcserver.Server,
	cancelProcesses context.CancelFunc,
	processes []*extensionProcess,
	gracePeriod time.Duration,
) {
	if err := grpcServer.Stop(); err != nil {
		log.Printf("failed to stop gRPC server: %v\n", err)
	}

	if waitForExtensionProcesses(processes, gracePeriod) {
		cancelProcesses()
		return
	}

	cancelProcesses()
	if waitForExtensionProcesses(processes, gracePeriod) {
		return
	}

	for _, process := range processes {
		if process == nil {
			continue
		}
		select {
		case <-process.done:
		default:
			log.Printf("extension '%s' did not stop after cancellation", process.extension.Id)
		}
	}
}

func waitForExtensionProcesses(processes []*extensionProcess, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for _, process := range processes {
		if process == nil {
			continue
		}
		select {
		case <-process.done:
		case <-timer.C:
			return false
		}
	}

	return true
}
