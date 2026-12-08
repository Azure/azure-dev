// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"azureaiagent/internal/exterrors"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	contracts "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type initDebuggerPromptServer struct {
	azdext.UnimplementedPromptServiceServer
	calls atomic.Int32
	err   error
}

func (s *initDebuggerPromptServer) Confirm(
	context.Context, *azdext.ConfirmRequest,
) (*azdext.ConfirmResponse, error) {
	s.calls.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	return &azdext.ConfirmResponse{Value: new(false)}, nil
}

type initTelemetryProjectServer struct {
	helpersProjectServer
	calls atomic.Int32
}

func (s *initTelemetryProjectServer) Get(
	ctx context.Context, req *azdext.EmptyRequest,
) (*azdext.GetProjectResponse, error) {
	s.calls.Add(1)
	return s.helpersProjectServer.Get(ctx, req)
}

func TestInitDebuggerAbortDoesNotReportParentProject(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "declined"},
		{name: "canceled", err: status.Error(codes.Canceled, "debugger prompt canceled")},
	} {
		t.Run(test.name, func(t *testing.T) {
			clearPreviewProcess(t)
			t.Setenv("AZD_EXEC_PROJECT_DIR", "")
			t.Setenv("AZD_NO_PROMPT", "false")
			parent := t.TempDir()
			// An explicit project directory bypasses the ancestor guard while the
			// telemetry guard still must not consult the host for a missing project.
			t.Setenv("AZD_EXEC_PROJECT_DIR", filepath.Join(parent, "missing"))
			manifest := "name: parent\nservices:\n  agent:\n    host: azure.ai.agent\n    kind: hosted\n    name: parent\n"
			path := writeReuseTestFile(t, parent, "azure.yaml", manifest)
			child := filepath.Join(parent, "child")
			require.NoError(t, os.Mkdir(child, 0o700))
			t.Chdir(child)

			project := &initTelemetryProjectServer{helpersProjectServer: helpersProjectServer{
				project: &azdext.ProjectConfig{Path: parent, Services: map[string]*azdext.ServiceConfig{
					"agent": inlineAgentService(t, "agent", "parent"),
				}},
			}}
			prompts := &initDebuggerPromptServer{err: test.err}
			capture := &operationTelemetryServer{}
			server := grpc.NewServer()
			azdext.RegisterProjectServiceServer(server, project)
			azdext.RegisterPromptServiceServer(server, prompts)
			azdext.RegisterAiModelServiceServer(server, &initAuthOrderingAiServer{})
			contracts.RegisterTelemetryServiceServer(server, capture)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			done := make(chan error, 1)
			go func() { done <- server.Serve(listener) }()
			t.Cleanup(func() { server.Stop(); require.NoError(t, <-done) })
			t.Setenv("AZD_SERVER", listener.Addr().String())
			t.Setenv("AZD_EXT_DEBUG", "true")

			root := NewRootCommand()
			preRun := root.PersistentPreRunE
			root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
				// Avoid opening the process-lifetime debug log in the temporary directory.
				require.NoError(t, os.Setenv("AZD_EXT_DEBUG", ""))
				defer func() { require.NoError(t, os.Setenv("AZD_EXT_DEBUG", "true")) }()
				return preRun(cmd, args)
			}
			root.SetOut(&bytes.Buffer{})
			root.SetErr(&bytes.Buffer{})
			root.SetArgs([]string{"init"})
			require.NoError(t, root.ExecuteContext(t.Context()))
			require.EqualValues(t, 1, prompts.calls.Load())
			require.Zero(t, project.calls.Load())
			capture.mu.Lock()
			var names []string
			for _, event := range capture.events {
				names = append(names, event.EventName)
			}
			capture.mu.Unlock()
			require.NotContains(t, names, agentContextResolvedEvent)
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, manifest, string(content))
		})
	}
}

