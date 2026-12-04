// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package middleware

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/azure/azure-dev/cli/azd/internal"
	"github.com/azure/azure-dev/cli/azd/internal/grpcserver"
	"github.com/azure/azure-dev/cli/azd/pkg/extensions"
	"github.com/azure/azure-dev/cli/azd/pkg/infra/provisioning"
	"github.com/azure/azure-dev/cli/azd/pkg/ioc"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/azure/azure-dev/cli/azd/pkg/project"
	"github.com/fatih/color"
)

// ExtensionActivator starts installed extensions on demand so the capabilities they provide
// (provisioning and infrastructure generation providers) become resolvable in commands that do not run the full
// ExtensionsMiddleware, such as `azd env refresh`. Unlike the middleware, it starts only the
// extensions declaring a requested capability, and only when that capability is not already
// resolvable (for example when a parent command's middleware already started every extension).
type ExtensionActivator struct {
	serviceLocator   ioc.ServiceLocator
	extensionManager *extensions.Manager
	extensionRunner  *extensions.Runner
	globalOptions    *internal.GlobalCommandOptions
}

// ProjectExtension identifies an extension version required to run a project.
type ProjectExtension struct {
	Id      string
	Version string
}

// NewExtensionActivator creates a new ExtensionActivator.
func NewExtensionActivator(
	serviceLocator ioc.ServiceLocator,
	extensionManager *extensions.Manager,
	extensionRunner *extensions.Runner,
	globalOptions *internal.GlobalCommandOptions,
) *ExtensionActivator {
	return &ExtensionActivator{
		serviceLocator:   serviceLocator,
		extensionManager: extensionManager,
		extensionRunner:  extensionRunner,
		globalOptions:    globalOptions,
	}
}

// EnsureProvisioningProviders starts the installed extension(s) that declare any of the given
// provisioning provider names, so those providers can be resolved from the IoC container. Names no
// installed extension declares are left to native resolution, and already-resolvable providers are
// left alone, making activation idempotent. The returned cleanup (always non-nil, safe to defer)
// stops the extension host when one was started. A required extension failing to start is an
// error, since the caller cannot make progress without the provider it declares.
func (a *ExtensionActivator) EnsureProvisioningProviders(
	ctx context.Context,
	providerNames []string,
	environmentName string,
) (cleanup func(), err error) {
	return a.ensureProviders(ctx, providerNames, environmentName, extensions.ProvisioningProviderCapability)
}

// EnsureInfraGenerationProviders starts only installed extensions declaring the requested generators.
// The returned cleanup stops listeners started by this call after generation finishes.
func (a *ExtensionActivator) EnsureInfraGenerationProviders(
	ctx context.Context,
	providerNames []string,
	environmentName string,
) (func(), error) {
	return a.ensureProviders(ctx, providerNames, environmentName, extensions.InfraGenerationProviderCapability)
}

// StartAddProviders returns items from installed extensions that successfully start for azd add.
// It reports individual failures when at least one provider started successfully.
// The caller must defer cleanup until it no longer needs the providers' streams.
func (a *ExtensionActivator) StartAddProviders(
	ctx context.Context,
	environmentName string,
	registry *grpcserver.AddProviderRegistry,
	warn func(error),
) ([]grpcserver.AddProviderItem, func(), error) {
	installed, err := a.extensionManager.ListInstalled()
	if err != nil {
		return nil, func() {}, fmt.Errorf("listing installed extensions: %w", err)
	}

	var toStart []*extensions.Extension
	for _, id := range slices.Sorted(maps.Keys(installed)) {
		if ext := installed[id]; ext.HasCapability(extensions.AddProviderCapability) {
			toStart = append(toStart, ext)
		}
	}

	failed := make(map[string]bool)
	if grpcserver.ExtensionListenerScopeFromContext(ctx).ProvisioningProviders == nil {
		ctx = grpcserver.WithExtensionListenerScope(ctx, grpcserver.ExtensionListenerScope{AddOnly: true})
	}
	cleanup, err := a.startExtensions(ctx, toStart, extensions.AddProviderCapability, environmentName,
		func(ext *extensions.Extension, startErr error) error {
			if startErr == nil && !registry.HasProvider(ext.Id) {
				startErr = errors.New("no active add provider registration")
			}
			if startErr != nil {
				failed[ext.Id] = true
			}
			return startErr
		}, warn, registry.CloseStreams)
	if err != nil {
		return nil, cleanup, err
	}
	items := slices.DeleteFunc(registry.Items(), func(item grpcserver.AddProviderItem) bool {
		return failed[item.Provider]
	})
	return items, cleanup, nil
}

