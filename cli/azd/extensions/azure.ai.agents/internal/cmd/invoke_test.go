// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/pkg/agents/agent_api"
	"azureaiagent/internal/pkg/agents/agent_yaml"
	"azureaiagent/internal/pkg/recordproxy"
	"azureaiagent/internal/pkg/useragent"
	projectpkg "azureaiagent/internal/project"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type invokeUserConfigServer struct {
	azdext.UnimplementedUserConfigServiceServer
	mu     sync.Mutex
	values map[string][]byte
}

func newInvokeUserConfigServer() *invokeUserConfigServer {
	return &invokeUserConfigServer{values: make(map[string][]byte)}
}

func (s *invokeUserConfigServer) Get(
	_ context.Context,
	req *azdext.GetUserConfigRequest,
) (*azdext.GetUserConfigResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	value, found := s.values[req.Path]
	return &azdext.GetUserConfigResponse{Value: value, Found: found}, nil
}

func (s *invokeUserConfigServer) Set(
	_ context.Context,
	req *azdext.SetUserConfigRequest,
) (*azdext.EmptyResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.values[req.Path] = req.Value
	return &azdext.EmptyResponse{}, nil
}

func newInvokeTestAzdClient(
	t *testing.T, userConfigServer azdext.UserConfigServiceServer, environmentServers ...azdext.EnvironmentServiceServer,
) *azdext.AzdClient {
	t.Helper()
	return newInvokeTestAzdClientWithProject(t, userConfigServer, nil, environmentServers...)
}

func TestResolveInvokeArgs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		inputFile string
		wantName  string
		wantMsg   string
	}{
		{name: "message", args: []string{"hello"}, wantMsg: "hello"},
		{name: "name and message", args: []string{"agent", "hello"}, wantName: "agent", wantMsg: "hello"},
		{name: "name and file", args: []string{"agent"}, inputFile: "input.json", wantName: "agent"},
		{name: "file", inputFile: "input.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := invokeFlags{
				inputFile: tc.inputFile, version: " 3 ", protocol: "responses",
				clientHeaders: []string{"x-client-test: value"},
			}
			before := flags
			resolved := resolveInvokeArgs(flags, tc.args, outputRaw)
			require.Equal(t, before, flags)
			require.Equal(t, tc.wantName, resolved.name)
			require.Equal(t, tc.wantMsg, resolved.message)
			require.Equal(t, outputRaw, resolved.outputFmt)
			require.Equal(t, flags.inputFile, resolved.inputFile)
			require.Equal(t, flags.version, resolved.version)
			require.Equal(t, flags.protocol, resolved.protocol)
			require.Equal(t, flags.clientHeaders, resolved.clientHeaders)
		})
	}
}

func TestInvokeRunEPreservesSharedFlags(t *testing.T) {
	command := newInvokeCommand(&azdext.ExtensionContext{OutputFormat: outputRaw})
	command.SetContext(t.Context())
	require.NoError(t, command.ParseFlags([]string{
		"--agent-endpoint", "https://acct.services.ai.azure.com/api/projects/project/" +
			"agents/agent/endpoint/protocols/a2a?api-version=v1",
		"--version", " 3 ", "--debug-latency=true", "hello",
	}))
	// Stop at the action's route validation before authentication or network calls.
	requireLatencyRouteConflict(t, command.RunE(command, command.Flags().Args()))
	version, err := command.Flags().GetString("version")
	require.NoError(t, err)
	require.Equal(t, "3", version)
	protocol, err := command.Flags().GetString("protocol")
	require.NoError(t, err)
	require.Equal(t, "a2a", protocol)
}

