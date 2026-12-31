// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"os"
	osexec "os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/azure/azure-dev/cli/azd/internal"
	"github.com/azure/azure-dev/cli/azd/internal/agent/consent"
	"github.com/azure/azure-dev/cli/azd/internal/mapper"
	"github.com/azure/azure-dev/cli/azd/internal/tracing/fields"
	"github.com/azure/azure-dev/cli/azd/pkg/auth"
	"github.com/azure/azure-dev/cli/azd/pkg/azapi"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/environment"
	"github.com/azure/azure-dev/cli/azd/pkg/environment/azdcontext"
	"github.com/azure/azure-dev/cli/azd/pkg/errorchain"
	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/extensions"
	"github.com/azure/azure-dev/cli/azd/pkg/infra/provisioning"
	"github.com/azure/azure-dev/cli/azd/pkg/pipeline"
	"github.com/azure/azure-dev/cli/azd/pkg/project"
	"github.com/azure/azure-dev/cli/azd/pkg/tools"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/git"
	"github.com/azure/azure-dev/cli/azd/test/mocks/mocktracing"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func Test_MapError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		err            error
		wantErrReason  string
		wantErrDetails []attribute.KeyValue
	}{
		{
			name:          "WithNilError",
			err:           nil,
			wantErrReason: "internal.<nil>",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("<nil>"),
			},
		},
		{
			name:          "WithOtherError",
			err:           errors.New("something bad happened!"),
			wantErrReason: "internal.unclassified",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("*errors.errorString"),
			},
		},
		{
			name: "WithExternalServiceTargetResponseError",
			err: &project.ExternalServiceTargetResponseError{
				Operation: "deploy",
				Detail:    "missing deploy result",
			},
			wantErrReason: "internal.extension_invalid_response",
		},
		{
			name: "WithToolExitError",
			err: &exec.ExitError{
				Cmd:      "any",
				ExitCode: 51,
			},
			wantErrReason: "tool.any.failed",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ToolName.Key).String("any"),
				fields.ErrorKey(fields.ToolExitCode.Key).Int(51),
			},
		},
		{
			name: "WithInterruptedToolExitAndContextCanceled",
			err: errors.Join(
				&exec.ExitError{
					Cmd:      "any",
					ExitCode: 130,
				},
				context.Canceled,
			),
			wantErrReason:  "user.canceled",
			wantErrDetails: nil,
		},
		{
			name: "WithKilledToolExitAndContextCanceled",
			err: errors.Join(
				&exec.ExitError{
					Cmd:      "any",
					ExitCode: -1,
				},
				context.Canceled,
			),
			wantErrReason:  "user.canceled",
			wantErrDetails: nil,
		},
		{
			name: "WithKilledToolExitAndContextDeadlineExceeded",
			err: errors.Join(
				&exec.ExitError{
					Cmd:      "any",
					ExitCode: -1,
				},
				context.DeadlineExceeded,
			),
			wantErrReason:  "internal.timeout",
			wantErrDetails: nil,
		},
		{
			name: "WithArmDeploymentError",
			err: &azapi.AzureDeploymentError{
				Operation: azapi.DeploymentOperationDeploy,
				Details: &azapi.DeploymentErrorLine{
					Code: "",
					Inner: []*azapi.DeploymentErrorLine{
						{
							Code: "Conflict",
							Inner: []*azapi.DeploymentErrorLine{
								{Code: "OutOfCapacity"},
								{Code: "RegionOutOfCapacity"},
							},
						},
						{
							Code:  "PreconditionFailed",
							Inner: []*azapi.DeploymentErrorLine{},
						},
						{
							Code: "",
							Inner: []*azapi.DeploymentErrorLine{
								{
									Code: "ServiceUnavailable",
									Inner: []*azapi.DeploymentErrorLine{
										{Code: "UnknownError"},
									},
								},
							},
						},
					},
				},
			},
			wantErrReason: "service.arm.deployment.failed",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ServiceNameKey.Key).String("arm"),
				fields.ErrorKey(fields.ServiceErrorCode.Key).String(mustMarshalJson(
					[]map[string]any{
						{
							string(fields.ErrCode.Key): "Conflict,PreconditionFailed",
							"error.arm.frame_index":    0,
						},
						{
							string(fields.ErrCode.Key): "OutOfCapacity,RegionOutOfCapacity",
							"error.arm.frame_index":    1,
						},
						{
							string(fields.ErrCode.Key): "ServiceUnavailable",
							"error.arm.frame_index":    1,
						},
						{
							string(fields.ErrCode.Key): "UnknownError",
							"error.arm.frame_index":    2,
						},
					})),
			},
		},
		{
			name: "WithArmValidationError",
			err: &azapi.AzureDeploymentError{
				Operation: azapi.DeploymentOperationValidate,
				Details: &azapi.DeploymentErrorLine{
					Code: "InvalidTemplate",
					Inner: []*azapi.DeploymentErrorLine{
						{Code: "TemplateValidationFailed"},
					},
				},
			},
			wantErrReason: "service.arm.validate.failed",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ServiceNameKey.Key).String("arm"),
				fields.ErrorKey(fields.ServiceErrorCode.Key).String(mustMarshalJson(
					[]map[string]any{
						{
							string(fields.ErrCode.Key): "InvalidTemplate",
							"error.arm.frame_index":    0,
						},
						{
							string(fields.ErrCode.Key): "TemplateValidationFailed",
							"error.arm.frame_index":    1,
						},
					})),
			},
		},
		{
			name: "WithResponseError",
			err: &azcore.ResponseError{
				ErrorCode:  "ServiceUnavailable",
				StatusCode: 503,
				RawResponse: &http.Response{
					StatusCode: 503,
					Request: &http.Request{
						Method: "GET",
						Host:   "management.azure.com",
					},
				},
			},
			wantErrReason: "service.arm.503",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ServiceNameKey.Key).String("arm"),
				fields.ErrorKey(fields.ServiceHost.Key).String("management.azure.com"),
				fields.ErrorKey(fields.ServiceMethod.Key).String("GET"),
				fields.ErrorKey(fields.ServiceErrorCode.Key).String("ServiceUnavailable"),
				fields.ErrorKey(fields.ServiceStatusCode.Key).Int(503),
			},
		},
		{
			name: "WithAuthFailedError",
			err: &auth.AuthFailedError{
				Parsed: &auth.AadErrorResponse{
					Error: "invalid_grant",
					ErrorCodes: []int{
						50076,
						50078,
						50079,
					},
					CorrelationId: "12345",
				},
			},
			wantErrReason: "service.aad.failed",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ServiceNameKey.Key).String("aad"),
				fields.ErrorKey(fields.ServiceErrorCode.Key).String("50076,50078,50079"),
				fields.ErrorKey(fields.ServiceStatusCode.Key).String("invalid_grant"),
				fields.ErrorKey(fields.ServiceCorrelationId.Key).String("12345"),
			},
		},
		{
			name:          "WithReLoginRequiredError",
			err:           &auth.ReLoginRequiredError{},
			wantErrReason: "auth.login_required",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("auth"),
			},
		},
		{
			name: "WithTokenProtectionBlockedAuthFailedError",
			err: &internal.ErrorWithSuggestion{
				Err: &auth.AuthFailedError{
					Parsed: &auth.AadErrorResponse{
						Error:         "invalid_grant",
						ErrorCodes:    []int{530084},
						CorrelationId: "blocked-token-protection",
					},
				},
			},
			// AADSTS530084 surfaced via the suggestion wrapper still classifies as the generic
			// AAD service failure for telemetry, and should preserve the wrapped AAD details.
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("service.aad.failed"),
				fields.ErrorKey(fields.ServiceNameKey.Key).String("aad"),
				fields.ErrorKey(fields.ServiceErrorCode.Key).String("530084"),
				fields.ErrorKey(fields.ServiceStatusCode.Key).String("invalid_grant"),
				fields.ErrorKey(fields.ServiceCorrelationId.Key).String("blocked-token-protection"),
			},
		},
		{
			name:          "WithAzidentityAuthenticationFailedError",
			err:           &azidentity.AuthenticationFailedError{},
			wantErrReason: "auth.identity_failed",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("auth"),
			},
		},
		{
			name: "WithExtServiceError",
			err: &azdext.ServiceError{
				Message:     "Rate limit exceeded",
				ErrorCode:   "create_agent.RateLimitExceeded",
				StatusCode:  429,
				ServiceName: "openai.azure.com",
			},
			wantErrReason: "ext.service.create_agent.ratelimitexceeded",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ServiceNameKey.Key).String("openai"),
				fields.ErrorKey(fields.ServiceHost.Key).String("openai.azure.com"),
				fields.ErrorKey(fields.ServiceStatusCode.Key).Int(429),
				fields.ErrorKey(fields.ServiceErrorCode.Key).String("create_agent.RateLimitExceeded"),
			},
		},
		{
			name: "WithExtServiceErrorNoServiceName",
			err: &azdext.ServiceError{
				Message:   "something failed",
				ErrorCode: "start_container.invalid_payload",
			},
			wantErrReason: "ext.service.start_container.invalid_payload",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ServiceErrorCode.Key).String("start_container.invalid_payload"),
			},
		},
		{
			name: "WithExtServiceErrorOnlyStatusCode",
			err: &azdext.ServiceError{
				Message:     "internal server error",
				StatusCode:  500,
				ServiceName: "myproject.services.ai.azure.com",
			},
			wantErrReason: "ext.service.ai.500",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ServiceNameKey.Key).String("ai"),
				fields.ErrorKey(fields.ServiceHost.Key).String("services.ai.azure.com"),
				fields.ErrorKey(fields.ServiceStatusCode.Key).Int(500),
			},
		},
		{
			name: "WithExtServiceErrorMessageOnly",
			err: &azdext.ServiceError{
				Message: "unknown failure",
			},
			wantErrReason:  "ext.service.unknown.failed",
			wantErrDetails: nil,
		},
		{
			name: "WithExtServiceErrorStatusCodeOnly",
			err: &azdext.ServiceError{
				Message:    "forbidden",
				StatusCode: 403,
			},
			wantErrReason: "ext.service.unknown.403",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ServiceStatusCode.Key).Int(403),
			},
		},
		{
			name:           "WithContextCanceled",
			err:            context.Canceled,
			wantErrReason:  "user.canceled",
			wantErrDetails: nil,
		},
		{
			name:           "WithContextDeadlineExceeded",
			err:            context.DeadlineExceeded,
			wantErrReason:  "internal.timeout",
			wantErrDetails: nil,
		},
		{
			name: "WithCanceledExtensionRunError",
			err: &extensions.ExtensionRunError{
				ExtensionId:      "test.ext",
				ExtensionVersion: "1.2.3",
				Err:              context.Canceled,
			},
			wantErrReason: "user.canceled",
			wantErrDetails: []attribute.KeyValue{
				fields.ExtensionId.String("test.ext"),
				fields.ExtensionVersion.String("1.2.3"),
			},
		},
		{
			name: "WithDeadlineExtensionRunError",
			err: &extensions.ExtensionRunError{
				ExtensionId:      "test.ext",
				ExtensionVersion: "1.2.3",
				Err:              context.DeadlineExceeded,
			},
			wantErrReason: "internal.timeout",
			wantErrDetails: []attribute.KeyValue{
				fields.ExtensionId.String("test.ext"),
				fields.ExtensionVersion.String("1.2.3"),
			},
		},
		{
			name: "WithInterruptedDeadlineExtensionRunError",
			err: &extensions.ExtensionRunError{
				ExtensionId:      "test.ext",
				ExtensionVersion: "1.2.3",
				Err: errors.Join(
					&exec.ExitError{
						Cmd:      "test.ext",
						ExitCode: 130,
					},
					context.DeadlineExceeded,
				),
			},
			wantErrReason: "internal.timeout",
			wantErrDetails: []attribute.KeyValue{
				fields.ExtensionId.String("test.ext"),
				fields.ExtensionVersion.String("1.2.3"),
			},
		},
		{
			name: "WithReportedErrorAndCanceledExtensionRunError",
			err: fmt.Errorf(
				"%w: %w",
				&azdext.LocalError{
					Message:  "extension reported a failure",
					Code:     "reported_failure",
					Category: azdext.LocalErrorCategoryInternal,
				},
				&extensions.ExtensionRunError{
					ExtensionId:      "test.ext",
					ExtensionVersion: "1.2.3",
					Err:              context.Canceled,
				},
			),
			wantErrReason: "user.canceled",
			wantErrDetails: []attribute.KeyValue{
				fields.ExtensionId.String("test.ext"),
				fields.ExtensionVersion.String("1.2.3"),
			},
		},
		{
			name: "WithReportedCancellationAndFailedExtensionRunError",
			err: fmt.Errorf(
				"%w: %w",
				&azdext.LocalError{
					Message:  "operation cancelled",
					Code:     "cancelled",
					Category: azdext.LocalErrorCategoryUser,
				},
				&extensions.ExtensionRunError{
					ExtensionId:      "test.ext",
					ExtensionVersion: "1.2.3",
					Err:              errors.New("exit code 1"),
				},
			),
			wantErrReason: "user.canceled",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("user"),
				fields.ErrorKey(fields.ErrCode.Key).String("cancelled"),
				fields.ExtensionId.String("test.ext"),
				fields.ExtensionVersion.String("1.2.3"),
			},
		},
		{
			name: "WithReportedCancellationAndCanceledExtensionRunError",
			err: fmt.Errorf(
				"%w: %w",
				&azdext.LocalError{
					Message:  "operation cancelled",
					Code:     "cancelled",
					Category: azdext.LocalErrorCategoryUser,
				},
				&extensions.ExtensionRunError{
					ExtensionId:      "test.ext",
					ExtensionVersion: "1.2.3",
					Err:              context.Canceled,
				},
			),
			wantErrReason: "user.canceled",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("user"),
				fields.ErrorKey(fields.ErrCode.Key).String("cancelled"),
				fields.ExtensionId.String("test.ext"),
				fields.ExtensionVersion.String("1.2.3"),
			},
		},
		{
			name: "WithJoinedExtServiceErrorAndContextCanceled",
			err: errors.Join(
				&azdext.ServiceError{
					Message:     "request failed",
					ErrorCode:   "Conflict",
					StatusCode:  409,
					ServiceName: "management.azure.com",
				},
				context.Canceled,
			),
			wantErrReason:  "user.canceled",
			wantErrDetails: nil,
		},
		{
			name: "WithJoinedExtToolErrorAndContextDeadlineExceeded",
			err: errors.Join(
				&azdext.ToolError{
					Message:  "tool failed",
					ToolName: "docker",
					Kind:     azdext.ToolErrorKindFailed,
				},
				context.DeadlineExceeded,
			),
			wantErrReason:  "internal.timeout",
			wantErrDetails: nil,
		},
		{
			name: "WithFailedExtensionRunError",
			err: &extensions.ExtensionRunError{
				ExtensionId:      "test.ext",
				ExtensionVersion: "1.2.3",
				Err:              errors.New("exit code 1"),
			},
			wantErrReason: "ext.run.failed",
			wantErrDetails: []attribute.KeyValue{
				fields.ExtensionId.String("test.ext"),
				fields.ExtensionVersion.String("1.2.3"),
			},
		},
		{
			name:          "WithErrNoCurrentUser",
			err:           auth.ErrNoCurrentUser,
			wantErrReason: "auth.not_logged_in",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("auth"),
			},
		},
		{
			name:          "WithWrappedErrNoCurrentUser",
			err:           fmt.Errorf("failed to create credential: %w: %w", errors.New("inner"), auth.ErrNoCurrentUser),
			wantErrReason: "auth.not_logged_in",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("auth"),
			},
		},
		{
			name:           "WithErrToolExecutionDenied",
			err:            consent.ErrToolExecutionDenied,
			wantErrReason:  "user.tool_denied",
			wantErrDetails: nil,
		},
		{
			name:           "WithErrNotRepository",
			err:            git.ErrNotRepository,
			wantErrReason:  "internal.not_git_repo",
			wantErrDetails: nil,
		},
		{
			name:           "WithErrPreviewNotSupported",
			err:            azapi.ErrPreviewNotSupported,
			wantErrReason:  "internal.preview_not_supported",
			wantErrDetails: nil,
		},
		{
			name:           "WithErrBindMountOperationDisabled",
			err:            provisioning.ErrBindMountOperationDisabled,
			wantErrReason:  "internal.bind_mount_disabled",
			wantErrDetails: nil,
		},
		{
			name:           "WithErrRemoteHostIsNotAzDo",
			err:            fmt.Errorf("%w: https://dev.azure.com/org", pipeline.ErrRemoteHostIsNotAzDo),
			wantErrReason:  "internal.remote_not_azdo",
			wantErrDetails: nil,
		},
		{
			name: "WithDNSError",
			err: &net.DNSError{
				Err:  "no such host",
				Name: "management.azure.com",
			},
			wantErrReason: "internal.network",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("*net.DNSError"),
			},
		},
		{
			name:           "WithWrappedContextCanceled",
			err:            fmt.Errorf("operation failed: %w", context.Canceled),
			wantErrReason:  "user.canceled",
			wantErrDetails: nil,
		},
		{
			name:          "WithEOFError",
			err:           io.EOF,
			wantErrReason: "internal.network",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("*errors.errorString"),
			},
		},
		{
			name:          "WithUnexpectedEOFError",
			err:           io.ErrUnexpectedEOF,
			wantErrReason: "internal.network",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("*errors.errorString"),
			},
		},
		{
			name: "WithExtLocalError",
			err: &azdext.LocalError{
				Message:  "invalid manifest",
				Code:     "Invalid-Config",
				Category: azdext.LocalErrorCategoryValidation,
			},
			wantErrReason: "ext.validation.invalid_config",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("validation"),
				fields.ErrorKey(fields.ErrCode.Key).String("invalid_config"),
			},
		},
		{
			name: "WithExtLocalErrorUnknownCategory",
			err: &azdext.LocalError{
				Message:  "some local failure",
				Code:     "Something-Bad",
				Category: azdext.LocalErrorCategory("custom"),
			},
			wantErrReason: "ext.local.something_bad",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("local"),
				fields.ErrorKey(fields.ErrCode.Key).String("something_bad"),
			},
		},
		{
			name: "WithExtLocalErrorAuthDomain",
			err: &azdext.LocalError{
				Message:  "token expired",
				Code:     "token_expired",
				Category: azdext.LocalErrorCategoryAuth,
			},
			wantErrReason: "ext.auth.token_expired",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("auth"),
				fields.ErrorKey(fields.ErrCode.Key).String("token_expired"),
			},
		},
		{
			name: "WithExtLocalErrorUserCanceled",
			err: &azdext.LocalError{
				Message:  "operation canceled",
				Code:     "canceled",
				Category: azdext.LocalErrorCategoryUser,
			},
			wantErrReason: "user.canceled",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("user"),
				fields.ErrorKey(fields.ErrCode.Key).String("canceled"),
			},
		},
		{
			name:          "WithTransportedExtLocalErrorUserCanceled",
			err:           azdext.UnwrapError(azdext.WrapError(context.Canceled)),
			wantErrReason: "user.canceled",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("user"),
				fields.ErrorKey(fields.ErrCode.Key).String("canceled"),
			},
		},
		{
			name: "WithExtLocalErrorUserCancelled",
			err: &azdext.LocalError{
				Message:  "operation cancelled",
				Code:     "cancelled",
				Category: azdext.LocalErrorCategoryUser,
			},
			wantErrReason: "user.canceled",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("user"),
				fields.ErrorKey(fields.ErrCode.Key).String("cancelled"),
			},
		},
		{
			name: "WithExtLocalErrorDeadlineExceeded",
			err: &azdext.LocalError{
				Message:  "operation timed out",
				Code:     "deadline_exceeded",
				Category: azdext.LocalErrorCategoryInternal,
			},
			wantErrReason: "internal.timeout",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("internal"),
				fields.ErrorKey(fields.ErrCode.Key).String("deadline_exceeded"),
			},
		},
		{
			name:          "WithTransportedExtLocalErrorDeadlineExceeded",
			err:           azdext.UnwrapError(azdext.WrapError(context.DeadlineExceeded)),
			wantErrReason: "internal.timeout",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("internal"),
				fields.ErrorKey(fields.ErrCode.Key).String("deadline_exceeded"),
			},
		},
		{
			name: "WithSuggestionWrappingResponseError",
			err: &internal.ErrorWithSuggestion{
				Err: &azcore.ResponseError{
					ErrorCode:  "QuotaExceeded",
					StatusCode: 429,
					RawResponse: &http.Response{
						StatusCode: 429,
						Request: &http.Request{
							Method: "POST",
							Host:   "management.azure.com",
						},
					},
				},
				Suggestion: "Request a quota increase in the Azure portal.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("service.arm.429"),
			},
		},
		{
			name: "WithSuggestionWrappingArmDeploymentError",
			err: &internal.ErrorWithSuggestion{
				Err: &azapi.AzureDeploymentError{
					Operation: azapi.DeploymentOperationDeploy,
					Details: &azapi.DeploymentErrorLine{
						Code: "Conflict",
						Inner: []*azapi.DeploymentErrorLine{
							{Code: "OutOfCapacity"},
						},
					},
				},
				Suggestion: "Retry in another region.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("service.arm.deployment.failed"),
			},
		},
		{
			name: "WithSuggestionWrappingPlainError",
			err: &internal.ErrorWithSuggestion{
				Err:        errors.New("something failed"),
				Suggestion: "Try again later.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				// Inner is a plain errors.errorString (no named type),
				// so the inner classification is the catch-all.
				fields.ErrType.String("internal.unclassified"),
			},
		},
		// Sentinel error test cases — verify typed errors wrapped in
		// ErrorWithSuggestion produce error.suggestion ResultCode with
		// the sentinel code in error.type via classifySentinel.
		{
			name:          "WithErrUnsafeEnvironmentPath",
			err:           azdcontext.ErrUnsafeEnvironmentPath,
			wantErrReason: "internal.unsafe_environment_path",
		},
		{
			name: "WithWrappedErrUnsafeEnvironmentPath",
			err: fmt.Errorf("loading environment: %w: %q must not be a symbolic link",
				azdcontext.ErrUnsafeEnvironmentPath, filepath.Join("private-project", ".azure", "prod")),
			wantErrReason: "internal.unsafe_environment_path",
		},
		{
			name: "WithSuggestedErrUnsafeEnvironmentPath",
			err: &internal.ErrorWithSuggestion{
				Err:        azdcontext.ErrUnsafeEnvironmentPath,
				Suggestion: "Remove the link before accessing environment state.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("internal.unsafe_environment_path"),
			},
		},
		{
			name: "WithErrNoProject",
			err: &internal.ErrorWithSuggestion{
				Err:        azdcontext.ErrNoProject,
				Suggestion: "Run azd init.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("internal.no_project"),
			},
		},
		{
			name: "WithErrEnvNotFound",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"environment 'dev' does not exist: %w",
					environment.ErrNotFound),
				Suggestion: "Run azd env new.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("internal.env_not_found"),
			},
		},
		{
			name: "WithErrInfraNotProvisioned",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"run azd provision: %w",
					internal.ErrInfraNotProvisioned),
				Suggestion: "Run azd provision.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.infra_not_provisioned"),
			},
		},
		{
			name: "WithErrFromPackageWithAll",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"specify a service: %w",
					internal.ErrFromPackageWithAll),
				Suggestion: "Specify a service.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.invalid_flag_combination"),
			},
		},
		{
			name: "WithErrFromPackageNoService",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"specify a service: %w",
					internal.ErrFromPackageNoService),
				Suggestion: "Specify a service.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.invalid_flag_combination"),
			},
		},
		{
			name: "WithErrCannotChangeSubscription",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"env 'dev': %w",
					internal.ErrCannotChangeSubscription),
				Suggestion: "Run azd env new.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.cannot_change_subscription"),
			},
		},
		{
			name: "WithErrCannotChangeLocation",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"env 'dev': %w",
					internal.ErrCannotChangeLocation),
				Suggestion: "Run azd env new.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.cannot_change_location"),
			},
		},
		{
			name: "WithErrPreviewMultipleLayers",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"specify a layer: %w",
					internal.ErrPreviewMultipleLayers),
				Suggestion: "Specify a single layer.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.preview_multiple_layers"),
			},
		},
		{
			name: "WithErrNoKeyNameProvided",
			err: &internal.ErrorWithSuggestion{
				Err:        internal.ErrNoKeyNameProvided,
				Suggestion: "Specify a key.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("internal.invalid_args"),
			},
		},
		{
			name: "WithErrNoEnvValuesProvided",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"use key=value: %w",
					internal.ErrNoEnvValuesProvided),
				Suggestion: "Use key=value pairs.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("internal.invalid_args"),
			},
		},
		{
			name: "WithErrInvalidFlagCombination",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"cannot combine flags: %w",
					internal.ErrInvalidFlagCombination),
				Suggestion: "Choose one flag.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("internal.invalid_args"),
			},
		},
		{
			name: "WithErrKeyNotFound",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"%w: 'MY_KEY'", internal.ErrKeyNotFound),
				Suggestion: "Run azd env get-values.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.key_not_found"),
			},
		},
		{
			name: "WithErrNoEnvironmentsFound",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"create one: %w",
					internal.ErrNoEnvironmentsFound),
				Suggestion: "Run azd env new.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.no_environments_found"),
			},
		},
		{
			name: "WithErrLoginDisabledDelegatedMode",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"current mode: %w",
					internal.ErrLoginDisabledDelegatedMode),
				Suggestion: "Use delegated identity.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"auth.login_disabled_delegated"),
			},
		},
		{
			name: "WithErrBranchRequiresTemplate",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"use --template: %w",
					internal.ErrBranchRequiresTemplate),
				Suggestion: "Add --template.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("internal.invalid_args"),
			},
		},
		{
			name: "WithErrMultipleInitModes",
			err: &internal.ErrorWithSuggestion{
				Err:        internal.ErrMultipleInitModes,
				Suggestion: "Choose one mode.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("internal.invalid_args"),
			},
		},
		// Sentinels — batch 2 (54 bare-error fixes)
		{
			name: "WithErrNoArgsProvided",
			err: &internal.ErrorWithSuggestion{
				Err:        internal.ErrNoArgsProvided,
				Suggestion: "Provide required args.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("internal.invalid_args"),
			},
		},
		{
			name: "WithErrInvalidArgValue",
			err: &internal.ErrorWithSuggestion{
				Err:        internal.ErrInvalidArgValue,
				Suggestion: "Check the value.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("internal.invalid_args"),
			},
		},
		{
			name: "WithErrOperationCancelled",
			err: &internal.ErrorWithSuggestion{
				Err:        internal.ErrOperationCancelled,
				Suggestion: "Try again.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.operation_cancelled"),
			},
		},
		{
			name: "WithErrConfigKeyNotFound",
			err: &internal.ErrorWithSuggestion{
				Err:        internal.ErrConfigKeyNotFound,
				Suggestion: "Run azd config show.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.config_key_not_found"),
			},
		},
		// ErrExtensionNotFound: kept naked — matches real
		// usage in extensions.go:152
		{
			name:          "WithErrExtensionNotFound",
			err:           internal.ErrExtensionNotFound,
			wantErrReason: "internal.extension_not_found",
		},
		{
			name: "WithErrNoExtensionsAvailable",
			err: &internal.ErrorWithSuggestion{
				Err:        internal.ErrNoExtensionsAvailable,
				Suggestion: "Run azd extension list.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.no_extensions_available"),
			},
		},
		{
			name: "WithErrNoExtensionVersionsAvailable",
			err: fmt.Errorf(
				"%w for extension %q",
				internal.ErrNoExtensionVersionsAvailable,
				"test.extension",
			),
			wantErrReason: "internal.no_extension_versions_available",
		},
		// ErrExtensionTokenFailed: kept naked with %w —
		// matches real usage in extensions.go:233
		{
			name: "WithErrExtensionTokenFailed",
			err: fmt.Errorf(
				"generating token: %w",
				internal.ErrExtensionTokenFailed),
			wantErrReason: "internal.extension_error",
		},
		{
			name: "WithErrServiceNotFound",
			err: &internal.ErrorWithSuggestion{
				Err:        internal.ErrServiceNotFound,
				Suggestion: "Check azure.yaml.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.service_not_found"),
			},
		},
		{
			name: "WithErrResourceNotConfigured",
			err: &internal.ErrorWithSuggestion{
				Err:        internal.ErrResourceNotConfigured,
				Suggestion: "Run azd provision.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.resource_not_found"),
			},
		},
		{
			name: "WithErrInteractiveRequired",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"removing environment keys requires confirmation: %w", internal.ErrInteractiveRequired),
				Message:    "Removing environment keys requires confirmation. No keys were removed.",
				Suggestion: "Run the command again with --force to skip removal confirmation.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("internal.interactive_required"),
			},
		},
		{
			name: "WithErrValidationFailed",
			err: &internal.ErrorWithSuggestion{
				Err:        internal.ErrValidationFailed,
				Suggestion: "Fix validation errors.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.validation_failed"),
			},
		},
		{
			name: "WithErrUnsupportedOperation",
			err: &internal.ErrorWithSuggestion{
				Err:        internal.ErrUnsupportedOperation,
				Suggestion: "Check supported options.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String(
					"internal.unsupported_operation"),
			},
		},
		{
			name: "WithErrMcpToolsLoadFailed",
			err: &internal.ErrorWithSuggestion{
				Err:        internal.ErrMcpToolsLoadFailed,
				Suggestion: "Check MCP config.",
			},
			wantErrReason: "error.suggestion",
			wantErrDetails: []attribute.KeyValue{
				fields.ErrType.String("internal.mcp_error"),
			},
		},
	}
	// Test cases that intentionally produce errors_errorString (the catch-all bucket).
	// Any NEW test case that produces this is a signal that a typed sentinel is needed.
	allowedCatchAll := map[string]bool{
		"WithNilError":   true,
		"WithOtherError": true,
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			span := &mocktracing.Span{}
			MapError(tt.err, span)

			require.Equal(t, tt.wantErrReason, span.Status.Description)

			// MapError always emits error.chain.types. Per-case
			// wantErrDetails asserts the remaining structured error.*
			// attributes exactly; error.chain.types is exercised in
			// Test_MapError_ChainTypes.
			gotErrDetails := slices.DeleteFunc(slices.Clone(span.Attributes), func(a attribute.KeyValue) bool {
				return a.Key == fields.ErrChainTypes.Key
			})
			require.ElementsMatch(t, tt.wantErrDetails, gotErrDetails)

			// Enforcement: no test case should produce the opaque
			// internal.unclassified bucket (or its predecessor
			// errors_errorString) unless explicitly allowed. Catches
			// regressions where new error paths return bare
			// errors.New() without typed sentinels.
			if !allowedCatchAll[tt.name] {
				require.NotContains(t, span.Status.Description, "errors_errorString",
					"test case %q produces opaque errors_errorString — use a typed sentinel error instead", tt.name)
				require.NotEqual(t, "internal.unclassified", span.Status.Description,
					"test case %q produces opaque internal.unclassified — use a typed sentinel error instead", tt.name)
			}
		})
	}
}