func (a *ExtensionActivator) ensureProviders(
	ctx context.Context,
	providerNames []string,
	environmentName string,
	capability extensions.CapabilityType,
) (cleanup func(), err error) {
	noop := func() {}

	names := distinctProviderNames(providerNames)
	if len(names) == 0 {
		return noop, nil
	}

	installed, err := a.extensionManager.ListInstalled()
	if err != nil {
		return noop, err
	}

	toStart := extensionsForCapabilityProviders(installed, names, capability)

	// Drop extensions whose requested providers are all already resolvable (host already running).
	toStart = slices.DeleteFunc(toStart, func(ext *extensions.Extension) bool {
		return !slices.ContainsFunc(names, func(name string) bool {
			return providerFromExtension(ext, name, capability) &&
				!a.providerResolvable(name, capability)
		})
	})

	return a.startExtensions(ctx, toStart, capability, environmentName,
		func(ext *extensions.Extension, startErr error) error {
			if startErr == nil {
				return nil
			}
			return fmt.Errorf("providing %s '%s': %w",
				strings.ReplaceAll(string(capability), "-", " "),
				strings.Join(declaredProviders(ext, names, capability), "', '"), startErr)
		}, nil, nil)
}

func (a *ExtensionActivator) startExtensions(
	ctx context.Context,
	toStart []*extensions.Extension,
	capability extensions.CapabilityType,
	environmentName string,
	checkStartup func(*extensions.Extension, error) error,
	warn func(error),
	closeStreams func(),
) (func(), error) {
	noop := func() {}
	if len(toStart) == 0 {
		return noop, nil
	}

	var grpcServer *grpcserver.Server
	if err := a.serviceLocator.Resolve(&grpcServer); err != nil {
		return noop, err
	}

	serverInfo, err := grpcServer.Start()
	if err != nil {
		return noop, err
	}

	processCtx, cancelProcesses := context.WithCancel(context.WithoutCancel(ctx))
	processes := make([]*extensionProcess, len(toStart))
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			if closeStreams != nil {
				closeStreams()
				// Keep the server up while listeners consume EOF and flush their process output.
				waitForExtensionProcesses(processes, extensionListenerShutdownGracePeriod)
			}
			shutdownExtensionProcesses(grpcServer, cancelProcesses, processes)
		})
	}

	startOpts := extensionStartOptions{
		debug:       a.globalOptions.EnableDebugLogging,
		cwd:         a.globalOptions.Cwd,
		environment: environmentName,
		noPrompt:    a.globalOptions.NoPrompt,
		forceColor:  !color.NoColor,
		addOnly:     capability == extensions.AddProviderCapability,
	}

	// Start the required extensions concurrently, mirroring ExtensionsMiddleware.
	startErrs := make([]error, len(toStart))
	var wg sync.WaitGroup
	for i, ext := range toStart {
		wg.Go(func() {
			processes[i], startErrs[i] = startAndWaitExtension(
				ctx,
				processCtx,
				ext,
				a.extensionRunner,
				serverInfo,
				startOpts,
			)
		})
	}
	wg.Wait()

	if ctxErr := ctx.Err(); ctxErr != nil {
		cleanup()
		return noop, ctxErr
	}

	var failures []error
	for i, ext := range toStart {
		startErr := checkStartup(ext, startErrs[i])
		if startErr == nil {
			continue
		}

		if reported := processes[i].reportedError(); reported != nil {
			startErr = fmt.Errorf("%w: %w", startErr, reported)
		}

		failure := &internal.ErrorWithSuggestion{
			Err: fmt.Errorf("extension '%s' failed to start: %w", ext.Id, startErr),
			Suggestion: fmt.Sprintf(
				"Run with %s for details, or check for an update with %s",
				output.WithHighLightFormat("--debug"),
				output.WithHighLightFormat("azd extension update %s", ext.Id),
			),
		}
		if warn == nil {
			cleanup()
			return noop, failure
		}
		failures = append(failures, failure)
	}

	if len(failures) == len(toStart) {
		cleanup()
		if len(failures) == 1 {
			return noop, failures[0]
		}
		return noop, errors.Join(failures...)
	}
	for _, failure := range failures {
		warn(failure)
	}

	return cleanup, nil
}