func newInvokeTestAzdClientWithProject(
	t *testing.T,
	userConfigServer azdext.UserConfigServiceServer,
	projectServer azdext.ProjectServiceServer,
	environmentServers ...azdext.EnvironmentServiceServer,
) *azdext.AzdClient {
	t.Helper()

	grpcServer := grpc.NewServer()
	azdext.RegisterUserConfigServiceServer(grpcServer, userConfigServer)
	if projectServer != nil {
		azdext.RegisterProjectServiceServer(grpcServer, projectServer)
	}
	if len(environmentServers) > 0 {
		azdext.RegisterEnvironmentServiceServer(grpcServer, environmentServers[0])
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	go func() {
		_ = grpcServer.Serve(listener)
	}()

	t.Cleanup(func() {
		grpcServer.Stop()
		_ = listener.Close()
	})

	azdClient, err := azdext.NewAzdClient(azdext.WithAddress(listener.Addr().String()))
	if err != nil {
		t.Fatalf("NewAzdClient: %v", err)
	}
	agentStateStoreRootOverrides.Store(azdClient, t.TempDir())

	t.Cleanup(func() {
		agentStateStoreRootOverrides.Delete(azdClient)
		azdClient.Close()
	})

	return azdClient
}

func TestReadSSEStream(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		wantErr bool
		errMsg  string
	}{
		{
			name: "text deltas followed by completed",
			input: "event: response.output_text.delta\n" +
				`data: {"delta":"Hello "}` + "\n\n" +
				"event: response.output_text.delta\n" +
				`data: {"delta":"world!"}` + "\n\n" +
				"event: response.completed\n" +
				`data: {"response":{"status":"completed","output":[]}}` + "\n\n",
			wantErr: false,
		},
		{
			name: "completed with no deltas and output_text in response",
			input: "event: response.completed\n" +
				`data: {"response":{"status":"completed","output":[{"content":[{"type":"output_text","text":"Hi there"}]}]}}` + "\n\n",
			wantErr: false,
		},
		{
			name: "failed status in completed event",
			input: "event: response.completed\n" +
				`data: {"response":{"status":"failed","error":{"code":"runtime_error","message":"agent crashed"}}}` + "\n\n",
			wantErr: true,
			errMsg:  "agent failed (runtime_error): agent crashed",
		},
		{
			name: "failed status without error details",
			input: "event: response.completed\n" +
				`data: {"response":{"status":"failed"}}` + "\n\n",
			wantErr: true,
			errMsg:  "agent returned failed status",
		},
		{
			name: "error event with structured error",
			input: "event: error\n" +
				`data: {"code":"rate_limit","message":"too many requests"}` + "\n\n",
			wantErr: true,
			errMsg:  "agent error (rate_limit): too many requests",
		},
		{
			name: "error event with unstructured data",
			input: "event: error\n" +
				"data: something went wrong\n\n",
			wantErr: true,
			errMsg:  "agent stream error: something went wrong",
		},
		{
			name:    "empty stream",
			input:   "",
			wantErr: false,
		},
		{
			name:    "blank lines only",
			input:   "\n\n\n",
			wantErr: false,
		},
		{
			name: "unknown event types are ignored",
			input: "event: response.created\n" +
				`data: {"id":"resp_123"}` + "\n\n" +
				"event: response.completed\n" +
				`data: {"response":{"status":"completed","output":[]}}` + "\n\n",
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reader := strings.NewReader(tt.input)
			err := readResponsesSSE(t.Context(), reader, io.Discard, "test-agent", responsesSSEOptions{})

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.errMsg != "" && err.Error() != tt.errMsg {
					t.Errorf("error = %q, want %q", err.Error(), tt.errMsg)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestPrintAgentResponse(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		result  map[string]any
		wantErr bool
		errMsg  string
	}{
		{
			name: "successful output_text",
			result: map[string]any{
				"status": "completed",
				"output": []any{
					map[string]any{
						"content": []any{
							map[string]any{
								"type": "output_text",
								"text": "Hello from agent",
							},
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "failed status with error details",
			result: map[string]any{
				"status": "failed",
				"error": map[string]any{
					"code":    "timeout",
					"message": "agent timed out",
				},
			},
			wantErr: true,
			errMsg:  "agent failed (timeout): agent timed out",
		},
		{
			name: "failed status without error details",
			result: map[string]any{
				"status": "failed",
			},
			wantErr: true,
			errMsg:  "agent returned failed status",
		},
		{
			name: "server error code",
			result: map[string]any{
				"code":    "server_error",
				"message": "internal error",
			},
			wantErr: true,
			errMsg:  "agent error (server_error): internal error",
		},
		{
			name: "no output key prints JSON",
			result: map[string]any{
				"status": "completed",
				"id":     "resp_123",
			},
			wantErr: false,
		},
		{
			name: "empty output array prints JSON",
			result: map[string]any{
				"output": []any{},
			},
			wantErr: false,
		},
		{
			name: "content with non-output_text type is skipped",
			result: map[string]any{
				"output": []any{
					map[string]any{
						"content": []any{
							map[string]any{
								"type": "image",
								"url":  "https://example.com/img.png",
							},
						},
					},
				},
			},
			wantErr: false, // Falls through to JSON print
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := printAgentResponse(tt.result, "test")

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.errMsg != "" && err.Error() != tt.errMsg {
					t.Errorf("error = %q, want %q", err.Error(), tt.errMsg)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestHttpTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		timeout int
		want    time.Duration
	}{
		{name: "default value", timeout: defaultInvokeTimeoutSeconds, want: 30 * time.Minute},
		{name: "positive value", timeout: 120, want: 120 * time.Second},
		{name: "zero means no timeout", timeout: 0, want: 0},
		{name: "negative means no timeout", timeout: -1, want: 0},
		{name: "custom value", timeout: 300, want: 300 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			action := &InvokeAction{
				flags: &invokeFlags{timeout: tt.timeout},
			}
			got := action.httpTimeout()
			if got != tt.want {
				t.Errorf("httpTimeout() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestInvokeCommandTimeoutDefault(t *testing.T) {
	t.Parallel()

	cmd := newInvokeCommand(nil)
	timeoutFlag := cmd.Flags().Lookup("timeout")
	if timeoutFlag == nil {
		t.Fatal("timeout flag not registered")
	}

	const want = "1800"
	if timeoutFlag.DefValue != want {
		t.Errorf("timeout default = %q, want %q", timeoutFlag.DefValue, want)
	}
	if timeoutFlag.Value.String() != want {
		t.Errorf("timeout value = %q, want %q", timeoutFlag.Value.String(), want)
	}
}

func TestInvokeCommandVersionFlagRegistered(t *testing.T) {
	t.Parallel()

	cmd := newInvokeCommand(nil)
	versionFlag := cmd.Flags().Lookup("version")
	if versionFlag == nil {
		t.Fatal("version flag not registered")
	}
	if versionFlag.DefValue != "" {
		t.Errorf("version default = %q, want empty", versionFlag.DefValue)
	}
}

func TestInvokeFlagsForceNewConversation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		newSession      bool
		newConversation bool
		want            bool
	}{
		{name: "neither flag", want: false},
		{name: "new conversation", newConversation: true, want: true},
		{name: "new session", newSession: true, want: true},
		{name: "both flags", newSession: true, newConversation: true, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			flags := &invokeFlags{
				newSession:      tt.newSession,
				newConversation: tt.newConversation,
			}
			if got := flags.forceNewConversation(); got != tt.want {
				t.Errorf("forceNewConversation() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestInvokeConversationResetConflict(t *testing.T) {
	tests := []struct {
		name         string
		args         []string
		wantConflict bool
		wantInvalid  bool
	}{
		{
			name:         "new session remote",
			args:         []string{"--new-session", "--conversation-id", "conv_existing"},
			wantConflict: true,
		},
		{
			name:         "new conversation remote",
			args:         []string{"--new-conversation", "--conversation-id", "conv_existing"},
			wantConflict: true,
		},
		{
			name:         "local",
			args:         []string{"--local", "--new-session", "--conversation-id", "conv_existing"},
			wantConflict: true,
		},
		{
			name: "explicit endpoint",
			args: []string{
				"--agent-endpoint",
				"https://test.services.ai.azure.com/api/projects/test/agents/test/endpoint/protocols/openai/responses",
				"--new-session", "--conversation-id", "conv_existing",
			},
			wantConflict: true,
		},
		{
			name:         "both reset flags with explicit conversation",
			args:         []string{"--new-session", "--new-conversation", "--conversation-id", "conv_existing"},
			wantConflict: true,
		},
		{name: "new session alone", args: []string{"--new-session"}},
		{name: "new conversation alone", args: []string{"--new-conversation"}},
		{name: "both reset flags", args: []string{"--new-session", "--new-conversation"}},
		{name: "explicit conversation alone", args: []string{"--conversation-id", "conv_existing"}},
		{name: "reset disabled", args: []string{"--new-session=false", "--conversation-id", "conv_existing"}},
		{
			name: "new conversation disabled",
			args: []string{"--new-conversation=false", "--conversation-id", "conv_existing"},
		},
		{
			name:        "empty conversation",
			args:        []string{"--new-session", "--conversation-id="},
			wantInvalid: true,
		},
		{
			name:        "whitespace conversation",
			args:        []string{"--conversation-id", "   "},
			wantInvalid: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A missing input file stops valid combinations before authentication or network requests.
			inputPath := filepath.Join(t.TempDir(), "missing-input.txt")
			cmd := newInvokeCommand(nil)
			cmd.SetArgs(append(tt.args, "--input-file", inputPath))
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			err := cmd.ExecuteContext(t.Context())
			if !tt.wantConflict && !tt.wantInvalid {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected input file error after flag validation, got %v", err)
				}
				return
			}

			localErr, ok := errors.AsType[*azdext.LocalError](err)
			if !ok {
				t.Fatalf("expected structured validation error, got %v", err)
			}
			wantCode := exterrors.CodeConflictingArguments
			if tt.wantInvalid {
				wantCode = exterrors.CodeInvalidParameter
			}
			if localErr.Code != wantCode {
				t.Errorf("code = %q, want %q", localErr.Code, wantCode)
			}
			if localErr.Category != azdext.LocalErrorCategoryValidation {
				t.Errorf("category = %q, want validation", localErr.Category)
			}
			if tt.wantInvalid {
				if !strings.Contains(localErr.Message, "--conversation-id cannot be empty") {
					t.Errorf("unexpected invalid value message: %q", localErr.Message)
				}
				return
			}
			if !strings.Contains(localErr.Message, "cannot use conversation reset flags with --conversation-id") {
				t.Errorf("unexpected conflict message: %q", localErr.Message)
			}
			if !strings.Contains(localErr.Suggestion, "remove --conversation-id") {
				t.Errorf("expected guidance to remove --conversation-id, got %q", localErr.Suggestion)
			}
		})
	}
}

func TestInvokeVersionFlagValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		args   []string
		errSub string
	}{
		{
			name:   "rejects empty version",
			args:   []string{"--version", "   ", "hi"},
			errSub: "requires a non-empty agent version",
		},
		{
			name:   "rejects local",
			args:   []string{"--version", "3", "--local", "hi"},
			errSub: "cannot use --version with --local",
		},
		{
			name:   "rejects explicit session id",
			args:   []string{"--version", "3", "--session-id", "existing-session", "hi"},
			errSub: "cannot use --version with --session-id",
		},
		{
			name:   "rejects unsupported version characters",
			args:   []string{"--version", "3?api-version=evil", "hi"},
			errSub: "unsupported characters",
		},
		{
			name:   "rejects oversized version",
			args:   []string{"--version", strings.Repeat("a", maxInvokeVersionLength+1), "hi"},
			errSub: "at most 128 characters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cmd := newInvokeCommand(nil)
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tt.errSub) {
				t.Errorf("error %q should contain %q", err.Error(), tt.errSub)
			}
		})
	}
}

func TestInvokeCommand_HasUserIdentityFlag(t *testing.T) {
	t.Parallel()

	cmd := newInvokeCommand(nil)
	flag := cmd.Flags().Lookup("user-identity")
	if flag == nil {
		t.Fatal("user-identity flag not registered")
	}
	if flag.DefValue != "" {
		t.Errorf("user-identity default = %q, want empty", flag.DefValue)
	}
}

// TestInvokeLocalWithNamedAgent verifies that --local combined with a
// positional agent name passes validation (no "cannot use --local with a
// named agent" error). The command will still fail at Run time (no azd
// project), but the validation stage must not reject it.
func TestInvokeLocalWithNamedAgent(t *testing.T) {
	t.Parallel()

	cmd := newInvokeCommand(nil)
	cmd.SetArgs([]string{"my-agent", "--local", "Hello!"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := cmd.Execute()

	if err == nil {
		t.Fatal("expected an error (no azd project), got nil")
	}
	if strings.Contains(err.Error(), "cannot use --local with a named agent") {
		t.Fatalf("unexpected validation rejection: %v", err)
	}
}

func TestUnresolvedRemoteAgentNameError(t *testing.T) {
	t.Parallel()

	t.Run("resolved service has not been deployed", func(t *testing.T) {
		t.Parallel()

		err := unresolvedRemoteAgentNameError("my-agent-service")
		localErr, ok := errors.AsType[*azdext.LocalError](err)
		if !ok {
			t.Fatalf("error type = %T, want *azdext.LocalError", err)
		}
		if !strings.Contains(localErr.Message, "does not appear to have been deployed") {
			t.Errorf("message = %q, want deploy-state guidance", localErr.Message)
		}
		if !strings.Contains(localErr.Suggestion, "azd deploy") {
			t.Errorf("suggestion = %q, want azd deploy guidance", localErr.Suggestion)
		}
		if localErr.Code != exterrors.CodeMissingAgentEnvVars {
			t.Errorf("code = %q, want %q", localErr.Code, exterrors.CodeMissingAgentEnvVars)
		}
		if localErr.Category != azdext.LocalErrorCategoryDependency {
			t.Errorf("category = %q, want %q", localErr.Category, azdext.LocalErrorCategoryDependency)
		}
	})

	t.Run("no service resolved", func(t *testing.T) {
		t.Parallel()

		err := unresolvedRemoteAgentNameError("")
		if !strings.Contains(err.Error(), "agent name is required") {
			t.Errorf("error = %q, want missing-name guidance", err)
		}
	})
}

func TestRemoteAgentNameFromService(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                    string
		currentName             string
		info                    *AgentServiceInfo
		protocolServiceSelected bool
		want                    string
	}{
		{
			name:                    "auto protocol clears cached service key without deploy output",
			currentName:             "service-key",
			info:                    &AgentServiceInfo{ServiceName: "service-key"},
			protocolServiceSelected: true,
			want:                    "",
		},
		{
			name:        "positional name survives auto-detected protocol",
			currentName: "existing-agent",
			info:        &AgentServiceInfo{ServiceName: "service-key"},
			want:        "existing-agent",
		},
		{
			name:        "resolved deployed or brownfield name wins",
			currentName: "service-key",
			info: &AgentServiceInfo{
				ServiceName: "service-key",
				AgentName:   "resolved-agent",
			},
			want: "resolved-agent",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := remoteAgentNameFromService(tt.currentName, tt.info, tt.protocolServiceSelected)
			if got != tt.want {
				t.Errorf("remoteAgentNameFromService() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRemoteAgentServiceResolutionError(t *testing.T) {
	t.Parallel()

	resolveErr := errors.New("project service unavailable")

	t.Run("missing direct name surfaces resolver failure", func(t *testing.T) {
		t.Parallel()

		err := remoteAgentServiceResolutionError(resolveErr, false)
		if err == nil {
			t.Fatal("expected resolver error, got nil")
		}
		if !errors.Is(err, resolveErr) {
			t.Errorf("error %q does not wrap resolver error", err)
		}
	})

	t.Run("direct name propagates operational failure", func(t *testing.T) {
		t.Parallel()

		err := remoteAgentServiceResolutionError(resolveErr, true)
		if !errors.Is(err, resolveErr) {
			t.Errorf("error %q does not wrap resolver error", err)
		}
	})

	t.Run("unmapped direct name preserves fallback", func(t *testing.T) {
		t.Parallel()

		notFoundErr := &deployedAgentServiceNotFoundError{
			deployedName: "standalone-agent",
		}
		if err := remoteAgentServiceResolutionError(notFoundErr, true); err != nil {
			t.Errorf("unmapped direct name should preserve fallback, got %v", err)
		}
	})

	t.Run("missing project service preserves fallback", func(t *testing.T) {
		t.Parallel()

		notFoundErr := &projectAgentServiceNotFoundError{
			serviceName: "standalone-agent",
		}
		if err := remoteAgentServiceResolutionError(notFoundErr, true); err != nil {
			t.Errorf("missing project service should preserve fallback, got %v", err)
		}
	})
}

func TestResolveRemoteContextServiceLookupErrorPropagates(t *testing.T) {
	const (
		serviceName = "target-agent"
		agentName   = "inline-agent"
		projectURL  = "https://account.services.ai.azure.com/api/projects/project"
	)

	agentProperties, err := projectpkg.AgentDefinitionToServiceProperties(agent_yaml.ContainerAgent{
		AgentDefinition: agent_yaml.AgentDefinition{
			Kind: agent_yaml.AgentKindHosted,
			Name: agentName,
		},
		Protocols: []agent_yaml.ProtocolVersionRecord{{
			Protocol: "invocations",
			Version:  "1.0.0",
		}},
	}, nil)
	if err != nil {
		t.Fatalf("AgentDefinitionToServiceProperties: %v", err)
	}

	tests := []struct {
		name            string
		environment     azdext.EnvironmentServiceServer
		projectEndpoint string
	}{
		{
			name: "environment name lookup fails",
			environment: &helpersFailingEnvironmentServer{
				testEnvironmentServiceServer: testEnvironmentServiceServer{
					current: &azdext.Environment{Name: "test"},
				},
				getValuesErr: errors.New("environment name lookup failed"),
			},
		},
		{
			name: "brownfield existence lookup fails",
			environment: &testEnvironmentServiceServer{
				current: &azdext.Environment{Name: "test"},
			},
			projectEndpoint: "https://[::1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			services := map[string]*azdext.ServiceConfig{
				serviceName: {
					Name:                 serviceName,
					Host:                 AiAgentHost,
					AdditionalProperties: agentProperties,
				},
			}
			if tt.projectEndpoint != "" {
				projectProperties, err := projectpkg.MarshalStruct(&projectpkg.ServiceTargetAgentConfig{
					Endpoint: tt.projectEndpoint,
				})
				if err != nil {
					t.Fatalf("MarshalStruct: %v", err)
				}
				services["ai-project"] = &azdext.ServiceConfig{
					Name:                 "ai-project",
					Host:                 AiProjectHost,
					AdditionalProperties: projectProperties,
				}
				services[serviceName].Uses = []string{"ai-project"}
			}

			projectServer := &helpersProjectServer{
				project: &azdext.ProjectConfig{
					Path:     t.TempDir(),
					Services: services,
				},
			}
			address := newInvokeRemoteContextTestAzdServer(t, projectServer, tt.environment)
			t.Setenv("AZD_SERVER", address)
			t.Setenv("FOUNDRY_PROJECT_ENDPOINT", projectURL)
			stubAzdHostedSources(t, azdHostedSources{}, nil)

			action := &InvokeAction{
				flags:    &invokeFlags{name: serviceName},
				noPrompt: true,
			}
			_, err := action.resolveRemoteContext(t.Context())
			if err == nil {
				t.Fatalf("resolveRemoteContext succeeded, want error propagating lookup failure")
			}
		})
	}
}

func TestResolveRemoteContextDirectNameWithoutMatchingServiceSucceeds(t *testing.T) {
	const (
		directName = "standalone-agent"
		projectURL = "https://account.services.ai.azure.com/api/projects/project"
	)

	projectServer := &helpersProjectServer{
		project: &azdext.ProjectConfig{
			Path:     t.TempDir(),
			Services: map[string]*azdext.ServiceConfig{},
		},
	}
	environmentServer := &testEnvironmentServiceServer{
		current: &azdext.Environment{Name: "test"},
	}
	address := newInvokeRemoteContextTestAzdServer(t, projectServer, environmentServer)
	t.Setenv("AZD_SERVER", address)
	t.Setenv("FOUNDRY_PROJECT_ENDPOINT", projectURL)
	stubAzdHostedSources(t, azdHostedSources{}, nil)

	for _, protocol := range []string{"", "responses"} {
		t.Run("protocol="+protocol, func(t *testing.T) {
			action := &InvokeAction{
				flags: &invokeFlags{
					name:     directName,
					protocol: protocol,
				},
				noPrompt: true,
			}
			rc, err := action.resolveRemoteContext(t.Context())
			if err != nil {
				t.Fatalf("resolveRemoteContext: %v", err)
			}
			defer rc.azdClient.Close()

			if rc.name != directName {
				t.Errorf("remote name = %q, want direct target %q", rc.name, directName)
			}
			if rc.serviceName != "" {
				t.Errorf("service name = %q, want empty for direct target", rc.serviceName)
			}
		})
	}
}

func TestResolveRemoteContextDeployedNameLookupErrorFails(t *testing.T) {
	const (
		deployedName = "deployed-agent"
		projectURL   = "https://account.services.ai.azure.com/api/projects/project"
	)

	projectServer := &helpersProjectServer{
		project: &azdext.ProjectConfig{
			Path: t.TempDir(),
			Services: map[string]*azdext.ServiceConfig{
				"target-agent": {
					Name: "target-agent",
					Host: AiAgentHost,
				},
			},
		},
	}
	lookupErr := errors.New("environment values lookup failed")
	environmentServer := &helpersFailingEnvironmentServer{
		testEnvironmentServiceServer: testEnvironmentServiceServer{
			current: &azdext.Environment{Name: "test"},
		},
		getValuesErr: lookupErr,
	}
	address := newInvokeRemoteContextTestAzdServer(t, projectServer, environmentServer)
	t.Setenv("AZD_SERVER", address)
	t.Setenv("FOUNDRY_PROJECT_ENDPOINT", projectURL)

	action := &InvokeAction{
		flags:    &invokeFlags{name: deployedName},
		noPrompt: true,
	}
	_, err := action.resolveRemoteContext(t.Context())
	if err == nil {
		t.Fatal("expected deployed-name lookup error, got nil")
	}
	if !strings.Contains(err.Error(), lookupErr.Error()) {
		t.Errorf("error %q does not contain lookup failure %q", err, lookupErr)
	}
}

func TestResolveRemoteContextDirectNameEndpointLookupErrorFails(t *testing.T) {
	const serviceName = "target-agent"

	agentProperties, err := projectpkg.AgentDefinitionToServiceProperties(agent_yaml.ContainerAgent{
		AgentDefinition: agent_yaml.AgentDefinition{
			Kind: agent_yaml.AgentKindHosted,
			Name: "deployed-agent",
		},
		Protocols: []agent_yaml.ProtocolVersionRecord{{
			Protocol: "invocations",
			Version:  "1.0.0",
		}},
	}, nil)
	if err != nil {
		t.Fatalf("AgentDefinitionToServiceProperties: %v", err)
	}

	projectServer := &helpersProjectServer{
		project: &azdext.ProjectConfig{
			Path: t.TempDir(),
			Services: map[string]*azdext.ServiceConfig{
				serviceName: {
					Name:                 serviceName,
					Host:                 AiAgentHost,
					AdditionalProperties: agentProperties,
				},
			},
		},
	}
	environmentServer := &helpersFailingEnvironmentServer{
		testEnvironmentServiceServer: testEnvironmentServiceServer{
			current: &azdext.Environment{Name: "test"},
			values: map[string]map[string]string{
				"test": {
					"AGENT_TARGET_AGENT_NAME":                       "deployed-agent",
					"AGENT_TARGET_AGENT_PROTOCOL_ENDPOINTS_VERSION": "1",
					"AGENT_TARGET_AGENT_RESPONSES_ENDPOINT":         "https://example.test/responses",
				},
			},
		},
		getValuesErr: errors.New("environment values lookup failed"),
	}
	address := newInvokeRemoteContextTestAzdServer(t, projectServer, environmentServer)
	t.Setenv("AZD_SERVER", address)

	action := &InvokeAction{
		flags:    &invokeFlags{name: serviceName},
		noPrompt: true,
	}
	_, err = action.resolveRemoteContext(t.Context())
	if err == nil {
		t.Fatal("expected endpoint snapshot error, got nil")
	}
	if !isAgentProtocolEndpointsError(err) {
		t.Fatalf("error type = %T, want endpoint snapshot error", err)
	}
}

func TestResolveProtocolRejectsLegacyMetadataBeforeLocalFallback(t *testing.T) {
	const (
		serviceName = "target-agent"
		projectURL  = "https://account.services.ai.azure.com/api/projects/project"
	)

	agentProperties, err := projectpkg.AgentDefinitionToServiceProperties(agent_yaml.ContainerAgent{
		AgentDefinition: agent_yaml.AgentDefinition{
			Kind: agent_yaml.AgentKindHosted,
			Name: "deployed-agent",
		},
		Protocols: []agent_yaml.ProtocolVersionRecord{{
			Protocol: "responses",
			Version:  "1.0.0",
		}},
	}, nil)
	if err != nil {
		t.Fatalf("AgentDefinitionToServiceProperties: %v", err)
	}

	projectServer := &helpersProjectServer{
		project: &azdext.ProjectConfig{
			Path: t.TempDir(),
			Services: map[string]*azdext.ServiceConfig{
				serviceName: {
					Name:                 serviceName,
					Host:                 AiAgentHost,
					AdditionalProperties: agentProperties,
				},
			},
		},
	}
	environmentServer := &testEnvironmentServiceServer{
		current: &azdext.Environment{Name: "test"},
		values: map[string]map[string]string{
			"test": {
				"AGENT_TARGET_AGENT_NAME":                 "deployed-agent",
				"AGENT_TARGET_AGENT_INVOCATIONS_ENDPOINT": "https://example.test/invocations",
			},
		},
	}
	address := newInvokeRemoteContextTestAzdServer(
		t,
		projectServer,
		environmentServer,
	)
	t.Setenv("AZD_SERVER", address)
	t.Setenv("FOUNDRY_PROJECT_ENDPOINT", projectURL)

	action := &InvokeAction{
		flags:    &invokeFlags{name: serviceName},
		noPrompt: true,
		agentReader: func(context.Context, *remoteContext) (*agent_api.AgentObject, error) {
			return nil, errors.New("agent metadata read is not permitted")
		},
	}
	_, err = action.resolveProtocol(t.Context())
	if err == nil {
		t.Fatal("expected legacy metadata error, got nil")
	}
	if !strings.Contains(err.Error(), "older extension version") {
		t.Errorf("error = %q, want legacy metadata guidance", err)
	}
	suggestion := azdext.WrapError(err).GetSuggestion()
	if !strings.Contains(suggestion, "azd deploy target-agent") ||
		!strings.Contains(suggestion, "--protocol") {
		t.Errorf("suggestion = %q, want redeploy and protocol guidance", suggestion)
	}
}

func TestResolveRemoteContextMatchesDeployedNameToService(t *testing.T) {
	const (
		serviceName  = "agent-service"
		deployedName = "deployed-agent"
	)

	projectServer := &helpersProjectServer{
		project: &azdext.ProjectConfig{
			Path: t.TempDir(),
			Services: map[string]*azdext.ServiceConfig{
				serviceName: {
					Name: serviceName,
					Host: AiAgentHost,
				},
			},
		},
	}
	environmentServer := &testEnvironmentServiceServer{
		current: &azdext.Environment{Name: "test"},
		values: map[string]map[string]string{
			"test": {
				"AGENT_AGENT_SERVICE_NAME": deployedName,
			},
		},
	}
	address := newInvokeRemoteContextTestAzdServer(
		t, projectServer, environmentServer,
	)
	t.Setenv("AZD_SERVER", address)

	client, err := azdext.NewAzdClient()
	if err != nil {
		t.Fatalf("NewAzdClient: %v", err)
	}
	defer client.Close()

	info, err := resolveAgentServiceFromProject(
		t.Context(),
		client,
		deployedName,
		true,
		withDeployedAgentNameLookup(),
	)
	if err != nil {
		t.Fatalf("resolveAgentServiceFromProject: %v", err)
	}
	if info.ServiceName != serviceName {
		t.Errorf("service name = %q, want %q", info.ServiceName, serviceName)
	}
	if info.AgentName != deployedName {
		t.Errorf("agent name = %q, want %q", info.AgentName, deployedName)
	}
	if environmentServer.getValuesCalls != 1 {
		t.Errorf("getValuesCalls = %d, want 1", environmentServer.getValuesCalls)
	}
	if environmentServer.getCurrentCalls != 1 {
		t.Errorf("getCurrentCalls = %d, want 1", environmentServer.getCurrentCalls)
	}
}

func TestResolveRemoteContextValidatesProjectEndpoint(t *testing.T) {
	const valid = "https://account.services.ai.azure.com/api/projects/project"
	for _, tt := range []struct {
		name, protocol, endpoint string
		explicit, valid          bool
	}{
		{name: "automatic selection", endpoint: "https://attacker.example"},
		{name: "explicit Responses", protocol: "responses", endpoint: "https://attacker.example"},
		{name: "explicit Invocations", protocol: "invocations", endpoint: "https://attacker.example"},
		{name: "explicit A2A", protocol: "a2a", endpoint: "https://attacker.example"},
		{name: "non HTTPS endpoint", endpoint: "http://account.services.ai.azure.com/api/projects/project"},
		{name: "spoofed host suffix", endpoint: "https://account.services.ai.azure.com.attacker.example"},
		{name: "normalize service endpoint", endpoint: " HTTPS://ACCOUNT.services.ai.azure.com/api/projects/project/// ",
			valid: true},
		{name: "explicit endpoint is also validated", endpoint: "https://attacker.example", explicit: true},
		{name: "malformed service endpoint hides credentials",
			endpoint: "https://user:sensitive-password@account.services.ai.azure.com" +
				"/api/projects/%ZZ?sig=sensitive-query#sensitive-fragment"},
		{name: "malformed explicit endpoint hides credentials", explicit: true,
			endpoint: "https://account.services.ai.azure.com/api/projects/%ZZ?sig=sensitive-query"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			projectServer := &helpersProjectServer{project: &azdext.ProjectConfig{
				Path: t.TempDir(),
				Services: map[string]*azdext.ServiceConfig{
					"target": {Name: "target", Host: AiAgentHost},
				},
			}}
			envServer := &testEnvironmentServiceServer{
				current: &azdext.Environment{Name: "test"},
				values: map[string]map[string]string{"test": {
					"AGENT_TARGET_NAME":                       "agent",
					"AGENT_TARGET_PROJECT_ENDPOINT":           tt.endpoint,
					"AGENT_TARGET_RESPONSES_ENDPOINT":         valid + "/responses",
					"AGENT_TARGET_PROTOCOL_ENDPOINTS_VERSION": "1",
				}},
			}
			t.Setenv("AZD_SERVER", newInvokeRemoteContextTestAzdServer(t, projectServer, envServer))
			t.Setenv("FOUNDRY_PROJECT_ENDPOINT", valid)
			action := &InvokeAction{
				flags: &invokeFlags{name: "target", protocol: tt.protocol}, noPrompt: true,
			}
			if tt.explicit {
				action.endpoint = &parsedAgentEndpoint{AgentName: "agent", ProjectEndpoint: tt.endpoint}
			}
			rc, err := action.resolveRemoteContext(t.Context())
			if !tt.valid {
				if rc != nil && rc.azdClient != nil {
					rc.azdClient.Close()
				}
				require.Error(t, err)
				require.NotContains(t, err.Error(), "sensitive")
				return
			}
			require.NoError(t, err)
			defer rc.azdClient.Close()
			require.Equal(t, valid, rc.projectEndpoint)
		})
	}
}

func newInvokeRemoteContextTestAzdServer(
	t *testing.T,
	projectServer azdext.ProjectServiceServer,
	environmentServer azdext.EnvironmentServiceServer,
	accountServers ...azdext.AccountServiceServer,
) string {
	t.Helper()

	grpcServer := grpc.NewServer()
	azdext.RegisterProjectServiceServer(grpcServer, projectServer)
	azdext.RegisterEnvironmentServiceServer(grpcServer, environmentServer)
	azdext.RegisterUserConfigServiceServer(grpcServer, newInvokeUserConfigServer())
	if len(accountServers) > 0 {
		azdext.RegisterAccountServiceServer(grpcServer, accountServers[0])
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	go func() {
		_ = grpcServer.Serve(listener)
	}()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = listener.Close()
	})

	return listener.Addr().String()
}

func TestInvokeActionServiceNameSelector(t *testing.T) {
	t.Parallel()

	t.Run("auto-selected protocol service is kept separate", func(t *testing.T) {
		t.Parallel()

		action := &InvokeAction{
			flags:               &invokeFlags{},
			protocolServiceName: "service-key",
		}

		if got := action.serviceNameSelector(); got != "service-key" {
			t.Errorf("serviceNameSelector() = %q, want service-key", got)
		}
		if action.flags.name != "" {
			t.Errorf("flags.name = %q, want empty", action.flags.name)
		}
	})

	t.Run("positional name remains the selector without cached service", func(t *testing.T) {
		t.Parallel()

		action := &InvokeAction{flags: &invokeFlags{name: "existing-agent"}}
		if got := action.serviceNameSelector(); got != "existing-agent" {
			t.Errorf("serviceNameSelector() = %q, want existing-agent", got)
		}
	})
}

func TestUserIdentityFlags_SessionRequestOptions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		flags    *userIdentityFlags
		wantNil  bool
		wantUser string
	}{
		{
			name:     "user identity set",
			flags:    &userIdentityFlags{userIdentity: "u"},
			wantUser: "u",
		},
		{
			name:    "empty user identity returns nil",
			flags:   &userIdentityFlags{},
			wantNil: true,
		},
		{
			name:    "nil flags returns nil",
			flags:   nil,
			wantNil: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts := tt.flags.sessionRequestOptions()
			if tt.wantNil {
				if opts != nil {
					t.Errorf("sessionRequestOptions() = %+v, want nil", opts)
				}
				return
			}
			if opts == nil {
				t.Fatal("sessionRequestOptions() returned nil, want non-nil")
			}
			if opts.UserIdentity != tt.wantUser {
				t.Errorf("UserIdentity = %q, want %q", opts.UserIdentity, tt.wantUser)
			}
		})
	}
}

func TestValidateInvokeVersionFlagsAllowsConversationFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		flags *invokeFlags
	}{
		{
			name: "explicit conversation id",
			flags: &invokeFlags{
				version:      "3",
				conversation: "existing-conversation",
			},
		},
		{
			name: "new conversation",
			flags: &invokeFlags{
				version:         "3",
				newConversation: true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cmd := newInvokeCommand(nil)
			if err := validateInvokeVersionFlags(cmd, tt.flags); err != nil {
				t.Fatalf("validateInvokeVersionFlags rejected %s with --version: %v", tt.name, err)
			}
		})
	}
}

func TestAgentEndpointAllowsVersionFlag(t *testing.T) {
	t.Parallel()

	cmd := newInvokeCommand(nil)
	err := validateAgentEndpointFlags(cmd, &invokeFlags{
		agentEndpoint: "https://acct.services.ai.azure.com/api/projects/proj/agents/" +
			"hello/endpoint/protocols/invocations",
		version: "3",
	})
	if err != nil {
		t.Fatalf("validateAgentEndpointFlags rejected --version: %v", err)
	}
}

func TestValidateInvokeVersionValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		version string
		wantErr bool
	}{
		{name: "integer", version: "3"},
		{name: "semver", version: "1.2.3-beta_1"},
		{name: "question mark", version: "3?api-version=evil", wantErr: true},
		{name: "slash", version: "path/to/version", wantErr: true},
		{name: "unicode", version: "v三", wantErr: true},
		{name: "too long", version: strings.Repeat("a", maxInvokeVersionLength+1), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := validateInvokeVersionValue(tt.version)
			if tt.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestResolveProtocol_ExplicitFlag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		protocol string
		want     agent_api.AgentProtocol
	}{
		{
			name:     "explicit invocations",
			protocol: "invocations",
			want:     agent_api.AgentProtocolInvocations,
		},
		{
			name:     "explicit responses",
			protocol: "responses",
			want:     agent_api.AgentProtocolResponses,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			action := &InvokeAction{
				flags: &invokeFlags{protocol: tt.protocol},
			}
			// resolveProtocol with an explicit flag should return it directly
			// without trying to read agent.yaml (which would fail in tests).
			got, err := action.resolveProtocol(t.Context())
			if err != nil {
				t.Fatalf("resolveProtocol() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("resolveProtocol() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestInvokeValidatesInputFileBeforeRemoteProtocolLookup(t *testing.T) {
	action := &InvokeAction{
		flags: &invokeFlags{
			inputFile: filepath.Join(t.TempDir(), "missing.json"),
		},
		endpoint: &parsedAgentEndpoint{
			ProjectEndpoint: "https://account.services.ai.azure.com/api/projects/project",
			AgentName:       "agent",
		},
	}

	err := action.Run(t.Context())
	if err == nil {
		t.Fatal("expected input file error, got nil")
	}
	if !strings.Contains(err.Error(), "failed to read input file") {
		t.Fatalf("error = %q, want input file error", err)
	}
}

func TestSelectRemoteInvokeProtocol(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		deployed  []agent_api.AgentProtocol
		preferred []agent_api.AgentProtocol
		want      agent_api.AgentProtocol
		wantErr   bool
	}{
		{
			name: "unique deployed protocol",
			deployed: []agent_api.AgentProtocol{
				agent_api.AgentProtocolInvocations,
			},
			preferred: []agent_api.AgentProtocol{
				agent_api.AgentProtocolResponses,
			},
			want: agent_api.AgentProtocolInvocations,
		},
		{
			name: "saved routing preference disambiguates enabled protocols",
			deployed: []agent_api.AgentProtocol{
				agent_api.AgentProtocolResponses,
				agent_api.AgentProtocolInvocations,
			},
			preferred: []agent_api.AgentProtocol{
				agent_api.AgentProtocolInvocations,
			},
			want: agent_api.AgentProtocolInvocations,
		},
		{
			name: "multiple deployed protocols require explicit choice",
			deployed: []agent_api.AgentProtocol{
				agent_api.AgentProtocolResponses,
				agent_api.AgentProtocolInvocations,
			},
			wantErr: true,
		},
		{
			name: "disabled preference does not disambiguate enabled protocols",
			deployed: []agent_api.AgentProtocol{
				agent_api.AgentProtocolResponses,
				agent_api.AgentProtocolInvocations,
			},
			preferred: []agent_api.AgentProtocol{
				agent_api.AgentProtocolA2A,
			},
			wantErr: true,
		},
		{
			name: "a preference is not a deployed capability",
			preferred: []agent_api.AgentProtocol{
				agent_api.AgentProtocolResponses,
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := selectRemoteInvokeProtocol(tt.deployed, tt.preferred)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error, got nil")
				}
				if _, ok := errors.AsType[*azdext.LocalError](err); !ok {
					t.Fatalf("error type = %T, want *azdext.LocalError", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("protocol = %q, want %q", got, tt.want)
			}
		})
	}
}

type invokeMetadataTransport struct {
	t          *testing.T
	statusCode int
	body       string
	requests   int
}

func (transport *invokeMetadataTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.requests++
	require.Equal(transport.t, http.MethodGet, request.Method)
	require.Equal(transport.t, "/api/projects/project/agents/agent", request.URL.Path)
	require.Equal(transport.t, "v1", request.URL.Query().Get("api-version"))
	require.Equal(transport.t, "Bearer test-token", request.Header.Get("Authorization"))
	return &http.Response{
		StatusCode: transport.statusCode,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(transport.body)),
		Request:    request,
	}, nil
}

func mockInvokeMetadata(t *testing.T, statusCode int, body string) *invokeMetadataTransport {
	t.Helper()
	transport := &invokeMetadataTransport{t: t, statusCode: statusCode, body: body}
	previous := recordproxy.Transport
	recordproxy.Transport = transport
	t.Cleanup(func() { recordproxy.Transport = previous })
	return transport
}

func TestRemoteProtocolUsesLiveConfiguration(t *testing.T) {
	for _, tt := range []struct {
		name               string
		stale, incomplete  bool
		version, wantError string
	}{
		{name: "changed since deployment"},
		{name: "legacy cached metadata", stale: true},
		{name: "incomplete cached metadata", incomplete: true},
		{name: "explicit current version overrides stale deployed version", version: "7"},
		{name: "saved version with disabled route requires protocol", version: "2", wantError: "selected agent version"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			transport := mockInvokeMetadata(t, http.StatusOK, `{
				"name":"agent",
				"agent_endpoint":{"protocol_configuration":{"invocations":{}}},
				"versions":{"latest":{"version":"7","definition":{"kind":"hosted"}}}
			}`)
			action := &InvokeAction{
				flags:      &invokeFlags{},
				credential: responseTestCredential{},
				resolvedRemoteContext: &remoteContext{
					name: "agent", projectEndpoint: "https://account.services.ai.azure.com/api/projects/project",
					apiVersion: "v1", deployedVersion: "2", version: tt.version,
					invocableProtocols:                 []agent_api.AgentProtocol{agent_api.AgentProtocolResponses},
					deployedProtocolMetadata:           true,
					deployedProtocolMetadataStale:      tt.stale,
					deployedProtocolMetadataIncomplete: tt.incomplete,
				},
			}

			protocol, err := action.resolveProtocol(t.Context())
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				require.Equal(t, 1, transport.requests)
				return
			}
			require.NoError(t, err)
			require.Equal(t, agent_api.AgentProtocolInvocations, protocol)
			_, err = action.resolveRemoteContextForInvoke(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, transport.requests)
		})
	}
}

func TestRemoteProtocolDisabledConfigurationSuggestsEnablement(t *testing.T) {
	for _, endpoint := range []string{
		`{"protocol_configuration":{}}`,
		`{"protocols":[]}`,
		`{"protocol_configuration":{"mcp":{}}}`,
	} {
		for _, version := range []string{"", "7"} {
			t.Run(endpoint+"/version="+version, func(t *testing.T) {
				mockInvokeMetadata(t, http.StatusOK, `{"name":"agent","agent_endpoint":`+endpoint+
					`,"versions":{"latest":{"version":"9"}}}`)
				action := &InvokeAction{
					flags: &invokeFlags{version: version}, credential: responseTestCredential{},
					resolvedRemoteContext: &remoteContext{
						name: "agent", projectEndpoint: "https://account.services.ai.azure.com/api/projects/project",
						apiVersion: "v1", invocableProtocols: []agent_api.AgentProtocol{agent_api.AgentProtocolResponses},
						version: version, deployedVersion: "7",
					},
				}
				_, err := action.resolveProtocol(t.Context())
				require.Error(t, err)
				localError, ok := errors.AsType[*azdext.LocalError](err)
				require.True(t, ok)
				require.Equal(t, exterrors.CodeAgentEndpointProtocolNotEnabled, localError.Code)
				suggestion := azdext.WrapError(err).GetSuggestion()
				require.Contains(t, suggestion, "enable")
				require.Contains(t, suggestion, "public")
				require.NotContains(t, suggestion, "--protocol")
			})
		}
	}
}

func TestRemoteProtocolPreservesEnabledSavedVersionRouting(t *testing.T) {
	for _, tt := range []struct {
		name, version string
		saved         []agent_api.AgentProtocol
		want          agent_api.AgentProtocol
	}{
		{name: "saved Responses version", version: "7",
			saved: []agent_api.AgentProtocol{agent_api.AgentProtocolResponses}, want: agent_api.AgentProtocolResponses},
		{name: "saved Invocations version", version: "7",
			saved: []agent_api.AgentProtocol{agent_api.AgentProtocolInvocations}, want: agent_api.AgentProtocolInvocations},
		{name: "unrelated version still requires protocol", version: "6",
			saved: []agent_api.AgentProtocol{agent_api.AgentProtocolResponses}},
		{name: "ambiguous saved routing still requires protocol", version: "7",
			saved: []agent_api.AgentProtocol{agent_api.AgentProtocolResponses, agent_api.AgentProtocolInvocations}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			transport := mockInvokeMetadata(t, http.StatusOK, `{
				"name":"agent",
				"agent_endpoint":{"protocol_configuration":{"responses":{},"invocations":{}}},
				"versions":{"latest":{"version":"9","definition":{"kind":"hosted"}}}
			}`)
			action := &InvokeAction{
				flags: &invokeFlags{version: tt.version}, credential: responseTestCredential{},
				resolvedRemoteContext: &remoteContext{
					name: "agent", projectEndpoint: "https://account.services.ai.azure.com/api/projects/project",
					apiVersion: "v1", deployedVersion: "7", version: tt.version,
					invocableProtocols: tt.saved, deployedProtocolMetadata: true,
				},
			}
			protocol, err := action.resolveProtocol(t.Context())
			if tt.want == "" {
				require.ErrorContains(t, err, "selected agent version")
				require.Contains(t, azdext.WrapError(err).GetSuggestion(), "--protocol")
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.want, protocol)
			}
			require.Equal(t, 1, transport.requests)
		})
	}
}

func TestA2ATargetUsesLiveConfiguration(t *testing.T) {
	transport := mockInvokeMetadata(t, http.StatusOK, `{
		"name":"agent",
		"agent_endpoint":{"protocol_configuration":{"responses":{}}},
		"versions":{"latest":{"version":"7","definition":{"kind":"prompt"}}}
	}`)
	action := &InvokeAction{
		flags:      &invokeFlags{protocol: "a2a"},
		credential: responseTestCredential{},
		resolvedRemoteContext: &remoteContext{
			name: "agent", projectEndpoint: "https://account.services.ai.azure.com/api/projects/project",
			apiVersion: "v1", invocableProtocols: []agent_api.AgentProtocol{agent_api.AgentProtocolA2A},
		},
	}

	rc, err := action.resolveRemoteContextForInvoke(t.Context())
	require.NoError(t, err)
	require.NoError(t, action.loadRemoteAgent(t.Context(), rc))
	err = action.validateA2ATarget(t.Context(), rc)
	require.ErrorContains(t, err, "a2a")
	require.Equal(t, 1, transport.requests)
}

func TestRemoteProtocolDoesNotInferCapabilitiesFromLocalYAML(t *testing.T) {
	for _, saved := range []bool{false, true} {
		t.Run(fmt.Sprintf("saved_endpoint=%t", saved), func(t *testing.T) {
			client := newHelpersTestAzdClient(t, &helpersProjectServer{project: &azdext.ProjectConfig{
				Path: t.TempDir(),
				Services: map[string]*azdext.ServiceConfig{
					"target": {
						Name: "target", Host: AiAgentHost, AdditionalProperties: mustStruct(t, map[string]any{
							"kind": "hosted", "name": "agent",
							"protocols": []any{map[string]any{"protocol": "a2a", "version": "1.0"}},
						}),
					},
				},
			}}, &helpersPromptServer{})
			rc := &remoteContext{
				name: "agent", serviceName: "target", azdClient: client,
				projectEndpoint: "https://account.services.ai.azure.com/api/projects/project", apiVersion: "v1",
			}
			if saved {
				rc.invocableProtocols = []agent_api.AgentProtocol{agent_api.AgentProtocolResponses}
			}
			reads := 0
			action := &InvokeAction{
				flags: &invokeFlags{}, noPrompt: true, resolvedRemoteContext: rc,
				agentReader: func(context.Context, *remoteContext) (*agent_api.AgentObject, error) {
					reads++
					return nil, &azcore.ResponseError{StatusCode: http.StatusForbidden}
				},
			}

			protocol, err := action.resolveProtocol(t.Context())
			if saved {
				require.NoError(t, err)
				require.Equal(t, agent_api.AgentProtocolResponses, protocol)
			} else {
				require.ErrorContains(t, err, "could not determine an invocable protocol")
				require.Contains(t, azdext.WrapError(err).GetSuggestion(), "--protocol")
			}
			require.Equal(t, 1, reads)
		})
	}
}

func TestA2ARemoteUsesLivePublishedProtocols(t *testing.T) {
	for _, tt := range []struct {
		name, endpoint, kind, wantError      string
		readDenied, missingEndpoint          bool
		historicalSession, historicalVersion bool
	}{
		{name: "disabled despite saved A2A endpoint", kind: "prompt",
			endpoint: `{"protocol_configuration":{"responses":{}}}`, wantError: "a2a"},
		{name: "empty published configuration is authoritative", kind: "prompt",
			endpoint: `{"protocol_configuration":{}}`, wantError: "a2a, responses"},
		{name: "empty legacy protocols are authoritative", kind: "prompt",
			endpoint: `{"protocols":[]}`, wantError: "a2a, responses"},
		{name: "prompt translation also requires Responses", kind: "prompt",
			endpoint: `{"protocol_configuration":{"a2a":{}}}`, wantError: "responses"},
		{name: "current protocol configuration", kind: "prompt",
			endpoint: `{"protocol_configuration":{"a2a":{},"responses":{}}}`},
		{name: "legacy enabled protocols", kind: "prompt",
			endpoint: `{"protocols":["responses","a2a"]}`},
		{name: "native hosted A2A does not require Responses", kind: "hosted",
			endpoint: `{"protocol_configuration":{"a2a":{}}}`},
		{name: "historical session does not inspect latest native compatibility", kind: "hosted",
			endpoint: `{"protocol_configuration":{"a2a":{}}}`, historicalSession: true},
		{name: "explicit version does not inspect latest native compatibility", kind: "hosted",
			endpoint: `{"protocol_configuration":{"a2a":{}}}`, historicalVersion: true},
		{name: "endpoint consumer cannot read metadata", readDenied: true},
		{name: "metadata omits endpoint configuration", missingEndpoint: true},
		{name: "metadata omits enabled protocol fields", kind: "prompt", endpoint: `{}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var sends int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				sends++
				assert.Equal(t, http.MethodPost, request.Method)
				assert.Equal(t, "/agents/agent/endpoint/protocols/a2a", request.URL.Path)
				assert.Equal(t, "1.0", request.Header.Get("A2A-Version"))
				if tt.historicalSession || tt.historicalVersion {
					assert.Equal(t, "bound-session", request.URL.Query().Get("agent_session_id"))
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","result":{"task":`+
					`{"artifacts":[{"parts":[{"text":"live-agent-result"}]}]}}}`)
			}))
			defer server.Close()
			rc := &remoteContext{
				name: "agent", projectEndpoint: server.URL, apiVersion: "v1",
				invocableProtocols: []agent_api.AgentProtocol{agent_api.AgentProtocolA2A},
			}
			reads := 0
			action := &InvokeAction{
				flags:      &invokeFlags{protocol: "a2a", message: "hello", a2aVersion: "1.0"},
				credential: responseTestCredential{}, resolvedRemoteContext: rc,
				agentReader: func(ctx context.Context, target *remoteContext) (*agent_api.AgentObject, error) {
					reads++
					require.Same(t, rc, target)
					if tt.readDenied {
						return nil, &azcore.ResponseError{StatusCode: http.StatusForbidden}
					}
					if tt.missingEndpoint {
						return &agent_api.AgentObject{Name: "agent"}, nil
					}
					var agent agent_api.AgentObject
					err := json.Unmarshal(fmt.Appendf(nil,
						`{"name":"agent","agent_endpoint":%s,"versions":{"latest":`+
							`{"version":"9","definition":{"kind":%q,"container_protocol_versions":`+
							`[{"protocol":"a2a","version":"0.3.0"}]}}}}`,
						tt.endpoint, tt.kind), &agent)
					return &agent, err
				},
			}
			if tt.historicalSession {
				action.flags.session = "bound-session"
			}
			if tt.historicalVersion {
				action.flags.version = "7"
				rc.version = "7"
				previous := createInvokeVersionSession
				t.Cleanup(func() { createInvokeVersionSession = previous })
				createInvokeVersionSession = func(
					_ context.Context, endpoint, name, version, apiVersion string,
				) (*agent_api.AgentSessionResource, error) {
					require.Equal(t, server.URL, endpoint)
					require.Equal(t, "agent", name)
					require.Equal(t, "7", version)
					require.Equal(t, "v1", apiVersion)
					return &agent_api.AgentSessionResource{AgentSessionID: "bound-session"}, nil
				}
			}

			output, err := captureStdout(t, func() error { return action.a2aRemote(t.Context(), "1.0") })
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				localError, ok := errors.AsType[*azdext.LocalError](err)
				require.True(t, ok)
				require.Equal(t, exterrors.CodeAgentEndpointProtocolNotEnabled, localError.Code)
				require.Zero(t, sends)
			} else {
				require.NoError(t, err)
				require.Contains(t, output, "live-agent-result")
				require.Equal(t, 1, sends)
			}
			require.Equal(t, 1, reads)
		})
	}
}

