// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package bicep

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/azure/azure-dev/cli/azd/pkg/osutil"
	"github.com/azure/azure-dev/cli/azd/test/mocks"
	"github.com/azure/azure-dev/cli/azd/test/mocks/mockinput"
)

func TestNewBicepCli(t *testing.T) {
	configRoot := t.TempDir()
	t.Setenv("AZD_CONFIG_DIR", configRoot)

	mockContext := mocks.NewMockContext(t.Context())

	mockContext.HttpClient.When(func(request *http.Request) bool {
		return request.Method == http.MethodGet && request.URL.Host == "downloads.bicep.azure.com"
	}).Respond(&http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewBufferString("this is bicep")),
	})

	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return strings.Contains(args.Cmd, "bicep") && len(args.Args) == 1 && args.Args[0] == "--version"
	}).Respond(exec.NewRunResult(
		0,
		fmt.Sprintf("Bicep CLI version %s (abcdef0123)", Version.String()),
		"",
	))

	cli := newCliWithTransporter(
		mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient,
	)
	err := cli.ensureInstalledOnce(*mockContext.Context)
	require.NoError(t, err)
	require.NotNil(t, cli)

	require.Equal(t, 2, len(mockContext.Console.SpinnerOps()))

	require.Equal(t, mockinput.SpinnerOp{
		Op:      mockinput.SpinnerOpShow,
		Message: "Downloading Bicep",
		Format:  input.Step,
	}, mockContext.Console.SpinnerOps()[0])

	require.Equal(t, mockinput.SpinnerOp{
		Op:      mockinput.SpinnerOpStop,
		Message: "Downloading Bicep",
		Format:  input.StepDone,
	}, mockContext.Console.SpinnerOps()[1])

	bicepPath, err := azdBicepPath()
	require.NoError(t, err)

	contents, err := os.ReadFile(bicepPath)
	require.NoError(t, err)

	require.Equal(t, []byte("this is bicep"), contents)
}

func TestNewBicepCliWillUpgrade(t *testing.T) {
	const OLD_FILE_CONTENTS = "this is OLD bicep"
	const NEW_FILE_CONTENTS = "this is NEW bicep"

	configRoot := t.TempDir()
	t.Setenv("AZD_CONFIG_DIR", configRoot)

	bicepPath, err := azdBicepPath()
	require.NoError(t, err)

	err = os.MkdirAll(filepath.Dir(bicepPath), osutil.PermissionDirectory)
	require.NoError(t, err)

	err = os.WriteFile(bicepPath, []byte(OLD_FILE_CONTENTS), osutil.PermissionExecutableFile)
	require.NoError(t, err)

	mockContext := mocks.NewMockContext(t.Context())

	mockContext.HttpClient.When(func(request *http.Request) bool {
		return request.Method == http.MethodGet && request.URL.Host == "downloads.bicep.azure.com"
	}).Respond(&http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewBufferString(NEW_FILE_CONTENTS)),
	})

	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return strings.Contains(args.Cmd, "bicep") && len(args.Args) == 1 && args.Args[0] == "--version"
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		contents, err := os.ReadFile(bicepPath)
		if err != nil {
			return exec.NewRunResult(-1, "", "couldn't read bicep file"), err
		}

		switch string(contents) {
		case OLD_FILE_CONTENTS:
			return exec.NewRunResult(0, "Bicep CLI version 0.0.1 (badbadbad1)", ""), nil
		case NEW_FILE_CONTENTS:
			return exec.NewRunResult(0, fmt.Sprintf("Bicep CLI version %s (abcdef0123)", Version.String()), ""), nil
		}

		return exec.NewRunResult(-1, "", "unexpected bicep file contents"), err
	})

	cli := newCliWithTransporter(
		mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient,
	)
	err = cli.ensureInstalledOnce(*mockContext.Context)
	require.NoError(t, err)
	require.NotNil(t, cli)

	require.Equal(t, 2, len(mockContext.Console.SpinnerOps()))

	require.Equal(t, mockinput.SpinnerOp{
		Op:      mockinput.SpinnerOpShow,
		Message: "Updating Bicep",
		Format:  input.Step,
	}, mockContext.Console.SpinnerOps()[0])

	require.Equal(t, mockinput.SpinnerOp{
		Op:      mockinput.SpinnerOpStop,
		Message: "Updating Bicep",
		Format:  input.StepDone,
	}, mockContext.Console.SpinnerOps()[1])

	contents, err := os.ReadFile(bicepPath)
	require.NoError(t, err)

	require.Equal(t, []byte(NEW_FILE_CONTENTS), contents)
}

