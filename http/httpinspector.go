// Package httpinspector provides HTTP traffic inspection and modification capabilities
// by wrapping the standard net.Listener interface.
package httpinspector

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
)

// Common errors returned by the inspector.
var (
	ErrInvalidModification = errors.New("invalid HTTP message modification")
	ErrMalformedHTTP       = errors.New("malformed HTTP message")
	ErrClosedInspector     = errors.New("inspector is closed")
)

// RequestCallback is called for each HTTP request intercepted. It gets the
// request without its body, which is passed on as it is.
type RequestCallback func(*http.Request) error

// ResponseCallback is called for each HTTP response intercepted. It gets the
// response without its body, which is passed on as it is.
type ResponseCallback func(*http.Response) error

// Config contains configuration options for the HTTP inspector.
type Config struct {
	OnRequest  RequestCallback  // Called for each request
	OnResponse ResponseCallback // Called for each response
}

// DefaultRequestCallback is a no-op request callback.
func DefaultRequestCallback(*http.Request) error { return nil }

// DefaultResponseCallback is a no-op response callback.
func DefaultResponseCallback(*http.Response) error { return nil }

// DefaultConfig returns a Config with reasonable defaults.
func DefaultConfig() Config {
	return Config{
		OnRequest:  DefaultRequestCallback,
		OnResponse: DefaultResponseCallback,
	}
}

// Inspector wraps a net.Listener to provide HTTP traffic inspection.
type Inspector struct {
	listener net.Listener
	config   Config
	closed   bool
	mu       sync.RWMutex // Protects closed field
}

// New creates a new Inspector wrapping the provided listener.
func New(listener net.Listener, config Config) *Inspector {
	return &Inspector{
		listener: listener,
		config:   config,
	}
}

// Accept implements the net.Listener Accept method.
func (i *Inspector) Accept() (net.Conn, error) {
	i.mu.RLock()
	if i.closed {
		i.mu.RUnlock()
		return nil, ErrClosedInspector
	}
	i.mu.RUnlock()

	conn, err := i.listener.Accept()
	if err != nil {
		return nil, err
	}

	return newInspectedConn(conn, i.config), nil
}

// Close implements the net.Listener Close method.
func (i *Inspector) Close() error {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.closed {
		return ErrClosedInspector
	}

	i.closed = true
	return i.listener.Close()
}

// Addr implements the net.Listener Addr method.
func (i *Inspector) Addr() net.Addr {
	return i.listener.Addr()
}

// inspectedConn wraps a net.Conn to provide HTTP inspection. Requests are read
// from the connection and responses are written to it.
type inspectedConn struct {
	net.Conn
	readMu    sync.Mutex
	writeMu   sync.Mutex
	requests  *messageFilter
	responses *messageFilter
	pending   []byte // read from the connection, but not by the caller yet
	readErr   error

	mu      sync.Mutex // protects methods and raw
	methods []string   // of the requests without a response
	raw     bool       // the connection no longer carries HTTP
}

func newInspectedConn(conn net.Conn, config Config) *inspectedConn {
	c := &inspectedConn{Conn: conn}
	c.requests = &messageFilter{isHTTP: isRequest, rewrite: func(head []byte) ([]byte, body, error) {
		return c.rewriteRequest(head, config.OnRequest)
	}}
	c.responses = &messageFilter{isHTTP: isResponse, rewrite: func(head []byte) ([]byte, body, error) {
		return c.rewriteResponse(head, config.OnResponse)
	}}
	return c
}

