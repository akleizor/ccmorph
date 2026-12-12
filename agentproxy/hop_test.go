package agentproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/netroute"
)

// decided hands the hop the request as the transport sees it, carrying the
// decision its sender made before any route rewrote the URL (forward): the
// same context value failClosed.RoundTrip reads.
func decided(r *http.Request, d *decision) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ctxKey{}, d))
}

// hopRequest is one outbound request with the decision it carries.
func hopRequest(t *testing.T, raw string, d *decision) *http.Request {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return decided(&http.Request{URL: u, Header: http.Header{}}, d)
}

func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
}

// The edge intercepts api.anthropic.com whole, but the route adapter behind it
// serves model traffic only: it answers the control plane's /v1/code/* with
// 403 Request not allowed, which killed every Remote Control host at once
// (ccmorph#1386). Model traffic must keep its route hop; everything else must
// take the machine's own egress. The hop reads the decision the request was
// given (the agent proxy's own here), never the path left on the wire.
func TestTheRouteHopCarriesModelTrafficOnly(t *testing.T) {
	route, err := url.Parse("http://127.0.0.1:54340")
	if err != nil {
		t.Fatal(err)
	}
	clearProxyEnv(t)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:18444")
	t.Setenv("NO_PROXY", "localhost,127.0.0.1")

	for _, c := range []struct {
		name string
		path string
		turn bool
		want string
	}{
		{"a turn keeps the route", "/v1/messages", true, "127.0.0.1:54340"},
		{"a streaming turn keeps the route", "/v1/messages?beta=true", true, "127.0.0.1:54340"},
		{"registration leaves the route", "/v1/code/agent-proxy/standalone", false, "127.0.0.1:18444"},
		{"worker events leave the route", "/v1/code/sessions/cse_1/worker/events", false, "127.0.0.1:18444"},
		{"oauth leaves the route", "/api/oauth/claude_cli/roles", false, "127.0.0.1:18444"},
		{"counting tokens is not a turn", "/v1/messages/count_tokens", true, "127.0.0.1:54340"},
	} {
		req := hopRequest(t, "https://api.anthropic.com"+c.path, &decision{inference: c.turn})
		got, err := hopFor(route, req)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got == nil || got.Host != c.want {
			t.Fatalf("%s: hop = %v, want %s", c.name, got, c.want)
		}
	}
}

// With no egress configured the control plane still leaves the route: a direct
// dial is the operator's choice, and the route answering 403 for it is not.
func TestTheControlPlaneLeavesTheRouteWithNoEgress(t *testing.T) {
	route, err := url.Parse("http://127.0.0.1:54340")
	if err != nil {
		t.Fatal(err)
	}
	clearProxyEnv(t)
	got, err := hopFor(route, hopRequest(t, "https://api.anthropic.com/v1/code/agent-proxy/standalone", &decision{edge: &edgeState{}}))
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("hop = %v, want a direct dial", got)
	}
}

// No upstream means no edge routing at all: the proxy dials as it always did.
func TestNoUpstreamMeansNoHop(t *testing.T) {
	got, err := hopFor(nil, hopRequest(t, "https://api.anthropic.com/v1/messages", &decision{edge: &edgeState{inference: true}}))
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("hop = %v, want nil", got)
	}
}

// The transport is handed the URL join puts on the wire (proxy.go route,
// edge.go route). An endpoint whose base carries a path -- https://gw.example/
// anthropic, http://gw.lan:4000/v1 -- must not read as the control plane, and
// neither must a control-plane request whose own path reads like a turn. The
// same /v1/messages turn on http://10.0.0.5:8080 and on
// http://10.0.0.5:8080/v1/p answers the same hop. HTTP_PROXY differs from
// HTTPS_PROXY, so the two branches are told apart without a dial.
func TestTheHopFollowsTheDecisionNotThePathOnTheWire(t *testing.T) {
	clearProxyEnv(t)
	t.Setenv("HTTPS_PROXY", "http://egress.test:8080")
	t.Setenv("HTTP_PROXY", "http://plain.test:8081")
	via := netroute.HTTPSProxy(os.Getenv)
	if via == nil || via.Host != "egress.test:8080" {
		t.Fatalf("the caller-real upstream is %v, want egress.test:8080", via)
	}

	for _, c := range []struct {
		name string
		d    *decision
		want string
	}{
		{"the edge's model turn", &decision{edge: &edgeState{inference: true}}, "egress.test:8080"},
		{"the agent proxy's model turn", &decision{inference: true}, "egress.test:8080"},
		{"the edge's control plane", &decision{edge: &edgeState{}}, "plain.test:8081"},
	} {
		hops := map[string]string{}
		for _, base := range []string{"http://10.0.0.5:8080", "http://10.0.0.5:8080/v1/p"} {
			b, err := url.Parse(base)
			if err != nil {
				t.Fatal(err)
			}
			u := join(b, &url.URL{Path: "/v1/messages"})
			got, err := hopFor(via, decided(&http.Request{URL: u, Header: http.Header{}}, c.d))
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if got == nil {
				hops[base] = "<direct>"
				continue
			}
			hops[base] = got.Host
		}
		const plain = "http://10.0.0.5:8080"
		const withPath = "http://10.0.0.5:8080/v1/p"
		if hops[plain] != hops[withPath] {
			t.Errorf("%s: the endpoint's own path flipped the hop: %s vs %s", c.name, hops[plain], hops[withPath])
		}
		for _, base := range []string{plain, withPath} {
			if hops[base] != c.want {
				t.Errorf("%s on %s: hop = %s, want %s", c.name, base, hops[base], c.want)
			}
		}
	}
}

