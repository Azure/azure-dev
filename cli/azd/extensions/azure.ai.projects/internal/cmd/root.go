// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore BYOAKS helpformat
package cmd

import (
	"context"

	"azure.ai.projects/internal/helpformat"
	"azure.ai.projects/internal/provisioning"
	"azure.ai.projects/synthesis"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/spf13/cobra"
)

func NewRootCommand() *cobra.Command {
	rootCmd, extCtx := azdext.NewExtensionRootCommand(azdext.ExtensionCommandOptions{
		Name:  "project",
		Use:   "project <command> [options]",
		Short: "Manage Microsoft Foundry Project resources from your terminal.",
	})

	rootCmd.SilenceUsage = true
	rootCmd.SilenceErrors = true
	rootCmd.CompletionOptions = cobra.CompletionOptions{
		DisableDefaultCmd: true,
	}

	rootCmd.SetHelpCommand(&cobra.Command{Hidden: true})

	rootCmd.AddCommand(newContextCommand())
	rootCmd.AddCommand(newVersionCommand(&extCtx.OutputFormat))
	rootCmd.AddCommand(newMetadataCommand(rootCmd))
	rootCmd.AddCommand(newProjectSetCommand(extCtx))
	rootCmd.AddCommand(newProjectUnsetCommand(extCtx))
	rootCmd.AddCommand(newProjectShowCommand(extCtx))
	rootCmd.AddCommand(newProjectAddCommand(extCtx))
	rootCmd.AddCommand(newProjectDeploymentCommand(extCtx))
	rootCmd.AddCommand(azdext.NewListenCommand(configureExtensionHost))

	rootCmd.Example = `  # Configure a Foundry project in the current azd project
  azd ai project add

  # Inspect the resolved project endpoint
  azd ai project show`
	helpformat.Install(rootCmd, "azd ai", projectHelpFooter())
	defaultHelp := rootCmd.HelpFunc()
	rootCmd.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		applyProjectACRVisibility(rootCmd)
		defaultHelp(cmd, args)
	})

	return rootCmd
}

// configureExtensionHost registers project lifecycle providers.
func configureExtensionHost(host *azdext.ExtensionHost) {
	azdClient := host.Client()
	host.
		WithServiceTargetPreview(
			aiProjectHost,
			func() azdext.ServiceTargetProvider {
				return newProjectServiceTarget(azdClient)
			},
		).
		WithProvisioningProvider(
			provisioning.FoundryProviderName,
			func() azdext.ProvisioningProvider {
				return provisioning.NewFoundryProvisioningProvider(azdClient)
			},
		).
		WithValidationCheck(azdext.ValidationCheckRegistration{
			CheckType: azdext.ValidationCheckTypeProvision,
			RuleID:    provisioning.ACRRemoteBuildRuleID,
			Factory: func() azdext.ValidationCheckProvider {
				return provisioning.NewACRRemoteBuildCheck(azdClient)
			},
		}).
		WithValidationCheck(azdext.ValidationCheckRegistration{
			CheckType: azdext.ValidationCheckTypeProvision,
			RuleID:    provisioning.ResourceGroupLocationRuleID,
			Factory: func() azdext.ValidationCheckProvider {
				return provisioning.NewResourceGroupLocationCheck(
					azdClient,
				)
			},
		}).
		WithValidationCheck(azdext.ValidationCheckRegistration{
			CheckType: azdext.ValidationCheckTypeProvision,
			RuleID:    provisioning.BYOAKSTerraformRuleID,
			Factory: func() azdext.ValidationCheckProvider {
				return provisioning.NewBYOAKSTerraformCheck(azdClient)
			},
		}).
		WithProjectEventHandler(
			"prepackage",
			func(ctx context.Context, args *azdext.ProjectEventArgs) error {
				return validateProjectACRBuilds(ctx, azdClient, args)
			},
		).
		WithProjectEventHandler(
			"preprovision",
			func(
				ctx context.Context,
				args *azdext.ProjectEventArgs,
			) error {
				return projectLifecycleHandler(ctx, azdClient, args)
			},
		).
		WithProjectEventHandler(
			"predeploy",
			func(
				ctx context.Context,
				args *azdext.ProjectEventArgs,
			) error {
				return projectPredeployHandler(ctx, azdClient, args)
			},
		).
		WithProjectEventHandler("predown", func(ctx context.Context, args *azdext.ProjectEventArgs) error {
			return synthesis.RequireACRReuseForProjectState(ctx, azdClient, args.Project)
		})
}
