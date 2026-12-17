// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type memoryResponseStore struct {
	record  *savedResponse
	saves   int
	saveErr error
}

func (s *memoryResponseStore) Get(context.Context, string) (*savedResponse, error) {
	return s.record, nil
}

func (s *memoryResponseStore) Save(_ context.Context, _ string, record savedResponse) error {
	s.record = &record
	s.saves++
	return s.saveErr
}

func (s *memoryResponseStore) Delete(context.Context, string) error {
	s.record = nil
	return nil
}

func TestResponseLifecycleCommand(t *testing.T) {
	const endpoint = "https://example.services.ai.azure.com/api/projects/project/agents/agent/" +
		"endpoint/protocols/openai/responses?api-version=v1"
	for _, tt := range []struct {
		name     string
		endpoint string
		want     string
	}{
		{
			name: "project follow retains accepted identity",
			want: "azd ai agent invocations follow --id resp_test --protocol responses --agent-name resp-test",
		},
		{
			name: "endpoint mode retains targeting", endpoint: endpoint,
			want: `azd ai agent invocations follow --id resp_test --agent-endpoint "` + endpoint + `"`,
		},
		{
			name: "endpoint credentials are not disclosed",
			endpoint: strings.Replace(endpoint, "https://", "https://private-user:private-password@", 1) +
				"&sig=private-signature&token=private-token#private-fragment",
			want: `azd ai agent invocations follow --id resp_test --agent-endpoint "` + endpoint + `"`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			action := &InvokeAction{flags: &invokeFlags{agentEndpoint: tt.endpoint}}
			if tt.endpoint != "" {
				parsed, err := parseAgentEndpoint(tt.endpoint)
				require.NoError(t, err)
				action.endpoint = parsed
			}
			rc := &remoteContext{name: "deployed-agent", serviceName: "resp-test"}
			follow := action.responseLifecycleCommand(rc, "resp_test", invocationFollow)
			assert.Equal(t, tt.want, follow.Line)
			assert.False(t, follow.POSIXOnly)
			assert.Equal(t, strings.Replace(tt.want, "invocations follow", "invocations show", 1),
				action.responseLifecycleCommand(rc, "resp_test", invocationShow).Line)
		})
	}
}

func TestResponseLifecycleCommandShellRoundTrip(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not available on PATH")
	}

	hostileID := `resp $(printf INJECTED) 'quote' "dq"`
	hostileAgent := "bob's `printf INJECTED` agent"
	hostileEndpoint := &parsedAgentEndpoint{
		ProjectEndpoint: "https://example.services.ai.azure.com/api/projects/p'1",
		AgentName:       "agent$(id)",
		APIVersion:      "v1",
	}

	for _, tc := range []struct {
		name   string
		action *InvokeAction
		rc     *remoteContext
		want   []string
	}{
		{
			name:   "project mode",
			action: &InvokeAction{flags: &invokeFlags{}},
			rc:     &remoteContext{serviceName: hostileAgent},
			want: []string{
				"ai", "agent", "invocations", "follow",
				"--id", hostileID, "--protocol", "responses", "--agent-name", hostileAgent,
			},
		},
		{
			name:   "endpoint mode",
			action: &InvokeAction{flags: &invokeFlags{}, endpoint: hostileEndpoint},
			rc:     &remoteContext{},
			want: []string{
				"ai", "agent", "invocations", "follow", "--id", hostileID, "--agent-endpoint",
				buildResponsesURL(
					hostileEndpoint.ProjectEndpoint,
					hostileEndpoint.AgentName,
					hostileEndpoint.APIVersion,
				),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := tc.action.responseLifecycleCommand(tc.rc, hostileID, invocationFollow)
			require.True(t, cmd.POSIXOnly)
			script := `azd() { printf '%s\n' "$@"; }; ` + cmd.Line
			// #nosec G204 -- test invokes system sh to verify command guidance parses literally.
			out, err := exec.CommandContext(t.Context(), "sh", "-c", script).Output()
			require.NoError(t, err)
			lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
			assert.Equal(t, tc.want, lines)
		})
	}
}

func TestInvokeLongRunningFlags(t *testing.T) {
	cmd := newInvokeCommand(nil)
	assert.NotNil(t, cmd.Flags().Lookup("long-running"))
	assert.NotNil(t, cmd.Flags().Lookup("no-wait"))
	assert.Nil(t, cmd.Flags().Lookup("resumable"))
}