// TestMapError_ErrorWithSuggestionSetsErrorType verifies that ErrorWithSuggestion errors
// are classified as "error.suggestion" in telemetry, with the inner error type
// recorded in the error.type span attribute for detailed analysis.
// When the inner error matches a known sentinel, the descriptive code is used
// instead of the raw Go type name.
func TestMapError_ErrorWithSuggestionSetsErrorType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		err         error
		wantErrCode string
		wantErrType string
	}{
		{
			name: "Sentinel_uses_descriptive_code",
			err: &internal.ErrorWithSuggestion{
				Err: fmt.Errorf(
					"key not found: %w",
					internal.ErrKeyNotFound),
				Suggestion: "Run 'azd env get-values'.",
			},
			wantErrCode: "error.suggestion",
			wantErrType: "internal.key_not_found",
		},
		{
			name: "ResponseErrorUsesStructuredCategory",
			err: &internal.ErrorWithSuggestion{
				Err: &azcore.ResponseError{
					ErrorCode:  "QuotaExceeded",
					StatusCode: 429,
					RawResponse: &http.Response{
						StatusCode: 429,
						Request: &http.Request{
							Method: "POST",
							Host:   "management.azure.com",
						},
					},
				},
				Suggestion: "Request a quota increase.",
			},
			wantErrCode: "error.suggestion",
			wantErrType: "service.arm.429",
		},
		{
			name: "ArmDeploymentErrorUsesStructuredCategory",
			err: &internal.ErrorWithSuggestion{
				Err: &azapi.AzureDeploymentError{
					Operation: azapi.DeploymentOperationDeploy,
					Details: &azapi.DeploymentErrorLine{
						Code: "Conflict",
						Inner: []*azapi.DeploymentErrorLine{
							{Code: "OutOfCapacity"},
						},
					},
				},
				Suggestion: "Retry in another region.",
			},
			wantErrCode: "error.suggestion",
			wantErrType: "service.arm.deployment.failed",
		},
		{
			name: "PlainError_falls_back_to_unclassified",
			err: &internal.ErrorWithSuggestion{
				Err:        errors.New("unknown failure"),
				Suggestion: "Try again.",
			},
			wantErrCode: "error.suggestion",
			wantErrType: "internal.unclassified",
		},
		{
			name: "NestedSuggestion_uses_inner_suggestion_type",
			err: &internal.ErrorWithSuggestion{
				Err: &internal.ErrorWithSuggestion{
					Err:        internal.ErrKeyNotFound,
					Suggestion: "Run 'azd env get-values'.",
				},
				Suggestion: "Check the selected environment.",
			},
			wantErrCode: "error.suggestion",
			wantErrType: "error.suggestion",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			span := &mocktracing.Span{}
			MapError(tt.err, span)

			require.Equal(t, tt.wantErrCode, span.Status.Description,
				"ErrorWithSuggestion should produce error.suggestion")

			wantAttr := fields.ErrType.String(tt.wantErrType)
			require.Contains(t, span.Attributes, wantAttr,
				"error.type attribute should record the inner error type")
		})
	}
}

