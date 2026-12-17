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
	"github.com/azure/azure-dev/cli/azd/pkg/environment/azdcontext"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// probeInitProject returns a nil project without error only when the selected directory has no project manifest.
func probeInitProject(ctx context.Context, client *azdext.AzdClient) (*azdext.ProjectConfig, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := initProjectRoot()
	if errors.Is(err, azdext.ErrProjectNotFound) {
		// Don't let the host discover and cache an ancestor before scaffolding.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	response, err := client.ProjectBeta().Get(ctx, &v1beta.EmptyRequest{})
	if err == nil {
		if response.GetProject() == nil {
			return nil, exterrors.Dependency(
				exterrors.CodeProjectNotFound, "the azd host returned no project configuration", "",
			)
		}
		if response.GetProject().GetPath() == "" || !sameInitSourceDirectory(response.GetProject().GetPath(), root) {
			return nil, fmt.Errorf("the azd host did not return the project in %q", root)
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
	st := status.Convert(err)
	code := st.Code()
	if code == codes.Canceled || code == codes.DeadlineExceeded {
		return nil, err
	}
	details := st.Details()
	if code == codes.Unimplemented {
		return nil, exterrors.Compatibility(
			exterrors.CodeIncompatibleAzdVersion,
			fmt.Sprintf("the azd host does not support beta project discovery: %s", err),
			"update azd to the latest version (https://aka.ms/azd/upgrade) and retry",
		)
	}
	if code == codes.Unknown && len(details) == 0 && st.Message() == azdcontext.ErrNoProject.Error() {
		return nil, exterrors.Compatibility(
			exterrors.CodeIncompatibleAzdVersion,
			fmt.Sprintf("the azd host could not confirm project discovery for %q: %s", root, err),
			"check the selected project directory and update azd (https://aka.ms/azd/upgrade) before retrying",
		)
	}
	// The pinned SDK predates ProjectErrorReason. Read the standard detail
	// directly until the helper is available in a released SDK.
	for _, detail := range details {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.GetDomain() == "azd.project" {
			if info.GetReason() == "PROJECT_NOT_FOUND" {
				// The manifest was present before the RPC. Only scaffold if it is now absent.
				if _, localErr := initProjectRoot(); errors.Is(localErr, azdext.ErrProjectNotFound) {
					return nil, nil
				} else if localErr != nil {
					return nil, errors.Join(err, localErr)
				}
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
