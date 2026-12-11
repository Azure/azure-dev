// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package azdext

import (
	"context"
	"errors"
	"fmt"

	surveyterm "github.com/AlecAivazis/survey/v2/terminal"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	v1beta "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
	"github.com/azure/azure-dev/cli/azd/pkg/errorchain"
	"github.com/azure/azure-dev/cli/azd/pkg/errorhandler"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// ServiceError represents an HTTP/gRPC service error from an extension.
// It preserves structured error information for telemetry and error handling.
type ServiceError struct {
	// Message is the human-readable error message
	Message string
	// ErrorCode is the error code from the service (e.g., "Conflict", "NotFound")
	ErrorCode string
	// StatusCode is the HTTP status code (e.g., 409, 404, 500)
	StatusCode int
	// ServiceName is the service host/name for telemetry (e.g., "ai.azure.com")
	ServiceName string
	// Suggestion contains optional user-facing remediation guidance.
	Suggestion string
	// Links contains optional reference links rendered alongside the suggestion.
	Links []errorhandler.ErrorLink
}

// LocalError represents non-service extension errors, such as validation/config failures.
type LocalError struct {
	// Message is the human-readable error message
	Message string
	// Code is an extension-defined machine-readable error code (lowercase snake_case, e.g. "missing_subscription_id").
	// It appears in telemetry as the last segment of ext.<category>.<code>.
	Code string
	// Category classifies the local error (for example: user, validation, dependency)
	Category LocalErrorCategory
	// CauseTypes contains extension-provided diagnostic labels from an
	// unexpected fallback chain. The host normalizes and hashes them for
	// telemetry; they do not change classification.
	CauseTypes []string
	// Suggestion contains optional user-facing remediation guidance.
	Suggestion string
	// Links contains optional reference links rendered alongside the suggestion.
	Links []errorhandler.ErrorLink
}

// ToolErrorKind identifies how a local external tool operation failed.
type ToolErrorKind string

const (
	// ToolErrorKindMissing indicates that the required tool was not found.
	ToolErrorKindMissing ToolErrorKind = "missing"
	// ToolErrorKindFailed indicates that the tool was found but the operation failed.
	ToolErrorKindFailed ToolErrorKind = "failed"
)

// ToolError represents a local external tool failure with safe structured metadata.
type ToolError struct {
	// Message is the human-readable error message.
	Message string
	// Err is the original local error when this value wraps one.
	Err error
	// ToolName is the normalized tool name (for example, "docker").
	ToolName string
	// Kind identifies whether the tool was missing or failed after starting.
	Kind ToolErrorKind
	// ExitCode is the process exit code when the tool ran and failed.
	ExitCode *int
	// Suggestion contains optional user-facing remediation guidance.
	Suggestion string
	// Links contains optional reference links rendered alongside the suggestion.
	Links []errorhandler.ErrorLink
}

// Error implements the error interface.
func (e *LocalError) Error() string {
	return e.Message
}

// Unwrap returns the canonical local cause when one is available.
func (e *LocalError) Unwrap() error {
	if e == nil {
		return nil
	}

	return canonicalLocalErrorCause(NormalizeLocalErrorCategory(e.Category), e.Code)
}

// Error implements the error interface.
func (e *ServiceError) Error() string {
	return e.Message
}

// Error implements the error interface.
func (e *ToolError) Error() string {
	return e.Message
}

// Unwrap returns the original local error when one is available.
func (e *ToolError) Unwrap() error {
	if e == nil {
		return nil
	}

	return e.Err
}

// WrapError converts a Go error into an ExtensionError proto for transmission to the azd host.
// It is called from extension processes (via [ReportError] and envelope SetError methods)
// to serialize errors before sending them over gRPC.
//
// The function applies detection in priority order:
//  1. Cancellation and deadline errors
//  2. [ServiceError] / [LocalError] / [ToolError] — already structured by extension code
//  3. [azcore.ResponseError] — Azure SDK HTTP errors
//  4. gRPC status — host-originated errors carrying ActionableErrorDetail and/or auth ErrorInfo
//  5. Fallback — unclassified error with original message
//
// The counterpart [UnwrapError] is called from the azd host to deserialize
// the proto back into typed Go errors for telemetry classification.
func WrapError(err error) *ExtensionError {
	if err == nil {
		return nil
	}

	extErr := &ExtensionError{
		Message: err.Error(),
		Origin:  ErrorOrigin_ERROR_ORIGIN_UNSPECIFIED,
	}

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		if extLocalErr, ok := errors.AsType[*LocalError](err); ok &&
			errors.Is(extLocalErr, context.DeadlineExceeded) {
			populateExtensionErrorFromLocal(extErr, extLocalErr)
			return extErr
		}

		extErr.Origin = ErrorOrigin_ERROR_ORIGIN_LOCAL
		extErr.Source = &ExtensionError_LocalError{
			LocalError: &LocalErrorDetail{
				Code:     "deadline_exceeded",
				Category: string(LocalErrorCategoryInternal),
			},
		}
		return extErr
	case errors.Is(err, context.Canceled), errors.Is(err, surveyterm.InterruptErr):
		if extLocalErr, ok := errors.AsType[*LocalError](err); ok &&
			errors.Is(extLocalErr, context.Canceled) {
			populateExtensionErrorFromLocal(extErr, extLocalErr)
			return extErr
		}

		extErr.Origin = ErrorOrigin_ERROR_ORIGIN_LOCAL
		extErr.Source = &ExtensionError_LocalError{
			LocalError: &LocalErrorDetail{
				Code:     "canceled",
				Category: string(LocalErrorCategoryUser),
			},
		}
		return extErr
	}

	// Check for extension error types (already structured)
	if extServiceErr, ok := errors.AsType[*ServiceError](err); ok {
		extErr.Message = extServiceErr.Message
		extErr.Suggestion = extServiceErr.Suggestion
		extErr.Links = WrapErrorLinks(extServiceErr.Links)
		extErr.Origin = ErrorOrigin_ERROR_ORIGIN_SERVICE
		extErr.Source = &ExtensionError_ServiceError{
			ServiceError: &ServiceErrorDetail{
				ErrorCode: extServiceErr.ErrorCode,
				//nolint:gosec // G115: HTTP status codes are well within int32 range
				StatusCode:  int32(extServiceErr.StatusCode),
				ServiceName: extServiceErr.ServiceName,
			},
		}
		return extErr
	}

	if extLocalErr, ok := errors.AsType[*LocalError](err); ok {
		populateExtensionErrorFromLocal(extErr, extLocalErr)
		return extErr
	}

	if extToolErr, ok := errors.AsType[*ToolError](err); ok {
		extErr.Message = extToolErr.Message
		extErr.Suggestion = extToolErr.Suggestion
		extErr.Links = WrapErrorLinks(extToolErr.Links)
		extErr.Origin = ErrorOrigin_ERROR_ORIGIN_TOOL
		return extErr
	}

	// Try to detect Azure SDK errors
	if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok {
		extErr.Origin = ErrorOrigin_ERROR_ORIGIN_SERVICE
		serviceName := ""
		if respErr.RawResponse != nil && respErr.RawResponse.Request != nil {
			serviceName = respErr.RawResponse.Request.Host
		}
		extErr.Source = &ExtensionError_ServiceError{
			ServiceError: &ServiceErrorDetail{
				ErrorCode: respErr.ErrorCode,
				//nolint:gosec // G115: HTTP status codes are well within int32 range
				StatusCode:  int32(respErr.StatusCode),
				ServiceName: serviceName,
			},
		}
		return extErr
	}

	if st, ok := GRPCStatusFromError(err); ok {
		populateExtensionErrorFromStatus(extErr, st)
	}

	return extErr
}