func TestRemoteContextResolutionDoesNotReadMetadata(t *testing.T) {
	for _, protocol := range []string{"responses", "invocations", ""} {
		t.Run("protocol="+protocol, func(t *testing.T) {
			const endpoint = "https://account.services.ai.azure.com/api/projects/project"
			projectServer := &helpersProjectServer{project: &azdext.ProjectConfig{
				Path: t.TempDir(),
				Services: map[string]*azdext.ServiceConfig{
					"target": {Name: "target", Host: AiAgentHost},
				},
			}}
			envServer := &testEnvironmentServiceServer{
				current: &azdext.Environment{Name: "test"},
				values: map[string]map[string]string{"test": {
					"AGENT_TARGET_NAME": "agent", "AGENT_TARGET_PROJECT_ENDPOINT": endpoint,
					"AGENT_TARGET_RESPONSES_ENDPOINT":         endpoint + "/responses",
					"AGENT_TARGET_PROTOCOL_ENDPOINTS_VERSION": "1",
				}},
			}
			t.Setenv("AZD_SERVER", newInvokeRemoteContextTestAzdServer(t, projectServer, envServer))
			transport := mockInvokeMetadata(t, http.StatusForbidden, `{}`)
			reads := 0
			action := &InvokeAction{
				flags: &invokeFlags{name: "target", protocol: protocol}, noPrompt: true,
				credential: responseTestCredential{},
				agentReader: func(context.Context, *remoteContext) (*agent_api.AgentObject, error) {
					reads++
					return nil, errors.New("metadata must not be read by shared context resolution")
				},
			}
			resolved, err := action.resolveRemoteContextForInvoke(t.Context())
			require.NoError(t, err)
			defer resolved.azdClient.Close()
			require.Equal(t, "agent", resolved.name)
			require.Equal(t, "target", resolved.serviceName)
			require.Equal(t, endpoint, resolved.projectEndpoint)
			require.Zero(t, reads)
			require.Zero(t, transport.requests)
			require.False(t, resolved.agentRead)
		})
	}
}

