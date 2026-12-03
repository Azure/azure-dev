// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package azdext

import (
	"context"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// ProjectErrorInfoMetadataKey is the request metadata key for opting into project error details.
const ProjectErrorInfoMetadataKey = "azd-project-error-info"

// WithProjectErrorInfo requests structured error details on Project.Get for stable and beta clients.
func WithProjectErrorInfo(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, ProjectErrorInfoMetadataKey, "1")
}

// ProjectErrorDomain identifies project errors in gRPC ErrorInfo details.
const ProjectErrorDomain = "azd.project"

const (
	// ProjectErrorReasonNotFound indicates that project discovery found no project.
	ProjectErrorReasonNotFound = "PROJECT_NOT_FOUND"
	// ProjectErrorReasonReadFailed indicates that project loading or conversion failed.
	ProjectErrorReasonReadFailed = "PROJECT_READ_FAILED"
)

// ProjectErrorReason extracts the reason from an ErrorInfo detail in the project domain.
// An empty or unrecognized reason is inconclusive, not proof that the project is missing.
func ProjectErrorReason(st *status.Status) string {
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.Domain == ProjectErrorDomain {
			return info.Reason
		}
	}

	return ""
}
