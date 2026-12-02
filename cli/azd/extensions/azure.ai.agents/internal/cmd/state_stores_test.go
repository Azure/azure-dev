// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"azureaiagent/internal/exterrors"
	"azureaiagent/internal/pkg/agents/agent_api"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type stateStoreAPIMock struct{ mock.Mock }

func stateStoreMockResult[T any](args mock.Arguments) (*T, error) {
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	value, ok := args.Get(0).(*T)
	if !ok {
		return nil, fmt.Errorf("unexpected mock result type %T", args.Get(0))
	}
	return value, args.Error(1)
}

func (m *stateStoreAPIMock) ListStateStores(
	ctx context.Context, agent string, options agent_api.StateStoreListOptions,
) (*agent_api.StateStorePage[agent_api.StateStore], error) {
	return stateStoreMockResult[agent_api.StateStorePage[agent_api.StateStore]](m.Called(ctx, agent, options))
}

func (m *stateStoreAPIMock) GetStateStore(ctx context.Context, agent, store string) (*agent_api.StateStore, error) {
	return stateStoreMockResult[agent_api.StateStore](m.Called(ctx, agent, store))
}

func (m *stateStoreAPIMock) ListStateStoreItemKeys(
	ctx context.Context, agent, store string, options agent_api.StateStoreListOptions,
) (*agent_api.StateStorePage[agent_api.StateStoreItem], error) {
	return stateStoreMockResult[agent_api.StateStorePage[agent_api.StateStoreItem]](m.Called(ctx, agent, store, options))
}

func (m *stateStoreAPIMock) GetStateStoreItem(
	ctx context.Context, agent, store, key string,
) (*agent_api.StateStoreItem, error) {
	return stateStoreMockResult[agent_api.StateStoreItem](m.Called(ctx, agent, store, key))
}

func (m *stateStoreAPIMock) SetStateStoreItem(
	ctx context.Context, agent, store, key string, request agent_api.SetStateStoreItemRequest, etag string,
) (*agent_api.StateStoreItem, error) {
	return stateStoreMockResult[agent_api.StateStoreItem](m.Called(ctx, agent, store, key, request, etag))
}

func (m *stateStoreAPIMock) DeleteStateStoreItem(
	ctx context.Context, agent, store, key, etag string,
) (*agent_api.DeletedStateStoreItem, error) {
	return stateStoreMockResult[agent_api.DeletedStateStoreItem](m.Called(ctx, agent, store, key, etag))
}

type stateStorePromptMock struct {
	azdext.PromptServiceClient
	mock.Mock
}

func (m *stateStorePromptMock) Select(
	ctx context.Context, req *azdext.SelectRequest, _ ...grpc.CallOption,
) (*azdext.SelectResponse, error) {
	return stateStoreMockResult[azdext.SelectResponse](m.Called(ctx, req))
}

func (m *stateStorePromptMock) Confirm(
	ctx context.Context, req *azdext.ConfirmRequest, _ ...grpc.CallOption,
) (*azdext.ConfirmResponse, error) {
	return stateStoreMockResult[azdext.ConfirmResponse](m.Called(ctx, req))
}

func newStateStoreTestAction(t *testing.T) (*stateStoreAction, *stateStoreAPIMock, *invokeUserConfigServer, *bytes.Buffer) {
	t.Helper()
	server := newInvokeUserConfigServer()
	host := newInvokeTestAzdClient(t, server)
	target, err := stateStoreTargetFromEndpoint(
		"https://account.services.ai.azure.com/api/projects/project/agents/worker/endpoint/protocols/invocations")
	require.NoError(t, err)
	api := &stateStoreAPIMock{}
	t.Cleanup(func() { api.AssertExpectations(t) })
	writer := &bytes.Buffer{}
	return &stateStoreAction{
		api: api, host: host, target: target, writer: writer,
		flags: &stateStoreFlags{page: agent_api.StateStoreListOptions{Limit: 20, Order: "desc"}, output: "json"},
	}, api, server, writer
}

func TestStateStoreCommandContract(t *testing.T) {
	cmd := newStateStoresCommand(&azdext.ExtensionContext{})
	for _, path := range []string{"list", "select", "show", "items list", "items show", "items set", "items delete"} {
		t.Run(path, func(t *testing.T) {
			child, remaining, err := cmd.Find(strings.Fields(path))
			require.NoError(t, err)
			require.Empty(t, remaining)
			require.NotNil(t, child.RunE)
			assertOutputFlagOptions(t, child, "json", []string{"json", "table"})
			require.Nil(t, child.Flags().Lookup("output"), "output is SDK-owned")
			for _, flag := range []string{"protocol", "version", "session-id", "conversation-id", "create-only", "before"} {
				require.Nil(t, child.Flags().Lookup(flag))
			}
			require.NotEmpty(t, child.Example)
		})
	}
	for _, path := range []string{"create", "update", "delete", "items create"} {
		_, remaining, err := cmd.Find(strings.Fields(path))
		require.True(t, err != nil || len(remaining) > 0, "out-of-scope command must not resolve: %s", path)
	}
}

