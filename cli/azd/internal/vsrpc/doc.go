// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Package vsrpc provides the RPC server that Visual Studio uses to interact with azd programmatically.
//
// The RPC server is implemented using JSON-RPC 2.0 over WebSockets. Every connection must present the per-process auth
// token from the server's startup output as an `Authorization: Bearer <token>` header; see
// docs/vs-server-authentication-migration.md.
package vsrpc