// Test_MapError_ChainTypes verifies that MapError emits the
// `error.chain.types` span attribute (outermost first). This lets
// triagers group on the underlying type chain in Kusto without
// scraping message text.
func Test_MapError_ChainTypes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want []string
	}{
		{
			name: "BareError",
			err:  errors.New("boom"),
			want: []string{"*errors.errorString"},
		},
		{
			name: "FmtErrorfWrapsTyped",
			err:  fmt.Errorf("ctx: %w", &exec.ExitError{Cmd: "tool", ExitCode: 1}),
			want: []string{"*fmt.wrapError", "*exec.ExitError"},
		},
		{
			name: "SuggestionWrapsTyped",
			err: &internal.ErrorWithSuggestion{
				Err: &azcore.ResponseError{
					ErrorCode:  "QuotaExceeded",
					StatusCode: 429,
					RawResponse: &http.Response{
						StatusCode: 429,
						Request: &http.Request{
							Method: "POST",
							Host:   "management.azure.com",
						},
					},
				},
			},
			want: []string{
				"*errorhandler.ErrorWithSuggestion",
				fmt.Sprintf("%T", &azcore.ResponseError{}),
			},
		},
		{
			name: "Joined",
			err:  errors.Join(errors.New("a"), &exec.ExitError{Cmd: "x", ExitCode: 2}),
			want: []string{
				"*errors.joinError",
				"*errors.errorString",
				"*exec.ExitError",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			span := &mocktracing.Span{}
			MapError(tt.err, span)

			var got []string
			for _, a := range span.Attributes {
				if a.Key == fields.ErrChainTypes.Key {
					got = a.Value.AsStringSlice()
					break
				}
			}
			require.Equal(t, tt.want, got, string(fields.ErrChainTypes.Key))
		})
	}
}