func TestStateStoreForwardPaginationContract(t *testing.T) {
	for _, operation := range []string{"list", "items list"} {
		t.Run(operation, func(t *testing.T) {
			cmd := newStateStoreOperationCommand(&azdext.ExtensionContext{}, operation)
			require.ErrorContains(t, cmd.ParseFlags([]string{"--before", "cursor"}), "unknown flag: --before")
			require.Contains(t, cmd.Long, "has_more")
			require.Contains(t, cmd.Long, "last_id")
			require.Contains(t, cmd.Flags().Lookup("after").Usage, "last_id")
			require.Contains(t, cmd.Example, operation+" --limit 2 --order asc")
			require.Contains(t, cmd.Example, `--after "<last_id>"`)
			require.NotContains(t, cmd.Long+cmd.Example, "--before")
		})
	}
}

func TestStateStoreCommandExecution(t *testing.T) {
	a, api, _, _ := newStateStoreTestAction(t)
	value := `{"large":9007199254740993}`
	request := agent_api.SetStateStoreItemRequest{
		Value: json.RawMessage(value), Tags: map[string]string{"kind": "checkpoint"},
	}
	api.On("SetStateStoreItem", mock.Anything, "worker", "explicit", "key", request, `"etag"`).
		Return(&agent_api.StateStoreItem{Key: "key", ETag: `"next"`}, nil).Once()
	cleaned := false
	cmd := newStateStoreCommandWithFactory(
		&azdext.ExtensionContext{OutputFormat: "json", Environment: "alternate"}, "items set",
		func(_ context.Context, flags *stateStoreFlags) (*stateStoreAction, func(), error) {
			require.Equal(t, "alternate", flags.environment)
			a.flags, a.host = flags, nil
			return a, func() { cleaned = true }, nil
		})
	var out, diagnostics bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&diagnostics)
	cmd.SetIn(strings.NewReader(value))
	cmd.SetArgs([]string{
		"key", "--store", "explicit", "--value-file", "-", "--tag", "kind=checkpoint", "--if-match", `"etag"`,
	})
	require.NoError(t, cmd.ExecuteContext(t.Context()))
	require.True(t, cleaned)
	require.True(t, json.Valid(out.Bytes()))
	require.Contains(t, out.String(), `"key": "key"`)
	require.Empty(t, diagnostics.String())
}

func TestStateStoreCommandValidation(t *testing.T) {
	for _, tt := range []struct {
		operation string
		args      []string
		noPrompt  bool
		message   string
	}{
		{"list", []string{"--limit", "0"}, false, "--limit"},
		{"list", []string{"--limit", "101"}, false, "--limit"},
		{"list", []string{"--order", "wrong"}, false, "--order"},
		{"list", []string{"--after", ""}, false, "non-empty"},
		{"list", []string{"--agent-name", "x", "--agent-endpoint", "x"}, false, "--agent-name"},
		{"list", []string{"--agent-endpoint", ""}, false, "non-empty"},
		{"items show", []string{"key", "--store", ""}, false, "non-empty"},
		{"items show", []string{""}, false, "must not be empty"},
		{"show", []string{strings.Repeat("s", 129)}, false, "store name exceeds 128 characters"},
		{"select", []string{strings.Repeat("s", 129)}, false, "store name exceeds 128 characters"},
		{"items list", []string{"--store", strings.Repeat("s", 129)}, false,
			"store name exceeds 128 characters"},
		{"items show", []string{strings.Repeat("k", 129)}, false, "item key exceeds 128 characters"},
		{"items set", []string{strings.Repeat("k", 129), "--value", "{}"}, false,
			"item key exceeds 128 characters"},
		{"items delete", []string{strings.Repeat("k", 129), "--store", "store", "--yes"}, false,
			"item key exceeds 128 characters"},
		{"items set", []string{"key"}, false, "exactly one"},
		{"items set", []string{"key", "--value", "{}", "--value-file", "x"}, false, "exactly one"},
		{"items set", []string{"key", "--value", "null"}, false, "JSON object"},
		{"items delete", []string{"key"}, true, "--yes"},
		{"select", nil, true, "store name"},
	} {
		t.Run(tt.operation+"/"+strings.Join(tt.args, " "), func(t *testing.T) {
			cmd := newStateStoreOperationCommand(&azdext.ExtensionContext{NoPrompt: tt.noPrompt}, tt.operation)
			require.NoError(t, cmd.ParseFlags(tt.args))
			// Invalid input is rejected by the real command handler before host/auth/API resolution.
			err := cmd.RunE(cmd, cmd.Flags().Args())
			require.ErrorContains(t, err, tt.message)
		})
	}
}