func TestProjectTelemetryRespectsOperationScope(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	parent := t.TempDir()
	writeReuseTestFile(t, parent, "azure.yaml", "name: parent\n")
	child := filepath.Join(parent, "child")
	require.NoError(t, os.Mkdir(child, 0o700))
	t.Chdir(child)
	project := &initTelemetryProjectServer{helpersProjectServer: helpersProjectServer{
		project: &azdext.ProjectConfig{Path: parent, Services: map[string]*azdext.ServiceConfig{
			"agent": inlineAgentService(t, "agent", "parent"),
		}},
	}}
	capture := &operationTelemetryServer{}
	server := grpc.NewServer()
	azdext.RegisterProjectServiceServer(server, project)
	contracts.RegisterTelemetryServiceServer(server, capture)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); require.NoError(t, <-done) })
	t.Setenv("AZD_SERVER", listener.Addr().String())

	reporter := newAgentContextReporter()
	reporter.reportProject(t.Context(), "init")
	require.Zero(t, project.calls.Load(), "init must not query the host without a local manifest")
	writeReuseTestFile(t, child, "azure.yml", "name: child\n")
	reporter.reportProject(t.Context(), "init")
	require.EqualValues(t, 1, project.calls.Load())
	capture.mu.Lock()
	eventCount := len(capture.events)
	capture.mu.Unlock()
	require.Zero(t, eventCount, "init must reject a parent project returned by the host")
	reporter.reportProject(t.Context(), "run")
	require.EqualValues(t, 2, project.calls.Load())
	capture.mu.Lock()
	defer capture.mu.Unlock()
	require.Len(t, capture.events, 1)
	require.Equal(t, agentContextResolvedEvent, capture.events[0].EventName)
	require.Equal(t, "run", capture.events[0].Attributes[agentOperationAttribute])
}

func TestInitProjectRootDoesNotWalkParents(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	parent := t.TempDir()
	writeReuseTestFile(t, parent, "azure.yaml", "name: parent\n")
	child := filepath.Join(parent, "child")
	require.NoError(t, os.Mkdir(child, 0o700))
	t.Chdir(child)
	_, err := getInitProject(t.Context(), nil)
	require.ErrorIs(t, err, azdext.ErrProjectNotFound)
	require.NoError(t, os.Mkdir(filepath.Join(child, "azure.yaml"), 0o700))
	_, err = initProjectRoot()
	require.ErrorIs(t, err, azdext.ErrProjectNotFound)
	writeReuseTestFile(t, child, "azure.yml", "name: child\n")
	root, err := initProjectRoot()
	require.NoError(t, err)
	require.True(t, sameInitSourceDirectory(child, root))
	t.Setenv("AZD_EXEC_PROJECT_DIR", parent)
	root, err = initProjectRoot()
	require.NoError(t, err)
	require.True(t, sameInitSourceDirectory(parent, root))
	t.Setenv("AZD_EXEC_PROJECT_DIR", filepath.Join(parent, "missing"))
	_, err = initProjectRoot()
	require.ErrorIs(t, err, azdext.ErrProjectNotFound)
}

func resolvedTempDir(t *testing.T) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return resolved
}

func TestValidateInitProjectLocation(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	root := resolvedTempDir(t)
	parent := filepath.Join(root, "project with spaces")
	child := filepath.Join(parent, "nested", "child")
	require.NoError(t, os.MkdirAll(child, 0o700))
	t.Chdir(child)
	require.NoError(t, validateInitProjectLocation())
	writeReuseTestFile(t, parent, "azure.yml", "name: parent\n")
	err := validateInitProjectLocation()
	local, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	require.Contains(t, local.Message, fmt.Sprintf("%q", parent))
	require.Contains(t, local.Suggestion, fmt.Sprintf("cd %q", parent))
	require.Contains(t, local.Suggestion, "azd ai agent add <name> --file <path>")
	require.Contains(t, local.Suggestion, fmt.Sprintf("outside %q", parent))
	t.Setenv("AZD_EXEC_PROJECT_DIR", filepath.Join(root, "explicit-missing"))
	require.NoError(t, validateInitProjectLocation())
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	writeReuseTestFile(t, child, "azure.yaml", "name: child\n")
	require.NoError(t, validateInitProjectLocation())
}

func TestInitAncestorGuardHonorsCwdFlag(t *testing.T) {
	clearPreviewProcess(t)
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	t.Setenv("AZD_CWD", "")
	parent := resolvedTempDir(t)
	writeReuseTestFile(t, parent, "azure.yaml", "name: parent\n")
	child := filepath.Join(parent, "child")
	require.NoError(t, os.Mkdir(child, 0o700))
	t.Chdir(parent)
	_, err := executeRoot(t, "init", "--cwd", child, "--no-prompt")
	local, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	require.Contains(t, local.Message, "cannot initialize in a subdirectory")
	require.Contains(t, local.Suggestion, fmt.Sprintf("%q", parent))
	require.NoFileExists(t, filepath.Join(child, "azure.yaml"))
}

