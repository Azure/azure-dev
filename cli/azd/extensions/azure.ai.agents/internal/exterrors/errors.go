// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Package exterrors provides structured error helpers for the azure.ai.agents extension.
//
// Use plain Go errors until the current code can confidently choose a final
// category, code, and suggestion. At that point, create a structured error with
// one of the helpers in this package or with one of the Azure/gRPC conversion
// helpers.
//
// Once an error is structured, usually return it unchanged. Avoid wrapping a
// structured error with [fmt.Errorf] and %w for extra context: azd serializes the
// structured error's own message and metadata, not the outer wrapper text.
package exterrors

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ---------------------------------------------------------------------------
// Structured error factories
// ---------------------------------------------------------------------------

// Validation returns a validation [azdext.LocalError] for user-input or manifest errors.
func Validation(code, message, suggestion string) error {
	return &azdext.LocalError{
		Message:    message,
		Code:       code,
		Category:   azdext.LocalErrorCategoryValidation,
		Suggestion: suggestion,
	}
}

// Dependency returns a dependency [azdext.LocalError] for missing resources or services.
func Dependency(code, message, suggestion string) error {
	return &azdext.LocalError{
		Message:    message,
		Code:       code,
		Category:   azdext.LocalErrorCategoryDependency,
		Suggestion: suggestion,
	}
}

// Compatibility returns a compatibility [azdext.LocalError] for version/feature mismatches.
func Compatibility(code, message, suggestion string) error {
	return &azdext.LocalError{
		Message:    message,
		Code:       code,
		Category:   azdext.LocalErrorCategoryCompatibility,
		Suggestion: suggestion,
	}
}

// Auth returns an auth [azdext.LocalError] for authentication or authorization failures.
func Auth(code, message, suggestion string) error {
	return &azdext.LocalError{
		Message:    message,
		Code:       code,
		Category:   azdext.LocalErrorCategoryAuth,
		Suggestion: suggestion,
	}
}

// Configuration returns a local/configuration [azdext.LocalError].
func Configuration(code, message, suggestion string) error {
	return &azdext.LocalError{
		Message:    message,
		Code:       code,
		Category:   azdext.LocalErrorCategoryLocal,
		Suggestion: suggestion,
	}
}

// User returns a user-action [azdext.LocalError] (e.g. cancellation). No suggestion.
func User(code, message string) error {
	return &azdext.LocalError{
		Message:  message,
		Code:     code,
		Category: azdext.LocalErrorCategoryUser,
	}
}

// Internal returns an internal [azdext.LocalError] for unexpected extension failures. No suggestion.
func Internal(code, message string) error {
	return &azdext.LocalError{
		Message:  message,
		Code:     code,
		Category: azdext.LocalErrorCategoryInternal,
	}
}

// Service returns a structured service failure with operation-specific telemetry context.
func Service(operation, code, message, serviceName, suggestion string) *azdext.ServiceError {
	if code == "" {
		code = "failed"
	}
	return &azdext.ServiceError{
		Message:     message,
		ErrorCode:   fmt.Sprintf("%s.%s", operation, code),
		ServiceName: serviceName,
		Suggestion:  suggestion,
	}
}

// InternalFromError preserves an existing structured error or cancellation and otherwise
// classifies err as an internal failure with operation context.
func InternalFromError(err error, code, contextMessage string) error {
	if err == nil {
		return nil
	}

	if structured := structuredError(err); structured != nil {
		return structured
	}
	if IsCancellation(err) {
		return Cancelled(fmt.Sprintf("%s was cancelled", contextMessage))
	}
	return Internal(code, fmt.Sprintf("%s: %s", contextMessage, err))
}

// ValidationFromError preserves an existing structured error and classifies
// only plain errors as validation failures.
func ValidationFromError(err error, code, contextMessage, suggestion string) error {
	if err == nil {
		return nil
	}
	if structured := structuredError(err); structured != nil {
		return structured
	}
	return Validation(code, fmt.Sprintf("%s: %s", contextMessage, err), suggestion)
}

// DependencyFromError preserves an existing structured error and
// classifies only plain errors as dependency failures.
func DependencyFromError(
	err error,
	code, contextMessage, suggestion string,
) error {
	if err == nil {
		return nil
	}
	if structured := structuredError(err); structured != nil {
		return structured
	}
	return Dependency(
		code,
		fmt.Sprintf("%s: %s", contextMessage, SafeErrorMessage(err)),
		suggestion,
	)
}

