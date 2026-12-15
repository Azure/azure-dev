// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/azure/azure-dev/cli/azd/cmd/actions"
	"github.com/azure/azure-dev/cli/azd/cmd/middleware"
	"github.com/azure/azure-dev/cli/azd/internal"
	"github.com/azure/azure-dev/cli/azd/internal/cmd/add"
	"github.com/azure/azure-dev/cli/azd/internal/grpcserver"
	"github.com/azure/azure-dev/cli/azd/pkg/alpha"
	"github.com/azure/azure-dev/cli/azd/pkg/environment/azdcontext"
	"github.com/azure/azure-dev/cli/azd/pkg/extensions"
	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/azure/azure-dev/cli/azd/pkg/ioc"
	"github.com/azure/azure-dev/cli/azd/pkg/output"
	"github.com/azure/azure-dev/cli/azd/pkg/project"
	"github.com/spf13/cobra"
)

const legacyAddActionName = "legacy-add"

var addProviderFeature = alpha.MustFeatureKey("add.provider")

func getCmdAddHelpDescription(cmd *cobra.Command) string {
	return generateCmdHelpDescription(cmd.Short, []string{
		"By default, azd add uses the built-in resource wizard.",
		"To try items supplied by installed extensions, run azd config set alpha.add.provider on.",
		"If no installed extension offers items, see available extensions to install or update.",
		"Projects with top-level resources in azure.yaml use the built-in add flow.",
	})
}

func newAddAction(
	console input.Console,
	options *internal.GlobalCommandOptions,
	features *alpha.FeatureManager,
	envFlag internal.EnvFlag,
	activator *middleware.ExtensionActivator,
	registry *grpcserver.AddProviderRegistry,
	manager *extensions.Manager,
	serviceLocator ioc.ServiceLocator,
) actions.Action {
	return actions.ActionFunc(func(ctx context.Context) (*actions.ActionResult, error) {
		if !features.IsEnabled(addProviderFeature) {
			return runLegacyAdd(ctx, serviceLocator)
		}

		dispatch := add.NewDispatchAction(
			console,
			options.NoPrompt,
			func(ctx context.Context) ([]add.ProviderItem, func(), error) {
				registered, cleanup, err := activator.StartAddProviders(ctx, envFlag.EnvironmentName, registry,
					func(err error) {
						console.Message(ctx, output.WithWarningFormat("Warning: %s", err))
					})
				if err != nil {
					return nil, cleanup, err
				}

				var detachOutput func()
				items := make([]add.ProviderItem, 0, len(registered))
				for _, item := range registered {
					attachOutput := func() {
						if detachOutput != nil {
							detachOutput()
						}
						handles := console.Handles()
						detachOutput = item.AttachOutput(handles.Stdout, handles.Stderr)
					}
					items = append(items, add.ProviderItem{
						ID: item.ID(), DisplayName: item.DisplayName, Provider: item.Provider,
						Category:       item.Category,
						DisabledReason: item.DisabledReason(),
						Run: func(ctx context.Context) error {
							attachOutput()
							return item.Run(ctx)
						},
					})
				}
				return items, func() {
					if detachOutput != nil {
						defer detachOutput()
					}
					// Process IO can arrive after the RPC response. Keep forwarding until listener shutdown drains it.
					cleanup()
				}, nil
			},
			func(ctx context.Context) error {
				return suggestAddExtensions(ctx, manager)
			},
		)

		var azdContext *azdcontext.AzdContext
		if err := serviceLocator.Resolve(&azdContext); err != nil {
			if errors.Is(err, azdcontext.ErrNoProject) {
				return dispatch.Run(ctx)
			}
			return nil, err
		}

		config, err := project.LoadConfig(ctx, azdContext.ProjectPath())
		if err != nil {
			return nil, err
		}
		var resources map[string]any
		if _, err := config.GetSection("resources", &resources); err != nil {
			return nil, fmt.Errorf("reading top-level resources: %w", err)
		}
		if len(resources) == 0 {
			return dispatch.Run(ctx)
		}

		if options.NoPrompt {
			return nil, errors.New("adding to a project with top-level resources requires interactive input. " +
				"Run azd add in a terminal without --no-prompt")
		}
		return runLegacyAdd(ctx, serviceLocator)
	})
}

