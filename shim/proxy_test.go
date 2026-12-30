package shim

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// noSocketListener is the listener a test's shim is built with: nothing here
// serves it, so no port is needed.
type noSocketListener struct{}

func (noSocketListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (noSocketListener) Close() error              { return nil }
func (noSocketListener) Addr() net.Addr            { return &net.TCPAddr{} }

// configured builds a shim from getenv without binding its port.
func configured(t *testing.T, target string, getenv func(string) string) *Server {
	t.Helper()
	old := listenFn
	listenFn = func(_, _ string) (net.Listener, error) { return noSocketListener{}, nil }
	t.Cleanup(func() { listenFn = old })
	srv, _, err := Listen(Hooks{}, Options{Target: target}, getenv)
	if err != nil {
		t.Fatal(err)
	}
	s, ok := srv.Handler.(*Server)
	if !ok {
		t.Fatalf("Listen's handler is %T, not a *Server", srv.Handler)
	}
	return s
}

// recordDials captures every address a transport tries to reach, then fails
// the dial: the route a call takes is the address asked for.
func recordDials(t *testing.T, tr *http.Transport) func() []string {
	t.Helper()
	var mu sync.Mutex
	var dials []string
	old := tr.DialContext
	tr.DialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
		mu.Lock()
		dials = append(dials, addr)
		mu.Unlock()
		return nil, errors.New("test dial")
	}
	t.Cleanup(func() { tr.DialContext = old })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), dials...)
	}
}

func noAmbientProxy(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
		t.Setenv(k, "")
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
}

// The profile's CCMORPH_UPSTREAM_PROXY reaches the shim's environment; the
// session's own calls must dial through it, or a native gateway this process
// cannot reach starts and then fails every request (GH-580).
func TestShimDialsTheUpstreamThroughTheProfileProxy(t *testing.T) {
	noAmbientProxy(t)
	s := configured(t, "http://gateway.lan:8443", func(k string) string {
		if k == "CCMORPH_UPSTREAM_PROXY" {
			return "http://bridge.invalid:3128"
		}
		return ""
	})
	dials := recordDials(t, s.transport.remote.Transport.(*http.Transport))

	rec := httptest.NewRecorder()
	// Origin-form, as a client sends to the shim: an absolute target would make
	// RequestURI absolute too, which the shim does not accept from a client.
	s.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/complete", strings.NewReader("{}")))
	if got := dials(); len(got) != 1 || got[0] != "bridge.invalid:3128" {
		t.Fatalf("the session's request dialed %v; want the profile proxy (upstream %v, answer %d: %s)",
			got, s.transport.Upstream, rec.Code, rec.Body.String())
	}
}

// The profile's explicit route wins over an inherited NO_PROXY exemption: a
// reviewer whose environment listed its upstream still routed through the
// profile's bridge, never directly to an address it could not reach.
func TestShimTakesTheProfileProxyOverInheritedNoProxy(t *testing.T) {
	for _, c := range []struct{ name, target, noProxy string }{
		{"hostname", "http://gateway.lan:8443", "gateway.lan"},
		{"private range", "http://10.0.0.5:8443", "10.0.0.0/8"},
		{"star", "http://gateway.lan:8443", "*"},
	} {
		t.Run(c.name, func(t *testing.T) {
			noAmbientProxy(t)
			t.Setenv("NO_PROXY", c.noProxy)
			s := configured(t, c.target, func(k string) string {
				if k == "CCMORPH_UPSTREAM_PROXY" {
					return "http://bridge.invalid:3128"
				}
				return ""
			})
			dials := recordDials(t, s.transport.remote.Transport.(*http.Transport))

			s.ServeHTTP(httptest.NewRecorder(),
				httptest.NewRequest("POST", "/v1/complete", strings.NewReader("{}")))
			if got := dials(); len(got) != 1 || got[0] != "bridge.invalid:3128" {
				t.Fatalf("NO_PROXY=%q: a gateway dialed %v; want the profile's bridge", c.noProxy, got)
			}
		})
	}
}