func Test_preferMuslBicep(t *testing.T) {
	tests := []struct {
		name     string
		hasMusl  bool
		hasGlibc bool
		want     bool
	}{
		{
			name:     "musl preferred",
			hasMusl:  true,
			hasGlibc: false,
			want:     true,
		},
		{
			name:     "glibc preferred",
			hasMusl:  false,
			hasGlibc: true,
			want:     false,
		},
		{
			name:     "both available",
			hasMusl:  true,
			hasGlibc: true,
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockStat := func(name string) (os.FileInfo, error) {
				if tt.hasMusl && name == "/lib/ld-musl-x86_64.so.1" {
					return &fakeFileInfo{}, nil
				}
				if tt.hasGlibc && name == "/lib/x86_64-linux-gnu/libc.so.6" {
					return &fakeFileInfo{}, nil
				}

				return nil, os.ErrNotExist
			}
			got := preferMuslBicep(mockStat)
			assert.Equal(t, tt.want, got)
		})
	}
}

type fakeFileInfo struct {
}

func (f *fakeFileInfo) Name() string {
	return ""
}

func (f *fakeFileInfo) Size() int64 {
	return 0
}

func (f *fakeFileInfo) Mode() os.FileMode {
	return 0
}

func (f *fakeFileInfo) ModTime() time.Time {
	return time.Time{}
}

func (f *fakeFileInfo) IsDir() bool {
	return false
}

func (f *fakeFileInfo) Sys() any {
	return nil
}

// writeFakeBicep creates a fake bicep executable at a temp path and returns the path.
// It also sets AZD_BICEP_TOOL_PATH so ensureInstalled picks it up without downloading.
func writeFakeBicep(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	name := "bicep"
	if filepath.Separator == '\\' {
		name = "bicep.exe"
	}
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, []byte("fake"), 0o600))
	t.Setenv("AZD_BICEP_TOOL_PATH", p)
	// Also give a config dir so azdBicepPath never complains if queried elsewhere.
	t.Setenv("AZD_CONFIG_DIR", t.TempDir())
	return p
}

func TestNewCli(t *testing.T) {
	t.Parallel()

	mockContext := mocks.NewMockContext(t.Context())
	cli := NewCli(mockContext.Console, mockContext.CommandRunner)
	require.NotNil(t, cli)
	require.NotNil(t, cli.runner)
	require.NotNil(t, cli.console)
	require.NotNil(t, cli.transporter)
}

func TestEnsureInstalled_ToolPathOverride(t *testing.T) {
	p := writeFakeBicep(t)

	mockContext := mocks.NewMockContext(t.Context())
	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)

	require.NoError(t, cli.ensureInstalledOnce(*mockContext.Context))
	require.Equal(t, p, cli.path)
	// No download spinner because override short-circuits.
	require.Equal(t, 0, len(mockContext.Console.SpinnerOps()))
}

func TestBuild_SuccessAndError(t *testing.T) {
	tests := []struct {
		name       string
		runErr     error
		runStdout  string
		runStderr  string
		wantErr    bool
		wantOutput string
		wantLint   string
	}{
		{
			name:       "success",
			runStdout:  `{"$schema":"arm"}`,
			runStderr:  `{"version":"2.1.0","runs":[{"results":[{"ruleId":"BCP037","level":"warning"}]}]}`,
			wantOutput: `{"$schema":"arm"}`,
			wantLint:   "BCP037",
		},
		{
			name:       "success-clean-sarif",
			runStdout:  `{"$schema":"arm"}`,
			runStderr:  `{"version":"2.1.0","runs":[{"results":[]}]}`,
			wantOutput: `{"$schema":"arm"}`,
			wantLint:   "",
		},
		{
			name:    "failure",
			runErr:  errors.New("bicep exploded"),
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			writeFakeBicep(t)

			mockContext := mocks.NewMockContext(t.Context())
			var capturedArgs exec.RunArgs
			mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
				return len(args.Args) >= 1 && args.Args[0] == "build"
			}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
				capturedArgs = args
				if tc.runErr != nil {
					return exec.NewRunResult(1, "", tc.runErr.Error()), tc.runErr
				}
				return exec.NewRunResult(0, tc.runStdout, tc.runStderr), nil
			})

			cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
			res, err := cli.Build(t.Context(), "main.bicep")
			if tc.wantErr {
				require.Error(t, err)
				require.Contains(t, err.Error(), "failed running bicep build")
				var commandErr *BicepCommandError
				require.ErrorAs(t, err, &commandErr)
				require.Equal(t, 1, commandErr.ExitCode)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantOutput, res.Compiled)
			require.Equal(t, tc.wantLint, res.LintErr)
			require.Equal(t, []string{
				"build", "main.bicep", "--stdout", "--diagnostics-format", "sarif",
			}, capturedArgs.Args)
		})
	}
}

func TestBuild_EnsureInstalledError(t *testing.T) {
	t.Setenv("AZD_BICEP_TOOL_PATH", "")
	// Force azdBicepPath failure by clearing config dir and disabling download.
	// Instead, force download failure using an HTTP 500.
	t.Setenv("AZD_CONFIG_DIR", t.TempDir())

	mockContext := mocks.NewMockContext(t.Context())
	mockContext.HttpClient.When(func(request *http.Request) bool {
		return request.URL.Host == "downloads.bicep.azure.com"
	}).RespondFn(func(request *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(bytes.NewReader(nil))}, nil
	})

	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	_, err := cli.Build(t.Context(), "main.bicep")
	require.Error(t, err)
	require.Contains(t, err.Error(), "ensuring bicep is installed")
}

