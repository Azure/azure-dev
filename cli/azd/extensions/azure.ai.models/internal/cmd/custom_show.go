// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"azure.ai.models/internal/client"
	"azure.ai.models/internal/utils"
	"azure.ai.models/pkg/models"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/ux"
	"github.com/spf13/cobra"
)

type customShowFlags struct {
	Name    string
	Version string
	Output  string
}

func newCustomShowCommand(parentFlags *customFlags) *cobra.Command {
	flags := &customShowFlags{}

	cmd := &cobra.Command{
		Use:   "show",
		Short: "Show details of a custom model",
		Long:  "Show detailed information about a specific custom model in the Azure AI Foundry custom model registry.",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := azdext.WithAccessToken(cmd.Context())
			return runCustomShow(ctx, parentFlags, flags)
		},
	}

	cmd.Flags().StringVarP(&flags.Name, "name", "n", "", "Model name (required)")
	cmd.Flags().StringVar(&flags.Version, "version", "", "Model version (defaults to latest)")
	cmd.Flags().StringVarP(&flags.Output, "output", "o", "table", "Output format (table, json)")

	_ = cmd.MarkFlagRequired("name")

	return cmd
}

func runCustomShow(ctx context.Context, parentFlags *customFlags, flags *customShowFlags) error {
	azdClient, err := azdext.NewAzdClient()
	if err != nil {
		return fmt.Errorf("failed to create azd client: %w", err)
	}
	defer azdClient.Close()

	if err := azdext.WaitForDebugger(ctx, azdClient); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, azdext.ErrDebuggerAborted) {
			return nil
		}
		return fmt.Errorf("failed waiting for debugger: %w", err)
	}

	spinner := ux.NewSpinner(&ux.SpinnerOptions{
		Text: "Fetching model details...",
	})
	if err := spinner.Start(ctx); err != nil {
		fmt.Printf("failed to start spinner: %v\n", err)
	}

	credential, err := azidentity.NewAzureDeveloperCLICredential(&azidentity.AzureDeveloperCLICredentialOptions{
		AdditionallyAllowedTenants: []string{"*"},
	})
	if err != nil {
		_ = spinner.Stop(ctx)
		fmt.Println()
		return fmt.Errorf("failed to create Azure credential: %w", err)
	}

	foundryClient, err := client.NewFoundryClient(parentFlags.projectEndpoint, credential)
	if err != nil {
		_ = spinner.Stop(ctx)
		fmt.Println()
		return err
	}

	model, err := resolveCustomModel(ctx, foundryClient, flags.Name, flags.Version, "--version")
	_ = spinner.Stop(ctx)
	fmt.Print("\n\n")

	if err != nil {
		return err
	}

	switch flags.Output {
	case "json":
		if err := utils.PrintObject(model, utils.FormatJSON); err != nil {
			return err
		}
	case "table", "":
		fmt.Printf("Custom Model: %s\n", model.Name)
		fmt.Println(strings.Repeat("─", 50))

		fmt.Println("\nGeneral:")
		fmt.Printf("  Name:         %s\n", model.Name)
		fmt.Printf("  Version:      %s\n", model.Version)
		if model.DisplayName != "" {
			fmt.Printf("  Display Name: %s\n", model.DisplayName)
		}
		if model.Description != "" {
			fmt.Printf("  Description:  %s\n", model.Description)
		}
		if model.WeightType != "" {
			fmt.Printf("  Weight Type:  %s\n", model.WeightType)
		}
		if model.ProvisioningState != "" {
			fmt.Printf("  Status:       %s\n", model.ProvisioningState)
		}

		if model.BaseModel != "" {
			fmt.Println("\nBase Model:")
			fmt.Printf("  URI: %s\n", model.BaseModel)
		} else if model.DerivedModelInformation != nil && model.DerivedModelInformation.BaseModel != nil {
			fmt.Println("\nBase Model:")
			fmt.Printf("  URI: %s\n", *model.DerivedModelInformation.BaseModel)
		}

		if model.LoRAConfig != nil {
			fmt.Println("\nLoRA Configuration:")
			if model.LoRAConfig.Rank != nil {
				fmt.Printf("  Rank:           %d\n", *model.LoRAConfig.Rank)
			}
			if model.LoRAConfig.Alpha != nil {
				fmt.Printf("  Alpha:          %d\n", *model.LoRAConfig.Alpha)
			}
			if len(model.LoRAConfig.TargetModules) > 0 {
				fmt.Printf("  Target Modules: %s\n", strings.Join(model.LoRAConfig.TargetModules, ", "))
			}
			if model.LoRAConfig.Dropout != nil {
				fmt.Printf("  Dropout:        %g\n", *model.LoRAConfig.Dropout)
			}
		}

		if model.Source != nil {
			fmt.Println("\nSource:")
			fmt.Printf("  Type: %s\n", model.Source.SourceType)
			if model.Source.JobID != "" {
				fmt.Printf("  Job ID: %s\n", model.Source.JobID)
			}
			if model.Source.HuggingFaceRepoID != "" {
				fmt.Printf("  HF Repo: %s\n", model.Source.HuggingFaceRepoID)
			}
			if model.Source.Revision != "" {
				fmt.Printf("  Revision: %s\n", model.Source.Revision)
			}
		}

		if model.SystemData != nil {
			fmt.Println("\nSystem Data:")
			if model.SystemData.CreatedAt != "" {
				fmt.Printf("  Created:       %s\n", model.SystemData.CreatedAt)
			}
			if model.SystemData.CreatedBy != "" {
				fmt.Printf("  Created By:    %s\n", model.SystemData.CreatedBy)
			}
			if model.SystemData.LastModifiedAt != "" {
				fmt.Printf("  Last Modified: %s\n", model.SystemData.LastModifiedAt)
			}
		}

		if model.BlobURI != "" {
			fmt.Println("\nStorage:")
			fmt.Printf("  Blob URI: %s\n", model.BlobURI)
		}

		if model.ArtifactProfile != nil {
			fmt.Println("\nArtifact Profile:")
			fmt.Printf("  Category: %s\n", model.ArtifactProfile.Category)
			if len(model.ArtifactProfile.Signals) > 0 {
				fmt.Printf("  Signals:  %s\n", strings.Join(model.ArtifactProfile.Signals, ", "))
			}
		}

		if len(model.Tags) > 0 {
			fmt.Println("\nTags:")
			for k, v := range model.Tags {
				fmt.Printf("  %s: %s\n", k, v)
			}
		}

		fmt.Println(strings.Repeat("─", 50))
	default:
		return fmt.Errorf("unsupported output format: %s (supported: table, json)", flags.Output)
	}

	return nil
}

