package netroute

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms") {
		if gorace != "" {
			gorace += " "
		}
		os.Setenv("GORACE", gorace+"atexit_sleep_ms=0")
	}
	os.Exit(m.Run())
}

func urlOf(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("bad test URL %q: %v", raw, err)
	}
	return u
}

func reqOf(t *testing.T, raw string) *http.Request {
	t.Helper()
	req, err := http.NewRequest("GET", raw, nil)
	if err != nil {
		t.Fatalf("bad test request %q: %v", raw, err)
	}
	return req
}

func TestParse(t *testing.T) {
	for _, c := range []struct{ knob, want string }{
		{"", ""},
		{"   ", ""},
		{"http://bridge.test:3128", "http://bridge.test:3128"},
		{" http://bridge.test:3128 ", "http://bridge.test:3128"}, // the conf's trailing space is no proxy it names
		{"127.0.0.1:3128", ""}, // no scheme: unparsable, as it always was
		{"://bad", ""},
		{"http://proxy:bad-port", ""},  // a port Go refuses and no reading recovers
		{"http://[::1", ""},            // an unclosed host
		{"http://:3128", ""},           // a port with no host dials this machine, not a proxy
		{"http://user:pw@:3128", ""},   // nor does userinfo make a hostless authority usable
		{"http://user:p^ss@:3128", ""}, // recovery must not invent a host either
		{"not a url", ""},
	} {
		got := Parse(c.knob)
		if c.want == "" {
			if got != nil {
				t.Errorf("Parse(%q) = %v, want no proxy", c.knob, got)
			}
			continue
		}
		if got == nil || got.String() != c.want {
			t.Errorf("Parse(%q) = %v, want %s", c.knob, got, c.want)
		}
	}
}

// An operator pastes a proxy password with a space, '/', '?', '#', '^', '%' or a
// brace; Go's parser refuses it mid-authority and #65's --print-config still has
// to show the proxy cut to its host. One resolver recovers the spelling the
// probes dial and the translator is handed, so neither falls back to the
// environment while the other takes the knob (GH-580 review).
func TestParseRecoversAPastedUserinfo(t *testing.T) {
	for _, c := range []struct{ name, knob, wantHost, wantUser, wantPass string }{
		{"caret", "http://alice:p^ss@proxy:3128?token=qq", "proxy:3128", "alice", "p^ss"},
		{"space", "http://alice:p ss@proxy:3128?token=qq", "proxy:3128", "alice", "p ss"},
		{"brace", "http://alice:{{PASSWORD_x}}@proxy:3128?token=qq", "proxy:3128", "alice", "{{PASSWORD_x}}"},
		{"empty user", "http://:p^ss@proxy:3128", "proxy:3128", "", "p^ss"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := Parse(c.knob)
			if got == nil {
				t.Fatalf("Parse(%q) = nil; a pasted userinfo inside the authority still names the host after the last @", c.knob)
			}
			if got.Host != c.wantHost {
				t.Fatalf("Parse(%q).Host = %q, want %q", c.knob, got.Host, c.wantHost)
			}
			if got.User == nil || got.User.Username() != c.wantUser {
				t.Fatalf("Parse(%q).User = %v, want username %q", c.knob, got.User, c.wantUser)
			}
			if pass, _ := got.User.Password(); pass != c.wantPass {
				t.Fatalf("Parse(%q).User password = %q, want %q", c.knob, pass, c.wantPass)
			}
			// The recovered spelling is handed to the translator, whose parser
			// is Go's own: it must parse back to the same route.
			back, err := url.Parse(got.String())
			if err != nil || back.Host != c.wantHost {
				t.Fatalf("Parse(%q).String() = %q, does not parse back to %q: %v", c.knob, got, c.wantHost, err)
			}
		})
	}
}