func TestStateStoreIdentifierLimits(t *testing.T) {
	for _, tt := range []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"store at limit", strings.Repeat("s", 128), false},
		{"item at limit", strings.Repeat("k", 128), false},
		{"unicode at limit", strings.Repeat("é", 128), false},
		{"store too long", strings.Repeat("s", 129), true},
		{"item too long", strings.Repeat("k", 129), true},
		{"unicode too long", strings.Repeat("é", 129), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validateStateStoreIdentifier("store name", tt.value)
			if tt.wantErr {
				require.ErrorContains(t, err, "exceeds 128 characters")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestStateStoreExplicitEnvironmentConflictsWithEndpoint(t *testing.T) {
	const endpoint = "https://account.services.ai.azure.com/api/projects/project/agents/worker/endpoint/protocols/invocations"
	for _, tt := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"environment after endpoint", []string{"--agent-endpoint", endpoint, "--environment", "prod"},
			"--agent-endpoint and --environment cannot be combined"},
		{"environment before endpoint", []string{"--environment", "prod", "--agent-endpoint", endpoint},
			"--agent-endpoint and --environment cannot be combined"},
		{"explicit empty environment", []string{"--agent-endpoint", endpoint, "--environment="},
			"--agent-endpoint and --environment cannot be combined"},
		{"implicit environment", []string{"--agent-endpoint", endpoint}, "reached target resolution"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AZD_ENVIRONMENT", "prod")
			root, extCtx := azdext.NewExtensionRootCommand(azdext.ExtensionCommandOptions{Name: "ai"})
			group := &cobra.Command{Use: "state-stores"}
			group.AddCommand(newStateStoreCommandWithFactory(extCtx, "list",
				func(_ context.Context, flags *stateStoreFlags) (*stateStoreAction, func(), error) {
					require.Equal(t, "prod", flags.environment)
					return nil, nil, errors.New("reached target resolution")
				}))
			root.AddCommand(group)
			root.SetArgs(append([]string{"state-stores", "list"}, tt.args...))
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			err := root.ExecuteContext(t.Context())
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestStateStoreExplicitEmptyEnvironmentRejected(t *testing.T) {
	for _, tt := range []struct {
		name        string
		args        []string
		wantEnv     string
		wantMessage string
	}{
		{"empty after command", []string{"state-stores", "list", "--environment="}, "", "--environment requires a non-empty value"},
		{"empty before command", []string{"--environment=", "state-stores", "list"}, "", "--environment requires a non-empty value"},
		{"implicit environment", []string{"state-stores", "list"}, "prod", "reached target resolution"},
		{"explicit environment", []string{"state-stores", "list", "--environment", "stage"}, "stage", "reached target resolution"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AZD_ENVIRONMENT", "prod")
			root, extCtx := azdext.NewExtensionRootCommand(azdext.ExtensionCommandOptions{Name: "ai"})
			group := &cobra.Command{Use: "state-stores"}
			group.AddCommand(newStateStoreCommandWithFactory(extCtx, "list",
				func(_ context.Context, flags *stateStoreFlags) (*stateStoreAction, func(), error) {
					require.Equal(t, tt.wantEnv, flags.environment)
					return nil, nil, errors.New("reached target resolution")
				}))
			root.AddCommand(group)
			root.SetArgs(tt.args)
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			require.ErrorContains(t, root.ExecuteContext(t.Context()), tt.wantMessage)
		})
	}
}

func TestStateStoreReadValue(t *testing.T) {
	file := filepath.Join(t.TempDir(), "checkpoint with spaces.json")
	value := `{"large":9007199254740993,"nested":[null,true]}`
	require.NoError(t, os.WriteFile(file, []byte(value), 0600))
	for _, tt := range []struct {
		name  string
		flags stateStoreFlags
		input string
		want  string
	}{
		{"inline", stateStoreFlags{value: value}, "", value},
		{"file", stateStoreFlags{valueFile: file}, "", value},
		{"stdin", stateStoreFlags{valueFile: "-"}, value, value},
		{"empty object", stateStoreFlags{value: "{}"}, "", "{}"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request, err := readStateStoreValue(t.Context(), &tt.flags, strings.NewReader(tt.input))
			require.NoError(t, err)
			require.Equal(t, tt.want, string(request.Value))
			require.Nil(t, request.Tags)
		})
	}
	for _, value := range []string{"", "[]", "null", "true", "1", `"s"`, "{} {}", "{"} {
		_, err := readStateStoreValue(t.Context(), &stateStoreFlags{value: value}, strings.NewReader(""))
		require.ErrorContains(t, err, "JSON object")
	}
	_, err := readStateStoreValue(t.Context(), &stateStoreFlags{valueFile: file + ".missing"}, nil)
	require.ErrorContains(t, err, "could not read")
	for _, tags := range [][]string{{""}, {"missing"}, {"=value"}, {"key=a", "key=b"}} {
		_, err := readStateStoreValue(t.Context(), &stateStoreFlags{value: "{}", tags: tags}, nil)
		require.Error(t, err)
	}
	request, err := readStateStoreValue(t.Context(),
		&stateStoreFlags{value: "{}", tags: []string{"key=a=b,c", "empty="}}, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"key": "a=b,c", "empty": ""}, request.Tags)
}