func Test_MapError_InvocationMetadata(t *testing.T) {
	t.Parallel()

	err := extensions.WrapInvocationError(
		errors.New("extension failed"),
		"test.extension",
		"1.2.3",
		"prepackage",
	)
	span := &mocktracing.Span{}

	MapError(err, span)

	require.Equal(t, "internal.unclassified", span.Status.Description)

	attributes := make(map[attribute.Key]attribute.Value, len(span.Attributes))
	for _, attr := range span.Attributes {
		attributes[attr.Key] = attr.Value
	}

	require.Equal(t, attribute.StringValue("test.extension"), attributes[fields.ExtensionId.Key])
	require.Equal(t, attribute.StringValue("1.2.3"), attributes[fields.ExtensionVersion.Key])
	require.Equal(t, attribute.StringValue("prepackage"), attributes[fields.ExtensionEvent.Key])
	require.NotContains(t, attributes, attribute.Key("error.extension.id"))
	require.NotContains(t, attributes, attribute.Key("error.extension.version"))
	require.NotContains(t, attributes, attribute.Key("error.extension.event"))
}

func Test_MapError_ServiceTargetResponseInvocation(t *testing.T) {
	t.Parallel()

	err := extensions.WrapInvocationError(
		&project.ExternalServiceTargetResponseError{
			Operation: "deploy",
			Detail:    "missing deploy result",
		},
		"test.extension",
		"1.2.3",
		"service_target.deploy",
	)
	span := &mocktracing.Span{}

	MapError(err, span)

	require.Equal(t, "internal.extension_invalid_response", span.Status.Description)

	attributes := make(map[attribute.Key]attribute.Value, len(span.Attributes))
	for _, attr := range span.Attributes {
		attributes[attr.Key] = attr.Value
	}

	require.Equal(t, attribute.StringValue("test.extension"), attributes[fields.ExtensionId.Key])
	require.Equal(t, attribute.StringValue("1.2.3"), attributes[fields.ExtensionVersion.Key])
	require.Equal(t, attribute.StringValue("service_target.deploy"), attributes[fields.ExtensionEvent.Key])
}