func runLegacyAdd(ctx context.Context, serviceLocator ioc.ServiceLocator) (*actions.ActionResult, error) {
	legacy, err := resolveAction[actions.Action](serviceLocator, legacyAddActionName)
	if err != nil {
		return nil, err
	}
	return legacy.Run(ctx)
}

func suggestAddExtensions(ctx context.Context, manager *extensions.Manager) error {
	installed, err := manager.ListInstalled()
	if err != nil {
		return fmt.Errorf("listing installed extensions that support azd add: %w", err)
	}

	resolution, err := manager.ResolveExtensions(ctx, &extensions.InstallResolutionOptions{
		FilterOptions: extensions.FilterOptions{Capability: extensions.AddProviderCapability},
	})
	if err != nil {
		return fmt.Errorf("looking up extensions that support azd add: %w", err)
	}

	var installs, updates []string
	for _, extension := range resolution.Matches {
		version := resolution.Candidate(extension).Version
		current := installed[extension.Id]
		if current == nil {
			installs = append(installs, fmt.Sprintf("  - %s (source: %s)", extension.Id, extension.Source))
		} else if canSuggestAddProviderUpdate(current, extension.Source, version.Version) {
			updates = append(updates, "  - "+output.WithHighLightFormat("%s",
				upgradeRetryCommand(extension.Id, extension.Source, version.Version)))
		}
	}
	var suggestions []string
	if len(installs) > 0 {
		suggestions = append(suggestions,
			"Available extensions that support \"azd add\":\n"+strings.Join(installs, "\n")+
				"\n\nInstall one with "+output.WithHighLightFormat("azd extension install <id> --source <source>")+
				", then run "+output.WithHighLightFormat("azd add")+" again.")
	}
	if len(updates) > 0 {
		suggestions = append(suggestions, "Available updates for extensions that support \"azd add\":\n"+
			strings.Join(updates, "\n")+"\n\nAfter updating, run "+output.WithHighLightFormat("azd add")+" again.")
	}
	if len(suggestions) == 0 {
		if err := addProviderCompatibilityError(resolution, installed); err != nil {
			return fmt.Errorf("no extensions that support azd add are available to install or update: %w", err)
		}
		suggestions = append(suggestions, "No extensions that support \"azd add\" are available to install or update "+
			"from your configured sources.")
	}

	message := "no extension that supports azd add is installed"
	for _, extension := range installed {
		if slices.Contains(extension.Capabilities, extensions.AddProviderCapability) {
			message = "no installed extension offered anything to add in the current context"
			break
		}
	}

	return &internal.ErrorWithSuggestion{
		Err:        errors.New(message),
		Suggestion: strings.Join(suggestions, "\n\n"),
	}
}

func addProviderCompatibilityError(
	resolution *extensions.InstallResolutionResult,
	installed map[string]*extensions.Extension,
) error {
	canSuggest := func(extension *extensions.ExtensionMetadata, version *extensions.ExtensionVersion) bool {
		current := installed[extension.Id]
		return current == nil || canSuggestAddProviderUpdate(current, extension.Source, version.Version)
	}
	blocked := &extensions.InstallResolutionResult{Options: resolution.Options, AzdVersion: resolution.AzdVersion}
	for _, extension := range resolution.IncompatibleMatches {
		if version := extensions.LatestVersion(extension.Versions); canSuggest(extension, version) {
			blocked.IncompatibleMatches = append(blocked.IncompatibleMatches, extension)
		}
	}
	for _, extension := range resolution.Matches {
		// A compatible release may already be installed while an incompatible newer update is available.
		candidate := resolution.Candidate(extension)
		if candidate.HasNewerIncompatible &&
			slices.Contains(candidate.LatestOverall.Capabilities, extensions.AddProviderCapability) &&
			canSuggest(extension, candidate.LatestOverall) {
			blocked.IncompatibleMatches = append(blocked.IncompatibleMatches, extension)
		}
	}
	return blocked.Error()
}

func canSuggestAddProviderUpdate(installed *extensions.Extension, source string, version string) bool {
	installedSource := installed.Source
	if installedSource == "" {
		installedSource = extensions.MainRegistryName
	}
	if installedSource == extensions.BundleSourceName || !strings.EqualFold(installedSource, source) ||
		installed.Version == version {
		return false
	}
	current, currentErr := semver.NewVersion(installed.Version)
	candidate, candidateErr := semver.NewVersion(version)
	return currentErr != nil || candidateErr != nil || candidate.GreaterThan(current)
}