// ---------------------------------------------------------------------------
// Azure / gRPC error converters
// ---------------------------------------------------------------------------

// ServiceFromAzure wraps an [azcore.ResponseError] into an [azdext.ServiceError] with operation context.
// It also classifies cancellations, timeouts, authentication/credential errors, post-2xx response
// read/parse failures, malformed request URLs, and client-side HTTP transport errors.
func ServiceFromAzure(err error, operation string) error {
	if err == nil {
		return nil
	}
	if structured := structuredError(err); structured != nil {
		return structured
	}
	if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok {
		serviceName := ""
		if respErr.RawResponse != nil && respErr.RawResponse.Request != nil {
			serviceName = respErr.RawResponse.Request.Host
			if serviceName == "" && respErr.RawResponse.Request.URL != nil {
				serviceName = respErr.RawResponse.Request.URL.Hostname()
			}
		}
		code := RedactText(respErr.ErrorCode)
		if code == "" {
			code = fmt.Sprintf("%d", respErr.StatusCode)
		}
		return &azdext.ServiceError{
			Message:     fmt.Sprintf("%s: %s", operation, safeResponseErrorMessage(respErr)),
			ErrorCode:   fmt.Sprintf("%s.%s", operation, code),
			StatusCode:  respErr.StatusCode,
			ServiceName: serviceName,
		}
	}
	if IsCancellation(err) {
		return Cancelled(fmt.Sprintf("%s was cancelled", operation))
	}
	if isDeadlineOrTimeout(err) {
		return &azdext.LocalError{
			Message:    fmt.Sprintf("%s: %s", operation, safeErrorMessage(err)),
			Code:       CodeDeadlineExceeded,
			Category:   azdext.LocalErrorCategoryInternal,
			Suggestion: timeoutErrorSuggestion(err),
		}
	}
	if authErr := classifyCredentialFailure(err); authErr != nil {
		return authErr
	}
	safeMsg := safeErrorMessage(err)
	if _, ok := errors.AsType[*ResponseReadError](err); ok {
		return Internal(operation+SuffixResponseRead, fmt.Sprintf("%s: %s", operation, safeMsg))
	}
	if _, ok := errors.AsType[*ResponseParseError](err); ok {
		return Internal(operation+SuffixResponseParse, fmt.Sprintf("%s: %s", operation, safeMsg))
	}
	if isInvalidRequestURLError(err) {
		return Validation(CodeInvalidParameter, operation+": invalid request URL", "check the configured endpoint URL")
	}
	if suggestion, ok := transportErrorSuggestion(err); ok {
		return Dependency(
			operation+SuffixTransport,
			fmt.Sprintf("%s: %s", operation, safeMsg),
			suggestion,
		)
	}
	return Internal(operation, fmt.Sprintf("%s: %s", operation, safeMsg))
}

func isDeadlineOrTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if st, ok := status.FromError(err); ok && st.Code() == codes.DeadlineExceeded {
		return true
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return true
	}
	return false
}

// classifyCredentialFailure detects Azure credential failures.
// Unexported azidentity errors are matched by credential prefix
// on unwrapped non-URL causes.
func classifyCredentialFailure(err error) error {
	if authErr, ok := errors.AsType[*azidentity.AuthenticationFailedError](err); ok {
		var msg string
		if authErr != nil && authErr.RawResponse != nil {
			msg = "authentication failed: " + safeHTTPResponseMessage(authErr.RawResponse, "", false)
		} else {
			msg = safeErrorMessage(err)
		}
		return Auth(CodeAuthFailed, msg, "run `azd auth login` to authenticate")
	}
	if _, ok := errors.AsType[*azidentity.AuthenticationRequiredError](err); ok {
		return Auth(CodeAuthFailed, safeErrorMessage(err), "run `azd auth login` to authenticate")
	}
	if isAuth, missingAzd := matchAzIdentityCredentialError(err); isAuth {
		if missingAzd {
			return Auth(
				CodeCredentialCreationFailed,
				safeErrorMessage(err),
				"check that `azd` is installed and on PATH",
			)
		}
		return Auth(CodeAuthFailed, safeErrorMessage(err), "run `azd auth login` to authenticate")
	}
	return nil
}