func Test_MapError_RemoteCauseTypes(t *testing.T) {
	t.Parallel()

	err := &azdext.LocalError{
		Message:  "agent operation failed",
		Code:     "agent_operation_failed",
		Category: azdext.LocalErrorCategoryInternal,
		CauseTypes: []string{
			"*fmt.wrapError",
			"*agents.TransportError",
			"*agents.TransportError",
			"CustomerTokenABC123",
		},
	}
	span := &mocktracing.Span{}

	MapError(err, span)

	require.Equal(t, "ext.internal.agent_operation_failed", span.Status.Description)

	attributes := make(map[attribute.Key]attribute.Value, len(span.Attributes))
	for _, attr := range span.Attributes {
		attributes[attr.Key] = attr.Value
	}

	require.Equal(
		t,
		[]string{"*azdext.LocalError"},
		attributes[fields.ErrChainTypes.Key].AsStringSlice(),
	)
	require.NotContains(t, attributes, fields.ErrType.Key)
	require.Equal(
		t,
		[]string{
			fields.CaseInsensitiveHash("*agents.TransportError"),
			fields.CaseInsensitiveHash("CustomerTokenABC123"),
		},
		attributes[fields.ErrExtensionCauseTypes.Key].AsStringSlice(),
	)
	require.NotContains(t,
		attributes[fields.ErrExtensionCauseTypes.Key].AsStringSlice(),
		"CustomerTokenABC123")
}

func Test_MapError_GRPCStatusStableLocalError(t *testing.T) {
	t.Parallel()

	statusErr, err := status.New(codes.Unknown, "extension failed").WithDetails(
		&azdext.ExtensionError{
			Message: "extension failed",
			Origin:  azdext.ErrorOrigin_ERROR_ORIGIN_LOCAL,
			Source: &azdext.ExtensionError_LocalError{
				LocalError: &azdext.LocalErrorDetail{
					Code:     "invalid_project",
					Category: "validation",
				},
			},
		},
	)
	require.NoError(t, err)

	span := &mocktracing.Span{}
	MapError(statusErr.Err(), span)

	attributes := make(map[attribute.Key]attribute.Value, len(span.Attributes))
	for _, attr := range span.Attributes {
		attributes[attr.Key] = attr.Value
	}

	require.Equal(t, "ext.validation.invalid_project", span.Status.Description)
	require.NotContains(t, attributes, fields.ErrType.Key)
	require.NotContains(t, attributes, fields.ErrExtensionCauseTypes.Key)
}

func Test_MapError_ChainTypesCapsMergedRemoteTypes(t *testing.T) {
	t.Parallel()

	var err error = &azdext.LocalError{
		Message:    "agent operation failed",
		Code:       "agent_operation_failed",
		Category:   azdext.LocalErrorCategoryInternal,
		CauseTypes: []string{"*agents.RemoteError"},
	}
	for range errorchain.MaxChainLen - 1 {
		err = fmt.Errorf("wrap: %w", err)
	}

	span := &mocktracing.Span{}
	MapError(err, span)

	attributes := make(map[attribute.Key]attribute.Value, len(span.Attributes))
	var chainTypes []string
	for _, attr := range span.Attributes {
		attributes[attr.Key] = attr.Value
		if attr.Key == fields.ErrChainTypes.Key {
			chainTypes = attr.Value.AsStringSlice()
		}
	}

	require.Len(t, chainTypes, errorchain.MaxChainLen)
	require.NotContains(t, chainTypes, "*agents.RemoteError")
	require.Equal(t,
		[]string{fields.CaseInsensitiveHash("*agents.RemoteError")},
		attributes[fields.ErrExtensionCauseTypes.Key].AsStringSlice())
}

func TestMapError_GRPCStatus(t *testing.T) {
	t.Parallel()

	serviceStatus, err := status.New(codes.Unavailable, "service unavailable").WithDetails(
		&azdext.ServiceErrorDetail{
			ErrorCode:   "deploy.AuthorizationFailed",
			StatusCode:  503,
			ServiceName: "management.azure.com",
		},
	)
	require.NoError(t, err)

	authStatus, err := status.New(codes.Unauthenticated, "login required").WithDetails(
		&errdetails.ErrorInfo{
			Domain: azdext.AuthErrorDomain,
			Reason: azdext.AuthErrorReasonLoginRequired,
		},
	)
	require.NoError(t, err)

	localStatus, err := status.New(codes.Unknown, "extension failed").WithDetails(
		azdext.WrapError(&azdext.LocalError{
			Code:     "invalid_project",
			Category: azdext.LocalErrorCategoryValidation,
		}),
	)
	require.NoError(t, err)

	toolStatus, err := status.New(codes.Unknown, "tool failed").WithDetails(
		azdext.WrapError(&azdext.ToolError{
			ToolName: "Docker",
			Kind:     azdext.ToolErrorKindFailed,
		}),
	)
	require.NoError(t, err)

	canceledStatus, err := status.New(codes.Canceled, "operation canceled").WithDetails(
		azdext.WrapError(&azdext.ServiceError{
			Message:     "service failed",
			ErrorCode:   "Conflict",
			StatusCode:  409,
			ServiceName: "management.azure.com",
		}),
	)
	require.NoError(t, err)

	deadlineStatus, err := status.New(codes.DeadlineExceeded, "operation timed out").WithDetails(
		azdext.WrapError(&azdext.ServiceError{
			Message:     "service failed",
			ErrorCode:   "Conflict",
			StatusCode:  409,
			ServiceName: "management.azure.com",
		}),
	)
	require.NoError(t, err)

	tests := []struct {
		name      string
		err       error
		wantCode  string
		wantAttrs []attribute.KeyValue
	}{
		{
			name:     "Unknown",
			err:      status.Error(codes.Unknown, "unknown"),
			wantCode: "internal.grpc.unknown",
			wantAttrs: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCode.Key).String("Unknown"),
			},
		},
		{
			name:     "InvalidArgument",
			err:      status.Error(codes.InvalidArgument, "invalid argument"),
			wantCode: "internal.grpc.invalidargument",
			wantAttrs: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCode.Key).String("InvalidArgument"),
			},
		},
		{
			name:     "NotFound",
			err:      status.Error(codes.NotFound, "not found"),
			wantCode: "internal.grpc.notfound",
			wantAttrs: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCode.Key).String("NotFound"),
			},
		},
		{
			name:     "Unavailable",
			err:      status.Error(codes.Unavailable, "unavailable"),
			wantCode: "internal.grpc.unavailable",
			wantAttrs: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCode.Key).String("Unavailable"),
			},
		},
		{
			name:     "Canceled",
			err:      status.Error(codes.Canceled, "canceled"),
			wantCode: "user.canceled",
		},
		{
			name:     "DeadlineExceeded",
			err:      status.Error(codes.DeadlineExceeded, "deadline exceeded"),
			wantCode: "internal.timeout",
		},
		{
			name:     "CanceledOverridesRelayedFailure",
			err:      canceledStatus.Err(),
			wantCode: "user.canceled",
		},
		{
			name:     "DeadlineOverridesRelayedFailure",
			err:      deadlineStatus.Err(),
			wantCode: "internal.timeout",
		},
		{
			name:     "Unauthenticated",
			err:      status.Error(codes.Unauthenticated, "unauthenticated"),
			wantCode: "auth.unauthenticated",
			wantAttrs: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("auth"),
			},
		},
		{
			name:     "AuthReason",
			err:      authStatus.Err(),
			wantCode: "auth.login_required",
			wantAttrs: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("auth"),
			},
		},
		{
			name:     "ServiceDetail",
			err:      serviceStatus.Err(),
			wantCode: "ext.service.deploy.authorizationfailed",
			wantAttrs: []attribute.KeyValue{
				fields.ErrorKey(fields.ServiceNameKey.Key).String("arm"),
				fields.ErrorKey(fields.ServiceHost.Key).String("management.azure.com"),
				fields.ErrorKey(fields.ServiceStatusCode.Key).Int(503),
				fields.ErrorKey(fields.ServiceErrorCode.Key).String("deploy.AuthorizationFailed"),
			},
		},
		{
			name:     "RelayedLocalDetail",
			err:      localStatus.Err(),
			wantCode: "ext.validation.invalid_project",
			wantAttrs: []attribute.KeyValue{
				fields.ErrorKey(fields.ErrCategory.Key).String("validation"),
				fields.ErrorKey(fields.ErrCode.Key).String("invalid_project"),
			},
		},
		{
			name:     "RelayedStableToolOrigin",
			err:      toolStatus.Err(),
			wantCode: "tool.other.failed",
			wantAttrs: []attribute.KeyValue{
				fields.ErrorKey(fields.ToolName.Key).String("other"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			span := &mocktracing.Span{}
			MapError(tt.err, span)

			require.Equal(t, tt.wantCode, span.Status.Description)
			gotAttrs := slices.DeleteFunc(slices.Clone(span.Attributes), func(a attribute.KeyValue) bool {
				return a.Key == fields.ErrChainTypes.Key
			})
			require.ElementsMatch(t, tt.wantAttrs, gotAttrs)
		})
	}
}