func TestInvokeLongRunningValidation(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "no wait", args: []string{"--no-wait", "hello"}, want: "--no-wait requires --long-running"},
		{name: "local", args: []string{"--long-running", "--local", "hello"}, want: "remote Responses agents"},
		{
			name: "invocations",
			args: []string{"--long-running", "--protocol", "invocations", "hello"},
			want: "--long-running is not supported with the invocations protocol",
		},
		{
			name: "timeout",
			args: []string{"--long-running", "--timeout", "30", "hello"},
			want: "--timeout cannot be used with --long-running",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newInvokeCommand(nil)
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestBuildResponsesRequestBody(t *testing.T) {
	foreground := buildResponsesRequestBody("hello", "sess_1", "conv_1", false)
	assert.Equal(t, true, foreground["stream"])
	assert.Equal(t, "sess_1", foreground["agent_session_id"])
	assert.Equal(t, map[string]string{"id": "conv_1"}, foreground["conversation"])
	assert.NotContains(t, foreground, "background")
	assert.NotContains(t, foreground, "store")

	background := buildResponsesRequestBody("hello", "", "conv_1", true)
	assert.Equal(t, true, background["background"])
	assert.Equal(t, true, background["store"])
	assert.NotContains(t, background, "agent_session_id")
}

func TestResponseIdentityTrackerPersistsIdentityOnlyOnce(t *testing.T) {
	store := &memoryResponseStore{}
	var output bytes.Buffer
	tracker := &responseIdentityTracker{store: store, agentKey: "agent", writer: &output}

	require.NoError(t, tracker.Apply(t.Context(), "resp_123"))
	require.NoError(t, tracker.Apply(t.Context(), "resp_123"))

	require.NotNil(t, store.record)
	assert.Equal(t, "resp_123", store.record.ResponseID)
	assert.Equal(t, 1, store.saves)
	assert.Equal(t, "Response:     resp_123\n", output.String())
}

func TestResponseIdentityTrackerRecordsSaveFailure(t *testing.T) {
	store := &memoryResponseStore{saveErr: errors.New("write failed")}
	var output bytes.Buffer
	tracker := &responseIdentityTracker{store: store, agentKey: "agent", writer: &output}

	require.NoError(t, tracker.Apply(t.Context(), "resp_123"))
	require.Error(t, tracker.saveErr)
	assert.Contains(t, output.String(), "resp_123")
	assert.Contains(t, output.String(), "was not saved")
}

func TestResponsesRemoteNoWaitSaveFailurePrintsRecovery(t *testing.T) {
	config := newInvokeUserConfigServer()
	client := newInvokeTestAzdClient(t, config)
	saveAgentStateForTest(t, client, "agent-key", agentStateRecord{
		Response: &savedResponse{ResponseID: "resp_previous"},
	})
	store, err := newAgentStateStoreForClient(client)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(store.statePath("agent-key"), []byte("{"), 0o600))
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/agents/agent/endpoint/protocols/openai/responses", r.URL.Path)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.created\ndata: "+
			`{"response":{"id":"resp_accepted","status":"queued"}}`+"\n\n"+
			"event: response.output_text.delta\ndata: "+`{"delta":"must not render"}`+"\n\n")
	}))
	defer server.Close()
	action := &InvokeAction{
		flags:      &invokeFlags{message: "hello", longRunning: true, noWait: true, session: "sess", conversation: "conv"},
		credential: responseTestCredential{},
		resolvedRemoteContext: &remoteContext{
			projectEndpoint: server.URL, name: "agent", serviceName: "resp-test", apiVersion: "v1",
			agentKey: "agent-key", azdClient: client,
		},
	}
	var invokeErr error
	output := withCapturedStdout(t, func() { invokeErr = action.responsesRemote(t.Context()) })
	require.ErrorContains(t, invokeErr, "parse agent state")
	assert.Contains(t, output, "Next:\n  "+
		"azd ai agent invocations follow --id resp_accepted --protocol responses --agent-name resp-test")
	assert.NotContains(t, output, "must not render")
	assert.Equal(t, []string{"POST"}, methods)
}