func matchAzIdentityCredentialError(err error) (bool, bool) {
	if err == nil {
		return false, false
	}
	if _, isURLErr := errors.AsType[*url.Error](err); !isURLErr {
		msg := err.Error()
		if hasCredentialPrefix(msg, "AzureDeveloperCLICredential") {
			return true, isMissingExecutableMessage(msg)
		}
		if hasCredentialPrefix(msg, "DefaultAzureCredential") {
			return true, hasMissingAzdInChain(msg)
		}
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, nested := range multi.Unwrap() {
			if isAuth, missingAzd := matchAzIdentityCredentialError(nested); isAuth {
				return true, missingAzd
			}
		}
		return false, false
	}
	return matchAzIdentityCredentialError(errors.Unwrap(err))
}

func hasCredentialPrefix(msg, credentialName string) bool {
	return strings.HasPrefix(msg, credentialName+":") ||
		strings.HasPrefix(msg, credentialName+".") ||
		strings.HasPrefix(msg, credentialName+" ")
}

func isMissingExecutableMessage(msg string) bool {
	return strings.Contains(msg, "executable not found on path") ||
		strings.Contains(msg, "executable file not found") ||
		strings.Contains(msg, "is not recognized")
}

func hasMissingAzdInChain(msg string) bool {
	sawChainedCred := false
	inAzdSection := false
	for line := range strings.SplitSeq(msg, "\n") {
		trimmed := strings.TrimLeft(line, " \t-*")
		if hasCredentialPrefix(trimmed, "AzureDeveloperCLICredential") {
			sawChainedCred = true
			inAzdSection = true
			if isMissingExecutableMessage(trimmed) {
				return true
			}
			continue
		}
		if !hasCredentialPrefix(trimmed, "DefaultAzureCredential") &&
			isChainedCredentialHeader(trimmed) {
			sawChainedCred = true
			inAzdSection = false
			continue
		}
		if inAzdSection && isMissingExecutableMessage(trimmed) {
			return true
		}
	}
	if sawChainedCred {
		return false
	}
	return isMissingExecutableMessage(msg)
}

func isChainedCredentialHeader(trimmed string) bool {
	idx := strings.IndexAny(trimmed, ":. ")
	if idx <= 0 {
		return false
	}
	return strings.HasSuffix(trimmed[:idx], "Credential")
}

func isInvalidRequestURLError(err error) bool {
	return matchInvalidRequestURLError(err, 0)
}

func matchInvalidRequestURLError(err error, depth int) bool {
	if err == nil || depth > 64 {
		return false
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok && urlErr.Op == "parse" {
		return true
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, nested := range multi.Unwrap() {
			if matchInvalidRequestURLError(nested, depth+1) {
				return true
			}
		}
		return false
	}
	if unwrapped := errors.Unwrap(err); unwrapped != nil {
		return matchInvalidRequestURLError(unwrapped, depth+1)
	}
	msg := err.Error()
	return msg == "no Host in request URL" ||
		strings.HasPrefix(msg, "unsupported protocol scheme ") ||
		msg == "authorized requests are not permitted for non-TLS protected (https) endpoints"
}

// IsPreSendTransportError reports whether err is a transport failure
// that provably occurred before HTTP request bytes were sent.
func IsPreSendTransportError(err error) bool {
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}
	if isPreSendTLSError(err) {
		return true
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok &&
		(opErr.Op == "dial" || opErr.Op == "proxyconnect") {
		return true
	}
	return false
}

func timeoutErrorSuggestion(err error) string {
	if suggestion, ok := transportErrorSuggestion(err); ok {
		return suggestion + " and retry"
	}
	return "check your network connection, VPN, Private Endpoint DNS, proxy, or firewall settings and retry"
}

func transportErrorSuggestion(err error) (string, bool) {
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "check your network connection, VPN, or Private Endpoint DNS settings", true
	}
	if isTLSTransportError(err) {
		return "check your TLS proxy, firewall, or certificate configuration", true
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return "check your network connection, proxy, or firewall settings", true
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && !netErr.Timeout() {
		return "check your network connection, proxy, or firewall settings", true
	}
	return "", false
}

func isPreSendTLSError(err error) bool {
	if rhe, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return isPreHandshakeRecordHeaderMessage(rhe.Msg)
	}
	if rhe, ok := errors.AsType[*tls.RecordHeaderError](err); ok && rhe != nil {
		return isPreHandshakeRecordHeaderMessage(rhe.Msg)
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.SystemRootsError](err); ok {
		return true
	}
	return false
}

