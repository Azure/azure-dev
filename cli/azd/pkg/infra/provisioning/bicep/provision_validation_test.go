// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/azure"
	"github.com/azure/azure-dev/cli/azd/pkg/environment"
	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/infra/provisioning"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/bicep"
	"github.com/azure/azure-dev/cli/azd/test/mocks"
	"github.com/stretchr/testify/require"
)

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

func TestProvisionValidation_ForwardsAzdEnvAndPreservesExistingSnapshot(t *testing.T) {
	tests := []struct {
		name              string
		envValues         map[string]string
		curPrincipal      provisioning.CurrentPrincipalIdProvider
		wantEnvContains   []string
		wantEnvNotContain []string
	}{
		{
			name: "injects principal id from curPrincipal when unset in env",
			envValues: map[string]string{
				environment.SubscriptionIdEnvVarName: "SUBSCRIPTION_ID",
				environment.LocationEnvVarName:       "westus2",
				environment.EnvNameEnvVarName:        "dev-env",
				"CUSTOM_PARAM_VAR":                   "hello",
			},
			curPrincipal: &mockCurrentPrincipal{id: "resolved-principal-id"},
			wantEnvContains: []string{
				"AZURE_SUBSCRIPTION_ID=SUBSCRIPTION_ID",
				"AZURE_LOCATION=westus2",
				"AZURE_ENV_NAME=dev-env",
				"CUSTOM_PARAM_VAR=hello",
				"AZURE_PRINCIPAL_ID=resolved-principal-id",
			},
		},
		{
			name: "preserves principal id from env without overriding",
			envValues: map[string]string{
				environment.SubscriptionIdEnvVarName: "SUBSCRIPTION_ID",
				environment.LocationEnvVarName:       "westus2",
				environment.PrincipalIdEnvVarName:    "env-principal-id",
			},
			curPrincipal: &mockCurrentPrincipal{err: errors.New("should not be called")},
			wantEnvContains: []string{
				"AZURE_SUBSCRIPTION_ID=SUBSCRIPTION_ID",
				"AZURE_LOCATION=westus2",
				"AZURE_PRINCIPAL_ID=env-principal-id",
			},
		},
		{
			name: "tolerates nil curPrincipal",
			envValues: map[string]string{
				environment.SubscriptionIdEnvVarName: "SUBSCRIPTION_ID",
				environment.LocationEnvVarName:       "westus2",
			},
			curPrincipal: nil,
			wantEnvContains: []string{
				"AZURE_SUBSCRIPTION_ID=SUBSCRIPTION_ID",
				"AZURE_LOCATION=westus2",
			},
			wantEnvNotContain: []string{
				"AZURE_PRINCIPAL_ID=",
			},
		},
		{
			name: "tolerates curPrincipal error without failing local validation",
			envValues: map[string]string{
				environment.SubscriptionIdEnvVarName: "SUBSCRIPTION_ID",
				environment.LocationEnvVarName:       "westus2",
			},
			curPrincipal: &mockCurrentPrincipal{err: errors.New("not logged in")},
			wantEnvContains: []string{
				"AZURE_SUBSCRIPTION_ID=SUBSCRIPTION_ID",
				"AZURE_LOCATION=westus2",
			},
			wantEnvNotContain: []string{
				"AZURE_PRINCIPAL_ID=",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AZD_CONFIG_DIR", t.TempDir())
			t.Setenv("AZD_BICEP_TOOL_PATH", "mock-bicep")

			mockContext := mocks.NewMockContext(t.Context())
			provider := &BicepProvider{
				env:                 environment.NewWithValues("dev-env", tt.envValues),
				console:             mockContext.Console,
				bicepCli:            bicep.NewCli(mockContext.Console, mockContext.CommandRunner),
				subscriptionManager: warningSubscriptionResolver{},
				serviceLocator:      mockContext.Container,
				curPrincipal:        tt.curPrincipal,
			}

			infraDir := filepath.Join(t.TempDir(), "infra")
			require.NoError(t, os.MkdirAll(infraDir, 0o755))
			paramFile := filepath.Join(infraDir, "main.bicepparam")
			require.NoError(t, os.WriteFile(
				paramFile,
				[]byte("using './main.bicep'\nparam location = readEnvironmentVariable('AZURE_LOCATION')\n"),
				0o600,
			))
			committedSnapshot := filepath.Join(infraDir, "main.snapshot.json")
			committedBytes := []byte(`{"committed":true}`)
			require.NoError(t, os.WriteFile(committedSnapshot, committedBytes, 0o600))

			var capturedEnv []string
			snapshotBytes, err := json.Marshal(snapshotResult{
				PredictedResources: []armTemplateResource{
					{
						Type:       "Microsoft.Storage/storageAccounts",
						Name:       "stvalidname",
						APIVersion: "2023-01-01",
						Location:   "westus2",
					},
				},
			})
			require.NoError(t, err)

			mockContext.CommandRunner.When(func(args exec.RunArgs, _ string) bool {
				return len(args.Args) >= 2 && args.Args[0] == "snapshot"
			}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
				capturedEnv = args.Env
				outFile := strings.TrimSuffix(args.Args[1], filepath.Ext(args.Args[1])) + ".snapshot.json"
				return exec.NewRunResult(0, "", ""), os.WriteFile(outFile, snapshotBytes, 0o600)
			})

			raw := azure.RawArmTemplate(
				`{"$schema":"x","contentVersion":"1.0",` +
					`"resources":[{"type":"Microsoft.Storage/storageAccounts",` +
					`"name":"stvalidname","apiVersion":"2023-01-01"}]}`,
			)
			valCtx, canceled, err := provider.traceLocalProvisionValidation(
				t.Context(), nil, paramFile, raw, azure.ArmParameters{}, false,
			)
			require.NoError(t, err)
			require.False(t, canceled)
			require.NotNil(t, valCtx)
			require.Len(t, valCtx.SnapshotResources, 1)

			for _, want := range tt.wantEnvContains {
				require.Contains(t, capturedEnv, want)
			}
			joinedEnv := strings.Join(capturedEnv, "\n")
			for _, unwanted := range tt.wantEnvNotContain {
				require.NotContains(t, joinedEnv, unwanted)
			}

			// Verify committed main.snapshot.json was never overwritten or deleted, and no temp files remain.
			afterBytes, readErr := os.ReadFile(committedSnapshot)
			require.NoError(t, readErr)
			require.Equal(t, committedBytes, afterBytes)

			entries, dirErr := os.ReadDir(infraDir)
			require.NoError(t, dirErr)
			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			require.ElementsMatch(t, []string{"main.bicepparam", "main.snapshot.json"}, names)
		})
	}
}