// Read implements the net.Conn Read method with HTTP inspection.
func (c *inspectedConn) Read(b []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()

	if len(b) == 0 {
		return 0, nil
	}
	for len(c.pending) == 0 {
		if c.readErr != nil {
			return 0, c.readErr
		}
		buf := make([]byte, max(len(b), 4096))
		n, err := c.Conn.Read(buf)
		if n > 0 {
			if c.isRaw() {
				c.requests.passThrough()
			}
			c.pending, c.readErr = c.requests.filter(buf[:n])
		}
		if len(c.pending) == 0 && err != nil {
			return 0, err
		}
	}
	n := copy(b, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

// Write implements the net.Conn Write method with HTTP inspection.
func (c *inspectedConn) Write(b []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	out, err := c.responses.filter(b)
	if len(out) > 0 {
		if _, err := c.Conn.Write(out); err != nil {
			return 0, err
		}
	}
	if err != nil {
		return 0, err
	}
	return len(b), nil
}

func (c *inspectedConn) isRaw() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.raw
}

// rewriteRequest applies the request callback to the head of a request.
func (c *inspectedConn) rewriteRequest(head []byte, callback RequestCallback) ([]byte, body, error) {
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(head)))
	if err != nil {
		return nil, body{}, fmt.Errorf("%w: %v", ErrMalformedHTTP, err)
	}
	length, trailer, before := req.ContentLength, trailerNames(req.Trailer), req.URL.String()
	chunked := isChunked(req.TransferEncoding)
	req.Body = http.NoBody
	if callback != nil {
		if err := callback(req); err != nil {
			return nil, body{}, fmt.Errorf("request modification failed: %w", err)
		}
	}
	c.mu.Lock()
	c.methods = append(c.methods, req.Method)
	c.mu.Unlock()

	uri := req.RequestURI
	if req.URL.String() != before {
		uri = req.URL.RequestURI()
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "%s %s HTTP/%d.%d\r\n", req.Method, uri, req.ProtoMajor, req.ProtoMinor)
	if req.Host != "" {
		fmt.Fprintf(&out, "Host: %s\r\n", req.Host)
	}
	writeHeader(&out, req.Header, chunked, trailer)
	if chunked {
		return out.Bytes(), body{kind: bodyChunked}, nil
	}
	return out.Bytes(), body{kind: bodyLength, length: length}, nil
}

// rewriteResponse applies the response callback to the head of a response.
func (c *inspectedConn) rewriteResponse(head []byte, callback ResponseCallback) ([]byte, body, error) {
	c.mu.Lock()
	method := ""
	if len(c.methods) > 0 {
		method = c.methods[0]
	}
	c.mu.Unlock()

	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(head)), &http.Request{Method: method})
	if err != nil {
		return head, body{kind: bodyUntilClose}, nil
	}
	length, trailer := resp.ContentLength, trailerNames(resp.Trailer)
	chunked := isChunked(resp.TransferEncoding)
	resp.Body = http.NoBody
	if callback != nil {
		if err := callback(resp); err != nil {
			return nil, body{}, fmt.Errorf("response modification failed: %w", err)
		}
	}

	var out bytes.Buffer
	fmt.Fprintf(&out, "HTTP/%d.%d %s\r\n", resp.ProtoMajor, resp.ProtoMinor, resp.Status)
	writeHeader(&out, resp.Header, chunked, trailer)

	status := resp.StatusCode
	raw := status == http.StatusSwitchingProtocols || method == http.MethodConnect && status/100 == 2
	c.mu.Lock()
	if len(c.methods) > 0 && (status >= 200 || raw) {
		c.methods = c.methods[1:]
	}
	c.raw = c.raw || raw
	c.mu.Unlock()

	switch {
	case raw:
		return out.Bytes(), body{kind: bodyUntilClose}, nil
	case method == http.MethodHead, status < 200, status == http.StatusNoContent, status == http.StatusNotModified:
		return out.Bytes(), body{kind: bodyLength}, nil
	case chunked:
		return out.Bytes(), body{kind: bodyChunked}, nil
	case length < 0:
		return out.Bytes(), body{kind: bodyUntilClose}, nil
	}
	return out.Bytes(), body{kind: bodyLength, length: length}, nil
}

func isChunked(encoding []string) bool {
	return len(encoding) > 0 && encoding[0] == "chunked"
}

func trailerNames(trailer http.Header) string {
	return strings.Join(slices.Sorted(maps.Keys(trailer)), ", ")
}

// writeHeader writes a header and the empty line after it. net/http removes
// Transfer-Encoding and Trailer from the headers it parses, so a chunked
// message gets them again.
func writeHeader(out *bytes.Buffer, header http.Header, chunked bool, trailer string) {
	if chunked {
		header.Set("Transfer-Encoding", "chunked")
		if trailer != "" {
			header.Set("Trailer", trailer)
		}
	}
	header.Write(out)
	out.WriteString("\r\n")
}

// isRequest reports whether data starts with an HTTP method, or could with
// more data.
func isRequest(data []byte) (match, more bool) {
	for i, b := range data {
		if b == ' ' && i > 0 {
			return true, false
		}
		if b < 'A' || b > 'Z' || i == maxMethodSize {
			return false, false
		}
	}
	return false, true
}

// isResponse reports whether data starts with an HTTP status line, or could
// with more data.
func isResponse(data []byte) (match, more bool) {
	const version = "HTTP/1."
	if len(data) < len(version) {
		return false, strings.HasPrefix(version, string(data))
	}
	return strings.HasPrefix(string(data), version), false
}