func TestLiveConfigurationReadHasIndependentDeadline(t *testing.T) {
	for _, tt := range []struct {
		name    string
		timeout int
		maxWait time.Duration
	}{
		{name: "default invocation timeout", timeout: defaultInvokeTimeoutSeconds, maxWait: 5 * time.Second},
		{name: "unlimited invocation timeout", timeout: 0, maxWait: 5 * time.Second},
		{name: "shorter invocation timeout", timeout: 1, maxWait: time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			action := &InvokeAction{
				flags: &invokeFlags{timeout: tt.timeout},
				agentReader: func(ctx context.Context, _ *remoteContext) (*agent_api.AgentObject, error) {
					deadline, ok := ctx.Deadline()
					require.True(t, ok, "optional metadata reads must have a deadline")
					require.Positive(t, time.Until(deadline))
					require.LessOrEqual(t, time.Until(deadline), tt.maxWait)
					return nil, &azcore.ResponseError{StatusCode: http.StatusForbidden}
				},
			}
			rc := &remoteContext{
				name: "agent", projectEndpoint: "https://account.services.ai.azure.com/api/projects/project",
			}
			require.NoError(t, action.loadRemoteAgent(t.Context(), rc))
		})
	}
}

func TestLiveConfigurationReadTimeoutFallsBack(t *testing.T) {
	rc := &remoteContext{
		name: "agent", projectEndpoint: "https://account.services.ai.azure.com/api/projects/project",
		invocableProtocols: []agent_api.AgentProtocol{agent_api.AgentProtocolResponses},
	}
	action := &InvokeAction{
		flags: &invokeFlags{timeout: 1}, resolvedRemoteContext: rc,
		agentReader: func(ctx context.Context, _ *remoteContext) (*agent_api.AgentObject, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Error("metadata read has no deadline")
				return nil, errors.New("missing metadata deadline")
			}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	protocol, err := action.resolveProtocol(t.Context())
	require.NoError(t, err)
	require.Equal(t, agent_api.AgentProtocolResponses, protocol)
	require.NoError(t, t.Context().Err(), "metadata deadline must not cancel the caller")
}

func TestLiveConfigurationReadPreservesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	action := &InvokeAction{
		flags: &invokeFlags{}, resolvedRemoteContext: &remoteContext{
			name: "agent", projectEndpoint: "https://account.services.ai.azure.com/api/projects/project",
		},
		agentReader: func(context.Context, *remoteContext) (*agent_api.AgentObject, error) {
			cancel()
			return nil, &azcore.ResponseError{StatusCode: http.StatusForbidden}
		},
	}
	err := action.loadRemoteAgent(ctx, action.resolvedRemoteContext)
	require.ErrorIs(t, err, context.Canceled)
}