func TestBuildBicepParam_SuccessAndError(t *testing.T) {
	tests := []struct {
		name      string
		fail      bool
		env       []string
		wantOut   string
		wantErrLn string
	}{
		{name: "success-no-env", wantOut: "compiled", wantErrLn: ""},
		{name: "success-with-env", env: []string{"FOO=bar", "BAZ=qux"}, wantOut: "compiled2"},
		{name: "failure", fail: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			writeFakeBicep(t)

			mockContext := mocks.NewMockContext(t.Context())
			var capturedArgs exec.RunArgs
			mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
				return len(args.Args) >= 1 && args.Args[0] == "build-params"
			}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
				capturedArgs = args
				if tc.fail {
					return exec.NewRunResult(1, "", "nope"), errors.New("bad")
				}
				return exec.NewRunResult(0, tc.wantOut, tc.wantErrLn), nil
			})

			cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
			res, err := cli.BuildBicepParam(t.Context(), "main.bicepparam", tc.env)
			if tc.fail {
				require.Error(t, err)
				require.Contains(t, err.Error(), "failed running bicep build-params")
				var commandErr *BicepCommandError
				require.ErrorAs(t, err, &commandErr)
				require.Equal(t, 1, commandErr.ExitCode)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantOut, res.Compiled)
			require.Equal(t, []string{
				"build-params", "main.bicepparam", "--stdout", "--diagnostics-format", "sarif",
			}, capturedArgs.Args)
			if tc.env != nil {
				require.Equal(t, tc.env, capturedArgs.Env)
			}
		})
	}
}

func TestBuildBicepParam_DisablesDebugLoggingForEnvironmentDiagnostics(t *testing.T) {
	t.Setenv("CUSTOM_SECRET", "do-not-log")
	writeFakeBicep(t)
	mockContext := mocks.NewMockContext(t.Context())
	var capturedDebugLogging *bool
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return len(args.Args) > 0 && args.Args[0] == "build-params"
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		capturedDebugLogging = args.DebugLogging
		return exec.NewRunResult(1, "", "BCPxxx: expected int but got 'do-not-log'"), errors.New("compiler failed")
	})

	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	_, err := cli.BuildBicepParam(t.Context(), "main.bicepparam", nil)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "do-not-log")
	require.NotContains(t, err.Error(), "type mismatch")
	require.NotNil(t, capturedDebugLogging)
	require.False(t, *capturedDebugLogging,
		"Bicep diagnostics can contain inherited environment values and must never be debug logged")
}

func TestBuildBicepParam_DisablesDebugLoggingWithInheritedParameterOverrides(t *testing.T) {
	t.Setenv("BICEP_PARAMETERS_OVERRIDES", `{"secret":"do-not-log"}`)
	writeFakeBicep(t)
	mockContext := mocks.NewMockContext(t.Context())
	var capturedDebugLogging *bool
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return len(args.Args) > 0 && args.Args[0] == "build-params"
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		capturedDebugLogging = args.DebugLogging
		return exec.NewRunResult(1, "", "type mismatch: supplied value do-not-log"), errors.New(
			"compiler failed: type mismatch: supplied value do-not-log")
	})

	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	_, err := cli.BuildBicepParam(t.Context(), "main.bicepparam", nil)
	require.Error(t, err)
	require.NotNil(t, capturedDebugLogging)
	require.False(t, *capturedDebugLogging,
		"inherited parameter overrides must disable debug logging even when env is nil")
}

func TestBuildBicepParam_DisablesDebugLoggingWithParameterOverrides(t *testing.T) {
	writeFakeBicep(t)
	mockContext := mocks.NewMockContext(t.Context())
	var capturedDebugLogging *bool
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return len(args.Args) > 0 && args.Args[0] == "build-params"
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		capturedDebugLogging = args.DebugLogging
		return exec.NewRunResult(1, "", "type mismatch: supplied value do-not-log"), errors.New(
			"compiler failed: type mismatch: supplied value do-not-log")
	})

	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	_, err := cli.BuildBicepParam(t.Context(), "main.bicepparam", []string{
		"BICEP_PARAMETERS_OVERRIDES={\"secret\":\"do-not-log\"}",
	})
	require.Error(t, err)
	require.NotNil(t, capturedDebugLogging)
	require.False(t, *capturedDebugLogging,
		"compiler diagnostics may echo override values and must not be debug logged")
}