// An '@' after a path, query or fragment may belong to that path or query value,
// not to proxy userinfo: reading it as userinfo would invent a destination no
// part of the knob names as a host. The resolver refuses to guess and leaves the
// call to the environment, the same fallback an unusable knob always had.
func TestParseRejectsAnAtOutsideTheAuthority(t *testing.T) {
	// A query value that itself holds an '@' (built here so no literal address
	// sits in the source): the parser rejects the port, and reading the text
	// after the last '@' as the host would route to a name the knob never gives
	// as a host.
	queryAt := "http://proxy.invalid:bad-port/?tag=" + "someone" + "@" + "other.invalid:3128"
	for _, c := range []struct{ name, knob string }{
		{"query value names a host", queryAt},
		{"password with a slash", "http://alice:pa/ss@proxy:3128?token=qq"},
		{"password with a question mark", "http://alice:pa?ss@proxy:3128?token=qq"},
		{"password with a hash", "http://alice:pa#ss@proxy:3128?token=qq"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := Parse(c.knob); got != nil {
				t.Fatalf("Parse(%q) = %v; an '@' outside the authority is ambiguous and must fall back", c.knob, got)
			}
		})
	}
}

// A profile's explicit route wins over an inherited NO_PROXY exemption: the
// reviewers' managed launch carried NO_PROXY for its upstream and the profile
// named a bridge, and netroute.Proxy used to dial direct and fail with no
// route to host. Loopback is the one exemption that stays: a proxy cannot
// reach this machine's 127.0.0.1.
func TestProxyTakesTheProfilesRouteUnlessLoopback(t *testing.T) {
	via := urlOf(t, "http://bridge.test:3128")
	for _, c := range []struct {
		name, target, noProxy string
		wantVia               bool
	}{
		{"a remote gateway takes the profile's proxy", "https://gateway.lan/v1/messages", "", true},
		{"loopback never takes a proxy", "http://127.0.0.1:4000/v1/messages", "", false},
		{"localhost never takes a proxy", "http://localhost:4000/v1/messages", "", false},
		{"an IPv6 loopback never takes a proxy", "http://[::1]:4000/v1/messages", "", false},
		{"a scoped IPv6 loopback never takes a proxy", "http://[::1%25lo0]:4000/v1/messages", "", false},
		{"NO_PROXY's host does not bypass the profile's proxy", "http://gateway.lan:8080/v1/models", "gateway.lan", true},
		{"NO_PROXY's IDN entry does not bypass the profile's proxy", "https://xn--bcher-kva.example/v1/models", "bücher.example", true},
		{"NO_PROXY's punycode entry does not bypass the profile's proxy", "https://bücher.example/v1/models", "xn--bcher-kva.example", true},
		{"NO_PROXY's domain entry never matches an IP literal", "http://192.168.1.10/v1/models", "10", true},
		{"NO_PROXY's leading dot does not bypass the profile's proxy", "https://api.gateway.lan/v1/models", ".lan", true},
		{"NO_PROXY's bare host does not bypass the profile's proxy", "https://api.gateway.lan/v1/models", "gateway.lan", true},
		{"NO_PROXY's other host leaves the route alone", "https://gateway.lan/v1/models", "other.lan", true},
		{"NO_PROXY's port does not bypass the profile's proxy", "https://gateway.lan:8443/v1/models", "gateway.lan:443", true},
		{"NO_PROXY's own port does not bypass the profile's proxy", "https://gateway.lan:8443/v1/models", "gateway.lan:8443", true},
		{"NO_PROXY's star does not bypass the profile's proxy", "https://gateway.lan/v1/models", "*", true},
		{"NO_PROXY's CIDR does not bypass the profile's proxy", "http://10.1.2.3/v1/models", "10.0.0.0/8", true},
		{"NO_PROXY's CIDR leaves another range alone", "http://192.168.1.9/v1/models", "10.0.0.0/8", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("NO_PROXY", c.noProxy)
			t.Setenv("no_proxy", "")
			got, err := Proxy(via, reqOf(t, c.target))
			if err != nil {
				t.Fatal(err)
			}
			if c.wantVia {
				if got == nil || got.String() != via.String() {
					t.Fatalf("Proxy = %v, want the profile's %s", got, via)
				}
				return
			}
			if got != nil {
				t.Fatalf("Proxy = %v, want a direct dial", got)
			}
		})
	}
}