func populateExtensionErrorFromLocal(extErr *ExtensionError, localErr *LocalError) {
	normalizedCategory := NormalizeLocalErrorCategory(localErr.Category)
	extErr.Message = localErr.Message
	extErr.Suggestion = localErr.Suggestion
	extErr.Links = WrapErrorLinks(localErr.Links)
	extErr.Origin = ErrorOrigin_ERROR_ORIGIN_LOCAL
	extErr.Source = &ExtensionError_LocalError{
		LocalError: &LocalErrorDetail{
			Code:     localErr.Code,
			Category: string(normalizedCategory),
		},
	}
}

// populateExtensionErrorFromStatus shapes extErr from a host-originated gRPC status.
// It computes (message, suggestion, links, origin, source) in a single pass without
// the string-equality fallbacks that earlier versions used.
func populateExtensionErrorFromStatus(extErr *ExtensionError, st *status.Status) {
	actionable := ActionableErrorDetailFromStatus(st)
	relayed := ExtensionErrorFromStatus(st)
	serviceDetail := ServiceErrorDetailFromStatus(st)
	isAuth := st.Code() == codes.Unauthenticated
	isCanceled := st.Code() == codes.Canceled
	isDeadlineExceeded := st.Code() == codes.DeadlineExceeded

	if isCanceled || isDeadlineExceeded {
		extErr.Message = st.Message()
		if actionable != nil {
			extErr.Suggestion = actionable.GetSuggestion()
			extErr.Links = actionable.GetLinks()
		}

		code := "canceled"
		category := LocalErrorCategoryUser
		if isDeadlineExceeded {
			code = "deadline_exceeded"
			category = LocalErrorCategoryInternal
		}

		extErr.Origin = ErrorOrigin_ERROR_ORIGIN_LOCAL
		extErr.Source = &ExtensionError_LocalError{
			LocalError: &LocalErrorDetail{
				Code:     code,
				Category: string(category),
			},
		}
		return
	}

	if relayed != nil {
		relayedCopy := proto.Clone(relayed).(*ExtensionError)
		relayedCopy.Message = st.Message()
		if actionable != nil {
			if relayedCopy.GetSuggestion() == "" {
				relayedCopy.Suggestion = actionable.GetSuggestion()
			}
			if len(relayedCopy.GetLinks()) == 0 {
				relayedCopy.Links = actionable.GetLinks()
			}
		}
		extErr.Message = relayedCopy.Message
		extErr.Suggestion = relayedCopy.Suggestion
		extErr.Links = relayedCopy.Links
		extErr.Origin = relayedCopy.Origin
		extErr.Source = relayedCopy.Source
		return
	}

	if serviceDetail != nil {
		extErr.Message = st.Message()
		if actionable != nil {
			extErr.Suggestion = actionable.GetSuggestion()
			extErr.Links = actionable.GetLinks()
		}
		extErr.Origin = ErrorOrigin_ERROR_ORIGIN_SERVICE
		extErr.Source = &ExtensionError_ServiceError{
			ServiceError: proto.Clone(serviceDetail).(*ServiceErrorDetail),
		}
		return
	}

	if actionable == nil && !isAuth {
		// Plain gRPC error with no host metadata; leave extErr as-is so the caller
		// surfaces the original message via the unspecified origin path.
		return
	}

	// status.Message is the canonical user-facing payload for host errors.
	extErr.Message = st.Message()
	if actionable != nil {
		extErr.Suggestion = actionable.GetSuggestion()
		extErr.Links = actionable.GetLinks()
	}

	switch {
	case isAuth:
		// Auth safety net: classify as auth even when the extension didn't pre-classify.
		// Preserves the AAD-originated reason (or AUTH_* azd-local reason) via authLocalErrorCode.
		extErr.Origin = ErrorOrigin_ERROR_ORIGIN_LOCAL
		extErr.Source = &ExtensionError_LocalError{
			LocalError: &LocalErrorDetail{
				Code:     authLocalErrorCode(st),
				Category: string(LocalErrorCategoryAuth),
			},
		}
	default:
		// Non-auth host-originated actionable error.
		extErr.Origin = ErrorOrigin_ERROR_ORIGIN_LOCAL
		extErr.Source = &ExtensionError_LocalError{
			LocalError: &LocalErrorDetail{
				Category: string(LocalErrorCategoryLocal),
			},
		}
	}
}

