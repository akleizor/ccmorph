package store

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestNativeReq(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			if r.Header.Get("x-api-key") != "k1" || r.Header.Get("anthropic-version") != "2023-06-01" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"claude-fable-5-dd-los-6.5-tpg"}]}`)
		case "/auth":
			_, _ = io.WriteString(w, r.Header.Get("Authorization"))
		case "/redir":
			w.Header().Set("Location", "/v1/models")
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Redirect is not followed.
	res := NativeReq{URL: srv.URL + "/redir", Connect: time.Second, Window: 2 * time.Second}.Do(context.Background())
	if !res.Answered || res.Status != http.StatusFound {
		t.Fatalf("redir = %+v", res)
	}

	// Basic auth from URL userinfo (including spelled password with '/').
	host := strings.TrimPrefix(srv.URL, "http://")
	authRes := NativeReq{
		URL:     "http://alice:p/ss@" + host + "/auth",
		Connect: time.Second,
		Window:  2 * time.Second,
	}.Do(context.Background())
	if !authRes.Answered || authRes.Status != 200 || !strings.HasPrefix(string(authRes.Body), "Basic ") {
		t.Fatalf("spelled auth = %+v body=%q", authRes, string(authRes.Body))
	}

	// Invalid URLs fail cleanly.
	for _, bad := range []string{"not-a-url", "ftp://example.com", "http://", "http://user@"} {
		r := NativeReq{URL: bad, Connect: time.Second, Window: time.Second}.Do(context.Background())
		if r.Err == nil || r.Answered {
			t.Fatalf("bad URL %q: %+v", bad, r)
		}
	}

	// parseSpelledEndpoint handles user-only info too.
	if u := parseSpelledEndpoint("https://user@" + host + "/x"); u == nil || u.User.Username() != "user" {
		t.Fatalf("parseSpelledEndpoint user-only = %v", u)
	}

	// envGetenv honors strip list.
	t.Setenv("CCMORPH_TEST_ENV_STRIP", "val")
	if got := envGetenv(nil)("CCMORPH_TEST_ENV_STRIP"); got != "val" {
		t.Fatalf("unstripped = %q", got)
	}
	if got := envGetenv([]string{"CCMORPH_TEST_ENV_STRIP"})("CCMORPH_TEST_ENV_STRIP"); got != "" {
		t.Fatalf("stripped = %q", got)
	}
	if got := envGetenv([]string{"OTHER"})("CCMORPH_TEST_ENV_STRIP"); got != "val" {
		t.Fatalf("other stripped = %q", got)
	}
}

func TestNativeReqTunnelAndRedaction(t *testing.T) {
	// Start a target HTTP server and a CONNECT proxy that either tunnels or refuses.
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "tunneled-ok")
	}))
	defer target.Close()

	refuse := false
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			_, _ = io.WriteString(w, "direct-proxy")
			return
		}
		if refuse {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		dst, err := net.DialTimeout("tcp", r.Host, time.Second)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			dst.Close()
			return
		}
		defer conn.Close()
		defer dst.Close()
		_, _ = fmt.Fprint(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go func() {
			_, _ = io.Copy(dst, buf)
		}()
		_, _ = io.Copy(conn, dst)
	}))
	defer proxySrv.Close()

	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL.User = url.UserPassword("puser", "ppass")

	// Direct proxy transport (Tunnel: false) against non-loopback-exempted explicit Via.
	// Use a real HTTP target address on 127.0.0.1 with Tunnel: true via connectDialer directly.
	targetAddr := strings.TrimPrefix(target.URL, "http://")
	dial := connectDialer(proxyURL, 2*time.Second)
	c, err := dial(context.Background(), "tcp", targetAddr)
	if err != nil {
		t.Fatalf("connectDialer ok: %v", err)
	}
	_, _ = fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", targetAddr)
	raw, _ := io.ReadAll(c)
	c.Close()
	if !strings.Contains(string(raw), "tunneled-ok") {
		t.Fatalf("tunneled body = %q", string(raw))
	}

	// Refused CONNECT yields *tunnelRefused implementing TunnelRefused().
	refuse = true
	if _, err := dial(context.Background(), "tcp", targetAddr); err == nil {
		t.Fatal("expected tunnel refusal")
	} else {
		var tr *tunnelRefused
		if !errors.As(err, &tr) || !tr.TunnelRefused() || !strings.Contains(tr.Error(), "403") {
			t.Fatalf("unexpected tunnel error: %v", err)
		}
		if rerr := redactURLError(err, proxyURL, true); !errors.As(rerr, &tr) {
			t.Fatalf("redactURLError dropped tunnelRefused: %v", rerr)
		}
	}

	// bufferedConn reads buffered bytes first.
	p1, p2 := net.Pipe()
	defer p1.Close()
	defer p2.Close()
	bc := &bufferedConn{Conn: p1, r: bufio.NewReader(strings.NewReader("abc"))}
	buf := make([]byte, 3)
	if n, err := bc.Read(buf); err != nil || string(buf[:n]) != "abc" {
		t.Fatalf("bufferedConn = %q %v", string(buf[:n]), err)
	}

	// redactURLError strips credentials and preserves ViaProxy/Unwrap.
	u, err := url.Parse("https://bob:testpass99@gw.invalid:8443/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	baseErr := &url.Error{Op: "Get", URL: u.String(), Err: errors.New("boom bob testpass99")}
	rerr := redactURLError(baseErr, u, true)
	if strings.Contains(rerr.Error(), "testpass99") || strings.Contains(rerr.Error(), "bob") {
		t.Fatalf("redacted error leaked credentials: %s", rerr.Error())
	}
	var re *redactedError
	if !errors.As(rerr, &re) || !re.ViaProxy() || re.Unwrap() == nil {
		t.Fatalf("redactedError metadata lost: %#v", rerr)
	}

	// Closed port NativeReq returns Answered=false.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	ln.Close()
	if res := (NativeReq{URL: "http://" + closedAddr, Connect: time.Second, Window: 2 * time.Second}).Do(context.Background()); res.Answered || res.Err == nil {
		t.Fatalf("closed NativeReq = %+v, want unanswered error", res)
	}
}
