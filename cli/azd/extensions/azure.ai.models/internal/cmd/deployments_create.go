// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"azure.ai.models/internal/client"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cognitiveservices/armcognitiveservices/v4"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/spf13/cobra"
)

const defaultDeploymentSKU = "GlobalManagedCompute"

type deploymentsCreateFlags struct {
	Model          string
	ModelVersion   string
	DeploymentName string
	Template       string
	Accelerator    string
	SKU            string
	SKUCapacity    int32
	Output         string
}

func newDeploymentsCreateCommand(parentFlags *customFlags) *cobra.Command {
	flags := &deploymentsCreateFlags{}

	cmd := &cobra.Command{
		Use:   "create",
		Short: "Deploy a custom model to Foundry managed compute",
		Long: `Deploy a registered custom model to Foundry managed compute and wait until it is provisioned.

The deployment template sets the serving configuration for the model's base model and
accelerator, for example:
  azureml://registries/<registry>/deploymenttemplates/<template>/labels/latest

When provisioning finishes, the command prints the inference endpoint. Call it with the
deployment name as the model.`,
		Example: `  azd ai models deployments create --model my-model --model-version 1 \
    --deployment-name my-model-a100 \
    --template azureml://registries/<registry>/deploymenttemplates/<template>/labels/latest \
    --accelerator A100_80GB`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := flags.validate(cmd); err != nil {
				return err
			}
			ctx := azdext.WithAccessToken(cmd.Context())

			progress := cmd.ErrOrStderr()
			if flags.Output == "json" {
				progress = io.Discard
			}

			api, scope, credential, err := newDeploymentAPI(ctx, parentFlags, progress)
			if err != nil {
				return err
			}
			foundryClient, err := client.NewFoundryClient(parentFlags.projectEndpoint, credential)
			if err != nil {
				return err
			}
			return runDeploymentsCreate(ctx, cmd.OutOrStdout(), progress, api, foundryClient, scope.AccountEndpoint, flags)
		},
	}

	cmd.Flags().StringVarP(&flags.Model, "model", "m", "", "Name of the registered custom model to deploy (required)")
	cmd.Flags().StringVar(&flags.ModelVersion, "model-version", "", "Model version (defaults to latest)")
	cmd.Flags().StringVarP(&flags.DeploymentName, "deployment-name", "d", "", "Deployment name (required)")
	cmd.Flags().StringVar(&flags.Template, "template", "",
		"Deployment template URI, e.g. azureml://registries/<registry>/deploymenttemplates/<template>/labels/latest (required)")
	cmd.Flags().StringVar(&flags.Accelerator, "accelerator", "", "Accelerator type supported by the template, e.g. A100_80GB or H100_80GB")
	cmd.Flags().StringVar(&flags.SKU, "sku", defaultDeploymentSKU, "Deployment SKU name")
	cmd.Flags().Int32Var(&flags.SKUCapacity, "sku-capacity", 1, "Number of instances")
	cmd.Flags().StringVarP(&flags.Output, "output", "o", "table", "Output format (table, json)")

	_ = cmd.MarkFlagRequired("model")
	_ = cmd.MarkFlagRequired("deployment-name")
	_ = cmd.MarkFlagRequired("template")

	return cmd
}

// validate checks every locally checkable input before authentication or service calls.
func (f *deploymentsCreateFlags) validate(cmd *cobra.Command) error {
	if strings.TrimSpace(f.Model) == "" {
		return errors.New("--model is required")
	}
	if err := validateDeploymentName(f.DeploymentName); err != nil {
		return err
	}
	if err := validateDeploymentTemplate(f.Template); err != nil {
		return err
	}
	if strings.TrimSpace(f.SKU) == "" {
		return errors.New("--sku cannot be empty")
	}
	if f.SKUCapacity < 1 {
		return fmt.Errorf("--sku-capacity must be at least 1, got %d", f.SKUCapacity)
	}
	if err := validateOutputFormat(f.Output); err != nil {
		return err
	}
	return validateNotEmptyIfChanged(cmd, "model-version", "accelerator", "subscription", "project-endpoint")
}