// GRPCStatusFromError extracts a *status.Status from err's chain when one is present.
// Returns (nil, false) if err does not carry a gRPC status.
func GRPCStatusFromError(err error) (*status.Status, bool) {
	grpcErr, ok := errors.AsType[interface {
		error
		GRPCStatus() *status.Status
	}](err)
	if !ok {
		return nil, false
	}

	st := grpcErr.GRPCStatus()
	return st, st != nil
}

// ExtensionErrorFromStatus extracts a relayed extension error detail from a gRPC status.
func ExtensionErrorFromStatus(st *status.Status) *ExtensionError {
	if st == nil {
		return nil
	}

	for _, detail := range st.Details() {
		switch typed := detail.(type) {
		case *ExtensionError:
			return typed
		case *v1beta.ExtensionError:
			extensionErr := &ExtensionError{}
			if transcodeStatusDetail(typed, extensionErr) {
				return extensionErr
			}
		}
	}

	return nil
}

// ServiceErrorDetailFromStatus extracts a service error detail from a gRPC status.
func ServiceErrorDetailFromStatus(st *status.Status) *ServiceErrorDetail {
	if st == nil {
		return nil
	}

	for _, detail := range st.Details() {
		switch typed := detail.(type) {
		case *ServiceErrorDetail:
			return typed
		case *v1beta.ServiceErrorDetail:
			serviceErr := &ServiceErrorDetail{}
			if transcodeStatusDetail(typed, serviceErr) {
				return serviceErr
			}
		}
	}

	return nil
}