// Ordinary clients without a profile route keep the ambient contract: NO_PROXY
// still sends a listed host direct, and loopback is always direct. Ambient
// proxies remain governed by the environment's resolution.
func TestGenericClientExemptionsStillRouteDirect(t *testing.T) {
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, "")
	}
	t.Setenv("HTTPS_PROXY", "http://ambient.test:3128")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "gateway.lan")
	t.Setenv("no_proxy", "")

	if got, err := EnvProxy(reqOf(t, "http://127.0.0.1:4000/v1/models")); err != nil || got != nil {
		t.Fatalf("EnvProxy(loopback) = (%v, %v), want a direct dial", got, err)
	}
	if got, err := EnvProxy(reqOf(t, "https://other.lan/v1/models")); err != nil || got == nil || got.String() != "http://ambient.test:3128" {
		t.Fatalf("EnvProxy(other host) = (%v, %v), want the ambient proxy", got, err)
	}
	if got, err := EnvProxy(reqOf(t, "https://gateway.lan/v1/models")); err != nil || got != nil {
		t.Fatalf("EnvProxy(NO_PROXY-listed host) = (%v, %v), want a direct dial", got, err)
	}
	req := reqOf(t, "https://gateway.lan/v1/models")
	want, _ := http.ProxyFromEnvironment(req)
	got, err := Proxy(nil, req)
	if err != nil || (got == nil) != (want == nil) || (got != nil && got.String() != want.String()) {
		t.Fatalf("Proxy(nil) = (%v, %v), want http.ProxyFromEnvironment's (%v)", got, err, want)
	}
	if !Exempt(urlOf(t, "https://gateway.lan/v1/models")) || !Exempt(urlOf(t, "http://127.0.0.1:4000/v1/models")) {
		t.Fatal("Exempt lost its ambient meaning (NO_PROXY or loopback)")
	}
}

func TestLoopbackHostAudit36M2(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost": true, "LOCALHOST": true, "localhost.": true,
		"127.0.0.1": true, "127.0.0.2": true, "::1": true, "::1%lo0": true,
		"::ffff:127.0.0.1": true,
		"":                 false, "api.example.com": false, "192.168.1.1": false,
	} {
		if got := LoopbackHost(host); got != want {
			t.Errorf("LoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

// Loopback answers only the loopback question: an inherited NO_PROXY list,
// "*" included, never changes it.
func TestLoopbackIgnoresNoProxy(t *testing.T) {
	for _, noProxy := range []string{"", "gateway.lan", "*"} {
		t.Setenv("NO_PROXY", noProxy)
		t.Setenv("no_proxy", "")
		for target, want := range map[string]bool{
			"http://127.0.0.1:4000/v1/models":   true,
			"http://localhost:4000/v1/models":   true,
			"http://[::1]:4000/v1/models":       true,
			"http://[::1%25lo0]:4000/v1/models": true,
			"https://gateway.lan/v1/models":     false,
			"http://192.168.1.10/v1/models":     false,
		} {
			if got := Loopback(urlOf(t, target)); got != want {
				t.Errorf("NO_PROXY=%q Loopback(%q) = %v, want %v", noProxy, target, got, want)
			}
		}
	}
}

// TestStdlibProxyChild answers, for the URL its environment names, whether the
// shipped toolchain's own resolution would dial it directly. stdlibExempt runs
// it as a fresh test binary because net/http caches the first environment it
// reads process-wide, and the comparison table needs one answer per
// environment. Run on its own it does nothing.
func TestStdlibProxyChild(t *testing.T) {
	raw := os.Getenv("CCMORPH_NETROUTE_STDLIB_URL")
	if raw == "" {
		return
	}
	for _, target := range strings.Split(raw, ",") {
		u, err := url.Parse(target)
		if err != nil {
			fmt.Printf("ccmorph-netroute-stdlib: bad URL: %v\n", err)
			return
		}
		proxy, err := http.ProxyFromEnvironment(&http.Request{URL: u})
		switch {
		case err != nil:
			fmt.Printf("ccmorph-netroute-stdlib: %v\n", err)
		case proxy == nil:
			fmt.Println("ccmorph-netroute-stdlib: direct")
		default:
			fmt.Println("ccmorph-netroute-stdlib: proxy")
		}
	}
}

// stdlibExemptBatch asks http.ProxyFromEnvironment -- the code the shipped
// toolchain runs -- whether each target is dialed directly under env. A fresh
// process answers each env row: net/http reads its proxy environment once per
// process, so a table cannot call it in-process, while multiple targets in one
// row share the same environment. Both schemes name a proxy there, so "direct"
// is distinguishable from "nothing configured"; that is the same question Exempt
// asks.
func stdlibExemptBatch(t *testing.T, targets []string, env map[string]string) []bool {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStdlibProxyChild$")
	var child []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy",
			"REQUEST_METHOD", "CCMORPH_NETROUTE_STDLIB_URL":
			continue // the row decides these; REQUEST_METHOD would arm the CGI refusal
		}
		child = append(child, kv)
	}
	child = append(child, "CCMORPH_NETROUTE_STDLIB_URL="+strings.Join(targets, ","),
		"HTTP_PROXY="+exemptConfig, "HTTPS_PROXY="+exemptConfig)
	for k, v := range env {
		child = append(child, k+"="+v)
	}
	cmd.Env = child
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the stdlib comparison child failed: %v (output %q)", err, out)
	}
	var results []bool
	for _, line := range strings.Split(string(out), "\n") {
		got, ok := strings.CutPrefix(line, "ccmorph-netroute-stdlib: ")
		if !ok {
			continue
		}
		switch got {
		case "direct":
			results = append(results, true)
		case "proxy":
			results = append(results, false)
		default:
			t.Fatalf("the stdlib comparison child answered %q", got)
		}
	}
	if len(results) != len(targets) {
		t.Fatalf("the stdlib comparison child printed %d answers, want %d: %q", len(results), len(targets), out)
	}
	return results
}

