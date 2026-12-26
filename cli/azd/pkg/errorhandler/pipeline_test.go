// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package errorhandler

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"testing"

	"github.com/azure/azure-dev/cli/azd/resources"
	"github.com/braydonk/yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPipeline_PatternMatching(t *testing.T) {
	pipeline := &ErrorHandlerPipeline{
		rules: []ErrorSuggestionRule{
			{
				Patterns:   []string{"quota exceeded"},
				Message:    "Quota limit reached.",
				Suggestion: "Request a quota increase.",
			},
		},
		matcher: NewPatternMatcher(),
	}

	result := pipeline.Process(t.Context(), errors.New("deployment failed: quota exceeded"))
	require.NotNil(t, result)
	assert.Equal(t, "Quota limit reached.", result.Message)
	assert.Equal(t, "Request a quota increase.", result.Suggestion)
}

func TestPipeline_ErrorTypeMatching(t *testing.T) {
	pipeline := &ErrorHandlerPipeline{
		rules: []ErrorSuggestionRule{
			{
				ErrorType:  "testDeploymentError",
				Message:    "Deployment failed.",
				Suggestion: "Check your template.",
			},
		},
		matcher: NewPatternMatcher(),
	}

	err := &testDeploymentError{Title: "test"}
	result := pipeline.Process(t.Context(), err)
	require.NotNil(t, result)
	assert.Equal(t, "Deployment failed.", result.Message)
}

func TestPipeline_ErrorTypeWithProperties(t *testing.T) {
	pipeline := &ErrorHandlerPipeline{
		rules: []ErrorSuggestionRule{
			{
				ErrorType:  "testDeploymentError",
				Properties: map[string]string{"Details.Code": "InsufficientQuota"},
				Message:    "Quota insufficient.",
				Suggestion: "Request increase.",
			},
			{
				ErrorType:  "testDeploymentError",
				Properties: map[string]string{"Details.Code": "AuthorizationFailed"},
				Message:    "Auth failed.",
				Suggestion: "Check permissions.",
			},
		},
		matcher: NewPatternMatcher(),
	}

	// Should match quota rule
	err1 := &testDeploymentError{
		Details: &testErrorDetails{Code: "InsufficientQuota"},
	}
	result1 := pipeline.Process(t.Context(), err1)
	require.NotNil(t, result1)
	assert.Equal(t, "Quota insufficient.", result1.Message)

	// Should match auth rule
	err2 := &testDeploymentError{
		Details: &testErrorDetails{Code: "AuthorizationFailed"},
	}
	result2 := pipeline.Process(t.Context(), err2)
	require.NotNil(t, result2)
	assert.Equal(t, "Auth failed.", result2.Message)

	// Should not match (different code)
	err3 := &testDeploymentError{
		Details: &testErrorDetails{Code: "SomethingElse"},
	}
	result3 := pipeline.Process(t.Context(), err3)
	assert.Nil(t, result3)
}

func TestPipeline_ErrorTypeWithPatterns(t *testing.T) {
	pipeline := &ErrorHandlerPipeline{
		rules: []ErrorSuggestionRule{
			{
				ErrorType:  "testDeploymentError",
				Patterns:   []string{"soft delete"},
				Message:    "Soft-deleted resource conflict.",
				Suggestion: "Purge the resource.",
			},
		},
		matcher: NewPatternMatcher(),
	}

	// Matches: correct type AND message contains pattern
	err1 := &testDeploymentError{Title: "soft delete conflict"}
	result1 := pipeline.Process(t.Context(), err1)
	require.NotNil(t, result1)
	assert.Equal(t, "Soft-deleted resource conflict.", result1.Message)

	// No match: correct type but wrong message
	err2 := &testDeploymentError{Title: "quota issue"}
	result2 := pipeline.Process(t.Context(), err2)
	assert.Nil(t, result2)

	// No match: wrong type
	result3 := pipeline.Process(t.Context(), errors.New("soft delete error"))
	assert.Nil(t, result3)
}