// ActionableErrorDetailFromError extracts host-originated actionable guidance from a gRPC status error.
func ActionableErrorDetailFromError(err error) *ActionableErrorDetail {
	st, ok := GRPCStatusFromError(err)
	if !ok {
		return nil
	}

	return ActionableErrorDetailFromStatus(st)
}

// ActionableErrorDetailFromStatus extracts host-originated actionable guidance from a gRPC status.
func ActionableErrorDetailFromStatus(st *status.Status) *ActionableErrorDetail {
	if st == nil {
		return nil
	}

	for _, detail := range st.Details() {
		switch typed := detail.(type) {
		case *ActionableErrorDetail:
			return typed
		case *v1beta.ActionableErrorDetail:
			actionable := &ActionableErrorDetail{}
			if transcodeStatusDetail(typed, actionable) {
				return actionable
			}
		}
	}

	return nil
}

func transcodeStatusDetail(source, destination proto.Message) bool {
	data, err := proto.Marshal(source)
	if err != nil {
		return false
	}
	return proto.Unmarshal(data, destination) == nil
}

func authLocalErrorCode(st *status.Status) string {
	switch AuthErrorReason(st) {
	case AuthErrorReasonNotLoggedIn:
		return "not_logged_in"
	case AuthErrorReasonLoginRequired:
		return "login_required"
	}

	// All other reasons (including AAD-originated codes like "AADSTS530084") collapse to a
	// generic "auth_failed" label. Extensions that need per-AAD-code granularity can read the
	// raw reason directly from the gRPC ErrorInfo via AuthErrorReason.
	return "auth_failed"
}

// decodeBetaExtensionError converts a beta wire error to a Go error.
// operation adds context only if the wire conversion fails.
func decodeBetaExtensionError(wire *v1beta.ExtensionError, operation string) error {
	if wire == nil {
		return nil
	}
	stable := &ExtensionError{}
	if err := transcodeServiceTargetMessage(wire, stable); err != nil {
		if operation == "" {
			return err
		}
		return fmt.Errorf("decoding %s error: %w", operation, err)
	}
	return UnwrapError(stable)
}