func TestNoWaitSavesIdentityAndStopsBeforeOutput(t *testing.T) {
	store := &memoryResponseStore{}
	var output bytes.Buffer
	tracker := &responseIdentityTracker{store: store, agentKey: "agent", writer: &output}
	stream := "event: response.created\n" +
		"data: {\"type\":\"response.created\",\"sequence_number\":0," +
		"\"response\":{\"id\":\"resp_123\",\"status\":\"queued\"}}\n\n" +
		"event: response.output_text.delta\n" +
		"data: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"delta\":\"hidden\"}\n\n"

	err := readResponsesSSE(t.Context(), bytes.NewBufferString(stream), &output, "agent", responsesSSEOptions{
		requireTerminal: true,
		onResponseID: func(responseID string) error {
			if err := tracker.Apply(t.Context(), responseID); err != nil {
				return err
			}
			return errBackgroundNoWait
		},
	})
	require.ErrorIs(t, err, errBackgroundNoWait)
	require.NotNil(t, store.record)
	assert.Equal(t, "resp_123", store.record.ResponseID)
	assert.NotContains(t, output.String(), "hidden")
}

func TestResponseLifecycleURLs(t *testing.T) {
	assert.Equal(
		t,
		"https://example.test/agents/agent/endpoint/protocols/openai/responses/resp_1?api-version=v1&stream=true",
		buildResponseLifecycleURL("https://example.test", "agent", "resp_1", "v1", true),
	)
	assert.Equal(
		t,
		"https://example.test/agents/agent/endpoint/protocols/openai/responses/resp_1/cancel?api-version=v1",
		buildResponseCancelURL("https://example.test", "agent", "resp_1", "v1"),
	)
}

type terminalThenErrorReader struct {
	stream *strings.Reader
	err    error
}

func (r *terminalThenErrorReader) Read(p []byte) (int, error) {
	if r.stream.Len() > 0 {
		return r.stream.Read(p)
	}
	return 0, r.err
}

func readResponsesSSEForTest(
	ctx context.Context,
	body io.Reader,
	writer io.Writer,
	agentName string,
	requireTerminal bool,
	onResponseID func(string) error,
) error {
	return readResponsesSSE(ctx, body, writer, agentName, responsesSSEOptions{
		requireTerminal: requireTerminal,
		onResponseID:    onResponseID,
	})
}

func readResponsesSSEWithExpectedIDForTest(
	ctx context.Context,
	body io.Reader,
	writer io.Writer,
	agentName string,
	requireTerminal bool,
	expectedResponseID string,
	onResponseID func(string) error,
) error {
	return readResponsesSSE(ctx, body, writer, agentName, responsesSSEOptions{
		requireTerminal:    requireTerminal,
		expectedResponseID: expectedResponseID,
		onResponseID:       onResponseID,
	})
}

func TestReadResponsesSSEBackground(t *testing.T) {
	t.Parallel()

	stream := strings.Join([]string{
		"event:response.created",
		`data:{"type":"response.created","response":{"id":"resp_123","status":"in_progress"},"sequence_number":0}`,
		"",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"hello","sequence_number":1}`,
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{"id":"resp_123","status":"completed"},"sequence_number":2}`,
		"",
	}, "\n") + "\n"

	var output bytes.Buffer
	var responseIDs []string
	err := readResponsesSSEForTest(t.Context(), strings.NewReader(stream), &output, "agent", true,
		func(responseID string) error {
			responseIDs = append(responseIDs, responseID)
			return nil
		})

	require.NoError(t, err)
	assert.Equal(t, "[agent] hello\n", output.String())
	assert.Equal(t, []string{"resp_123"}, responseIDs)
}

func TestReadResponsesSSEDataOnlyAndMultiline(t *testing.T) {
	t.Parallel()

	stream := "data: {\"type\":\"response.completed\",\n" +
		"data: \"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[]},\n" +
		"data: \"sequence_number\":0}\n\n"

	var output bytes.Buffer
	err := readResponsesSSEForTest(t.Context(), strings.NewReader(stream), &output, "agent", true, nil)
	require.NoError(t, err)
}