func TestStateStoreTagLimits(t *testing.T) {
	tags := make([]string, 16)
	for i := range tags {
		tags[i] = fmt.Sprintf("key%d=value", i)
	}
	for _, tt := range []struct {
		name    string
		tags    []string
		wantErr string
	}{
		{"maximum count", tags, ""},
		{"too many", append(append([]string(nil), tags...), "extra=value"), "maximum 16"},
		{"maximum key", []string{strings.Repeat("k", 64) + "=v"}, ""},
		{"key too long", []string{strings.Repeat("k", 65) + "=v"}, "key exceeds 64 characters"},
		{"maximum value", []string{"k=" + strings.Repeat("v", 256)}, ""},
		{"value too long", []string{"k=" + strings.Repeat("v", 257)}, "value exceeds 256 characters"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := readStateStoreValue(t.Context(), &stateStoreFlags{value: "{}", tags: tt.tags}, nil)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}

func requireStateStoreCancelled(t *testing.T, err error) {
	t.Helper()
	local, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok, "expected structured cancellation, got %v", err)
	require.Equal(t, exterrors.CodeCancelled, local.Code)
}

func TestStateStoreStdinCancellation(t *testing.T) {
	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := readStateStoreValue(ctx, &stateStoreFlags{valueFile: "-"}, reader)
		done <- err
	}()
	// This write completes only after the input reader has started, and leaves it blocked
	// waiting for EOF. Cancel must close the pipe instead of leaking the reader goroutine.
	_, err := writer.Write([]byte("{"))
	require.NoError(t, err)
	cancel()
	select {
	case err := <-done:
		requireStateStoreCancelled(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("input reading did not stop on cancellation")
	}
}

func TestStateStoreItemActions(t *testing.T) {
	for _, operation := range []string{"list", "show", "items list", "items show", "items set", "items delete"} {
		t.Run(operation, func(t *testing.T) {
			a, api, _, writer := newStateStoreTestAction(t)
			saveAgentStateForTest(t, a.host, a.target.agentKey, agentStateRecord{StateStore: "saved"})
			a.flags.ifMatch, a.flags.yes = `"etag"`, true
			a.request = agent_api.SetStateStoreItemRequest{Value: json.RawMessage(`{"large":9007199254740993}`)}
			item := &agent_api.StateStoreItem{Key: "key", Value: a.request.Value, ETag: `"etag"`}
			var args []string
			switch operation {
			case "list":
				api.On("ListStateStores", mock.Anything, "worker", a.flags.page).
					Return(&agent_api.StateStorePage[agent_api.StateStore]{
						Data: []agent_api.StateStore{{Name: "saved"}},
					}, nil)
			case "show":
				api.On("GetStateStore", mock.Anything, "worker", "saved").Return(&agent_api.StateStore{Name: "saved"}, nil)
			case "items list":
				api.On("ListStateStoreItemKeys", mock.Anything, "worker", "saved", a.flags.page).
					Return(&agent_api.StateStorePage[agent_api.StateStoreItem]{
						Data: []agent_api.StateStoreItem{{Key: "key"}},
					}, nil)
			case "items show":
				args = []string{"key"}
				api.On("GetStateStoreItem", mock.Anything, "worker", "saved", "key").Return(item, nil)
			case "items set":
				args = []string{"key"}
				api.On("SetStateStoreItem", mock.Anything, "worker", "saved", "key", a.request, `"etag"`).Return(item, nil)
			case "items delete":
				args = []string{"key"}
				api.On("DeleteStateStoreItem", mock.Anything, "worker", "saved", "key", `"etag"`).
					Return(&agent_api.DeletedStateStoreItem{Key: "key", Deleted: true}, nil)
			}
			require.NoError(t, a.run(t.Context(), operation, args))
			require.True(t, json.Valid(writer.Bytes()), "stdout must contain only JSON")
			if operation == "items show" || operation == "items set" {
				require.Contains(t, writer.String(), "9007199254740993")
				require.NotContains(t, writer.String(), `"tags"`,
					"unavailable response tags must remain omitted rather than becoming null")
			}
			selection := loadAgentStateForTest(t, a.host, a.target.agentKey)
			require.NotNil(t, selection)
			require.Equal(t, "saved", selection.StateStore)
		})
	}
}

func TestStateStoreExplicitOverrideDoesNotReadOrWriteSelection(t *testing.T) {
	for _, operation := range []string{"show", "items show"} {
		t.Run(operation, func(t *testing.T) {
			a, api, _, _ := newStateStoreTestAction(t)
			a.host = nil // Explicit targeting must not attempt a saved selection lookup.
			args := []string{"other"}
			if operation == "show" {
				api.On("GetStateStore", mock.Anything, "worker", "other").Return(&agent_api.StateStore{Name: "other"}, nil)
			} else {
				a.flags.store = "other"
				args = []string{"key"}
				api.On("GetStateStoreItem", mock.Anything, "worker", "other", "key").Return(&agent_api.StateStoreItem{}, nil)
			}
			require.NoError(t, a.run(t.Context(), operation, args))
		})
	}
}

func TestStateStoreDeleteConfirmation(t *testing.T) {
	for _, tt := range []struct {
		name                   string
		yes, noPrompt, confirm bool
		wantErr                bool
	}{
		{"approved", false, false, true, false},
		{"declined", false, false, false, true},
		{"no prompt needs yes", false, true, false, true},
		{"yes", true, true, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, api, _, _ := newStateStoreTestAction(t)
			a.flags.store, a.flags.yes, a.flags.noPrompt = "store", tt.yes, tt.noPrompt
			prompt := &stateStorePromptMock{}
			a.prompt = prompt
			if !tt.yes && !tt.noPrompt {
				prompt.On("Confirm", mock.Anything, mock.MatchedBy(func(req *azdext.ConfirmRequest) bool {
					return strings.Contains(req.Options.Message, `"key"`) &&
						strings.Contains(req.Options.Message, `"store"`) &&
						strings.Contains(req.Options.Message, `"worker"`) && !*req.Options.DefaultValue
				})).Return(&azdext.ConfirmResponse{Value: new(tt.confirm)}, nil).Once()
			}
			if !tt.wantErr {
				api.On("DeleteStateStoreItem", mock.Anything, "worker", "store", "key", "").
					Return(&agent_api.DeletedStateStoreItem{Key: "key", Deleted: true}, nil).Once()
			}
			err := a.run(t.Context(), "items delete", []string{"key"})
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			prompt.AssertExpectations(t)
		})
	}
}