func TestGetInitProjectRejectsHostParent(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	parent := t.TempDir()
	child := filepath.Join(parent, "child")
	require.NoError(t, os.Mkdir(child, 0o700))
	writeReuseTestFile(t, child, "azure.yaml", "name: child\n")
	t.Chdir(child)
	client := newHelpersTestAzdClient(t, &helpersProjectServer{project: &azdext.ProjectConfig{Path: parent}},
		&helpersPromptServer{})
	_, err := getInitProject(t.Context(), client)
	require.ErrorIs(t, err, azdext.ErrProjectNotFound)
}

func TestDetectProjectAgentServicesIgnoresParent(t *testing.T) {
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	parent := t.TempDir()
	manifest := "name: parent\nservices:\n  agent:\n    host: azure.ai.agent\n    kind: hosted\n    name: parent\n"
	path := writeReuseTestFile(t, parent, "azure.yaml", manifest)
	child := filepath.Join(parent, "child")
	require.NoError(t, os.Mkdir(child, 0o700))
	t.Chdir(child)
	// A nil client proves discovery does not even attempt the host request.
	detection, err := detectProjectAgentServices(t.Context(), nil)
	require.NoError(t, err)
	require.Empty(t, detection.services)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, manifest, string(content))
}

func TestInitInfraUsesCurrentManifestExtension(t *testing.T) {
	for _, name := range []string{"azure.yaml", "azure.yml"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("AZD_EXEC_PROJECT_DIR", "")
			root := t.TempDir()
			t.Chdir(root)
			manifest := "name: test\nservices:\n  project:\n    host: azure.ai.project\n"
			path := writeReuseTestFile(t, root, name, manifest)
			gate, err := resolveInfraGate("terraform")
			require.NoError(t, err)
			require.True(t, gate.standaloneEject)
			require.NoError(t, ejectInfraAfterInit(t.Context(), "terraform"))
			require.FileExists(t, filepath.Join(root, "infra", "main.tf"))
			updated, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Contains(t, string(updated), "provider: terraform")
			if name == "azure.yml" {
				require.NoFileExists(t, filepath.Join(root, "azure.yaml"))
			}
		})
	}
}

func TestReadProjectAzureYAMLPrefersYAML(t *testing.T) {
	root := t.TempDir()
	writeReuseTestFile(t, root, "azure.yml", "name: alternate\n")
	writeReuseTestFile(t, root, "azure.yaml", "name: preferred\n")
	content, err := readProjectAzureYAML(root)
	require.NoError(t, err)
	require.Equal(t, "name: preferred\n", string(content))
}

func TestInitBareNoPromptRejectsBeforeHostAndMutation(t *testing.T) {
	for _, test := range []struct {
		name, file string
		infra      bool
	}{
		{name: "empty"},
		{name: "source", file: "main.py"},
		{name: "readme", file: "README.md"},
		{name: "infra", infra: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("AZD_EXEC_PROJECT_DIR", "")
			t.Setenv("AZD_SERVER", "")
			parent := resolvedTempDir(t)
			content := []byte("name: parent\n")
			path := filepath.Join(parent, "azure.yaml")
			require.NoError(t, os.WriteFile(path, content, 0o600))
			child := filepath.Join(parent, "child")
			require.NoError(t, os.Mkdir(child, 0o700))
			t.Chdir(child)
			if test.file != "" {
				writeReuseTestFile(t, child, test.file, "unchanged\n")
			}
			before, err := os.ReadDir(child)
			require.NoError(t, err)
			command := newInitCommand(&azdext.ExtensionContext{NoPrompt: true})
			command.SetOut(&bytes.Buffer{})
			command.SetErr(&bytes.Buffer{})
			if test.infra {
				command.SetArgs([]string{"--infra"})
			} else {
				command.SetArgs([]string{})
			}
			err = command.Execute()
			local, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			require.Equal(t, exterrors.CodeInvalidParameter, local.Code)
			require.Contains(t, local.Message, "cannot initialize in a subdirectory")
			require.Contains(t, local.Suggestion, fmt.Sprintf("%q", parent))
			after, err := os.ReadDir(child)
			require.NoError(t, err)
			require.Equal(t, len(before), len(after))
			actual, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, content, actual)
		})
	}
}

