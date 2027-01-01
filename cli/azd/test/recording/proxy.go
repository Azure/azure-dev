// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package recording

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"

	"gopkg.in/dnaeon/go-vcr.v4/pkg/recorder"
)

// gzipReader wraps a response body so it can lazily
// call gzip.NewReader on the first call to Read.
// Inspired by http2gzipReader in http/h2_bundle.go
type http2gzipReader struct {
	body io.ReadCloser // underlying Response.Body
	zr   *gzip.Reader  // lazily-initialized gzip reader
	zerr error         // sticky error
}

func (gz *http2gzipReader) Read(p []byte) (n int, err error) {
	if gz.zerr != nil {
		return 0, gz.zerr
	}
	if gz.zr == nil {
		gz.zr, err = gzip.NewReader(gz.body)
		if err != nil {
			gz.zerr = err
			return 0, err
		}
	}
	return gz.zr.Read(p)
}

func (gz *http2gzipReader) Close() error {
	if err := gz.body.Close(); err != nil {
		return err
	}
	gz.zerr = fs.ErrClosed
	return nil
}

// A HTTP round tripper that automatically decompresses gzip content.
type gzip2HttpRoundTripper struct {
	transport http.RoundTripper
}

func (u *gzip2HttpRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := u.transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	if resp.Header.Get("Content-Encoding") == "gzip" {
		resp.Header.Del("Content-Encoding")

		if resp.Header.Get("Content-Length") != "" {
			defer resp.Body.Close()
			reader, err := gzip.NewReader(resp.Body)
			if err != nil {
				return nil, err
			}
			body, err := io.ReadAll(reader)
			if err != nil {
				return nil, fmt.Errorf("reading gzip body: %w", err)
			}
			resp.Header.Set("Content-Length", fmt.Sprintf("%d", len(body)))
			resp.ContentLength = int64(len(body))
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.Uncompressed = false
		} else {
			resp.ContentLength = -1
			resp.Uncompressed = true
			resp.Body = &http2gzipReader{body: resp.Body}
		}
	}

	return resp, nil
}

// recorderProxy is a server that communicates using HTTP over an underlying connection using [go-vcr/recorder]
// to record or playback interactions.
type recorderProxy struct {
	Log *slog.Logger

	// Panic specifies the function to call when the server panics while round-tripping a http request.
	// If nil, `panic` is used.
	Panic func(req *http.Request, msg string)

	// The recorder that will be used to record or replay interactions.
	Recorder *recorder.Recorder
}

func (p *recorderProxy) ServeConn(conn io.Writer, req *http.Request) {
	p.Log.Debug("recorderProxy: incoming request", "url", req.URL.String())

	resp, err := p.Recorder.RoundTrip(req)
	if err != nil {
		p.panic(req, fmt.Sprintf("%s %s: %s", req.Method, req.URL.String(), err.Error()))

		// report the error back to the client
		errorBody := fmt.Sprintf(`{"error":{"code":"%s"}}`, err.Error())
		resp = &http.Response{
			Status:        "400 Bad Request",
			StatusCode:    http.StatusBadRequest,
			Proto:         "HTTP/1.1",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        make(http.Header),
			Body:          io.NopCloser(strings.NewReader(errorBody)),
			ContentLength: int64(len(errorBody)),
			Request:       req,
		}
		resp.Header.Set("Content-Type", "application/json")
		resp.Header.Set("Content-Length", fmt.Sprintf("%d", len(errorBody)))
		resp.Header.Set("x-ms-error-code", fmt.Sprintf("recordingProxy: %s", err.Error()))
		if writeErr := resp.Write(conn); writeErr != nil {
			p.Log.Error("failed to write error response", "error", writeErr.Error())
		}

		return
	}

	// Always use chunked encoding for transferring the response back, which handles large response bodies, except in the
	// case of HEAD requests. The response for a HEAD request does not have a body and writing a chunked response would
	// cause the Content-Length header to be dropped, which would break things like the blob storage sdk which uses a HEAD
	// request during GetProperties. There, the lack of a Content-Length header in the response means the `ContentLength`
	// property of the properties in nil, making it impossible to determine the size of the blob without reading it.
	if req.Method != http.MethodHead {
		resp.TransferEncoding = []string{"chunked"}
	}

	err = resp.Write(conn)
	if err != nil {
		p.panic(req, err.Error())
	}
}

// panic calls the user-defined Panic function if set, otherwise the default panic function.
func (p *recorderProxy) panic(req *http.Request, msg string) {
	if p.Panic != nil {
		p.Panic(req, msg)
	} else {
		panic(msg)
	}
}

// Like http.Handler, except writing to an underlying network connection (io.Writer),
// instead of a http.ResponseWriter.
type httpHandler interface {
	ServeConn(w io.Writer, req *http.Request)
}

// connectHandler is a http.Handler server implementation that provides support for negotiating
// HTTPS connect and direct HTTP methods proxy protocols which is relayed to an underlying HttpHandler.
//
// HttpHandler can be set to an implementation that handles the HTTP requests, with the CONNECT handshake abstracted away.
type connectHandler struct {
	// TLS configuration that will be used for the TLS CONNECT tunnel.
	TLS *tls.Config

	// Log is the logger that will be used to log messages.
	Log *slog.Logger

	// The HTTP handler that will be used to handle the HTTP requests.
	HttpHandler httpHandler
}

