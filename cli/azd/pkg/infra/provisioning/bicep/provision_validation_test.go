// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	osexec "os/exec"
	"syscall"
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/azure"
	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	biceptool "github.com/azure/azure-dev/cli/azd/pkg/tools/bicep"
	"github.com/stretchr/testify/require"
)

func TestParameterTypeIsSecure(t *testing.T) {
	definitions := map[string]json.RawMessage{
		"AppSettings": json.RawMessage(`{
			"type":"object",
			"properties":{"siteName":{"type":"string"},"replicas":{"type":"int"}},
			"required":["siteName"]
		}`),
		"NestedSecret": json.RawMessage(`{
			"type":"object",
			"properties":{"credentials":{"$ref":"#/definitions/SecureValue"}}
		}`),
		"SecureValue": json.RawMessage(`{"type":"secureString"}`),
	}

	tests := []struct {
		name       string
		definition armTemplateParameterDef
		secure     bool
		resolved   bool
	}{
		{name: "plain type", definition: armTemplateParameterDef{Type: "string"}, resolved: true},
		{name: "secure type", definition: armTemplateParameterDef{Type: "secureObject"}, secure: true, resolved: true},
		{
			name: "inline object with nested secure property",
			definition: armTemplateParameterDef{Type: "object", Properties: map[string]json.RawMessage{
				"credentials": json.RawMessage(`{"type":"secureString"}`),
			}},
			secure: true, resolved: true,
		},
		{
			name:       "inline array with nested secure item",
			definition: armTemplateParameterDef{Type: "array", Items: json.RawMessage(`{"type":"secureObject"}`)},
			secure:     true, resolved: true,
		},
		{
			name: "secure value in discriminator mapping branch",
			definition: armTemplateParameterDef{Type: "object", Discriminator: json.RawMessage(`{
				"propertyName":"kind",
				"mapping":{"credentials":{"$ref":"#/definitions/SecureValue"}}
			}`)},
			secure: true, resolved: true,
		},
		{
			name: "secure value in discriminator string reference branch",
			definition: armTemplateParameterDef{
				Type:          "object",
				Discriminator: json.RawMessage(`{"mapping":{"credentials":"#/definitions/SecureValue"}}`),
			},
			secure: true, resolved: true,
		},
		{
			name: "secure value in discriminator inline branch",
			definition: armTemplateParameterDef{Type: "object", Discriminator: json.RawMessage(`{
				"mapping":{"credentials":{"type":"object","properties":{"password":{"type":"secureString"}}}}
			}`)},
			secure: true, resolved: true,
		},
		{
			name: "secure value in tuple prefix item",
			definition: armTemplateParameterDef{Type: "array", PrefixItems: []json.RawMessage{
				json.RawMessage(`{"type":"string"}`),
				json.RawMessage(`{"$ref":"#/definitions/SecureValue"}`),
			}},
			secure: true, resolved: true,
		},
		{
			name:       "boolean items schema is resolved",
			definition: armTemplateParameterDef{Type: "array", Items: json.RawMessage(`true`)},
			resolved:   true,
		},
		{
			name:       "boolean tuple item schema is resolved",
			definition: armTemplateParameterDef{Type: "array", PrefixItems: []json.RawMessage{json.RawMessage(`true`)}},
			resolved:   true,
		},
		{
			name: "reserved property names are traversed",
			definition: armTemplateParameterDef{Type: "object", Properties: map[string]json.RawMessage{
				"metadata":    json.RawMessage(`{"type":"secureString"}`),
				"description": json.RawMessage(`{"type":"secureObject"}`),
				"type":        json.RawMessage(`{"type":"secureString"}`),
			}},
			secure: true, resolved: true,
		},
		{
			name:       "non-secure user-defined object",
			definition: armTemplateParameterDef{Ref: "#/definitions/AppSettings"},
			resolved:   true,
		},
		{
			name:       "nested secure reference",
			definition: armTemplateParameterDef{Ref: "#/definitions/NestedSecret"},
			secure:     true,
			resolved:   true,
		},
		{name: "unresolved reference", definition: armTemplateParameterDef{Ref: "#/definitions/Missing"}},
		{name: "external reference", definition: armTemplateParameterDef{Ref: "https://example.com/schema.json"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			secure, resolved := parameterTypeIsSecure(tt.definition, definitions)
			require.Equal(t, tt.secure, secure)
			require.Equal(t, tt.resolved, resolved)
		})
	}
}