func TestStateStoreActionErrors(t *testing.T) {
	for _, tt := range []struct {
		status     int
		suggestion string
	}{
		{400, "check the JSON value, tag constraints, and command arguments"},
		{401, "check the selected agent, store, and your access permissions"},
		{403, "check the selected agent, store, and your access permissions"},
		{404, "check the selected agent, store, and your access permissions"},
		{409, ""},
		{412, "read the item again and reconcile your changes before retrying with its current ETag"},
		{429, "wait before retrying and reduce the request rate"},
		{500, "the service encountered an error; retry later"},
		{503, "the service encountered an error; retry later"},
	} {
		t.Run(fmt.Sprint(tt.status), func(t *testing.T) {
			a, api, _, writer := newStateStoreTestAction(t)
			a.flags.store = "store"
			api.On("GetStateStoreItem", mock.Anything, "worker", "store", "key").
				Return(nil, &azcore.ResponseError{StatusCode: tt.status}).Once()
			err := a.run(t.Context(), "items show", []string{"key"})
			serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
			require.True(t, ok)
			require.Equal(t, tt.status, serviceErr.StatusCode)
			require.Equal(t, tt.suggestion, serviceErr.Suggestion)
			require.Empty(t, writer.String())
		})
	}
}

func TestStateStoreWriteServerErrorGuidance(t *testing.T) {
	for _, operation := range []string{"items set", "items delete"} {
		for _, code := range []int{500, 503} {
			t.Run(operation+"/"+fmt.Sprint(code), func(t *testing.T) {
				a, api, _, writer := newStateStoreTestAction(t)
				a.flags.store, a.flags.yes, a.flags.ifMatch = "store", true, `"etag"`
				a.request.Value = json.RawMessage(`{}`)
				responseErr := &azcore.ResponseError{StatusCode: code}
				if operation == "items set" {
					api.On("SetStateStoreItem", mock.Anything, "worker", "store", "key", a.request, `"etag"`).
						Return(nil, responseErr).Once()
				} else {
					api.On("DeleteStateStoreItem", mock.Anything, "worker", "store", "key", `"etag"`).
						Return(nil, responseErr).Once()
				}
				err := a.run(t.Context(), operation, []string{"key"})
				serviceErr, ok := errors.AsType[*azdext.ServiceError](err)
				require.True(t, ok)
				require.Equal(t, code, serviceErr.StatusCode)
				require.Equal(t,
					"the service encountered an error; check the item's current state before retrying the write",
					serviceErr.Suggestion)
				require.Empty(t, writer.String())
			})
		}
	}
}

