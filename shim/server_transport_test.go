package shim

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestServerTransportSelectsLoopbackClient(t *testing.T) {
	transport := &serverTransport{loopback: &http.Client{}, remote: &http.Client{}}
	for _, tc := range []struct {
		target string
		want   *http.Client
	}{
		{"http://LOCALHOST:8080", transport.loopback},
		{"http://localhost.:8080", transport.loopback},
		{"http://127.0.0.2:8080", transport.loopback},
		{"https://api.example.com", transport.remote},
	} {
		t.Run(tc.target, func(t *testing.T) {
			if got := transport.clientFor(tc.target); got != tc.want {
				t.Errorf("clientFor(%q) = %p, want %p", tc.target, got, tc.want)
			}
		})
	}
}

func TestServerTransportBoundsAndHTTP11(t *testing.T) {
	s := NewServer("https://gateway.example")
	for name, c := range map[string]*http.Client{"remote": s.transport.remote, "loopback": s.transport.loopback} {
		tr := c.Transport.(*http.Transport)
		if tr.ForceAttemptHTTP2 {
			t.Errorf("%s transport ForceAttemptHTTP2 = true, want false", name)
		}
		if tr.TLSHandshakeTimeout != maxConnectTimeout {
			t.Errorf("%s TLSHandshakeTimeout = %v, want %v", name, tr.TLSHandshakeTimeout, maxConnectTimeout)
		}
	}

	s.transport.Stall = 4 * time.Second
	s.setClients()
	if got := s.transport.remote.Transport.(*http.Transport).TLSHandshakeTimeout; got != 4*time.Second {
		t.Errorf("custom stall TLSHandshakeTimeout = %v, want 4s", got)
	}

	target, _ := url.Parse("https://gateway.example")
	paid := newPaidProxy(target, nil, 0, &TicketAllowance{}).Transport.(*http.Transport)
	if paid.ForceAttemptHTTP2 {
		t.Error("paid forwarder ForceAttemptHTTP2 = true, want false")
	}
	if paid.TLSHandshakeTimeout != maxConnectTimeout {
		t.Errorf("paid forwarder TLSHandshakeTimeout = %v, want %v", paid.TLSHandshakeTimeout, maxConnectTimeout)
	}
}

type blackHoleConn struct {
	net.Conn
	drop   *atomic.Bool
	closed chan struct{}
	once   sync.Once
}

func (c *blackHoleConn) Read(p []byte) (int, error) {
	if c.drop.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Read(p)
}

func (c *blackHoleConn) Write(p []byte) (int, error) {
	if c.drop.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *blackHoleConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func TestServerTransportBlackHoledPooledConnRecovers(t *testing.T) {
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","type":"message"}`))
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	s := NewServer("https://upstream.test")
	s.setClients()
	defer s.CloseIdleConnections()

	var dials atomic.Int32
	var drop atomic.Bool
	tr := s.transport.remote.Transport.(*http.Transport)
	tr.Proxy = nil
	baseTLS := upstream.Client().Transport.(*http.Transport).TLSClientConfig
	tr.TLSClientConfig = &tls.Config{RootCAs: baseTLS.RootCAs, ServerName: "127.0.0.1"}
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, upstream.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		if dials.Add(1) == 1 {
			return &blackHoleConn{Conn: conn, drop: &drop, closed: make(chan struct{})}, nil
		}
		return conn, nil
	}

	call := func() int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-6","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		s.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := call(); code != http.StatusOK {
		t.Fatalf("warmup request = %d, want 200", code)
	}
	drop.Store(true)
	s.transport.Stall = 250 * time.Millisecond
	if code := call(); code != http.StatusGatewayTimeout {
		t.Fatalf("black-holed request = %d, want 504", code)
	}
	s.transport.Stall = 0
	if code := call(); code != http.StatusOK {
		t.Fatalf("recovery request = %d, want 200", code)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials = %d, want 2 (dead HTTP/2 conn discarded on stall)", got)
	}
}
