// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package vsrpc

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/azure/azure-dev/cli/azd/internal/cmd"
	"github.com/azure/azure-dev/cli/azd/internal/telemetry"
	"github.com/azure/azure-dev/cli/azd/internal/tracing"
	"github.com/azure/azure-dev/cli/azd/internal/tracing/events"
	"github.com/azure/azure-dev/cli/azd/internal/tracing/fields"
	"github.com/azure/azure-dev/cli/azd/pkg/ioc"
	"github.com/gorilla/websocket"
	"go.lsp.dev/jsonrpc2"
)

type Server struct {
	// sessions is a map of session IDs to server sessions.
	sessions map[string]*serverSession
	// sessionsMu protects access to sessions.
	sessionsMu sync.Mutex
	// rootContainer contains all the core registrations for the azd components.
	// It is not expected to be modified throughout the lifetime of the server.
	rootContainer *ioc.NestedContainer
	// authToken is the secret every client must present as an `Authorization: Bearer <token>` header when opening a
	// connection. It is generated per server process and shared with the client out of band.
	authToken string
	// cancelTelemetryUpload is a function that cancels the background telemetry upload goroutine.
	cancelTelemetryUpload func()
	// getTelemetrySystem resolves the optional process telemetry system when the server starts.
	// (this is in here for testing)
	getTelemetrySystem func() telemetrySystem
}

// telemetrySystem is an interface so we can mock the results of [telemetry.GetTelemetrySystem].
type telemetrySystem interface {
	RunBackgroundUpload(ctx context.Context, enableDebugLogging bool) error
	Shutdown(ctx context.Context) error
}

func getTelemetrySystem() telemetrySystem {
	// don't be tempted to avoid this explicit nil check/conversion :)
	// https://go.dev/doc/faq#nil_error
	ts := telemetry.GetTelemetrySystem()
	if ts == nil {
		return nil
	}

	return ts
}

// NewServer creates a server that requires clients to authenticate with authToken.
func NewServer(rootContainer *ioc.NestedContainer, authToken string) *Server {
	return &Server{
		sessions:           make(map[string]*serverSession),
		rootContainer:      rootContainer,
		authToken:          authToken,
		getTelemetrySystem: getTelemetrySystem,
	}
}

// upgrader is the websocket.Upgrader used by the server to upgrade each request to a websocket connection.
var upgrader = websocket.Upgrader{
	CheckOrigin: checkLocalhostOrigin,
}

// checkLocalhostOrigin prevents Cross-Site WebSocket Hijacking (CSWSH) by rejecting
// WebSocket upgrade requests from non-localhost origins. Without this check, any web
// page the user visits could open a WebSocket connection to the local RPC server.
func checkLocalhostOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // same-origin requests don't send Origin
	}

	u, err := url.Parse(origin)
	if err != nil {
		return false
	}

	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// requireAuthToken rejects any request that does not carry `Authorization: Bearer <token>`. The check runs before the