// Exempt is the resolver's answer to the environment's exemption question, so
// it must match the shipped net/http for every spelling of NO_PROXY -- above
// all when both are set: net/http reads NO_PROXY first, and reading no_proxy
// first turns that host's one answer into two (GH-773).
func TestExemptMatchesTheShippedProxyFromEnvironment(t *testing.T) {
	targets := []string{
		"http://gateway.lan/v1/models",
		"https://lan.internal/v1/models",
		"https://other.lan/v1/models",
	}
	for _, c := range []struct {
		name string
		env  map[string]string
	}{
		{"neither spelling", nil},
		{"NO_PROXY alone", map[string]string{"NO_PROXY": "gateway.lan"}},
		{"no_proxy alone", map[string]string{"no_proxy": "gateway.lan"}},
		{"both name different hosts", map[string]string{"NO_PROXY": "gateway.lan", "no_proxy": "lan.internal"}},
		{"both name different hosts, reversed", map[string]string{"NO_PROXY": "lan.internal", "no_proxy": "gateway.lan"}},
		{"NO_PROXY empty, no_proxy set", map[string]string{"NO_PROXY": "", "no_proxy": "gateway.lan"}},
		{"NO_PROXY set, no_proxy empty", map[string]string{"NO_PROXY": "gateway.lan", "no_proxy": ""}},
		{"both empty", map[string]string{"NO_PROXY": "", "no_proxy": ""}},
		{"NO_PROXY star, no_proxy a host", map[string]string{"NO_PROXY": "*", "no_proxy": "gateway.lan"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, k := range []string{"NO_PROXY", "no_proxy"} {
				t.Setenv(k, c.env[k])
			}
			wants := stdlibExemptBatch(t, targets, c.env)
			for i, target := range targets {
				want := wants[i]
				if got := Exempt(urlOf(t, target)); got != want {
					t.Errorf("%s: Exempt = %v but http.ProxyFromEnvironment = %v (direct); NO_PROXY=%q no_proxy=%q. "+
						"The exemption reader must take NO_PROXY before no_proxy, as the shipped net/http does (GH-773)",
						target, got, want, c.env["NO_PROXY"], c.env["no_proxy"])
				}
			}
		})
	}
}

