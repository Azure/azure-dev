// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package recording

import (
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_gzip2HttpRoundTripper_ContentLength validates that a response served with gzip encoding is correctly expanded
// and the Content-Length header is updated to reflect the expanded size.
func Test_gzip2HttpRoundTripper_ContentLength(t *testing.T) {
	message := "This content was served via gzip"

	buf := &bytes.Buffer{}
	writer := gzip.NewWriter(buf)

	_, err := writer.Write([]byte(message))
	require.NoError(t, err)
	err = writer.Close()
	require.NoError(t, err)

	rt := &gzip2HttpRoundTripper{
		transport: funcRoundTripper(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				Status:     "200 OK",
				StatusCode: 200,
				Header: http.Header{
					"Content-Encoding": []string{"gzip"},
					"Content-Length":   []string{fmt.Sprintf("%d", buf.Len())},
				},
				Body:          io.NopCloser(bytes.NewReader(buf.Bytes())),
				ContentLength: int64(buf.Len()),
			}, nil
		}),
	}

	resp, err := rt.RoundTrip(httptest.NewRequest("GET", "http://example.com", nil))
	assert.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, message, string(body))
	assert.Equal(t, int64(len(message)), resp.ContentLength)
	assert.Equal(t, fmt.Sprintf("%d", len(message)), resp.Header.Get("Content-Length"))
}

// funcRoundTripper is an http.RoundTripper backed by a function
type funcRoundTripper func(req *http.Request) (*http.Response, error)

// RoundTrip implements http.RoundTripper
func (f funcRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// TestBlobClientGetProperties validates that the azure-sdk-for-go block blob's client GetProperties method returns
// a non nil value, when recording is enabled. The SDK relies on the Content-Length header being present in HEAD responses.
func TestBlobClientGetProperties(t *testing.T) {
	msg := "Hello, world."

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(msg)))
		w.WriteHeader(http.StatusOK)
		_, err := w.Write([]byte(msg))
		require.NoError(t, err)
	}))

	session := Start(t, WithHostMapping(strings.TrimPrefix(server.URL, "http://"), "127.0.0.1:80"))
	var transport policy.Transporter
	if session == nil {
		transport = http.DefaultClient
	} else {
		proxyClient, err := proxyClient(session.ProxyUrl)
		require.NoError(t, err)
		transport = proxyClient
	}

	blobClient, err := blockblob.NewClientWithNoCredential(server.URL+"/test.txt", &blockblob.ClientOptions{
		Transport: transport,
	})
	assert.NoError(t, err)

	props, err := blobClient.GetProperties(t.Context(), nil)
	assert.NoError(t, err)
	assert.NotNil(t, props.ContentLength)
	assert.Equal(t, int64(len(msg)), *props.ContentLength)

	server.Close()
}

type echoConnHandler struct{}

func (echoConnHandler) ServeConn(w io.Writer, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	body = append([]byte(req.Method+" "), body...)
	resp := &http.Response{
		StatusCode:    http.StatusOK,
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
	}
	_ = resp.Write(w)
}

// Test_connectHandler_DirectHTTPKeepAlive verifies that plain HTTP requests reusing a
// keep-alive proxy connection are served instead of waiting for a response.
func Test_connectHandler_DirectHTTPKeepAlive(t *testing.T) {
	var connections atomic.Int32
	handler := &connectHandler{
		Log:         slog.New(slog.DiscardHandler),
		HttpHandler: echoConnHandler{},
	}
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connections.Add(1)
		handler.ServeHTTP(w, r)
	}))
	defer proxy.Close()

	proxyUrl, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	transport := &http.Transport{
		Proxy:           http.ProxyURL(proxyUrl),
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test proxy certificate
		MaxConnsPerHost: 1,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}

	for _, body := range []string{"first", "second"} {
		resp, err := client.Post("http://127.0.0.1:1/token", "text/plain", strings.NewReader(body))
		require.NoError(t, err)
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, "POST "+body, string(got))
	}

	require.Equal(t, int32(1), connections.Load())
}

// Test_connectHandler_DirectHTTPKeepAliveExpectContinue verifies that a request which reuses a
// keep-alive proxy connection and asks for 100-continue receives the interim response before it
// sends its body. The proxy reads later requests off the hijacked connection itself, so net/http
// does not answer the expectation for it.
func Test_connectHandler_DirectHTTPKeepAliveExpectContinue(t *testing.T) {
	var connections atomic.Int32
	handler := &connectHandler{
		Log:         slog.New(slog.DiscardHandler),
		HttpHandler: echoConnHandler{},
	}
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connections.Add(1)
		handler.ServeHTTP(w, r)
	}))
	defer proxy.Close()

	proxyUrl, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	transport := &http.Transport{
		Proxy:           http.ProxyURL(proxyUrl),
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test proxy certificate
		MaxConnsPerHost: 1,
		// Longer than the client timeout: the client waits for the interim response instead of
		// sending the body after a short grace period, which is what exposes the stall.
		ExpectContinueTimeout: time.Minute,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}

	// The first request opens the keep-alive proxy connection. net/http answers its own
	// 100-continue, so the second request is the one the proxy has to serve itself.
	for _, body := range []string{"first", "second"} {
		req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:1/token", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Expect", "100-continue")

		resp, err := client.Do(req)
		require.NoError(t, err)
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, "POST "+body, string(got))
	}

	require.Equal(t, int32(1), connections.Load())
}

// Test_wantsContinue covers the conditions net/http checks before it answers an expectation
// with an interim response.
func Test_wantsContinue(t *testing.T) {
	tests := []struct {
		name          string
		protoMinor    int
		contentLength int64
		expect        string
		want          bool
	}{
		{name: "http/1.1 request with a body", protoMinor: 1, contentLength: 4, expect: "100-continue", want: true},
		{name: "expectation is case insensitive", protoMinor: 1, contentLength: 4, expect: "100-Continue", want: true},
		{
			name:          "expectation repeated in a comma-separated list",
			protoMinor:    1,
			contentLength: 4,
			expect:        "100-continue, 100-continue",
			want:          true,
		},
		{name: "another expectation token", protoMinor: 1, contentLength: 4, expect: "200-ok"},
		{name: "http/1.0 has no informational responses", protoMinor: 0, contentLength: 4, expect: "100-continue"},
		{name: "no body to wait for", protoMinor: 1, contentLength: 0, expect: "100-continue"},
		{name: "no expectation", protoMinor: 1, contentLength: 4},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, "http://example.com/token", http.NoBody)
			require.NoError(t, err)
			req.ProtoMinor = tt.protoMinor
			req.ContentLength = tt.contentLength
			if tt.expect != "" {
				req.Header.Set("Expect", tt.expect)
			}

			assert.Equal(t, tt.want, wantsContinue(req))
		})
	}
}
