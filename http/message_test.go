package httpinspector

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func markingConfig() Config {
	return Config{
		OnRequest: func(req *http.Request) error {
			req.Header.Del("X-Secret")
			return nil
		},
		OnResponse: func(resp *http.Response) error {
			resp.Header.Del("Server")
			return nil
		},
	}
}

// exchange passes requests and then responses through an inspected connection,
// step bytes at a time, and returns what came out. It waits longer for the
// first wantRequests and wantResponses bytes.
func exchange(t *testing.T, requests, responses string, step, wantRequests, wantResponses int) (string, string) {
	t.Helper()
	outer, inner := net.Pipe()
	defer outer.Close()
	conn := newInspectedConn(inner, markingConfig())
	defer conn.Close()

	send := func(w io.Writer, data string) {
		for len(data) > 0 {
			n := min(step, len(data))
			if _, err := io.WriteString(w, data[:n]); err != nil {
				t.Error(err)
				return
			}
			data = data[n:]
		}
	}
	receive := func(r net.Conn, want int) string {
		var out bytes.Buffer
		r.SetReadDeadline(time.Now().Add(5 * time.Second))
		io.CopyN(&out, r, int64(want))
		r.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
		io.Copy(&out, r)
		return out.String()
	}
	go send(outer, requests)
	gotRequests := receive(conn, wantRequests)
	go send(conn, responses)
	return gotRequests, receive(outer, wantResponses)
}

func TestMessages(t *testing.T) {
	page := strings.Repeat("0123456789abcdef", 4096)
	const get = "GET /%7Ea?b=c HTTP/1.1\r\nHost: site.i2p\r\nConnection: close\r\n"
	tests := []struct {
		name                string
		requests, responses string
		wantRequests        string
		wantResponses       string
	}{
		{
			name:          "page larger than one write",
			requests:      get + "X-Secret: 1\r\n\r\n",
			wantRequests:  get + "\r\n",
			responses:     "HTTP/1.1 200 OK\r\nContent-Length: 65536\r\nServer: x\r\n\r\n" + page,
			wantResponses: "HTTP/1.1 200 OK\r\nContent-Length: 65536\r\n\r\n" + page,
		},
		{
			name:          "every message of a connection",
			requests:      strings.Repeat("GET / HTTP/1.1\r\nHost: a\r\nX-Secret: 1\r\n\r\n", 3),
			wantRequests:  strings.Repeat("GET / HTTP/1.1\r\nHost: a\r\n\r\n", 3),
			responses:     strings.Repeat("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nServer: x\r\n\r\nok", 3),
			wantResponses: strings.Repeat("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok", 3),
		},
		{
			name:          "upload, and an interim response",
			requests:      "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 65536\r\n\r\n" + page + "DELETE /b HTTP/1.1\r\nHost: a\r\nX-Secret: 1\r\n\r\n",
			wantRequests:  "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 65536\r\n\r\n" + page + "DELETE /b HTTP/1.1\r\nHost: a\r\n\r\n",
			responses:     "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 204 No Content\r\nServer: x\r\n\r\nHTTP/1.1 200 OK\r\nServer: x\r\n\r\nuntil the end",
			wantResponses: "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 204 No Content\r\n\r\nHTTP/1.1 200 OK\r\n\r\nuntil the end",
		},
		{
			name:          "chunks",
			requests:      "PUT / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\n\r\nGET / HTTP/1.1\r\nHost: a\r\nX-Secret: 1\r\n\r\n",
			wantRequests:  "PUT / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\n\r\nGET / HTTP/1.1\r\nHost: a\r\n\r\n",
			responses:     "HTTP/1.1 200 OK\r\nTrailer: X-Sum\r\nTransfer-Encoding: chunked\r\n\r\nA;x=y\r\n0123\r\n6789\r\n0\r\nX-Sum: 1\r\n\r\nHTTP/1.1 200 OK\r\nContent-Length: 0\r\nServer: x\r\n\r\n",
			wantResponses: "HTTP/1.1 200 OK\r\nTrailer: X-Sum\r\nTransfer-Encoding: chunked\r\n\r\nA;x=y\r\n0123\r\n6789\r\n0\r\nX-Sum: 1\r\n\r\nHTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n",
		},
		{
			name:          "responses without a body",
			requests:      "HEAD / HTTP/1.1\r\nHost: a\r\n\r\nGET / HTTP/1.1\r\nHost: a\r\n\r\n",
			wantRequests:  "HEAD / HTTP/1.1\r\nHost: a\r\n\r\nGET / HTTP/1.1\r\nHost: a\r\n\r\n",
			responses:     "HTTP/1.1 200 OK\r\nContent-Length: 9\r\nServer: x\r\n\r\nHTTP/1.1 304 Not Modified\r\nServer: x\r\n\r\n",
			wantResponses: "HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nHTTP/1.1 304 Not Modified\r\n\r\n",
		},
		{
			name:          "WebSocket",
			requests:      "GET / HTTP/1.1\r\nHost: a\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n",
			wantRequests:  "GET / HTTP/1.1\r\nHost: a\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n",
			responses:     "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nServer: x\r\nUpgrade: websocket\r\n\r\nHTTP/1.1 frame",
			wantResponses: "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\nHTTP/1.1 frame",
		},
		{
			name:          "not HTTP",
			requests:      "\x16\x03\x01hello\r\n\r\n",
			wantRequests:  "\x16\x03\x01hello\r\n\r\n",
			responses:     "SSH-2.0-x\r\n",
			wantResponses: "SSH-2.0-x\r\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, step := range []int{1, 7, 1000, 1 << 20} {
				if step == 1 && len(tt.requests+tt.responses) > 5000 {
					continue
				}
				requests, responses := exchange(t, tt.requests, tt.responses, step, len(tt.wantRequests), len(tt.wantResponses))
				if requests != tt.wantRequests {
					t.Errorf("%d bytes at a time: requests are %.300q", step, requests)
				}
				if responses != tt.wantResponses {
					t.Errorf("%d bytes at a time: responses are %.300q", step, responses)
				}
			}
		})
	}
}