// A pasted password may already be spelled with %HH and still need recovery for
// one unparseable character (a space). Recovery decodes every well-formed escape
// and leaves a literal percent to be re-encoded, exactly as url.Parse treats a
// knob it accepts, so the same credential keeps one spelling on every reader
// (GH-773).
func TestParseRecoveryKeepsASpelledEscape(t *testing.T) {
	for _, c := range []struct{ name, knob, wantPass string }{
		{"spelled escape and a space", "http://alice:svc%2Bteam cert@proxy:3128", "svc+team cert"},
		{"spelled escape beside a literal percent", "http://alice:svc%2Bteam%off cert@proxy:3128", "svc+team%off cert"},
	} {
		t.Run(c.name, func(t *testing.T) {
			recovered := Parse(c.knob)
			if recovered == nil {
				t.Fatalf("Parse(%q) = nil; the unparseable character is inside the authority, so recovery still names proxy:3128", c.knob)
			}
			// Go's own spelling for the same credential: each escape decoded
			// once and the literal '%' re-encoded as %25, never a double escape.
			want := url.UserPassword("alice", c.wantPass).String()
			if got := recovered.User.String(); got != want {
				t.Fatalf("Parse(%q) userinfo = %q, want %q; decode each well-formed escape and leave a literal '%%' to be re-encoded (GH-773)",
					c.knob, got, want)
			}
			back, err := url.Parse(recovered.String())
			if err != nil {
				t.Fatalf("the recovered spelling does not parse back: %v", err)
			}
			if pass, _ := back.User.Password(); pass != c.wantPass {
				t.Fatalf("the recovered spelling parses back to password %q, want %q", pass, c.wantPass)
			}
		})
	}
	// The fully encoded twin of the first case: the parseable knob and the
	// recovered one spell the shared credential the same way.
	parseable := Parse("http://alice:svc%2Bteam@proxy:3128")
	if parseable == nil {
		t.Fatal("the parseable knob named no proxy")
	}
	if got, want := parseable.User.String(), url.UserPassword("alice", "svc+team").String(); got != want {
		t.Fatalf("the parseable knob's userinfo = %q, want Go's own spelling %q", got, want)
	}
}

// A profile that names no usable proxy leaves the route to the environment,
// exactly as net/http resolves it; an unparsable knob is no usable proxy.
func TestNoUsableKnobLeavesTheEnvironmentItsOwnResolution(t *testing.T) {
	for _, knob := range []string{"", "127.0.0.1:3128", "://bad"} {
		req := reqOf(t, "https://gateway.lan/v1/models")
		want, wantErr := http.ProxyFromEnvironment(req)
		got, err := Proxy(Parse(knob), req)
		if (err == nil) != (wantErr == nil) || (got == nil) != (want == nil) ||
			(got != nil && got.String() != want.String()) {
			t.Errorf("knob %q: Proxy = (%v, %v), want the environment's (%v, %v)", knob, got, err, want, wantErr)
		}
	}
}

