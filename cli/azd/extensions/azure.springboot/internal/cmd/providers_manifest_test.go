// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"azurespringboot/internal/validation"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

func TestConfigureExtensionHostMatchesManifest(t *testing.T) {
	manifestPath := filepath.Join("..", "..", "extension.yaml")
	require.NoError(t, azdext.VerifyProvidersMatchManifest(configureExtensionHost, manifestPath))

	// #nosec G304 -- fixed relative path to extension manifest in test
	manifestBytes, err := os.ReadFile(filepath.Clean(manifestPath))
	require.NoError(t, err)
	var manifest struct {
		Capabilities []string `yaml:"capabilities"`
	}
	require.NoError(t, yaml.Unmarshal(manifestBytes, &manifest))
	require.Contains(t, manifest.Capabilities, "validation-provider")

	checks := validationCheckRegistrations(nil, nil)
	require.Len(t, checks, 1)
	require.Equal(t, azdext.ValidationCheckTypeArmProvision, checks[0].CheckType)
	require.Equal(t, validation.ResourceCompatibilityRuleID, checks[0].RuleID)
	require.NotNil(t, checks[0].Factory)
	require.NotNil(t, checks[0].Factory())

	host := azdext.NewExtensionHost(nil)
	configureExtensionHost(host)
	require.Len(t, host.ServiceTargets(), 1)
	require.Equal(t, "springbootapp", host.ServiceTargets()[0].Host)
	require.NotEqual(t, "azure.springboot", host.ServiceTargets()[0].Host)

	root := NewRootCommand()
	for _, sub := range root.Commands() {
		require.True(t, sub.Hidden, "unexpected public subcommand %q on provider-only extension", sub.Name())
	}
	versionSub, _, err := root.Find([]string{"version"})
	require.NoError(t, err)
	require.Equal(t, "version", versionSub.Name())
	require.True(t, versionSub.Hidden)
}