func TestSnapshotOptionsBuilder(t *testing.T) {
	t.Parallel()

	inputEnv := []string{"CUSTOM_SITE_NAME=login-demo"}
	opts := NewSnapshotOptions().
		WithMode("validate").
		WithTenantID("tid").
		WithSubscriptionID("sid").
		WithResourceGroup("rg").
		WithLocation("eastus2").
		WithDeploymentName("dep").
		WithEnv(inputEnv)

	// Mutating the caller slice should not affect SnapshotOptions.
	inputEnv[0] = "MUTATED=1"

	require.Equal(t, "validate", opts.Mode)
	require.Equal(t, "tid", opts.TenantID)
	require.Equal(t, "sid", opts.SubscriptionID)
	require.Equal(t, "rg", opts.ResourceGroup)
	require.Equal(t, "eastus2", opts.Location)
	require.Equal(t, "dep", opts.DeploymentName)
	require.Equal(t, []string{"CUSTOM_SITE_NAME=login-demo"}, opts.Env)

	// NewSnapshotOptions returns zero value.
	zero := NewSnapshotOptions()
	require.Equal(t, SnapshotOptions{}, zero)
}

func TestSnapshot_Success_AllOptionsAppendedAndFileRead(t *testing.T) {
	writeFakeBicep(t)

	dir := t.TempDir()
	paramFile := filepath.Join(dir, "main.bicepparam")
	require.NoError(t, os.WriteFile(paramFile, []byte("param"), 0o600))
	snapshotFile := filepath.Join(dir, "main.snapshot.json")

	mockContext := mocks.NewMockContext(t.Context())
	var capturedArgs []string
	var capturedEnv []string
	var capturedDebugLogging *bool
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return len(args.Args) >= 1 && args.Args[0] == "snapshot"
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		capturedArgs = args.Args
		capturedEnv = args.Env
		capturedDebugLogging = args.DebugLogging
		// The output must already exist with private permissions before Bicep writes it.
		output := strings.TrimSuffix(args.Args[1], filepath.Ext(args.Args[1])) + ".snapshot.json"
		info, statErr := os.Stat(output)
		require.NoError(t, statErr)
		if runtime.GOOS != "windows" {
			require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		}
		require.NoError(t, os.WriteFile(output, []byte(`{"snap":true}`), 0o600))
		return exec.NewRunResult(0, "", ""), nil
	})

	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	opts := NewSnapshotOptions().
		WithMode("overwrite").
		WithTenantID("tid").
		WithSubscriptionID("sid").
		WithResourceGroup("rg").
		WithLocation("eastus").
		WithDeploymentName("dep").
		WithEnv([]string{"CUSTOM_SITE_NAME=login-demo", "AZURE_PRINCIPAL_ID=principal-123"})

	data, err := cli.Snapshot(t.Context(), paramFile, opts)
	require.NoError(t, err)
	require.Equal(t, []byte(`{"snap":true}`), data)
	require.Equal(t, []string{"CUSTOM_SITE_NAME=login-demo", "AZURE_PRINCIPAL_ID=principal-123"}, capturedEnv)
	require.NotNil(t, capturedDebugLogging, "Bicep debug logging must be disabled regardless of the command runner default")
	require.False(t, *capturedDebugLogging)

	// Ensure all flags were forwarded.
	joined := strings.Join(capturedArgs, " ")
	for _, exp := range []string{
		"snapshot", capturedArgs[1],
		"--mode overwrite",
		"--tenant-id tid",
		"--subscription-id sid",
		"--resource-group rg",
		"--location eastus",
		"--deployment-name dep",
	} {
		require.Contains(t, joined, exp)
	}

	// File should have been removed.
	_, statErr := os.Stat(snapshotFile)
	require.True(t, os.IsNotExist(statErr), "snapshot file should have been removed")
}

func TestSnapshot_ValidateModeCopiesExistingBaseline(t *testing.T) {
	writeFakeBicep(t)
	dir := t.TempDir()
	paramFile := filepath.Join(dir, "main.bicepparam")
	require.NoError(t, os.WriteFile(paramFile, []byte("using './main.bicep'\n"), 0o600))
	baselineFile := filepath.Join(dir, "main.snapshot.json")
	baseline := []byte(`{"baseline":"expected"}`)
	require.NoError(t, os.WriteFile(baselineFile, baseline, 0o600))

	mockContext := mocks.NewMockContext(t.Context())
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return len(args.Args) > 0 && args.Args[0] == "snapshot"
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		require.Contains(t, args.Args, "validate")
		temporaryBaseline := strings.TrimSuffix(args.Args[1], filepath.Ext(args.Args[1])) + ".snapshot.json"
		copied, err := os.ReadFile(temporaryBaseline)
		require.NoError(t, err)
		require.Equal(t, baseline, copied, "validate mode must receive the original baseline beside its temporary input")
		return exec.NewRunResult(0, "", ""), nil
	})

	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	data, err := cli.Snapshot(t.Context(), paramFile, NewSnapshotOptions().WithMode("validate"))
	require.NoError(t, err)
	require.Equal(t, baseline, data)
	original, err := os.ReadFile(baselineFile)
	require.NoError(t, err)
	require.Equal(t, baseline, original, "validate mode must not modify the original baseline")
}