func TestReadResponsesSSEMalformedEventHandling(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		stream  string
		wantErr bool
	}{
		{
			name:    "data-only event",
			stream:  "data: {not-json}\n\n",
			wantErr: true,
		},
		{
			name:   "explicit unknown event",
			stream: "event: response.future_extension\ndata: {not-json}\n\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := readResponsesSSEForTest(t.Context(), strings.NewReader(tt.stream), io.Discard, "agent", false, nil)
			if tt.wantErr {
				require.ErrorContains(t, err, "decode Responses SSE event")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestReadResponsesSSEBackgroundRequiresTerminal(t *testing.T) {
	t.Parallel()

	stream := "event: response.created\n" +
		`data: {"response":{"id":"resp_123","status":"in_progress"},"sequence_number":0}` + "\n\n"

	err := readResponsesSSEForTest(t.Context(), strings.NewReader(stream), &bytes.Buffer{}, "agent", true, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disconnected before reaching a terminal state")
}

func TestReadResponsesSSEBackgroundTerminalRequiresIdentity(t *testing.T) {
	t.Parallel()

	stream := "event: response.completed\n" +
		`data: {"response":{"status":"completed"},"sequence_number":1}` + "\n\n"

	var responseIDs []string
	err := readResponsesSSEForTest(t.Context(), strings.NewReader(stream), io.Discard, "agent", true,
		func(responseID string) error {
			responseIDs = append(responseIDs, responseID)
			return nil
		})

	require.ErrorIs(t, err, errResponsesStreamEndedBeforeIdentity)
	assert.Empty(t, responseIDs)
}

func TestReadResponsesSSEDiscardsPartialFrameAtEOF(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		stream         string
		wantOutput     string
		wantIdentities int
	}{
		{
			name:   "unterminated frame",
			stream: `data: {"type":"response.output_text.delta","delta":"partial","sequence_number":1}` + "\n",
		},
		{
			name:       "blank-line-delimited text followed by EOF",
			stream:     `data: {"type":"response.output_text.delta","delta":"complete","sequence_number":1}` + "\n\n",
			wantOutput: "[agent] complete\n",
		},
		{
			name: "delimited text then unterminated frame",
			stream: `data: {"type":"response.output_text.delta","delta":"complete","sequence_number":1}` + "\n\n" +
				`data: {"type":"response.output_text.delta","delta":"partial","sequence_number":2}` + "\n",
			wantOutput: "[agent] complete\n",
		},
		{
			name:           "delimited event without text",
			stream:         `data: {"type":"response.in_progress","response":{"id":"resp_123"}}` + "\n\n",
			wantIdentities: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var output bytes.Buffer
			var responseIDs []string
			err := readResponsesSSEForTest(t.Context(), strings.NewReader(tt.stream), &output, "agent", false,
				func(responseID string) error {
					responseIDs = append(responseIDs, responseID)
					return nil
				})

			require.NoError(t, err)
			assert.Equal(t, tt.wantOutput, output.String())
			assert.Len(t, responseIDs, tt.wantIdentities)
		})
	}
}

func TestReadResponsesSSEFailedTerminalDoesNotRenderSnapshot(t *testing.T) {
	t.Parallel()

	stream := "event: response.failed\n" +
		`data: {"response":{"id":"resp_123","status":"failed",` +
		`"error":{"code":"runtime_error","message":"agent crashed"}},"sequence_number":4}` +
		"\n\n"

	var output bytes.Buffer
	var responseIDs []string
	err := readResponsesSSEForTest(t.Context(), strings.NewReader(stream), &output, "agent", true,
		func(responseID string) error {
			responseIDs = append(responseIDs, responseID)
			return nil
		})

	require.EqualError(t, err, "agent failed (runtime_error): agent crashed")
	assert.Empty(t, output.String())
	assert.Equal(t, []string{"resp_123"}, responseIDs)
}

func TestReadResponsesSSECancelledOutcome(t *testing.T) {
	t.Parallel()

	stream := "event: response.output_text.delta\n" +
		`data: {"response":{"id":"resp_123","status":"in_progress"},"delta":"partial","sequence_number":1}` +
		"\n\n" +
		"event: response.cancelled\n" +
		`data: {"response":{"id":"resp_123","status":"cancelled"},"sequence_number":2}` + "\n\n"

	for _, tt := range []struct {
		name            string
		requireTerminal bool
		wantErr         string
	}{
		{name: "attached background returns error", requireTerminal: true, wantErr: "this invocation was cancelled"},
		{name: "foreground compatibility", requireTerminal: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var output bytes.Buffer
			var responseIDs []string
			err := readResponsesSSEForTest(
				t.Context(),
				strings.NewReader(stream),
				&output,
				"agent",
				tt.requireTerminal,
				func(responseID string) error {
					responseIDs = append(responseIDs, responseID)
					return nil
				},
			)

			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tt.wantErr)
			}
			assert.Equal(t, "[agent] partial\n", output.String())
			assert.Equal(t, []string{"resp_123"}, responseIDs)
		})
	}
}

