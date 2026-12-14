// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/azure"
	"github.com/stretchr/testify/require"
)

func TestSnapshotParameterSafety(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, template string
		params         azure.ArmParameters
		unsafe         bool
	}{
		{"plain value", `{"parameters":{"name":{"type":"string"}}}`,
			azure.ArmParameters{"name": {Value: "synthetic"}}, false},
		{"secure string case-insensitive", `{"parameters":{"Secret":{"type":"secureString"}}}`,
			azure.ArmParameters{"secret": {Value: "synthetic"}}, true},
		{"secure object", `{"parameters":{"p":{"type":"secureObject"}}}`,
			azure.ArmParameters{"p": {Value: map[string]string{"fixture": "example"}}}, true},
		{"secure literal default", `{"parameters":{"p":{"type":"securestring","defaultValue":"synthetic"}}}`,
			nil, true},
		{"no populated secure value", `{"parameters":{"p":{"type":"securestring","defaultValue":null}}}`,
			nil, false},
		{"secure reference with escaped name",
			`{"parameters":{"p":{"$ref":"#/definitions/a~1b"}},"definitions":{"a/b":{"type":"secureObject"}}}`,
			azure.ArmParameters{"p": {Value: map[string]string{"fixture": "example"}}}, true},
		{"nested secure array",
			`{"parameters":{"p":{"type":"object","properties":{` +
				`"children":{"type":"array","items":{"type":"securestring"}}}}}`,
			azure.ArmParameters{"p": {Value: map[string]any{"children": []string{"synthetic"}}}}, true},
		{"unknown ref", `{"parameters":{"p":{"$ref":"#/definitions/missing"}}}`,
			azure.ArmParameters{"p": {Value: "synthetic"}}, true},
		{"undeclared populated input", `{"parameters":{}}`,
			azure.ArmParameters{"p": {Value: "synthetic"}}, true},
		{"only key vault reference", `{"parameters":{"p":{"type":"securestring"}}}`,
			azure.ArmParameters{"p": {KeyVaultReference: &azure.KeyVaultParameterReference{}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			template := azure.RawArmTemplate(tc.template)
			if tc.unsafe {
				path, cleanup, err := stageSnapshot(template, tc.params)
				require.ErrorIs(t, err, errUnsafeSnapshotParameters)
				require.Empty(t, path)
				require.Nil(t, cleanup)
			} else {
				require.NoError(t, checkSnapshotParameterSafety(template, tc.params))
			}
		})
	}
}