func TestSnapshot_PreservesExistingBaseline(t *testing.T) {
	writeFakeBicep(t)
	dir := t.TempDir()
	paramFile := filepath.Join(dir, "main.bicepparam")
	paramContent := []byte("using './main.bicep'\nparam name = 'safe'\n")
	require.NoError(t, os.WriteFile(paramFile, paramContent, 0o600))
	baselineFile := filepath.Join(dir, "main.snapshot.json")
	baseline := []byte(`{"baseline":"must survive"}`)
	require.NoError(t, os.WriteFile(baselineFile, baseline, 0o600))

	mockContext := mocks.NewMockContext(t.Context())
	var snapshotInput string
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return len(args.Args) > 0 && args.Args[0] == "snapshot"
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		snapshotInput = args.Args[1]
		require.NotEqual(t, paramFile, snapshotInput, "existing baseline must use a temporary input copy")
		require.NotEqual(t, filepath.Dir(paramFile), filepath.Dir(snapshotInput),
			"snapshot staging must not use the mutable project workspace")
		copiedContent, err := os.ReadFile(snapshotInput)
		require.NoError(t, err)
		expectedContent, rewriteErr := rewriteBicepParamUsingPath(paramContent, paramFile, filepath.Dir(snapshotInput))
		require.NoError(t, rewriteErr)
		require.Equal(t, expectedContent, copiedContent, "private copy must use an absolute template reference")
		output := strings.TrimSuffix(snapshotInput, filepath.Ext(snapshotInput)) + ".snapshot.json"
		require.NoError(t, os.WriteFile(output, []byte(`{"generated":true}`), 0o600))
		return exec.NewRunResult(0, "", ""), nil
	})

	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	data, err := cli.Snapshot(t.Context(), paramFile, NewSnapshotOptions())
	require.NoError(t, err)
	require.Equal(t, []byte(`{"generated":true}`), data)
	gotBaseline, err := os.ReadFile(baselineFile)
	require.NoError(t, err)
	require.Equal(t, baseline, gotBaseline, "existing snapshot baseline must remain byte-for-byte unchanged")
	_, err = os.Stat(snapshotInput)
	require.True(t, os.IsNotExist(err), "temporary parameter copy must be removed")
	_, err = os.Stat(filepath.Dir(snapshotInput))
	require.True(t, os.IsNotExist(err), "private staging directory must be removed")
}

func TestSnapshot_Success_NoOptions(t *testing.T) {
	writeFakeBicep(t)

	dir := t.TempDir()
	paramFile := filepath.Join(dir, "main.bicepparam")
	require.NoError(t, os.WriteFile(paramFile, []byte("param"), 0o600))

	mockContext := mocks.NewMockContext(t.Context())
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return len(args.Args) >= 1 && args.Args[0] == "snapshot"
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		// Only "snapshot" and a same-directory temporary filename, no other flags or env overrides.
		require.Len(t, args.Args, 2)
		require.Equal(t, "snapshot", args.Args[0])
		require.NotEqual(t, paramFile, args.Args[1])
		require.Nil(t, args.Env)
		output := strings.TrimSuffix(args.Args[1], filepath.Ext(args.Args[1])) + ".snapshot.json"
		require.NoError(t, os.WriteFile(output, []byte("x"), 0o600))
		return exec.NewRunResult(0, "", ""), nil
	})

	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	data, err := cli.Snapshot(t.Context(), paramFile, NewSnapshotOptions())
	require.NoError(t, err)
	require.Equal(t, []byte("x"), data)
}

func TestSnapshot_CommandFails(t *testing.T) {
	writeFakeBicep(t)
	dir := t.TempDir()
	paramFile := filepath.Join(dir, "main.bicepparam")
	require.NoError(t, os.WriteFile(paramFile, []byte("param"), 0o600))

	mockContext := mocks.NewMockContext(t.Context())
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return len(args.Args) >= 1 && args.Args[0] == "snapshot"
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		return exec.NewRunResult(1, "", "compiler echoed snapshot-secret"), errors.New("exit 1: compiler echoed snapshot-secret")
	})

	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	_, err := cli.Snapshot(t.Context(), paramFile, NewSnapshotOptions())
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed running bicep snapshot")
	require.NotContains(t, err.Error(), "snapshot-secret")
	var commandErr *BicepCommandError
	require.ErrorAs(t, err, &commandErr)
	require.Equal(t, 1, commandErr.ExitCode)
}

func TestSnapshot_MissingSnapshotFile(t *testing.T) {
	writeFakeBicep(t)
	dir := t.TempDir()
	paramFile := filepath.Join(dir, "main.bicepparam")
	require.NoError(t, os.WriteFile(paramFile, []byte("param"), 0o600))

	mockContext := mocks.NewMockContext(t.Context())
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return len(args.Args) >= 1 && args.Args[0] == "snapshot"
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		// Don't create the file.
		return exec.NewRunResult(0, "", ""), nil
	})

	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	_, err := cli.Snapshot(t.Context(), paramFile, NewSnapshotOptions())
	require.Error(t, err)
	require.Contains(t, err.Error(), "reading snapshot file")
}

