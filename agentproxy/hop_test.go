package agentproxy

import (
	"net/http"
	"net/url"
	"testing"
)

// The edge intercepts api.anthropic.com whole, but the route adapter behind it
// serves model traffic only: it answers the control plane's /v1/code/* with
// 403 Request not allowed, which killed every Remote Control host at once
// (ccmorph#1386). Model traffic must keep its route hop; everything else must
// take the machine's own egress.
func TestTheRouteHopCarriesModelTrafficOnly(t *testing.T) {
	route, err := url.Parse("http://127.0.0.1:54340")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:18444")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "localhost,127.0.0.1")
	t.Setenv("no_proxy", "")

	for _, c := range []struct {
		name string
		path string
		want string
	}{
		{"a turn keeps the route", "/v1/messages", "127.0.0.1:54340"},
		{"a streaming turn keeps the route", "/v1/messages?beta=true", "127.0.0.1:54340"},
		{"registration leaves the route", "/v1/code/agent-proxy/standalone", "127.0.0.1:18444"},
		{"worker events leave the route", "/v1/code/sessions/cse_1/worker/events", "127.0.0.1:18444"},
		{"oauth leaves the route", "/api/oauth/claude_cli/roles", "127.0.0.1:18444"},
		{"counting tokens is not a turn", "/v1/messages/count_tokens", "127.0.0.1:54340"},
	} {
		u, err := url.Parse("https://api.anthropic.com" + c.path)
		if err != nil {
			t.Fatal(err)
		}
		req := &http.Request{URL: u, Header: http.Header{}}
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
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	u, err := url.Parse("https://api.anthropic.com/v1/code/agent-proxy/standalone")
	if err != nil {
		t.Fatal(err)
	}
	got, err := hopFor(route, &http.Request{URL: u, Header: http.Header{}})
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("hop = %v, want a direct dial", got)
	}
}

// No upstream means no edge routing at all: the proxy dials as it always did.
func TestNoUpstreamMeansNoHop(t *testing.T) {
	u, err := url.Parse("https://api.anthropic.com/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	got, err := hopFor(nil, &http.Request{URL: u, Header: http.Header{}})
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("hop = %v, want nil", got)
	}
}

// Upstream is the session's ambient HTTPS_PROXY, not a profile's explicit
// bridge knob, so NO_PROXY keeps its ordinary client exemption here.
func TestHopForHonorsAmbientNoProxy(t *testing.T) {
	route, err := url.Parse("http://127.0.0.1:54340")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("NO_PROXY", "api.anthropic.com")
	t.Setenv("no_proxy", "")
	u, err := url.Parse("https://api.anthropic.com/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	got, err := hopFor(route, &http.Request{URL: u, Header: http.Header{}})
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("hop = %v, want direct dial when NO_PROXY lists target", got)
	}
}
