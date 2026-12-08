// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"azureaiagent/internal/helpformat"
	"azureaiagent/internal/inittelemetry"
	"encoding/json"
	"fmt"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/spf13/cobra"
)

func NewRootCommand() *cobra.Command {
	rootCmd, extCtx := azdext.NewExtensionRootCommand(azdext.ExtensionCommandOptions{
		Name:  "agent",
		Use:   "agent <command> [options]",
		Short: "Ship prompt, hosted, and voice agents with Microsoft Foundry from your terminal.",
	})
	rootCmd.SilenceUsage = true
	rootCmd.Example = `  # Initialize and deploy an agent project
  azd ai agent init
  azd up

  # Add a file-backed Agent service to the current project
  azd ai agent add support-agent --file ./agents/support.yaml

  # Send a message to a deployed prompt or hosted agent
  azd ai agent invoke "Hello"`
	rootCmd.SilenceErrors = true
	rootCmd.CompletionOptions.DisableDefaultCmd = true
	telemetryReporter := newAgentContextReporter()

	// Configure debug logging once on the root command so every subcommand
	// inherits it (cobra.EnableTraverseRunHooks, set by the SDK, ensures this
	// runs alongside any subcommand pre-runs). The cleanup func is intentionally
	// discarded: log writes are unbuffered and the OS closes the file on exit.
	sdkPreRun := rootCmd.PersistentPreRunE
	rootCmd.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		if sdkPreRun != nil {
			if err := sdkPreRun(cmd, args); err != nil {
				return err
			}
		}
		if telemetryOperation(cmd.CommandPath()) == "init" {
			if err := validateInitProjectLocation(); err != nil {
				return err
			}
		}
		setupDebugLogging(cmd.Flags())
		if err := enforcePreviewFeatures(cmd, args); err != nil {
			return err
		}
		operation := telemetryOperation(cmd.CommandPath())
		switch operation {
		case "deploy", "init", "listen", "metadata", "version":
		default:
			telemetryReporter.reportProject(cmd.Context(), operation)
		}
		return nil
	}
	rootCmd.PersistentPostRun = func(cmd *cobra.Command, _ []string) {
		// Init may create the project that supplies the resolved agent context.
		operation := telemetryOperation(cmd.CommandPath())
		if operation == "init" {
			telemetryReporter.reportProject(cmd.Context(), operation)
			reportInitOperation(cmd.Context())
			inittelemetry.Report(cmd.Context())
		}
	}

	// Show the ASCII art banner above the default help text for the root command
	defaultHelp := rootCmd.HelpFunc()
	rootCmd.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		applyPreviewVisibility(rootCmd, previewHelpStates())
		if cmd == rootCmd {
			printBanner(cmd.OutOrStdout())
		}
		defaultHelp(cmd, args)
	})

	rootCmd.SetHelpCommand(&cobra.Command{Hidden: true})

	rootCmd.AddCommand(azdext.NewListenCommand(func(host *azdext.ExtensionHost) {
		configureExtensionHostWithTelemetry(host, telemetryReporter)
	}))
	rootCmd.AddCommand(newVersionCommand())
	rootCmd.AddCommand(newInitCommand(extCtx))
	rootCmd.AddCommand(newAgentServiceAddCommand(extCtx))
	rootCmd.AddCommand(newAgentDependencyCommand(extCtx, "toolbox", AiToolboxHost))
	rootCmd.AddCommand(newAgentDependencyCommand(extCtx, "connection", AiConnectionHost))
	rootCmd.AddCommand(newRunCommand(extCtx))
	rootCmd.AddCommand(newInvokeCommand(extCtx))
	rootCmd.AddCommand(newMcpCommand())
	rootCmd.AddCommand(newAgentMetadataCommand(rootCmd))
	rootCmd.AddCommand(newShowCommand(extCtx))
	rootCmd.AddCommand(newDeleteCommand(extCtx))
	rootCmd.AddCommand(newPackCommand(extCtx))
	rootCmd.AddCommand(newPublishCommand(extCtx))
	rootCmd.AddCommand(newEndpointCommand(extCtx))
	rootCmd.AddCommand(newMonitorCommand(extCtx))
	rootCmd.AddCommand(newFilesCommand(extCtx))
	rootCmd.AddCommand(newSessionCommand(extCtx))
	rootCmd.AddCommand(newStateStoresCommand(extCtx))
	rootCmd.AddCommand(newTasksCommand(extCtx))
	rootCmd.AddCommand(newInvocationsCommand(extCtx))
	rootCmd.AddCommand(newSampleCommand(extCtx))
	rootCmd.AddCommand(newDoctorCommand())

	rootCmd.AddCommand(newCodeCommand(extCtx))
	rootCmd.AddCommand(newEvalCommand())
	rootCmd.AddCommand(newOptimizeCommand(extCtx))

	helpformat.Install(rootCmd, "azd ai", agentHelpFooter())

	return rootCmd
}

func newAgentMetadataCommand(root *cobra.Command) *cobra.Command {
	return &cobra.Command{
		Use: "metadata", Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			data, err := json.Marshal(azdext.GenerateExtensionMetadata("1.0", "azure.ai.agents", root))
			if err != nil {
				return fmt.Errorf("encoding extension metadata: %w", err)
			}
			var metadata struct {
				Commands []map[string]json.RawMessage `json:"commands"`
			}
			if err := json.Unmarshal(data, &metadata); err != nil {
				return fmt.Errorf("decoding extension metadata: %w", err)
			}
			found := false
			for _, command := range metadata.Commands {
				var name []string
				if err := json.Unmarshal(command["name"], &name); err != nil {
					return fmt.Errorf("decoding extension command name: %w", err)
				}
				if len(name) == 1 && name[0] == "init" {
					command["launch"] = json.RawMessage(`{"noAzdEnvironment":true}`)
					found = true
				}
			}
			if !found {
				return fmt.Errorf("init command missing from extension metadata")
			}
			var document map[string]json.RawMessage
			if err := json.Unmarshal(data, &document); err != nil {
				return fmt.Errorf("decoding extension metadata: %w", err)
			}
			document["commands"], err = json.Marshal(metadata.Commands)
			if err != nil {
				return fmt.Errorf("encoding extension commands: %w", err)
			}
			data, err = json.Marshal(document)
			if err != nil {
				return fmt.Errorf("encoding extension metadata: %w", err)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(data))
			return err
		},
	}
}