func TestVersion_ParseFailure(t *testing.T) {
	writeFakeBicep(t)

	mockContext := mocks.NewMockContext(t.Context())
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return len(args.Args) == 1 && args.Args[0] == "--version"
	}).Respond(exec.NewRunResult(0, "not a version string", ""))

	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	_, err := cli.version(t.Context())
	require.Error(t, err)
}

func TestVersion_RunnerFailure(t *testing.T) {
	writeFakeBicep(t)

	mockContext := mocks.NewMockContext(t.Context())
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return len(args.Args) == 1 && args.Args[0] == "--version"
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		return exec.NewRunResult(1, "", "err"), errors.New("failed")
	})

	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	_, err := cli.version(t.Context())
	require.Error(t, err)
}

func TestEnsureInstalled_VersionCheckFailure(t *testing.T) {
	configRoot := t.TempDir()
	t.Setenv("AZD_CONFIG_DIR", configRoot)
	// Ensure override is not set.
	t.Setenv("AZD_BICEP_TOOL_PATH", "")

	mockContext := mocks.NewMockContext(t.Context())
	mockContext.HttpClient.When(func(request *http.Request) bool {
		return request.URL.Host == "downloads.bicep.azure.com"
	}).Respond(&http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewBufferString("bicep-bytes")),
	})
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return len(args.Args) == 1 && args.Args[0] == "--version"
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		return exec.NewRunResult(1, "", "boom"), errors.New("fail")
	})

	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	err := cli.ensureInstalledOnce(*mockContext.Context)
	require.Error(t, err)
	require.Contains(t, err.Error(), "checking bicep version")
}

func TestDownloadBicep_HttpError(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "bicep.out")

	mockContext := mocks.NewMockContext(t.Context())
	mockContext.HttpClient.When(func(request *http.Request) bool {
		return request.URL.Host == "downloads.bicep.azure.com"
	}).Respond(&http.Response{
		StatusCode: http.StatusTeapot,
		Body:       io.NopCloser(bytes.NewReader(nil)),
	})

	err := downloadBicep(t.Context(), mockContext.HttpClient, Version, target)
	require.Error(t, err)
	require.Contains(t, err.Error(), "http error")
}

func TestDownloadBicep_TransportError(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "bicep.out")

	mockContext := mocks.NewMockContext(t.Context())
	mockContext.HttpClient.When(func(request *http.Request) bool {
		return true
	}).SetNonRetriableError(fmt.Errorf("network is down"))

	err := downloadBicep(t.Context(), mockContext.HttpClient, Version, target)
	require.Error(t, err)
	require.Contains(t, err.Error(), "network is down")
}

func TestRunStep_ActionFailure(t *testing.T) {
	mockContext := mocks.NewMockContext(t.Context())
	err := runStep(*mockContext.Context, mockContext.Console, "Working", func() error {
		return errors.New("oh no")
	})
	require.Error(t, err)
	ops := mockContext.Console.SpinnerOps()
	require.Equal(t, 2, len(ops))
	// The last op must be the failed-stop.
	require.Equal(t, "Working", ops[1].Message)
}

func TestAzdBicepPath(t *testing.T) {
	t.Setenv("AZD_CONFIG_DIR", t.TempDir())
	p, err := azdBicepPath()
	require.NoError(t, err)
	require.NotEmpty(t, p)
	require.True(t, strings.HasSuffix(p, "bicep") || strings.HasSuffix(p, "bicep.exe"))
}

func TestNewBicepCommandError_PreservesTypedProcessFailuresWithoutOutput(t *testing.T) {
	const secret = "compiler-secret-value"
	var command *osexec.Cmd
	if runtime.GOOS == "windows" {
		command = osexec.Command("cmd", "/c", "exit", "7")
	} else {
		command = osexec.Command("sh", "-c", "exit 7")
	}
	processRunErr := command.Run()
	var osExitErr *osexec.ExitError
	require.ErrorAs(t, processRunErr, &osExitErr)
	processErr := exec.NewExitError(*osExitErr, "bicep", secret, secret, true)
	commandErr := newBicepCommandError(
		"/home/user/.azd/bin/bicep", "build", "/workspace/modules/main.bicep",
		exec.NewRunResult(7, secret, secret), processErr, true,
	)

	require.NotContains(t, commandErr.Error(), secret)
	require.Contains(t, commandErr.Error(), "main.bicep")
	require.Contains(t, commandErr.Error(), "Retry locally with")
	require.Contains(t, commandErr.Error(), "/home/user/.azd/bin/bicep")
	require.Contains(t, commandErr.Error(), "'build'")
	require.Contains(t, commandErr.Error(), "'/workspace/modules/main.bicep'")
	require.Equal(t, 1, strings.Count(commandErr.Error(), "exit code 7"), "exit code should appear only once")
	var typedErr *exec.ExitError
	require.ErrorAs(t, commandErr, &typedErr)
	require.Equal(t, 7, typedErr.ExitCode)
	require.NotContains(t, typedErr.Error(), secret)

	launchErr := &osexec.Error{Name: "bicep", Err: osexec.ErrNotFound}
	commandErr = newBicepCommandError(
		"/home/user/.azd/bin/bicep", "build", "/workspace/main.bicep", exec.RunResult{}, launchErr, true,
	)
	var typedLaunchErr *osexec.Error
	require.ErrorAs(t, commandErr, &typedLaunchErr)
	require.Equal(t, launchErr, typedLaunchErr)
}

