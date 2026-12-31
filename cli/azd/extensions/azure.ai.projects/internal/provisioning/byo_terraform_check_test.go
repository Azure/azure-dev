// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package provisioning

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/synthesis"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateBYOAKSTerraformProjectMarkerGate(t *testing.T) {
	cases := []struct {
		name, marker, feature, wantCode string
		unsetFeature                    bool
		serviceEnv                      bool
	}{
		{name: "marker missing"},
		{name: "ordinary marker", marker: synthesis.FoundryTerraformV1},
		{name: "ordinary CRLF marker", marker: "terraform-v1\r\n"},
		{name: "Bicep marker", marker: synthesis.FoundryBicepV1},
		{name: "Bicep CRLF marker", marker: "bicep-v1\r\n"},
		{
			name: "unsupported marker", marker: "terraform-byo-aks-v2\n",
			wantCode: exterrors.CodeInvalidServiceConfig,
		},
		{
			name: "BYO enabled", marker: synthesis.FoundryTerraformBYOAKSV1,
			feature: "true",
		},
		{
			name: "BYO CRLF enabled", marker: "terraform-byo-aks-v1\r\n",
			feature: "true",
		},
		{
			name: "BYO disabled", marker: synthesis.FoundryTerraformBYOAKSV1,
			feature: "false", wantCode: exterrors.CodeFeatureNotEnabled,
		},
		{
			name: "BYO unset", marker: synthesis.FoundryTerraformBYOAKSV1,
			unsetFeature: true, wantCode: exterrors.CodeFeatureNotEnabled,
		},
		{
			name: "service env cannot enable", marker: synthesis.FoundryTerraformBYOAKSV1,
			unsetFeature: true, serviceEnv: true, wantCode: exterrors.CodeFeatureNotEnabled,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(synthesis.BYOAKSEnvVar, tt.feature)
			if tt.unsetFeature {
				require.NoError(t, os.Unsetenv(synthesis.BYOAKSEnvVar))
			}
			root := t.TempDir()
			if tt.marker != "" {
				require.NoError(t, os.MkdirAll(filepath.Join(root, "infra"), 0o750))
				require.NoError(t, os.WriteFile(
					filepath.Join(root, "infra", synthesis.FoundryTerraformMarker),
					[]byte(tt.marker),
					0o600,
				))
			}
			project := &azdext.ProjectConfig{Path: root}
			if tt.serviceEnv {
				project.Services = map[string]*azdext.ServiceConfig{
					"project": {
						Host: FoundryProjectHost,
						Environment: map[string]string{
							synthesis.BYOAKSEnvVar: "true",
						},
					},
				}
			}

			err := ValidateBYOAKSTerraformProject(project)
			if tt.wantCode == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			local, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected structured error, got %T: %v", err, err)
			assert.Equal(t, tt.wantCode, local.Code)
		})
	}
}

func TestValidateBYOAKSTerraformProjectUsesOnDiskSnapshot(t *testing.T) {
	t.Setenv(synthesis.BYOAKSEnvVar, "true")
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "azure.yaml"), []byte(`name: snapshot
infra:
  layers:
    - name: moved
      provider: terraform
services:
  project:
    host: azure.ai.project
    network:
      peSubnet: {vnet: changed-after-export, name: endpoints}
`), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "infra"), 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "infra", synthesis.FoundryTerraformMarker),
		[]byte(synthesis.FoundryTerraformBYOAKSV1),
		0o600,
	))

	require.NoError(t, ValidateBYOAKSTerraformProject(&azdext.ProjectConfig{Path: root}))
}

func TestValidateBYOAKSTerraformProjectRejectsUnreadableMarker(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(
		filepath.Join(root, "infra", synthesis.FoundryTerraformMarker),
		0o750,
	))
	err := ValidateBYOAKSTerraformProject(&azdext.ProjectConfig{Path: root})
	require.ErrorContains(t, err, "read BYO AKS Terraform marker")
}

func TestValidateBYOAKSTerraformProjectAllowsExternalInfraSymlinkWithoutMarker(t *testing.T) {
	root := t.TempDir()
	externalInfra := t.TempDir()
	if err := os.Symlink(externalInfra, filepath.Join(root, "infra")); err != nil {
		t.Skipf("create external infrastructure symlink: %v", err)
	}

	require.NoError(t, ValidateBYOAKSTerraformProject(&azdext.ProjectConfig{Path: root}))
}

func TestValidateBYOAKSTerraformProjectWithoutPathSkips(t *testing.T) {
	require.NoError(t, ValidateBYOAKSTerraformProject(nil))
	require.NoError(t, ValidateBYOAKSTerraformProject(&azdext.ProjectConfig{}))
}

func TestBYOAKSTerraformCheckFailureIsBlocking(t *testing.T) {
	err := exterrors.Compatibility(
		exterrors.CodeFeatureNotEnabled,
		"preview feature disabled",
		"set the process environment switch",
	)
	response := byoAKSTerraformCheckFailure(err)
	require.Len(t, response.Results, 1)
	assert.Equal(t, BYOAKSTerraformRuleID, response.Results[0].DiagnosticId)
	assert.Equal(t, azdext.ValidationCheckSeverity_VALIDATION_CHECK_SEVERITY_ERROR,
		response.Results[0].Severity)
	assert.Equal(t, "set the process environment switch", response.Results[0].Suggestion)
}