func TestInitBareNoPromptWithoutAncestor(t *testing.T) {
	for _, file := range []string{"", "main.py", "README.md"} {
		t.Run(valueOrDefault(file, "empty"), func(t *testing.T) {
			t.Setenv("AZD_EXEC_PROJECT_DIR", "")
			t.Setenv("AZD_SERVER", "")
			root := t.TempDir()
			t.Chdir(root)
			if file != "" {
				writeReuseTestFile(t, root, file, "unchanged\n")
			}
			command := newInitCommand(&azdext.ExtensionContext{NoPrompt: true})
			command.SetOut(&bytes.Buffer{})
			command.SetErr(&bytes.Buffer{})
			command.SetArgs([]string{})
			err := command.Execute()
			local, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			require.Contains(t, local.Message, "non-interactive initialization requires")
			entries, readErr := os.ReadDir(root)
			require.NoError(t, readErr)
			if file == "" {
				require.Empty(t, entries)
			} else {
				require.Len(t, entries, 1)
				content, readErr := os.ReadFile(filepath.Join(root, file))
				require.NoError(t, readErr)
				require.Equal(t, "unchanged\n", string(content))
			}
		})
	}
}

func TestAgentMetadataOnlyInitSkipsHostEnvironment(t *testing.T) {
	root := NewRootCommand()
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetArgs([]string{"metadata"})
	require.NoError(t, root.Execute())
	var data struct {
		Commands []struct {
			Name   []string `json:"name"`
			Launch struct {
				NoAzdEnvironment bool `json:"noAzdEnvironment"`
			} `json:"launch"`
		} `json:"commands"`
	}
	require.NoError(t, json.Unmarshal(output.Bytes(), &data))
	found := false
	for _, command := range data.Commands {
		if len(command.Name) == 1 && command.Name[0] == "init" {
			found = true
			require.True(t, command.Launch.NoAzdEnvironment)
		} else {
			require.False(t, command.Launch.NoAzdEnvironment)
		}
	}
	require.True(t, found)
}

func TestInitFreshRoutesDoNotConsultParentProjectBeforeScaffolding(t *testing.T) {
	for _, test := range []struct {
		name     string
		args     []string
		noPrompt bool
	}{
		{name: "interactive bare"},
		{name: "interactive debug", args: []string{"--debug"}},
		{name: "bare no prompt", noPrompt: true},
		{name: "infra", args: []string{"--infra"}, noPrompt: true},
		{name: "template", args: []string{"-t", "missing-template.yaml"}, noPrompt: true},
		{name: "code", args: []string{"--src", ".", "--deploy-mode", "container"}, noPrompt: true},
		{name: "image", args: []string{"--image", "example.azurecr.io/agent:v1", "--agent-name", "agent"}, noPrompt: true},
		{name: "voice", args: []string{"--kind", "prompt-voice", "--agent-name", "agent"}, noPrompt: true},
		{name: "prompt", noPrompt: true,
			args: []string{"--kind", "prompt", "--agent-name", "agent", "--model", "gpt-4.1-mini"}},
	} {
		for _, manifestName := range []string{"azure.yaml", "azure.yml"} {
			t.Run(test.name+"/"+manifestName, func(t *testing.T) {
				clearPreviewProcess(t)
				t.Setenv("AZD_EXEC_PROJECT_DIR", "")
				t.Setenv("AZD_NO_PROMPT", "false")
				parent := filepath.Join(resolvedTempDir(t), "parent project")
				require.NoError(t, os.Mkdir(parent, 0o700))
				manifest := []byte("name: parent\nservices:\n  project:\n    host: azure.ai.project\n")
				path := filepath.Join(parent, manifestName)
				require.NoError(t, os.WriteFile(path, manifest, 0o600))
				child := filepath.Join(parent, "child")
				require.NoError(t, os.Mkdir(child, 0o700))
				t.Chdir(child)
				writeReuseTestFile(t, child, "main.py", "unchanged\n")
				host := &initScopeHost{}
				host.project.project = &azdext.ProjectConfig{Path: parent}
				host.start(t)
				auth := initScopeAuthFixture(t, true)
				args := slices.Clone(test.args)
				if test.noPrompt {
					args = append(args, "--no-prompt")
				}
				err := runInitScopeRoot(t, args...)
				local, ok := errors.AsType[*azdext.LocalError](err)
				require.True(t, ok)
				require.Equal(t, exterrors.CodeInvalidParameter, local.Code)
				require.Contains(t, local.Message, "cannot initialize in a subdirectory")
				require.Contains(t, local.Suggestion, fmt.Sprintf("%q", parent))
				require.Zero(t, host.workflow.runCalls)
				require.Empty(t, host.methods, "validation must precede every host request")
				require.NoFileExists(t, auth)
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, manifest, after)
				entries, err := os.ReadDir(child)
				require.NoError(t, err)
				require.Len(t, entries, 1)
				content, err := os.ReadFile(filepath.Join(child, "main.py"))
				require.NoError(t, err)
				require.Equal(t, "unchanged\n", string(content))
			})
		}
	}
}