func TestNewBicepCommandError_SnapshotDoesNotParsePlainTextAsSARIF(t *testing.T) {
	const secret = `{"version":"2.1.0","runs":[{"results":[{"ruleId":"BCP999","message":{"text":"resolved-secret"}}]}]}`
	commandErr := newBicepCommandError(
		"/home/user/.azd/bin/bicep", "snapshot", "/workspace/main.bicepparam",
		exec.NewRunResult(1, "", secret), errors.New("exit status 1"), false,
	)
	require.NotContains(t, commandErr.Error(), "resolved-secret")
	require.NotContains(t, commandErr.Error(), "BCP999")
	require.Contains(t, commandErr.Error(), "private copy")
	require.NotContains(t, commandErr.Error(), "diagnostics-format")
}

func TestSafeBicepSourceIdentifier(t *testing.T) {
	require.Equal(t, "main.bicep", safeBicepSourceIdentifier("/workspace/modules/main.bicep"))
	require.Equal(t, "bad_name_.bicep", safeBicepSourceIdentifier("/workspace/bad name!.bicep"))
	require.Empty(t, safeBicepSourceIdentifier(""))
}

func TestSafeBicepDiagnosticSummaries(t *testing.T) {
	const secret = "resolved-secret-value"
	sarif := fmt.Sprintf(
		`{"version":"2.1.0","runs":[{"results":[{"ruleId":"BCP037",`+
			`"level":"error","message":{"text":%q},`+
			`"locations":[{"physicalLocation":{"artifactLocation":{"uri":"modules/main.bicep"},`+
			`"region":{"startLine":9,"charOffset":5}}}]}]}]}`,
		secret)
	summaries := safeBicepDiagnosticSummaries(sarif)
	require.Equal(t, []string{"BCP037 in main.bicep at line 9, column 5"}, summaries)
	require.NotContains(t, strings.Join(summaries, " "), secret)
}

func TestSafeBicepDiagnosticSummaries_RetainsUnusedParameterIdentity(t *testing.T) {
	sarif := `{"version":"2.1.0","runs":[{"results":[` +
		`{"ruleId":"no-unused-params","message":{"text":"Parameter 'principalId' is declared but never used."}},` +
		`{"ruleId":"no-unused-params","message":{"text":"Parameter 'applicationName' is declared but never used."}}]}]}`
	summaries := safeBicepDiagnosticSummaries(sarif)
	require.Equal(t, []string{
		"no-unused-params for parameter principalId",
		"no-unused-params for parameter applicationName",
	}, summaries)
}

func TestExtractBicepSARIF(t *testing.T) {
	const warningReport = `{"version":"2.1.0","runs":[{"results":[{"ruleId":"BCP037","level":"warning"}]}]}`
	tests := []struct {
		name   string
		stderr string
		want   string
	}{
		{name: "clean report", stderr: `{"version":"2.1.0","runs":[{"results":[]}]}`},
		{name: "warning report", stderr: warningReport, want: warningReport},
		{
			name:   "preamble before report",
			stderr: "Experimental feature warning: this may change.\n" + warningReport,
			want:   warningReport,
		},
		{name: "non-SARIF JSON before report", stderr: `{"notice":"experimental"}` + "\n" + warningReport, want: warningReport},
		{name: "plain text only", stderr: "Warning BCP037: not structured"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, extractBicepSARIF(tc.stderr))
		})
	}
}

func TestBuildBicepParam_FailedCompilerOutputIsNotReturned(t *testing.T) {
	writeFakeBicep(t)
	mockContext := mocks.NewMockContext(t.Context())
	const secret = "environment-derived-secret"
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return len(args.Args) > 0 && args.Args[0] == "build-params"
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		diagnostics := fmt.Sprintf(
			`{"version":"2.1.0","runs":[{"results":[{"ruleId":"BCP037",`+
				`"level":"error","message":{"text":%q},`+
				`"locations":[{"physicalLocation":{"region":{"startLine":9,"charOffset":5}}}]}]}]}`,
			secret)
		return exec.NewRunResult(1, "", diagnostics), errors.New("compiler echoed " + secret)
	})
	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	_, err := cli.BuildBicepParam(t.Context(), "main.bicepparam", nil)
	require.Error(t, err)
	require.NotContains(t, err.Error(), secret)
	require.NotContains(t, err.Error(), "compiler echoed")
	require.Contains(t, err.Error(), "BCP037 at line 9, column 5")
	var commandErr *BicepCommandError
	require.ErrorAs(t, err, &commandErr)
	require.Equal(t, 1, commandErr.ExitCode)
}