func TestResolveDeployedProtocolUsesPersistedEndpointWithoutMetadata(t *testing.T) {
	t.Parallel()

	action := &InvokeAction{flags: &invokeFlags{}}
	protocol, err := action.resolveDeployedProtocol(
		t.Context(),
		&remoteContext{
			name: "agent",
			// This represents the endpoint data persisted by deployment. A
			// Foundry Agent Consumer can invoke this endpoint without
			// permission to read GET /agents/{name} metadata.
			invocableProtocols: invocableProtocolsFromEndpoints(map[agent_api.AgentProtocol]string{
				agent_api.AgentProtocolInvocations: "https://example.test/invocations",
			}),
		},
	)
	if err != nil {
		t.Fatalf("resolveDeployedProtocol() unexpected error: %v", err)
	}
	if protocol != agent_api.AgentProtocolInvocations {
		t.Errorf("protocol = %q, want %q", protocol, agent_api.AgentProtocolInvocations)
	}
}

func TestResolveDeployedProtocolUsesPersistedA2AEndpoint(t *testing.T) {
	t.Parallel()

	action := &InvokeAction{flags: &invokeFlags{}}
	protocol, err := action.resolveDeployedProtocol(
		t.Context(),
		&remoteContext{
			name: "agent",
			invocableProtocols: invocableProtocolsFromEndpoints(map[agent_api.AgentProtocol]string{
				agent_api.AgentProtocolA2A: "https://example.test/a2a",
			}),
		},
	)
	if err != nil {
		t.Fatalf("resolveDeployedProtocol() unexpected error: %v", err)
	}
	if protocol != agent_api.AgentProtocolA2A {
		t.Errorf("protocol = %q, want %q", protocol, agent_api.AgentProtocolA2A)
	}
}

func TestResolveDeployedProtocolRequiresExplicitProtocolWithoutMetadata(t *testing.T) {
	t.Parallel()

	action := &InvokeAction{flags: &invokeFlags{}}
	_, err := action.resolveDeployedProtocol(
		t.Context(),
		&remoteContext{name: "agent"},
	)
	if err == nil {
		t.Fatal("expected protocol selection error, got nil")
	}
	if !strings.Contains(err.Error(), "could not determine an invocable protocol") {
		t.Errorf("error = %q, want protocol selection guidance", err)
	}
	if suggestion := azdext.WrapError(err).GetSuggestion(); !strings.Contains(suggestion, "--protocol") {
		t.Errorf("suggestion = %q, want explicit protocol guidance", suggestion)
	}
}

func TestResolveDeployedProtocolRejectsUnsupportedPersistedMetadata(t *testing.T) {
	t.Parallel()

	action := &InvokeAction{flags: &invokeFlags{}}
	_, err := action.resolveDeployedProtocol(
		t.Context(),
		&remoteContext{
			name:                     "agent",
			deployedProtocolMetadata: true,
		},
	)
	if err == nil {
		t.Fatal("expected protocol selection error, got nil")
	}
	if !strings.Contains(err.Error(), "could not determine an invocable protocol") {
		t.Errorf("error = %q, want protocol selection guidance", err)
	}
}

func TestResolveDeployedProtocolRequiresRefreshForLegacyMetadata(t *testing.T) {
	t.Parallel()

	action := &InvokeAction{flags: &invokeFlags{}}
	_, err := action.resolveDeployedProtocol(
		t.Context(),
		&remoteContext{
			serviceName:                   "agent-service",
			deployedProtocolMetadataStale: true,
		},
	)
	if err == nil {
		t.Fatal("expected legacy metadata error, got nil")
	}
	if !strings.Contains(err.Error(), "older extension version") {
		t.Errorf("error = %q, want legacy metadata guidance", err)
	}
	suggestion := azdext.WrapError(err).GetSuggestion()
	if !strings.Contains(suggestion, "azd deploy agent-service") ||
		!strings.Contains(suggestion, "--protocol") {
		t.Errorf("suggestion = %q, want redeploy and explicit protocol guidance", suggestion)
	}
}

func TestResolveDeployedProtocolRequiresCompletedMetadata(t *testing.T) {
	t.Parallel()

	action := &InvokeAction{flags: &invokeFlags{}}
	_, err := action.resolveDeployedProtocol(
		t.Context(),
		&remoteContext{
			serviceName:                        "agent-service",
			deployedProtocolMetadataIncomplete: true,
		},
	)
	if err == nil {
		t.Fatal("expected incomplete metadata error, got nil")
	}
	if !strings.Contains(err.Error(), "metadata") ||
		!strings.Contains(err.Error(), "incomplete") {
		t.Errorf("error = %q, want incomplete metadata guidance", err)
	}
	suggestion := azdext.WrapError(err).GetSuggestion()
	if !strings.Contains(suggestion, "wait for the deployment") ||
		!strings.Contains(suggestion, "azd deploy agent-service") ||
		!strings.Contains(suggestion, "--protocol") {
		t.Errorf("suggestion = %q, want retry, redeploy, and explicit protocol guidance", suggestion)
	}
}

func TestResolveDeployedProtocolDeployHintShellRoundTrip(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not available on PATH")
	}

	serviceName := `bob's $(printf INJECTED) "agent"`
	for _, tc := range []struct {
		name string
		rc   *remoteContext
	}{
		{
			name: "incomplete metadata",
			rc:   &remoteContext{serviceName: serviceName, deployedProtocolMetadataIncomplete: true},
		},
		{
			name: "stale metadata",
			rc:   &remoteContext{serviceName: serviceName, deployedProtocolMetadataStale: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			action := &InvokeAction{flags: &invokeFlags{}}
			_, err := action.resolveDeployedProtocol(t.Context(), tc.rc)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			suggestion := azdext.WrapError(err).GetSuggestion()
			_, afterRun, found := strings.Cut(suggestion, "run `")
			if !found {
				t.Fatalf("expected backtick-wrapped deploy command in suggestion: %q", suggestion)
			}
			cmd, _, found := strings.Cut(afterRun, "` (POSIX shell) to refresh protocol metadata")
			if !found {
				t.Fatalf("expected deploy command suffix in suggestion: %q", suggestion)
			}
			script := `azd() { printf '%s\n' "$@"; }; ` + cmd
			// #nosec G204 -- test invokes system sh to verify deploy hint parses literally.
			out, execErr := exec.CommandContext(t.Context(), "sh", "-c", script).Output()
			if execErr != nil {
				t.Fatalf("sh -c failed: %v", execErr)
			}
			lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
			if len(lines) != 2 || lines[0] != "deploy" || lines[1] != serviceName {
				t.Fatalf("parsed args = %q, want [deploy %q]", lines, serviceName)
			}
		})
	}
}

func TestResolveDeployedProtocolDifferingVersionRequiresExplicitProtocol(t *testing.T) {
	t.Parallel()

	action := &InvokeAction{flags: &invokeFlags{}}
	_, err := action.resolveDeployedProtocol(
		t.Context(),
		&remoteContext{
			name:            "agent",
			version:         "1",
			deployedVersion: "2",
			invocableProtocols: []agent_api.AgentProtocol{
				agent_api.AgentProtocolInvocations,
			},
		},
	)
	if err == nil {
		t.Fatal("expected version mismatch error, got nil")
	}
	if !strings.Contains(err.Error(), `reflects version "2"`) {
		t.Errorf("error = %q, want deployed version 2 reference", err)
	}
	suggestion := azdext.WrapError(err).GetSuggestion()
	if !strings.Contains(suggestion, "--protocol") {
		t.Errorf("suggestion = %q, want explicit protocol guidance", suggestion)
	}
}

func TestResolveDeployedProtocolMatchingVersionUsesDeployedProtocol(t *testing.T) {
	t.Parallel()

	action := &InvokeAction{flags: &invokeFlags{}}
	protocol, err := action.resolveDeployedProtocol(
		t.Context(),
		&remoteContext{
			name:            "agent",
			version:         "2",
			deployedVersion: "2",
			invocableProtocols: []agent_api.AgentProtocol{
				agent_api.AgentProtocolInvocations,
			},
		},
	)
	if err != nil {
		t.Fatalf("resolveDeployedProtocol: %v", err)
	}
	if protocol != agent_api.AgentProtocolInvocations {
		t.Errorf("protocol = %q, want %q", protocol, agent_api.AgentProtocolInvocations)
	}
}

func TestResolveDeployedProtocolVersionWithoutDeployedVersionRequiresExplicitProtocol(t *testing.T) {
	t.Parallel()

	action := &InvokeAction{flags: &invokeFlags{}}
	_, err := action.resolveDeployedProtocol(
		t.Context(),
		&remoteContext{
			name:    "agent",
			version: "1",
			invocableProtocols: []agent_api.AgentProtocol{
				agent_api.AgentProtocolInvocations,
			},
		},
	)
	if err == nil {
		t.Fatal("expected version error, got nil")
	}
	if !strings.Contains(err.Error(), "the latest deployment") {
		t.Errorf("error = %q, want latest deployment reference", err)
	}
	suggestion := azdext.WrapError(err).GetSuggestion()
	if !strings.Contains(suggestion, "--protocol") {
		t.Errorf("suggestion = %q, want explicit protocol guidance", suggestion)
	}
}

func TestInvokeAutoDetectedA2AWithClientHeadersClosesAzdClient(t *testing.T) {
	const (
		serviceName = "target-agent"
		projectURL  = "https://account.services.ai.azure.com/api/projects/project"
	)

	projectServer := &helpersProjectServer{
		project: &azdext.ProjectConfig{
			Path: t.TempDir(),
			Services: map[string]*azdext.ServiceConfig{
				serviceName: {
					Name: serviceName,
					Host: AiAgentHost,
				},
			},
		},
	}
	environmentServer := &testEnvironmentServiceServer{
		current: &azdext.Environment{Name: "test"},
		values: map[string]map[string]string{
			"test": {
				"AGENT_TARGET_AGENT_NAME":                       "target-agent",
				"AGENT_TARGET_AGENT_PROTOCOL_ENDPOINTS_VERSION": "1",
				"AGENT_TARGET_AGENT_A2A_ENDPOINT":               "https://example.test/a2a",
			},
		},
	}
	address := newInvokeRemoteContextTestAzdServer(t, projectServer, environmentServer)
	t.Setenv("AZD_SERVER", address)
	t.Setenv("FOUNDRY_PROJECT_ENDPOINT", projectURL)
	stubAzdHostedSources(t, azdHostedSources{}, nil)

	header := make(http.Header)
	header.Set("x-client-test", "val")
	action := &InvokeAction{
		flags:         &invokeFlags{name: serviceName},
		clientHeaders: header,
		noPrompt:      true,
	}

	err := action.Run(t.Context())
	if err == nil {
		t.Fatal("expected validation error for a2a client headers, got nil")
	}
	if !strings.Contains(err.Error(), "--client-header is not supported with the a2a protocol") {
		t.Fatalf("error = %q, want client header validation error", err)
	}
	if action.resolvedRemoteContext != nil && action.resolvedRemoteContext.azdClient != nil {
		t.Fatal("azdClient was not closed after validation failure")
	}
}

func TestResolveAgentProtocolEndpointsPreservesUnsupportedMetadata(t *testing.T) {
	projectServer := &helpersProjectServer{
		project: &azdext.ProjectConfig{Services: map[string]*azdext.ServiceConfig{}},
	}
	environmentServer := &testEnvironmentServiceServer{
		current: &azdext.Environment{Name: "test"},
		values: map[string]map[string]string{
			"test": {
				"AGENT_AGENT_SERVICE_INVOCATIONS_WS_ENDPOINT":    "https://example.test/invocations_ws",
				"AGENT_AGENT_SERVICE_PROTOCOL_ENDPOINTS_VERSION": "1",
			},
		},
	}
	address := newInvokeRemoteContextTestAzdServer(
		t, projectServer, environmentServer,
	)
	t.Setenv("AZD_SERVER", address)

	client, err := azdext.NewAzdClient()
	if err != nil {
		t.Fatalf("NewAzdClient: %v", err)
	}
	defer client.Close()

	endpoints, present, stale, incomplete, err := resolveAgentProtocolEndpoints(
		t.Context(), client, "test", "agent-service",
	)
	if err != nil {
		t.Fatalf("resolveAgentProtocolEndpoints: %v", err)
	}
	if endpoints[agent_api.AgentProtocolInvocationsWS] == "" {
		t.Fatalf("endpoints = %v, want invocations_ws endpoint", endpoints)
	}
	if !present {
		t.Fatal("present = false, want endpoint metadata to be preserved")
	}
	if stale {
		t.Fatal("stale = true, want complete endpoint metadata")
	}
	if incomplete {
		t.Fatal("incomplete = true, want complete endpoint metadata")
	}
}

func TestResolveAgentProtocolEndpointsRejectsIncompleteMarker(t *testing.T) {
	projectServer := &helpersProjectServer{
		project: &azdext.ProjectConfig{Services: map[string]*azdext.ServiceConfig{}},
	}
	environmentServer := &testEnvironmentServiceServer{
		current: &azdext.Environment{Name: "test"},
		values: map[string]map[string]string{
			"test": {
				"AGENT_AGENT_SERVICE_PROTOCOL_ENDPOINTS_VERSION": "",
			},
		},
	}
	address := newInvokeRemoteContextTestAzdServer(
		t, projectServer, environmentServer,
	)
	t.Setenv("AZD_SERVER", address)

	client, err := azdext.NewAzdClient()
	if err != nil {
		t.Fatalf("NewAzdClient: %v", err)
	}
	defer client.Close()

	endpoints, present, stale, incomplete, err := resolveAgentProtocolEndpoints(
		t.Context(), client, "test", "agent-service",
	)
	if err != nil {
		t.Fatalf("resolveAgentProtocolEndpoints: %v", err)
	}
	if endpoints != nil || !present || stale || !incomplete {
		t.Fatalf(
			"endpoints = %v, present = %t, stale = %t, incomplete = %t, "+
				"want incomplete metadata",
			endpoints,
			present,
			stale,
			incomplete,
		)
	}
}

func TestResolveAgentProtocolEndpointsRejectsUnmarkedSingleProtocol(t *testing.T) {
	projectServer := &helpersProjectServer{
		project: &azdext.ProjectConfig{Services: map[string]*azdext.ServiceConfig{}},
	}
	environmentServer := &testEnvironmentServiceServer{
		current: &azdext.Environment{Name: "test"},
		values: map[string]map[string]string{
			"test": {
				"AGENT_AGENT_SERVICE_INVOCATIONS_ENDPOINT": "https://example.test/invocations",
			},
		},
	}
	address := newInvokeRemoteContextTestAzdServer(
		t, projectServer, environmentServer,
	)
	t.Setenv("AZD_SERVER", address)

	client, err := azdext.NewAzdClient()
	if err != nil {
		t.Fatalf("NewAzdClient: %v", err)
	}
	defer client.Close()

	endpoints, present, stale, incomplete, err := resolveAgentProtocolEndpoints(
		t.Context(), client, "test", "agent-service",
	)
	if err != nil {
		t.Fatalf("resolveAgentProtocolEndpoints: %v", err)
	}
	if endpoints != nil || !present || !stale {
		t.Fatalf(
			"endpoints = %v, present = %t, stale = %t, incomplete = %t, "+
				"want stale legacy metadata",
			endpoints,
			present,
			stale,
			incomplete,
		)
	}
	if incomplete {
		t.Fatal("incomplete = true, want legacy metadata")
	}
}

