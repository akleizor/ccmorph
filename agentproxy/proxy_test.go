package agentproxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/netroute"
)

// Keep the default-port regression in review_fix_test.go on the shared resolver.
var hop = netroute.ConnectProxyAddress

func TestMain(m *testing.M) {
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms") {
		if gorace != "" {
			gorace += " "
		}
		os.Setenv("GORACE", gorace+"atexit_sleep_ms=0")
	}
	os.Setenv("CCMORPH_MODELSDEV_OFFLINE", "1")
	// Process fixtures inherit the parent suite’s isolated home and may call os.Exit.
	if os.Getenv("EDGE_PROXY_HELPER") == "1" || os.Getenv("EDGE_PROXY_UPSTREAM_HELPER") == "1" || os.Getenv("EDGE_DIRECT_NO_LEASE_PROCESS") == "1" {
		os.Exit(m.Run())
	}
	home, err := os.MkdirTemp("", "ccmorph-agentproxy-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	os.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	os.Unsetenv("CCMORPH_HOME")
	os.Unsetenv("CCMORPH_STATE_DIR")
	rc := m.Run()
	os.RemoveAll(home)
	os.Exit(rc)
}

type seen struct {
	auth, key, beta, agent, path string
	body                         map[string]any
}

func recorder(t *testing.T, tlsServer bool, org string) (*httptest.Server, chan seen) {
	t.Helper()
	got := make(chan seen, 4)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		got <- seen{r.Header.Get("Authorization"), r.Header.Get("X-Api-Key"), r.Header.Get("Anthropic-Beta"), r.Header.Get(AgentHeader), r.URL.Path, body}
		if org != "" {
			w.Header().Set("anthropic-organization-id", org)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_stop\ndata: {}\n\n")
	})
	if tlsServer {
		s := httptest.NewTLSServer(h)
		t.Cleanup(s.Close)
		return s, got
	}
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s, got
}

// harness: a "first party" TLS server stands in for api.anthropic.com, a plain
// gateway serves the picked profile, and a client that trusts the proxy's CA
// talks to https://api.anthropic.com through the proxy, as Claude Code does.
func harness(t *testing.T) (*Proxy, *http.Client, chan seen, chan seen, *httptest.Server) {
	t.Helper()
	first, firstGot := recorder(t, true, "org-1")
	gw, gwGot := recorder(t, false, "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	u, _ := url.Parse(first.URL)
	old := firstParty
	firstParty = u
	t.Cleanup(func() { firstParty = old })

	ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	// The gateway's base carries a path, as https://host/anthropic does.
	gwURL, _ := url.Parse(gw.URL + "/gw")
	// The proxy's outbound trust is the session's extra CA: the test server's.
	up := x509.NewCertPool()
	up.AddCert(first.Certificate())
	p, err := Start(ca, Options{Dir: filepath.Join(t.TempDir(), "agents"), TLS: &tls.Config{RootCAs: up},
		Resolve: func(p Pick) (Target, error) { return Target{Base: gwURL, Key: "gw-key-" + p.Word}, nil },
		Logf:    t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.PEM)
	pool.AddCert(first.Certificate())
	proxyURL, _ := url.Parse("http://127.0.0.1:" + itoa(p.Port()))
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: pool}}}
	return p, client, firstGot, gwGot, first
}