func TestFindParameterAssignment_CaseInsensitive(t *testing.T) {
	parameters := azure.ArmParameters{
		"SECRET": {Value: "secret-value"},
	}

	parameter, found := findParameterAssignment(parameters, "secret")
	require.True(t, found)
	require.Equal(t, "secret-value", parameter.Value)
}

func TestParseTemplate_ValidTemplate(t *testing.T) {
	template := armTemplate{
		Schema:         "https://schema.management.azure.com/schemas/2018-05-01/subscriptionDeploymentTemplate.json#",
		ContentVersion: "1.0.0.0",
		Resources: armTemplateResources{
			{Type: "Microsoft.Resources/resourceGroups", APIVersion: "2021-04-01", Name: "rg-test"},
		},
	}
	raw, err := json.Marshal(template)
	require.NoError(t, err)

	validator := &provisionValidator{}
	parsed, err := validator.parseTemplate(azure.RawArmTemplate(raw))

	require.NoError(t, err)
	require.NotNil(t, parsed)
	require.Len(t, parsed.Resources, 1)
	require.Equal(t, "Microsoft.Resources/resourceGroups", parsed.Resources[0].Type)
}

func TestParseTemplate_MissingSchema(t *testing.T) {
	raw := []byte(`{"contentVersion": "1.0.0.0", "resources": [{"type": "Microsoft.Resources/resourceGroups"}]}`)

	validator := &provisionValidator{}
	_, err := validator.parseTemplate(azure.RawArmTemplate(raw))

	require.Error(t, err)
	require.Contains(t, err.Error(), "missing required '$schema'")
}

func TestParseTemplate_MissingContentVersion(t *testing.T) {
	schema := "https://schema.management.azure.com/schemas/2018-05-01/subscriptionDeploymentTemplate.json#"
	raw := fmt.Appendf(nil,
		`{"$schema": "%s", "resources": [{"type": "Microsoft.Resources/resourceGroups"}]}`,
		schema,
	)

	validator := &provisionValidator{}
	_, err := validator.parseTemplate(azure.RawArmTemplate(raw))

	require.Error(t, err)
	require.Contains(t, err.Error(), "missing required 'contentVersion'")
}

func TestParseTemplate_NoResources(t *testing.T) {
	schema := "https://schema.management.azure.com/schemas/2018-05-01/subscriptionDeploymentTemplate.json#"
	raw := fmt.Appendf(nil,
		`{"$schema": "%s", "contentVersion": "1.0.0.0", "resources": []}`,
		schema,
	)

	validator := &provisionValidator{}
	_, err := validator.parseTemplate(azure.RawArmTemplate(raw))

	require.Error(t, err)
	require.Contains(t, err.Error(), "no resources")
}

func TestParseTemplate_InvalidJSON(t *testing.T) {
	validator := &provisionValidator{}
	_, err := validator.parseTemplate(azure.RawArmTemplate([]byte(`{}`)))

	require.Error(t, err)
	require.Contains(t, err.Error(), "missing required")
}

