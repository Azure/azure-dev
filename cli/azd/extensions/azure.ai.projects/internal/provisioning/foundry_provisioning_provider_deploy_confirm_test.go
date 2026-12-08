// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package provisioning

import (
	"encoding/json"
	"errors"
	"strconv"
	"testing"

	"azure.ai.projects/internal/exterrors"
	"azure.ai.projects/synthesis"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDeployAccountPurgeConfirmation(t *testing.T) {
	t.Setenv(synthesis.ACRReuseEnvVar, "false")
	saved, err := json.Marshal(accountPurgeRecord{
		Version: 1, EnvironmentName: "test",
		ResourceGroupID: "/subscriptions/target-sub/resourceGroups/target-rg",
		Accounts: []accountPurgeTarget{{
			ResourceID: "/subscriptions/target-sub/resourceGroups/target-rg/providers/" +
				"Microsoft.CognitiveServices/accounts/cog-native",
			Name: "cog-native", Location: "westus",
		}},
		ACRBinding: &synthesis.ACRBinding{
			Version: 1, Mode: "create", RegistryResourceID: offlineRegistryID,
			ProjectResourceID: offlineProjectID, PrincipalID: "previous-project-principal", DeploymentSalt: "previous",
		},
	})
	require.NoError(t, err)

	for _, tt := range []struct {
		name                       string
		noRecord, noPrompt, accept bool
		promptErr                  error
		wantCode                   string
	}{
		{name: "no record", noRecord: true, noPrompt: true},
		{name: "default No and decline", wantCode: exterrors.CodeCancelled},
		{
			name: "cancellation", promptErr: status.Error(codes.Canceled, "user cancelled"),
			wantCode: exterrors.CodeCancelled,
		},
		{name: "no prompt", noPrompt: true, wantCode: exterrors.CodeInvalidServiceConfig},
		{
			name: "prompt required", promptErr: status.Error(codes.FailedPrecondition, "prompt required: no terminal"),
			wantCode: exterrors.CodeInvalidServiceConfig,
		},
		{name: "explicit acceptance", accept: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AZD_NO_PROMPT", strconv.FormatBool(tt.noPrompt))
			p, fake := offlineBYOProvider(t)
			env := &resolveEnvStubEnvServer{config: map[string][]byte{}}
			if !tt.noRecord {
				env.config[accountPurgeConfigKey] = saved
			}
			prompt := &destroyConfirmStubPromptServer{confirmValue: tt.accept, confirmErr: tt.promptErr}
			p.azdClient = newResolveEnvTestClient(t, env, prompt)

			result, err := p.Deploy(t.Context(), func(string) {})

			if tt.wantCode != "" {
				require.Error(t, err)
				require.Nil(t, result)
				local, ok := errors.AsType[*azdext.LocalError](err)
				require.True(t, ok, "expected a structured error, got %v", err)
				assert.Equal(t, tt.wantCode, local.Code)
				if tt.wantCode == exterrors.CodeInvalidServiceConfig {
					assert.Equal(t, azdext.LocalErrorCategoryValidation, local.Category)
					assert.Contains(t, local.Suggestion, "azd down --purge")
					assert.Contains(t, local.Suggestion, "azd env config unset "+accountPurgeConfigKey)
				}
				assert.Empty(t, fake.requests, "rejection must precede Foundry resource preparation")
				assert.Zero(t, fake.writes, "rejection must not change Azure resources")
				assert.Empty(t, env.set)
			} else {
				require.NoError(t, err)
				require.NotNil(t, result)
				require.NotNil(t, result.Deployment)
				assert.Equal(t, 1, fake.writes, "provisioning must continue")
			}
			if tt.noRecord || tt.noPrompt {
				assert.Zero(t, prompt.confirmN)
			} else {
				assert.Equal(t, 1, prompt.confirmN)
				require.NotNil(t, prompt.lastDefault)
				assert.False(t, *prompt.lastDefault, "confirmation must default to No")
			}
			if tt.noRecord {
				assert.NotContains(t, env.config, accountPurgeConfigKey)
			} else {
				assert.Equal(t, saved, env.config[accountPurgeConfigKey], "the recovery record must remain unchanged")
			}
			assert.Zero(t, env.configSetN)
			assert.Zero(t, env.configUnsetN)
			assert.Nil(t, p.accountPurge, "provisioning must not load teardown recovery state")
			assert.Nil(t, p.acrBinding, "provisioning must not import the saved registry binding")
		})
	}
}