// validateDeploymentTemplate accepts a registry deployment template URI or a project-scoped template path.
func validateDeploymentTemplate(template string) error {
	t := strings.TrimSpace(template)
	if t == "" {
		return errors.New("--template is required")
	}

	if rest, ok := strings.CutPrefix(t, "azureml://registries/"); ok {
		// <registry>/deploymenttemplates/<template>/(versions|labels)/<value>
		parts := strings.Split(rest, "/")
		if len(parts) == 5 && parts[0] != "" && strings.EqualFold(parts[1], "deploymenttemplates") && parts[2] != "" &&
			(parts[3] == "versions" || parts[3] == "labels") && parts[4] != "" {
			return nil
		}
	} else if rest, ok := strings.CutPrefix(t, "projects/"); ok {
		// <project>/deploymentTemplates/<template>/versions/<version>
		parts := strings.Split(rest, "/")
		if len(parts) == 5 && parts[0] != "" && strings.EqualFold(parts[1], "deploymenttemplates") && parts[2] != "" &&
			parts[3] == "versions" && parts[4] != "" {
			return nil
		}
	}

	// The value is not echoed: an invalid template can be a URL that carries credentials in its query.
	return errors.New("--template must be azureml://registries/<registry>/deploymenttemplates/<template>/labels/<label> " +
		"(or /versions/<version>), or projects/<project>/deploymentTemplates/<template>/versions/<version>")
}

// buildManagedComputeDeployment maps the command inputs to the ARM request body.
func buildManagedComputeDeployment(modelID string, flags *deploymentsCreateFlags) armcognitiveservices.ManagedComputeDeployment {
	props := &armcognitiveservices.ManagedComputeDeploymentProperties{
		Model:              new(modelID),
		DeploymentTemplate: new(strings.TrimSpace(flags.Template)),
	}
	if accelerator := strings.TrimSpace(flags.Accelerator); accelerator != "" {
		props.AcceleratorType = new(accelerator)
	}

	return armcognitiveservices.ManagedComputeDeployment{
		SKU: &armcognitiveservices.SKU{
			Name:     new(strings.TrimSpace(flags.SKU)),
			Capacity: new(flags.SKUCapacity),
		},
		Properties: props,
	}
}

func runDeploymentsCreate(
	ctx context.Context,
	out, progress io.Writer,
	api deploymentAPI,
	modelLookup customModelLookup,
	accountEndpoint string,
	flags *deploymentsCreateFlags,
) error {
	model, err := resolveCustomModel(ctx, modelLookup, flags.Model, flags.ModelVersion, "--model-version")
	if err != nil {
		return err
	}
	if model.ID == "" {
		return fmt.Errorf("model '%s' (version %s) has no asset ID to deploy", model.Name, model.Version)
	}

	// Refuse to overwrite an existing deployment: create-or-update would otherwise change it in place.
	// This check is not atomic. The managedComputeDeployments PUT does not accept an If-None-Match
	// precondition (unlike adapter deployments), so a deployment created by someone else between this
	// GET and the PUT below can still be updated. The API documents model, template, and accelerator as
	// immutable after creation, so a PUT that differs in those is expected to be rejected; one that
	// matches them can still change the other deployment's SKU.
	if _, err := api.GetDeployment(ctx, flags.DeploymentName); err == nil {
		return fmt.Errorf("deployment '%s' already exists. Choose another --deployment-name, or remove it first with "+
			"'azd ai models deployments delete --deployment-name %s'", flags.DeploymentName, flags.DeploymentName)
	} else if !errors.Is(err, client.ErrDeploymentNotFound) {
		return err
	}

	fmt.Fprintf(progress, "Deploying model '%s' (version %s) as '%s'. Provisioning managed compute can take a while...\n",
		model.Name, model.Version, flags.DeploymentName)

	deployment, err := api.CreateDeployment(ctx, flags.DeploymentName, buildManagedComputeDeployment(model.ID, flags))
	if err != nil {
		return err
	}

	view := toDeploymentView(deployment, accountEndpoint)
	if view.Name == "" {
		view.Name = flags.DeploymentName
	}
	if view.ProvisioningState != "" && !strings.EqualFold(view.ProvisioningState, "Succeeded") {
		msg := fmt.Sprintf("deployment '%s' finished in state %s", view.Name, view.ProvisioningState)
		if view.StatusMessage != "" {
			msg += ": " + view.StatusMessage
		}
		return errors.New(msg)
	}

	if err := writeDeployment(out, view, flags.Output); err != nil {
		return err
	}
	if flags.Output != "json" {
		fmt.Fprintf(out, "\nDeployment '%s' is ready. Call %s with model '%s'.\n", view.Name, view.Endpoint, view.Name)
	}
	return nil
}