func isTLSTransportError(err error) bool {
	if isPreSendTLSError(err) {
		return true
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return true
	}
	if rhe, ok := errors.AsType[*tls.RecordHeaderError](err); ok && rhe != nil {
		return true
	}
	return false
}

func isPreHandshakeRecordHeaderMessage(msg string) bool {
	return msg == "first record does not look like a TLS handshake" ||
		msg == "unsupported SSLv2 handshake received"
}

// FromHost converts an error returned by an azd host gRPC service. Service metadata
// transported in gRPC details is preserved and prefixed with the current operation.
func FromHost(err error, operation, contextMessage string) error {
	if err == nil {
		return nil
	}
	if structured := structuredError(err); structured != nil {
		return structured
	}
	if IsCancellation(err) {
		return Cancelled(fmt.Sprintf("%s was cancelled", contextMessage))
	}

	st, ok := azdext.GRPCStatusFromError(err)
	if !ok {
		return Internal(operation, fmt.Sprintf("%s: %s", contextMessage, err))
	}
	if st.Code() == codes.Unauthenticated {
		return authFromGrpcMessage(st.Message())
	}

	actionable := azdext.ActionableErrorDetailFromError(err)
	if relayedErr := relayedExtensionErrorFromStatus(st); relayedErr != nil {
		return applyActionableErrorDetail(azdext.UnwrapError(relayedErr), actionable)
	}
	if serviceDetail := serviceErrorDetailFromStatus(st); serviceDetail != nil {
		code := serviceDetail.GetErrorCode()
		if code == "" && serviceDetail.GetStatusCode() > 0 {
			code = strconv.Itoa(int(serviceDetail.GetStatusCode()))
		}

		serviceErr := Service(
			operation,
			code,
			fmt.Sprintf("%s: %s", contextMessage, st.Message()),
			serviceDetail.GetServiceName(),
			"",
		)
		serviceErr.StatusCode = int(serviceDetail.GetStatusCode())
		if actionable != nil {
			serviceErr.Suggestion = actionable.GetSuggestion()
			serviceErr.Links = azdext.UnwrapErrorLinks(actionable.GetLinks())
		}
		return serviceErr
	}
	if actionable != nil {
		return err
	}

	return Internal(operation, fmt.Sprintf("%s: %s", contextMessage, st.Message()))
}

// FromAiService wraps a gRPC error returned by an azd host AI service call
// into a structured [azdext.LocalError]. It detects auth errors ([codes.Unauthenticated])
// and classifies them as Auth errors. For other errors, it preserves the server's
// ErrorInfo reason code (from the azd.ai domain) when available,
// falling back to the provided code.
func FromAiService(err error, fallbackCode string) error {
	if err == nil {
		return nil
	}

	if IsCancellation(err) {
		return Cancelled(err.Error())
	}

	st, ok := status.FromError(err)
	if !ok {
		return Internal(fallbackCode, err.Error())
	}

	if st.Code() == codes.Unauthenticated {
		return authFromGrpcMessage(st.Message())
	}

	code := fallbackCode
	if reason := aiErrorReason(st); reason != "" {
		code = reason
	}

	return Internal(code, st.Message())
}