func TestMapError_StandardExecError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		err      error
		wantCode string
		wantTool string
	}{
		{
			name: "MissingExecutable",
			err: &osexec.Error{
				Name: filepath.Join("tools", "Docker.EXE"),
				Err:  osexec.ErrNotFound,
			},
			wantCode: "tool.docker.missing",
			wantTool: "docker",
		},
		{
			name: "StartFailure",
			err: fmt.Errorf("start process: %w", &osexec.Error{
				Name: filepath.Join("tools", "Docker.EXE"),
				Err:  errors.New("permission denied"),
			}),
			wantCode: "tool.docker.failed",
			wantTool: "docker",
		},
		{
			name: "InvalidToolName",
			err: &osexec.Error{
				Name: filepath.Join("tools", "Docker Tool.EXE"),
				Err:  osexec.ErrNotFound,
			},
			wantCode: "tool.other.missing",
			wantTool: "other",
		},
		{
			name:     "UnknownTool",
			err:      &osexec.Error{Err: errors.New("start failed")},
			wantCode: "tool.other.failed",
			wantTool: "other",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			span := &mocktracing.Span{}
			MapError(tt.err, span)

			require.Equal(t, tt.wantCode, span.Status.Description)
			require.Contains(t, span.Attributes, fields.ErrorKey(fields.ToolName.Key).String(tt.wantTool))
		})
	}
}

func TestMapError_ConversionError(t *testing.T) {
	t.Parallel()

	err := &mapper.ConversionError{
		SrcType: reflect.TypeFor[string](),
		DstType: reflect.TypeFor[int](),
		Err:     errors.New("conversion failed"),
	}
	span := &mocktracing.Span{}

	MapError(err, span)

	require.Equal(t, "internal.mapper_conversion", span.Status.Description)
	require.Contains(t, span.Attributes,
		fields.ErrorKey(fields.MapperSourceType.Key).String("string"))
	require.Contains(t, span.Attributes,
		fields.ErrorKey(fields.MapperDestinationType.Key).String("int"))
	require.NotContains(t, span.Attributes,
		fields.ErrorKey(fields.ErrType.Key).String("conversion failed"))
}

func TestMapError_MissingToolErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		toolNames []string
		wantCode  string
		wantTool  string
	}{
		{
			name:      "display name",
			toolNames: []string{"Terraform CLI"},
			wantCode:  "tool.terraform.missing",
			wantTool:  "terraform",
		},
		{
			name:      "punctuated display name",
			toolNames: []string{".NET CLI"},
			wantCode:  "tool.dotnet.missing",
			wantTool:  "dotnet",
		},
		{
			name:      "multiple display names",
			toolNames: []string{"Terraform CLI", "GitHub CLI"},
			wantCode:  "tool.multiple.missing",
			wantTool:  "terraform,gh",
		},
		{
			name:      "unknown display name",
			toolNames: []string{"Test Tool"},
			wantCode:  "tool.other.missing",
			wantTool:  "other",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			span := &mocktracing.Span{}
			MapError(&tools.MissingToolErrors{ToolNames: tt.toolNames}, span)

			require.Equal(t, tt.wantCode, span.Status.Description)
			require.Contains(t, span.Attributes,
				fields.ErrorKey(fields.ToolName.Key).String(tt.wantTool))
		})
	}
}

func Test_cmdAsName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		cmd  string
		want string
	}{
		{"WithNilCmd", "", ""},
		{"WithDot", ".", ""},
		{"WithFile", "TOOL", "tool"},
		{"WithFileAndExt", "tool.exe", "tool"},
		{"WithPath", "../tool.exe", "tool"},
		{"WithHiddenFile", ".TOOL", "tool"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, cmdAsName(tt.cmd))
		})
	}
}

func TestMapError_ToolError(t *testing.T) {
	t.Parallel()

	exitCode := 17
	tests := []struct {
		name       string
		err        *azdext.ToolError
		wantReason string
		wantTool   string
		wantCode   bool
	}{
		{
			name: "failed windows path",
			err: &azdext.ToolError{
				Message:  "docker failed",
				ToolName: `C:\Program Files\Docker\docker.exe`,
				Kind:     azdext.ToolErrorKindFailed,
				ExitCode: &exitCode,
			},
			wantReason: "tool.docker.failed",
			wantTool:   "docker",
			wantCode:   true,
		},
		{
			name: "missing posix path",
			err: &azdext.ToolError{
				Message:  "docker is not installed",
				ToolName: "/usr/local/bin/docker",
				Kind:     azdext.ToolErrorKindMissing,
			},
			wantReason: "tool.docker.missing",
			wantTool:   "docker",
		},
		{
			name: "invalid name",
			err: &azdext.ToolError{
				Message:  "tool failed",
				ToolName: "Docker Tool",
				Kind:     azdext.ToolErrorKindFailed,
			},
			wantReason: "tool.other.failed",
			wantTool:   "other",
		},
		{
			name: "oversized name",
			err: &azdext.ToolError{
				Message:  "tool failed",
				ToolName: strings.Repeat("a", maxTelemetryToolNameLength+1),
				Kind:     azdext.ToolErrorKindMissing,
			},
			wantReason: "tool.other.missing",
			wantTool:   "other",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			span := &mocktracing.Span{}
			MapError(tt.err, span)

			require.Equal(t, tt.wantReason, span.Status.Description)
			attributes := make(map[attribute.Key]attribute.Value, len(span.Attributes))
			for _, attr := range span.Attributes {
				attributes[attr.Key] = attr.Value
			}
			require.Equal(t, attribute.StringValue(tt.wantTool),
				attributes[fields.ErrorKey(fields.ToolName.Key)])
			if tt.wantCode {
				require.Equal(t, attribute.IntValue(17), attributes[fields.ErrorKey(fields.ToolExitCode.Key)])
			} else {
				require.NotContains(t, attributes, fields.ErrorKey(fields.ToolExitCode.Key))
			}
		})
	}
}

func Test_normalizeCodeSegment(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		value    string
		fallback string
		want     string
	}{
		{"Empty", "", "fallback", "fallback"},
		{"Whitespace", "   ", "fallback", "fallback"},
		{"Simple", "invalid_config", "fallback", "invalid_config"},
		{"MixedCase", "RateLimitExceeded", "fallback", "ratelimitexceeded"},
		{"Hyphens", "Invalid-Config", "fallback", "invalid_config"},
		{"DotSeparated", "create_agent.NotFound", "fallback", "create_agent.notfound"},
		{"SpecialChars", "err@code!here", "fallback", "err_code_here"},
		{"OnlySpecialChars", "@#$", "fallback", "fallback"},
		{"HyphensAndDots", "my-service.rate-limit", "fallback", "my_service.rate_limit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, normalizeCodeSegment(tt.value, tt.fallback))
		})
	}
}

// Test_errorType and Test_ClassifySuggestionType_MatchesMapError were
// removed when their targets (`errorType`, `classifySuggestionType`)
// were collapsed into a shared `classify` ladder. The leaf-walk
// behavior is exercised in `internal/tracing/errchain` tests.

func mustMarshalJson(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func Test_isNetworkError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "NilError",
			err:  nil,
			want: false,
		},
		{
			name: "PlainError",
			err:  errors.New("something broke"),
			want: false,
		},
		{
			name: "DNSError",
			err:  &net.DNSError{Err: "no such host", Name: "example.com"},
			want: true,
		},
		{
			name: "WrappedDNSError",
			err:  fmt.Errorf("request failed: %w", &net.DNSError{Err: "no such host", Name: "example.com"}),
			want: true,
		},
		{
			name: "EOF",
			err:  io.EOF,
			want: true,
		},
		{
			name: "UnexpectedEOF",
			err:  io.ErrUnexpectedEOF,
			want: true,
		},
		{
			name: "WrappedEOF",
			err:  fmt.Errorf("reading response: %w", io.EOF),
			want: true,
		},
		{
			name: "ContextCanceled",
			err:  context.Canceled,
			want: false,
		},
		{
			name: "NetOpError",
			err:  &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
			want: true,
		},
		{
			name: "TLSRecordHeaderError",
			err:  &tls.RecordHeaderError{Msg: "bad record"},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isNetworkError(tt.err))
		})
	}
}