func TestRegisteredChecks_RunInOrder(t *testing.T) {
	valCtx := &validationContext{
		Props: resourcesProperties{},
	}

	var checks []ProvisionValidationCheck

	// Add a warning check
	checks = append(checks, ProvisionValidationCheck{
		RuleID: "warning_rule",
		Fn: func(
			ctx context.Context,
			valCtx *validationContext,
		) ([]ProvisionValidationCheckResult, error) {
			return []ProvisionValidationCheckResult{{
				Severity:     ProvisionValidationCheckWarning,
				DiagnosticID: "warning_diag",
				Message:      "this is a warning",
			}}, nil
		},
	})

	// Add a check that returns nil (no finding)
	checks = append(checks, ProvisionValidationCheck{
		RuleID: "nil_rule",
		Fn: func(
			ctx context.Context,
			valCtx *validationContext,
		) ([]ProvisionValidationCheckResult, error) {
			return nil, nil
		},
	})

	// Add an error check
	checks = append(checks, ProvisionValidationCheck{
		RuleID: "error_rule",
		Fn: func(
			ctx context.Context,
			valCtx *validationContext,
		) ([]ProvisionValidationCheckResult, error) {
			return []ProvisionValidationCheckResult{{
				Severity:     ProvisionValidationCheckError,
				DiagnosticID: "error_diag",
				Message:      "this is an error",
			}}, nil
		},
	})

	var results []ProvisionValidationCheckResult
	for _, check := range checks {
		checkResults, err := check.Fn(t.Context(), valCtx)
		require.NoError(t, err)
		results = append(results, checkResults...)
	}

	require.Len(t, results, 2)
	require.Equal(t, ProvisionValidationCheckWarning, results[0].Severity)
	require.Equal(t, "warning_diag", results[0].DiagnosticID)
	require.Equal(t, "this is a warning", results[0].Message)
	require.Equal(t, ProvisionValidationCheckError, results[1].Severity)
	require.Equal(t, "error_diag", results[1].DiagnosticID)
	require.Equal(t, "this is an error", results[1].Message)
}

func TestProvisionValidationCheck_DiagnosticIDPropagation(t *testing.T) {
	valCtx := &validationContext{
		Props: resourcesProperties{},
	}

	check := ProvisionValidationCheck{
		RuleID: "test_rule",
		Fn: func(ctx context.Context, valCtx *validationContext) ([]ProvisionValidationCheckResult, error) {
			return []ProvisionValidationCheckResult{{
				Severity:     ProvisionValidationCheckWarning,
				DiagnosticID: "test_diagnostic_id",
				Message:      "test message",
			}}, nil
		},
	}

	results, err := check.Fn(t.Context(), valCtx)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, "test_diagnostic_id", results[0].DiagnosticID)
	require.Equal(t, "test_rule", check.RuleID)
}

func TestProvisionValidationCheck_AddCheckStoresRuleID(t *testing.T) {
	validator := &provisionValidator{}
	validator.AddCheck(ProvisionValidationCheck{
		RuleID: "failing_rule",
		Fn: func(ctx context.Context, valCtx *validationContext) ([]ProvisionValidationCheckResult, error) {
			return nil, fmt.Errorf("something went wrong")
		},
	})

	require.Len(t, validator.checks, 1)
	require.Equal(t, "failing_rule", validator.checks[0].RuleID)
}

func TestArmField_TypedValue(t *testing.T) {
	input := `{"sku": {"name": "Standard_LRS", "tier": "Standard"}}`
	var res armTemplateResource
	require.NoError(t, json.Unmarshal([]byte(input), &res))

	sku, ok := res.SKU.Value()
	require.True(t, ok)
	require.Equal(t, "Standard_LRS", sku.Name)
	require.Equal(t, "Standard", sku.Tier)
	require.True(t, res.SKU.HasValue())
}

func TestArmField_ExpressionString(t *testing.T) {
	// Bicep conditional expressions compile to ARM expression strings.
	input := `{"identity":` +
		`"[if(equals(parameters('id'), ''),` +
		` createObject('type', 'SystemAssigned'),` +
		` createObject('type', 'UserAssigned'))]"}`
	var res armTemplateResource
	require.NoError(t, json.Unmarshal([]byte(input), &res))

	// Typed parse should fail gracefully — it's an expression string, not an object.
	_, ok := res.Identity.Value()
	require.False(t, ok)

	// Raw access should return the expression string.
	require.True(t, res.Identity.HasValue())
	require.Contains(t, string(res.Identity.Raw()), "[if(equals(")
}