func TestStateStoreUncertainWriteGuidance(t *testing.T) {
	midFlightDrop := &url.Error{
		Op:  "Put",
		URL: "https://account.services.ai.azure.com/api/projects/project/agents/worker/endpoint/state_stores/s/items/k",
		Err: io.ErrUnexpectedEOF,
	}
	midFlightReadReset := &url.Error{
		Op:  "Delete",
		URL: "https://account.services.ai.azure.com/api/projects/project/agents/worker/endpoint/state_stores/s/items/k",
		Err: &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")},
	}
	midFlightWritePipe := &url.Error{
		Op:  "Put",
		URL: "https://account.services.ai.azure.com/api/projects/project/agents/worker/endpoint/state_stores/s/items/k",
		Err: &net.OpError{Op: "write", Net: "tcp", Err: errors.New("broken pipe")},
	}
	preSendDNS := &url.Error{
		Op:  "Put",
		URL: "https://account.services.ai.azure.com/item",
		Err: &net.DNSError{Err: "no such host", Name: "account.services.ai.azure.com"},
	}
	preSendTLS := &url.Error{
		Op:  "Delete",
		URL: "https://account.services.ai.azure.com/item",
		Err: x509.UnknownAuthorityError{},
	}
	preSendRecordHeaderTLS := &url.Error{
		Op:  "Put",
		URL: "https://account.services.ai.azure.com/item",
		Err: tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"},
	}
	postHandshakeRecordHeaderTLS := &url.Error{
		Op:  "Put",
		URL: "https://account.services.ai.azure.com/item",
		Err: tls.RecordHeaderError{Msg: "oversized record received with length 20527"},
	}
	preSendDial := &url.Error{
		Op:  "Put",
		URL: "https://account.services.ai.azure.com/item",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
	}

	for _, tt := range []struct {
		name           string
		operation      string
		err            error
		wrapUnknown    bool
		wantCode       string
		wantCategory   azdext.LocalErrorCategory
		wantSuggestion string
		notSuggestion  string
	}{
		{
			name:           "set bare EOF transport",
			operation:      "items set",
			err:            io.ErrUnexpectedEOF,
			wrapUnknown:    true,
			wantCode:       exterrors.CodeStateStoreOperation,
			wantCategory:   azdext.LocalErrorCategoryInternal,
			wantSuggestion: "write outcome could not be confirmed",
		},
		{
			name:           "delete bare EOF transport",
			operation:      "items delete",
			err:            io.ErrUnexpectedEOF,
			wrapUnknown:    true,
			wantCode:       exterrors.CodeStateStoreOperation,
			wantCategory:   azdext.LocalErrorCategoryInternal,
			wantSuggestion: "write outcome could not be confirmed",
		},
		{
			name:           "set mid-flight EOF drop",
			operation:      "items set",
			err:            midFlightDrop,
			wrapUnknown:    true,
			wantCode:       exterrors.CodeStateStoreOperation + exterrors.SuffixTransport,
			wantCategory:   azdext.LocalErrorCategoryDependency,
			wantSuggestion: "write outcome could not be confirmed",
		},
		{
			name:           "delete mid-flight read reset",
			operation:      "items delete",
			err:            midFlightReadReset,
			wrapUnknown:    true,
			wantCode:       exterrors.CodeStateStoreOperation + exterrors.SuffixTransport,
			wantCategory:   azdext.LocalErrorCategoryDependency,
			wantSuggestion: "write outcome could not be confirmed",
		},
		{
			name:           "set mid-flight write drop",
			operation:      "items set",
			err:            midFlightWritePipe,
			wrapUnknown:    true,
			wantCode:       exterrors.CodeStateStoreOperation + exterrors.SuffixTransport,
			wantCategory:   azdext.LocalErrorCategoryDependency,
			wantSuggestion: "write outcome could not be confirmed",
		},
		{
			name:           "set pre-send DNS keeps network hint",
			operation:      "items set",
			err:            preSendDNS,
			wrapUnknown:    false,
			wantCode:       exterrors.CodeStateStoreOperation + exterrors.SuffixTransport,
			wantCategory:   azdext.LocalErrorCategoryDependency,
			wantSuggestion: "Private Endpoint DNS",
			notSuggestion:  "write outcome could not be confirmed",
		},
		{
			name:           "delete pre-send TLS keeps TLS hint",
			operation:      "items delete",
			err:            preSendTLS,
			wrapUnknown:    false,
			wantCode:       exterrors.CodeStateStoreOperation + exterrors.SuffixTransport,
			wantCategory:   azdext.LocalErrorCategoryDependency,
			wantSuggestion: "TLS proxy",
			notSuggestion:  "write outcome could not be confirmed",
		},
		{
			name:           "set pre-handshake TLS record header keeps TLS hint",
			operation:      "items set",
			err:            preSendRecordHeaderTLS,
			wrapUnknown:    false,
			wantCode:       exterrors.CodeStateStoreOperation + exterrors.SuffixTransport,
			wantCategory:   azdext.LocalErrorCategoryDependency,
			wantSuggestion: "TLS proxy",
			notSuggestion:  "write outcome could not be confirmed",
		},
		{
			name:           "set post-handshake TLS record header marks outcome unknown",
			operation:      "items set",
			err:            postHandshakeRecordHeaderTLS,
			wrapUnknown:    true,
			wantCode:       exterrors.CodeStateStoreOperation + exterrors.SuffixTransport,
			wantCategory:   azdext.LocalErrorCategoryDependency,
			wantSuggestion: "write outcome could not be confirmed",
		},
		{
			name:           "set pre-send dial keeps network hint even if wrapped",
			operation:      "items set",
			err:            preSendDial,
			wrapUnknown:    true,
			wantCode:       exterrors.CodeStateStoreOperation + exterrors.SuffixTransport,
			wantCategory:   azdext.LocalErrorCategoryDependency,
			wantSuggestion: "check your network connection, proxy, or firewall settings",
			notSuggestion:  "write outcome could not be confirmed",
		},
		{
			name:           "set invalid response",
			operation:      "items set",
			err:            errors.New("invalid state store response JSON"),
			wrapUnknown:    true,
			wantCode:       exterrors.CodeStateStoreOperation,
			wantCategory:   azdext.LocalErrorCategoryInternal,
			wantSuggestion: "write outcome could not be confirmed",
		},
		{
			name:         "delete cancelled",
			operation:    "items delete",
			err:          context.Canceled,
			wrapUnknown:  true,
			wantCode:     exterrors.CodeCancelled,
			wantCategory: azdext.LocalErrorCategoryUser,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, api, _, writer := newStateStoreTestAction(t)
			a.flags.store, a.flags.yes, a.flags.ifMatch = "store", true, `"etag"`
			a.request.Value = json.RawMessage(`{}`)
			returnedErr := tt.err
			if tt.wrapUnknown {
				returnedErr = &agent_api.StateStoreWriteOutcomeUnknownError{Err: tt.err}
			}
			if tt.operation == "items set" {
				api.On("SetStateStoreItem", mock.Anything, "worker", "store", "key", a.request, `"etag"`).
					Return(nil, returnedErr).Once()
			} else {
				api.On("DeleteStateStoreItem", mock.Anything, "worker", "store", "key", `"etag"`).
					Return(nil, returnedErr).Once()
			}
			err := a.run(t.Context(), tt.operation, []string{"key"})
			local, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok, "expected a structured local error, got %v", err)
			require.Equal(t, tt.wantCode, local.Code)
			require.Equal(t, tt.wantCategory, local.Category)
			if tt.wantSuggestion == "" {
				require.Empty(t, local.Suggestion)
			} else {
				require.Contains(t, local.Suggestion, tt.wantSuggestion)
			}
			if tt.notSuggestion != "" {
				require.NotContains(t, local.Suggestion, tt.notSuggestion)
			}
			require.Empty(t, writer.String())
		})
	}
}