// UnwrapError converts an ExtensionError proto back to a typed Go error.
// It is called from the azd host (via [ExtensionService.ReportError] handler
// and envelope GetError methods) to deserialize errors received from extensions
// for telemetry classification and error handling.
// It returns the appropriate error type based on the origin field.
func UnwrapError(msg *ExtensionError) error {
	if msg == nil {
		return nil
	}

	links := UnwrapErrorLinks(msg.GetLinks())
	if previewErr := unwrapPreviewErrorDetails(msg, links); previewErr != nil {
		return previewErr
	}

	// Check for service error details
	if svcErr := msg.GetServiceError(); svcErr != nil {
		return &ServiceError{
			Message:     msg.GetMessage(),
			ErrorCode:   svcErr.GetErrorCode(),
			StatusCode:  int(svcErr.GetStatusCode()),
			ServiceName: svcErr.GetServiceName(),
			Suggestion:  msg.GetSuggestion(),
			Links:       links,
		}
	}

	if localErr := msg.GetLocalError(); localErr != nil {
		normalizedCategory := ParseLocalErrorCategory(localErr.GetCategory())

		return &LocalError{
			Message:    msg.GetMessage(),
			Code:       localErr.GetCode(),
			Category:   normalizedCategory,
			Suggestion: msg.GetSuggestion(),
			Links:      links,
		}
	}

	if msg.GetOrigin() == ErrorOrigin_ERROR_ORIGIN_LOCAL {
		return &LocalError{
			Message:    msg.GetMessage(),
			Category:   LocalErrorCategoryLocal,
			Suggestion: msg.GetSuggestion(),
			Links:      links,
		}
	}

	if msg.GetOrigin() == ErrorOrigin_ERROR_ORIGIN_SERVICE {
		return &ServiceError{
			Message:    msg.GetMessage(),
			Suggestion: msg.GetSuggestion(),
			Links:      links,
		}
	}

	if msg.GetOrigin() == ErrorOrigin_ERROR_ORIGIN_TOOL {
		return &ToolError{
			Message:    msg.GetMessage(),
			Kind:       ToolErrorKindFailed,
			Suggestion: msg.GetSuggestion(),
			Links:      links,
		}
	}

	return &LocalError{
		Message:    msg.GetMessage(),
		Category:   LocalErrorCategoryLocal,
		Suggestion: msg.GetSuggestion(),
		Links:      links,
	}
}

func unwrapPreviewErrorDetails(msg *ExtensionError, links []errorhandler.ErrorLink) error {
	wire, err := proto.Marshal(msg)
	if err != nil {
		return nil
	}

	preview := new(v1beta.ExtensionError)
	if err := proto.Unmarshal(wire, preview); err != nil {
		return nil
	}

	if localErr := preview.GetLocalError(); localErr != nil && len(localErr.GetCauseTypes()) > 0 {
		category := ParseLocalErrorCategory(localErr.GetCategory())
		return &LocalError{
			Message:    preview.GetMessage(),
			Code:       localErr.GetCode(),
			Category:   category,
			CauseTypes: errorchain.NormalizeCauseTypes(localErr.GetCauseTypes()),
			Suggestion: preview.GetSuggestion(),
			Links:      links,
		}
	}

	if toolErr := preview.GetToolError(); toolErr != nil {
		var exitCode *int
		if toolErr.ExitCode != nil {
			exitCode = new(int(toolErr.GetExitCode()))
		}
		kind := ToolErrorKindFailed
		if toolErr.GetFailureKind() == string(ToolErrorKindMissing) {
			kind = ToolErrorKindMissing
		}
		return &ToolError{
			Message:    preview.GetMessage(),
			ToolName:   toolErr.GetToolName(),
			Kind:       kind,
			ExitCode:   exitCode,
			Suggestion: preview.GetSuggestion(),
			Links:      links,
		}
	}

	return nil
}

func canonicalLocalErrorCause(category LocalErrorCategory, code string) error {
	switch {
	case category == LocalErrorCategoryUser && (code == "canceled" || code == "cancelled"):
		return context.Canceled
	case category == LocalErrorCategoryInternal && code == "deadline_exceeded":
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// WrapErrorLinks converts errorhandler.ErrorLink values into proto ErrorLink messages.
func WrapErrorLinks(links []errorhandler.ErrorLink) []*ErrorLink {
	if len(links) == 0 {
		return nil
	}

	protoLinks := make([]*ErrorLink, len(links))
	for i, link := range links {
		protoLinks[i] = &ErrorLink{
			Url:   link.URL,
			Title: link.Title,
		}
	}

	return protoLinks
}

// UnwrapErrorLinks converts proto ErrorLink messages back into errorhandler.ErrorLink values.
func UnwrapErrorLinks(links []*ErrorLink) []errorhandler.ErrorLink {
	if len(links) == 0 {
		return nil
	}

	unwrapped := make([]errorhandler.ErrorLink, len(links))
	for i, link := range links {
		if link == nil {
			continue
		}

		unwrapped[i] = errorhandler.ErrorLink{
			URL:   link.GetUrl(),
			Title: link.GetTitle(),
		}
	}

	return unwrapped
}