func TestPipeline_WrappedErrorType(t *testing.T) {
	pipeline := &ErrorHandlerPipeline{
		rules: []ErrorSuggestionRule{
			{
				ErrorType:  "testAuthError",
				Properties: map[string]string{"ErrorCode": "AUTH001"},
				Message:    "Auth error.",
				Suggestion: "Re-authenticate.",
			},
		},
		matcher: NewPatternMatcher(),
	}

	// Wrapped in another error
	innerErr := &testAuthError{ErrorCode: "AUTH001"}
	wrappedErr := &testWrappedError{msg: "outer error", inner: innerErr}

	result := pipeline.Process(t.Context(), wrappedErr)
	require.NotNil(t, result)
	assert.Equal(t, "Auth error.", result.Message)
}

func TestPipeline_Handler(t *testing.T) {
	handlerCalled := false
	mockHandler := &mockErrorHandler{
		handleFunc: func(_ context.Context, err error) *ErrorWithSuggestion {
			handlerCalled = true
			return &ErrorWithSuggestion{
				Err:        err,
				Message:    "Dynamic message",
				Suggestion: "Dynamic suggestion",
			}
		},
	}

	pipeline := &ErrorHandlerPipeline{
		rules: []ErrorSuggestionRule{
			{
				ErrorType: "testDeploymentError",
				Handler:   "testHandler",
			},
		},
		matcher: NewPatternMatcher(),
		handlerResolver: func(name string) (ErrorHandler, error) {
			if name == "testHandler" {
				return mockHandler, nil
			}
			return nil, fmt.Errorf("handler not found: %s", name)
		},
	}

	err := &testDeploymentError{Title: "test"}
	result := pipeline.Process(t.Context(), err)
	require.NotNil(t, result)
	assert.True(t, handlerCalled)
	assert.Equal(t, "Dynamic message", result.Message)
	assert.Equal(t, "Dynamic suggestion", result.Suggestion)
}

func TestPipeline_HandlerNotFound(t *testing.T) {
	pipeline := &ErrorHandlerPipeline{
		rules: []ErrorSuggestionRule{
			{
				ErrorType: "testDeploymentError",
				Handler:   "nonExistentHandler",
			},
		},
		matcher: NewPatternMatcher(),
		handlerResolver: func(name string) (ErrorHandler, error) {
			return nil, fmt.Errorf("not found: %s", name)
		},
	}

	err := &testDeploymentError{Title: "test"}
	result := pipeline.Process(t.Context(), err)
	// Handler not found → no suggestion, moves to next rule
	assert.Nil(t, result)
}

func TestPipeline_FirstMatchWins(t *testing.T) {
	pipeline := &ErrorHandlerPipeline{
		rules: []ErrorSuggestionRule{
			{
				Patterns:   []string{"error"},
				Message:    "First match",
				Suggestion: "First",
			},
			{
				Patterns:   []string{"error"},
				Message:    "Second match",
				Suggestion: "Second",
			},
		},
		matcher: NewPatternMatcher(),
	}

	result := pipeline.Process(t.Context(), errors.New("some error"))
	require.NotNil(t, result)
	assert.Equal(t, "First match", result.Message)
}

func TestPipeline_NoMatch(t *testing.T) {
	pipeline := &ErrorHandlerPipeline{
		rules: []ErrorSuggestionRule{
			{
				Patterns:   []string{"specific pattern"},
				Message:    "Match",
				Suggestion: "Do something",
			},
		},
		matcher: NewPatternMatcher(),
	}

	result := pipeline.Process(t.Context(), errors.New("completely unrelated error"))
	assert.Nil(t, result)
}

func TestPipeline_NoConditionsSkipped(t *testing.T) {
	pipeline := &ErrorHandlerPipeline{
		rules: []ErrorSuggestionRule{
			{
				// Rule with no conditions — should be skipped
				Message:    "Should not match",
				Suggestion: "No conditions",
			},
		},
		matcher: NewPatternMatcher(),
	}

	result := pipeline.Process(t.Context(), errors.New("any error"))
	assert.Nil(t, result)
}

func TestPipeline_PropertiesWithoutErrorTypeSkipped(t *testing.T) {
	pipeline := &ErrorHandlerPipeline{
		rules: []ErrorSuggestionRule{
			{
				// Properties without errorType — invalid, should be skipped
				Properties: map[string]string{"Code": "test"},
				Message:    "Should not match",
				Suggestion: "Invalid rule",
			},
		},
		matcher: NewPatternMatcher(),
	}

	result := pipeline.Process(t.Context(), errors.New("any error"))
	assert.Nil(t, result)
}