// FromPrompt wraps a gRPC error from an azd host Prompt call into a structured error.
// Auth errors ([codes.Unauthenticated]) are classified as Auth errors with a suggestion
// to re-authenticate. Other errors are returned with the provided context message.
func FromPrompt(err error, contextMsg string) error {
	if err == nil {
		return nil
	}

	if IsCancellation(err) {
		return Cancelled(contextMsg)
	}

	st, ok := status.FromError(err)
	if ok && st.Code() == codes.Unauthenticated {
		return authFromGrpcMessage(fmt.Sprintf("%s: %s", contextMsg, st.Message()))
	}

	return fmt.Errorf("%s: %w", contextMsg, err)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// authFromGrpcMessage creates a structured Auth error from a gRPC Unauthenticated message.
// It classifies the error as not_logged_in, login_expired, or a generic auth_failed
// based on message content.
func authFromGrpcMessage(msg string) error {
	if strings.Contains(msg, "not logged in") {
		return Auth(CodeNotLoggedIn, msg, "run `azd auth login` to authenticate")
	}
	if strings.Contains(msg, "expired") {
		return Auth(CodeLoginExpired, msg, "run `azd auth login` to acquire a new token")
	}
	return Auth(CodeAuthFailed, msg, "run `azd auth login` to authenticate")
}

func structuredError(err error) error {
	if serviceErr, ok := errors.AsType[*azdext.ServiceError](err); ok {
		return serviceErr
	}
	if localErr, ok := errors.AsType[*azdext.LocalError](err); ok {
		return localErr
	}
	return nil
}

// serviceErrorDetailFromStatus is kept local until azure.ai.agents can consume an
// azd version that includes azdext.ServiceErrorDetailFromStatus.
func serviceErrorDetailFromStatus(st *status.Status) *azdext.ServiceErrorDetail {
	if st == nil {
		return nil
	}
	for _, detail := range st.Details() {
		if serviceErr, ok := detail.(*azdext.ServiceErrorDetail); ok {
			return serviceErr
		}
	}
	return nil
}

func relayedExtensionErrorFromStatus(st *status.Status) *azdext.ExtensionError {
	if st == nil {
		return nil
	}
	for _, detail := range st.Details() {
		if relayedErr, ok := detail.(*azdext.ExtensionError); ok {
			return relayedErr
		}
	}
	return nil
}

func applyActionableErrorDetail(err error, actionable *azdext.ActionableErrorDetail) error {
	if actionable == nil {
		return err
	}

	if serviceErr, ok := errors.AsType[*azdext.ServiceError](err); ok {
		if actionable.GetSuggestion() != "" {
			serviceErr.Suggestion = actionable.GetSuggestion()
		}
		if len(actionable.GetLinks()) > 0 {
			serviceErr.Links = azdext.UnwrapErrorLinks(actionable.GetLinks())
		}
		return serviceErr
	}
	if localErr, ok := errors.AsType[*azdext.LocalError](err); ok {
		if actionable.GetSuggestion() != "" {
			localErr.Suggestion = actionable.GetSuggestion()
		}
		if len(actionable.GetLinks()) > 0 {
			localErr.Links = azdext.UnwrapErrorLinks(actionable.GetLinks())
		}
		return localErr
	}

	return err
}

// IsCancellation checks if an error represents user cancellation
// ([context.Canceled] or gRPC [codes.Canceled]).
func IsCancellation(err error) bool {
	if errors.Is(err, context.Canceled) {
		return true
	}
	if st, ok := status.FromError(err); ok && st.Code() == codes.Canceled {
		return true
	}
	return false
}

// IsPromptRequired reports whether err looks like a `--no-prompt` failure
// propagated from the azd host (a [*input.PromptRequiredError] crossing the
// gRPC boundary).
//
// The host's *input.PromptRequiredError loses its type identity when it
// crosses gRPC (see internal/grpcserver/errors.go: only *ErrorWithSuggestion
// and auth errors are translated to structured details; everything else is
// flattened to a status with the original Error() text). The error reaches
// the extension as a gRPC status whose message contains the literal
// "prompt required" string from PromptRequiredError.Error().
//
// Callers use this to decide whether attaching env-var-specific guidance
// (e.g. "set AZURE_SUBSCRIPTION_ID") is appropriate. When this returns false,
// the prompt failed for a different reason (transport, panic, etc.) and the
// caller should fall back to a less prescriptive message.
func IsPromptRequired(err error) bool {
	if err == nil {
		return false
	}
	if st, ok := status.FromError(err); ok {
		return strings.Contains(strings.ToLower(st.Message()), "prompt required")
	}
	return strings.Contains(strings.ToLower(err.Error()), "prompt required")
}

// Cancelled returns a user cancellation error.
func Cancelled(message string) error {
	return User(CodeCancelled, message)
}

// aiErrorReason extracts the ErrorInfo.Reason from a gRPC status
// when the domain matches [azdext.AiErrorDomain].
func aiErrorReason(st *status.Status) string {
	for _, detail := range st.Details() {
		info, ok := detail.(*errdetails.ErrorInfo)
		if ok && info.Domain == azdext.AiErrorDomain {
			return info.Reason
		}
	}
	return ""
}