// ExtensionsForProvisioningProviders returns the installed extension IDs that declare any of the
// requested provisioning providers. The result is de-duplicated and sorted by extension ID.
func (a *ExtensionActivator) ExtensionsForProvisioningProviders(
	providerNames []string,
) ([]string, error) {
	names := distinctProviderNames(providerNames)
	if len(names) == 0 {
		return nil, nil
	}

	installed, err := a.extensionManager.ListInstalled()
	if err != nil {
		return nil, err
	}

	matches := extensionsForCapabilityProviders(
		installed,
		names,
		extensions.ProvisioningProviderCapability,
	)
	extensionIds := make([]string, len(matches))
	for i, extension := range matches {
		extensionIds[i] = extension.Id
	}

	return extensionIds, nil
}

// ExtensionsForProject returns the extension IDs that a project needs in another environment,
// including explicit requiredVersions entries and installed extensions that own its provisioning
// providers or service target hosts.
func (a *ExtensionActivator) ExtensionsForProject(
	provisioningProviderNames []string,
	serviceTargetProviderNames []string,
	requiredExtensionIds []string,
) ([]ProjectExtension, error) {
	installed, err := a.extensionManager.ListInstalled()
	if err != nil {
		return nil, err
	}

	byId := make(map[string]ProjectExtension, len(requiredExtensionIds))
	for _, extensionId := range requiredExtensionIds {
		if extensionId = strings.TrimSpace(extensionId); extensionId != "" {
			var installedExtension *extensions.Extension
			for installedId, extension := range installed {
				if strings.EqualFold(installedId, extensionId) {
					installedExtension = extension
					break
				}
			}
			if installedExtension == nil {
				return nil, fmt.Errorf(
					"required extension %q is not installed; install it before configuring the pipeline",
					extensionId,
				)
			}

			byId[strings.ToLower(extensionId)] = ProjectExtension{
				Id:      installedExtension.Id,
				Version: installedExtension.Version,
			}
		}
	}

	addMatches := func(providerNames []string, capability extensions.CapabilityType) {
		providerNames = slices.DeleteFunc(slices.Clone(providerNames), func(providerName string) bool {
			return ProviderIsBuiltIn(capability, providerName)
		})
		for _, extension := range extensionsForCapabilityProviders(installed, providerNames, capability) {
			byId[strings.ToLower(extension.Id)] = ProjectExtension{
				Id:      extension.Id,
				Version: extension.Version,
			}
		}
	}
	addMatches(provisioningProviderNames, extensions.ProvisioningProviderCapability)
	addMatches(serviceTargetProviderNames, extensions.ServiceTargetProviderCapability)

	result := slices.Collect(maps.Values(byId))
	slices.SortFunc(result, func(a, b ProjectExtension) int {
		return cmp.Compare(a.Id, b.Id)
	})
	return result, nil
}

// ProviderIsBuiltIn reports whether azd core implements the named provider.
func ProviderIsBuiltIn(capability extensions.CapabilityType, provider string) bool {
	switch capability {
	case extensions.ServiceTargetProviderCapability:
		return slices.Contains(project.BuiltInServiceTargetKinds(), project.ServiceTargetKind(provider))
	case extensions.ProvisioningProviderCapability:
		return slices.Contains(provisioning.BuiltInProviderKinds(), provisioning.ProviderKind(provider))
	default:
		return false
	}
}