func TestReadResponsesSSEReturnsAfterTerminalEvent(t *testing.T) {
	t.Parallel()

	readerErr := errors.New("reader should not be called after terminal event")
	reader := &terminalThenErrorReader{
		stream: strings.NewReader(
			"event: response.output_text.delta\n" +
				`data: {"response":{"id":"resp_123","status":"in_progress"},"delta":"done","sequence_number":1}` +
				"\n\n" +
				"event: response.completed\n" +
				`data: {"response":{"id":"resp_123","status":"completed"},"sequence_number":2}` +
				"\n\n",
		),
		err: readerErr,
	}

	var responseIDs []string
	var output bytes.Buffer
	err := readResponsesSSEForTest(t.Context(), reader, &output, "agent", true,
		func(responseID string) error {
			responseIDs = append(responseIDs, responseID)
			return nil
		})

	require.NoError(t, err)
	assert.Equal(t, []string{"resp_123"}, responseIDs)
	assert.Equal(t, "[agent] done\n", output.String())
}

func TestReadResponsesSSETerminalUsesExpectedIdentity(t *testing.T) {
	t.Parallel()

	stream := "event: response.completed\n" +
		`data: {"response":{"status":"completed"},"sequence_number":2}` + "\n\n"

	err := readResponsesSSEWithExpectedIDForTest(
		t.Context(),
		strings.NewReader(stream),
		io.Discard,
		"agent",
		true,
		"resp_123",
		nil,
	)

	require.NoError(t, err)
}

func TestReadResponsesSSEIgnoresSequenceNumbers(t *testing.T) {
	t.Parallel()

	stream := "event: response.output_text.delta\n" +
		`data: {"delta":"one","sequence_number":1}` + "\n\n" +
		"event: response.output_text.delta\n" +
		`data: {"delta":"duplicate","sequence_number":1}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"response":{"id":"resp_1","status":"completed"},"sequence_number":2}` + "\n\n"

	var output bytes.Buffer
	err := readResponsesSSEForTest(t.Context(), strings.NewReader(stream), &output, "agent", false, nil)
	require.NoError(t, err)
	assert.Equal(t, "[agent] oneduplicate\n", output.String())
}

