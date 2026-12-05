package util

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/akleizor/ccmorph/ctxwindow"
)

// #563: the join this pin exercised is the one home now — these rows are
// what util's listings rely on: a versioned base in either case gets no
// second /v1, a bare or trailing-slash base gains its first.
func TestAPIURLAddsV1OnlyToAnUnversionedBase(t *testing.T) {
	for base, want := range map[string]string{
		"https://provider.invalid/api/v4": "https://provider.invalid/api/v4/models",
		"https://provider.invalid/api/V4": "https://provider.invalid/api/V4/models",
		"https://provider.invalid/":       "https://provider.invalid/v1/models",
	} {
		if got := ctxwindow.APIURL(base, "/v1/models"); got != want {
			t.Errorf("ctxwindow.APIURL(%q) = %q, want %q", base, got, want)
		}
	}
}

func TestListingsAreUndisguisedOnEntry(t *testing.T) {
	got := undisguise(`{"data":[{"id":"claude-fable-5-dd-los-6-tpg","display_name":"x"},{"id":"claude-opus-5"}]}`)
	for _, want := range []string{`"id":"gpt-6-sol"`, `"id":"claude-opus-5"`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	if strings.Contains(got, "-dd-") {
		t.Errorf("a disguise survived: %s", got)
	}
}

func TestModelServedRulesBeforeAnyRequest(t *testing.T) {
	for _, c := range []struct {
		want, typ, base string
		rc              Served
	}{
		{"opus", "apikey", "https://gw.invalid", 0},
		{"claude-x[1M]", "sub", "", 0},
		{"gpt-6", "sub", "", 1},
		{"claude-x", "provider", "", 1},
		{"gpt-6", "provider", "", 2},
		{"gpt-6", "apikey", "https://gw.invalid", 2}, // no key: cannot tell
	} {
		if rc := ModelServed(c.want, c.typ, c.base, "", ""); rc != c.rc {
			t.Errorf("%+v: got %d", c, rc)
		}
	}
}

func TestEffectiveACWFollowsTheEnginesOrder(t *testing.T) {
	for _, c := range []struct{ env, saved, derived, want string }{
		{"50000", "300000", "784000", "100000"}, // env is clamped, not dropped
		{"1e5", "", "", "100000"},
		{"junk", "300000", "784000", "300000"}, // invalid env falls through
		{"", "", "784000", "784000"},
		{"", "", "", ""},
	} {
		if got := EffectiveACW(c.env, c.saved, c.derived); got != c.want {
			t.Errorf("%+v: got %q", c, got)
		}
	}
	for in, want := range map[string]string{"99999999999999999999": "1000000", "50000": "100000", "2000000": "1000000", "700000": "700000"} {
		if got := ClampACW(in); got != want {
			t.Errorf("clamp %s: got %s", in, got)
		}
	}
}

// #1229: a probe of a knob profile asks the route the profile's own session
// follows. The knob reaches curl on its stdin config, and netroute.Exempt
// keeps loopback and NO_PROXY direct — reachRoute's rule, so a proxy never
// stands between this machine and itself (#580).
func TestProbeListingViaTakesTheProfilesRoute(t *testing.T) {
	// The route is the subject, so the ambient one is pinned here (#774): an
	// inherited NO_PROXY would exempt every base and test nothing.
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	var mu sync.Mutex
	var proxied, direct []string
	directGW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		direct = append(direct, r.URL.String())
		mu.Unlock()
		w.Write([]byte(`{"data":[{"id":"direct-1"}]}`))
	}))
	defer directGW.Close()
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proxied = append(proxied, r.Header.Get("x-api-key")+" "+r.URL.String())
		mu.Unlock()
		w.Write([]byte(`{"data":[{"id":"proxied-1"}]}`))
	}))
	defer bridge.Close()
	seen := func(who []string) []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), who...)
	}

	knobbed := "http://gw.proxy.invalid:9443"

	// The knob's route: the bridge is asked for the gateway's absolute URL —
	// curl's proxied shape — and the direct stub stays idle.
	body, code, why := ProbeListingVia(knobbed, "k-1", bridge.URL)
	if code != "200" || body != `{"data":[{"id":"proxied-1"}]}` || why != "" {
		t.Errorf("through the knob: body=%q code=%q why=%q", body, code, why)
	}
	if got := seen(proxied); len(got) != 1 || got[0] != "k-1 "+knobbed+"/v1/models?limit=1000" {
		t.Errorf("bridge saw %v", got)
	}
	if got := seen(direct); len(got) != 0 {
		t.Errorf("the direct route was asked anyway: %v", got)
	}
	proxied, direct = nil, nil

	// Loopback is exempt: a proxy cannot serve this machine's own 127.0.0.1,
	// so the probe goes direct.
	body, code, _ = ProbeListingVia(directGW.URL, "k-2", bridge.URL)
	if code != "200" || !strings.Contains(body, "direct-1") {
		t.Errorf("loopback base: body=%q code=%q", body, code)
	}
	if got := seen(proxied); len(got) != 0 {
		t.Errorf("the bridge carried a loopback probe: %v", got)
	}

	// NO_PROXY is exempt too: with the gateway out of reach on its own the
	// probe falls silent with its cause, and the bridge hears nothing of it.
	t.Setenv("NO_PROXY", "*")
	body, code, why = ProbeListingVia(knobbed, "k-3", bridge.URL)
	if code != "000" || body != "" {
		t.Errorf("NO_PROXY base: body=%q code=%q", body, code)
	}
	if why == "" {
		t.Error("a silent probe owes its cause in plain words")
	}
	if got := seen(proxied); len(got) != 0 {
		t.Errorf("NO_PROXY was not honoured: the bridge saw %v", got)
	}
}