func TestPipeline_HandlerWithConditions(t *testing.T) {
	handlerCalled := false
	mockHandler := &mockErrorHandler{
		handleFunc: func(_ context.Context, err error) *ErrorWithSuggestion {
			handlerCalled = true
			return &ErrorWithSuggestion{
				Err:        err,
				Message:    "Handled",
				Suggestion: "Done",
			}
		},
	}

	pipeline := &ErrorHandlerPipeline{
		rules: []ErrorSuggestionRule{
			{
				ErrorType:  "testDeploymentError",
				Properties: map[string]string{"Details.Code": "SkuNotAvailable"},
				Handler:    "skuHandler",
			},
		},
		matcher: NewPatternMatcher(),
		handlerResolver: func(name string) (ErrorHandler, error) {
			return mockHandler, nil
		},
	}

	// Matching error type and properties → handler invoked
	err1 := &testDeploymentError{
		Details: &testErrorDetails{Code: "SkuNotAvailable"},
	}
	result1 := pipeline.Process(t.Context(), err1)
	require.NotNil(t, result1)
	assert.True(t, handlerCalled)

	// Wrong property value → handler NOT invoked
	handlerCalled = false
	err2 := &testDeploymentError{
		Details: &testErrorDetails{Code: "OtherCode"},
	}
	result2 := pipeline.Process(t.Context(), err2)
	assert.Nil(t, result2)
	assert.False(t, handlerCalled)
}

// mockErrorHandler is a test helper for ErrorHandler
type mockErrorHandler struct {
	handleFunc func(ctx context.Context, err error) *ErrorWithSuggestion
}

func (m *mockErrorHandler) Handle(
	ctx context.Context, err error, rule ErrorSuggestionRule,
) *ErrorWithSuggestion {
	return m.handleFunc(ctx, err)
}

// mockResponseError mimics azcore.ResponseError for testing typed error matching.
type mockResponseError struct {
	ErrorCode  string
	StatusCode int
}

func (e *mockResponseError) Error() string {
	return fmt.Sprintf("RESPONSE %d: %s", e.StatusCode, e.ErrorCode)
}

func TestPipeline_ResponseError_MatchesByErrorCode(t *testing.T) {
	respErr := &mockResponseError{
		ErrorCode:  "LocationNotAvailableForResourceType",
		StatusCode: 400,
	}
	wrappedErr := fmt.Errorf("validating deployment: %w", respErr)

	pipeline := NewErrorHandlerPipeline(nil)
	result := pipeline.ProcessWithRules(
		t.Context(),
		wrappedErr,
		[]ErrorSuggestionRule{
			{
				ErrorType: "mockResponseError",
				Properties: map[string]string{
					"ErrorCode": "LocationNotAvailableForResourceType",
				},
				Message:    "Resource not available in region.",
				Suggestion: "Change region.",
			},
		},
	)

	require.NotNil(t, result,
		"Should match mockResponseError by ErrorCode property")
	assert.Equal(t, "Resource not available in region.", result.Message)
}

// --- Container App error rule tests ---

func TestPipeline_ContainerAppSecretInvalid(t *testing.T) {
	pipeline := NewErrorHandlerPipeline(nil)

	err := &testDeploymentError{
		Details: &testErrorDetails{
			Code: "ContainerAppSecretInvalid",
		},
		Title: "secret ref not found",
	}

	result := pipeline.ProcessWithRules(
		t.Context(),
		err,
		[]ErrorSuggestionRule{
			{
				ErrorType: "testDeploymentError",
				Properties: map[string]string{
					"Details.Code": "ContainerAppSecretInvalid",
				},
				Message:    "Secret missing or invalid.",
				Suggestion: "Check secret definitions.",
			},
		},
	)
	require.NotNil(t, result)
	assert.Equal(t, "Secret missing or invalid.", result.Message)
}