func TestArmField_Null(t *testing.T) {
	input := `{"sku": null}`
	var res armTemplateResource
	require.NoError(t, json.Unmarshal([]byte(input), &res))

	require.False(t, res.SKU.HasValue())
	_, ok := res.SKU.Value()
	require.False(t, ok)
}

func TestArmField_Absent(t *testing.T) {
	input := `{"type": "Microsoft.Web/sites"}`
	var res armTemplateResource
	require.NoError(t, json.Unmarshal([]byte(input), &res))

	require.False(t, res.SKU.HasValue())
	require.False(t, res.Identity.HasValue())
	require.False(t, res.Tags.HasValue())
	require.Nil(t, res.SKU.Raw())
}

func TestArmField_Tags(t *testing.T) {
	input := `{"tags": {"env": "dev", "team": "platform"}}`
	var res armTemplateResource
	require.NoError(t, json.Unmarshal([]byte(input), &res))

	tags, ok := res.Tags.Value()
	require.True(t, ok)
	require.Equal(t, "dev", tags["env"])
	require.Equal(t, "platform", tags["team"])
}

func TestArmField_TagsExpression(t *testing.T) {
	input := `{"tags": "[variables('tags')]"}`
	var res armTemplateResource
	require.NoError(t, json.Unmarshal([]byte(input), &res))

	_, ok := res.Tags.Value()
	require.False(t, ok)
	require.True(t, res.Tags.HasValue())
	require.Contains(t, string(res.Tags.Raw()), "variables('tags')")
}

func TestArmField_RoundTrip(t *testing.T) {
	input := `{"type":"Microsoft.Web/sites","sku":{"name":"S1"},"identity":{"type":"SystemAssigned"}}`
	var res armTemplateResource
	require.NoError(t, json.Unmarshal([]byte(input), &res))

	data, err := json.Marshal(res)
	require.NoError(t, err)

	var res2 armTemplateResource
	require.NoError(t, json.Unmarshal(data, &res2))

	sku, ok := res2.SKU.Value()
	require.True(t, ok)
	require.Equal(t, "S1", sku.Name)

	id, ok := res2.Identity.Value()
	require.True(t, ok)
	require.Equal(t, "SystemAssigned", id.Type)
}

func TestArmField_OmitZero(t *testing.T) {
	// Absent armField fields should be omitted from marshaled JSON via omitzero.
	res := armTemplateResource{Type: "Microsoft.Web/sites", APIVersion: "2020-06-01", Name: "test"}
	data, err := json.Marshal(res)
	require.NoError(t, err)

	raw := string(data)
	require.NotContains(t, raw, "sku")
	require.NotContains(t, raw, "tags")
	require.NotContains(t, raw, "identity")
	require.NotContains(t, raw, "zones")
	require.Contains(t, raw, `"type":"Microsoft.Web/sites"`)
}

func TestAnalyzeResources(t *testing.T) {
	tests := []struct {
		name               string
		resources          []armTemplateResource
		hasRoleAssignments bool
	}{
		{
			name:               "empty resources",
			resources:          nil,
			hasRoleAssignments: false,
		},
		{
			name: "no role assignments",
			resources: []armTemplateResource{
				{Type: "Microsoft.Storage/storageAccounts"},
				{Type: "Microsoft.Web/sites"},
			},
			hasRoleAssignments: false,
		},
		{
			name: "has role assignments",
			resources: []armTemplateResource{
				{Type: "Microsoft.Storage/storageAccounts"},
				{Type: "Microsoft.Authorization/roleAssignments"},
			},
			hasRoleAssignments: true,
		},
		{
			name: "case insensitive match",
			resources: []armTemplateResource{
				{Type: "microsoft.authorization/roleassignments"},
			},
			hasRoleAssignments: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			props := analyzeResources(tt.resources)
			require.Equal(t, tt.hasRoleAssignments, props.HasRoleAssignments)
		})
	}
}