// customModelLookup is the subset of the Foundry client needed to resolve a model version.
type customModelLookup interface {
	GetModel(ctx context.Context, modelName, version string) (*models.CustomModel, error)
	ListModels(ctx context.Context, opts ...client.ListModelsOption) (*models.ListModelsResponse, error)
}

// resolveCustomModel fetches a model version, or the latest numeric version when version is empty.
// versionFlag names the caller's version flag (for example --version or --model-version) for error hints.
func resolveCustomModel(
	ctx context.Context, api customModelLookup, name, version, versionFlag string,
) (*models.CustomModel, error) {
	if version != "" {
		return api.GetModel(ctx, name, version)
	}

	listResp, err := api.ListModels(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list models: %w", err)
	}

	var candidates []*models.CustomModel
	for i := range listResp.Value {
		if strings.EqualFold(listResp.Value[i].Name, name) {
			candidates = append(candidates, &listResp.Value[i])
		}
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("model '%s' not found", name)
	}

	// The latest version is only well defined when every version is an integer. Versions are free-form
	// strings, so otherwise ask for one explicitly instead of guessing from list order.
	latest := candidates[0]
	latestVersion := -1
	for _, m := range candidates {
		v, err := strconv.Atoi(m.Version)
		if err != nil || v < 0 {
			if len(candidates) == 1 {
				break
			}
			versions := make([]string, 0, len(candidates))
			for _, c := range candidates {
				versions = append(versions, c.Version)
			}
			return nil, fmt.Errorf("model '%s' has versions that are not all integers (%s), so the latest "+
				"cannot be determined; pass %s", name, strings.Join(versions, ", "), versionFlag)
		}
		if v > latestVersion {
			latest, latestVersion = m, v
		}
	}
	// Versions such as "1" and "01" are distinct but equal as numbers; never let list order break the tie.
	ties := []string{}
	for _, m := range candidates {
		if v, err := strconv.Atoi(m.Version); err == nil && v == latestVersion {
			ties = append(ties, m.Version)
		}
	}
	if len(ties) > 1 {
		return nil, fmt.Errorf("model '%s' has more than one version equal to %d (%s), so the latest "+
			"cannot be determined; pass %s", name, latestVersion, strings.Join(ties, ", "), versionFlag)
	}

	// Fetch full details for the latest version
	return api.GetModel(ctx, name, latest.Version)
}
