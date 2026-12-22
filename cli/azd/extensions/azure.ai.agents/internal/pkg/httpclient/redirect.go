// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package httpclient

import (
	"net/http"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

// NoRedirect prevents a client from forwarding credentials on redirect responses.
func NoRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// WithoutRedirects preserves a configured transport without modifying a caller-owned HTTP client.
func WithoutRedirects(transport policy.Transporter) policy.Transporter {
	if transport == nil {
		return &http.Client{CheckRedirect: NoRedirect}
	}
	if client, ok := transport.(*http.Client); ok {
		clone := *client
		clone.CheckRedirect = NoRedirect
		return &clone
	}
	return transport
}
