// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package azdcli

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCLITelemetryEnvironment(t *testing.T) {
	const helperEnv = "AZDCLI_TELEMETRY_TEST_HELPER"
	if os.Getenv(helperEnv) == "1" {
		t.Logf("telemetry=%s", os.Getenv("AZURE_DEV_COLLECT_TELEMETRY"))
		return
	}

	t.Setenv(helperEnv, "1")
	t.Setenv("AZURE_DEV_COLLECT_TELEMETRY", "yes")
	executable, err := os.Executable()
	require.NoError(t, err)

	tests := []struct {
		name            string
		env             []string
		enableTelemetry bool
		want            string
	}{
		{name: "inherited opt-in is overridden", want: "no"},
		{
			name: "custom opt-in is overridden",
			env:  []string{helperEnv + "=1", "AZURE_DEV_COLLECT_TELEMETRY=yes"},
			want: "no",
		},
		{name: "isolated environment", env: []string{helperEnv + "=1"}, want: "no"},
		{
			name:            "explicit opt-in overrides opt-out",
			env:             []string{helperEnv + "=1", "AZURE_DEV_COLLECT_TELEMETRY=no"},
			enableTelemetry: true,
			want:            "yes",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cli := &CLI{T: t, AzdPath: executable, Env: tt.env, EnableTelemetry: tt.enableTelemetry}
			result, err := cli.RunCommandWithStdIn(t.Context(), "", "-test.run=^TestCLITelemetryEnvironment$", "-test.v")
			require.NoError(t, err)
			require.Contains(t, result.Stdout, "telemetry="+tt.want)
		})
	}
}