func TestResolveAgentProtocolEndpointsRejectsAmbiguousUnmarkedEndpoints(t *testing.T) {
	projectServer := &helpersProjectServer{
		project: &azdext.ProjectConfig{Services: map[string]*azdext.ServiceConfig{}},
	}
	environmentServer := &testEnvironmentServiceServer{
		current: &azdext.Environment{Name: "test"},
		values: map[string]map[string]string{
			"test": {
				"AGENT_AGENT_SERVICE_RESPONSES_ENDPOINT":   "https://example.test/responses",
				"AGENT_AGENT_SERVICE_INVOCATIONS_ENDPOINT": "https://example.test/invocations",
			},
		},
	}
	address := newInvokeRemoteContextTestAzdServer(
		t, projectServer, environmentServer,
	)
	t.Setenv("AZD_SERVER", address)

	client, err := azdext.NewAzdClient()
	if err != nil {
		t.Fatalf("NewAzdClient: %v", err)
	}
	defer client.Close()

	endpoints, present, stale, incomplete, err := resolveAgentProtocolEndpoints(
		t.Context(), client, "test", "agent-service",
	)
	if err != nil {
		t.Fatalf("resolveAgentProtocolEndpoints: %v", err)
	}
	if endpoints != nil || !present || !stale {
		t.Fatalf(
			"endpoints = %v, present = %t, stale = %t, incomplete = %t, "+
				"want stale legacy metadata",
			endpoints,
			present,
			stale,
			incomplete,
		)
	}
	if incomplete {
		t.Fatal("incomplete = true, want legacy metadata")
	}
}

func TestProtocolFlagValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    []string
		wantErr bool
		errSub  string
	}{
		{
			name:    "valid responses",
			args:    []string{"--protocol", "responses", "hello"},
			wantErr: false,
		},
		{
			name:    "valid invocations",
			args:    []string{"--protocol", "invocations", "hello"},
			wantErr: false,
		},
		{
			name:    "invalid protocol",
			args:    []string{"--protocol", "bogus", "hello"},
			wantErr: true,
			errSub:  "unsupported protocol",
		},
		{
			name:    "rejects --client-header with a2a",
			args:    []string{"--protocol", "a2a", "--client-header", "x-client-request-id: abc", "hello"},
			wantErr: true,
			errSub:  "--client-header is not supported with the a2a protocol",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cmd := newInvokeCommand(nil)
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if !strings.Contains(err.Error(), tt.errSub) {
					t.Errorf("error %q should contain %q", err.Error(), tt.errSub)
				}
			}
			// For valid protocols the command will still fail (no azd host),
			// but the error should NOT be about an invalid protocol.
			if !tt.wantErr && err != nil && strings.Contains(err.Error(), "unsupported protocol") {
				t.Errorf("unexpected validation error: %v", err)
			}
		})
	}
}

// TestAgentEndpointFlagValidation covers the up-front validation rules for --agent-endpoint.
// These run before any network call, so they exercise the cobra RunE error path directly.
func TestAgentEndpointFlagValidation(t *testing.T) {
	t.Parallel()

	const validURL = "https://acct.services.ai.azure.com/api/projects/proj/agents/" +
		"hello/endpoint/protocols/invocations?api-version=v1"

	tests := []struct {
		name    string
		args    []string
		wantErr bool
		errSub  string
	}{
		{
			name:    "rejects --local",
			args:    []string{"--agent-endpoint", validURL, "--local", "hi"},
			wantErr: true,
			errSub:  "cannot be combined with --local",
		},
		{
			name:    "rejects positional name",
			args:    []string{"--agent-endpoint", validURL, "myagent", "hi"},
			wantErr: true,
			errSub:  "positional agent name",
		},
		{
			name:    "rejects --port",
			args:    []string{"--agent-endpoint", validURL, "--port", "9999", "hi"},
			wantErr: true,
			errSub:  "cannot be combined with --port",
		},
		{
			name:    "rejects explicit --port at default value",
			args:    []string{"--agent-endpoint", validURL, "--port", "8088", "hi"},
			wantErr: true,
			errSub:  "cannot be combined with --port",
		},
		{
			name:    "rejects --protocol",
			args:    []string{"--agent-endpoint", validURL, "--protocol", "responses", "hi"},
			wantErr: true,
			errSub:  "cannot be combined with --protocol",
		},
		{
			name:    "rejects --protocol even when matching",
			args:    []string{"--agent-endpoint", validURL, "--protocol", "invocations", "hi"},
			wantErr: true,
			errSub:  "cannot be combined with --protocol",
		},
		{
			name:    "rejects malformed url",
			args:    []string{"--agent-endpoint", "https://evil.com/foo", "hi"},
			wantErr: true,
			errSub:  "Foundry host",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cmd := newInvokeCommand(nil)
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.errSub != "" && !strings.Contains(err.Error(), tt.errSub) {
					t.Errorf("error %q should contain %q", err.Error(), tt.errSub)
				}
			}
		})
	}
}

func TestResolveRemoteSessionID_ReusesCachedVersionSession(t *testing.T) {
	orig := createInvokeVersionSession
	t.Cleanup(func() { createInvokeVersionSession = orig })

	createInvokeVersionSession = func(
		context.Context,
		string,
		string,
		string,
		string,
	) (*agent_api.AgentSessionResource, error) {
		t.Fatal("createInvokeVersionSession should not be called when a cached session exists")
		return nil, nil
	}

	userConfig := newInvokeUserConfigServer()
	azdClient := newInvokeTestAzdClient(t, userConfig)
	projectEndpoint := "https://acct.services.ai.azure.com/api/projects/proj"
	agentKey := buildAgentKey(projectEndpoint, "hello", "3", false)
	saveAgentStateForTest(t, azdClient, agentKey, agentStateRecord{SessionID: "cached-session"})

	action := &InvokeAction{flags: &invokeFlags{version: "3"}}
	rc := &remoteContext{
		name:            "hello",
		projectEndpoint: projectEndpoint,
		version:         "3",
		agentKey:        agentKey,
		azdClient:       azdClient,
	}

	sid, err := action.resolveRemoteSessionID(t.Context(), rc)
	if err != nil {
		t.Fatalf("resolveRemoteSessionID: %v", err)
	}
	if sid != "cached-session" {
		t.Errorf("session id = %q, want cached-session", sid)
	}
}

func TestProjectExplicitVersionUsesVersionScopedSession(t *testing.T) {
	for _, tt := range []struct {
		name, protocol, cached, want string
	}{
		{name: "automatic protocol creates requested version session", want: "created-v7"},
		{name: "automatic protocol reuses requested version session", cached: "cached-v7", want: "cached-v7"},
		{name: "explicit protocol isolates requested version", protocol: "invocations", want: "created-v7"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AZD_CONFIG_DIR", t.TempDir())
			const endpoint = "https://account.services.ai.azure.com/api/projects/project"
			projectServer := &helpersProjectServer{project: &azdext.ProjectConfig{
				Path:     t.TempDir(),
				Services: map[string]*azdext.ServiceConfig{"target": {Name: "target", Host: AiAgentHost}},
			}}
			envServer := &testEnvironmentServiceServer{
				current: &azdext.Environment{Name: "test"},
				values: map[string]map[string]string{"test": {
					"AGENT_TARGET_NAME": "agent", "AGENT_TARGET_PROJECT_ENDPOINT": endpoint, "AGENT_TARGET_VERSION": "2",
					"AGENT_TARGET_ENDPOINT":                   endpoint + "/agents/agent/versions/2",
					"AGENT_TARGET_RESPONSES_ENDPOINT":         endpoint + "/responses",
					"AGENT_TARGET_PROTOCOL_ENDPOINTS_VERSION": "1",
				}},
			}
			t.Setenv("AZD_SERVER", newInvokeRemoteContextTestAzdServer(t, projectServer, envServer))
			oldKey := buildAgentKey(endpoint, "agent", "2", false)
			key := buildAgentKey(endpoint, "agent", "7", false)
			saveAgentStateForTest(t, nil, oldKey, agentStateRecord{SessionID: "cached-v2"})
			if tt.cached != "" {
				saveAgentStateForTest(t, nil, key, agentStateRecord{SessionID: tt.cached})
			}
			creates := 0
			previous := createInvokeVersionSession
			t.Cleanup(func() { createInvokeVersionSession = previous })
			createInvokeVersionSession = func(
				_ context.Context, project, name, version, _ string,
			) (*agent_api.AgentSessionResource, error) {
				creates++
				require.Equal(t, endpoint, project)
				require.Equal(t, "agent", name)
				require.Equal(t, "7", version)
				return &agent_api.AgentSessionResource{AgentSessionID: "created-v7"}, nil
			}
			action := &InvokeAction{
				flags: &invokeFlags{name: "target", version: "7", protocol: tt.protocol}, noPrompt: true,
				agentReader: func(context.Context, *remoteContext) (*agent_api.AgentObject, error) {
					var agent agent_api.AgentObject
					err := json.Unmarshal([]byte(`{"name":"agent","agent_endpoint":`+
						`{"protocol_configuration":{"invocations":{}}},"versions":{"latest":{"version":"7"}}}`), &agent)
					return &agent, err
				},
			}
			protocol, err := action.resolveProtocol(t.Context())
			require.NoError(t, err)
			require.Equal(t, agent_api.AgentProtocolInvocations, protocol)
			rc, err := action.resolveRemoteContextForInvoke(t.Context())
			require.NoError(t, err)
			defer rc.azdClient.Close()
			session, err := action.resolveRemoteSessionID(t.Context(), rc)
			require.NoError(t, err)
			require.Equal(t, tt.want, session)
			require.Equal(t, key, rc.agentKey)
			oldState := loadAgentStateForTest(t, rc.azdClient, oldKey)
			state := loadAgentStateForTest(t, rc.azdClient, key)
			require.NotNil(t, oldState)
			require.NotNil(t, state)
			require.Equal(t, "cached-v2", oldState.SessionID)
			require.Equal(t, tt.want, state.SessionID)
			wantCreates := 1
			if tt.cached != "" {
				wantCreates = 0
			}
			require.Equal(t, wantCreates, creates)
		})
	}
}

func TestResolveRemoteSessionID_NewSessionSkipsCachedVersionSession(t *testing.T) {
	orig := createInvokeVersionSession
	t.Cleanup(func() { createInvokeVersionSession = orig })

	var calls int
	createInvokeVersionSession = func(
		context.Context,
		string,
		string,
		string,
		string,
	) (*agent_api.AgentSessionResource, error) {
		calls++
		return &agent_api.AgentSessionResource{AgentSessionID: "fresh-session"}, nil
	}

	userConfig := newInvokeUserConfigServer()
	azdClient := newInvokeTestAzdClient(t, userConfig)
	projectEndpoint := "https://acct.services.ai.azure.com/api/projects/proj"
	agentKey := buildAgentKey(projectEndpoint, "hello", "3", false)
	saveAgentStateForTest(t, azdClient, agentKey, agentStateRecord{SessionID: "cached-session"})

	action := &InvokeAction{flags: &invokeFlags{version: "3", newSession: true}}
	rc := &remoteContext{
		name:            "hello",
		projectEndpoint: projectEndpoint,
		version:         "3",
		agentKey:        agentKey,
		azdClient:       azdClient,
	}

	sid, err := action.resolveRemoteSessionID(t.Context(), rc)
	if err != nil {
		t.Fatalf("resolveRemoteSessionID: %v", err)
	}
	if sid != "fresh-session" {
		t.Errorf("session id = %q, want fresh-session", sid)
	}
	if calls != 1 {
		t.Errorf("createInvokeVersionSession calls = %d, want 1", calls)
	}
}

func TestResolveRemoteSessionID_CreatesSessionForExplicitVersion(t *testing.T) {
	orig := createInvokeVersionSession
	t.Cleanup(func() { createInvokeVersionSession = orig })

	var calls int
	createInvokeVersionSession = func(
		ctx context.Context,
		projectEndpoint string,
		agentName string,
		agentVersion string,
		apiVersion string,
	) (*agent_api.AgentSessionResource, error) {
		calls++
		if projectEndpoint != "https://acct.services.ai.azure.com/api/projects/proj" {
			t.Errorf("projectEndpoint = %q", projectEndpoint)
		}
		if agentName != "hello" {
			t.Errorf("agentName = %q", agentName)
		}
		if agentVersion != "3" {
			t.Errorf("agentVersion = %q", agentVersion)
		}
		if apiVersion != "custom-version" {
			t.Errorf("apiVersion = %q", apiVersion)
		}
		return &agent_api.AgentSessionResource{AgentSessionID: "session-v3"}, nil
	}

	action := &InvokeAction{flags: &invokeFlags{version: "3"}}
	rc := &remoteContext{
		name:            "hello",
		projectEndpoint: "https://acct.services.ai.azure.com/api/projects/proj",
		version:         "3",
		apiVersion:      "custom-version",
		agentKey:        buildAgentKey("https://acct.services.ai.azure.com/api/projects/proj", "hello", "3", false),
	}

	sid, err := action.resolveRemoteSessionID(t.Context(), rc)
	if err != nil {
		t.Fatalf("resolveRemoteSessionID: %v", err)
	}
	if sid != "session-v3" {
		t.Errorf("session id = %q, want session-v3", sid)
	}
	if calls != 1 {
		t.Errorf("createInvokeVersionSession calls = %d, want 1", calls)
	}
}

func TestResolveRemoteSessionID_ExplicitSessionPreservedWithoutVersion(t *testing.T) {
	t.Parallel()

	action := &InvokeAction{flags: &invokeFlags{session: "existing-session"}}
	rc := &remoteContext{
		name:            "hello",
		projectEndpoint: "https://acct.services.ai.azure.com/api/projects/proj",
	}

	sid, err := action.resolveRemoteSessionID(t.Context(), rc)
	if err != nil {
		t.Fatalf("resolveRemoteSessionID: %v", err)
	}
	if sid != "existing-session" {
		t.Errorf("session id = %q, want existing-session", sid)
	}
}

