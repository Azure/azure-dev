// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/spf13/cobra"
)

type deploymentsDeleteFlags struct {
	DeploymentName string
	Force          bool
}

func newDeploymentsDeleteCommand(parentFlags *customFlags) *cobra.Command {
	flags := &deploymentsDeleteFlags{}

	cmd := &cobra.Command{
		Use:   "delete",
		Short: "Delete a custom model deployment",
		Long: "Delete a managed compute deployment and release its compute. The registered model is kept;\n" +
			"remove it separately with 'azd ai models delete'.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateDeploymentName(flags.DeploymentName); err != nil {
				return err
			}
			if err := validateNotEmptyIfChanged(cmd, "subscription", "project-endpoint"); err != nil {
				return err
			}
			interactive := promptsAllowed()
			if !flags.Force && !interactive {
				return fmt.Errorf("refusing to delete deployment '%s' without confirmation in no-prompt mode; pass --force",
					flags.DeploymentName)
			}
			ctx := azdext.WithAccessToken(cmd.Context())
			api, scope, _, err := newDeploymentAPI(ctx, parentFlags, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			return runDeploymentsDelete(ctx, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr(), api, scope, flags)
		},
	}

	cmd.Flags().StringVarP(&flags.DeploymentName, "deployment-name", "d", "", "Deployment name (required)")
	cmd.Flags().BoolVarP(&flags.Force, "force", "f", false, "Delete without asking for confirmation")

	_ = cmd.MarkFlagRequired("deployment-name")

	return cmd
}

// confirmDeploymentDelete asks the user to type the deployment name to confirm deletion.
// The prompt names the account, subscription, and resource group so the target is unambiguous.
func confirmDeploymentDelete(in io.Reader, out io.Writer, name string, scope *deploymentScope) (bool, error) {
	fmt.Fprintf(out, "Delete deployment '%s'? Its endpoint stops serving immediately.\n", name)
	if scope != nil {
		fmt.Fprintf(out, "  Account:        %s\n  Resource group: %s\n  Subscription:   %s\n",
			scope.AccountName, scope.ResourceGroup, scope.SubscriptionID)
	}
	fmt.Fprint(out, "Type the deployment name to confirm: ")

	input, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("failed to read confirmation: %w", err)
	}
	return strings.TrimSpace(input) == name, nil
}

// runDeploymentsDelete confirms (unless --force) and deletes the deployment. The scope is resolved
// before the prompt so the user sees which account the deployment belongs to.
func runDeploymentsDelete(
	ctx context.Context, in io.Reader, out, progress io.Writer, api deploymentAPI, scope *deploymentScope,
	flags *deploymentsDeleteFlags,
) error {
	if !flags.Force {
		confirmed, err := confirmDeploymentDelete(in, out, flags.DeploymentName, scope)
		if err != nil {
			return err
		}
		if !confirmed {
			fmt.Fprintln(out, "Deletion cancelled.")
			return nil
		}
	}

	fmt.Fprintf(progress, "Deleting deployment '%s'...\n", flags.DeploymentName)
	if err := api.DeleteDeployment(ctx, flags.DeploymentName); err != nil {
		return err
	}
	fmt.Fprintf(out, "Deployment '%s' deleted\n", flags.DeploymentName)
	return nil
}