func (p *connectHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	p.Log.Debug("connectHandler: incoming", "method", req.Method, "url", req.URL.String())

	if req.Method != http.MethodConnect {
		// Read the body before hijacking. Once it is consumed, the server may read ahead
		// on the connection, and only bytes read before the hijack are handed back.
		body, err := io.ReadAll(req.Body)
		if err != nil {
			panic(fmt.Errorf("reading proxied request body: %w", err))
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
	}

	conn, reader, err := p.hijack(w)
	if err != nil {
		panic(err)
	}

	// Handle HTTPS CONNECT
	if req.Method == http.MethodConnect {
		p.Log.Debug("connectHandler: CONNECT requested to ", "host", req.Host, "remoteAddr", req.RemoteAddr)
		p.connectThenServe(conn, req)
	} else { // Handle direct HTTP
		p.serveDirect(conn, reader, req)
	}
}

// hijack "hijacks" the client connection to get a TCP (or TLS) socket we can read
// and write arbitrary data to/from. The returned reader holds bytes the server already
// buffered; it must not be used to read from the connection again.
func (p *connectHandler) hijack(w http.ResponseWriter) (net.Conn, *bufio.Reader, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("http server doesn't support hijacking connection")
	}

	clientConn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, fmt.Errorf("http hijacking failed: %w", err)
	}

	return clientConn, rw.Reader, nil
}

// serveDirect serves plain HTTP proxy requests on a hijacked connection until the
// client closes it. Clients reuse keep-alive proxy connections for later requests,
// so serving only the first request would leave the next one waiting for a response.
func (p *connectHandler) serveDirect(conn net.Conn, buffered *bufio.Reader, req *http.Request) {
	defer conn.Close()

	var reader *bufio.Reader
	for {
		p.HttpHandler.ServeConn(conn, req)

		// Consume any unread body so the next request starts at a message boundary.
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
		if req.Close {
			return
		}

		if reader == nil {
			// Continue with the bytes the server buffered before the hijack, then the raw connection.
			pending, _ := buffered.Peek(buffered.Buffered())
			reader = bufio.NewReader(io.MultiReader(bytes.NewReader(bytes.Clone(pending)), conn))
		}

		next, err := http.ReadRequest(reader)
		if isClientClosed(err) {
			return
		}
		if err != nil {
			p.Log.Error("connectHandler failed to read HTTP request", "error", err.Error())
			return
		}

		// The request was read off the hijacked connection, so net/http does not answer an
		// Expect: 100-continue for it the way it does for the first request. Without the interim
		// response a client that waits for it stalls before sending its body.
		if wantsContinue(next) {
			if _, err := io.WriteString(conn, "HTTP/1.1 100 Continue\r\n\r\n"); err != nil {
				p.Log.Error("connectHandler failed to write 100-continue", "error", err.Error())
				return
			}
		}

		req = next
	}
}

// wantsContinue reports whether the proxy should answer the request with an interim
// 100 Continue. It mirrors the condition net/http applies to the first request: the
// expectation only exists in HTTP/1.1, and a request with no body has nothing to wait for.
func wantsContinue(req *http.Request) bool {
	return req.ProtoAtLeast(1, 1) &&
		req.ContentLength != 0 &&
		expectsContinue(req.Header)
}

// expectsContinue reports whether the Expect header names the 100-continue token. Like
// net/http, it reads the header as a comma-separated list, so a client that repeats the
// expectation in one value still gets the interim response.
func expectsContinue(h http.Header) bool {
	for _, value := range h.Values("Expect") {
		for token := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "100-continue") {
				return true
			}
		}
	}
	return false
}

// isClientClosed reports whether err indicates the client closed the connection.
func isClientClosed(err error) bool {
	if errors.Is(err, io.EOF) {
		return true
	}

	// errno 10054 is the Windows "connection reset by peer" error when the client closes the connection
	errno, ok := errors.AsType[syscall.Errno](err)
	return ok && errno == 10054
}

func (p *connectHandler) connectThenServe(clientConn net.Conn, connectReq *http.Request) {
	// Send an HTTP OK response back to the client; this initiates the CONNECT
	// tunnel. From this point on the client will assume it's connected directly
	// to the target.
	if _, err := clientConn.Write([]byte("HTTP/1.1 200 OK\r\n\r\n")); err != nil {
		panic(fmt.Sprintf("error writing status to client: %v", err))
	}

	// Calling tlsConn.Handshake is optional. It will automatically happen as part of the first request.
	tlsConn := tls.Server(clientConn, p.TLS)
	defer tlsConn.Close()

	// Create a buffered reader for the client connection so that we can use for http.
	connReader := bufio.NewReader(tlsConn)

	// Run the proxy in a loop until the client closes the connection.
	for {
		// Read an HTTP request from the client; the request is sent over TLS that
		// connReader is configured to serve.
		req, err := http.ReadRequest(connReader)
		if isClientClosed(err) {
			return
		}

		if err != nil {
			// Terminate the connection if we fail to read the request.
			p.Log.Error("connectHandler failed to read HTTP request", "error", err.Error())
			return
		}

		changeRequestToTarget(req, connectReq.Host)
		p.HttpHandler.ServeConn(tlsConn, req)

		// Always close the request body
		_ = req.Body.Close()
	}
}

// changeRequestToTarget modifies req to be re-routed to the given target;
// the target should be taken from the Host of the original tunnel (CONNECT)
// request.
func changeRequestToTarget(req *http.Request, targetHost string) {
	targetUrl := addrToUrl(targetHost)
	targetUrl.Path = req.URL.Path
	targetUrl.RawQuery = req.URL.RawQuery
	req.URL = targetUrl
	// Make sure this is unset for sending the request through a client
	req.RequestURI = ""
}

func addrToUrl(addr string) *url.URL {
	if !strings.HasPrefix(addr, "https") {
		addr = "https://" + addr
	}
	u, err := url.Parse(addr)
	if err != nil {
		panic(err)
	}

	return u
}
