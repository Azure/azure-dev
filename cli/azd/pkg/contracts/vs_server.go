// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package contracts

// VsServerResult is the JSON line `azd vs-server` writes to stdout once it is listening.
type VsServerResult struct {
	Port int `json:"port"`
	Pid  int `json:"pid"`
	// AuthToken is a random secret generated when the server starts. Clients must send it as an
	// `Authorization: Bearer <authToken>` header on every WebSocket connection; requests without it are rejected with
	// HTTP 401. Treat it as a credential: don't log it or pass it on a command line.
	AuthToken string `json:"authToken"`
	// The certificate that the server uses to secure the TLS connection. This is the base 64 encoding of the raw bytes of
	// the DER encoded certificate. The client should use this to verify the server's identity. In .NET, You can use
	// `X509Certificate2.ctor(byte[])` to construct a certificate from these bytes, after Base64 decoding. When TLS is not
	// used, this will be null.
	CertificateBytes *string `json:"certificateBytes,omitempty"`
	VersionResult
}