func TestLogSafeBicepWarnings_RedactsDiagnosticText(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	logSafeBicepWarnings("{\"runs\":[{\"results\":[{\"ruleId\":\"BCP037\",\"level\":\"warning\"," +
		"\"message\":{\"text\":\"secret-value-is-not-allowed\"},\"locations\":[{\"physicalLocation\":" +
		"{\"region\":{\"startLine\":12,\"charOffset\":7}}}]}]}]}")
	log.SetOutput(previous)

	logged := output.String()
	require.Contains(t, logged, "Bicep warning BCP037 at line 12, column 7")
	require.NotContains(t, logged, "secret-value-is-not-allowed")
	require.NotContains(t, logged, "/tmp/main.bicep")
}

func TestBuildBicepParam_LogsOnlySafeWarningMetadata(t *testing.T) {
	writeFakeBicep(t)
	mockContext := mocks.NewMockContext(t.Context())
	const secret = "resolved-environment-secret"
	mockContext.CommandRunner.When(func(args exec.RunArgs, command string) bool {
		return len(args.Args) > 0 && args.Args[0] == "build-params"
	}).RespondFn(func(args exec.RunArgs) (exec.RunResult, error) {
		diagnostics := fmt.Sprintf(
			"{\"version\":\"2.1.0\",\"runs\":[{\"results\":[{\"ruleId\":\"BCP037\",\"level\":\"warning\","+
				"\"message\":{\"text\":%q},\"locations\":[{\"physicalLocation\":"+
				"{\"region\":{\"startLine\":8,\"charOffset\":4}}}]}]}]}", secret)
		return exec.NewRunResult(0, `{"templateJson":"{}","parametersJson":"{}"}`, diagnostics), nil
	})

	cli := newCliWithTransporter(mockContext.Console, mockContext.CommandRunner, mockContext.HttpClient)
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	_, err := cli.BuildBicepParam(t.Context(), "main.bicepparam", []string{"APP_SECRET=" + secret})
	log.SetOutput(previous)
	require.NoError(t, err)
	require.Contains(t, output.String(), "Bicep warning BCP037 at line 8, column 4")
	require.NotContains(t, output.String(), secret)
	require.NotContains(t, output.String(), "/tmp/main.bicepparam")
}

func TestLogSafeBicepWarnings_PreservesLinterRuleIDs(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	logSafeBicepWarnings("{\"runs\":[{\"results\":[{\"ruleId\":\"no-unused-params\",\"level\":\"warning\"," +
		"\"message\":{\"text\":\"Parameter secret-value is declared but never used.\"}," +
		"\"locations\":[{\"physicalLocation\":{\"region\":{\"startLine\":3,\"charOffset\":7}}}]}]}]}")
	log.SetOutput(previous)

	logged := output.String()
	require.Contains(t, logged, "Bicep warning no-unused-params at line 3, column 7")
	require.NotContains(t, logged, "secret-value")
}

func TestLogSafeBicepWarnings_OmitsUnstructuredText(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	logSafeBicepWarnings("Warning BCP037: environment-secret-value")
	log.SetOutput(previous)

	require.Empty(t, output.String())
}

func TestRewriteBicepParamUsingPath_UsesPrivateRelativeTemplatePath(t *testing.T) {
	dir := t.TempDir()
	paramFile := filepath.Join(dir, "params", "main.bicepparam")
	require.NoError(t, os.MkdirAll(filepath.Dir(paramFile), 0o700))
	content := []byte(
		"/*\nusing 'ignored-block.bicep'\n*/\n// using 'ignored.bicep'\n" +
			"using '../infra/main.bicep'\nparam name = 'value'\n",
	)
	got, err := rewriteBicepParamUsingPath(content, paramFile, filepath.Join(dir, "private"))
	require.NoError(t, err)
	relative, relErr := filepath.Rel(filepath.Join(dir, "private"), filepath.Join(dir, "infra", "main.bicep"))
	require.NoError(t, relErr)
	require.Contains(t, string(got), "using '"+filepath.ToSlash(relative)+"'")
	require.Contains(t, string(got), "param name = 'value'")
	require.Contains(t, string(got), "using 'ignored-block.bicep'")
	require.Contains(t, string(got), "// using 'ignored.bicep'")
	require.Equal(t, `folder\'s\\template\${name}.bicep`,
		escapeBicepStringLiteral(`folder's\template${name}.bicep`))
}
