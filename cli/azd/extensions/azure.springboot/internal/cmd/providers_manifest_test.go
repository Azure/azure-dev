// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

func TestConfigureExtensionHostMatchesManifest(t *testing.T) {
	manifestPath := filepath.Join("..", "..", "extension.yaml")
	configure := func(host *azdext.ExtensionHost) {
		configureExtensionHost(host, false)
	}
	require.NoError(t, azdext.VerifyProvidersMatchManifest(configure, manifestPath))

	host := azdext.NewExtensionHost(nil)
	configure(host)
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