func TestInvocationsRemoteOpenAPIProbeUsesInvocationSession(t *testing.T) {
	tests := []struct {
		name                       string
		invocationCount            int
		newSession                 bool
		explicitSession            string
		initialSavedSession        string
		includeResponseSessionID   bool
		invocationStatus           int
		openAPIStatus              int
		openAPIBody                string
		wantPostSessionIDs         []string
		wantOpenAPIProbeSessionIDs []string
		wantCreatedSessions        int
		wantError                  bool
	}{
		{
			name:                       "new session probes use server-assigned sessions",
			invocationCount:            2,
			newSession:                 true,
			includeResponseSessionID:   true,
			invocationStatus:           http.StatusOK,
			openAPIStatus:              http.StatusNotFound,
			wantPostSessionIDs:         []string{"", ""},
			wantOpenAPIProbeSessionIDs: []string{"session-1", "session-2"},
			wantCreatedSessions:        2,
		},
		{
			name:                       "saved session is reused by probes",
			invocationCount:            2,
			includeResponseSessionID:   true,
			invocationStatus:           http.StatusOK,
			openAPIStatus:              http.StatusNotFound,
			wantPostSessionIDs:         []string{"", "session-1"},
			wantOpenAPIProbeSessionIDs: []string{"session-1", "session-1"},
			wantCreatedSessions:        1,
		},
		{
			name:                       "explicit session is reused by probe",
			invocationCount:            1,
			explicitSession:            "existing-session",
			includeResponseSessionID:   true,
			invocationStatus:           http.StatusOK,
			openAPIStatus:              http.StatusNotFound,
			wantPostSessionIDs:         []string{"existing-session"},
			wantOpenAPIProbeSessionIDs: []string{"existing-session"},
		},
		{
			name:                       "explicit session query preserves encoded characters",
			invocationCount:            1,
			explicitSession:            "session +&/?",
			includeResponseSessionID:   true,
			invocationStatus:           http.StatusOK,
			openAPIStatus:              http.StatusNotFound,
			wantPostSessionIDs:         []string{"session +&/?"},
			wantOpenAPIProbeSessionIDs: []string{"session +&/?"},
		},
		{
			name:                "fresh invocation without ID does not use old saved session",
			invocationCount:     1,
			newSession:          true,
			initialSavedSession: "old-session",
			invocationStatus:    http.StatusOK,
			wantPostSessionIDs:  []string{""},
			wantCreatedSessions: 1,
		},
		{
			name:                     "missing response session skips probe",
			invocationCount:          1,
			newSession:               true,
			invocationStatus:         http.StatusOK,
			includeResponseSessionID: false,
			wantPostSessionIDs:       []string{""},
			wantCreatedSessions:      1,
		},
		{
			name:                     "failed invocation skips probe",
			invocationCount:          1,
			newSession:               true,
			includeResponseSessionID: true,
			invocationStatus:         http.StatusInternalServerError,
			wantPostSessionIDs:       []string{""},
			wantCreatedSessions:      1,
			wantError:                true,
		},
		{
			name:                       "successful probe is cached",
			invocationCount:            2,
			includeResponseSessionID:   true,
			invocationStatus:           http.StatusOK,
			openAPIStatus:              http.StatusOK,
			openAPIBody:                `{"openapi":"3.0.0"}`,
			wantPostSessionIDs:         []string{"", "session-1"},
			wantOpenAPIProbeSessionIDs: []string{"session-1"},
			wantCreatedSessions:        1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AZD_CONFIG_DIR", t.TempDir())
			projectPath := t.TempDir()
			configDir := filepath.Join(projectPath, ".azure", "test")
			if err := os.MkdirAll(configDir, 0o700); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}

			projectServer := &helpersProjectServer{
				project: &azdext.ProjectConfig{Path: projectPath},
			}
			environmentServer := &testEnvironmentServiceServer{
				current: &azdext.Environment{Name: "test"},
			}
			t.Setenv("AZD_SERVER", newInvokeRemoteContextTestAzdServer(
				t, projectServer, environmentServer,
			))
			if tt.initialSavedSession != "" {
				client, err := azdext.NewAzdClient()
				require.NoError(t, err)
				require.NoError(t, setAgentSpecificContextValue(
					t.Context(), client, "sessions", "test-agent", tt.initialSavedSession,
				))
				client.Close()
			}

			type observedRequest struct {
				method        string
				path          string
				sessionID     string
				apiVersion    string
				authorization string
				userAgent     string
				userIdentity  string
				clientID      string
			}
			var mu sync.Mutex
			var requests []observedRequest
			createdSessions := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sessionID := r.URL.Query().Get("agent_session_id")
				mu.Lock()
				if sessionID == "" {
					createdSessions++
				}
				requests = append(requests, observedRequest{
					method:        r.Method,
					path:          r.URL.Path,
					sessionID:     sessionID,
					apiVersion:    r.URL.Query().Get("api-version"),
					authorization: r.Header.Get("Authorization"),
					userAgent:     r.Header.Get("User-Agent"),
					userIdentity:  r.Header.Get("x-ms-user-identity"),
					clientID:      r.Header.Get("x-client-request-id"),
				})

				if r.Method == http.MethodGet {
					mu.Unlock()
					if tt.openAPIStatus == http.StatusOK {
						_, _ = io.WriteString(w, tt.openAPIBody)
					} else {
						w.WriteHeader(tt.openAPIStatus)
					}
					return
				}

				if r.Method != http.MethodPost {
					mu.Unlock()
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				if sessionID == "" {
					sessionID = fmt.Sprintf("session-%d", createdSessions)
				}
				mu.Unlock()

				if tt.includeResponseSessionID {
					w.Header().Set("x-agent-session-id", sessionID)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.invocationStatus)
				if tt.invocationStatus >= http.StatusBadRequest {
					_, _ = io.WriteString(w, `{"error":{"message":"invocation rejected"}}`)
					return
				}
				_, _ = io.WriteString(w, `{"result":"ok"}`)
			}))
			defer server.Close()

			for range tt.invocationCount {
				azdClient, err := azdext.NewAzdClient()
				if err != nil {
					t.Fatalf("NewAzdClient: %v", err)
				}
				action := &InvokeAction{
					flags: &invokeFlags{
						message:    `{"input":"test"}`,
						newSession: tt.newSession,
						session:    tt.explicitSession,
						outputFmt:  outputRaw,
						userIdentityFlags: userIdentityFlags{
							userIdentity: "user-1",
						},
					},
					clientHeaders: http.Header{
						"X-Client-Request-Id": []string{"request-1"},
					},
					credential: responseTestCredential{},
					resolvedRemoteContext: &remoteContext{
						projectEndpoint: server.URL,
						name:            "agent",
						apiVersion:      "v1",
						agentKey:        "test-agent",
						azdClient:       azdClient,
					},
				}

				_, err = captureStdout(t, func() error {
					return action.invocationsRemote(t.Context())
				})
				if tt.wantError {
					if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
						t.Fatalf("invocationsRemote error = %v, want HTTP 500", err)
					}
				} else if err != nil {
					t.Fatalf("invocationsRemote: %v", err)
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if createdSessions != tt.wantCreatedSessions {
				t.Errorf("created sessions = %d, want %d", createdSessions, tt.wantCreatedSessions)
			}

			requestIndex := 0
			invocationPath := "/agents/agent/endpoint/protocols/invocations"
			for i, wantSessionID := range tt.wantPostSessionIDs {
				if requestIndex >= len(requests) {
					t.Fatalf("missing POST request %d", i+1)
				}
				post := requests[requestIndex]
				requestIndex++
				if post.method != http.MethodPost ||
					post.path != invocationPath ||
					post.sessionID != wantSessionID {
					t.Errorf("POST request %d = %+v", i+1, post)
				}
				if post.apiVersion != "v1" ||
					post.authorization != "Bearer test-token" ||
					post.userAgent != useragent.Default() ||
					post.userIdentity != "user-1" ||
					post.clientID != "request-1" {
					t.Errorf("POST request %d headers/query = %+v", i+1, post)
				}

				if i >= len(tt.wantOpenAPIProbeSessionIDs) {
					continue
				}
				if requestIndex >= len(requests) {
					t.Fatalf("missing OpenAPI request %d", i+1)
				}
				probe := requests[requestIndex]
				requestIndex++
				if probe.method != http.MethodGet ||
					probe.path != invocationPath+"/docs/openapi.json" ||
					probe.sessionID != tt.wantOpenAPIProbeSessionIDs[i] {
					t.Errorf("OpenAPI request %d = %+v", i+1, probe)
				}
				if probe.apiVersion != "v1" ||
					probe.authorization != "Bearer test-token" ||
					probe.userAgent != useragent.Default() ||
					probe.userIdentity != "user-1" ||
					probe.clientID != "request-1" {
					t.Errorf("OpenAPI request %d headers/query = %+v", i+1, probe)
				}
			}
			if requestIndex != len(requests) {
				t.Errorf("unexpected requests: got %d, checked %d", len(requests), requestIndex)
			}

			if tt.openAPIStatus == http.StatusOK {
				cachedSpec, err := os.ReadFile(filepath.Join(configDir, "openapi-agent-remote.json"))
				if err != nil {
					t.Fatalf("ReadFile cached OpenAPI spec: %v", err)
				}
				if string(cachedSpec) != tt.openAPIBody {
					t.Errorf("cached OpenAPI spec = %q, want %q", cachedSpec, tt.openAPIBody)
				}
			}
		})
	}
}

func TestVersionedExplicitConversationPersistsUnderVersionKey(t *testing.T) {
	t.Parallel()

	userConfig := newInvokeUserConfigServer()
	azdClient := newInvokeTestAzdClient(t, userConfig)
	projectEndpoint := "https://acct.services.ai.azure.com/api/projects/proj"
	versionedKey := buildAgentKey(projectEndpoint, "hello", "3", false)

	got, err := resolveConversationID(
		t.Context(),
		azdClient,
		versionedKey,
		"existing-conversation",
		false,
		projectEndpoint,
		"token",
		"hello",
		"v1",
		nil,
	)
	if err != nil {
		t.Fatalf("resolveConversationID: %v", err)
	}
	if got != "existing-conversation" {
		t.Fatalf("conversation = %q, want existing-conversation", got)
	}

	record := loadAgentStateForTest(t, azdClient, versionedKey)
	if got := record.ConversationID; got != "existing-conversation" {
		t.Fatalf("persisted conversation = %q, want existing-conversation", got)
	}
}

