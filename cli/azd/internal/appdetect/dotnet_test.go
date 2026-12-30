// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package appdetect

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/osutil"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/dotnet"
	"github.com/azure/azure-dev/cli/azd/test/mocks"
	"github.com/stretchr/testify/require"
)

func TestDotNetDetector_DetectProject(t *testing.T) {
	tests := []struct {
		name       string
		properties string
		runErr     error
		skip       string // the reason, empty if the project is detected
	}{
		{
			name:       "web app",
			properties: `{"RuntimeIdentifier":"","UseWPF":"","UseWindowsForms":""}`,
		},
		{
			name:       "desktop frameworks turned off",
			properties: `{"RuntimeIdentifier":"linux-x64","UseWPF":"false","UseWindowsForms":"false"}`,
		},
		{
			name:       "browser-wasm",
			properties: `{"RuntimeIdentifier":"browser-wasm","UseWPF":"","UseWindowsForms":""}`,
			skip:       "it is a browser-wasm project",
		},
		{
			name:       "WPF",
			properties: `{"RuntimeIdentifier":"","UseWPF":"true","UseWindowsForms":""}`,
			skip:       "it needs the Windows desktop runtime",
		},
		{
			name:       "Windows Forms",
			properties: `{"RuntimeIdentifier":"","UseWPF":"","UseWindowsForms":"True"}`,
			skip:       "it needs the Windows desktop runtime",
		},
		{
			// for example, the .NET SDK is not installed
			name:   "properties not available",
			runErr: errors.New("dotnet failed"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range []string{"app.csproj", "Program.cs"} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, osutil.PermissionFile))
			}
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)

			mockCtx := mocks.NewMockContext(t.Context())
			mockCtx.CommandRunner.When(func(args exec.RunArgs, command string) bool {
				return args.Cmd == "dotnet" && args.Args[0] == "msbuild"
			}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
				// msbuild returns only the properties that it is asked for
				require.Contains(t, args.Args, "--getProperty:RuntimeIdentifier,UseWPF,UseWindowsForms")
				return exec.NewRunResult(0, `{"Properties":`+tt.properties+`}`, ""), tt.runErr
			})

			detector := &dotNetDetector{dotnetCli: dotnet.NewCli(mockCtx.CommandRunner)}
			project, err := detector.DetectProject(*mockCtx.Context, dir, entries)

			if tt.skip != "" {
				require.ErrorIs(t, err, filepath.SkipDir)
				require.ErrorContains(t, err, filepath.Join(dir, "app.csproj")+" cannot be hosted: "+tt.skip)
				require.Nil(t, project)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, project)
			require.Equal(t, DotNet, project.Language)
		})
	}
}