func TestReadResponsesSSEValidatesExpectedIdentity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		responseID string
		wantErr    string
	}{
		{
			name:       "same response ID",
			responseID: "resp_123",
		},
		{
			name:       "mismatched response ID",
			responseID: "resp_other",
			wantErr:    `Responses stream changed response ID from "resp_123" to "resp_other"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stream := "event: response.in_progress\n" +
				fmt.Sprintf(
					`data: {"response":{"id":%q,"status":"in_progress"},"sequence_number":1}`,
					tt.responseID,
				) + "\n\n"
			err := readResponsesSSEWithExpectedIDForTest(
				t.Context(),
				strings.NewReader(stream),
				io.Discard,
				"agent",
				false,
				"resp_123",
				nil,
			)

			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestReadResponsesSSEEventSizeLimit(t *testing.T) {
	t.Parallel()

	const limit = maxResponsesSSEEventBytes
	tests := []struct {
		name    string
		stream  string
		wantErr bool
	}{
		{
			name:   "exact retained data limit",
			stream: "event: ignored\ndata: " + strings.Repeat("x", limit) + "\n\n",
		},
		{
			name:    "retained data exceeds limit",
			stream:  "event: ignored\ndata: " + strings.Repeat("x", limit+1) + "\n\n",
			wantErr: true,
		},
		{
			name:   "empty data fields count newline separators",
			stream: "event: ignored\n" + strings.Repeat("data:\n", limit+1) + "\n",
		},
		{
			name:    "many empty data fields exceed limit",
			stream:  "event: ignored\n" + strings.Repeat("data:\n", limit+2) + "\n",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := readResponsesSSE(
				t.Context(), strings.NewReader(tt.stream), io.Discard, "agent", responsesSSEOptions{},
			)
			if tt.wantErr {
				require.EqualError(t, err, "Responses SSE event exceeds 4194304 bytes")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestResponseStateStoreRoundTrip(t *testing.T) {
	server := newInvokeUserConfigServer()
	client := newInvokeTestAzdClient(t, server)
	store := newResponseStateStore(client)
	want := savedResponse{ResponseID: "resp_123"}

	require.NoError(t, store.Save(t.Context(), "agent-a", want))
	got, err := store.Get(t.Context(), "agent-a")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, want, *got)

	require.NoError(t, store.Delete(t.Context(), "agent-a"))
	got, err = store.Get(t.Context(), "agent-a")
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestResponseStateStoreReplacesCurrentID(t *testing.T) {
	server := newInvokeUserConfigServer()
	client := newInvokeTestAzdClient(t, server)
	store := newResponseStateStore(client)

	require.NoError(t, store.Save(t.Context(), "agent-a", savedResponse{ResponseID: "resp_1"}))
	require.NoError(t, store.Save(t.Context(), "agent-a", savedResponse{ResponseID: "resp_2"}))
	got, err := store.Get(t.Context(), "agent-a")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "resp_2", got.ResponseID)
}

func TestCleanupAgentStateForKey(t *testing.T) {
	t.Parallel()

	const (
		selectionKey = "acct.services.ai.azure.com/api/projects/project/agents/worker"
		agentKey     = selectionKey + "/versions/1/remote"
		otherKey     = "acct.services.ai.azure.com/api/projects/project/agents/other/versions/1/remote"
	)
	server := newInvokeUserConfigServer()
	client := newInvokeTestAzdClient(t, server)
	saveAgentStateForTest(t, client, selectionKey, agentStateRecord{StateStore: "checkpoints"})
	saveAgentStateForTest(t, client, "another-agent", agentStateRecord{StateStore: "other-store"})
	saveAgentStateForTest(t, client, agentKey, agentStateRecord{
		SessionID: "sess_123", ConversationID: "conv_123",
		Response: &savedResponse{ResponseID: "resp_123"}, Invocation: &savedInvocation{InvocationID: "inv_123"},
	})
	saveAgentStateForTest(t, client, buildInvocationStateKey(agentKey), agentStateRecord{
		Response: &savedResponse{ResponseID: "resp_version_7"},
	})
	saveAgentStateForTest(t, client, otherKey, agentStateRecord{
		SessionID: "sess_other", ConversationID: "conv_other",
		Response: &savedResponse{ResponseID: "resp_other"}, Invocation: &savedInvocation{InvocationID: "inv_other"},
	})
	alternateKeys := []string{selectionKey + "/versions/2/remote", selectionKey + "/versions/7/remote"}
	for _, key := range alternateKeys {
		saveAgentStateForTest(t, client, key, agentStateRecord{
			SessionID: "sess_alternate", ConversationID: "conv_alternate",
			Response: &savedResponse{ResponseID: "resp_alternate"},
		})
	}
	localKey := selectionKey + "/versions/7/local"
	otherProjectKey := "acct.services.ai.azure.com/api/projects/other/agents/worker/versions/7/remote"
	for _, key := range []string{localKey, otherProjectKey} {
		saveAgentStateForTest(t, client, key, agentStateRecord{SessionID: "sess_preserved"})
	}

	require.True(t, cleanupAgentStateForKey(t.Context(), client, agentKey))

	assert.Nil(t, loadAgentStateForTest(t, client, agentKey))
	for _, key := range alternateKeys {
		assert.Nil(t, loadAgentStateForTest(t, client, key), "full-agent cleanup must include alternate versions")
	}
	for _, key := range []string{localKey, otherProjectKey} {
		record := loadAgentStateForTest(t, client, key)
		require.NotNil(t, record)
		assert.Equal(t, "sess_preserved", record.SessionID)
	}
	assert.Nil(t, loadAgentStateForTest(t, client, selectionKey))
	assert.Nil(t, loadAgentStateForTest(t, client, buildInvocationStateKey(agentKey)))
	selection := loadAgentStateForTest(t, client, "another-agent")
	require.NotNil(t, selection)
	assert.Equal(t, "other-store", selection.StateStore)
	other := loadAgentStateForTest(t, client, otherKey)
	require.NotNil(t, other)
	assert.Equal(t, "sess_other", other.SessionID)
	assert.Equal(t, "conv_other", other.ConversationID)
	require.NotNil(t, other.Response)
	require.NotNil(t, other.Invocation)
	assert.Equal(t, "resp_other", other.Response.ResponseID)
	assert.Equal(t, "inv_other", other.Invocation.InvocationID)
}

func TestCleanupAgentStateFromEnvironment(t *testing.T) {
	t.Parallel()

	const (
		projectEndpoint = "https://acct.services.ai.azure.com/api/projects/project"
		selectionKey    = "acct.services.ai.azure.com/api/projects/project/agents/worker"
		agentKey        = selectionKey + "/versions/1/remote"
	)
	for _, tt := range []struct {
		name            string
		endpoint        string
		projectEndpoint string
		deployedName    string
		wantCleaned     bool
		wantSessionGone bool
	}{
		{"versioned endpoint", projectEndpoint + "/agents/worker/versions/1", "", "", true, true},
		{"project metadata only", "", projectEndpoint, "worker", true, true},
		{"missing project endpoint", "", "", "worker", false, false},
		{"missing deployed name", "", projectEndpoint, "", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			config := newInvokeUserConfigServer()
			env := &testEnvironmentServiceServer{values: map[string]map[string]string{
				"dev": {
					"AGENT_WORKER_ENDPOINT":         tt.endpoint,
					"AGENT_WORKER_PROJECT_ENDPOINT": tt.projectEndpoint,
					"AGENT_WORKER_NAME":             tt.deployedName,
				},
			}}
			client := newInvokeTestAzdClient(t, config, env)
			saveAgentStateForTest(t, client, selectionKey, agentStateRecord{StateStore: "checkpoints"})
			saveAgentStateForTest(t, client, "another-agent", agentStateRecord{StateStore: "other-store"})
			saveAgentStateForTest(t, client, agentKey, agentStateRecord{SessionID: "sess_123"})
			currentKey := buildInvocationStateKey(agentKey)
			saveAgentStateForTest(t, client, currentKey, agentStateRecord{
				Response: &savedResponse{ResponseID: "resp_version_7"},
			})

			assert.Equal(t, tt.wantCleaned, cleanupAgentState(t.Context(), client, "dev", "worker"))

			selection := loadAgentStateForTest(t, client, selectionKey)
			if tt.wantCleaned {
				assert.Nil(t, selection)
			} else {
				require.NotNil(t, selection)
				assert.Equal(t, "checkpoints", selection.StateStore)
			}
			otherSelection := loadAgentStateForTest(t, client, "another-agent")
			require.NotNil(t, otherSelection)
			assert.Equal(t, "other-store", otherSelection.StateStore)
			current := loadAgentStateForTest(t, client, currentKey)
			if tt.wantCleaned {
				assert.Nil(t, current)
			} else {
				require.NotNil(t, current)
				require.NotNil(t, current.Response)
				assert.Equal(t, "resp_version_7", current.Response.ResponseID)
			}

			session := loadAgentStateForTest(t, client, agentKey)
			if tt.wantSessionGone {
				assert.Nil(t, session)
			} else {
				require.NotNil(t, session)
				assert.Equal(t, "sess_123", session.SessionID)
			}
		})
	}
}

func TestCleanupPromptAgentStateUsesInvocationKey(t *testing.T) {
	t.Parallel()

	const projectEndpoint = "https://acct.services.ai.azure.com/api/projects/project"
	agentKey := buildAgentKey(projectEndpoint, "prompt-agent", "", false)
	selectionKey := normalizeEndpoint(projectEndpoint) + "/agents/prompt-agent"
	wrongKey := buildRemoteAgentKeyFromEndpoint(projectEndpoint + "/openai/v1/responses")
	server := newInvokeUserConfigServer()
	client := newInvokeTestAzdClient(t, server)
	saveAgentStateForTest(t, client, selectionKey, agentStateRecord{StateStore: "checkpoints"})
	saveAgentStateForTest(t, client, agentKey, agentStateRecord{ConversationID: "resp_prompt"})
	saveAgentStateForTest(t, client, wrongKey, agentStateRecord{ConversationID: "resp_other"})

	require.True(t, cleanupPromptAgentState(
		t.Context(), client, projectEndpoint, "prompt-agent",
	))

	assert.Nil(t, loadAgentStateForTest(t, client, agentKey))
	wrong := loadAgentStateForTest(t, client, wrongKey)
	require.NotNil(t, wrong)
	assert.Equal(t, "resp_other", wrong.ConversationID)
	assert.Nil(t, loadAgentStateForTest(t, client, selectionKey))
}
