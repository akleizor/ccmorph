package ops

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/netroute"
)

// #563: the join this pin exercised is the one home now — these rows are
// what util's listings rely on: a versioned base in either case gets no
// second /v1, a bare or trailing-slash base gains its first.
func TestAPIURLAddsV1OnlyToAnUnversionedBase(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func TestProviderModelServedCoversTiersDiscoveredAndUnprobed(t *testing.T) {
	t.Parallel()
	probed := map[string]int64{
		"claude-alpha-high": 1000000,
		"gemini-beta-low":   1000000,
	}
	misses := map[string]string{"claude-unsizeable": "2026-12-10"}
	for _, c := range []struct {
		want       string
		discovered map[string]int64
		misses     map[string]string
		rc         Served
	}{
		{"opus", nil, nil, ServedYes},
		{"sonnet[1m]", probed, nil, ServedYes},
		{"claude-alpha-high", probed, nil, ServedYes},
		{"claude-alpha-high[1m]", probed, nil, ServedYes},
		{"claude-unsizeable", probed, misses, ServedYes},
		{"claude-alpha", probed, misses, ServedYes},
		{"claude-absent", probed, misses, ServedNo},
		{"claude-alpha-high", nil, nil, ServedUnknown},
		{"", probed, nil, ServedUnknown},
	} {
		if got := ProviderModelServed(c.want, c.discovered, c.misses); got != c.rc {
			t.Errorf("ProviderModelServed(%q, %v, %v) = %d, want %d", c.want, c.discovered, c.misses, got, c.rc)
		}
	}

	// Bare base id matches both discovered and miss effort-suffixed entries.
	discovered := map[string]int64{"gemini-4-neon-high": 1000000}
	missVariants := map[string]string{"claude-sonnet-5-5-low": "no size"}
	for _, want := range []string{"gemini-4-neon", "claude-sonnet-5-5", "gemini-4-neon-high"} {
		if got := ProviderModelServed(want, discovered, missVariants); got != ServedYes {
			t.Fatalf("ProviderModelServed(%q) = %v, want ServedYes", want, got)
		}
	}
	if got := ProviderModelServed("unknown-model", discovered, missVariants); got != ServedNo {
		t.Fatalf("ProviderModelServed(unknown-model) = %v, want ServedNo", got)
	}
}

func TestEffectiveACWFollowsTheEnginesOrder(t *testing.T) {
	t.Parallel()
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

// TestFetchLoopbackNoproxyArgs pins #1243: loopback targets (127/8, ::1,
// localhost) always dial direct under an ambient proxy, while non-loopback
// gateways keep their proxy route.
func TestFetchLoopbackNoproxyArgs(t *testing.T) {
	for _, k := range []string{"all_proxy", "ALL_PROXY", "http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY"} {
		t.Setenv(k, "http://127.0.0.1:1")
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	for _, base := range []string{
		"http://127.0.0.1:4100",
		"http://127.42.0.1:4100",
		"http://[::1]:4100",
		"http://localhost:4100",
		"https://localhost.:4100",
	} {
		u, err := url.Parse(listingURL(base))
		if err != nil {
			t.Fatalf("loopback base %q: %v", base, err)
		}
		if proxy, err := netroute.Resolve(nil, os.Getenv, &url.URL{Scheme: u.Scheme, Host: u.Host}); err != nil || proxy != nil {
			t.Errorf("loopback base %q: proxy %v err %v, want a direct dial", base, proxy, err)
		}
	}
	for _, base := range []string{
		"https://gateway.example.invalid",
		"http://10.0.0.5:8080",
	} {
		u, err := url.Parse(listingURL(base))
		if err != nil {
			t.Fatalf("non-loopback base %q: %v", base, err)
		}
		if proxy, err := netroute.Resolve(nil, os.Getenv, &url.URL{Scheme: u.Scheme, Host: u.Host}); err != nil || proxy == nil {
			t.Errorf("non-loopback base %q: proxy %v err %v, want the ambient proxy", base, proxy, err)
		}
	}
}

func TestIsLoopbackURLMatchesNetroute(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"http://127.0.0.1.", "http://localhost.", "http://127.0.0.1", "ftp://localhost", "%"} {
		u, err := url.Parse(raw)
		want := err == nil && (u.Scheme == "http" || u.Scheme == "https") && netroute.Loopback(u)
		if got := IsLoopbackURL(raw); got != want {
			t.Errorf("IsLoopbackURL(%q) = %t, want %t", raw, got, want)
		}
	}
}

// TestFetchModelsBypassesAmbientProxyForLoopback proves end to end with real
// curl that ModelsAnswerWhy reaches a loopback bridge directly under hostile
// all_proxy/http_proxy and sends nothing (neither request nor bridge key) to
// the proxy (#1243).
func TestFetchModelsBypassesAmbientProxyForLoopback(t *testing.T) {
	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()

	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "bridge-secret-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gemini-4-carbon-low","object":"model"}]}`))
	}))
	defer bridge.Close()

	for _, k := range []string{"all_proxy", "ALL_PROXY", "http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY"} {
		t.Setenv(k, proxy.URL)
	}
	body, status, why, ok := ModelsAnswerWhy(bridge.URL, "bridge-secret-key")
	if !ok || !strings.Contains(body, "gemini-4-carbon-low") {
		t.Fatalf("ModelsAnswerWhy against loopback bridge under all_proxy: ok=%v status=%d why=%q body=%q", ok, status, why, body)
	}
	if hits := proxyHits.Load(); hits != 0 {
		t.Fatalf("ambient proxy received %d request(s) meant for loopback bridge (leaking bridge key)", hits)
	}
}