// Both callers build Options.Upstream as netroute.HTTPSProxy(os.Getenv)
// (edgemain.go, cli/agentproxy.go): the route endpoint is the request's
// destination, never its hop, so a hand-made route URL proves nothing about
// what production sends. With the caller's own upstream, an https destination
// answers the same hop from either branch -- Upstream is HTTPS_PROXY, which is
// why #1389 moved no https traffic -- and a plain-HTTP destination is where
// they really differ: a model turn keeps Upstream, the control plane follows
// HTTP_PROXY.
func TestTheCallersUpstreamIsTheRouteHop(t *testing.T) {
	clearProxyEnv(t)
	t.Setenv("HTTPS_PROXY", "http://egress.test:8080")
	t.Setenv("HTTP_PROXY", "http://plain.test:8081")
	upstream := netroute.HTTPSProxy(os.Getenv)
	if upstream == nil || upstream.Host != "egress.test:8080" {
		t.Fatalf("Options.Upstream = %v, want egress.test:8080", upstream)
	}

	for _, c := range []struct {
		name, url string
		d         *decision
		want      string
	}{
		{"a turn on an https destination", "https://api.anthropic.com/v1/messages", &decision{edge: &edgeState{inference: true}}, "egress.test:8080"},
		{"a turn on a plain endpoint with a path", "http://10.0.0.5:8080/v1/p/v1/messages", &decision{edge: &edgeState{inference: true}}, "egress.test:8080"},
		{"the control plane on https", "https://api.anthropic.com/v1/code/agent-proxy/standalone", &decision{edge: &edgeState{}}, "egress.test:8080"},
		{"the control plane on plain http", "http://10.0.0.5:8080/v1/p/v1/code/sessions", &decision{edge: &edgeState{}}, "plain.test:8081"},
	} {
		got, err := hopFor(upstream, hopRequest(t, c.url, c.d))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got == nil || got.Host != c.want {
			t.Errorf("%s: hop = %v, want %s", c.name, got, c.want)
		}
	}
}

// proxyStub is one stand-in hop: it records what reached it and answers 200.
type proxyStub struct {
	*httptest.Server
	mu   sync.Mutex
	seen []string
}

func newProxyStub(t *testing.T) *proxyStub {
	t.Helper()
	s := &proxyStub{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.seen = append(s.seen, r.Method+" "+r.URL.String())
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *proxyStub) hits() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen...)
}

func (s *proxyStub) reset() {
	s.mu.Lock()
	s.seen = nil
	s.mu.Unlock()
}

// The agent proxy judges a turn where the session's own base path is still
// trimmed (forward), and that judgement must ride the outbound request to the
// hop: the pick's route rewrite, or an Origin with a path, must not turn a
// model turn into the control plane. Run through the proxy's real transport,
// with Options.Upstream built the way a caller builds it, and the two branches
// as two stand-in hops.
func TestTheAgentProxyRecordsItsInferenceFlagForTheHop(t *testing.T) {
	const origin = "http://gateway.test/anthropic"
	route, plain := newProxyStub(t), newProxyStub(t)
	clearProxyEnv(t)
	t.Setenv("HTTPS_PROXY", route.URL)
	t.Setenv("HTTP_PROXY", plain.URL)

	ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	o, err := url.Parse(origin)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Start(ca, Options{Dir: filepath.Join(t.TempDir(), "agents"), Logf: t.Logf,
		Origin: o, Upstream: netroute.HTTPSProxy(os.Getenv)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{}}
	addr := "http://127.0.0.1:" + itoa(p.Port())

	for _, c := range []struct {
		name, path string
		hop, other *proxyStub
	}{
		{"a model turn keeps the route hop", "/v1/messages", route, plain},
		{"the control plane leaves it", "/v1/code/agent-proxy/standalone", plain, route},
	} {
		c.hop.reset()
		c.other.reset()
		resp, err := client.Post(addr+c.path, "application/json", strings.NewReader(`{"model":"m"}`))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", c.name, resp.StatusCode)
		}
		if hits := c.hop.hits(); len(hits) != 1 || hits[0] != "POST "+origin+c.path {
			t.Errorf("%s: the hop it was owed saw %v, want one POST %s", c.name, c.hop.hits(), origin+c.path)
		}
		if hits := c.other.hits(); len(hits) != 0 {
			t.Errorf("%s: the other hop saw %v", c.name, hits)
		}
	}
}