func TestPipeline_ContainerAppOperationError_ImagePull(t *testing.T) {
	pipeline := NewErrorHandlerPipeline(nil)

	err := &testDeploymentError{
		Details: &testErrorDetails{
			Code: "ContainerAppOperationError",
		},
		Title: "failed to pull image myregistry.azurecr.io/app:latest",
	}

	result := pipeline.ProcessWithRules(
		t.Context(),
		err,
		[]ErrorSuggestionRule{
			{
				ErrorType: "testDeploymentError",
				Properties: map[string]string{
					"Details.Code": "ContainerAppOperationError",
				},
				Patterns:   []string{"image"},
				Message:    "Image pull failed.",
				Suggestion: "Check image name and registry.",
			},
			{
				ErrorType: "testDeploymentError",
				Properties: map[string]string{
					"Details.Code": "ContainerAppOperationError",
				},
				Message:    "Generic operation error.",
				Suggestion: "Check logs.",
			},
		},
	)
	require.NotNil(t, result)
	assert.Equal(t, "Image pull failed.", result.Message)
}

func TestPipeline_ContainerAppOperationError_Generic(t *testing.T) {
	pipeline := NewErrorHandlerPipeline(nil)

	err := &testDeploymentError{
		Details: &testErrorDetails{
			Code: "ContainerAppOperationError",
		},
		Title: "container app failed to start",
	}

	result := pipeline.ProcessWithRules(
		t.Context(),
		err,
		[]ErrorSuggestionRule{
			{
				ErrorType: "testDeploymentError",
				Properties: map[string]string{
					"Details.Code": "ContainerAppOperationError",
				},
				Patterns:   []string{"image"},
				Message:    "Image pull failed.",
				Suggestion: "Check image name.",
			},
			{
				ErrorType: "testDeploymentError",
				Properties: map[string]string{
					"Details.Code": "ContainerAppOperationError",
				},
				Message:    "Container App operation failed.",
				Suggestion: "Check logs.",
			},
		},
	)
	require.NotNil(t, result)
	// Should fall through to generic rule since "image" not in message
	assert.Equal(t, "Container App operation failed.", result.Message)
}

func TestPipeline_ContainerAppInvalidParam(t *testing.T) {
	pipeline := NewErrorHandlerPipeline(nil)

	err := &testDeploymentError{
		Details: &testErrorDetails{
			Code: "InvalidParameterValueInContainerTemplate",
		},
		Title: "invalid cpu value",
	}

	result := pipeline.ProcessWithRules(
		t.Context(),
		err,
		[]ErrorSuggestionRule{
			{
				ErrorType: "testDeploymentError",
				Properties: map[string]string{
					"Details.Code": "InvalidParameterValueInContainerTemplate",
				},
				Message:    "Invalid container parameter.",
				Suggestion: "Check resource limits.",
			},
		},
	)
	require.NotNil(t, result)
	assert.Equal(t, "Invalid container parameter.", result.Message)
}

// --- RBAC and authorization error rule tests ---

func TestPipeline_RBACErrors(t *testing.T) {
	tests := []struct {
		name        string
		code        string
		wantMessage string
	}{
		{
			name:        "AuthorizationFailed",
			code:        "AuthorizationFailed",
			wantMessage: "You do not have sufficient permissions for this deployment.",
		},
		{
			name:        "Unauthorized",
			code:        "Unauthorized",
			wantMessage: "The request was unauthorized.",
		},
		{
			name:        "Forbidden",
			code:        "Forbidden",
			wantMessage: "Access to this resource is forbidden.",
		},
		{
			name:        "RequestDisallowedByPolicy",
			code:        "RequestDisallowedByPolicy",
			wantMessage: "An Azure Policy is blocking this deployment.",
		},
		{
			name:        "RoleAssignmentExists",
			code:        "RoleAssignmentExists",
			wantMessage: "A role assignment already exists for this identity.",
		},
		{
			name:        "PrincipalNotFound",
			code:        "PrincipalNotFound",
			wantMessage: "The security principal for a role assignment was not found.",
		},
		{
			name:        "NoRegisteredProviderFound",
			code:        "NoRegisteredProviderFound",
			wantMessage: "A required Azure resource provider is not registered.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pipeline := NewErrorHandlerPipeline(nil)
			err := &testDeploymentError{
				Details: &testErrorDetails{Code: tt.code},
				Title:   "deployment error: " + tt.code,
			}

			result := pipeline.ProcessWithRules(
				t.Context(),
				err,
				[]ErrorSuggestionRule{
					{
						ErrorType:  "testDeploymentError",
						Properties: map[string]string{"Details.Code": tt.code},
						Message:    tt.wantMessage,
						Suggestion: "test suggestion",
					},
				},
			)
			require.NotNil(t, result, "Should match %s", tt.code)
			assert.Equal(t, tt.wantMessage, result.Message)
		})
	}
}