// TestMessagesAfterUpgrade verifies that requests aren't parsed after the
// connection was upgraded.
func TestMessagesAfterUpgrade(t *testing.T) {
	outer, inner := net.Pipe()
	defer outer.Close()
	conn := newInspectedConn(inner, markingConfig())
	defer conn.Close()
	outer.SetDeadline(time.Now().Add(5 * time.Second))
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	buf := make([]byte, 1024)
	go io.WriteString(outer, "GET / HTTP/1.1\r\nHost: a\r\nUpgrade: x\r\n\r\n")
	if _, err := conn.Read(buf); err != nil {
		t.Fatal(err)
	}
	go io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: x\r\n\r\n")
	if _, err := outer.Read(buf); err != nil {
		t.Fatal(err)
	}
	go io.WriteString(outer, "GET incomplete")
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(buf[:n]); got != "GET incomplete" {
		t.Errorf("got %q", got)
	}
}

// TestInspectorWithServer verifies that a client gets whole pages from a
// server behind an Inspector.
func TestInspectorWithServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "x")
		body, _ := io.ReadAll(r.Body)
		w.Write(body)
	})}
	go server.Serve(New(listener, markingConfig()))
	defer server.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	for _, size := range []int{10, 5000, 300000} {
		page := strings.Repeat("x", size)
		resp, err := client.Post("http://"+listener.Addr().String(), "text/plain", bufio.NewReader(strings.NewReader(page)))
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(got) != page {
			t.Errorf("got %d of %d bytes, error %v", len(got), size, err)
		}
		if resp.Header.Get("Server") != "" {
			t.Error("response modification not applied")
		}
	}
}