func TestIsFirstPartyHost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		host string
		want bool
	}{
		{"api.anthropic.com", true},
		{"API.ANTHROPIC.COM", true},
		{"api.anthropic.com.", true},
		{"evil.api.anthropic.com", false},
		{"example.com", false},
		{"", false},
	} {
		if got := IsFirstPartyHost(tc.host); got != tc.want {
			t.Errorf("IsFirstPartyHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestParseRecoveryEdges(t *testing.T) {
	t.Parallel()

	// Non-http(s) scheme is not recovered.
	if got := Parse("socks5://alice:p^ss@proxy:1080"); got != nil {
		t.Fatalf("Parse(socks5 pasted userinfo) = %v, want nil", got)
	}
	// User-only userinfo (no colon) with unparseable character recovers username.
	got := Parse("http://al^ce%2F%2b%3A@proxy:3128")
	if got == nil || got.User == nil || got.User.Username() != "al^ce/+:" {
		t.Fatalf("Parse(user-only) = %v, want username %q", got, "al^ce/+:")
	}
	if _, hasPass := got.User.Password(); hasPass {
		t.Fatalf("Parse(user-only) unexpectedly set a password")
	}
}

func TestNilAndSchemeEdgeCases(t *testing.T) {
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	via := urlOf(t, "http://bridge.test:3128")
	if got, err := Proxy(via, nil); got != nil || err != nil {
		t.Errorf("Proxy(via, nil) = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := Proxy(via, &http.Request{}); got != nil || err != nil {
		t.Errorf("Proxy(via, empty req) = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := EnvProxy(nil); got != nil || err != nil {
		t.Errorf("EnvProxy(nil) = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := EnvProxy(&http.Request{}); got != nil || err != nil {
		t.Errorf("EnvProxy(empty req) = (%v, %v), want (nil, nil)", got, err)
	}
	if Loopback(nil) {
		t.Error("Loopback(nil) = true, want false")
	}
	if !Loopback(urlOf(t, "http://LOCALHOST.:4000/v1")) {
		t.Error("Loopback(LOCALHOST.) = false, want true")
	}
	if Exempt(nil) {
		t.Error("Exempt(nil) = true, want false")
	}
	if Exempt(urlOf(t, "ftp://127.0.0.1/file")) {
		t.Error("Exempt(ftp) = true, want false")
	}
	if !Exempt(urlOf(t, "HTTP://127.0.0.1:4000/v1")) {
		t.Error("Exempt(uppercase HTTP loopback) = false, want true")
	}
}

func TestHTTPSProxyAndResolve(t *testing.T) {
	t.Parallel()

	mapGet := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	if got := HTTPSProxy(mapGet(map[string]string{"HTTPS_PROXY": "http://upper:3128", "https_proxy": "http://lower:3128"})); got == nil || got.String() != "http://upper:3128" {
		t.Errorf("HTTPSProxy precedence = %v, want http://upper:3128", got)
	}
	if got := HTTPSProxy(mapGet(map[string]string{"https_proxy": "http://lower:3128"})); got == nil || got.String() != "http://lower:3128" {
		t.Errorf("HTTPSProxy lowercase = %v, want http://lower:3128", got)
	}
	if got := HTTPSProxy(mapGet(nil)); got != nil {
		t.Errorf("HTTPSProxy empty = %v, want nil", got)
	}

	via := urlOf(t, "http://bridge.test:3128")
	remote := urlOf(t, "https://gateway.lan/v1/messages")
	loop := urlOf(t, "http://127.0.0.1:4000/v1/messages")

	for _, tc := range []struct {
		name string
		via  *url.URL
		env  map[string]string
		u    *url.URL
		want string
	}{
		{"nil url", via, nil, nil, ""},
		{"explicit via overrides NO_PROXY star", via, map[string]string{"NO_PROXY": "*"}, remote, "http://bridge.test:3128"},
		{"explicit via keeps loopback direct", via, nil, loop, ""},
		{"ambient loopback direct", nil, map[string]string{"HTTP_PROXY": "http://amb:3128"}, loop, ""},
		{"ambient HTTPS_PROXY", nil, map[string]string{"HTTPS_PROXY": "http://amb:3128"}, remote, "http://amb:3128"},
		{"ambient NO_PROXY blocks HTTPS_PROXY and ALL_PROXY", nil, map[string]string{"HTTPS_PROXY": "http://amb:3128", "ALL_PROXY": "http://all:3128", "NO_PROXY": "gateway.lan"}, remote, ""},
		{"ambient ALL_PROXY fallback", nil, map[string]string{"ALL_PROXY": "http://all:3128"}, remote, "http://all:3128"},
		{"ambient lowercase all_proxy fallback", nil, map[string]string{"all_proxy": "http://all-low:3128"}, remote, "http://all-low:3128"},
		{"ambient no proxy", nil, nil, remote, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Resolve(tc.via, mapGet(tc.env), tc.u)
			if err != nil {
				t.Fatalf("Resolve error: %v", err)
			}
			gotStr := ""
			if got != nil {
				gotStr = got.String()
			}
			if gotStr != tc.want {
				t.Errorf("Resolve = %q, want %q", gotStr, tc.want)
			}
		})
	}
}

func TestExemptURL(t *testing.T) {
	t.Setenv("NO_PROXY", "exempt.lan")
	t.Setenv("no_proxy", "")

	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"http://127.0.0.1:4000/v1", true},
		{"https://exempt.lan/v1", true},
		{"https://other.lan/v1", false},
		{"://bad", false},
		{"ftp://127.0.0.1/v1", false},
	} {
		if got := ExemptURL(tc.raw); got != tc.want {
			t.Errorf("ExemptURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestProxyFromMap(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://ambient.invalid:80")
	for _, tc := range []struct {
		name, target string
		env          map[string]string
		want         string
	}{
		{"empty is direct", "https://service.invalid", nil, ""},
		{"HTTPS precedence", "https://service.invalid", map[string]string{"HTTPS_PROXY": "http://upper.invalid:80", "https_proxy": "http://lower.invalid:80"}, "http://upper.invalid:80"},
		{"lowercase HTTP proxy", "http://service.invalid", map[string]string{"http_proxy": "http://lower.invalid:80", "ALL_PROXY": "http://fallback.invalid:80"}, "http://lower.invalid:80"},
		{"ALL_PROXY fallback", "https://service.invalid", map[string]string{"all_proxy": "socks5://fallback.invalid:80"}, "socks5://fallback.invalid:80"},
		{"NO_PROXY also applies to fallback", "https://service.invalid", map[string]string{"NO_PROXY": ".invalid", "ALL_PROXY": "http://fallback.invalid:80"}, ""},
		{"loopback is direct", "https://localhost.:80", map[string]string{"HTTPS_PROXY": "http://fallback.invalid:80"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ProxyFromMap(tc.env)(reqOf(t, tc.target))
			if err != nil {
				t.Fatal(err)
			}
			actual := ""
			if got != nil {
				actual = got.String()
			}
			if actual != tc.want {
				t.Fatalf("proxy = %q; want %q", actual, tc.want)
			}
		})
	}
}

func TestHTTPTransports(t *testing.T) {
	clearCAEnv(t)
	pem, ca := generateTestCA(t)
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pem, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NODE_EXTRA_CA_CERTS", path)
	proxy := urlOf(t, "http://proxy.example:3128")
	tr := Transport(http.ProxyURL(proxy))
	if got, err := tr.Proxy(httptest.NewRequest(http.MethodGet, "https://upstream.example", nil)); err != nil || got != proxy {
		t.Fatalf("external proxy = %v, %v; want %v", got, err, proxy)
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.RootCAs == nil {
		t.Fatal("external transport has no extra CA pool")
	}
	if _, err := ca.Verify(x509.VerifyOptions{Roots: tr.TLSClientConfig.RootCAs}); err != nil {
		t.Fatalf("external transport does not trust the extra CA: %v", err)
	}
	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout <= 0 || tr.HTTP2.PingTimeout <= 0 {
		t.Fatalf("external transport missing HTTP/2 health pings: %+v", tr.HTTP2)
	}
	local := LocalTransport()
	if local.Proxy != nil || local.TLSClientConfig != nil {
		t.Fatal("local transport inherited an external proxy or TLS config")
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

func TestTransportHTTP2BlackHoleRecovers(t *testing.T) {
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	var dials atomic.Int32
	var drop atomic.Bool
	tr := Transport(nil)
	tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: 100 * time.Millisecond, PingTimeout: 100 * time.Millisecond}
	tr.TLSClientConfig = &tls.Config{
		RootCAs:    upstream.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
		ServerName: "127.0.0.1",
	}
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
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 600 * time.Millisecond}

	resp, err := client.Get("https://upstream.test/")
	if err != nil {
		t.Fatalf("warmup failed: %v", err)
	}
	proto, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(proto) != "HTTP/2.0" {
		t.Fatalf("warmup proto = %q, want HTTP/2.0", proto)
	}

	drop.Store(true)
	recovered := false
	for i := 0; i < 4; i++ {
		r, err := client.Get("https://upstream.test/")
		if err != nil {
			continue
		}
		_, _ = io.Copy(io.Discard, r.Body)
		r.Body.Close()
		if r.StatusCode == http.StatusOK && dials.Load() >= 2 {
			recovered = true
			break
		}
	}
	if !recovered {
		t.Fatalf("HTTP/2 client did not recover from black-holed connection (dials=%d)", dials.Load())
	}
}

func TestNewServer(t *testing.T) {
	handler := http.NotFoundHandler()
	for _, tc := range []struct {
		name        string
		input, want time.Duration
	}{
		{"explicit", 2 * time.Second, 2 * time.Second},
		{"zero", 0, 10 * time.Second},
		{"negative", -time.Second, 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(handler, tc.input)
			if srv.ReadHeaderTimeout != tc.want {
				t.Fatalf("read header timeout = %v, want %v", srv.ReadHeaderTimeout, tc.want)
			}
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("handler returned %d, want 404", rec.Code)
			}
		})
	}
}

func TestShutdown(t *testing.T) {
	if err := Shutdown(nil, 0); err != nil {
		t.Fatalf("nil server: %v", err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	clientDone := make(chan error, 1)
	go func() {
		resp, err := srv.Client().Get(srv.URL)
		if err == nil {
			err = resp.Body.Close()
		}
		clientDone <- err
	}()
	select {
	case <-started:
	case err := <-clientDone:
		t.Fatalf("request exited before reaching the handler: %v", err)
	}
	if err := Shutdown(srv.Config, time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("active handler: Shutdown() = %v, want context deadline exceeded", err)
	}
	select {
	case err := <-clientDone:
		if err == nil {
			t.Fatal("stalled client succeeded after forced Close fallback")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not force-close stalled handler connection on timeout")
	}
}