func TestProxyLogsListenerFailure(t *testing.T) {
	ca, err := LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	logs := make(chan string, 1)
	p, err := Start(ca, Options{Logf: func(format string, args ...any) {
		logs <- fmt.Sprintf(format, args...)
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if err := p.ln.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case line := <-logs:
		if !strings.Contains(line, "agent proxy: serve failed:") {
			t.Fatalf("unexpected log: %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("proxy did not report the listener failure")
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func send(t *testing.T, c *http.Client, agent, prompt string) {
	t.Helper()
	body := `{"model":"claude-opus-5-5","thinking":{"display":"updates"},"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2; cch=abc; cc_turn_index=3;","cache_control":{"type":"ephemeral","scope":"global"}}],"tools":[{"name":"Read","input_schema":{"type":"object"}},{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":[{"type":"text","text":` + quote(prompt) + `}]}]}`
	req, _ := http.NewRequest("POST", "https://api.anthropic.com/v1/messages?beta=true", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-ant-oat-session")
	req.Header.Set("Anthropic-Beta", "oauth-2025-04-20,fine-grained-tool-streaming-2025-05-14")
	if agent != "" {
		req.Header.Set(AgentHeader, agent)
	}
	req.Header.Set(SessionHeader, "s1")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), "message_stop") {
		t.Fatalf("stream lost: %q", b)
	}
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestMainThreadPassesThroughUntouched(t *testing.T) {
	_, c, first, gw, _ := harness(t)
	send(t, c, "", "hello")
	got := <-first
	if got.auth != "Bearer sk-ant-oat-session" || !strings.Contains(got.beta, "oauth-") {
		t.Fatalf("session credential changed: %+v", got)
	}
	if len(got.body["tools"].([]any)) != 2 || got.body["model"] != "claude-opus-5-5" || got.body["thinking"].(map[string]any)["display"] != "updates" {
		t.Fatalf("body changed: %v", got.body)
	}
	select {
	case g := <-gw:
		t.Fatalf("gateway was called: %+v", g)
	default:
	}
}

func TestPickedAgentGoesToItsProfile(t *testing.T) {
	p, c, first, gw, _ := harness(t)
	marked := stagePick(t, p.Dir, "s1", "write the report", Pick{Word: "ds", Model: "deepseek-v5"})
	send(t, c, "agent1", marked)
	got := <-gw
	if got.path != "/gw/v1/messages" {
		t.Fatalf("the target's base path is lost: %q", got.path)
	}
	if got.auth != "Bearer gw-key-ds" || got.key != "gw-key-ds" || strings.Contains(got.beta, "oauth-") {
		t.Fatalf("credential: %+v", got)
	}
	if got.body["model"] != "deepseek-v5" || got.body["thinking"].(map[string]any)["display"] != "summarized" {
		t.Fatalf("body: %v", got.body)
	}
	if tools := got.body["tools"].([]any); len(tools) != 1 || tools[0].(map[string]any)["name"] != "Read" {
		t.Fatalf("server tools kept: %v", tools)
	}
	sys := got.body["system"].([]any)[0].(map[string]any)
	if strings.Contains(sys["text"].(string), "cch=") || sys["cache_control"].(map[string]any)["scope"] != nil {
		t.Fatalf("first-party fields kept: %v", sys)
	}
	// The binding holds for the agent's later turns; another agent stays home.
	send(t, c, "agent1", "a later turn")
	<-gw
	send(t, c, "agent2", "write the report")
	if g := <-first; g.agent != "agent2" {
		t.Fatalf("agent2 went elsewhere: %+v", g)
	}
	send(t, c, "agent1", "a resumed turn") // a stopped agent resumed: still its pick
	<-gw
}

// #959: a pick names the session that left it, so two sessions sending one
// prompt leave two picks, a claim reads only its own session's folder, and a
// request that names no session claims nothing.
func TestAPickIsClaimedOnlyByItsSessionsAgent(t *testing.T) {
	dir := t.TempDir()
	marked := map[string]string{}
	for session, word := range map[string]string{"s1": "gw1", "s2": "gw2"} {
		marked[session] = stagePick(t, dir, session, "Fix parse()", Pick{Word: word, Model: "m-" + word})
	}
	body := func(session string) []byte {
		return []byte(`{"messages":[{"content":` + quote(marked[session]) + `}]}`)
	}
	if p, ok := Claim(dir, "", "x", body("s1"), time.Now()); ok {
		t.Fatalf("a claim with no session bound %+v", p)
	}
	if HasPending(dir, "") {
		t.Fatal("a pick with no session to name parked a request")
	}
	if p, ok := Claim(dir, "s3", "a3", body("s1"), time.Now()); ok {
		t.Fatalf("a foreign session's agent bound %+v", p)
	}
	if p, ok := Claim(dir, "s1", "a1", body("s1"), time.Now()); !ok || p.Word != "gw1" {
		t.Fatalf("session 1's agent bound %+v %v", p, ok)
	}
	if p, ok := Claim(dir, "s2", "a2", body("s2"), time.Now()); !ok || p.Word != "gw2" {
		t.Fatalf("session 2's agent bound %+v %v", p, ok)
	}
	if err := LeaveMarkedPick(dir, "", NewPinMarker(), Pick{Word: "gw"}); err == nil {
		t.Fatal("a pick with no session to name was left")
	}
}

// The adapter ccmorph starts for a picked profile is served on loopback;
// the session's own HTTPS_PROXY cannot serve it — a real proxy refuses the
// absolute URI or resolves it against its own host. A loopback target must
// therefore dial direct even when an upstream is configured.
func TestALoopbackTargetIsDialedDirectly(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	// The chain assertion below routes by NO_PROXY (netroute.Exempt answers
	// through httpproxy), so the test pins it too: under the gate's hostile
	// NO_PROXY='*' every host is exempt, the remote request would dial direct
	// exactly as the product intends, and this test's upstream would never see
	// it — the env, not the proxy, would then decide what the test proves
	// (#774, the same rule the gate's NO_PROXY run states).
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	adapter, got := recorder(t, false, "")
	upstreamHits := make(chan string, 4)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits <- r.Method + " " + r.URL.String()
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(up.Close)
	upURL, _ := url.Parse(up.URL)

	ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	base, _ := url.Parse(adapter.URL + "/gw")
	p, err := Start(ca, Options{Dir: filepath.Join(t.TempDir(), "agents"), Logf: t.Logf,
		Upstream: upURL,
		Resolve:  func(Pick) (Target, error) { return Target{Base: base, Key: "k"}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	marked := stagePick(t, p.Dir, "s1", "write the report", Pick{Word: "ds", Model: "deepseek-v5"})

	proxyURL, _ := url.Parse("http://127.0.0.1:" + itoa(p.Port()))
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	req, _ := http.NewRequest("POST", "http://api.anthropic.com/v1/messages?beta=true",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":`+quote(marked)+`}]}`))
	req.Header.Set(AgentHeader, "agent1")
	req.Header.Set(SessionHeader, "s1")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case hit := <-upstreamHits:
		t.Fatalf("the upstream proxy was asked for a loopback target: %s", hit)
	default:
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), "message_stop") {
		t.Fatalf("the loopback target never saw the request: %d %q", resp.StatusCode, b)
	}
	if s := <-got; s.path != "/gw/v1/messages" {
		t.Fatalf("the target's base path is lost: %q", s.path)
	}
	// A remote target still chains the upstream: a second agent without a
	// pick stays on the session's route, which is the proxy's address.
	req2, _ := http.NewRequest("POST", "http://api.anthropic.com/v1/messages?beta=true",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"a different prompt"}]}`))
	req2.Header.Set(AgentHeader, "agent2")
	req2.Header.Set(SessionHeader, "s1")
	resp2, err := c.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if hit := <-upstreamHits; hit != "POST http://api.anthropic.com/v1/messages?beta=true" {
		t.Fatalf("a remote target stopped chaining the upstream: %q", hit)
	}
}

// The adapters ccmorph starts for picked profiles are served on loopback,
// and the session's upstream proxy cannot serve them: a real proxy refuses
// the absolute URI or resolves it against its own host, so those dial
// direct. netroute's one resolver answers the question with net/http's own
// rules (GH-580/#773): the loopback word is the exact lowercase "localhost"
// or a loopback address — an odd spelling of the name takes the proxy, as
// net/http itself sends it — while anything that merely reads like a
// loopback host does not dial direct. Hosts arrive as url.URL.Hostname
// gives them, and the answer below is netroute's own, pinned from the
// owner (httpproxy), not from the deleted local predicate.
func TestLoopbackHostsDialDirect(t *testing.T) {
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	for host, want := range map[string]bool{
		"127.0.0.1":          true,
		"127.0.0.53":         true,
		"::1":                true,
		"localhost":          true,
		"LOCALHOST":          false, // net/http's word is exact lowercase
		"localhost.":         false, // and carries no trailing dot
		"127.0.0.1.evil.com": false,
		"localhost.evil.com": false,
		"api.anthropic.com":  false,
		"10.0.0.8":           false,
		"":                   false,
	} {
		u := &url.URL{Scheme: "http", Host: net.JoinHostPort(host, "80")}
		if got := netroute.Exempt(u); got != want {
			t.Errorf("netroute.Exempt(%q)=%v want %v", host, got, want)
		}
	}
}

func TestOtherHostsAreTunnelledNotDecrypted(t *testing.T) {
	_, c, first, _, srv := harness(t)
	// The test server's own certificate answers: the proxy never read the bytes.
	resp, err := c.Get(srv.URL + "/v1/other")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.TLS == nil || !resp.TLS.PeerCertificates[0].Equal(srv.Certificate()) {
		t.Fatal("tunnel was decrypted")
	}
	<-first
}

func TestCAIsKeptAndPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ca")
	a, err := LoadCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadCA(dir)
	if err != nil || string(a.PEM) != string(b.PEM) {
		t.Fatal("CA not reused")
	}
	if fi, _ := os.Stat(filepath.Join(dir, caKeyFile)); fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", fi.Mode())
	}
}

func TestServedModel(t *testing.T) {
	cases := []struct{ pick, asked, want string }{
		{"", "claude-opus-5-5", "claude-opus-5-5"},
		{"deepseek-v5", "claude-opus-5-5", "deepseek-v5"},
		{"opus", "claude-opus-5-5", "claude-opus-5-5"},
		{"opus", "claude-sonnet-5-5", "opus"},
		{"gpt-x[1m]", "claude-opus-5-5", "gpt-x"},
	}
	for _, c := range cases {
		if got, err := (TargetSpec{FirstParty: true}).Resolve(Pick{Model: c.pick}, c.asked, false); err != nil || got != c.want {
			t.Errorf("servedModel(%q,%q)=%q want %q", c.pick, c.asked, got, c.want)
		}
	}
	if got, err := (TargetSpec{}).Resolve(Pick{Model: "opus", Strict: true}, "claude-opus-5-5", false); err == nil || got != "" {
		t.Errorf("strict non-first-party tier: %q, expected rejection", got)
	}
	if got, err := (TargetSpec{Tiers: map[string]string{"opus": "claude-opus-5-1[1m]"}}).Resolve(Pick{Model: "opus"}, "claude-opus-5-5", false); err != nil || got != "claude-opus-5-1" {
		t.Errorf("pinned tier: %q", got)
	}
}

func TestAGatewaySessionKeepsItsBasePath(t *testing.T) {
	gw, got := recorder(t, false, "")
	ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	origin, _ := url.Parse(gw.URL + "/anthropic")
	p, err := Start(ca, Options{Dir: filepath.Join(t.TempDir(), "agents"), Origin: origin, Logf: t.Logf,
		Resolve: func(Pick) (Target, error) { return Target{}, errNotServedTest }})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	resp, err := http.Post("http://127.0.0.1:"+itoa(p.Port())+"/v1/messages?beta=true", "application/json", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if g := <-got; g.path != "/anthropic/v1/messages" {
		t.Fatalf("the session's base path is lost: %q", g.path)
	}
}

var errNotServedTest = io.EOF

func TestAnAPIKeyOnFirstPartyIsNotSentAsABearer(t *testing.T) {
	h := http.Header{}
	h.Set("Authorization", "Bearer sk-ant-oat-session")
	Target{Base: &url.URL{Scheme: "https", Host: anthropicHost}, Key: "sk-ant-api"}.setAuth(h)
	if h.Get("Authorization") != "" || h.Get("X-Api-Key") != "sk-ant-api" {
		t.Fatalf("first party gets the key alone: %v", h)
	}
}

func TestLaunchersStartingTogetherKeepOneMatchingCA(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ca")
	pems := make(chan string, 8)
	for i := 0; i < 8; i++ {
		go func() {
			ca, err := LoadCA(dir)
			if err != nil {
				pems <- "error: " + err.Error()
				return
			}
			pems <- string(ca.PEM)
		}()
	}
	first := <-pems
	for i := 1; i < 8; i++ {
		if p := <-pems; p != first {
			t.Fatalf("launchers kept different CAs: %.40q vs %.40q", first, p)
		}
	}
	if _, err := readCA(dir, renewBefore); err != nil {
		t.Fatal(err)
	}
}

func TestAMismatchedCAIsReplaced(t *testing.T) {
	a, b := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	if _, err := LoadCA(a); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCA(b); err != nil {
		t.Fatal(err)
	}
	key, _ := os.ReadFile(filepath.Join(b, caKeyFile))
	os.WriteFile(filepath.Join(a, caKeyFile), key, 0o600)
	if _, err := readCA(a, renewBefore); err == nil {
		t.Fatal("a key from another CA is accepted")
	}
	if _, err := LoadCA(a); err != nil {
		t.Fatalf("a mismatched pair is not replaced: %v", err)
	}
}

func TestACompressedAgentTurnInASessionIsClaimedAndStaysCompressed(t *testing.T) {
	type got struct {
		enc  string
		body []byte
	}
	seenc := make(chan got, 1)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seenc <- got{r.Header.Get("Content-Encoding"), b}
	}))
	defer gw.Close()
	ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	origin, _ := url.Parse("http://127.0.0.1:1") // the session's own route: never reached
	gwURL, _ := url.Parse(gw.URL)
	dir := filepath.Join(t.TempDir(), "agents")
	p, err := Start(ca, Options{Dir: dir, Origin: origin, Logf: t.Logf,
		Resolve: func(Pick) (Target, error) { return Target{Base: gwURL, Key: "k"}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	marked := stagePick(t, dir, "s1", "Reply with ALPHA.", Pick{Word: "gw", Model: "picked-model"})
	plain := `{"model":"claude-haiku-5-5","messages":[{"role":"user","content":` + quote(marked) + `}]}`
	req, _ := http.NewRequest("POST", "http://127.0.0.1:"+itoa(p.Port())+"/v1/messages", bytes.NewReader(encodeBody([]byte(plain), gzipCoding)))
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set(AgentHeader, "agent-1")
	req.Header.Set(SessionHeader, "s1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var g got
	select {
	case g = <-seenc:
	case <-time.After(10 * time.Second):
		t.Fatal("the agent's turn never reached its pick's endpoint")
	}
	h := http.Header{}
	h.Set("Content-Encoding", g.enc)
	body, _, err := decodeBody(g.body, h, 1<<20)
	if g.enc != "gzip" || err != nil || !strings.Contains(string(body), `"model":"picked-model"`) {
		t.Fatalf("the gzipped first turn was not claimed and sent on gzipped: enc=%q err=%v %.200s", g.enc, err, body)
	}
}

func TestStrictPickFailsClosedInsteadOfFallingBackToOrigin(t *testing.T) {
	ca, err := LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	originHit := false
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer originSrv.Close()
	originURL, _ := url.Parse(originSrv.URL)

	dir := filepath.Join(t.TempDir(), "agents")
	p, err := Start(ca, Options{
		Dir: dir, Origin: originURL, Logf: t.Logf,
		Resolve: func(Pick) (Target, error) { return Target{}, errors.New("profile unavailable") },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	marked := stagePick(t, dir, "s1", "Strict review task", Pick{Word: "gw", Model: "gemini-4-carbon", Strict: true})
	plain := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":` + quote(marked) + `}]}`
	req, _ := http.NewRequest("POST", "http://127.0.0.1:"+itoa(p.Port())+"/v1/messages", strings.NewReader(plain))
	req.Header.Set(AgentHeader, "strict-1")
	req.Header.Set(SessionHeader, "s1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	errBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("strict pick with unresolvable target answered %d, want 502", resp.StatusCode)
	}
	if strings.Contains(string(errBody), "the request body cannot be read") {
		t.Fatalf("strict resolve failure misreported as unreadable body: %s", errBody)
	}
	if originHit {
		t.Fatal("strict pick silently fell back to the session's origin upstream")
	}
}

func TestProxyForkStripsInheritedParentThinkingAcrossTurnsAndKeepsOwn(t *testing.T) {
	var seen []string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = append(seen, string(b))
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("origin hit instead of strict fork target")
		w.WriteHeader(http.StatusOK)
	}))
	defer originSrv.Close()

	ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "agents")
	origin, _ := url.Parse(originSrv.URL)
	targetU, _ := url.Parse(targetSrv.URL)
	p, err := Start(ca, Options{
		Dir: dir, Origin: origin, Profile: "llmgate", Logf: t.Logf,
		Resolve: func(pk Pick) (Target, error) {
			return Target{Base: targetU, Key: "k", Tiers: map[string]string{"opus": "claude-fable-5-2"}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	marked := stagePick(t, dir, "s1", "Review auth.go", Pick{Word: "personal", Model: "claude-fable-5-2", Strict: true})
	post := func(body string, want int) {
		req, _ := http.NewRequest("POST", "http://127.0.0.1:"+itoa(p.Port())+"/v1/messages", strings.NewReader(body))
		req.Header.Set(AgentHeader, "fork-a1")
		req.Header.Set(SessionHeader, "s1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("post failed: resp=%v err=%v", resp, err)
		}
		resp.Body.Close()
	}

	turn1 := `{"model":"gemini-4-carbon","messages":[{"role":"user","content":"parent u0"},{"role":"assistant","content":[{"type":"thinking","thinking":"p","signature":"foreign-sig"},{"type":"redacted_thinking","data":"abc"},{"type":"text","text":"spawning"}]},{"role":"user","content":"STOP.\nDirective: ` + jsonEscapedContent(marked) + `"}]}`
	post(turn1, http.StatusOK)
	turn2 := `{"model":"gemini-4-carbon","messages":[{"role":"user","content":"parent u0"},{"role":"assistant","content":[{"type":"thinking","thinking":"p","signature":"foreign-sig"},{"type":"text","text":"spawning"}]},{"role":"user","content":"STOP.\nDirective: ` + jsonEscapedContent(marked) + `"},{"role":"assistant","content":[{"type":"thinking","thinking":"fork thought","signature":"own-fork-sig"},{"type":"text","text":"checking"}]},{"role":"user","content":"tool result"}]}`
	post(turn2, http.StatusOK)
	post("not-json", http.StatusBadGateway)

	if len(seen) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(seen))
	}
	if strings.Contains(seen[0], "foreign-sig") || strings.Contains(seen[0], "redacted_thinking") {
		t.Fatalf("turn 1 leaked parent thinking: %s", seen[0])
	}
	if strings.Contains(seen[1], "foreign-sig") {
		t.Fatalf("turn 2 leaked parent thinking: %s", seen[1])
	}
	if !strings.Contains(seen[1], "own-fork-sig") {
		t.Fatalf("turn 2 stripped fork's own thinking signature: %s", seen[1])
	}
}

func TestRewriteBodyForPickAppliesProfileTiersAndRejectsBareTierOnStrict(t *testing.T) {
	body := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`)
	tGateway := Target{Base: &url.URL{Scheme: "https", Host: "gw.example"}, Tiers: map[string]string{"opus": "deepseek-reasoner"}}
	out, err := rewriteBodyForPick(body, mustObj(t, string(body)), &Pick{Word: "ds", Strict: true}, tGateway, false, "", "")
	if err != nil || !strings.Contains(string(out), `"deepseek-reasoner"`) {
		t.Fatalf("profile-only pin must apply target tiers: out=%s err=%v", out, err)
	}

	tDefault := Target{Base: &url.URL{Scheme: "https", Host: "gw.example"}, DefaultModel: "deepseek-chat"}
	out2, err := rewriteBodyForPick(body, mustObj(t, string(body)), &Pick{Word: "ds", Strict: true}, tDefault, false, "", "")
	if err != nil || !strings.Contains(string(out2), `"deepseek-chat"`) {
		t.Fatalf("profile-only pin without tiers must apply DefaultModel: out=%s err=%v", out2, err)
	}
	// Same-profile profile-only pin must keep the session's current model instead of switching to DefaultModel.
	outSame, err := rewriteBodyForPick(body, mustObj(t, string(body)), &Pick{Word: "ds", Strict: true}, tDefault, true, "", "")
	if err != nil || !strings.Contains(string(outSame), `"claude-opus-5-5"`) {
		t.Fatalf("same-profile profile-only pin must keep current model: out=%s err=%v", outSame, err)
	}

	tAccount := Target{Base: &url.URL{Scheme: "https", Host: anthropicHost}}
	if _, err := rewriteBodyForPick(body, mustObj(t, string(body)), &Pick{Word: "personal", Model: "sonnet", Strict: true}, tAccount, false, "", ""); err == nil {
		t.Fatal("strict bare tier alias with no concrete model should fail closed instead of sending bare 'sonnet'")
	}
}

func TestProxyFailsClosed502WhenStrictPinMarkerHasNoPendingPick(t *testing.T) {
	originHit := false
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer originSrv.Close()
	ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	origin, _ := url.Parse(originSrv.URL)
	p, err := Start(ca, Options{Dir: filepath.Join(t.TempDir(), "agents"), Origin: origin, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	body := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"Review diff\n\n[ccmorph-pin:0123456789abcdef]"}]}`
	req, _ := http.NewRequest("POST", "http://127.0.0.1:"+itoa(p.Port())+"/v1/messages", strings.NewReader(body))
	req.Header.Set(AgentHeader, "expired-agent")
	req.Header.Set(SessionHeader, "s1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || originHit {
		t.Fatalf("missing strict marker must 502 without hitting origin: status=%d originHit=%v", resp.StatusCode, originHit)
	}
}

func TestProxyStampsNoRetryOnBalanceExhausted(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		gzipBody    bool
		upstreamHdr string
		wantRetry   string
	}{
		{
			name:      "http-402",
			status:    http.StatusPaymentRequired,
			body:      `{"type":"error","error":{"type":"billing_error","message":"payment required"}}`,
			wantRetry: "false",
		},
		{
			name:      "http-429-balance-plain",
			status:    http.StatusTooManyRequests,
			body:      `{"type":"error","error":{"type":"rate_limit_error","message":"insufficient balance"}}`,
			wantRetry: "false",
		},
		{
			name:        "http-429-balance-gzip-overrides-true",
			status:      http.StatusTooManyRequests,
			body:        `{"type":"error","error":{"type":"rate_limit_error","message":"Insufficient balance for account"}}`,
			gzipBody:    true,
			upstreamHdr: "true",
			wantRetry:   "false",
		},
		{
			name:      "http-429-transient-quota-preserves-retry",
			status:    http.StatusTooManyRequests,
			body:      `{"type":"error","error":{"type":"rate_limit_error","message":"rate limit exceeded, retry shortly"}}`,
			wantRetry: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.upstreamHdr != "" {
					w.Header().Set("X-Should-Retry", tc.upstreamHdr)
				}
				payload := []byte(tc.body)
				if tc.gzipBody {
					w.Header().Set("Content-Encoding", "gzip")
					payload = encodeBody(payload, gzipCoding)
				}
				w.WriteHeader(tc.status)
				w.Write(payload)
			}))
			defer upstream.Close()

			ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
			if err != nil {
				t.Fatal(err)
			}
			origin, _ := url.Parse(upstream.URL)
			p, err := Start(ca, Options{Dir: filepath.Join(t.TempDir(), "agents"), Origin: origin, Logf: t.Logf})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()

			req, _ := http.NewRequest("POST", "http://127.0.0.1:"+itoa(p.Port())+"/v1/messages",
				strings.NewReader(`{"model":"deepseek-chat","messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Accept-Encoding", "gzip")
			// Disable Go's automatic gzip decompression so we verify the wire
			// body and Content-Encoding pass through intact.
			client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.status)
			}
			if got := resp.Header.Get("X-Should-Retry"); got != tc.wantRetry {
				t.Fatalf("X-Should-Retry = %q, want %q", got, tc.wantRetry)
			}
			gotBody := raw
			if tc.gzipBody {
				plain, _, derr := decodeBody(raw, resp.Header, balancePeekMax)
				if derr != nil {
					t.Fatalf("gzip body corrupted: %v", derr)
				}
				gotBody = plain
			}
			if string(gotBody) != tc.body {
				t.Fatalf("body = %q, want %q", gotBody, tc.body)
			}
		})
	}
}

func TestOriginRefreshRetriesOnDialRefusedWithoutLosingPOSTBody(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	up1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"served":"up1"}`))
	}))
	var gotBody string
	var gotPath string
	up2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotPath = r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"served":"up2"}`))
	}))
	defer up2.Close()

	u1, _ := url.Parse(up1.URL)
	u2, _ := url.Parse(up2.URL)

	// Close up1 before the request so the first dial gets connection refused,
	// while OriginFunc(nil) still hands back u1 (simulating the race before
	// lease EOF is observed) and OriginFunc(stale) moves to u2.
	up1.Close()

	var cur atomic.Pointer[url.URL]
	cur.Store(u1)
	var staleCalls atomic.Int32

	ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := Start(ca, Options{
		Dir:    filepath.Join(t.TempDir(), "agents"),
		Origin: u1,
		OriginFunc: func(stale *url.URL) (*url.URL, error) {
			if stale != nil && stale.Host == u1.Host {
				staleCalls.Add(1)
				cur.Store(u2)
			}
			return cur.Load(), nil
		},
		Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	wantPayload := `{"model":"demo","messages":[{"role":"user","content":"keep-every-byte"}]}`
	resp, err := http.Post("http://127.0.0.1:"+itoa(p.Port())+"/v1/messages?beta=true", "application/json", strings.NewReader(wantPayload))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK || string(body) != `{"served":"up2"}` {
		t.Fatalf("status=%d body=%q, want 200 up2", resp.StatusCode, string(body))
	}
	if staleCalls.Load() != 1 {
		t.Fatalf("OriginFunc(stale) calls = %d, want 1", staleCalls.Load())
	}
	if gotBody != wantPayload {
		t.Fatalf("retried POST body = %q, want %q", gotBody, wantPayload)
	}
	if gotPath != "/v1/messages?beta=true" {
		t.Fatalf("retried request URI = %q, want /v1/messages?beta=true", gotPath)
	}

	// If up2 also dies and OriginFunc returns the same stale host, no infinite retry: returns 502.
	up2.Close()
	resp2, err := http.Post("http://127.0.0.1:"+itoa(p.Port())+"/v1/messages", "application/json", strings.NewReader(wantPayload))
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadGateway {
		t.Fatalf("dead origin without new host: status=%d, want 502", resp2.StatusCode)
	}
}

func TestOriginRefreshRetriesOnStaleKeepAliveConnection(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	up1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"served":"up1"}`))
	}))
	var gotBody string
	up2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"served":"up2"}`))
	}))
	defer up2.Close()

	u1, _ := url.Parse(up1.URL)
	u2, _ := url.Parse(up2.URL)

	var cur atomic.Pointer[url.URL]
	cur.Store(u1)
	var staleCalls atomic.Int32

	ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := Start(ca, Options{
		Dir:    filepath.Join(t.TempDir(), "agents"),
		Origin: u1,
		OriginFunc: func(stale *url.URL) (*url.URL, error) {
			if stale != nil && stale.Host == u1.Host {
				staleCalls.Add(1)
				cur.Store(u2)
			}
			return cur.Load(), nil
		},
		Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// Warm a pooled keep-alive connection from agentproxy to up1.
	resp1, err := http.Post("http://127.0.0.1:"+itoa(p.Port())+"/v1/messages", "application/json", strings.NewReader(`{"turn":1}`))
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK || string(b1) != `{"served":"up1"}` {
		t.Fatalf("warm turn: status=%d body=%q", resp1.StatusCode, string(b1))
	}

	// Tear down up1 while OriginFunc(nil) still hands back u1, leaving a dead
	// idle keep-alive socket in the proxy transport pool (write: broken pipe / EOF).
	up1.Close()

	wantPayload := `{"turn":2,"messages":[{"role":"user","content":"survive-keepalive-close"}]}`
	resp2, err := http.Post("http://127.0.0.1:"+itoa(p.Port())+"/v1/messages", "application/json", strings.NewReader(wantPayload))
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || string(b2) != `{"served":"up2"}` {
		t.Fatalf("post after keep-alive close: status=%d body=%q, want 200 up2", resp2.StatusCode, string(b2))
	}
	if staleCalls.Load() != 1 {
		t.Fatalf("OriginFunc(stale) calls = %d, want 1", staleCalls.Load())
	}
	if gotBody != wantPayload {
		t.Fatalf("retried POST body = %q, want %q", gotBody, wantPayload)
	}
}

func TestOriginRetryRefreshesRoutedLoopbackSubagentTarget(t *testing.T) {
	t.Parallel()
	var up1Hits atomic.Int32
	up1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up1Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"served":"target-up1"}`))
	}))
	var up2Hits atomic.Int32
	up2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up2Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"served":"target-up2"}`))
	}))
	defer up2.Close()

	// Session origin is a different host (simulating e.g. a sub/token session with
	// OriginFunc == nil whose subagent routes to a daemon-backed gateway profile).
	mainOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	defer mainOrigin.Close()

	uMain, _ := url.Parse(mainOrigin.URL)
	u1, _ := url.Parse(up1.URL)
	u2, _ := url.Parse(up2.URL)

	var cur atomic.Pointer[url.URL]
	cur.Store(u1)
	var refreshCalls atomic.Int32

	dir := filepath.Join(t.TempDir(), "agents")
	ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := Start(ca, Options{
		Dir:    dir,
		Origin: uMain,
		Resolve: func(pick Pick) (Target, error) {
			if pick.RefreshHost == u1.Host {
				refreshCalls.Add(1)
				cur.Store(u2)
			}
			return Target{Base: cur.Load(), Key: "k"}, nil
		},
		Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// Pre-bind agent "a1" to profile "gw" so inference calls route to d.target.
	if err := os.WriteFile(filepath.Join(dir, "a1.json"), []byte(`{"word":"gw","model":"demo-chat"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Tear down up1 BEFORE Resolve has been told it died (race between Resolve and RoundTrip).
	up1.Close()

	req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+itoa(p.Port())+"/v1/messages",
		strings.NewReader(`{"model":"claude-sonnet-5-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(AgentHeader, "a1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST routed subagent: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != `{"served":"target-up2"}` {
		t.Fatalf("routed subagent after target death: status=%d body=%q, want 200 target-up2", resp.StatusCode, string(body))
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("Resolve(RefreshHost=%s) calls = %d, want 1", u1.Host, refreshCalls.Load())
	}
	if up2Hits.Load() != 1 {
		t.Fatalf("up2 hits = %d, want 1", up2Hits.Load())
	}
}

func TestProxyCloseStopsKeptAliveCONNECT(t *testing.T) {
	p, client, _, _, _ := harness(t)
	addr := net.JoinHostPort("127.0.0.1", itoa(p.Port()))
	raw, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if err := raw.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(raw, "CONNECT %[1]s:443 HTTP/1.1\r\nHost: %[1]s:443\r\n\r\n", anthropicHost); err != nil {
		t.Fatal(err)
	}
	connectResp, err := http.ReadResponse(bufio.NewReader(raw), &http.Request{Method: http.MethodConnect})
	if err != nil || connectResp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT response = %v, %v", connectResp, err)
	}
	cfg := client.Transport.(*http.Transport).TLSClientConfig.Clone()
	cfg.ServerName = anthropicHost
	tunnel := tls.Client(raw, cfg)
	reader := bufio.NewReader(tunnel)
	request := func() (*http.Response, error) {
		if _, err := fmt.Fprintf(tunnel, "GET /test HTTP/1.1\r\nHost: %s\r\n\r\n", anthropicHost); err != nil {
			return nil, err
		}
		return http.ReadResponse(reader, nil)
	}
	resp, err := request()
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || resp.Close || !strings.Contains(string(body), "message_stop") {
		t.Fatalf("first request did not leave an open tunnel: status=%d close=%t body=%q err=%v", resp.StatusCode, resp.Close, body, err)
	}
	p.Close()
	if err := raw.SetDeadline(time.Now().Add(250 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	resp, err = request()
	if err == nil {
		resp.Body.Close()
		t.Fatalf("closed proxy served another request: %s", resp.Status)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatalf("tunnel remained open after Close: %v", err)
	}
}

func TestProxyCloseStopsUpgradeAudit26(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(*testing.T, *httptest.Server) (net.Conn, string, func())
	}{
		{"plain HTTP", openPlainUpgradeAudit26},
		{"decrypted CONNECT", openConnectUpgradeAudit26},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testUpgradeShutdownAudit26(t, func(t *testing.T, upstream *httptest.Server) (net.Conn, string, func() error) {
				conn, path, closeProxy := tc.open(t, upstream)
				return conn, path, func() error { closeProxy(); return nil }
			})
		})
	}
}

func openPlainUpgradeAudit26(t *testing.T, upstream *httptest.Server) (net.Conn, string, func()) {
	t.Helper()
	upstream.Start()
	p := audit25Proxy(t, Options{Dir: t.TempDir()})
	return dialUpgradeAudit26(t, p.ln.Addr().String()), upstream.URL + "/v1/models", p.Close
}

func openConnectUpgradeAudit26(t *testing.T, upstream *httptest.Server) (net.Conn, string, func()) {
	t.Helper()
	upstream.StartTLS()
	old := firstParty
	firstParty, _ = url.Parse(upstream.URL)
	t.Cleanup(func() { firstParty = old })
	upstreamRoots := x509.NewCertPool()
	upstreamRoots.AddCert(upstream.Certificate())
	p := audit25Proxy(t, Options{Dir: t.TempDir(), TLS: &tls.Config{RootCAs: upstreamRoots}})
	raw := dialUpgradeAudit26(t, p.ln.Addr().String())
	if _, err := fmt.Fprintf(raw, "CONNECT %[1]s:443 HTTP/1.1\r\nHost: %[1]s:443\r\n\r\n", anthropicHost); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(raw), &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT response = %v, %v", resp, err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(p.ca.PEM)
	return tls.Client(raw, &tls.Config{RootCAs: roots, ServerName: anthropicHost}), "/v1/models", p.Close
}

const upgradeShutdownBound = 2 * time.Second

func dialUpgradeAudit26(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, upgradeShutdownBound)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(upgradeShutdownBound)); err != nil {
		t.Fatal(err)
	}
	return conn
}

func testUpgradeShutdownAudit26(t *testing.T, open func(*testing.T, *httptest.Server) (net.Conn, string, func() error)) {
	t.Helper()
	for _, tc := range []struct{ name, reply string }{
		{"switched", "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"},
		{"awaiting 101", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := make(chan net.Conn, 1)
			finished := make(chan struct{})
			defer close(finished)
			upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if _, err := io.WriteString(conn, tc.reply); err != nil {
					t.Error(err)
					return
				}
				peer <- conn
				<-finished
			}))
			t.Cleanup(upstream.Close)
			client, path, closeServer := open(t, upstream)
			if _, err := fmt.Fprintf(client, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n", path, anthropicHost); err != nil {
				t.Fatal(err)
			}
			var upstreamConn net.Conn
			select {
			case upstreamConn = <-peer:
			case <-time.After(upgradeShutdownBound):
				t.Fatal("upgrade request did not reach upstream")
			}
			if tc.reply != "" {
				resp, err := http.ReadResponse(bufio.NewReader(client), nil)
				if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
					t.Fatalf("upgrade response = %v, %v", resp, err)
				}
			}
			assertUpgradeShutdownAudit26(t, closeServer, upstreamConn)
		})
	}
}

func assertUpgradeShutdownAudit26(t *testing.T, closeServer func() error, peer net.Conn) {
	t.Helper()
	deadline := time.Now().Add(upgradeShutdownBound)
	if err := peer.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- closeServer() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(time.Until(deadline)):
		t.Fatal("Close did not finish within 2s with the client still connected")
	}
	if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("upstream read after Close = %v, want EOF", err)
	}
}

func TestProxyCloseStopsOpaqueCONNECT(t *testing.T) {
	p, _, _, _, _ := harness(t)
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	echoDone := make(chan error, 1)
	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			echoDone <- err
			return
		}
		defer conn.Close()
		_, err = io.Copy(conn, conn)
		echoDone <- err
	}()

	addr := net.JoinHostPort("127.0.0.1", itoa(p.Port()))
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	if _, err := fmt.Fprintf(conn, "CONNECT %[1]s HTTP/1.1\r\nHost: %[1]s\r\n\r\n", upstream.Addr()); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT response = %v, %v", resp, err)
	}
	const payload = "opaque ping"
	if _, err := io.WriteString(conn, payload); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(reader, got); err != nil || string(got) != payload {
		t.Fatalf("echo before Close = %q, %v", got, err)
	}

	p.Close()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// A first TCP write can succeed after the peer closes; the read must fail.
	_, _ = io.WriteString(conn, payload)
	if _, err := reader.ReadByte(); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("client connection survived Close: read error = %v", err)
	}
	select {
	case err := <-echoDone:
		if err != nil {
			t.Errorf("echo server did not receive EOF: %v", err)
		}
	case <-time.After(time.Second):
		t.Error("upstream connection survived Close")
	}
}

func TestHungUpstreamCONNECTAudit24(t *testing.T) {
	for _, closeProxy := range []bool{false, true} {
		name := "client disconnect"
		if closeProxy {
			name = "proxy shutdown"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("NO_PROXY", "")
			t.Setenv("no_proxy", "")
			const target = "example.test:443"
			type incoming struct {
				request *http.Request
				socket  net.Conn
			}
			accepted := make(chan incoming, 1)
			peerRead := make(chan error, 1)
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					peerRead <- err
					return
				}
				defer c.Close()
				raw := c.(*tls.Conn).NetConn()
				accepted <- incoming{r, raw}
				// Never answer CONNECT; wait for the proxy to close its TCP socket.
				_, err = raw.Read(make([]byte, 1))
				peerRead <- err
			}))
			defer upstream.Close()
			via, err := url.Parse(upstream.URL)
			if err != nil {
				t.Fatal(err)
			}
			ca, err := LoadCA(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			p, err := Start(ca, Options{Upstream: via, TLS: upstream.Client().Transport.(*http.Transport).TLSClientConfig})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(p.Close)
			client, err := net.DialTimeout("tcp", p.ln.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if _, err := fmt.Fprintf(client, "CONNECT %[1]s HTTP/1.1\r\nHost: %[1]s\r\n\r\n", target); err != nil {
				t.Fatal(err)
			}
			select {
			case in := <-accepted:
				defer in.socket.Close()
				r := in.request
				if r.Method != http.MethodConnect || r.Host != target {
					t.Fatalf("upstream received %s %s", r.Method, r.Host)
				}
			case err := <-peerRead:
				t.Fatalf("upstream could not accept CONNECT: %v", err)
			case <-time.After(time.Second):
				t.Fatal("upstream did not receive CONNECT")
			}

			done := make(chan struct{})
			go func() {
				if closeProxy {
					p.Close()
				}
				p.active.Wait()
				close(done)
			}()
			if !closeProxy {
				_ = client.Close()
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("CONNECT handler did not exit promptly")
			}
			select {
			case err := <-peerRead:
				if !errors.Is(err, io.EOF) {
					t.Fatalf("upstream read = %v, want EOF", err)
				}
			case <-time.After(time.Second):
				t.Fatal("upstream socket survived cancellation")
			}
		})
	}
}

const audit25ConnectOK = "HTTP/1.1 200 Connection Established\r\n\r\n"
const audit25Target = "example.test:443"

func audit25Proxy(t *testing.T, opts Options) *Proxy {
	t.Helper()
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	ca, err := LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := Start(ca, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func audit25Connect(t *testing.T, p *Proxy) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", p.ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %[1]s HTTP/1.1\r\nHost: %[1]s\r\n\r\n", audit25Target); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT response = %v, %v", resp, err)
	}
	return conn, reader
}

func TestProxyHTTPSHopSharesTLSConfigAudit25(t *testing.T) {
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "CONNECT must use HTTP/1.1", http.StatusHTTPVersionNotSupported)
				return
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			io.WriteString(conn, audit25ConnectOK+"tunnel")
			return
		}
		io.WriteString(w, "forwarded")
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()
	via, _ := url.Parse(upstream.URL)
	for _, mode := range []string{"forward then CONNECT", "concurrent first use"} {
		t.Run(mode, func(t *testing.T) {
			roots := x509.NewCertPool()
			roots.AddCert(upstream.Certificate())
			trust := &tls.Config{RootCAs: roots}
			p := audit25Proxy(t, Options{Upstream: via, TLS: trust})
			tr := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: p.ln.Addr().String()})}
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr, Timeout: time.Second}
			forwarded := make(chan error, 1)
			go func() {
				resp, err := client.Get("http://example.test/v1/messages")
				if err == nil {
					defer resp.Body.Close()
					body, readErr := io.ReadAll(resp.Body)
					if readErr != nil || resp.StatusCode != http.StatusOK || string(body) != "forwarded" {
						err = fmt.Errorf("forwarded HTTP: %s, body %q, read error %v", resp.Status, body, readErr)
					}
				}
				forwarded <- err
			}()
			checkForwarded := func() {
				if err := <-forwarded; err != nil {
					t.Fatal(err)
				}
			}
			if mode == "forward then CONNECT" {
				checkForwarded()
			}
			_, reader := audit25Connect(t, p)
			got := make([]byte, len("tunnel"))
			if _, err := io.ReadFull(reader, got); err != nil || string(got) != "tunnel" {
				t.Fatalf("CONNECT payload = %q, %v", got, err)
			}
			if mode == "concurrent first use" {
				checkForwarded()
			}
			if len(trust.NextProtos) != 0 {
				t.Fatalf("forward transport changed caller ALPN to %v", trust.NextProtos)
			}
		})
	}
}

func TestProxyCONNECTPeerEOFAudit25(t *testing.T) {
	for _, tc := range []struct{ name, first, next string }{
		{"coalesced", audit25ConnectOK + "HELLO", ""},
		{"separate", audit25ConnectOK, "HELLO"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peerRead := make(chan error, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, buf, err := w.(http.Hijacker).Hijack()
				if err != nil {
					peerRead <- err
					return
				}
				defer conn.Close()
				if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
					peerRead <- err
					return
				}
				if _, err := io.WriteString(conn, tc.first); err != nil {
					peerRead <- err
					return
				}
				// The client sends this only after reading the CONNECT response.
				// Therefore the separate payload cannot arrive in the response read.
				if _, err := buf.ReadByte(); err != nil {
					peerRead <- fmt.Errorf("waiting for client byte: %w", err)
					return
				}
				if _, err := io.WriteString(conn, tc.next); err != nil {
					peerRead <- err
					return
				}
				_, err = buf.ReadByte()
				peerRead <- err
			}))
			t.Cleanup(upstream.Close)
			via, _ := url.Parse(upstream.URL)
			p := audit25Proxy(t, Options{Upstream: via})
			conn, reader := audit25Connect(t, p)
			if _, err := io.WriteString(conn, "!"); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, len("HELLO"))
			if _, err := io.ReadFull(reader, got); err != nil || string(got) != "HELLO" {
				t.Fatalf("CONNECT payload = %q, %v", got, err)
			}
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-peerRead:
				if err != io.EOF {
					t.Fatalf("upstream read = %v, want EOF", err)
				}
			case <-time.After(time.Second):
				t.Fatal("upstream did not see client disconnect")
			}
			done := make(chan struct{})
			go func() { p.active.Wait(); close(done) }()
			awaitAudit25(t, done, "CONNECT handler to return")
			p.tunnels.mu.Lock()
			defer p.tunnels.mu.Unlock()
			if n := len(p.tunnels.raw); n != 0 {
				t.Fatalf("raw tunnel count = %d, want zero", n)
			}
		})
	}
}

func awaitAudit25(t *testing.T, event <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-event:
	case <-time.After(time.Second):
		t.Fatalf("did not observe %s", what)
	}
}

func watchUpstreamKeepAlive(srv *httptest.Server) (<-chan struct{}, <-chan struct{}) {
	i, c := make(chan struct{}, 1), make(chan struct{}, 1)
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		var event chan struct{}
		switch state {
		case http.StateIdle:
			event = i
		case http.StateClosed:
			event = c
		default:
			return
		}
		select {
		case event <- struct{}{}:
		default:
		}
	}
	return i, c
}

func TestProxyCloseDropsIdleUpstreamAudit25(t *testing.T) {
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "upstream")
	}))
	idle, closed := watchUpstreamKeepAlive(upstream)
	upstream.Start()
	t.Cleanup(upstream.Close)
	origin, _ := url.Parse(upstream.URL)
	p := audit25Proxy(t, Options{OriginFunc: func(*url.URL) (*url.URL, error) { return origin, nil }})
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Get("http://" + p.ln.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "upstream" {
		t.Fatalf("upstream response = %s, %q, %v", resp.Status, body, err)
	}
	awaitAudit25(t, idle, "upstream keep-alive to become idle")
	p.Close()
	awaitAudit25(t, closed, "upstream keep-alive to close after Proxy.Close")
}

func TestProxyCloseBoundsHungHandler(t *testing.T) {
	srv, ln, _, resp := hungProxyServer(t)
	p := &Proxy{srv: srv, ln: ln, shutdownTimeout: 50 * time.Millisecond}
	assertHungProxyShutdown(t, resp, func() error {
		p.Close()
		return nil
	}, nil)
}

func TestProxyCloseJoinsTargetReleaseAudit23(t *testing.T) {
	for _, tc := range []struct {
		name         string
		tunnel, hung bool
	}{
		{name: "main HTTP"},
		{name: "CONNECT", tunnel: true},
		{name: "hung release", hung: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: started\n\n")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer upstream.Close()
			base, err := url.Parse(upstream.URL)
			if err != nil {
				t.Fatal(err)
			}
			ca, err := LoadCA(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			unblock := make(chan struct{})
			started, released := make(chan struct{}), make(chan struct{})
			p, err := Start(ca, Options{
				Dir: t.TempDir(), Origin: base, Logf: t.Logf,
				Resolve: func(Pick) (Target, error) {
					return Target{Base: base, Release: func() {
						close(started)
						if tc.hung {
							<-unblock
						} else {
							time.Sleep(250 * time.Millisecond)
						}
						close(released)
					}}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			p.shutdownTimeout = 100 * time.Millisecond
			if tc.hung {
				p.releaseJoinTimeout = 100 * time.Millisecond
			}
			defer p.Close()
			defer close(unblock)

			proxyURL := &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", itoa(p.Port()))}
			transport := &http.Transport{}
			defer transport.CloseIdleConnections()
			endpoint := proxyURL.String()
			if tc.tunnel {
				roots := x509.NewCertPool()
				roots.AppendCertsFromPEM(ca.PEM)
				transport.TLSClientConfig = &tls.Config{RootCAs: roots}
				transport.Proxy = http.ProxyURL(proxyURL)
				endpoint = "https://" + anthropicHost
			}
			client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
			prompt := stagePick(t, p.Dir, "s1", "keep streaming", Pick{Word: "gw", Strict: true})
			req, err := http.NewRequest(http.MethodPost, endpoint+"/v1/messages", strings.NewReader(
				`{"model":"test","messages":[{"role":"user","content":`+quote(prompt)+`}]} `))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(AgentHeader, "a1")
			req.Header.Set(SessionHeader, "s1")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("stream status = %s", resp.Status)
			}

			closed := make(chan bool, 1)
			go func() {
				p.Close()
				select {
				case <-released:
					closed <- true
				default:
					closed <- false
				}
			}()
			if _, err := io.Copy(io.Discard, resp.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("active stream was not force-closed: %v", err)
			}
			select {
			case finished := <-closed:
				if finished == tc.hung {
					t.Errorf("release completed when Close returned = %t, want %t", finished, !tc.hung)
				}
			case <-time.After(time.Second):
				t.Fatal("Close did not honor the release-join budget")
			}
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("forward did not call target.Release")
			}
		})
	}
}

func hungProxyServer(t *testing.T) (*http.Server, net.Listener, <-chan struct{}, *http.Response) {
	t.Helper()
	release := make(chan struct{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release
	})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		close(release)
		_ = srv.Close()
		<-done
	})
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return srv, ln, done, resp
}

func assertHungProxyShutdown(t *testing.T, resp *http.Response, closeServer func() error, want error) {
	t.Helper()
	shutdown := make(chan error, 1)
	go func() { shutdown <- closeServer() }()
	deadline := time.NewTimer(250 * time.Millisecond)
	defer deadline.Stop()
	select {
	case err := <-shutdown:
		if !errors.Is(err, want) {
			t.Fatalf("shutdown error = %v, want %v", err, want)
		}
	case <-deadline.C:
		t.Fatal("shutdown blocked on the hung handler")
	}
	read := make(chan error, 1)
	go func() { _, err := io.ReadAll(resp.Body); read <- err }()
	select {
	case err := <-read:
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("active connection read error = %v, want unexpected EOF", err)
		}
	case <-deadline.C:
		t.Fatal("shutdown returned without force-closing the active connection")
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

func TestProxyTransportHTTP2BlackHoleRecovers(t *testing.T) {
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	baseTLS := upstream.Client().Transport.(*http.Transport).TLSClientConfig
	tr := proxyTransport(nil, &tls.Config{RootCAs: baseTLS.RootCAs, ServerName: "127.0.0.1"})
	defer tr.CloseIdleConnections()
	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout <= 0 || tr.HTTP2.PingTimeout <= 0 {
		t.Fatalf("proxyTransport missing HTTP/2 health pings: %+v", tr.HTTP2)
	}
	tr.Proxy = nil
	tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: 100 * time.Millisecond, PingTimeout: 100 * time.Millisecond}
	var dials atomic.Int32
	var drop atomic.Bool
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
	for i := 0; i < 4; i++ {
		r, err := client.Get("https://upstream.test/")
		if err != nil {
			continue
		}
		_, _ = io.Copy(io.Discard, r.Body)
		r.Body.Close()
		if r.StatusCode == http.StatusOK && dials.Load() >= 2 {
			return
		}
	}
	t.Fatalf("proxyTransport did not recover from black-holed HTTP/2 connection (dials=%d)", dials.Load())
}