func TestStateStoreTableOutput(t *testing.T) {
	for _, result := range []any{
		&agent_api.StateStore{Name: "store", ItemTTLSeconds: -1},
		&agent_api.StateStoreItem{Key: "key", Value: json.RawMessage(`{"large":9007199254740993}`),
			Tags: map[string]string{"kind": "checkpoint"}, ETag: `"` + strings.Repeat("e", 100) + `"`},
		&agent_api.DeletedStateStoreItem{Key: "key", Deleted: true},
		&agent_api.StateStorePage[agent_api.StateStore]{},
		&agent_api.StateStorePage[agent_api.StateStoreItem]{
			Data:    []agent_api.StateStoreItem{{Key: "key", UpdatedAt: 100}},
			HasMore: true, FirstID: new("first"), LastID: new("next"),
		},
	} {
		var writer bytes.Buffer
		require.NoError(t, writeStateStoreTable(&writer, result))
		require.NotEmpty(t, writer.String())
		if page, ok := result.(*agent_api.StateStorePage[agent_api.StateStoreItem]); ok && page.HasMore {
			require.Contains(t, writer.String(), "Use --output json to read last_id")
			require.NotContains(t, writer.String(), `--after "next"`)
			require.NotContains(t, writer.String(), "--before")
			require.NotContains(t, writer.String(), "first")
		}
		if item, ok := result.(*agent_api.StateStoreItem); ok {
			require.Contains(t, writer.String(), "9007199254740993")
			require.Contains(t, writer.String(), `Tags: {"kind":"checkpoint"}`)
			require.Contains(t, writer.String(), "ETag: "+item.ETag)
		}
	}
	// Output failures are surfaced, not swallowed after a successful API request.
	require.Error(t, writeStateStoreTable(failingStateStoreWriter{}, &agent_api.StateStore{Name: "store"}))
}

func TestStateStoreTablePaginationDoesNotOfferShellSyntax(t *testing.T) {
	for _, cursor := range []string{"$(printf unsafe)", "`printf unsafe`"} {
		t.Run(cursor, func(t *testing.T) {
			for _, page := range []any{
				&agent_api.StateStorePage[agent_api.StateStore]{
					Data: []agent_api.StateStore{{Name: "store"}}, HasMore: true, LastID: new(cursor),
				},
				&agent_api.StateStorePage[agent_api.StateStoreItem]{
					Data: []agent_api.StateStoreItem{{Key: "key"}}, HasMore: true, LastID: new(cursor),
				},
			} {
				var writer bytes.Buffer
				require.NoError(t, writeStateStoreTable(&writer, page))
				require.Contains(t, writer.String(), "Use --output json to read last_id")
				require.NotContains(t, writer.String(), cursor)
				require.NotContains(t, writer.String(), "Next page: pass --after")
			}
		})
	}
}