// WebSocket upgrade, so unauthenticated clients can't reach any RPC method.
func requireAuthToken(token string, next http.Handler) http.Handler {
	expected := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Authentication scheme names are case-insensitive (RFC 9110, section 11.1).
		scheme, actual, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		actual = strings.TrimLeft(actual, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare([]byte(actual), expected) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// Serve calls http.Serve with the given listener and a handler that serves the VS RPC protocol. Every request must be
// authenticated with the server's auth token.
func (s *Server) Serve(l net.Listener) error {
	if s.authToken == "" {
		return errors.New("vs-server requires an auth token")
	}

	mux := http.NewServeMux()
	ts := s.getTelemetrySystem()

	mux.Handle("/AspireService/v1.0", newAspireService(s))
	mux.Handle("/ServerService/v1.0", newServerService(s, ts))
	mux.Handle("/EnvironmentService/v1.0", newEnvironmentService(s))

	// Expose a few special test endpoints that can be used to debug our special RPC behavior around cancellation and
	// observers. This is useful for both developers unit testing in VS Code (where they can set this value in launch.json
	// as well as tests where we can set this value with t.SetEnv()).
	if on, err := strconv.ParseBool(os.Getenv("AZD_DEBUG_SERVER_DEBUG_ENDPOINTS")); err == nil && on {
		mux.Handle("/TestDebugService/v1.0", newDebugService(s))
	}

	// Run upload periodically in the background while the server is running.
	//nolint:gosec // G118: cancel is stored on the server and invoked later by StopAsync.
	ctx, cancel := context.WithCancel(context.Background())
	backgroundTelemetry := func() {
		ticker := time.NewTicker(5 * time.Second)
		for {
			err := ts.RunBackgroundUpload(ctx, false)
			if err != nil {
				log.Printf("telemetry upload failed: %v", err)
			}

			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}
	// when telemetry system is disabled (like setting AZURE_DEV_COLLECT_TELEMETRY=no), ts will be nil.
	// In this case, we skip the background telemetry upload.
	// https://github.com/Azure/azure-dev/issues/5251
	if ts != nil {
		log.Println("starting background telemetry upload")
		go backgroundTelemetry()
	} else {
		log.Println("skipping background telemetry upload, telemetry system not initialized or disabled")
	}

	s.cancelTelemetryUpload = cancel

	server := http.Server{
		ReadHeaderTimeout: 1 * time.Second,
		Handler:           requireAuthToken(s.authToken, mux),
	}

	return server.Serve(l)
}

// serveRpc upgrades the HTTP connection to a WebSocket connection and then serves a set of named method using JSON-RPC 2.0.
func serveRpc(w http.ResponseWriter, r *http.Request, handlers map[string]Handler) {
	c, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Print("upgrade:", err)
		return
	}
	defer c.Close()

	rpcServer := jsonrpc2.NewConn(newWebSocketStream(c))
	cancelers := make(map[jsonrpc2.ID]context.CancelFunc)
	cancelersMu := sync.Mutex{}

	rpcServer.Go(r.Context(), func(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
		log.Printf("handling rpc %s", req.Method())

		// Observe cancellation messages from the client to us. The protocol is a message sent to the `$/cancelRequest`
		// method with an `id` parameter that is the ID of the request to cancel.  For each inflight RPC we track the
		// corresponding cancel function in `cancelers` and use it to cancel the request when we observe it. When an RPC
		// completes, we remove the cancel function from the map and invoke it, as the context package recommends.
		//
		// Inside the handler itself, we observe the error returned by the actual RPC function and if it matches the
		// value of ctx.Err() we know that the function observed an responded to cancellation. We then return an RPC error
		// with a special code that StreamJsonRpc understands as a cancellation error.
		if req.Method() == "$/cancelRequest" {
			var cancelArgs struct {
				Id *int32 `json:"id"`
			}
			if err := json.Unmarshal(req.Params(), &cancelArgs); err != nil {
				return reply(ctx, nil, jsonrpc2.ErrInvalidParams)
			}
			if cancelArgs.Id == nil {
				return reply(ctx, nil, jsonrpc2.ErrInvalidParams)
			}

			id := jsonrpc2.NewNumberID(*cancelArgs.Id)

			cancelersMu.Lock()
			cancel, has := cancelers[id]
			cancelersMu.Unlock()
			if has {
				cancel()
				// We'll remove the cancel function from the map once the function observes cancellation and the handler
				// returns, no need to remove it eagerly here.
			}
			return reply(ctx, nil, nil)
		}

		handler, ok := handlers[req.Method()]
		if !ok {
			return reply(ctx, nil, jsonrpc2.ErrMethodNotFound)
		}

		go func() {
			var respErr error
			childCtx, span := tracing.Start(ctx, events.VsRpcEventPrefix+req.Method())
			span.SetAttributes(fields.RpcMethod.String(req.Method()))
			defer func() {
				if respErr != nil {
					cmd.MapError(respErr, span)
					if rpcErr, ok := errors.AsType[*jsonrpc2.Error](respErr); ok {
						span.SetAttributes(fields.JsonRpcErrorCode.Int(int(rpcErr.Code)))
					}
				}

				span.SetAttributes(tracing.GetSecondaryUsageAttributes()...)
				span.End()
			}()

			// Wrap the reply function to capture the response error returned by the handler before replying.
			origReply := reply
			reply = func(ctx context.Context, result any, err error) error {
				if err != nil {
					respErr = err
				}
				return origReply(ctx, result, err)
			}

			start := time.Now()

			// If this is a call, create a new context and cancel function to track the request and allow it to be
			// canceled.
			call, isCall := req.(*jsonrpc2.Call)
			if isCall {
				span.SetAttributes(fields.JsonRpcId.String(fmt.Sprint(call.ID())))
				var cancel context.CancelFunc
				//nolint:gosec // G118: cancel is stored in cancelers and invoked later by request cancellation handling.
				childCtx, cancel = context.WithCancel(childCtx)
				cancelersMu.Lock()
				cancelers[call.ID()] = cancel
				cancelersMu.Unlock()
			}

			replyErr := handler(childCtx, rpcServer, reply, req)

			if isCall {
				cancelersMu.Lock()
				cancel, has := cancelers[call.ID()]
				cancelersMu.Unlock()
				if has {
					cancel()
					cancelersMu.Lock()
					delete(cancelers, call.ID())
					cancelersMu.Unlock()
				}
			}

			if respErr != nil {
				log.Printf("handled rpc %s in %s with err: %v", req.Method(), time.Since(start), respErr)
			} else if replyErr != nil {
				log.Printf("failed to reply to rpc %s, err: %v", req.Method(), respErr)
			} else {
				log.Printf("handled rpc %s in %s", req.Method(), time.Since(start))
			}
		}()

		return nil
	})

	<-rpcServer.Done()
}
