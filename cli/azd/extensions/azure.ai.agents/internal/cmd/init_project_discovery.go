// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"errors"
	"fmt"

	"azureaiagent/internal/exterrors"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	v1beta "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// probeInitProject returns nil only for a project that has not been initialized.
func probeInitProject(ctx context.Context, client *azdext.AzdClient) (*azdext.ProjectConfig, error) {
	response, err := client.ProjectBeta().Get(ctx, &v1beta.EmptyRequest{})
	if err == nil {
		if response.GetProject() == nil {
			return nil, exterrors.Dependency(
				exterrors.CodeProjectNotFound, "the azd host returned no project configuration", "",
			)
		}
		// Init still uses stable project types after discovery.
		data, err := proto.Marshal(response.GetProject())
		if err != nil {
			return nil, fmt.Errorf("encoding beta project configuration: %w", err)
		}
		project := new(azdext.ProjectConfig)
		if err := proto.Unmarshal(data, project); err != nil {
			return nil, fmt.Errorf("decoding project configuration: %w", err)
		}
		return project, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	code := status.Code(err)
	if code == codes.Canceled || code == codes.DeadlineExceeded {
		return nil, err
	}
	// The pinned SDK predates ProjectErrorReason. Read the standard detail
	// directly until the helper is available in a released SDK.
	for _, detail := range status.Convert(err).Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.GetDomain() == "azd.project" {
			if info.GetReason() == "PROJECT_NOT_FOUND" {
				return nil, nil
			}
			break
		}
	}
	return nil, fmt.Errorf("load existing azd project: %w", err)
}

func initScaffoldError(err error) error {
	switch {
	case exterrors.IsCancellation(err):
		return exterrors.Cancelled("project initialization was cancelled")
	case errors.Is(err, context.DeadlineExceeded), status.Code(err) == codes.DeadlineExceeded:
		return err
	case status.Code(err) == codes.AlreadyExists:
		return exterrors.Dependency(
			exterrors.CodeEnvironmentCreationFailed,
			fmt.Sprintf("could not initialize the project because the environment already exists: %s", err),
			"check the selected environment name and retry with a different --environment value",
		)
	default:
		return exterrors.Dependency(
			exterrors.CodeProjectInitFailed,
			fmt.Sprintf("failed to initialize project: %s", err),
			"",
		)
	}
}