func TestHasBicepParameterOverrides_UsesEffectiveEnvironment(t *testing.T) {
	t.Run("inheritedShellOverride", func(t *testing.T) {
		t.Setenv("BICEP_PARAMETERS_OVERRIDES", `{"siteName":"shell-override"}`)
		require.True(t, hasBicepParameterOverrides(nil))
	})

	t.Run("explicitEnvironmentOverridesInheritedValue", func(t *testing.T) {
		t.Setenv("BICEP_PARAMETERS_OVERRIDES", `{"siteName":"shell-override"}`)
		require.False(t, hasBicepParameterOverrides([]string{"BICEP_PARAMETERS_OVERRIDES="}))
	})

	t.Run("trailingCommaIsPotentiallyActive", func(t *testing.T) {
		require.True(t, hasBicepParameterOverrides([]string{
			`BICEP_PARAMETERS_OVERRIDES={"siteName":"override",}`,
		}))
	})

	t.Run("lastExplicitValueWins", func(t *testing.T) {
		require.False(t, hasBicepParameterOverrides([]string{
			`BICEP_PARAMETERS_OVERRIDES={"siteName":"first"}`,
			"BICEP_PARAMETERS_OVERRIDES=",
		}))
		require.True(t, hasBicepParameterOverrides([]string{
			"BICEP_PARAMETERS_OVERRIDES=",
			`BICEP_PARAMETERS_OVERRIDES={"siteName":"last"}`,
		}))
	})
}

func TestDescribeSnapshotFailure(t *testing.T) {
	const secret = "secret-from-bicep-diagnostic"

	t.Run("bicepExitReportsOnlyTheExitCode", func(t *testing.T) {
		err := fmt.Errorf("failed running bicep snapshot: %w", exec.NewExitError(
			osexec.ExitError{}, "bicep", "", secret, true))
		got := describeSnapshotFailure(&exec.ExitError{ExitCode: 3, Cmd: "bicep"})
		require.Equal(t, "bicep exited with code 3", got)
		require.NotContains(t, describeSnapshotFailure(err), secret)
	})

	t.Run("snapshotCommandFailureShowsSanitizedRetry", func(t *testing.T) {
		err := &biceptool.BicepCommandError{
			Executable:  "/opt/bicep/bicep",
			Command:     "snapshot",
			SourceFile:  "main.bicepparam",
			ExitCode:    3,
			HasExitCode: true,
		}
		got := describeSnapshotFailure(err)
		require.Contains(t, got, "/opt/bicep/bicep")
		require.Contains(t, got, "Retry locally")
		require.NotContains(t, got, secret)
	})

	t.Run("localFileFailureKeepsItsCause", func(t *testing.T) {
		err := fmt.Errorf("creating temporary bicepparam file: %w",
			&fs.PathError{Op: "open", Path: "/work/azd-validation-1.bicepparam", Err: syscall.EACCES})
		got := describeSnapshotFailure(err)
		require.Contains(t, got, `"open"`)
		require.Contains(t, got, syscall.EACCES.Error())
		require.NotContains(t, got, "/work")
	})

	t.Run("systemErrorIsReported", func(t *testing.T) {
		err := fmt.Errorf("restricting access: %w", syscall.EACCES)
		require.Contains(t, describeSnapshotFailure(err), syscall.EACCES.Error())
	})

	t.Run("typedStagingFailureUsesSafeReason", func(t *testing.T) {
		err := &biceptool.SnapshotStagingError{
			Stage:  "creating private Bicep snapshot directory",
			Reason: "required filesystem security checks could not be completed",
			Cause:  errors.New(secret),
		}
		got := describeSnapshotFailure(err)
		require.Contains(t, got, "filesystem security checks")
		require.NotContains(t, got, secret)
	})

	t.Run("unknownErrorsAreWithheld", func(t *testing.T) {
		require.Equal(t, "details withheld", describeSnapshotFailure(errors.New(secret)))
	})
}
