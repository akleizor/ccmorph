package netroute

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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
				requests <- r
				c, _, err := w.(http.Hijacker).Hijack()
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
			if secure && cfg.ServerName != "must-not-overwrite.test" {
				t.Fatal("DialConnect modified the caller's TLS config")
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