// Test_PackageLevelErrorsMapped scans the azd codebase for package-level error variables
// (var Err* = errors.New/fmt.Errorf) and verifies that each is either mapped in MapError (errors.go)
// or explicitly excluded.
//
// This prevents new error variables from silently falling through to the unhelpful
// "internal.errors_errorString" default in telemetry.
//
// If this test fails, you need to either:
// 1. Add an errors.Is() check for your error variable in MapError (errors.go), OR
// 2. Add it to the excludedErrors list below with a comment explaining why.
func Test_PackageLevelErrorsMapped(t *testing.T) {
	t.Parallel()
	// Package-level error variables that are intentionally NOT mapped in MapError, with reasons:
	//nolint:gosec // G101: map variable name, not credentials
	excludedErrors := map[string]string{
		// Internal-only errors that never propagate to command-level
		"ErrDuplicateRegistration": "internal/mapper: programming error, not a runtime user error",
		"ErrInvalidRegistration":   "internal/mapper: programming error, not a runtime user error",
		"ErrNodeNotFound":          "pkg/yamlnode: internal YAML traversal error, always caught before command level",
		"ErrNodeWrongKind":         "pkg/yamlnode: internal YAML traversal error, always caught before command level",
		"ErrPropertyNotFound":      "pkg/tools/maven: internal property lookup, always caught before command level",
		"ErrResolveInstance":       "pkg/ioc: dependency injection error, caught during container resolution",
		"ErrInvalidEvent":          "pkg/ext: lifecycle event error, caught in event dispatcher",
		"ErrScriptTypeUnknown":     "pkg/ext: hook script validation, caught before command level",
		"ErrRunRequired":           "pkg/ext: hook configuration validation, caught before command level",
		"ErrUnsupportedScriptType": "pkg/ext: hook script validation, caught before command level",

		// Errors that are always caught/handled before reaching MapError
		"ErrArchivedTemplateDeclined":          "caught in cmd/init.go and converted to a successful cancellation result",
		"ErrRestartRequired":                   "caught in cmd/update.go and converted to a successful update result",
		"ErrEnsureEnvPreReqBicepCompileFailed": "caught in cmd/env.go and cmd/up.go before reaching telemetry",
		"ErrAzdOperationsNotEnabled":           "caught in pkg/project/dotnet_importer.go before reaching telemetry",
		"ErrDeployPreviewNotSupported":         "caught in internal/cmd/deploy.go and reported as a skipped service",
		"ErrAzCliSecretNotFound":               "caught in pkg/cmdsubst before reaching telemetry",
		"ErrNoSuchRemote":                      "caught in pkg/pipeline/pipeline_manager.go before reaching telemetry",
		"ErrRemoteHostIsNotGitHub":             "caught in pkg/pipeline and pkg/github before reaching telemetry",
		"ErrSSHNotSupported":                   "only defined, referenced via ErrRemoteHostIsNotAzDo flow",
		"ErrDeploymentNotFound":                "caught in provisioning/deployment callers before reaching telemetry",
		"ErrProvisionValidationCanceled": "translated to internal.ErrAbortedByUser by wrapProvisionError " +
			"before reaching telemetry",
		"ErrProvisionValidationFailed": "translated to internal.ErrValidationFailed by wrapProvisionError " +
			"before reaching telemetry",
		"ErrDeploymentsNotFound":         "caught in infra callers before reaching telemetry",
		"ErrDeploymentResourcesNotFound": "caught in infra callers before reaching telemetry",
		"ErrContainerNotFound":           "caught in storage blob callers before reaching telemetry",
		"ErrPlatformNotSupported":        "caught in platform config resolver before reaching telemetry",
		"ErrPlatformConfigNotFound":      "caught in platform config resolver before reaching telemetry",
		"ErrNoDefaultService":            "caught in project manager callers before reaching telemetry",
		"ErrSourceNotFound":              "caught in template source manager before reaching telemetry",
		"ErrSourceExists":                "caught in template source manager before reaching telemetry",
		"ErrSourceTypeInvalid":           "caught in template source manager before reaching telemetry",
		"ErrRepositoryNameInUse":         "caught in pipeline config flow before reaching telemetry",
		"ErrResourceNotFound":            "caught in kubectl callers before reaching telemetry",
		"ErrResourceNotReady":            "caught in kubectl callers before reaching telemetry",

		// Duplicate definitions (same error variable defined in multiple packages)
		"ErrDebuggerAborted": "defined in both cmd/middleware and pkg/azdext, handled at debug middleware level",

		// Agent consent errors that map to user-initiated cancellation
		"ErrSamplingDenied":       "agent consent: similar to user.canceled, low frequency",
		"ErrElicitationDenied":    "agent consent: similar to user.canceled, low frequency",
		"ErrToolExecutionSkipped": "agent consent: user chose to skip tool, agent continues with other tools",

		// UX cancellation that is always joined with context.Canceled (already mapped as user.canceled)
		"ErrCancelled": "pkg/ux: always errors.Join'd with ctx.Err(), caught by context.Canceled check",

		// Environment management errors surfaced as user-facing messages with suggestions
		"ErrExists":                     "environment: user-facing with suggestion, wrapped before reaching telemetry",
		"ErrNameNotSpecified":           "environment: user-facing with suggestion, wrapped before reaching telemetry",
		"ErrDefaultEnvironmentNotFound": "environment: user-facing with suggestion, wrapped before reaching telemetry",

		// Storage/auth errors caught in data store callers
		"ErrAccessDenied":     "storage blob: caught in environment data store callers before reaching telemetry",
		"ErrInvalidContainer": "storage blob: caught in environment data store callers before reaching telemetry",

		// AI model/quota errors caught in extension callers
		"ErrQuotaLocationRequired": "pkg/ai: caught in AI extension callers before reaching telemetry",
		"ErrModelNotFound":         "pkg/ai: caught in AI extension callers before reaching telemetry",
		"ErrNoDeploymentMatch":     "pkg/ai: caught in AI extension callers before reaching telemetry",

		// Auth errors that could propagate but are rare edge cases
		"ErrAzCliNotLoggedIn":         "pkg/azapi: az CLI auth delegation, wrapped by auth.Manager",
		"ErrAzCliRefreshTokenExpired": "pkg/azapi: az CLI auth delegation, wrapped by auth.Manager",

		// Pipeline/CI errors handled in pipeline config flow
		"ErrAuthNotSupported": "pkg/pipeline: caught in pipeline config flow before reaching telemetry",

		// Resource selection errors surfaced as user-facing prompts
		"ErrNoResourcesFound":   "pkg/prompt: interactive prompt error, caught in command callers",
		"ErrNoResourceSelected": "pkg/prompt: interactive prompt error, caught in command callers",

		// Subscription filter errors surfaced as user-facing messages in sub-filter commands
		"ErrNoSubscriptionsFound": "internal: no subscriptions available, caught in command action",
		"ErrNoTenantsFound":       "internal: no tenants available, caught in command action",
		"ErrNoFilterExists":       "internal: no filter to remove, caught in command action",

		// Template errors caught in init flow
		"ErrTemplateNotFound": "pkg/templates: caught in init/template callers before reaching telemetry",

		// GitHub CLI errors caught in pipeline config
		"ErrGitHubCliNotLoggedIn": "pkg/tools/github: caught in pipeline config flow before reaching telemetry",
		"ErrUserNotAuthorized":    "pkg/tools/github: caught in pipeline config flow before reaching telemetry",

		// Extension management errors caught in extension callers
		"ErrExtensionNotFound":          "pkg/extensions: caught in extension manager callers",
		"ErrInstalledExtensionNotFound": "pkg/extensions: caught in extension manager callers",
		"ErrRegistryExtensionNotFound":  "pkg/extensions: caught in extension manager callers",

		// Extension SDK errors used by extensions, never reach host MapError
		"ErrProjectNotFound": "pkg/azdext: extension SDK helper, used by extensions not the host",

		// gRPC broker errors caught at broker/stream level
		"ErrResourceExhausted": "pkg/grpcbroker: gRPC message size error, caught in broker send/recv handlers",
	}

	// Find the azd root directory (two levels up from internal/cmd)
	azdRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	// Read errors.go to get the list of error variable references
	errorsGoPath := filepath.Join(azdRoot, "internal", "cmd", "errors.go")
	errorsGoContent, err := os.ReadFile(errorsGoPath)
	require.NoError(t, err)
	errorsGoStr := string(errorsGoContent)

	var unmapped []string

	// Walk the source tree and parse each Go file using go/ast to find
	// package-level var declarations (including var blocks) of the form:
	//   var ErrX = errors.New(...)
	//   var ErrX = fmt.Errorf(...)
	err = filepath.Walk(azdRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if info.IsDir() {
			base := filepath.Base(path)
			if base == "vendor" || base == "extensions" || base == ".git" {
				return filepath.SkipDir
			}
			return nil
		}

		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		fset := token.NewFileSet()
		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return nil // skip unparseable files
		}

		for _, decl := range file.Decls {
			genDecl, ok := decl.(*ast.GenDecl)
			if !ok || genDecl.Tok != token.VAR {
				continue
			}

			for _, spec := range genDecl.Specs {
				valueSpec, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}

				for i, name := range valueSpec.Names {
					if !strings.HasPrefix(name.Name, "Err") {
						continue
					}

					if i >= len(valueSpec.Values) {
						continue
					}

					// Check if the value is errors.New(...) or fmt.Errorf(...)
					callExpr, ok := valueSpec.Values[i].(*ast.CallExpr)
					if !ok {
						continue
					}

					if !isErrorConstructorCall(callExpr) {
						continue
					}

					errVarName := name.Name

					if _, ok := excludedErrors[errVarName]; ok {
						continue
					}

					if !strings.Contains(errorsGoStr, errVarName) {
						relPath, _ := filepath.Rel(azdRoot, path)
						unmapped = append(unmapped, fmt.Sprintf("  %s (defined in %s)", errVarName, relPath))
					}
				}
			}
		}

		return nil
	})
	require.NoError(t, err)

	if len(unmapped) > 0 {
		t.Errorf(
			"Found %d package-level error variable(s) not mapped in MapError (internal/cmd/errors.go).\n"+
				"Each error variable should have an errors.Is() check in MapError for meaningful telemetry,\n"+
				"or be added to excludedErrors in this test with a reason.\n\n"+
				"Unmapped errors:\n%s",
			len(unmapped),
			strings.Join(unmapped, "\n"),
		)
	}
}