// Loopback is the exemption that stays under the profile's route: a proxy
// cannot reach this machine's 127.0.0.1.
func TestShimNeverSendsALoopbackTargetThroughTheProfileProxy(t *testing.T) {
	noAmbientProxy(t)
	t.Setenv("NO_PROXY", "*")
	s := configured(t, "http://127.0.0.1:8443", func(k string) string {
		if k == "CCMORPH_UPSTREAM_PROXY" {
			return "http://bridge.invalid:3128"
		}
		return ""
	})
	dials := recordDials(t, s.transport.loopback.Transport.(*http.Transport))

	s.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest("POST", "/v1/complete", strings.NewReader("{}")))
	if got := dials(); len(got) != 1 || got[0] != "127.0.0.1:8443" {
		t.Fatalf("a loopback target dialed %v; want it directly", got)
	}
}

// The knob is parsed once when the shim starts, so a malformed value leaves
// the environment's own resolution standing instead of failing the session.
func TestShimTakesOnlyAParsableUpstreamProxy(t *testing.T) {
	s := configured(t, "http://gateway.lan:8443", func(k string) string {
		if k == "CCMORPH_UPSTREAM_PROXY" {
			return "gateway.lan:3128" // no scheme: not a proxy the translator could use either
		}
		return ""
	})
	if s.transport.Upstream != nil {
		t.Fatalf("an unparsable knob became the upstream route: %v", s.transport.Upstream)
	}
}

// The reviewer's real request at the managed launch boundary: the profile names
// a bridge and the environment inherits a NO_PROXY exemption for the upstream.
// The request must still leave through the bridge and return the upstream's
// answer, not dial the unreachable upstream directly.
func TestReviewerRequestPassesThroughTheProfileBridgeDespiteNoProxy(t *testing.T) {
	for _, c := range []struct{ name, target, noProxy string }{
		{"hostname exempted", "http://gateway.lan:8080", "gateway.lan"},
		{"private range exempted", "http://10.0.0.5:8080", "10.0.0.0/8"},
	} {
		t.Run(c.name, func(t *testing.T) {
			noAmbientProxy(t)
			t.Setenv("NO_PROXY", c.noProxy)
			t.Setenv("no_proxy", "")

			// The bridge is a loopback HTTP proxy: it answers the absolute-form
			// request the shim sends for an http:// upstream, so no upstream dial
			// ever happens outside this test.
			bridgeLn, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { bridgeLn.Close() })
			type arrival struct{ method, url, body string }
			arrivals := make(chan arrival, 4)
			go func() {
				for {
					conn, err := bridgeLn.Accept()
					if err != nil {
						return
					}
					go func(conn net.Conn) {
						defer conn.Close()
						req, err := http.ReadRequest(bufio.NewReader(conn))
						if err != nil {
							return
						}
						body, _ := io.ReadAll(req.Body)
						req.Body.Close()
						arrivals <- arrival{req.Method, req.URL.String(), string(body)}
						const answer = `{"type":"message","id":"msg_review","role":"assistant","model":"claude-sonnet-5","content":[{"type":"text","text":"bridge answer"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
						fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(answer), answer)
					}(conn)
				}
			}()

			srv, shimLn, err := Listen(Hooks{}, Options{Port: 0, Target: c.target}, func(k string) string {
				if k == "CCMORPH_UPSTREAM_PROXY" {
					return "http://" + bridgeLn.Addr().String()
				}
				return ""
			})
			if err != nil {
				t.Fatal(err)
			}
			go srv.Serve(shimLn)
			t.Cleanup(func() { srv.Close() })

			client := &http.Client{Transport: &http.Transport{Proxy: nil}}
			req, err := http.NewRequest("POST", "http://"+shimLn.Addr().String()+"/v1/messages",
				strings.NewReader(`{"model":"claude-sonnet-5","max_tokens":16,"messages":[{"role":"user","content":"review the change"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "bridge answer") {
				t.Fatalf("reviewer request = %d %q; want the bridge's answer", resp.StatusCode, body)
			}
			select {
			case got := <-arrivals:
				if got.method != http.MethodPost || got.url != c.target+"/v1/messages" || !strings.Contains(got.body, "review the change") {
					t.Fatalf("bridge saw %+v; want the reviewer's POST", got)
				}
			default:
				t.Fatal("the reviewer request never reached the configured bridge")
			}
		})
	}
}