func TestPipeline_NoSubscriptionsFound(t *testing.T) {
	pipeline := NewErrorHandlerPipeline(nil)

	err := errors.New("no subscriptions found")
	result := pipeline.Process(t.Context(), err)
	require.NotNil(t, result, "Should match 'no subscriptions found' pattern")
	assert.Equal(t, "No Azure subscriptions were found for your account.", result.Message)
	assert.Contains(t, result.Suggestion, "azd auth login --tenant-id")
	assert.NotEmpty(t, result.Links, "Should include documentation links")
}

func TestPipeline_InvalidTemplateDeployment_ContainerApp(t *testing.T) {
	pipeline := NewErrorHandlerPipeline(nil)

	// Should match: InvalidTemplateDeployment with "container app" in message
	err := &testDeploymentError{
		Details: &testErrorDetails{
			Code: "InvalidTemplateDeployment",
		},
		Title: "container app configuration is invalid",
	}

	result := pipeline.ProcessWithRules(
		t.Context(),
		err,
		[]ErrorSuggestionRule{
			{
				ErrorType:  "testDeploymentError",
				Properties: map[string]string{"Details.Code": "InvalidTemplateDeployment"},
				Patterns:   []string{"container app", "containerapp"},
				Message:    "The Container Apps deployment template is invalid.",
				Suggestion: "Check your Bicep/ARM template.",
			},
		},
	)
	require.NotNil(t, result)
	assert.Equal(t, "The Container Apps deployment template is invalid.", result.Message)

	// Should NOT match: InvalidTemplateDeployment without CA keywords
	errNonCA := &testDeploymentError{
		Details: &testErrorDetails{
			Code: "InvalidTemplateDeployment",
		},
		Title: "storage account configuration error",
	}

	resultNonCA := pipeline.ProcessWithRules(
		t.Context(),
		errNonCA,
		[]ErrorSuggestionRule{
			{
				ErrorType:  "testDeploymentError",
				Properties: map[string]string{"Details.Code": "InvalidTemplateDeployment"},
				Patterns:   []string{"container app", "containerapp"},
				Message:    "The Container Apps deployment template is invalid.",
				Suggestion: "Check your Bicep/ARM template.",
			},
		},
	)
	assert.Nil(t, resultNonCA, "Should not match without container app keywords")
}

func TestPipeline_InvalidResourceGroupLocation(t *testing.T) {
	pipeline := NewErrorHandlerPipeline(nil)

	err := &testDeploymentError{
		Details: &testErrorDetails{
			Code: "InvalidResourceGroupLocation",
		},
		Title: "resource group location not supported",
	}

	result := pipeline.ProcessWithRules(
		t.Context(),
		err,
		[]ErrorSuggestionRule{
			{
				ErrorType:  "testDeploymentError",
				Properties: map[string]string{"Details.Code": "InvalidResourceGroupLocation"},
				Message:    "The resource group location conflicts with the deployment.",
				Suggestion: "Use the existing resource group's region or create a new one.",
			},
		},
	)
	require.NotNil(t, result)
	assert.Equal(t, "The resource group location conflicts with the deployment.", result.Message)
}

func TestErrorSuggestionsYaml_IsValid(t *testing.T) {
	// Verify the embedded YAML can be parsed
	var config ErrorSuggestionsConfig
	err := yaml.Unmarshal(resources.ErrorSuggestions, &config)
	require.NoError(t, err, "error_suggestions.yaml must be valid YAML")
	require.NotEmpty(t, config.Rules, "error_suggestions.yaml must contain at least one rule")

	for i, rule := range config.Rules {
		label := fmt.Sprintf("rule[%d]", i)

		// Every rule must have at least one condition
		hasCondition := len(rule.Patterns) > 0 || rule.ErrorType != ""
		assert.True(t, hasCondition,
			"%s: must have at least one of 'patterns' or 'errorType'", label)

		// Properties require errorType
		if len(rule.Properties) > 0 {
			assert.NotEmpty(t, rule.ErrorType,
				"%s: 'properties' requires 'errorType' to be set", label)
		}

		// Every rule must produce output: either a handler or a static suggestion
		hasOutput := rule.Handler != "" || rule.Message != "" || rule.Suggestion != ""
		assert.True(t, hasOutput,
			"%s: must have at least one of 'handler', 'message', or 'suggestion'", label)

		// Regex patterns must compile
		if rule.Regex {
			for _, p := range rule.Patterns {
				_, compileErr := regexp.Compile(p)
				assert.NoError(t, compileErr,
					"%s: pattern %q must be a valid regex", label, p)
			}
			for prop, val := range rule.Properties {
				_, compileErr := regexp.Compile(val)
				assert.NoError(t, compileErr,
					"%s: property %q value %q must be a valid regex", label, prop, val)
			}
		}

		// Links must have URLs
		for j, link := range rule.Links {
			assert.NotEmpty(t, link.URL,
				"%s: links[%d] must have a 'url'", label, j)
		}
	}
}