// isErrorConstructorCall checks if a call expression is errors.New(...) or fmt.Errorf(...).
func isErrorConstructorCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}

	ident, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}

	return (ident.Name == "errors" && sel.Sel.Name == "New") ||
		(ident.Name == "fmt" && sel.Sel.Name == "Errorf")
}

// Test_RunMethodsNoBareErrors checks inline error returns from action and middleware Run methods.
// It reads source instead of executing commands so it can catch errors on paths that tests don't
// exercise. It does not resolve variables or verify the wrapped error's telemetry classification.
func Test_RunMethodsNoBareErrors(t *testing.T) {
	t.Parallel()
	azdRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	// knownBareErrors tracks pre-existing bare error violations in Run() methods.
	// This list should be EMPTY — all bare errors should use typed sentinels.
	// If a new bare error must be temporarily added, it requires justification.
	knownBareErrors := map[string]bool{}

	var violations []string
	var knownFound int

	err = filepath.Walk(azdRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if info.IsDir() {
			base := filepath.Base(path)
			if base == "vendor" || base == "extensions" || base == ".git" || base == "test" {
				return filepath.SkipDir
			}
			return nil
		}

		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		fset := token.NewFileSet()
		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return nil
		}

		for _, decl := range file.Decls {
			funcDecl, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}

			if !isActionRunMethod(funcDecl) {
				continue
			}

			relPath, _ := filepath.Rel(azdRoot, path)
			receiverName := getReceiverTypeName(funcDecl)

			// Walk the function body looking for return statements with bare errors
			ast.Inspect(funcDecl.Body, func(n ast.Node) bool {
				retStmt, ok := n.(*ast.ReturnStmt)
				if !ok || len(retStmt.Results) < 2 {
					return true
				}

				// The error is the last return value
				errExpr := retStmt.Results[len(retStmt.Results)-1]

				// Check for direct errors.New(...) or fmt.Errorf() without %w
				if call, ok := errExpr.(*ast.CallExpr); ok {
					if isBareErrorCall(call) {
						pos := fset.Position(retStmt.Pos())
						key := fmt.Sprintf("%s:%d", relPath, pos.Line)
						if knownBareErrors[key] {
							knownFound++
						} else {
							violations = append(violations, fmt.Sprintf(
								"  %s %s.Run() — bare %s (use a typed sentinel with %%w)",
								key, receiverName, callName(call)))
						}
					}
				}

				// Check for &ErrorWithSuggestion{Err: errors.New(...)} or similar
				// where the inner Err field is a bare error
				if unary, ok := errExpr.(*ast.UnaryExpr); ok {
					if comp, ok := unary.X.(*ast.CompositeLit); ok {
						checkCompositeLitForBareErr(
							fset, comp, relPath, receiverName, knownBareErrors, &knownFound, &violations)
					}
				}

				return true
			})
		}

		return nil
	})
	require.NoError(t, err)

	if len(violations) > 0 {
		t.Errorf(
			"Found %d NEW bare error(s) in action Run() methods that would produce opaque telemetry.\n"+
				"For inline fmt.Errorf calls, this source check expects %%w in a single string literal.\n"+
				"It does not evaluate concatenation or named format strings.\n"+
				"Expected: fmt.Errorf(\"loading project: %%w\", err)\n"+
				"For a longer message, pass the extra text as an argument instead of concatenating the format:\n\n"+
				"    return nil, &internal.ErrorWithSuggestion{\n"+
				"        Err: fmt.Errorf(\n"+
				"            \"%%w: %%s\",\n"+
				"            internal.ErrInteractiveRequired,\n"+
				"            \"This command can't run with prompts disabled.\",\n"+
				"        ),\n"+
				"        Suggestion: \"Run the command in an interactive terminal.\",\n"+
				"    }\n\n"+
				"Violations:\n%s",
			len(violations),
			strings.Join(violations, "\n"),
		)
	}

	// Verify allowlist isn't stale — if a known error was fixed, remove it from the list
	if knownFound != len(knownBareErrors) {
		t.Errorf(
			"knownBareErrors allowlist has %d entries but only %d were found.\n"+
				"Remove fixed entries from the allowlist to keep it accurate.",
			len(knownBareErrors), knownFound)
	}
}

// isActionRunMethod checks if a function declaration is a method named "Run" that returns
// (*actions.ActionResult, error) — the signature of azd action entry points.
func isActionRunMethod(fn *ast.FuncDecl) bool {
	if fn.Name.Name != "Run" {
		return false
	}
	// Must be a method (have a receiver)
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return false
	}
	// Must have parameters (ctx context.Context)
	if fn.Type.Params == nil || len(fn.Type.Params.List) == 0 {
		return false
	}
	// Must return two values where the second is error
	if fn.Type.Results == nil || len(fn.Type.Results.List) != 2 {
		return false
	}

	// Check first return type contains "ActionResult" (pointer to it)
	firstResult := fn.Type.Results.List[0]
	if star, ok := firstResult.Type.(*ast.StarExpr); ok {
		if sel, ok := star.X.(*ast.SelectorExpr); ok {
			if sel.Sel.Name != "ActionResult" {
				return false
			}
		} else {
			return false
		}
	} else {
		return false
	}

	// Check second return type is "error"
	secondResult := fn.Type.Results.List[1]
	if ident, ok := secondResult.Type.(*ast.Ident); ok {
		if ident.Name != "error" {
			return false
		}
	} else {
		return false
	}

	return true
}

// getReceiverTypeName extracts the receiver type name from a method declaration.
func getReceiverTypeName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return "<unknown>"
	}
	switch t := fn.Recv.List[0].Type.(type) {
	case *ast.StarExpr:
		if ident, ok := t.X.(*ast.Ident); ok {
			return ident.Name
		}
	case *ast.Ident:
		return t.Name
	}
	return "<unknown>"
}

// isBareErrorCall checks if a call expression is errors.New(...) or fmt.Errorf(...) without %w.
func isBareErrorCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}

	// errors.New(...) is always bare
	if ident.Name == "errors" && sel.Sel.Name == "New" {
		return true
	}

	// fmt.Errorf(...) is bare only if format string has no %w
	if ident.Name == "fmt" && sel.Sel.Name == "Errorf" {
		return !fmtErrorfHasWrap(call)
	}

	return false
}

// fmtErrorfHasWrap reports whether a fmt.Errorf call has %w in a single literal format string.
func fmtErrorfHasWrap(call *ast.CallExpr) bool {
	if len(call.Args) == 0 {
		return false
	}

	lit, ok := call.Args[0].(*ast.BasicLit)
	if !ok {
		return false
	}
	return strings.Contains(lit.Value, "%w")
}

// callName returns a human-readable name for a call expression (e.g. "errors.New" or "fmt.Errorf").
func callName(call *ast.CallExpr) string {
	if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
		if ident, ok := sel.X.(*ast.Ident); ok {
			return ident.Name + "." + sel.Sel.Name
		}
	}
	return "<call>"
}

// checkCompositeLitForBareErr checks if a composite literal (e.g., ErrorWithSuggestion{})
// has an Err field set to a bare error.
func checkCompositeLitForBareErr(
	fset *token.FileSet,
	comp *ast.CompositeLit,
	relPath, receiverName string,
	knownBareErrors map[string]bool,
	knownFound *int,
	violations *[]string,
) {
	for _, elt := range comp.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		keyIdent, ok := kv.Key.(*ast.Ident)
		if !ok || keyIdent.Name != "Err" {
			continue
		}
		if call, ok := kv.Value.(*ast.CallExpr); ok {
			if isBareErrorCall(call) {
				pos := fset.Position(comp.Pos())
				key := fmt.Sprintf("%s:%d", relPath, pos.Line)
				if knownBareErrors[key] {
					(*knownFound)++
				} else {
					*violations = append(*violations, fmt.Sprintf(
						"  %s %s.Run() — ErrorWithSuggestion wrapping bare %s (use a typed sentinel with %%w)",
						key, receiverName, callName(call)))
				}
			}
		}
	}
}