// SuggestExtensionForProvider finds an installable extension for a missing provisioning provider.
// It returns a compatibility error when matching releases require another azd version.
func (a *ExtensionActivator) SuggestExtensionForProvider(ctx context.Context, providerName string) (string, error) {
	if strings.TrimSpace(providerName) == "" {
		return "", nil
	}

	// An installed extension declares this provider, so an install suggestion would be misleading.
	if installed, err := a.extensionManager.ListInstalled(); err == nil {
		if len(extensionsForProviders(installed, []string{providerName})) > 0 {
			return "", nil
		}
	}

	matches, err := a.extensionManager.FindInstallableExtensions(
		ctx,
		&extensions.InstallResolutionOptions{FilterOptions: extensions.FilterOptions{
			Capability: extensions.ProvisioningProviderCapability,
			Provider:   providerName,
		}},
	)
	if compatibilityErr, ok := errors.AsType[*extensions.ExtensionAzdVersionIncompatibleError](err); ok {
		return "", compatibilityErr
	}
	if err != nil || len(matches) == 0 {
		return "", nil
	}

	return matches[0].Id, nil
}

// providerResolvable reports whether the named provider already resolves from the
// IoC container, meaning the extension registering it is already running.
func (a *ExtensionActivator) providerResolvable(providerName string, capability extensions.CapabilityType) bool {
	if capability == extensions.InfraGenerationProviderCapability {
		var generator project.InfrastructureGenerator
		return a.serviceLocator.ResolveNamed(project.InfraGenerationProviderKey(providerName), &generator) == nil
	}
	var provider provisioning.Provider
	return a.serviceLocator.ResolveNamed(providerName, &provider) == nil
}

// distinctProviderNames reduces the given provisioning provider names to a distinct
// (case-insensitive), non-empty set, preserving first-seen order and spelling.
func distinctProviderNames(providerNames []string) []string {
	seen := make(map[string]struct{}, len(providerNames))
	names := make([]string, 0, len(providerNames))
	for _, name := range providerNames {
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, has := seen[key]; has {
			continue
		}
		seen[key] = struct{}{}
		names = append(names, name)
	}

	return names
}

// extensionsForProviders returns the installed extensions that advertise the provisioning-provider
// capability and declare at least one of the given provider names. When several installed
// extensions declare the same provider, the one with the lexically smallest id wins so the choice
// is deterministic. The result is ordered by extension id.
func extensionsForProviders(
	installed map[string]*extensions.Extension,
	providerNames []string,
) []*extensions.Extension {
	return extensionsForCapabilityProviders(
		installed,
		providerNames,
		extensions.ProvisioningProviderCapability,
	)
}

func extensionsForCapabilityProviders(
	installed map[string]*extensions.Extension,
	providerNames []string,
	capability extensions.CapabilityType,
) []*extensions.Extension {
	installedIds := slices.Sorted(maps.Keys(installed))

	byId := map[string]*extensions.Extension{}
	for _, name := range providerNames {
		for _, id := range installedIds {
			ext := installed[id]
			if providerFromExtension(ext, name, capability) {
				byId[ext.Id] = ext
				break
			}
		}
	}

	result := make([]*extensions.Extension, 0, len(byId))
	for _, id := range slices.Sorted(maps.Keys(byId)) {
		result = append(result, byId[id])
	}

	return result
}

// declaredProviders returns the subset of the requested provider names that the extension declares.
func declaredProviders(
	ext *extensions.Extension, providerNames []string, capability extensions.CapabilityType,
) []string {
	declared := make([]string, 0, len(providerNames))
	for _, name := range providerNames {
		if providerFromExtension(ext, name, capability) {
			declared = append(declared, name)
		}
	}

	return declared
}

// providerFromExtension reports whether the extension declares a provider with the given name.
// Extension discovery is case-insensitive, but IoC provider resolution remains case-sensitive;
// azure.yaml must still use the provider spelling registered by the extension.
func providerFromExtension(
	ext *extensions.Extension,
	providerName string,
	capability extensions.CapabilityType,
) bool {
	if !ext.HasCapability(capability) {
		return false
	}

	expectedType, requireType := extensions.ProviderTypeForCapability(capability)
	return slices.ContainsFunc(ext.Providers, func(p extensions.Provider) bool {
		return strings.EqualFold(p.Name, providerName) &&
			(!requireType || p.Type == expectedType)
	})
}
