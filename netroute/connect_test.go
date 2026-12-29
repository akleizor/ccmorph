package netroute

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"
)

func TestDialConnectSuccess(t *testing.T) {
	const (
		target = "example.test:8443"
		reply  = "tunnel bytes"
	)
	for _, secure := range []bool{false, true} {
		name := "HTTP"
		if secure {
			name = "HTTPS"
		}
		t.Run(name, func(t *testing.T) {
			requests := make(chan *http.Request, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hijacker, ok := w.(http.Hijacker)
				if !ok {
					t.Errorf("CONNECT used %s, want HTTP/1.1", r.Proto)
					w.WriteHeader(http.StatusHTTPVersionNotSupported)
					return
				}
				requests <- r
				c, _, err := hijacker.Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n"+reply)
				// Accept tunnel data after setup completes.
				_, _ = io.Copy(c, c)
			}))
			if secure {
				server.EnableHTTP2 = true
				server.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
				server.StartTLS()
			} else {
				server.Start()
			}
			defer server.Close()
			proxy := urlOf(t, server.URL)
			proxy.User = url.UserPassword("user", "pass")
			cfg := server.Client().Transport.(*http.Transport).TLSClientConfig
			if secure {
				_, err := DialConnect(t.Context(), proxy, target, nil, time.Second)
				var unknown x509.UnknownAuthorityError
				if !errors.As(err, &unknown) {
					t.Fatalf("untrusted proxy: got %v, want unknown CA", err)
				}
				cfg.ServerName = "must-not-overwrite.test"
				cfg.NextProtos = []string{"h2", "http/1.1"}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c, err := DialConnect(ctx, proxy, target, cfg, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			cancel()
			if err := c.SetDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			r := <-requests
			if r.Method != http.MethodConnect || r.Host != target || r.RequestURI != target || r.Header.Get("Proxy-Authorization") != "Basic dXNlcjpwYXNz" || r.Header.Get("Authorization") != "" {
				t.Fatalf("CONNECT request = %s %s, host %s, headers %v", r.Method, r.RequestURI, r.Host, r.Header)
			}
			if secure {
				if got := r.TLS.NegotiatedProtocol; got != "http/1.1" {
					t.Fatalf("CONNECT negotiated ALPN %q, want http/1.1", got)
				}
				if cfg.ServerName != "must-not-overwrite.test" || !slices.Equal(cfg.NextProtos, []string{"h2", "http/1.1"}) {
					t.Fatal("DialConnect modified the caller's TLS config")
				}
			}
			if _, err := io.WriteString(c, "ping"); err != nil {
				t.Fatal(err)
			}
			b := make([]byte, len(reply)+len("ping"))
			if _, err := io.ReadFull(c, b); err != nil || string(b) != reply+"ping" {
				t.Fatalf("tunnel read = %q, %v", b, err)
			}
		})
	}
}

func TestBufferedConnCloseWrite(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	deadline := time.Now().Add(defaultConnectTimeout)
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := peer.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(peer, "reply"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	if _, err := br.Peek(len("reply")); err != nil {
		t.Fatal(err)
	}
	wrapped := WithBufferedRead(conn, br)
	cw, ok := wrapped.(interface{ CloseWrite() error })
	if !ok {
		t.Fatalf("%T does not expose CloseWrite", wrapped)
	}
	if err := cw.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if n, err := peer.Read(b[:]); n != 0 || err != io.EOF {
		t.Fatalf("peer read = %d, %v; want 0, EOF", n, err)
	}
	if _, err := io.WriteString(peer, " after EOF"); err != nil {
		t.Fatal(err)
	}
	const want = "reply after EOF"
	var reply [len(want)]byte
	if _, err := io.ReadFull(wrapped, reply[:]); err != nil || string(reply[:]) != want {
		t.Fatalf("read after CloseWrite = %q, %v; want %q", reply, err, want)
	}
}

func TestDialConnectRefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusProxyAuthRequired)
		w.(http.Flusher).Flush()
		// Refusal must not depend on receiving the body.
		<-r.Context().Done()
	}))
	defer server.Close()
	c, err := DialConnect(t.Context(), urlOf(t, server.URL), "example.test:443", nil, time.Second)
	if c != nil {
		c.Close()
		t.Fatal("received a connection despite proxy refusal")
	}
	var refusal *ConnectError
	if !errors.As(err, &refusal) || refusal.StatusCode != http.StatusProxyAuthRequired || refusal.Status != "407 Proxy Authentication Required" {
		t.Fatalf("refusal = %v, want typed 407", err)
	}
}

func TestDialConnectInterruptsProxyRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		want    error
	}{
		{"cancel", time.Second, context.Canceled},
		{"timeout", 50 * time.Millisecond, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			closed := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.want == context.Canceled {
					cancel()
				}
				<-r.Context().Done()
				close(closed)
			}))
			defer server.Close()
			c, err := DialConnect(ctx, urlOf(t, server.URL), "example.test:443", nil, tc.timeout)
			if c != nil {
				c.Close()
			}
			if c != nil || !errors.Is(err, tc.want) {
				t.Fatalf("DialConnect = %v, %v; want nil, %v", c, err, tc.want)
			}
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("upstream socket did not close after interrupted CONNECT")
			}
		})
	}
}
