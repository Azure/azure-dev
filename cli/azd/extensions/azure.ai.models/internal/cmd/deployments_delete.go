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
			if !flags.Force {
				confirmed, err := confirmDeploymentDelete(cmd.InOrStdin(), cmd.OutOrStdout(), flags.DeploymentName)
				if err != nil {
					return err
				}
				if !confirmed {
					fmt.Fprintln(cmd.OutOrStdout(), "Deletion cancelled.")
					return nil
				}
			}

			ctx := azdext.WithAccessToken(cmd.Context())
			api, _, _, err := newDeploymentAPI(ctx, parentFlags, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			return runDeploymentsDelete(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr(), api, flags)
		},
	}

	cmd.Flags().StringVarP(&flags.DeploymentName, "deployment-name", "d", "", "Deployment name (required)")
	cmd.Flags().BoolVarP(&flags.Force, "force", "f", false, "Delete without asking for confirmation")

	_ = cmd.MarkFlagRequired("deployment-name")

	return cmd
}

// confirmDeploymentDelete asks the user to type the deployment name to confirm deletion.
func confirmDeploymentDelete(in io.Reader, out io.Writer, name string) (bool, error) {
	fmt.Fprintf(out, "Delete deployment '%s'? Its endpoint stops serving immediately.\n", name)
	fmt.Fprint(out, "Type the deployment name to confirm: ")

	input, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("failed to read confirmation: %w", err)
	}
	return strings.TrimSpace(input) == name, nil
}

func runDeploymentsDelete(
	ctx context.Context, out, progress io.Writer, api deploymentAPI, flags *deploymentsDeleteFlags,
) error {
	fmt.Fprintf(progress, "Deleting deployment '%s'...\n", flags.DeploymentName)
	if err := api.DeleteDeployment(ctx, flags.DeploymentName); err != nil {
		return err
	}
	fmt.Fprintf(out, "Deployment '%s' deleted\n", flags.DeploymentName)
	return nil
}
