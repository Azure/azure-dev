// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package vsrpc

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"go.lsp.dev/jsonrpc2"
)

func TestArity(t *testing.T) {
	debugServer := httptest.NewServer(newDebugService(nil))
	defer debugServer.Close()

	// Connect to the server and start running a JSON-RPC 2.0 connection so we can send and recieve messages.
	serverUrl, err := url.Parse(debugServer.URL)
	require.NoError(t, err)
	serverUrl.Scheme = "ws"

	wsConn, _, err := websocket.DefaultDialer.Dial(serverUrl.String(), nil)
	require.NoError(t, err)

	rpcConn := jsonrpc2.NewConn(newWebSocketStream(wsConn))
	rpcConn.Go(t.Context(), nil)

	var rpcErr *jsonrpc2.Error

	// TestIObserverAsync expects two argumments - this call should fail, there are too few arguments.
	_, err = rpcConn.Call(t.Context(), "TestIObserverAsync", []any{10}, nil)
	require.Error(t, err)
	require.True(t, errors.As(err, &rpcErr))
	require.Equal(t, jsonrpc2.InvalidParams, rpcErr.Code)

	// TestIObserverAsync expects two argumments - this call should fail, there are too many arguments.
	_, err = rpcConn.Call(t.Context(), "TestIObserverAsync", []any{10, map[string]any{
		"__jsonrpc_marshaled": 1,
		"handle":              1,
	}, "extra-argument"}, nil)
	require.Error(t, err)
	require.True(t, errors.As(err, &rpcErr))
	require.Equal(t, jsonrpc2.InvalidParams, rpcErr.Code)
}

func TestCancellation(t *testing.T) {
	// wg controls when cancellation is sent by the client. We wait until the server RPC has started
	// to run before requesting cancellation so we ensure we are testing our logic.
	var wg sync.WaitGroup
	wg.Add(1)

	debugService := newDebugService(nil)
	debugService.wg = &wg
	debugServer := httptest.NewServer(debugService)
	defer debugServer.Close()

	// Connect to the server and start running a JSON-RPC 2.0 connection so we can send and recieve messages.
	serverUrl, err := url.Parse(debugServer.URL)
	require.NoError(t, err)
	serverUrl.Scheme = "ws"

	wsConn, _, err := websocket.DefaultDialer.Dial(serverUrl.String(), nil)
	require.NoError(t, err)

	rpcConn := jsonrpc2.NewConn(newWebSocketStream(wsConn))
	rpcConn.Go(t.Context(), nil)

	// Call blocks until the response is returned from the server, so spin off a goroutine that will make
	// the call and the shuttle the response back to us.
	result := make(chan struct {
		res bool
		err error
	})

	go func() {
		var res bool
		_, err := rpcConn.Call(t.Context(), "TestCancelAsync", []any{10000}, &res)
		result <- struct {
			res bool
			err error
		}{res, err}
		close(result)
	}()

	// Wait until the server starts processing the RPC, then request it be cancelled. We know the
	// id of the inflight call is 1 because the jsonrpc2 package assigns ids starting at 1.
	wg.Wait()
	err = rpcConn.Notify(t.Context(), "$/cancelRequest", struct {
		Id int `json:"id"`
	}{Id: 1})
	require.NoError(t, err)

	// Now, wait for the RPC to either complete (if we have a bug) or to observe cancellation and have
	// the results sent back here.
	res := <-result
	var rpcErr *jsonrpc2.Error

	require.False(t, res.res, "call should have been aborted, and returned false")
	require.True(t, errors.As(res.err, &rpcErr))
	require.Equal(t, requestCanceledErrorCode, rpcErr.Code)
}