func TestHandleInvocationSync(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		body    string
		wantErr bool
		errMsg  string
	}{
		{
			name:    "json result",
			body:    `{"result": "hello"}`,
			wantErr: false,
		},
		{
			name:    "plain text result",
			body:    "Hello from agent",
			wantErr: false,
		},
		{
			name:    "error envelope with code",
			body:    `{"error": {"code": "bad_request", "message": "invalid input"}}`,
			wantErr: true,
			errMsg:  "agent error (bad_request): invalid input",
		},
		{
			name:    "error envelope with type",
			body:    `{"error": {"type": "validation_error", "message": "missing field"}}`,
			wantErr: true,
			errMsg:  "agent error (validation_error): missing field",
		},
		{
			name:    "error envelope with no code or type",
			body:    `{"error": {"message": "something went wrong"}}`,
			wantErr: true,
			errMsg:  "agent error: something went wrong",
		},
		{
			name:    "empty body",
			body:    "",
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reader := strings.NewReader(tt.body)
			err := handleInvocationSync(reader, "test-agent")

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.errMsg != "" && err.Error() != tt.errMsg {
					t.Errorf("error = %q, want %q", err.Error(), tt.errMsg)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestHandleInvocationSSE(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		input      string
		agentName  string
		wantErr    bool
		errMsg     string
		wantOutput string
	}{
		{
			name:       "simple data lines produce separate output lines with prefix",
			input:      "data: Hello \ndata: world!\n\n",
			agentName:  "test-agent",
			wantOutput: "[test-agent] Hello \nworld!\n",
		},
		{
			name:       "single data line gets prefix and newline",
			input:      "data: only-one\n\n",
			agentName:  "my-bot",
			wantOutput: "[my-bot] only-one\n",
		},
		{
			name:       "DONE signal ends stream, only preceding data printed",
			input:      "data: Hello\ndata: [DONE]\ndata: ignored\n\n",
			agentName:  "test-agent",
			wantOutput: "[test-agent] Hello\n",
		},
		{
			name:      "error envelope in data",
			input:     `data: {"error": {"code": "rate_limit", "message": "too many requests"}}` + "\n\n",
			agentName: "test-agent",
			wantErr:   true,
			errMsg:    "agent error (rate_limit): too many requests",
		},
		{
			name:      "error envelope with type only",
			input:     `data: {"error": {"type": "server_error", "message": "crash"}}` + "\n\n",
			agentName: "test-agent",
			wantErr:   true,
			errMsg:    "agent error (server_error): crash",
		},
		{
			name:       "empty stream produces no output",
			input:      "",
			agentName:  "test-agent",
			wantOutput: "",
		},
		{
			name:       "non-data lines ignored",
			input:      "event: custom\nid: 123\ndata: content\n\n",
			agentName:  "test-agent",
			wantOutput: "[test-agent] content\n",
		},
		{
			name:       "three data lines produce three output lines",
			input:      "data: line1\ndata: line2\ndata: line3\n\n",
			agentName:  "agent",
			wantOutput: "[agent] line1\nline2\nline3\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			reader := strings.NewReader(tt.input)
			err := handleInvocationSSE(&buf, reader, tt.agentName)

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.errMsg != "" && err.Error() != tt.errMsg {
					t.Errorf("error = %q, want %q", err.Error(), tt.errMsg)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got := buf.String(); got != tt.wantOutput {
					t.Errorf("output mismatch\ngot:  %q\nwant: %q", got, tt.wantOutput)
				}
			}
		})
	}
}

func TestHandleInvocationResponse_Routing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		statusCode  int
		contentType string
		body        string
		headers     map[string]string
		wantErr     bool
		errContains string
	}{
		{
			name:        "200 with JSON routes to sync",
			statusCode:  200,
			contentType: "application/json",
			body:        `{"result": "ok"}`,
			wantErr:     false,
		},
		{
			name:        "200 with SSE routes to streaming",
			statusCode:  200,
			contentType: "text/event-stream",
			body:        "data: hello\n\n",
			wantErr:     false,
		},
		{
			name:        "202 without invocation ID returns error",
			statusCode:  202,
			contentType: "application/json",
			body:        `{"status": "accepted"}`,
			wantErr:     true,
			errContains: "no invocation ID found",
		},
		{
			name:        "400 returns HTTP error",
			statusCode:  400,
			contentType: "application/json",
			body:        `{"error": "bad request"}`,
			wantErr:     true,
			errContains: "HTTP 400",
		},
		{
			name:        "500 returns HTTP error",
			statusCode:  500,
			contentType: "text/plain",
			body:        "Internal Server Error",
			wantErr:     true,
			errContains: "HTTP 500",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resp := &http.Response{
				StatusCode: tt.statusCode,
				Status:     http.StatusText(tt.statusCode),
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(tt.body)),
				Request:    &http.Request{},
			}
			resp.Header.Set("Content-Type", tt.contentType)
			for k, v := range tt.headers {
				resp.Header.Set(k, v)
			}

			err := handleInvocationResponse(
				t.Context(), resp, "", "", "test-agent", 10*time.Second, "", nil, false, nil, nil,
			)

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("error = %q, want containing %q", err.Error(), tt.errContains)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestResolveBody(t *testing.T) {
	t.Parallel()

	t.Run("message string", func(t *testing.T) {
		t.Parallel()

		action := &InvokeAction{
			flags: &invokeFlags{message: "Hello!"},
		}
		body, label, err := action.resolveBody()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(body) != "Hello!" {
			t.Errorf("body = %q, want %q", string(body), "Hello!")
		}
		if !strings.Contains(label, "Hello!") {
			t.Errorf("label = %q, want it to contain the message", label)
		}
	})

	t.Run("input file", func(t *testing.T) {
		t.Parallel()

		tmpDir := t.TempDir()
		filePath := filepath.Join(tmpDir, "request.json")
		content := `{"task": "summarize", "text": "long text..."}`
		if err := os.WriteFile(filePath, []byte(content), 0600); err != nil {
			t.Fatalf("failed to write temp file: %v", err)
		}

		action := &InvokeAction{
			flags: &invokeFlags{inputFile: filePath},
		}
		body, label, err := action.resolveBody()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(body) != content {
			t.Errorf("body = %q, want %q", string(body), content)
		}
		if !strings.Contains(label, "request.json") {
			t.Errorf("label = %q, want it to contain the filename", label)
		}
	})

	t.Run("missing file returns error", func(t *testing.T) {
		t.Parallel()

		action := &InvokeAction{
			flags: &invokeFlags{inputFile: "/nonexistent/path/file.json"},
		}
		_, _, err := action.resolveBody()
		if err == nil {
			t.Fatal("expected error for missing file, got nil")
		}
		if !strings.Contains(err.Error(), "failed to read input file") {
			t.Errorf("error = %q, want it to mention failed to read", err.Error())
		}
	})
}

func TestHandleInvocationLRO(t *testing.T) {
	// Override poll interval for fast tests. Not parallel since we modify a package var.
	origInterval := defaultLROPollInterval
	defaultLROPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { defaultLROPollInterval = origInterval })

	tests := []struct {
		name string
		// initial202Header sets the x-agent-invocation-id on the 202 response.
		// If empty, initial202Body should contain invocation_id.
		initial202Header string
		initial202Body   string
		// pollResponses is a sequence of responses the poll server returns.
		// Each entry is a status code + body pair.
		pollResponses []pollStep
		timeout       time.Duration
		wantErr       bool
		errContains   string
	}{
		{
			name:             "happy path — completed on first poll",
			initial202Header: "inv-001",
			initial202Body:   `{"status":"accepted"}`,
			pollResponses: []pollStep{
				{status: 200, body: `{"status":"completed","result":"done"}`},
			},
			timeout: 10 * time.Second,
			wantErr: false,
		},
		{
			name:             "invocation ID from body when header is missing",
			initial202Header: "",
			initial202Body:   `{"invocation_id":"inv-from-body","status":"accepted"}`,
			pollResponses: []pollStep{
				{status: 200, body: `{"status":"completed","result":"ok"}`},
			},
			timeout: 10 * time.Second,
			wantErr: false,
		},
		{
			name:             "poll returns running then completed",
			initial202Header: "inv-002",
			initial202Body:   `{"status":"accepted"}`,
			pollResponses: []pollStep{
				{status: 200, body: `{"status":"running"}`},
				{status: 200, body: `{"status":"completed","result":"done"}`},
			},
			timeout: 10 * time.Second,
			wantErr: false,
		},
		{
			name:             "poll returns 404 then completed",
			initial202Header: "inv-003",
			initial202Body:   `{}`,
			pollResponses: []pollStep{
				{status: 404, body: "not found"},
				{status: 200, body: `{"status":"completed","result":"ok"}`},
			},
			timeout: 10 * time.Second,
			wantErr: false,
		},
		{
			name:             "poll returns failed with error details",
			initial202Header: "inv-004",
			initial202Body:   `{}`,
			pollResponses: []pollStep{
				{status: 200, body: `{"status":"failed","error":{"code":"runtime_error","message":"agent crashed"}}`},
			},
			timeout:     10 * time.Second,
			wantErr:     true,
			errContains: "invocation failed (runtime_error): agent crashed",
		},
		{
			name:             "poll returns cancelled",
			initial202Header: "inv-005",
			initial202Body:   `{}`,
			pollResponses: []pollStep{
				{status: 200, body: `{"status":"cancelled"}`},
			},
			timeout:     10 * time.Second,
			wantErr:     true,
			errContains: "invocation was cancelled",
		},
		{
			name:             "poll returns HTTP 500 error",
			initial202Header: "inv-006",
			initial202Body:   `{}`,
			pollResponses: []pollStep{
				{status: 500, body: "Internal Server Error"},
			},
			timeout:     10 * time.Second,
			wantErr:     true,
			errContains: "HTTP 500",
		},
		{
			name:             "timeout waiting for completion",
			initial202Header: "inv-007",
			initial202Body:   `{}`,
			pollResponses: []pollStep{
				// Always returns running — will repeat until timeout
				{status: 200, body: `{"status":"running"}`, repeat: true},
			},
			timeout:     100 * time.Millisecond,
			wantErr:     true,
			errContains: "timed out",
		},
		{
			name:             "no timeout polls until completion",
			initial202Header: "inv-009",
			initial202Body:   `{}`,
			pollResponses: []pollStep{
				{status: 200, body: `{"status":"running"}`},
				{status: 200, body: `{"status":"running"}`},
				{status: 200, body: `{"status":"completed","result":"ok"}`},
			},
			timeout: 0,
			wantErr: false,
		},
		{
			name:             "retry-after header is respected",
			initial202Header: "inv-008",
			initial202Body:   `{}`,
			pollResponses: []pollStep{
				{status: 200, body: `{"status":"running"}`, retryAfter: "1"},
				{status: 200, body: `{"status":"completed","result":"ok"}`},
			},
			timeout: 10 * time.Second,
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pollIndex := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if pollIndex >= len(tt.pollResponses) {
					// Repeat last response if marked as repeating
					last := tt.pollResponses[len(tt.pollResponses)-1]
					if last.repeat {
						if last.retryAfter != "" {
							w.Header().Set("Retry-After", last.retryAfter)
						}
						w.WriteHeader(last.status)
						_, _ = w.Write([]byte(last.body))
						return
					}
					// Shouldn't reach here in well-formed tests
					w.WriteHeader(500)
					_, _ = w.Write([]byte("unexpected poll"))
					return
				}
				step := tt.pollResponses[pollIndex]
				pollIndex++
				if step.retryAfter != "" {
					w.Header().Set("Retry-After", step.retryAfter)
				}
				w.WriteHeader(step.status)
				_, _ = w.Write([]byte(step.body))
			}))
			defer srv.Close()

			// Build a fake 202 response whose Request.URL points at our test server
			// so the poll URL derivation works.
			reqURL, _ := url.Parse(srv.URL + "/invocations?api-version=test")
			resp := &http.Response{
				StatusCode: http.StatusAccepted,
				Status:     "202 Accepted",
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(tt.initial202Body)),
				Request:    &http.Request{URL: reqURL},
			}
			if tt.initial202Header != "" {
				resp.Header.Set("x-agent-invocation-id", tt.initial202Header)
			}

			err := handleInvocationLRO(t.Context(), resp, "", "", "test-agent", tt.timeout, "", nil, false, nil, nil)

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("error = %q, want containing %q", err.Error(), tt.errContains)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestHandleInvocationLRO_PropagatesUserIdentityHeader(t *testing.T) {
	pollRequests := captureInvocationLROPollRequests(
		t,
		"token",
		&agent_api.SessionRequestOptions{
			UserIdentity: "user-1",
		},
		`{"status":"running"}`,
		`{"status":"completed"}`,
	)
	if len(pollRequests) < 2 {
		t.Fatalf("poll request count = %d, want at least 2", len(pollRequests))
	}
	assertPollRequestsHaveHeaders(t, pollRequests, "user-1")
}

func TestHandleInvocationLRO_PropagatesPartialUserIdentityHeader(t *testing.T) {
	pollRequests := captureInvocationLROPollRequests(
		t,
		"token",
		&agent_api.SessionRequestOptions{
			UserIdentity: "user-1",
		},
	)
	assertPollRequestsHaveHeaders(t, pollRequests, "user-1")
}

func TestHandleInvocationLRO_LocalPollingOmitsExtensionUserAgent(t *testing.T) {
	pollRequests := captureInvocationLROPollRequests(t, "", nil)
	for i, r := range pollRequests {
		pollNumber := i + 1
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("poll %d: Authorization = %q, want no authentication header", pollNumber, got)
		}
		if got := r.UserAgent(); strings.Contains(got, useragent.Default()) {
			t.Errorf("poll %d: User-Agent = %q, want no extension User-Agent", pollNumber, got)
		}
	}
}

func captureInvocationLROPollRequests(
	t *testing.T,
	bearerToken string,
	options *agent_api.SessionRequestOptions,
	pollBodies ...string,
) []*http.Request {
	t.Helper()

	origInterval := defaultLROPollInterval
	defaultLROPollInterval = time.Millisecond
	t.Cleanup(func() { defaultLROPollInterval = origInterval })

	// Use two-poll scenario: first poll returns "running", second returns "completed".
	// Verify the headers on every poll, not just the first.
	if len(pollBodies) == 0 {
		pollBodies = []string{
			`{"status":"running"}`,
			`{"status":"completed"}`,
		}
	}

	numPolls := len(pollBodies)
	pollReqCh := make(chan *http.Request, numPolls)
	respQueue := make(chan string, numPolls)
	for _, body := range pollBodies {
		respQueue <- body
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pollReqCh <- r
		body := <-respQueue
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	reqURL, _ := url.Parse(srv.URL + "/invocations?api-version=test")
	resp := &http.Response{
		StatusCode: http.StatusAccepted,
		Status:     "202 Accepted",
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(`{"status":"accepted"}`)),
		Request:    &http.Request{URL: reqURL},
	}
	resp.Header.Set("x-agent-invocation-id", "inv-headers")

	err := handleInvocationLRO(
		t.Context(),
		resp,
		"",
		bearerToken,
		"test-agent",
		time.Second,
		"",
		options,
		false,
		nil,
		nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	close(pollReqCh)
	pollRequests := make([]*http.Request, 0, numPolls)
	for r := range pollReqCh {
		pollRequests = append(pollRequests, r)
	}
	if len(pollRequests) != numPolls {
		t.Errorf("expected %d poll requests, got %d", numPolls, len(pollRequests))
	}

	return pollRequests
}

func assertPollRequestsHaveHeaders(
	t *testing.T,
	pollRequests []*http.Request,
	wantUser string,
) {
	t.Helper()

	for i, r := range pollRequests {
		pollNumber := i + 1
		if got, want := r.UserAgent(), useragent.Default(); got != want {
			t.Errorf("poll %d: User-Agent = %q, want %q", pollNumber, got, want)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer token" {
			t.Errorf("poll %d: Authorization = %q, want Bearer token", pollNumber, got)
		}
		if got := r.Header.Get(agent_api.UserIdentityHeader); got != wantUser {
			t.Errorf("poll %d: %s = %q, want %q", pollNumber, agent_api.UserIdentityHeader, got, wantUser)
		}
	}
}

type pollStep struct {
	status     int
	body       string
	retryAfter string
	repeat     bool
}

func TestCreateConversation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		agentName  string
		statusCode int
		body       string
		wantID     string
		wantErr    bool
		errContain string
	}{
		{
			name:       "success returns conversation ID",
			agentName:  "my-agent",
			statusCode: 200,
			body:       `{"id":"conv-abc123"}`,
			wantID:     "conv-abc123",
		},
		{
			name:       "HTTP 400 returns error",
			agentName:  "my-agent",
			statusCode: 400,
			body:       `{"error":"bad request"}`,
			wantErr:    true,
			errContain: "failed with HTTP 400",
		},
		{
			name:       "HTTP 500 returns error",
			agentName:  "my-agent",
			statusCode: 500,
			body:       `{"error":"internal"}`,
			wantErr:    true,
			errContain: "failed with HTTP 500",
		},
		{
			name:       "response missing id field",
			agentName:  "my-agent",
			statusCode: 200,
			body:       `{"status":"ok"}`,
			wantErr:    true,
			errContain: "missing 'id' field",
		},
		{
			name:       "response with non-string id",
			agentName:  "my-agent",
			statusCode: 200,
			body:       `{"id":12345}`,
			wantErr:    true,
			errContain: "missing 'id' field",
		},
		{
			name:       "invalid JSON response",
			agentName:  "my-agent",
			statusCode: 200,
			body:       `not-json`,
			wantErr:    true,
			errContain: "invalid character",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Verify request method
				if r.Method != http.MethodPost {
					t.Errorf("method = %s, want POST", r.Method)
				}

				// Verify path includes the agent name and conversations endpoint
				wantPath := "/agents/" + tt.agentName +
					"/endpoint/protocols/openai/conversations"
				if r.URL.Path != wantPath {
					t.Errorf("path = %s, want %s", r.URL.Path, wantPath)
				}

				// The api-version must travel as a query parameter, not in the route.
				if got := r.URL.Query().Get("api-version"); got != "v1" {
					t.Errorf("api-version = %q, want %q", got, "v1")
				}

				// Verify auth header
				if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
					t.Errorf("Authorization = %q, want %q", got, "Bearer test-token")
				}

				// Verify content type
				if got := r.Header.Get("Content-Type"); got != "application/json" {
					t.Errorf("Content-Type = %q, want %q", got, "application/json")
				}

				if got := r.Header.Get("User-Agent"); got != useragent.Default() {
					t.Errorf("User-Agent = %q, want %q", got, useragent.Default())
				}

				w.WriteHeader(tt.statusCode)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			id, err := createConversation(t.Context(), srv.URL, tt.agentName, "test-token", "v1", nil)

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.errContain != "" &&
					!strings.Contains(err.Error(), tt.errContain) {
					t.Errorf("error = %q, want substring %q",
						err.Error(), tt.errContain)
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if id != tt.wantID {
				t.Errorf("id = %q, want %q", id, tt.wantID)
			}
		})
	}
}

func TestCreateConversation_PropagatesUserIdentityHeader(t *testing.T) {
	t.Parallel()

	reqCh := make(chan *http.Request, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCh <- r
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"conv-headers"}`))
	}))
	defer srv.Close()

	id, err := createConversation(
		t.Context(),
		srv.URL,
		"my-agent",
		"test-token",
		"v1",
		&agent_api.SessionRequestOptions{
			UserIdentity: "user-1",
		},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id != "conv-headers" {
		t.Fatalf("id = %q, want conv-headers", id)
	}

	request := <-reqCh
	if got := request.Header.Get(agent_api.UserIdentityHeader); got != "user-1" {
		t.Errorf("%s = %q, want user-1", agent_api.UserIdentityHeader, got)
	}
}

func TestResponseTraceID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		headers map[string]string
		want    string
	}{
		{
			name:    "prefers x-request-id when both present",
			headers: map[string]string{"X-Request-ID": "trace-abc", "apim-request-id": "apim-xyz"},
			want:    "trace-abc",
		},
		{
			name:    "falls back to apim-request-id",
			headers: map[string]string{"apim-request-id": "apim-xyz"},
			want:    "apim-xyz",
		},
		{
			name:    "returns empty when neither present",
			headers: map[string]string{},
			want:    "",
		},
		{
			name:    "returns x-request-id when only it is present",
			headers: map[string]string{"X-Request-ID": "trace-only"},
			want:    "trace-only",
		},
		{
			name:    "deduplicates comma-folded x-request-id",
			headers: map[string]string{"X-Request-ID": "trace-abc,trace-abc"},
			want:    "trace-abc",
		},
		{
			name:    "returns first token when x-request-id is comma-list",
			headers: map[string]string{"X-Request-ID": "trace-first, trace-second"},
			want:    "trace-first",
		},
		{
			name:    "skips leading empty token in comma-folded x-request-id",
			headers: map[string]string{"X-Request-ID": ", trace-second"},
			want:    "trace-second",
		},
		{
			name:    "deduplicates comma-folded apim-request-id fallback",
			headers: map[string]string{"apim-request-id": "apim-xyz, apim-xyz"},
			want:    "apim-xyz",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resp := &http.Response{Header: http.Header{}}
			for k, v := range tt.headers {
				resp.Header.Set(k, v)
			}

			if got := responseTraceID(resp); got != tt.want {
				t.Errorf("responseTraceID() = %q, want %q", got, tt.want)
			}
		})
	}
}