func TestInteractiveInitInfraStartsFreshUnderParentProject(t *testing.T) {
	clearPreviewProcess(t)
	t.Setenv("AZD_EXEC_PROJECT_DIR", "")
	parent := resolvedTempDir(t)
	manifest := "name: parent\nservices:\n  project:\n    host: azure.ai.project\n"
	path := writeReuseTestFile(t, parent, "azure.yaml", manifest)
	child := filepath.Join(parent, "child")
	require.NoError(t, os.Mkdir(child, 0o700))
	t.Chdir(child)
	writeReuseTestFile(t, child, "main.py", "print('hello')\n")
	host := &initScopeHost{}
	host.project.project = &azdext.ProjectConfig{Path: parent}
	host.start(t)
	auth := initScopeAuthFixture(t, true)
	err := runInitScopeRoot(t, "--infra", "--protocol", "responses", "--agent-name", "agent")
	local, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	require.Contains(t, local.Message, "cannot initialize in a subdirectory")
	require.Contains(t, local.Suggestion, fmt.Sprintf("%q", parent))
	require.Zero(t, host.workflow.runCalls)
	require.Empty(t, host.methods)
	require.NoFileExists(t, auth)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, manifest, string(content))
	require.NoDirExists(t, filepath.Join(parent, "infra"))
	content, err = os.ReadFile(filepath.Join(child, "main.py"))
	require.NoError(t, err)
	require.Equal(t, "print('hello')\n", string(content))
	entries, err := os.ReadDir(child)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestInitRejectsEmptyExplicitSourceBeforeHostAndMutation(t *testing.T) {
	for _, test := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "empty src flag no-prompt", args: []string{"--src=", "--no-prompt"}, wantErr: "--src cannot be empty"},
		{name: "whitespace src flag no-prompt", args: []string{"--src", "   ", "--no-prompt"}, wantErr: "--src cannot be empty"},
		{name: "empty src flag interactive", args: []string{"--src="}, wantErr: "--src cannot be empty"},
		{name: "empty positional no-prompt", args: []string{"", "--no-prompt"}, wantErr: "positional path cannot be empty"},
		{name: "whitespace positional no-prompt", args: []string{" \t ", "--no-prompt"}, wantErr: "positional path cannot be empty"},
		{name: "empty positional interactive", args: []string{""}, wantErr: "positional path cannot be empty"},
		{name: "empty src precedes disabled preview", args: []string{"--protocol", "a2a", "--src="}, wantErr: "--src cannot be empty"},
		{name: "empty positional precedes disabled preview", args: []string{"--protocol", "a2a", ""}, wantErr: "positional path cannot be empty"},
	} {
		t.Run(test.name, func(t *testing.T) {
			clearPreviewProcess(t)
			t.Setenv("AZD_EXEC_PROJECT_DIR", "")
			t.Setenv("AZD_NO_PROMPT", "false")
			root := resolvedTempDir(t)
			t.Chdir(root)
			host := &initScopeHost{}
			host.project.err = status.Error(codes.Unknown, initScopeNoProject)
			host.start(t)
			auth := initScopeAuthFixture(t, true)

			err := runInitScopeRoot(t, test.args...)
			local, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			require.Equal(t, exterrors.CodeInvalidParameter, local.Code)
			require.Contains(t, local.Message, test.wantErr)
			require.Zero(t, host.workflow.runCalls)
			require.Empty(t, host.methods, "empty source validation must precede every host request")
			require.NoFileExists(t, auth)
			entries, readErr := os.ReadDir(root)
			require.NoError(t, readErr)
			require.Empty(t, entries)
		})
	}
}