func TestObserverable(t *testing.T) {
	debugServer := httptest.NewServer(newDebugService(nil))
	defer debugServer.Close()

	// Connect to the server and start running a JSON-RPC 2.0 connection so we can send and recieve messages.
	serverUrl, err := url.Parse(debugServer.URL)
	require.NoError(t, err)
	serverUrl.Scheme = "ws"

	wsConn, _, err := websocket.DefaultDialer.Dial(serverUrl.String(), nil)
	require.NoError(t, err)

	// The Observer machinary ends up sending RPCs back to the client, capture them so we can validate they are
	// correct later.
	var onNextParams []json.RawMessage
	var onCompletedParams []json.RawMessage

	rpcConn := jsonrpc2.NewConn(newWebSocketStream(wsConn))
	rpcConn.Go(t.Context(), func(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
		switch req.Method() {
		case "$/invokeProxy/1/onNext":
			onNextParams = append(onNextParams, req.Params())
		case "$/invokeProxy/1/onCompleted":
			onCompletedParams = append(onCompletedParams, req.Params())
		default:
			require.Fail(t, "unexpected rpc %s delivered", req.Method())
		}

		return nil
	})

	// The second argument is the wire form of an IObserver as marshalled by StreamJsonRpc. We use the handle when sending
	// messages back to the client.
	args := []any{
		10,
		map[string]any{
			"__jsonrpc_marshaled": 1,
			"handle":              1,
		},
	}

	require.NoError(t, err)

	_, err = rpcConn.Call(t.Context(), "TestIObserverAsync", args, nil)
	require.NoError(t, err)

	require.Len(t, onNextParams, 10)
	require.Len(t, onCompletedParams, 1)

	// Ensure the correct integers were sent back in the correct order, this should match
	// the order the were emited by the server.
	for idx, params := range onNextParams {
		var args []int
		require.NoError(t, json.Unmarshal(params, &args))
		require.Len(t, args, 1)
		require.Equal(t, idx, args[0])
	}

	// The onCompleted message takes no parameters and the args value is empty.
	require.Len(t, onCompletedParams[0], 0)
}

func TestPanic(t *testing.T) {
	debugServer := httptest.NewServer(newDebugService(nil))
	defer debugServer.Close()

	// Connect to the server and start running a JSON-RPC 2.0 connection so we can send and recieve messages.
	serverUrl, err := url.Parse(debugServer.URL)
	require.NoError(t, err)
	serverUrl.Scheme = "ws"

	wsConn, _, err := websocket.DefaultDialer.Dial(serverUrl.String(), nil)
	require.NoError(t, err)

	rpcConn := jsonrpc2.NewConn(newWebSocketStream(wsConn))
	rpcConn.Go(t.Context(), nil)

	_, err = rpcConn.Call(t.Context(), "TestPanicAsync", []any{"this is the panic office."}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "this is the panic office.")

	// Ensure the server is still running and we can make another call.
	_, err = rpcConn.Call(t.Context(), "TestPanicAsync", []any{"this is the panic office, again."}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "this is the panic office, again.")
}

func TestCheckLocalhostOrigin(t *testing.T) {
	tests := []struct {
		name     string
		origin   string
		expected bool
	}{
		{"empty origin (same-origin)", "", true},
		{"localhost", "http://localhost:8080", true},
		{"127.0.0.1", "http://127.0.0.1:3000", true},
		{"ipv6 loopback", "http://[::1]:8080", true},
		{"external domain rejected", "http://evil.com", false},
		{"localhost subdomain rejected", "http://localhost.evil.com", false},
		{"non-localhost IP rejected", "http://192.168.1.1:8080", false},
		{"malformed URL rejected", "not-a-url://%%%", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}
			result := checkLocalhostOrigin(req)
			require.Equal(t, tt.expected, result)
		})
	}
}

func TestServe_WithDebugEndpoints(t *testing.T) {
	t.Setenv("AZD_DEBUG_SERVER_DEBUG_ENDPOINTS", "true")

	s := newTestServer()
	s.getTelemetrySystem = func() telemetrySystem {
		return nil
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Serve(l)
	}()

	require.NoError(t, l.Close())
	<-done

	require.NotNil(t, s.cancelTelemetryUpload)
	s.cancelTelemetryUpload()
}

const testAuthToken = "test-auth-token" //nolint:gosec // G101: not a real credential

func newTestServer() *Server {
	return NewServer(nil, testAuthToken)
}

func TestNewServer(t *testing.T) {
	s := NewServer(nil, testAuthToken)
	require.NotNil(t, s)
	require.Equal(t, testAuthToken, s.authToken)
	require.NotNil(t, s.sessions)
	require.Empty(t, s.sessions)
	require.NotNil(t, s.getTelemetrySystem)
}

func TestServe_RequiresAuthToken(t *testing.T) {
	s := NewServer(nil, "")

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()

	require.ErrorContains(t, s.Serve(l), "requires an auth token")
}