func TestStateStoreTTLTableFormatting(t *testing.T) {
	for _, tt := range []struct {
		seconds int64
		want    string
	}{
		{-2, "-2 seconds"},
		{-1, "Never"},
		{0, "0 seconds"},
		{1, "1 second"},
		{59, "59 seconds"},
		{60, "1 minute"},
		{61, "1 minute 1 second"},
		{3600, "1 hour"},
		{90061, "1 day 1 hour 1 minute 1 second"},
		{2592000, "30 days"},
		{math.MaxInt64, "106751991167300 days 15 hours 30 minutes 7 seconds"},
	} {
		t.Run(fmt.Sprintf("%d", tt.seconds), func(t *testing.T) {
			require.Equal(t, tt.want, formatStateStoreTTL(tt.seconds))
			var writer bytes.Buffer
			require.NoError(t, writeStateStoreTable(&writer,
				&agent_api.StateStore{Name: "store", ItemTTLSeconds: tt.seconds}))
			require.Contains(t, writer.String(), tt.want)
			require.Contains(t, writer.String(), "TTL")
			require.NotContains(t, writer.String(), "TTL (SECONDS)")
		})
	}
}

func TestStateStoreJSONKeepsTTLSeconds(t *testing.T) {
	a, api, _, writer := newStateStoreTestAction(t)
	api.On("ListStateStores", mock.Anything, "worker", a.flags.page).
		Return(&agent_api.StateStorePage[agent_api.StateStore]{Data: []agent_api.StateStore{
			{Name: "never", ItemTTLSeconds: -1},
			{Name: "month", ItemTTLSeconds: 2592000},
			{Name: "large", ItemTTLSeconds: math.MaxInt64},
		}}, nil).Once()

	require.NoError(t, a.run(t.Context(), "list", nil))
	var page agent_api.StateStorePage[agent_api.StateStore]
	require.NoError(t, json.Unmarshal(writer.Bytes(), &page))
	require.Equal(t, int64(-1), page.Data[0].ItemTTLSeconds)
	require.Equal(t, int64(2592000), page.Data[1].ItemTTLSeconds)
	require.Equal(t, int64(math.MaxInt64), page.Data[2].ItemTTLSeconds)
	require.NotContains(t, writer.String(), "30 days")
	require.NotContains(t, writer.String(), "Never")
}

func TestStateStoreHumanOutputEscapesIdentifiers(t *testing.T) {
	const raw = "first\n\x1b[31mred\\suffix"
	const escaped = `first\n\x1b[31mred\\suffix`
	for _, result := range []any{
		&agent_api.StateStore{Name: raw},
		&agent_api.StateStoreItem{Key: raw, ETag: `"etag"`, Tags: map[string]string{"kind": "checkpoint"}},
		&agent_api.DeletedStateStoreItem{Key: raw, Deleted: true},
	} {
		var writer bytes.Buffer
		require.NoError(t, writeStateStoreTable(&writer, result))
		require.NotContains(t, writer.String(), raw)
		require.NotContains(t, writer.String(), "\n\x1b[31m")
		require.Contains(t, writer.String(), escaped)
	}
	store := agent_api.StateStore{Name: raw}
	encoded, err := json.Marshal(store)
	require.NoError(t, err)
	var roundTrip agent_api.StateStore
	require.NoError(t, json.Unmarshal(encoded, &roundTrip))
	require.Equal(t, raw, roundTrip.Name, "JSON and API values retain the original identifier")
}

func TestStateStoreOmittedTagsRemainOmittedInOutput(t *testing.T) {
	item := &agent_api.StateStoreItem{Key: "key", ETag: `"etag"`}
	encoded, err := json.Marshal(item)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), `"tags"`)

	var writer bytes.Buffer
	require.NoError(t, writeStateStoreTable(&writer, item))
	require.NotContains(t, writer.String(), "Tags:")
	require.Contains(t, writer.String(), `ETag: "etag"`)

	item.Tags = map[string]string{"kind": "checkpoint"}
	encoded, err = json.Marshal(item)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"tags":{"kind":"checkpoint"}`)
	writer.Reset()
	require.NoError(t, writeStateStoreTable(&writer, item))
	require.Contains(t, writer.String(), `Tags: {"kind":"checkpoint"}`)
}

type failingStateStoreWriter struct{}

func (failingStateStoreWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestStateStoresRegistered(t *testing.T) {
	root := NewRootCommand()
	cmd, _, err := root.Find([]string{"state-stores", "items", "set"})
	require.NoError(t, err)
	require.Equal(t, "set", cmd.Name())
}
