// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package doctor

import "net/http"

// foundryProbeHTTPClient copies the supplied client so that probe redirect
// handling also applies to injected transports without changing the caller's client.
func foundryProbeHTTPClient(client *http.Client) *http.Client {
	clone := *client
	transport := clone.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	clone.Transport = foundryProbeTransport{transport}
	clone.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &clone
}

func isFoundryProbeRedirect(statusCode int) bool {
	return statusCode >= http.StatusMultipleChoices && statusCode < http.StatusBadRequest
}

// foundryProbeTransport strips Location before net/http can parse it. Even
// ErrUseLastResponse cannot preserve the 3xx status if Location is malformed.
type foundryProbeTransport struct{ http.RoundTripper }

func (t foundryProbeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(req)
	if err != nil || resp == nil || !isFoundryProbeRedirect(resp.StatusCode) {
		return resp, err
	}
	if _, ok := resp.Header["Location"]; !ok {
		return resp, nil
	}
	clone := *resp
	clone.Header = resp.Header.Clone()
	clone.Header.Del("Location")
	return &clone, nil
}