func TestServe_Authentication(t *testing.T) {
	s := newTestServer()
	s.getTelemetrySystem = func() telemetrySystem {
		return nil
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Serve(l)
	}()
	t.Cleanup(func() {
		require.NoError(t, l.Close())
		<-done
		s.cancelTelemetryUpload()
	})

	serverUrl := "ws://" + l.Addr().String() + "/ServerService/v1.0"

	tests := []struct {
		name          string
		authorization string
		wantStatus    int
	}{
		{"missing header", "", http.StatusUnauthorized},
		{"wrong token", "Bearer wrong-token", http.StatusUnauthorized},
		{"token without scheme", testAuthToken, http.StatusUnauthorized},
		{"wrong scheme", "Basic " + testAuthToken, http.StatusUnauthorized},
		{"empty token", "Bearer ", http.StatusUnauthorized},
		{"valid token", "Bearer " + testAuthToken, http.StatusSwitchingProtocols},
		{"lowercase scheme", "bearer " + testAuthToken, http.StatusSwitchingProtocols},
		{"multiple separator spaces", "Bearer   " + testAuthToken, http.StatusSwitchingProtocols},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header := http.Header{}
			if tt.authorization != "" {
				header.Set("Authorization", tt.authorization)
			}

			wsConn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), serverUrl, header)
			require.NotNil(t, resp)
			defer resp.Body.Close()
			require.Equal(t, tt.wantStatus, resp.StatusCode)

			if tt.wantStatus != http.StatusSwitchingProtocols {
				require.ErrorIs(t, err, websocket.ErrBadHandshake)
				require.Equal(t, "Bearer", resp.Header.Get("WWW-Authenticate"))
				return
			}

			require.NoError(t, err)
			defer wsConn.Close()

			rpcConn := jsonrpc2.NewConn(newWebSocketStream(wsConn))
			rpcConn.Go(t.Context(), nil)

			var session Session
			_, err = rpcConn.Call(t.Context(), "InitializeAsync", []any{"", InitializeServerOptions{}}, &session)
			require.NoError(t, err)
			require.NotEmpty(t, session.Id)
		})
	}
}

func TestServeRpc_MethodNotFound(t *testing.T) {
	// Create a minimal handler set and call a non-existent method
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRpc(w, r, map[string]Handler{
			"ExistingMethod": NewHandler(func(ctx context.Context) error {
				return nil
			}),
		})
	})

	server := httptest.NewServer(handler)
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	serverURL.Scheme = "ws"

	wsConn, _, err := websocket.DefaultDialer.Dial(serverURL.String(), nil)
	require.NoError(t, err)

	rpcConn := jsonrpc2.NewConn(newWebSocketStream(wsConn))
	rpcConn.Go(t.Context(), nil)

	_, err = rpcConn.Call(t.Context(), "NonExistentMethod", nil, nil)
	require.Error(t, err)

	var rpcErr *jsonrpc2.Error
	require.True(t, errors.As(err, &rpcErr))
	require.Equal(t, jsonrpc2.MethodNotFound, rpcErr.Code)
}

func TestServeRpc_CancelUnknownId(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRpc(w, r, map[string]Handler{})
	})

	server := httptest.NewServer(handler)
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	serverURL.Scheme = "ws"

	wsConn, _, err := websocket.DefaultDialer.Dial(serverURL.String(), nil)
	require.NoError(t, err)

	rpcConn := jsonrpc2.NewConn(newWebSocketStream(wsConn))
	rpcConn.Go(t.Context(), nil)

	// Send a cancel for a non-existent ID — should not panic
	err = rpcConn.Notify(t.Context(), "$/cancelRequest", struct {
		Id int `json:"id"`
	}{Id: 999})
	require.NoError(t, err)
}

func TestServeRpc_CancelNilId(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRpc(w, r, map[string]Handler{})
	})

	server := httptest.NewServer(handler)
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	serverURL.Scheme = "ws"

	wsConn, _, err := websocket.DefaultDialer.Dial(serverURL.String(), nil)
	require.NoError(t, err)

	rpcConn := jsonrpc2.NewConn(newWebSocketStream(wsConn))
	rpcConn.Go(t.Context(), nil)

	// Send cancel request without an id field — should get InvalidParams
	err = rpcConn.Notify(t.Context(), "$/cancelRequest", struct{}{})
	require.NoError(t, err) // notification itself doesn't return an error
}
