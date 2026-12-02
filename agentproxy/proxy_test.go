package agentproxy

import (
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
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
	"testing"
	"time"

	"github.com/akleizor/ccmorph/netroute"
)

type seen struct {
	auth, key, beta, agent, path string
	body                         map[string]any
	wire                         string
}

func recorder(t *testing.T, tlsServer bool, org string) (*httptest.Server, chan seen) {
	t.Helper()
	got := make(chan seen, 4)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		wire, _ := io.ReadAll(r.Body)
		json.Unmarshal(wire, &body)
		got <- seen{r.Header.Get("Authorization"), r.Header.Get("X-Api-Key"), r.Header.Get("Anthropic-Beta"), r.Header.Get(AgentHeader), r.URL.Path, body, string(wire)}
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
	if err := LeavePick(p.Dir, "s1", "  write the report \n", Pick{Word: "ds", Model: "deepseek-v5"}); err != nil {
		t.Fatal(err)
	}
	send(t, c, "agent1", "write the report")
	got := <-gw
	if got.path != "/gw/v1/messages" {
		t.Fatalf("the target's base path is lost: %q", got.path)
	}
	if got.auth != "Bearer gw-key-ds" || got.key != "gw-key-ds" || strings.Contains(got.beta, "oauth-") {
		t.Fatalf("credential: %+v", got)
	}
	if got.body["model"] != "deepseek-v5" || got.body["thinking"].(map[string]any)["display"] != "omitted" {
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
	body := []byte(`{"messages":[{"content":"Fix parse()"}]}`)
	for session, word := range map[string]string{"s1": "gw1", "s2": "gw2"} {
		if err := LeavePick(dir, session, "Fix parse()", Pick{Word: word, Model: "m-" + word}); err != nil {
			t.Fatal(err)
		}
	}
	if p, ok := Claim(dir, "", "x", body, time.Now()); ok {
		t.Fatalf("a claim with no session bound %+v", p)
	}
	if HasPending(dir, "") {
		t.Fatal("a pick with no session to name parked a request")
	}
	if p, ok := Claim(dir, "s3", "a3", body, time.Now()); ok {
		t.Fatalf("a foreign session's agent bound %+v", p)
	}
	if p, ok := Claim(dir, "s1", "a1", body, time.Now()); !ok || p.Word != "gw1" {
		t.Fatalf("session 1's agent bound %+v %v", p, ok)
	}
	if p, ok := Claim(dir, "s2", "a2", body, time.Now()); !ok || p.Word != "gw2" {
		t.Fatalf("session 2's agent bound %+v %v", p, ok)
	}
	if err := LeavePick(dir, "", "Fix parse()", Pick{Word: "gw"}); err == nil {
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
	if err := LeavePick(p.Dir, "s1", "  write the report \n", Pick{Word: "ds", Model: "deepseek-v5"}); err != nil {
		t.Fatal(err)
	}

	proxyURL, _ := url.Parse("http://127.0.0.1:" + itoa(p.Port()))
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	req, _ := http.NewRequest("POST", "http://api.anthropic.com/v1/messages?beta=true",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"write the report"}]}`))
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
		if got := servedModel(c.pick, c.asked, nil); got != c.want {
			t.Errorf("servedModel(%q,%q)=%q want %q", c.pick, c.asked, got, c.want)
		}
	}
	if got := servedModel("opus", "claude-opus-5-5", map[string]string{"opus": "claude-opus-5-1[1m]"}); got != "claude-opus-5-1" {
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
	const prompt = "Reply with ALPHA."
	plain := `{"model":"claude-haiku-5-5","messages":[{"role":"user","content":"` + prompt + `"}]}`
	if err := LeavePick(dir, "s1", prompt, Pick{Word: "gw", Model: "picked-model"}); err != nil {
		t.Fatal(err)
	}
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

// test_a_routed_prefill_turn_is_answered_before_the_backend_refuses_it
//
// #1190: a subagent's loop can end with Claude Code writing the model's next
// reply's first words for it (an assistant prefill), and a backend that will
// not answer its own last turn refuses that request ("requests ending with a
// model turn"). The proxy answers exactly that request — a routed POST to the
// messages endpoint of an endpoint that is not first party — with a user turn
// of its own before the body leaves.
func TestARoutedPrefillTurnIsAnsweredBeforeTheBackendRefusesIt(t *testing.T) {
	prefill := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"walk the screens"},{"role":"assistant","content":"Three screens walked; here is"}]}`
	sendTurn := func(t *testing.T, c *http.Client, agent, path, body string) {
		t.Helper()
		req, _ := http.NewRequest("POST", "https://api.anthropic.com"+path, strings.NewReader(body))
		if agent != "" {
			req.Header.Set(AgentHeader, agent)
		}
		req.Header.Set(SessionHeader, "s1")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	p, c, first, gw, _ := harness(t)
	if err := LeavePick(p.Dir, "s1", "walk the screens", Pick{Word: "ds", Model: "deepseek-v5"}); err != nil {
		t.Fatal(err)
	}

	sendTurn(t, c, "agent1", "/v1/messages", prefill)
	got := <-gw
	msgs := got.body["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)
	if last["role"] != "user" || last["content"] != continueTurn {
		t.Fatalf("no continuation turn was appended: %v", msgs)
	}
	if prev := msgs[len(msgs)-2].(map[string]any); prev["role"] != "assistant" || prev["content"] != "Three screens walked; here is" {
		t.Fatalf("the prefill did not stay second to last: %v", prev)
	}

	// The gate's guards. The session's own thread is never a routed turn: its
	// prefill reaches first party as it was written.
	sendTurn(t, c, "", "/v1/messages", prefill)
	if g := <-first; g.wire != prefill {
		t.Fatalf("the main thread's turn was changed: %v", g.body)
	}
	// An agent no pick was left for is still on the session's route: unchanged
	// there too.
	sendTurn(t, c, "agent-unbound", "/v1/messages", prefill)
	if g := <-first; g.wire != prefill {
		t.Fatalf("an unbound agent's turn was changed: %v", g.body)
	}
	// count_tokens answers from a body that never goes as a turn: the bound
	// agent's prefill is still counted exactly as written.
	pickedPrefill := strings.Replace(prefill, `"claude-opus-5-5"`, `"deepseek-v5"`, 1)
	sendTurn(t, c, "agent1", "/v1/messages/count_tokens", pickedPrefill)
	if g := <-gw; g.wire != pickedPrefill {
		t.Fatalf("a count_tokens body was changed: %s", g.wire)
	}
}

// test_the_prefill_repair_follows_only_a_plain_text_assistant_tail
//
// Only a tail of plain model text is answered: one holding a tool_use is an
// outstanding call, one holding thinking is signed reasoning, and one holding
// anything else is not a prefill. Those, and every tail that is not the
// model's own, leave byte for byte.
func TestAPrefillRepairFollowsOnlyAPlainTextAssistantTail(t *testing.T) {
	gwTarget := Target{Base: &url.URL{Scheme: "https", Host: "gw.example"}}
	const appended = `,{"role":"user","content":"Continue from the preceding assistant message."}]}`
	for _, tc := range []struct{ name, pick, body, want string }{
		{"string prefill", "",
			`{"messages":[{"role":"user","content":"go"},{"role":"assistant","content":"here is the summary:"}]}`,
			`{"messages":[{"role":"user","content":"go"},{"role":"assistant","content":"here is the summary:"}` + appended},
		{"one text block", "",
			`{"messages":[{"role":"assistant","content":[{"type":"text","text":"here it comes"}]}]}`,
			`{"messages":[{"role":"assistant","content":[{"type":"text","text":"here it comes"}]}` + appended},
		{"two text blocks", "",
			`{"messages":[{"role":"assistant","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]}`,
			`{"messages":[{"role":"assistant","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}` + appended},
		{"a loop's history keeps every id", "",
			`{"messages":[{"role":"user","content":"go"},{"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"sig-1"},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]},{"role":"assistant","content":"so far"}]}`,
			`{"messages":[{"role":"user","content":"go"},{"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"sig-1"},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]},{"role":"assistant","content":"so far"}` + appended},
		{"a model swap and the repair in one body", "picked",
			`{"model":"asked","messages":[{"role":"assistant","content":"opening line"}]}`,
			`{"model":"picked","messages":[{"role":"assistant","content":"opening line"}` + appended},
		{"user tail", "", `{"messages":[{"role":"user","content":"your turn"}]}`, `{"messages":[{"role":"user","content":"your turn"}]}`},
		{"tool_use tail", "",
			`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]}]}`,
			`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]}]}`},
		{"thinking tail", "",
			`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"sig-1"}]}]}`,
			`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"sig-1"}]}]}`},
		{"text then tool_use", "",
			`{"messages":[{"role":"assistant","content":[{"type":"text","text":"calling"},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]}]}`,
			`{"messages":[{"role":"assistant","content":[{"type":"text","text":"calling"},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]}]}`},
		{"redacted_thinking tail", "",
			`{"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"blob"}]}]}`,
			`{"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"blob"}]}]}`},
		{"empty block array", "", `{"messages":[{"role":"assistant","content":[]}]}`, `{"messages":[{"role":"assistant","content":[]}]}`},
		{"null content", "", `{"messages":[{"role":"assistant","content":null}]}`, `{"messages":[{"role":"assistant","content":null}]}`},
		{"no content", "", `{"messages":[{"role":"assistant"}]}`, `{"messages":[{"role":"assistant"}]}`},
		{"tail not an object", "", `{"messages":[42]}`, `{"messages":[42]}`},
		{"no messages", "", `{"model":"m"}`, `{"model":"m"}`},
		{"empty messages", "", `{"messages":[]}`, `{"messages":[]}`},
		{"null messages", "", `{"messages":null}`, `{"messages":null}`},
		{"messages not an array", "", `{"messages":"x"}`, `{"messages":"x"}`},
		{"not JSON", "", `nope`, `nope`},
	} {
		body, _ := rewriteBody([]byte(tc.body), tc.pick, gwTarget, true)
		if got := string(body); got != tc.want {
			t.Errorf("%s: got %s want %s", tc.name, got, tc.want)
		}
	}
	// Once answered, the turn is never answered twice: the continuation tail is
	// a user turn, so a second pass leaves the body alone.
	once, _ := rewriteBody([]byte(`{"messages":[{"role":"assistant","content":"x"}]}`), "", gwTarget, true)
	if twice, _ := rewriteBody(once, "", gwTarget, true); !bytes.Equal(once, twice) {
		t.Fatalf("the repair applied twice: %s", twice)
	}
}

func TestPrefillRepairRejectsMalformedTextBlocks(t *testing.T) {
	for _, block := range []string{`{"type":"text"}`, `{"type":"text","text":null}`, `{"type":"text","text":5}`} {
		body := `{"messages":[{"role":"assistant","content":[{"type":"text","text":"valid"},` + block + `]}]}`
		p := mustObj(t, body)
		if appendAfterPrefill(p) || enc(t, p) != body {
			t.Errorf("malformed text block was treated as a prefill: %s", block)
		}
	}
}

// test_the_prefill_repair_gate_is_a_routed_messages_post
func TestThePrefillRepairGateIsARoutedMessagesPost(t *testing.T) {
	first := Target{Base: &url.URL{Scheme: "https", Host: anthropicHost}}
	gw := Target{Base: &url.URL{Scheme: "https", Host: "gw.example", Path: "/anthropic"}}
	if !wantsTailRepair(http.MethodPost, gw, "/v1/messages") {
		t.Fatal("a routed messages POST is exactly what the repair answers")
	}
	for _, guard := range []struct {
		what, method, path string
		t                  Target
	}{
		{"first party", http.MethodPost, "/v1/messages", first},
		{"a GET", http.MethodGet, "/v1/messages", gw},
		{"count_tokens", http.MethodPost, "/v1/messages/count_tokens", gw},
		{"a messages subpath", http.MethodPost, "/v1/messages/batches", gw},
		{"another endpoint", http.MethodPost, "/v1/models", gw},
	} {
		if wantsTailRepair(guard.method, guard.t, guard.path) {
			t.Fatalf("the repair fired for %s", guard.what)
		}
	}
}

// test_a_repaired_prefill_stays_compressed_end_to_end
//
// The repair reads the body decoded and the request goes on in the coding it
// came in: the repaired bytes are gzipped again for the wire, and a turn that
// needs no repair never has its bytes re-encoded at all.
func TestAPrefillRepairKeepsTheRequestCompressed(t *testing.T) {
	type got struct {
		enc  string
		body []byte
	}
	seenc := make(chan got, 2)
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
	send := func(t *testing.T, prompt, body string) []byte {
		t.Helper()
		if err := LeavePick(dir, "s1", prompt, Pick{Word: "gw", Model: "picked-model"}); err != nil {
			t.Fatal(err)
		}
		wire := encodeBody([]byte(body), gzipCoding)
		req, _ := http.NewRequest("POST", "http://127.0.0.1:"+itoa(p.Port())+"/v1/messages", bytes.NewReader(wire))
		req.Header.Set("Content-Encoding", "gzip")
		req.Header.Set(AgentHeader, "agent-1")
		req.Header.Set(SessionHeader, "s1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		select {
		case g := <-seenc:
			if g.enc != "gzip" {
				t.Fatalf("the turn lost its coding on the way: %q", g.enc)
			}
			return g.body
		case <-time.After(10 * time.Second):
			t.Fatal("the agent's turn never reached its pick's endpoint")
			return nil
		}
	}
	decoded := func(wire []byte) string {
		h := http.Header{}
		h.Set("Content-Encoding", "gzip")
		plain, _, err := decodeBody(wire, h, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		return string(plain)
	}
	// The model already matches the pick, so the appended turn is the only
	// change: the gateway reads it gzipped, with the continuation last, on a
	// wire that is not the bytes the agent sent.
	pre := `{"model":"picked-model","messages":[{"role":"user","content":"walk the screens"},{"role":"assistant","content":"Three screens walked;"}]}`
	out := send(t, "walk the screens", pre)
	if s := decoded(out); !strings.HasSuffix(s, `{"role":"user","content":"Continue from the preceding assistant message."}]}`) {
		t.Fatalf("the repaired turn did not arrive gzipped and repaired: %s", s)
	}
	// A turn needing no repair, asking the model the pick serves, is sent on
	// byte for byte: the wire the gateway reads is the wire the agent wrote.
	untouched := `{"model":"picked-model","messages":[{"role":"user","content":"one more screen"}]}`
	if out := send(t, "one more screen", untouched); !bytes.Equal(out, encodeBody([]byte(untouched), gzipCoding)) {
		t.Fatalf("a no-op rewrite changed the wire body: %s", decoded(out))
	}
}

func TestTheWireShapeNamesOnlyTheTailItSent(t *testing.T) {
	unknown := wireShape{tail: "unknown", content: "unknown"}
	for _, tc := range []struct {
		name, body string
		repair     bool
		want       wireShape
	}{
		{"invalid JSON", `{"messages":`, false, unknown},
		{"missing messages", `{}`, false, unknown},
		{"null messages", `{"messages":null}`, false, unknown},
		{"non-array messages", `{"messages":{}}`, false, unknown},
		{"empty messages", `{"messages":[]}`, false, unknown},
		{"non-object tail", `{"messages":[null]}`, false, wireShape{1, "unknown", "unknown", 0, false}},
		{"unknown role", `{"messages":[{"role":"system","content":"x"}]}`, false, wireShape{1, "unknown", "string", 0, false}},
		{"assistant blocks", `{"messages":[{"role":"assistant","content":[{"type":"thinking"}]}]}`, false, wireShape{1, "assistant", "blocks", 1, false}},
		{"tool result", `{"messages":[{"role":"user","content":[{"type":"tool_result"},{"type":"text","text":"x"}]}]}`, true, wireShape{1, "user", "blocks", 2, true}},
		{"repaired text", `{"messages":[{"role":"assistant","content":"prefill"}]}`, true, wireShape{2, "user", "string", 0, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got := rewriteBody([]byte(tc.body), "", Target{Base: &url.URL{Host: "gw.example"}}, tc.repair)
			if got != tc.want {
				t.Fatalf("shape = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestARoutedRefusalNamesTheHopAndTheShapeItSent(t *testing.T) {
	const prefill = `{"model":"model-canary","messages":[{"role":"user","content":"prompt-canary"},{"role":"assistant","content":[{"type":"thinking","thinking":"thinking-canary","signature":"sig"},{"type":"tool_use","id":"id","name":"tool","input":{"arg":"tool-canary"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"id","content":"result-canary"}]},{"role":"assistant","content":"prefill-canary"}]}`
	const results = `{ "model":"model-canary", "messages": [{"role":"user","content":[{"type":"tool_result","tool_use_id":"id","content":"result-canary"}]}] }`
	const nonArray = `{"model":"model-canary","messages":false}`
	const reply = `{"error":{"message":"upstream-body-canary"}}`
	for _, tc := range []struct {
		name, body, sent, provider, hop, summary string
		code                                     int
		coding                                   coding
	}{
		{"repaired gzip", prefill, strings.TrimSuffix(prefill, `]}`) + `,{"role":"user","content":"` + continueTurn + `"}]}`, "gw.example", "adapter", "messages=5 tail=user content=string blocks=0 tool_results=false coding=gzip", 400, gzipCoding},
		{"unchanged result", results, results, "gw.example", "adapter", "messages=1 tail=user content=blocks blocks=1 tool_results=true coding=gzip", 400, gzipCoding},
		{"malformed body", `{"messages":`, `{"messages":`, "codex", "bridge", "messages=0 tail=unknown content=unknown blocks=0 tool_results=false coding=", 503, identity},
		{"non-array messages", nonArray, nonArray, "anthropic", "direct", "messages=0 tail=unknown content=unknown blocks=0 tool_results=false coding=", 599, identity},
		{"success", results, results, "gw.example", "adapter", "", 200, identity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Unchanged compressed requests use an alternate valid gzip encoding
			// (with a header name), so a needless re-encode would be observable.
			wire := []byte(tc.body)
			if tc.coding == gzipCoding {
				var b bytes.Buffer
				zw := gzip.NewWriter(&b)
				zw.Name = "fixture.json"
				zw.Write(wire)
				if err := zw.Close(); err != nil {
					t.Fatal(err)
				}
				wire = b.Bytes()
			}
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, err := io.ReadAll(r.Body)
				if err != nil || r.ContentLength != int64(len(got)) {
					t.Errorf("wire length: got %d, header %d, err=%v", len(got), r.ContentLength, err)
				}
				if r.Header.Get("Content-Encoding") != string(tc.coding) {
					t.Errorf("Content-Encoding = %q, want %q", r.Header.Get("Content-Encoding"), tc.coding)
				}
				plain, _, err := decodeBody(got, r.Header, inferenceMax)
				if err != nil || string(plain) != tc.sent {
					t.Errorf("outbound body = %s, err=%v; want %s", plain, err, tc.sent)
				}
				if tc.body == tc.sent && !bytes.Equal(wire, got) {
					t.Error("unchanged request was re-encoded")
				}
				w.Header().Set("X-Upstream", "upstream-header-canary")
				w.WriteHeader(tc.code)
				io.WriteString(w, reply)
			}))
			defer gw.Close()
			base, _ := url.Parse(gw.URL + "/path-canary")
			base.User = url.UserPassword("userinfo-canary", "password-canary")
			ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "agent-canary.json"), []byte(`{"word":"gw","model":"model-canary"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var refusals []string
			p, err := Start(ca, Options{Dir: dir, Origin: &url.URL{Scheme: "http", Host: "127.0.0.1:1"},
				Resolve: func(Pick) (Target, error) {
					return Target{Base: base, Key: "picked-key-canary", Provider: tc.provider, Hop: tc.hop}, nil
				},
				Logf: func(format string, args ...any) {
					if strings.HasPrefix(format, "agent proxy: upstream refused") {
						mu.Lock()
						refusals = append(refusals, fmt.Sprintf(format, args...))
						mu.Unlock()
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			req, _ := http.NewRequest("POST", "http://127.0.0.1:"+itoa(p.Port())+"/v1/messages?q=query-canary", bytes.NewReader(wire))
			if tc.coding != identity {
				req.Header.Set("Content-Encoding", string(tc.coding))
			}
			req.Header.Set(AgentHeader, "agent-canary")
			req.Header.Set(SessionHeader, "session-canary")
			req.Header.Set("Authorization", "Bearer incoming-auth-canary")
			req.Header.Set("X-Test-Header", "request-header-canary")
			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}}
			defer client.CloseIdleConnections()
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != tc.code || string(body) != reply || resp.Header.Get("X-Upstream") != "upstream-header-canary" {
				t.Fatalf("upstream reply changed: status=%d body=%q err=%v", resp.StatusCode, body, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if tc.code == 200 {
				if len(refusals) != 0 {
					t.Fatalf("success logged a refusal: %q", refusals)
				}
				return
			}
			want := fmt.Sprintf("agent proxy: upstream refused status=%d profile=\"gw\" provider=%q hop=%s host=%s %s", tc.code, tc.provider, tc.hop, base.Host, tc.summary)
			if len(refusals) != 1 || refusals[0] != want {
				t.Fatalf("refusals = %q, want one record %q", refusals, want)
			}
			if strings.Contains(refusals[0], "-canary") {
				t.Fatalf("private input in refusal: %q", refusals[0])
			}
		})
	}
}