func TestErrorSuggestionsYaml_LoadPipelineConfig(t *testing.T) {
	// Verify loadPipelineConfig succeeds and returns a usable pipeline
	pipeline := NewErrorHandlerPipeline(nil)
	require.NotNil(t, pipeline)
	assert.NotEmpty(t, pipeline.rules, "pipeline must load rules from embedded YAML")
}

func TestErrorSuggestionsYaml_AADSTS700082_SpecificRule(t *testing.T) {
	t.Parallel()
	pipeline := NewErrorHandlerPipeline(nil)

	// AADSTS700082 should match the specific rule, not just the generic AADSTS one
	result := pipeline.Process(
		t.Context(),
		errors.New("AADSTS700082: The refresh token has expired due to inactivity"),
	)
	require.NotNil(t, result)
	assert.Equal(t, "The refresh token has expired or been revoked.", result.Message)
	assert.Contains(t, result.Suggestion, "azd auth login")
	assert.Contains(t, result.Suggestion, "automatically clears stale cached tokens")
	require.Len(t, result.Links, 1)
	assert.Contains(t, result.Links[0].URL, "azd-auth-login")
}

func TestErrorSuggestionsYaml_AADSTS700213_FederatedSubjectMismatch(t *testing.T) {
	t.Parallel()
	err := errors.New("AADSTS700213: No matching federated identity record found for presented assertion subject " +
		"'repo:org/repo:environment:prod'.")
	wrapped := fmt.Errorf("ClientAssertionCredential authentication failed: %w", err)
	result := NewErrorHandlerPipeline(nil).Process(t.Context(), wrapped)
	require.NotNil(t, result)
	assert.ErrorIs(t, result.Err, err)
	assert.Contains(t, result.Message, "federated identity credential")
	assert.Contains(t, result.Suggestion, "subject, issuer, and audience")
	assert.Contains(t, result.Suggestion, "GitHub environment")
}

func TestErrorSuggestionsYaml_AADSTS7002381_GitHubEnterprisePolicy(t *testing.T) {
	t.Parallel()
	err := errors.New("AADSTS7002381: Federated identity credentials issued by " +
		"'https://token.actions.githubusercontent.com/' for applications or managed identities registered in this tenant " +
		"must contain the enterprise claim with value 'contoso' but actual value is ''")
	wrapped := fmt.Errorf("ClientAssertionCredential authentication failed: %w", err)
	result := NewErrorHandlerPipeline(nil).Process(t.Context(), wrapped)
	require.NotNil(t, result)
	assert.ErrorIs(t, result.Err, err)
	assert.Contains(t, result.Message, "GitHub Actions")
	assert.Contains(t, result.Suggestion, "approved GitHub enterprise")
	assert.Contains(t, result.Suggestion, "Microsoft Entra administrator")
	assert.NotContains(t, result.Suggestion, "azd auth login")
}

func TestErrorSuggestionsYaml_AADSTS_GenericRule(t *testing.T) {
	t.Parallel()
	pipeline := NewErrorHandlerPipeline(nil)

	// A generic AADSTS error should match the broad rule and mention auto-clearing
	result := pipeline.Process(
		t.Context(),
		errors.New("AADSTS530084: some other auth error"),
	)
	require.NotNil(t, result)
	assert.Equal(t, "Authentication with Azure failed.", result.Message)
	assert.Contains(t, result.Suggestion, "azd auth login")
	assert.Contains(t, result.Suggestion, "automatically clears cached authentication data")
}
