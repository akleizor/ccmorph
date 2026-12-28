package cli

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// stubProxy is a loopback forward proxy for tests that exercise a non-loopback
// gateway route without a real network. It answers plain HTTP proxy requests
// and CONNECT tunnels, and records every request it carries (for a tunnel, the
// request inside it, with its Host restored to the CONNECT target).
type stubProxy struct {
	URL  string
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []*http.Request
	// connects records the Proxy-Authorization of each CONNECT, keyed in order.
	connects []string
	answer   func(req *http.Request) (int, string, bool) // status, body, hang
}

func (p *stubProxy) Requests() []*http.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*http.Request(nil), p.reqs...)
}

func (p *stubProxy) Connects() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.connects...)
}

func (p *stubProxy) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reqs, p.connects = nil, nil
}

func (p *stubProxy) record(r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reqs = append(p.reqs, r.Clone(r.Context()))
}

// newStubProxy starts a loopback forward proxy. answer returns the status and
// body for each request; status -1 answers nothing at all (the connection is
// held open silently until the client gives up), and hang holds the connection
// open after the headers. A nil answer replies 200 with {"data":[]}.
func newStubProxy(t *testing.T, answer func(req *http.Request) (status int, body string, hang bool)) *stubProxy {
	t.Helper()
	if answer == nil {
		answer = func(*http.Request) (int, string, bool) { return 200, `{"data":[]}`, false }
	}
	p := &stubProxy{answer: answer}
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	p.URL = p.srv.URL
	t.Cleanup(p.srv.Close)
	return p
}

func (p *stubProxy) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.mu.Lock()
		p.connects = append(p.connects, r.Header.Get("Proxy-Authorization"))
		p.mu.Unlock()
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprint(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		if buf.Reader.Buffered() > 0 {
			conn = &bufferedConn{Conn: conn, r: buf.Reader}
		}
		br := bufio.NewReader(conn)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		req.URL.Scheme = "http"
		req.URL.Host = r.Host
		p.record(req)
		status, body, hang := p.answer(req)
		if status < 0 {
			holdSilent(conn)
			return
		}
		writeStubHTTP(conn, status, body, hang)
		return
	}
	p.record(r)
	status, body, hang := p.answer(r)
	if status < 0 {
		if c, ok := w.(http.Hijacker); ok {
			if conn, _, err := c.Hijack(); err == nil {
				holdSilent(conn)
				return
			}
		}
		holdSilent(w)
		return
	}
	writeStubHTTP(w, status, body, hang)
}

func writeStubHTTP(w io.Writer, status int, body string, hang bool) {
	if status == 0 {
		status = 200
	}
	reason := http.StatusText(status)
	if reason == "" {
		reason = "Status"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "HTTP/1.1 %d %s\r\n", status, reason)
	fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	b.WriteString("Connection: close\r\n\r\n")
	b.WriteString(body)
	if _, err := io.WriteString(w, b.String()); err != nil {
		return
	}
	if hang {
		if c, ok := w.(net.Conn); ok {
			_, _ = io.Copy(io.Discard, c)
		}
	}
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// silentLoopback starts a loopback listener that accepts connections and never
// writes a byte, so a probe to it is silent until its bound ends. It returns
// the listener's host and port.
func silentLoopback(t *testing.T) (host, port string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() })
		}
	}()
	host, port, _ = net.SplitHostPort(l.Addr().String())
	return host, port
}

// closedLoopback returns a loopback base URL on a port that was just free and
// is now closed, so a dial to it is refused at once.
func closedLoopback(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return "http://" + addr
}

func holdSilent(w io.Writer) {
	if c, ok := w.(net.Conn); ok {
		_, _ = io.Copy(io.Discard, c)
	}
}
